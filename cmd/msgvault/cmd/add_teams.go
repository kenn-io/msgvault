package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/microsoft"
)

type addTeamsOptions struct {
	headless          bool
	tenantID          string
	noDefaultIdentity bool
}

func addTeamsOptionsFrom(cmd *cobra.Command) addTeamsOptions {
	flags := cmd.Flags()
	return addTeamsOptions{
		tenantID:          invocationStringFlag(flags, "tenant"),
		noDefaultIdentity: invocationBoolFlag(flags, "no-default-identity"),
		headless:          invocationBoolFlag(flags, "headless"),
	}
}

func newAddTeamsCmd() *cobra.Command {
	cmd := newAddTeamsLocalCmd()
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if sourceRequestFrom(cmd) == nil {
			if err := preflightAddTeamsAuthorize(cmd, args[0]); err != nil {
				return err
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runAddTeamsLocal(cmd, args)
	}
	return cmd
}

// preflightAddTeamsAuthorize runs the Microsoft browser flow in this
// process before proxying, so the daemon never opens a browser
// or waits on human consent while holding the operation gate.
func preflightAddTeamsAuthorize(cmd *cobra.Command, email string) error {
	opts := addTeamsOptionsFrom(cmd)
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	if IsRemoteMode(state) {
		// Tokens live on the remote host; authorization must happen there.
		return nil
	}
	if err := requireMicrosoftOAuthConfig(cfg); err != nil {
		return err
	}
	mgr := microsoft.NewGraphManager(
		cfg.Microsoft.ClientID,
		microsoftTenantID(opts.tenantID, cfg),
		cfg.Microsoft.EffectiveRedirectURI(),
		cfg.TokensDir(),
		logger,
	)
	if opts.headless {
		mgr.UseDeviceCode()
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Authorizing %s with Microsoft Teams...\n", email)
	if err := mgr.AuthorizeWithOutput(cmd.Context(), email, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
		return fmt.Errorf("authorize Teams: %w", err)
	}
	if err := cmd.Flags().Set(oauthPreflightedFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after authorization: %w", oauthPreflightedFlag, err)
	}
	return nil
}

func newAddTeamsLocalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add-teams <email>",
		Short: "Authorize Microsoft Teams (delegated Graph) for an account",
		Long: `Authorize a Microsoft Teams account using OAuth2 (delegated Graph API).

This opens a browser for Microsoft authorization (or, with --headless, prints a
device code to enter on any device), then stores the token for
Teams message ingestion.

Requires a [microsoft] section in config.toml with your Azure AD app's client_id.
See the docs for Azure AD app registration setup.

Examples:
  msgvault add-teams user@company.com
  msgvault add-teams user@company.com --headless
  msgvault add-teams user@company.com --tenant my-tenant-id`,
		Args: cobra.ExactArgs(1),
		RunE: runAddTeamsLocal,
	}
	cmd.Flags().String("tenant", "",
		"Azure AD tenant ID (default: \"common\" for multi-tenant)")
	cmd.Flags().Bool("no-default-identity", false, savedDefaultIdentityHelp)
	cmd.Flags().Bool("headless", false,
		"Sign in with a device code instead of a local browser")
	registerOAuthPreflightedFlag(cmd)
	return cmd
}

func runAddTeamsLocal(cmd *cobra.Command, args []string) error {
	opts := addTeamsOptionsFrom(cmd)
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	email := args[0]

	if err := requireMicrosoftOAuthConfig(cfg); err != nil {
		return err
	}

	preflighted, err := oauthPreflighted(cmd)
	if err != nil {
		return err
	}
	if !preflighted {
		mgr := microsoft.NewGraphManager(
			cfg.Microsoft.ClientID,
			microsoftTenantID(opts.tenantID, cfg),
			cfg.Microsoft.EffectiveRedirectURI(),
			cfg.TokensDir(),
			logger,
		)
		if opts.headless {
			mgr.UseDeviceCode()
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Authorizing %s with Microsoft Teams...\n", email)
		if err := mgr.AuthorizeWithOutput(cmd.Context(), email, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
			return fmt.Errorf("authorize Teams: %w", err)
		}
	}

	s, cleanup, err := registrationStore(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()

	source, err := s.GetOrCreateSourceContext(cmd.Context(), sourceTypeTeams, email)
	if err != nil {
		return fmt.Errorf("create source: %w", err)
	}
	if err := updateSourceDisplayNameForRegistration(cmd.Context(), s, source.ID, email, state.logger); err != nil {
		return fmt.Errorf("set display name: %w", err)
	}

	if err := setDefaultIdentityOptOut(cmd.Context(), cmd, s, source, opts.noDefaultIdentity); err != nil {
		return err
	}
	if !opts.noDefaultIdentity {
		identityops.ConfirmDefaultIdentity(cmd.Context(), cmd.OutOrStdout(), s, source.ID, email, email, "account-identifier", state.logger)
	}
	if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nMicrosoft Teams account authorized successfully!\n")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Email: %s\n", email)
	_, _ = fmt.Fprintln(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "You can now run:")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  msgvault sync-teams %s\n", email)

	return nil
}

func init() {
	rootCmd.AddCommand(newAddTeamsCmd())
}
