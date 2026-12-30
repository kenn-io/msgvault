package cmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cliauth"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/pkg/credentialprovider"
)

var remoteCmd = &cobra.Command{Use: "remote", Short: "Manage the default remote server in config.toml"}

func init() {
	configure := &cobra.Command{
		Use: "configure", Short: "Replace [remote] with version 1 JSON from stdin", Args: cobra.NoArgs,
		Long: `Read one JSON object (up to 16 KiB) from stdin and replace [remote].
Supply version 1, url, and optionally certificate (PEM), allow_insecure,
and one of api_key, api_key_file, or credential_provider (command and arguments).
Only accept commands from trusted input. The helper runs as your user.`,
		Example: `  echo '{"version":1,"url":"https://mail.example.test","api_key_file":"remote.key"}' | msgvault remote configure`,
	}
	show := &cobra.Command{Use: "show", Short: "Show saved [remote] settings with the API key hidden", Args: cobra.NoArgs}
	remove := &cobra.Command{Use: "remove", Short: "Remove [remote] from config.toml", Args: cobra.NoArgs, RunE: runRemoteRemove}
	clioutput.BindView(configure, runRemoteConfigure)
	clioutput.BindView(show, runRemoteShow)
	for _, command := range []*cobra.Command{configure, show} {
		command.Flags().Lookup(flagJSON).Usage = "Write settings as JSON"
	}
	remoteCmd.AddCommand(configure, show, remove)
	rootCmd.AddCommand(remoteCmd)
}

// readSavedRemoteConfig reads the config file these commands manage. They
// address the saved default even if runtime overrides are set, and use a
// snapshot so showing settings never resolves a key or starts a helper.
func readSavedRemoteConfig(cmd *cobra.Command) (config.ConfigFile, error) {
	opts := invocationFromCommand(cmd).options
	if opts.remoteName != "" {
		return config.ConfigFile{}, usageErr(cmd, errors.New("remote commands manage [remote] only, omit --remote"))
	}
	return config.ReadConfigFile(config.ConfigPath(opts.cfgFile, opts.homeDir))
}

func runRemoteConfigure(cmd *cobra.Command, _ []string) (clioutput.View, error) {
	snapshot, err := readSavedRemoteConfig(cmd)
	if err != nil {
		return clioutput.View{}, err
	}
	remote, err := readRemote(cmd.InOrStdin())
	if err != nil {
		return clioutput.View{}, usageErr(cmd, err)
	}
	if err := config.EditRemote(snapshot, remote); err != nil {
		return clioutput.View{}, err
	}
	return remoteView(remote), nil
}

func runRemoteShow(cmd *cobra.Command, _ []string) (clioutput.View, error) {
	snapshot, err := readSavedRemoteConfig(cmd)
	if err != nil {
		return clioutput.View{}, err
	}
	var saved struct {
		Remote *config.RemoteConfig `toml:"remote"`
	}
	if err := toml.Unmarshal(snapshot.Content, &saved); err != nil {
		return clioutput.View{}, errors.New("cannot decode saved remote settings")
	}
	if saved.Remote != nil && saved.Remote.URL != "" {
		if _, err := cliauth.RemoteHTTPClient(&config.Config{Remote: *saved.Remote}, http.DefaultClient); err != nil {
			return clioutput.View{}, err
		}
	}
	return remoteView(saved.Remote), nil
}

func runRemoteRemove(cmd *cobra.Command, _ []string) error {
	snapshot, err := readSavedRemoteConfig(cmd)
	if err != nil {
		return err
	}
	if err := config.EditRemote(snapshot, nil); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Default remote removed."); err != nil {
		return fmt.Errorf("write remote removal result: %w", err)
	}
	return nil
}

func readRemote(in io.Reader) (*config.RemoteConfig, error) {
	data, err := io.ReadAll(io.LimitReader(in, credentialprovider.MaxDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read remote settings: %w", err)
	}
	if len(data) > credentialprovider.MaxDocumentBytes {
		return nil, errors.New("remote settings exceed 16 KiB")
	}
	var doc struct {
		Version            int      `json:"version"`
		URL                string   `json:"url"`
		APIKey             string   `json:"api_key"`
		APIKeyFile         string   `json:"api_key_file"`
		Certificate        string   `json:"certificate"`
		CredentialProvider []string `json:"credential_provider"`
		AllowInsecure      bool     `json:"allow_insecure"`
	}
	// Do not include parser diagnostics in errors. The input may contain a key.
	if json.Unmarshal(data, &doc, json.RejectUnknownMembers(true)) != nil || doc.Version != 1 {
		return nil, errors.New("expected one version 1 remote JSON object with valid fields")
	}
	// The JSON decoder maps null to the zero value, which would silently
	// turn off a credential source or a certificate pin.
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	for dec.PeekKind() != 0 {
		token, err := dec.ReadToken()
		if err != nil || token.Kind() == 'n' {
			return nil, errors.New("remote settings cannot contain null")
		}
		if token.Kind() == '"' && dec.StackDepth() == 1 && strings.TrimSpace(token.String()) == "" {
			return nil, errors.New("remote settings cannot contain blank fields")
		}
	}
	if doc.APIKey != "" && doc.APIKeyFile != "" {
		return nil, errors.New("choose either api_key or api_key_file")
	}
	if strings.ContainsFunc(doc.APIKey, unicode.IsControl) || strings.ContainsRune(doc.APIKeyFile, 0) {
		return nil, errors.New("invalid remote API key or key file path")
	}
	r := &config.RemoteConfig{URL: doc.URL, APIKey: doc.APIKey, APIKeyFile: doc.APIKeyFile,
		Certificate: doc.Certificate, CredentialProvider: doc.CredentialProvider, AllowInsecure: doc.AllowInsecure}
	if _, err := cliauth.RemoteHTTPClient(&config.Config{Remote: *r}, http.DefaultClient); err != nil {
		return nil, err
	}
	return r, nil
}

func remoteView(r *config.RemoteConfig) clioutput.View {
	if r == nil || r.URL == "" {
		return clioutput.View{
			JSON: map[string]any{"version": 1, "configured": false},
			Text: func(w io.Writer) error {
				if _, err := fmt.Fprintln(w, "No default remote configured."); err != nil {
					return fmt.Errorf("write remote status: %w", err)
				}
				return nil
			},
		}
	}
	// Use the same explicit set of public fields for both encoders.
	status := struct {
		Version            int                      `json:"version" toml:"-"`
		Configured         bool                     `json:"configured" toml:"-"`
		URL                string                   `json:"url" toml:"url"`
		APIKeySet          bool                     `json:"api_key_set" toml:"api_key_set"`
		APIKeyFile         string                   `json:"api_key_file,omitempty" toml:"api_key_file,omitempty"`
		APIKeyEnv          string                   `json:"api_key_env,omitempty" toml:"api_key_env,omitempty"`
		Certificate        string                   `json:"certificate,omitempty" toml:"certificate,omitempty"`
		CredentialProvider []string                 `json:"credential_provider,omitempty" toml:"credential_provider,omitempty"`
		AllowInsecure      bool                     `json:"allow_insecure" toml:"allow_insecure"`
		Delegation         *config.RemoteDelegation `json:"delegation,omitempty" toml:"delegation,omitempty"`
	}{
		Version: 1, Configured: true, URL: r.URL, APIKeySet: r.APIKey != "",
		APIKeyFile: r.APIKeyFile, APIKeyEnv: r.APIKeyEnv, Certificate: r.Certificate,
		CredentialProvider: r.CredentialProvider, AllowInsecure: r.AllowInsecure, Delegation: r.Delegation,
	}
	return clioutput.View{JSON: status, Text: func(w io.Writer) error {
		if err := toml.NewEncoder(w).Encode(status); err != nil {
			return fmt.Errorf("write remote settings: %w", err)
		}
		return nil
	}}
}
