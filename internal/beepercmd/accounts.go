// Package beepercmd selects Beeper accounts and reports sync and media backfill results.
package beepercmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
)

const sourceTypeBeeper = "beeper"

// ResolveAccounts selects explicit Beeper account IDs or aliases. With no
// selection it applies the configured account filters to registered sources.
func ResolveAccounts(ctx context.Context, s *store.Store, flagAccounts []string, cfg *config.Config, allowHistoryOnly bool) ([]string, error) {
	sources, err := s.ListSourcesContext(ctx, sourceTypeBeeper)
	if err != nil {
		return nil, fmt.Errorf("list beeper sources: %w", err)
	}
	if len(flagAccounts) > 0 {
		registered := make(map[string]*store.Source, len(sources))
		aliases := make(map[string]*store.Source, len(sources))
		for _, src := range sources {
			registered[src.Identifier] = src
			if src.Alias != "" {
				aliases[strings.ToLower(src.Alias)] = src
			}
		}
		seen := make(map[string]struct{}, len(flagAccounts))
		out := make([]string, 0, len(flagAccounts))
		for _, accountID := range flagAccounts {
			src, ok := registered[accountID]
			if !ok {
				src, ok = aliases[strings.ToLower(accountID)]
			}
			if !ok {
				return nil, fmt.Errorf("beeper account %q is not registered (run 'add-beeper' first)", accountID)
			}
			if src.MergedIntoSourceID != 0 {
				return nil, fmt.Errorf("beeper source %d: %w", src.ID, store.ErrSourceRetired)
			}
			if src.HistoryOnly && !allowHistoryOnly {
				return nil, fmt.Errorf("beeper source %d is history-only; use update-account --source-id %d --history-only=false before syncing", src.ID, src.ID)
			}
			accountID = src.Identifier
			if _, duplicate := seen[accountID]; duplicate {
				continue
			}
			seen[accountID] = struct{}{}
			out = append(out, accountID)
		}
		return out, nil
	}
	var out []string
	if cfg == nil {
		return nil, errors.New("configuration is unavailable")
	}
	for _, src := range sources {
		if (src.HistoryOnly && !allowHistoryOnly) || src.MergedIntoSourceID != 0 {
			continue
		}
		if cfg.Beeper.AccountIncluded(src.Identifier) {
			out = append(out, src.Identifier)
		}
	}
	if len(sources) == 0 {
		return nil, errors.New("no Beeper accounts registered (run 'add-beeper' first)")
	}
	return out, nil
}

// FilterScheduledAccounts leaves accounts that scheduled sync may
// safely import. A source marked by an anchor mismatch stays out of the
// rotation until a manual import verifies it against the current installation.
func FilterScheduledAccounts(
	ctx context.Context,
	s *store.Store,
	accountIDs []string,
) ([]string, error) {
	eligible := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		source, err := s.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, accountID)
		if err != nil {
			return nil, fmt.Errorf("resolve beeper source %q for anchor marker: %w", accountID, err)
		}
		if source.HistoryOnly || source.MergedIntoSourceID != 0 {
			continue
		}
		reason, marked, err := s.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(source.ID))
		if err != nil {
			return nil, err
		}
		if marked {
			slog.Warn("skipping scheduled Beeper sync until manual anchor verification",
				"source_id", source.ID,
				"account", accountID,
				"hint", syncalert.ReanchorHint(source.ID, accountID),
				"reason", reason)
			continue
		}
		eligible = append(eligible, accountID)
	}
	return eligible, nil
}

// ImportOptions builds the config-derived import options shared by the
// CLI and scheduler paths (flag overlays are applied by the CLI caller).
func ImportOptions(accountID string, cfg *config.Config) beeper.ImportOptions {
	policy := cfg.Beeper.MediaPolicy(accountID)
	return beeper.ImportOptions{
		AccountID:      accountID,
		AttachmentsDir: cfg.AttachmentsDir(),
		MaxMediaBytes:  policy.MaxBytes,
		MediaPolicy:    policy,
	}
}
