package cmd

import (
	"context"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func gmailSkipsSpamTrash(_ context.Context, cfg *config.Config, _ *store.Store, src *store.Source) (bool, error) {
	for i := len(cfg.Accounts) - 1; i >= 0; i-- {
		account := cfg.Accounts[i]
		if account.SourceType == "gmail" && account.Source == src.Identifier {
			return account.GmailSkipSpamTrash, nil
		}
	}
	return false, nil
}
