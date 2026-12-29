// Package cliauth implements CLI commands for OAuth credentials.
package cliauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/netguard"
	"go.kenn.io/msgvault/internal/oauth"
	apiclient "go.kenn.io/msgvault/pkg/client"
)

type exportTokenOptions struct {
	to, apiKey                string
	allowInsecure, uploadOnly bool
}

// NewExportTokenCommand uploads a local OAuth token to a remote server.
func NewExportTokenCommand(resolve func(*cobra.Command) (*config.Config, string)) *cobra.Command {
	return newExportTokenCommand(resolve, &http.Client{Timeout: 30 * time.Second, CheckRedirect: apiclient.RefuseRedirect})
}

func newExportTokenCommand(resolve func(*cobra.Command) (*config.Config, string), client *http.Client) *cobra.Command {
	var opts exportTokenOptions
	cmd := &cobra.Command{
		Use:   "export-token <email>",
		Short: "Export OAuth token to a remote msgvault instance",
		Long: `Export an OAuth token to a remote msgvault server for headless deployment.

This command reads your local token and uploads it to a remote msgvault
instance via the API. Use this to set up msgvault on a NAS or server
without a browser.

By default, the remote server also registers an enabled daily Gmail sync
account. Use --upload-only to store the token without registering that account,
for example when setting up Calendar-only access.

SECURITY: HTTPS is required by default to protect OAuth tokens in transit.
Use --allow-insecure only for trusted local networks (e.g., Tailscale).

Environment variables:
  MSGVAULT_REMOTE_URL      Remote server URL (alternative to --to)
  MSGVAULT_REMOTE_API_KEY  API key (alternative to --api-key)

Examples:
  # Export token to NAS over HTTPS
  msgvault export-token user@example.com --to https://archive.example:8080 --api-key YOUR_KEY

  # Upload a Calendar token without registering a Gmail sync account
  msgvault export-token user@example.com --upload-only

  # Using environment variables
  export MSGVAULT_REMOTE_URL=https://archive.example:8080
  export MSGVAULT_REMOTE_API_KEY=your-key
  msgvault export-token user@example.com

  # With Tailscale (trusted network, HTTP allowed)
  msgvault export-token user@example.com --to http://archive.example:8080 --api-key KEY --allow-insecure`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, remoteName := resolve(cmd)
			return opts.run(cmd, args[0], client, cfg, remoteName)
		},
	}
	cmd.Flags().StringVar(&opts.to, "to", "", "Remote msgvault URL (or MSGVAULT_REMOTE_URL env var)")
	cmd.Flags().StringVar(&opts.apiKey, "api-key", "", "API key (or MSGVAULT_REMOTE_API_KEY env var)")
	cmd.Flags().BoolVar(&opts.allowInsecure, "allow-insecure", false, "Allow HTTP (insecure) connections for trusted networks")
	cmd.Flags().BoolVar(&opts.uploadOnly, "upload-only", false, "Upload the token without registering a Gmail sync account")
	return cmd
}

// tokenExporter uploads OAuth tokens to a remote msgvault server.
type tokenExporter struct {
	tokenCommands config.OAuthTokenCommands
	httpClient    *http.Client
	tokensDir     string
	uploadOnly    bool
	stdout        io.Writer
	stderr        io.Writer
}

// exportResult holds the resolved parameters after a successful export,
// so the caller can decide whether to persist them.
type exportResult struct {
	remoteURL     string
	apiKey        string
	allowInsecure bool
}

// export validates inputs, reads the local token, uploads it to the remote
// server, and registers the account unless upload-only was requested.
func (e *tokenExporter) export(
	ctx context.Context, email, remoteURL, apiKey string, allowInsecure bool,
) (*exportResult, error) {
	// Parse and validate URL
	parsedURL, err := url.Parse(remoteURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if parsedURL.Scheme == "http" && !allowInsecure {
		return nil, errors.New("HTTPS required for security (OAuth tokens contain sensitive credentials)\n\n" +
			"Options:\n" +
			"  1. Use HTTPS: --to https://nas:8080\n" +
			"  2. For trusted networks (e.g., Tailscale): --allow-insecure")
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("URL scheme must be http or https, got: %s", parsedURL.Scheme)
	}

	if err := validateExportEmail(email); err != nil {
		return nil, err
	}

	tokenData, err := oauth.NewTokenStore(e.tokensDir, e.tokenCommands).Read(ctx, email)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no token found for %s\n\nRun 'msgvault add-account %s' first to authenticate", email, email)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read token: %w", err)
	}

	baseURL := strings.TrimSuffix(remoteURL, "/")

	// Upload token
	_, _ = fmt.Fprintf(e.stdout, "Uploading token to %s...\n", remoteURL)
	if parsedURL.Scheme == "http" {
		_, _ = fmt.Fprintf(e.stderr, "WARNING: Sending credentials over insecure HTTP connection\n")
	}
	if err := e.uploadToken(ctx, baseURL, apiKey, email, tokenData); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(e.stdout, "Token uploaded successfully for %s\n", email)

	if !e.uploadOnly {
		// Register account (best-effort)
		e.addAccount(ctx, baseURL, apiKey, email)
	}

	return &exportResult{
		remoteURL:     remoteURL,
		apiKey:        apiKey,
		allowInsecure: allowInsecure,
	}, nil
}

// uploadToken POSTs the token data to the remote server.
func (e *tokenExporter) uploadToken(
	ctx context.Context, baseURL, apiKey, email string, tokenData []byte,
) error {
	reqURL := baseURL + "/api/v1/auth/token/" + url.PathEscape(email)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(tokenData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", apiKey)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to connect to remote server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("upload failed (HTTP %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// addAccount registers the email on the remote server. Failures are
// logged as warnings since the token upload already succeeded.
func (e *tokenExporter) addAccount(ctx context.Context, baseURL, apiKey, email string) {
	_, _ = fmt.Fprintf(e.stdout, "Adding account to remote config...\n")
	accountURL := baseURL + "/api/v1/accounts"
	accountBody := fmt.Sprintf(
		`{"email":%q,"schedule":"0 2 * * *","enabled":true}`, email)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, accountURL, strings.NewReader(accountBody))
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "Warning: Could not create account request: %v\n", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", apiKey)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "Warning: Could not add account to remote config: %v\n", err)
		return
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		_, _ = fmt.Fprintf(e.stdout, "Account added to remote config\n")
	case http.StatusOK:
		_, _ = fmt.Fprintf(e.stdout, "Account already configured on remote\n")
	default:
		_, _ = fmt.Fprintf(e.stderr,
			"Warning: Could not add account (HTTP %d): %s\n",
			resp.StatusCode, string(respBody))
	}
}

func sameServer(a, b string) bool {
	left, leftErr := url.Parse(a)
	right, rightErr := url.Parse(b)
	return leftErr == nil && rightErr == nil && netguard.SameOrigin(left, right)
}

func (o exportTokenOptions) run(cmd *cobra.Command, email string, client *http.Client, cfg *config.Config, remoteName string) error {
	if cfg == nil {
		return errors.New("configuration is unavailable")
	}

	// --to wins. Otherwise use the selected remote: config loading already
	// applied MSGVAULT_REMOTE_URL to [remote], and --remote replaces both.
	remoteURL := o.to
	if remoteURL == "" {
		remoteURL = cfg.Remote.URL
	}
	// A delegated helper issues read-only bearers, which cannot receive a
	// token. Uploading then needs an owner key for a server named explicitly.
	helperRemote := cfg.Remote.CredentialProvider != nil
	if helperRemote && cfg.Remote.Delegation != nil && (o.to == "" || o.apiKey == "") {
		return errors.New("the remote uses a credential_provider, which cannot upload tokens; pass --to and --api-key for the server's owner key")
	}
	// Another server must not receive the configured remote's key.
	otherServer := o.to != "" && cfg.Remote.URL != "" && !sameServer(o.to, cfg.Remote.URL)
	if otherServer && o.apiKey == "" && !cfg.Remote.KeyFromEnvironment() {
		if remoteName != "" {
			return errors.New("--to names a different server from the selected remote; pass its key with --api-key")
		}
		return errors.New("--to names a different server from [remote] url; pass its key with --api-key or MSGVAULT_REMOTE_API_KEY")
	}
	apiKey := o.apiKey
	persistInlineKey := apiKey != ""
	if !persistInlineKey {
		if cmd.Flags().Changed("api-key") {
			return errors.New("--api-key must not be empty")
		}
		if !helperRemote || otherServer {
			if err := cfg.ResolveRemoteKey(); err != nil {
				return err
			}
			apiKey = cfg.Remote.AuthenticationKey()
		}
	}

	if remoteURL == "" {
		return errors.New("remote URL required: use --to flag, MSGVAULT_REMOTE_URL env var, or [remote] url in config.toml")
	}
	if apiKey == "" && (!helperRemote || otherServer) {
		return errors.New("API key required: use --api-key flag, MSGVAULT_REMOTE_API_KEY env var, or [remote] api_key in config.toml")
	}

	allowInsecure := cfg.Remote.AllowInsecure && !otherServer
	if cmd.Flags().Changed("allow-insecure") {
		allowInsecure = o.allowInsecure
	}
	if !otherServer && (helperRemote || cfg.Remote.Certificate != "") {
		target := *cfg
		target.Remote.AllowInsecure = allowInsecure
		if persistInlineKey {
			target.Remote.CredentialProvider = nil
		}
		var err error
		client, err = RemoteHTTPClient(&target, client)
		if err != nil {
			return err
		}
	}

	exporter := &tokenExporter{
		tokenCommands: cfg.OAuth.Tokens,
		httpClient:    client,
		tokensDir:     cfg.TokensDir(),
		uploadOnly:    o.uploadOnly,
		stdout:        os.Stdout,
		stderr:        os.Stderr,
	}

	result, err := exporter.export(cmd.Context(), email, remoteURL, apiKey, allowInsecure)
	if err != nil {
		return err
	}

	// Persist explicit choices even when they equal runtime overrides. Editing
	// the file preserves unrelated configuration and leaves environment-only
	// values and mounted credentials out of saved configuration. These edits
	// target [remote], so a run under --remote or with a helper-backed
	// [remote] saves nothing.
	var edits []config.Edit
	if o.to != "" {
		edits = append(edits, config.Edit{Key: "remote.url", Value: result.remoteURL})
	}
	if persistInlineKey {
		edits = append(edits, config.Edit{Key: "remote.api_key", Value: result.apiKey})
	}
	if cmd.Flags().Changed("allow-insecure") {
		edits = append(edits, config.Edit{Key: "remote.allow_insecure", Value: result.allowInsecure})
	}
	if remoteName != "" || helperRemote || otherServer && cfg.Remote.Certificate != "" {
		edits = nil
	}
	if len(edits) > 0 {
		snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
		if err == nil {
			_, err = config.EditConfigFilePrivate(cfg.ConfigFilePath(), snapshot.ETag, edits)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Note: Could not save remote config: %v\n", err)
		} else {
			fmt.Printf("Remote settings saved to %s\n",
				cfg.ConfigFilePath())
		}
	}

	if o.uploadOnly {
		fmt.Println("\nSetup complete! The token was uploaded without registering a Gmail sync account.")
		fmt.Println("Run the appropriate account-registration command on the remote server.")
	} else {
		fmt.Println("\nSetup complete! The remote server will sync daily at 2am.")
		fmt.Printf("To trigger an immediate sync:\n")
		fmt.Printf("  curl -X POST -H 'X-API-Key: ...' %s/api/v1/sync/%s\n",
			result.remoteURL, email)
	}

	return nil
}

// validateExportEmail checks that an email address is well-formed
// and doesn't contain path traversal characters.
func validateExportEmail(email string) error {
	if !strings.Contains(email, "@") || !strings.Contains(email, ".") {
		return fmt.Errorf("invalid email format: %s", email)
	}
	if strings.ContainsAny(email, "/\\") || strings.Contains(email, "..") {
		return errors.New("invalid email format: contains path characters")
	}
	return nil
}
