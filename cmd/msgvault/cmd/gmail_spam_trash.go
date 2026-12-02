package cmd

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func gmailSkipsSpamTrash(ctx context.Context, cfg *config.Config, s *store.Store, src *store.Source) (bool, error) {
	for i := len(cfg.Accounts) - 1; i >= 0; i-- {
		account := cfg.Accounts[i]
		if account.SourceType == "gmail" && account.Source == src.Identifier {
			return account.GmailSkipSpamTrash, nil
		}
		// Remove with the startup conversion after the second tagged release containing source-bound schedules.
		if account.SourceType == "" && account.Source == "" {
			matches, _, err := findScheduledSyncSources(ctx, s, account.Email)
			if err != nil {
				return false, fmt.Errorf("resolve account %q: %w", account.Email, err)
			}
			for _, match := range matches {
				if match.ID == src.ID || (match.SourceType == "" || match.SourceType == sourceTypeGmail) && (src.SourceType == "" || src.SourceType == sourceTypeGmail) && strings.EqualFold(match.Identifier, src.Identifier) {
					return account.GmailSkipSpamTrash, nil
				}
			}
		}
	}
	return false, nil
}
