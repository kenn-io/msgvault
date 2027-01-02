package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newAddSlackCmd() *cobra.Command {
	return newAddSlackCmdWithClientFactory(func(credentials slack.Credentials) (*slack.Client, error) {
		return slack.NewClientWithCredentials("", credentials)
	})
}

func newAddSlackCmdWithClientFactory(clientFactory func(slack.Credentials) (*slack.Client, error)) *cobra.Command {
	var cookieFile string
	var addSlackTokenFile string
	var noDefaultIdentityAddSlack bool
	cmd := &cobra.Command{
		Use:   "add-slack",
		Short: "Add a Slack workspace as an archive source",
		Long: `Add a Slack workspace as an archive source.

Archives conversations allowed by your Slack user token. A token limited to
public-channel scopes archives all public channels, including ones you have
not joined. Broader tokens archive your channel memberships and DMs.

Use a user token (xoxp-...) from an internal Slack app you create:

  1. https://api.slack.com/apps > Create New App > From scratch, in your
     workspace.
  2. OAuth & Permissions > User Token Scopes, for public channels only:
       channels:history channels:read users:read users:read.email
     To also archive private channels and DMs you belong to, add:
       groups:history groups:read im:history im:read mpim:history mpim:read
     Optional: files:read for downloads; search:read for faster reply discovery.
  3. Install to Workspace, then copy the "User OAuth Token".

Internal apps you create yourself are not subject to Slack's non-Marketplace
rate limits, so backfills run at full speed.

Provide the token via --token-file, the MSGVAULT_SLACK_TOKEN environment
variable, or the interactive prompt.

Alternatively, supply your own browser session token (xoxc-...) together with
its raw d cookie value via --cookie-file or MSGVAULT_SLACK_COOKIE. Browser
sessions archive your channel memberships and DMs, including files and thread
replies, within the account's existing permissions. Session credentials are
not read-only: protect them like a password. The msgvault client uses only
read methods. This unofficial authentication can expire or stop working;
re-run add-slack with a fresh token and cookie when Slack rejects the session.

Without search:read, each sync revisits channel history to find replies on old
threads. search:read can read private conversations through search; files:read
and reactions:read also grant access beyond public-channel messages. Omit them
for a public-channel-only token. Use a fresh app when reducing permissions;
reinstalling an existing app can retain previously granted scopes.

Examples:
  msgvault add-slack
  msgvault add-slack --token-file ~/slack-token.txt
  msgvault add-slack --token-file ~/slack-session.txt --cookie-file ~/slack-cookie.txt
  MSGVAULT_SLACK_TOKEN="xoxp-..." msgvault add-slack`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if sourceRequestFrom(cmd) == nil {
				token, err := readAddSlackToken(cmd, addSlackTokenFile)
				if err != nil {
					return err
				}
				cookie, err := readAddSlackCookie(cookieFile)
				if err != nil {
					return err
				}
				credentials := slack.Credentials{Token: token, Cookie: cookie}
				if err := credentials.Validate(); err != nil {
					return err
				}
				return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, map[string]string{
					clirun.EnvSlackToken:  token,
					clirun.EnvSlackCookie: cookie,
				})
			}

			token := sourceRequestFrom(cmd).credential(clirun.EnvSlackToken)
			if token == "" {
				return errors.New("missing Slack token in daemon subprocess (set MSGVAULT_SLACK_TOKEN)")
			}
			credentials := slack.Credentials{Token: token, Cookie: sourceRequestFrom(cmd).credential(clirun.EnvSlackCookie)}
			if err := credentials.Validate(); err != nil {
				return err
			}
			client, err := clientFactory(credentials)
			if err != nil {
				return err
			}
			auth, err := client.AuthTest(cmd.Context())
			if err != nil {
				return err
			}
			teamDomain := strings.TrimSuffix(strings.TrimPrefix(auth.URL, "https://"), ".slack.com/")
			if err := slack.SaveCredentials(cfg.TokensDir(), auth.TeamID, teamDomain, auth.UserID, credentials); err != nil {
				return fmt.Errorf("save slack token: %w", err)
			}

			s, cleanup, err := registrationStore(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()

			identifier := auth.TeamID + ":" + auth.UserID
			source, err := s.GetOrCreateSourceContext(cmd.Context(), sourceTypeSlack, identifier)
			if err != nil {
				return fmt.Errorf("create source for %s: %w", identifier, err)
			}
			displayName := "Slack " + auth.Team
			if err := updateSourceDisplayNameForRegistration(cmd.Context(), s, source.ID, displayName, state.logger); err != nil {
				return fmt.Errorf("set display name for %s: %w", identifier, err)
			}
			if !noDefaultIdentityAddSlack {
				confirmDefaultSlackIdentity(cmd.Context(), cmd.OutOrStdout(), s, source.ID, auth.TeamID, auth.UserID, state.logger)
			}
			if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
				return fmt.Errorf("post-source-create migrations: %w", err)
			}

			writeAddedSlackWorkspace(cmd.OutOrStdout(), auth.Team, auth.TeamID, identifier)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nYou can now run:")
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  msgvault sync-slack %s\n", auth.TeamID)
			return nil
		},
	}
	cmd.Flags().StringVar(&addSlackTokenFile, "token-file", "", "read the Slack user token from this file")
	cmd.Flags().StringVar(&cookieFile, "cookie-file", "", "read the raw d cookie for an xoxc browser token from this file")
	cmd.Flags().BoolVar(&noDefaultIdentityAddSlack, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}

func writeAddedSlackWorkspace(out io.Writer, team, teamID, identifier string) {
	_, _ = fmt.Fprintf(out, "Added Slack workspace %s (%s) as %s\n",
		textutil.SanitizeTerminal(team), teamID, identifier)
}

func confirmDefaultSlackIdentity(ctx context.Context, out io.Writer, s *store.Store, sourceID int64, teamID, userID string, logger *slog.Logger) {
	account := teamID + ":" + userID
	identityops.ConfirmDefaultIdentity(ctx, out, s, sourceID, account, account, "account-identifier", logger)
}

func readAddSlackCookie(path string) (string, error) {
	if cookie := os.Getenv(clirun.EnvSlackCookie); cookie != "" {
		return cookie, nil
	}
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read Slack cookie file: %w", err)
	}
	cookie := strings.TrimSpace(string(data))
	if cookie == "" {
		return "", errors.New("slack cookie file is empty")
	}
	return cookie, nil
}

// readAddSlackToken resolves the user token: env var, then --token-file,
// then interactive masked prompt / piped stdin.
func readAddSlackToken(cmd *cobra.Command, addSlackTokenFile string) (string, error) {
	if envToken := os.Getenv(clirun.EnvSlackToken); envToken != "" {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Using token from %s environment variable\n", clirun.EnvSlackToken); err != nil {
			return "", fmt.Errorf("write token source notice: %w", err)
		}
		return envToken, nil
	}
	if addSlackTokenFile != "" {
		data, err := os.ReadFile(addSlackTokenFile)
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("token file %s is empty", addSlackTokenFile)
		}
		return token, nil
	}

	prompt := "Slack user token (xoxp-..., from your app's OAuth & Permissions page):"
	method, promptOut := choosePasswordStrategy(
		isatty.IsTerminal(os.Stdin.Fd()),
		isatty.IsCygwinTerminal(os.Stdin.Fd()),
		isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd()),
		isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()),
	)
	switch method {
	case passwordInteractive:
		return readPasswordInteractive(prompt, promptOut, false)
	case passwordNoPrompt:
		return "", errors.New("cannot read token: no terminal available for prompt (try --token-file, piping the token via stdin, or setting MSGVAULT_SLACK_TOKEN)")
	case passwordPipe:
		return readPasswordFromPipe(os.Stdin)
	default:
		return "", errors.New("cannot determine token input method")
	}
}

func init() {
	rootCmd.AddCommand(newAddSlackCmd())
}
