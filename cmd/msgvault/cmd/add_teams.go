package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/microsoft"
)

var (
	teamsHeadless             bool
	teamsTenantID             string
	noDefaultIdentityAddTeams bool
)

func newAddTeamsCmd() *cobra.Command {
	cmd := newAddTeamsLocalCmd()
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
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
// process before proxying, so the daemon subprocess never opens a browser
// or waits on human consent while holding the operation gate.
func preflightAddTeamsAuthorize(cmd *cobra.Command, email string) error {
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
		microsoftTenantID(teamsTenantID, cfg),
		cfg.Microsoft.EffectiveRedirectURI(),
		cfg.TokensDir(),
		logger,
	)
	if teamsHeadless {
		mgr.UseDeviceCode()
	}
	fmt.Printf("Authorizing %s with Microsoft Teams...\n", email)
	if err := mgr.Authorize(cmd.Context(), email); err != nil {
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
	cmd.Flags().StringVar(&teamsTenantID, "tenant", "",
		"Azure AD tenant ID (default: \"common\" for multi-tenant)")
	cmd.Flags().BoolVar(&noDefaultIdentityAddTeams, "no-default-identity", false, savedDefaultIdentityHelp)
	cmd.Flags().BoolVar(&teamsHeadless, "headless", false,
		"Sign in with a device code instead of a local browser")
	registerOAuthPreflightedFlag(cmd)
	return cmd
}

func runAddTeamsLocal(cmd *cobra.Command, args []string) error {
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
			microsoftTenantID(teamsTenantID, cfg),
			cfg.Microsoft.EffectiveRedirectURI(),
			cfg.TokensDir(),
			logger,
		)
		if teamsHeadless {
			mgr.UseDeviceCode()
		}
		fmt.Printf("Authorizing %s with Microsoft Teams...\n", email)
		if err := mgr.Authorize(cmd.Context(), email); err != nil {
			return fmt.Errorf("authorize Teams: %w", err)
		}
	}

	s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()

	source, err := s.GetOrCreateSource(sourceTypeTeams, email)
	if err != nil {
		return fmt.Errorf("create source: %w", err)
	}
	if err := updateSourceDisplayNameForRegistration(s, source.ID, email, state.logger); err != nil {
		return fmt.Errorf("set display name: %w", err)
	}

	if err := setDefaultIdentityOptOut(cmd.Context(), cmd, s, source, noDefaultIdentityAddTeams); err != nil {
		return err
	}
	if !noDefaultIdentityAddTeams {
		identityops.ConfirmDefaultIdentity(cmd.Context(), cmd.OutOrStdout(), s, source.ID, email, email, "account-identifier", state.logger)
	}
	if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	fmt.Printf("\nMicrosoft Teams account authorized successfully!\n")
	fmt.Printf("  Email: %s\n", email)
	fmt.Println()
	fmt.Println("You can now run:")
	fmt.Printf("  msgvault sync-teams %s\n", email)

	return nil
}

func init() {
	rootCmd.AddCommand(newAddTeamsCmd())
}
