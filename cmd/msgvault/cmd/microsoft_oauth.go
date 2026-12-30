package cmd

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/store"
)

// oauthPreflightedFlag marks that the frontend CLI already completed the
// browser authorization before proxying, so the daemon subprocess must not
// start another one.
const oauthPreflightedFlag = "oauth-preflighted"

func registerOAuthPreflightedFlag(cmd *cobra.Command) {
	cmd.Flags().Bool(oauthPreflightedFlag, false,
		"Internal: OAuth authorization was already completed by the frontend CLI")
	if err := cmd.Flags().MarkHidden(oauthPreflightedFlag); err != nil {
		panic(err)
	}
}

func oauthPreflighted(cmd *cobra.Command) (bool, error) {
	preflighted, err := cmd.Flags().GetBool(oauthPreflightedFlag)
	if err != nil {
		return false, fmt.Errorf("read --%s flag: %w", oauthPreflightedFlag, err)
	}
	return preflighted, nil
}

func requireMicrosoftOAuthConfig(cfg *config.Config) error {
	if cfg == nil || cfg.Microsoft.ClientID == "" {
		return errors.New("microsoft OAuth not configured\n\n" +
			"Add to your config.toml:\n\n" +
			"  [microsoft]\n" +
			"  client_id = \"your-azure-app-client-id\"\n\n" +
			"See docs for Azure AD app registration setup")
	}
	return nil
}

// microsoftTenantID resolves the tenant, letting a per-command flag
// override the configured default.
func microsoftTenantID(flagTenant string, cfg *config.Config) string {
	if flagTenant != "" {
		return flagTenant
	}
	if cfg == nil {
		return ""
	}
	return cfg.Microsoft.EffectiveTenantID()
}

func microsoftMailApp(cfg *config.Config, name string) (config.MicrosoftConfig, string, error) {
	if cfg == nil {
		return config.MicrosoftConfig{}, "", errors.New("configuration is unavailable")
	}
	app, err := cfg.Microsoft.App(name)
	if err != nil {
		return app, "", err
	}
	dir := cfg.TokensDir()
	if name != "" {
		dir = filepath.Join(dir, "microsoft-apps", fmt.Sprintf("%x", sha256.Sum256([]byte(app.ClientID))))
	}
	return app, dir, nil
}

func newMicrosoftIMAPManager(cfg *config.Config, logger *slog.Logger, src *store.Source) (*microsoft.Manager, error) {
	app, dir, err := microsoftMailApp(cfg, sourceOAuthApp(src))
	if err != nil {
		return nil, err
	}
	return microsoft.NewManager(app.ClientID, app.EffectiveTenantID(), app.EffectiveRedirectURI(), dir, logger), nil
}
