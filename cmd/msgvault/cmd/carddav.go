package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/carddavcmd"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/textutil"
)

func cardDAVCommands() carddavcmd.Commands {
	return carddavcmd.Commands{
		Open: func(ctx context.Context) (*daemonclient.Client, error) {
			client, _, err := OpenHTTPStore(ctx)
			return client, err
		},
		UsageError:         usageErr,
		ReadPassword:       readCardDAVPassword,
		AuthorizeMicrosoft: authorizeMicrosoftContacts,
		AuthorizeGoogle:    authorizeGoogleContacts,
	}
}

// authorizeMicrosoftContacts signs in for Microsoft Graph contacts. Without
// force, it skips sign-in when a saved token has the contacts scopes and
// still yields an access token.
func authorizeMicrosoftContacts(cmd *cobra.Command, email string, headless, force bool) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if cfg.Microsoft.ClientID == "" {
		return errors.New("[microsoft] client_id is not configured; see the Microsoft 365 setup guide")
	}
	mgr := microsoft.NewGraphContactsManager(cfg.Microsoft.ClientID, microsoftTenantID("", cfg),
		cfg.Microsoft.EffectiveRedirectURI(), cfg.TokensDir(), state.logger)
	if ok, err := mgr.HasScopes(email); !force && err == nil && ok {
		if source, err := mgr.TokenSource(cmd.Context(), email); err == nil {
			if _, err := source(cmd.Context()); err == nil {
				return nil
			}
		}
	}
	if headless {
		mgr.UseDeviceCode()
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Authorizing %s for Microsoft contacts...\n", textutil.SanitizeTerminal(email))
	if err := mgr.Authorize(cmd.Context(), email); err != nil {
		return fmt.Errorf("authorization failed: %w", err)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Microsoft contacts authorized. Token saved to %s.\n", textutil.SanitizeTerminal(mgr.TokenPath(email))); err != nil {
		return fmt.Errorf("write Microsoft authorization result: %w", err)
	}
	return nil
}

func readCardDAVPassword() (string, error) {
	method, promptOut := choosePasswordStrategy(isatty.IsTerminal(os.Stdin.Fd()), isatty.IsCygwinTerminal(os.Stdin.Fd()), isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd()), isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()))
	var password string
	var err error
	switch method {
	case passwordInteractive:
		password, err = readPasswordInteractive("CardDAV password:", promptOut, false)
	case passwordPipe:
		password, err = readPasswordFromPipe(os.Stdin)
	default:
		return "", errors.New("cannot read CardDAV password: no terminal or piped stdin available")
	}
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("CardDAV password must not be empty")
	}
	return password, nil
}

func init() {
	commands := cardDAVCommands()
	rootCmd.AddCommand(commands.Add(), commands.Sync(), commands.Manage())
	personCmd.AddCommand(commands.Person("publish", true), commands.Person("unpublish", false))
}
