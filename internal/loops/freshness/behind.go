package freshness

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// LoopBehindSource identifies an account whose newer messages may be missing.
type LoopBehindSource struct {
	SourceID     int64      `json:"source_id,omitempty" doc:"Omitted until a sync has saved the account in the archive"`
	SourceType   string     `json:"source_type"`
	Identifier   string     `json:"identifier" doc:"The account, or the name of its sync job if no account is saved yet"`
	DisplayName  string     `json:"display_name,omitempty"`
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty" doc:"When a message sync last completed, or omitted if none has. A partial sync counts, and so does a manual SMS import of calls only."`
	Hint         string     `json:"hint" doc:"What to run or where to look, or why the first sync failed"`
}

// SourceStore reads the account list and its sync history.
type SourceStore interface {
	ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
	LastSourceSyncsContext(ctx context.Context) (map[int64]time.Time, error)
}

// behindAfter leaves a daily sync half a day to finish before its account is named.
const behindAfter = 36 * time.Hour

// Behind returns the accounts msgvault should be syncing that may be missing
// recent messages. scheduled reports which sources have an enabled schedule, and
// the scheduled ones that are missing from the archive.
func Behind(ctx context.Context, st SourceStore, cfg *config.Config, now time.Time,
	scheduled func(context.Context, []*store.Source) (syncing map[int64]bool, missing []LoopBehindSource, err error),
) ([]LoopBehindSource, error) {
	sources, err := st.ListSourcesContext(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	syncs, err := st.LastSourceSyncsContext(ctx)
	if err != nil {
		return nil, err
	}
	syncing, missing, err := scheduled(ctx, sources)
	if err != nil {
		return nil, fmt.Errorf("read sync schedules: %w", err)
	}
	out := []LoopBehindSource{}
	for _, src := range sources {
		last, synced := syncs[src.ID]
		if !syncing[src.ID] || src.HistoryOnly || src.MergedIntoSourceID != 0 ||
			cfg.SourceFilterReason(src.SourceType, src.Identifier) != "" ||
			!feedsLoops(cfg, src.SourceType, src.Identifier) || !last.Before(now.Add(-behindAfter)) {
			continue
		}
		item := LoopBehindSource{
			SourceID: src.ID, SourceType: src.SourceType, Identifier: src.Identifier,
			DisplayName: src.DisplayName.String, Hint: loopSyncHint(src, !synced),
		}
		if synced {
			item.LastSyncedAt = &last
		}
		out = append(out, item)
	}
	for _, src := range missing {
		if feedsLoops(cfg, src.SourceType, src.Identifier) {
			out = append(out, src)
		}
	}
	return out, nil
}

// feedsLoops reports whether a scheduled source brings in messages that can
// start or clear a loop.
func feedsLoops(cfg *config.Config, sourceType, identifier string) bool {
	switch sourceType {
	case "gmail", "imap", "msmail", "teams", "slack", "beeper", "matrix", "inline", "telegram_sync",
		"chatwoot", "apple_messages", "facebook_messages", "instagram_messages", "whatsapp":
		return true
	case "synctech_sms":
		return slices.ContainsFunc(cfg.ScheduledSynctechSMSSources(), func(sms config.SynctechSMSSource) bool {
			return sms.OwnerPhone == identifier && (sms.IncludeSMS || sms.IncludeMMS)
		})
	}
	return false
}

func loopSyncHint(src *store.Source, never bool) string {
	command := "sync"
	switch src.SourceType {
	case "gmail":
		if src.SyncCursor.String == "" {
			command = "sync-full"
		}
	case "imap":
		if never {
			command = "sync-full"
		}
	case "msmail":
	default:
		return "Check msgvault's Sources page."
	}
	return fmt.Sprintf("Run 'msgvault %s --source-id %d'.", command, src.ID)
}
