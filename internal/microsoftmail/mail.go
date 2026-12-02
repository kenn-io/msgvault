package microsoftmail

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
)

func App(cfg *config.Config, name string) (config.MicrosoftConfig, string, error) {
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

func Accounts(sources []*store.Source) []daemonclient.CLIAccount {
	accounts := make([]daemonclient.CLIAccount, 0, len(sources))
	for _, src := range sources {
		account := daemonclient.CLIAccount{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier, MergedIntoSourceID: src.MergedIntoSourceID}
		if src.OAuthApp.Valid {
			account.OAuthApp = src.OAuthApp.String
		}
		if src.SyncConfig.Valid {
			if cfg, err := imapclient.ConfigFromJSON(src.SyncConfig.String); err == nil {
				account.AuthMethod = string(cfg.EffectiveAuthMethod())
			}
		}
		accounts = append(accounts, account)
	}
	return accounts
}

func preferExactAccounts(accounts []daemonclient.CLIAccount, email string, graph bool) []daemonclient.CLIAccount {
	var exact bool
	for _, account := range accounts {
		match, _ := MatchesAccount(account, email, graph)
		if account.MergedIntoSourceID == 0 && match && accountMailbox(account, graph) == email {
			exact = true
			break
		}
	}
	if !exact {
		return accounts
	}
	filtered := make([]daemonclient.CLIAccount, 0, len(accounts))
	for _, account := range accounts {
		match, _ := MatchesAccount(account, email, graph)
		if match && accountMailbox(account, graph) != email {
			continue
		}
		filtered = append(filtered, account)
	}
	return filtered
}

func accountMailbox(account daemonclient.CLIAccount, graph bool) string {
	if graph {
		return account.Identifier
	}
	cfg, _ := imapclient.ParseIdentifier(account.Identifier)
	return cfg.Username
}

func SelectAccount(accounts []daemonclient.CLIAccount, email string, graph bool) (*daemonclient.CLIAccount, bool, error) {
	var selected *daemonclient.CLIAccount
	unknown := false
	retired := false
	for _, account := range preferExactAccounts(accounts, email, graph) {
		if account.MergedIntoSourceID != 0 {
			match, undetermined := MatchesAccount(account, email, graph)
			retired = retired || match || undetermined || (!graph && IsPasswordConflict(account, email))
			continue
		}
		if !graph && IsPasswordConflict(account, email) {
			return nil, false, fmt.Errorf("an Outlook IMAP account for %s already uses password authentication; remove or change that account before adding Microsoft OAuth", email)
		}
		match, undetermined := MatchesAccount(account, email, graph)
		if match {
			if selected != nil {
				return nil, false, fmt.Errorf("multiple Microsoft mail sources match %s; find its ID with list-accounts --json and choose it with --source-id", email)
			}
			selected = &account
		}
		unknown = unknown || undetermined
	}
	if selected == nil && retired {
		return nil, false, fmt.Errorf("microsoft mail source for %s: %w", email, store.ErrSourceRetired)
	}
	return selected, unknown, nil
}

func MatchesAccount(account daemonclient.CLIAccount, email string, graph bool) (bool, bool) {
	if graph {
		return account.Type == "msmail" && strings.EqualFold(account.Identifier, email), false
	}
	if account.Type != "imap" {
		return false, false
	}
	parsed, err := imapclient.ParseIdentifier(account.Identifier)
	if err != nil || !parsed.TLS || parsed.Port != 993 || !strings.EqualFold(parsed.Username, email) || (!strings.EqualFold(parsed.Host, "outlook.office365.com") && !strings.EqualFold(parsed.Host, "outlook.office.com")) {
		return false, false
	}
	return account.AuthMethod == string(imapclient.AuthXOAuth2), account.AuthMethod != string(imapclient.AuthXOAuth2) && account.AuthMethod != string(imapclient.AuthPassword)
}

func IsPasswordConflict(account daemonclient.CLIAccount, email string) bool {
	if account.Type != "imap" || account.AuthMethod != string(imapclient.AuthPassword) {
		return false
	}
	cfg, err := imapclient.ParseIdentifier(account.Identifier)
	return err == nil && cfg.TLS && cfg.Port == 993 && strings.EqualFold(cfg.Username, email) && (strings.EqualFold(cfg.Host, "outlook.office365.com") || strings.EqualFold(cfg.Host, "outlook.office.com"))
}
