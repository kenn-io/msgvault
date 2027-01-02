package cmd

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/identityops"
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/oauth"
)

func newAddIMAPCmd() *cobra.Command {
	var (
		imapHost                 string
		imapPort                 int
		imapUsername             string
		imapNoTLS                bool
		imapSTARTTLS             bool
		noDefaultIdentityAddImap bool
	)
	cmd := &cobra.Command{
		Use:   "add-imap",
		Short: "Add an IMAP account",
		Long: `Add an IMAP email account using username/password authentication.

By default, connects using implicit TLS (IMAPS, port 993).
Use --starttls for STARTTLS upgrade on port 143.
Use --no-tls for a plain unencrypted connection (not recommended).

You will be prompted to enter your password interactively.
For scripting, pipe the password via stdin or set the environment variable:
  read -s PASS && echo "$PASS" | msgvault add-imap --host ... --username ...
  MSGVAULT_IMAP_PASSWORD="..." msgvault add-imap --host ... --username ...

Security note: Your password is stored on disk with restricted file
permissions (0600). For stronger security, use an app-specific password
instead of your primary account password.

Examples:
  msgvault add-imap --host imap.example.com --username user@example.com
  msgvault add-imap --host mail.example.com --port 993 --username user@example.com
  msgvault add-imap --host mail.example.com --username user@example.com --starttls
  msgvault add-imap --host mail.example.com --username user@example.com --no-tls`,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			logger := state.logger
			if imapHost == "" {
				return usageErr(cmd, errors.New("--host is required"))
			}
			if imapUsername == "" {
				return usageErr(cmd, errors.New("--username is required"))
			}
			if imapNoTLS && imapSTARTTLS {
				return usageErr(cmd, errors.New("--no-tls and --starttls are mutually exclusive"))
			}
			if sourceRequestFrom(cmd) == nil {
				password, err := readAddIMAPPassword(cmd, imapUsername, imapHost)
				if err != nil {
					return err
				}
				return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, map[string]string{
					clirun.EnvIMAPPassword: password,
				})
			}

			// Build IMAP config
			imapCfg := &imapclient.Config{
				Host:     imapHost,
				Port:     imapPort,
				TLS:      !imapNoTLS && !imapSTARTTLS,
				STARTTLS: imapSTARTTLS,
				Username: imapUsername,
			}

			password := sourceRequestFrom(cmd).credential(clirun.EnvIMAPPassword)
			if password == "" {
				return errors.New("missing IMAP password")
			}

			// Test connection
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Testing connection to %s...\n", imapCfg.Addr())
			profile, err := func() (*gmail.Profile, error) {
				imapClient := imapclient.NewClient(imapCfg, password, imapclient.WithLogger(logger))
				defer func() { _ = imapClient.Close() }()
				return imapClient.GetProfile(cmd.Context())
			}()
			if err != nil {
				if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "dial" {
					return withHint(fmt.Errorf("couldn't reach mail server %s: %w", imapCfg.Addr(), err),
						"check the server name and port")
				}
				if recordErr, ok := errors.AsType[tls.RecordHeaderError](err); imapCfg.TLS && ok && recordErr.Conn != nil {
					return withHint(fmt.Errorf("connection test failed: %w", err),
						"check that the Security choice and port match your mail server's settings")
				}
				return fmt.Errorf("connection test failed: %w", err)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Connected successfully as %s\n", profile.EmailAddress); err != nil {
				return fmt.Errorf("report IMAP connection: %w", err)
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}

			s, cleanup, err := registrationStore(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()

			// Build identifier and save credentials
			identifier := imapCfg.Identifier()

			if err := imapclient.SaveCredentials(cfg.TokensDir(), identifier, password); err != nil {
				return fmt.Errorf("save credentials: %w", err)
			}

			// Create source record
			source, err := s.GetOrCreateSourceContext(cmd.Context(), sourceTypeIMAP, identifier)
			if err != nil {
				return fmt.Errorf("create source: %w", err)
			}

			// Store config JSON
			cfgJSON, err := imapCfg.ToJSON()
			if err != nil {
				return fmt.Errorf("serialize config: %w", err)
			}
			if err := s.UpdateSourceSyncConfig(cmd.Context(), source.ID, cfgJSON); err != nil {
				return fmt.Errorf("store config: %w", err)
			}

			// Set display name from username
			if err := updateSourceDisplayNameForRegistration(cmd.Context(), s, source.ID, imapUsername, logger); err != nil {
				return fmt.Errorf("set display name: %w", err)
			}

			// Auto-default-identity must run BEFORE the legacy migration
			// retry — see comment in account_identity.go.
			if err := setDefaultIdentityOptOut(cmd.Context(), cmd, s, source, noDefaultIdentityAddImap); err != nil {
				return err
			}
			if !noDefaultIdentityAddImap {
				identityops.ConfirmDefaultIdentity(cmd.Context(), cmd.OutOrStdout(), s, source.ID, imapUsername, imapUsername, "account-identifier", state.logger)
			}
			if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
				return fmt.Errorf("post-source-create migrations: %w", err)
			}

			if err := printMailAccountResult(cmd, source.ID, source.Identifier); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nIMAP account added successfully!\n")
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Identifier: %s\n", identifier)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Note: Password stored on disk at %s\n", imapclient.CredentialsPath(cfg.TokensDir(), identifier))
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "You can now run:")
			oauth.PrintHeadlessCommand(cmd.OutOrStdout(), oauth.HeadlessSyncArgs("sync-full", identifier)...)

			return nil
		},
	}
	registerMailAccountResultFlag(cmd)
	cmd.Flags().StringVar(&imapHost, "host", "", "IMAP server hostname (required)")
	cmd.Flags().IntVar(&imapPort, "port", 0, "IMAP server port (default: 993 for TLS, 143 otherwise; matches defaults in internal/microsoft/imap package)")
	cmd.Flags().StringVar(&imapUsername, "username", "", "IMAP username / email address (required)")
	cmd.Flags().BoolVar(&imapNoTLS, "no-tls", false, "Disable TLS (plain connection, not recommended)")
	cmd.Flags().BoolVar(&imapSTARTTLS, "starttls", false, "Use STARTTLS instead of implicit TLS")
	cmd.Flags().BoolVar(&noDefaultIdentityAddImap, "no-default-identity", false, savedDefaultIdentityHelp)
	return cmd
}

func readAddIMAPPassword(cmd *cobra.Command, imapUsername, imapHost string) (string, error) {
	if envPass := os.Getenv(clirun.EnvIMAPPassword); envPass != "" {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Using password from %s environment variable\n", clirun.EnvIMAPPassword); err != nil {
			return "", fmt.Errorf("write password source notice: %w", err)
		}
		return envPass, nil
	}

	prompt := fmt.Sprintf("Password for %s@%s:", imapUsername, imapHost)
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
		return "", errors.New("cannot read password: no terminal available for prompt (try piping the password via stdin or setting MSGVAULT_IMAP_PASSWORD)")
	case passwordPipe:
		return readPasswordFromPipe(os.Stdin)
	default:
		return "", errors.New("cannot determine password input method")
	}
}

func init() {
	rootCmd.AddCommand(newAddIMAPCmd())
}
