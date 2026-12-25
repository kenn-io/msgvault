package freshness

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/store"
)

// LoopBehindSource identifies an account whose newer messages may be missing.
type LoopBehindSource struct {
	SourceID     int64      `json:"source_id"`
	SourceType   string     `json:"source_type"`
	Identifier   string     `json:"identifier"`
	DisplayName  string     `json:"display_name,omitempty"`
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty" doc:"When messages last synced successfully; omitted if they never have"`
	Hint         string     `json:"hint" doc:"What to run or where to look"`
}

// SourceStore reads the account list and its sync history.
type SourceStore interface {
	ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
	LastSourceSyncsContext(ctx context.Context) (map[int64]store.SourceSync, error)
}

// Behind returns accounts that may be missing recent messages.
// Freshness is advisory. A status lookup failure must not hide open loops.
func Behind(ctx context.Context, st SourceStore, cfg *config.Config, logger *slog.Logger, now time.Time,
	schedulable func(*store.Source, []*store.Source) bool,
) []LoopBehindSource {
	out := []LoopBehindSource{}
	if st == nil {
		return out
	}
	sources, err := st.ListSourcesContext(ctx, "")
	if err != nil {
		logger.Warn("failed to list sources for open loops", "error", err)
		return out
	}
	syncs, err := st.LastSourceSyncsContext(ctx)
	if err != nil {
		logger.Warn("failed to read sync times for open loops", "error", err)
		return out
	}
	for _, src := range sources {
		sync := syncs[src.ID]
		if src.HistoryOnly || src.MergedIntoSourceID != 0 || !sync.LastSuccessAt.Before(now.Add(-loops.ReplyOwedAfter)) {
			continue
		}
		if !schedulable(src, sources) || !loopSource(cfg, src, sync) {
			continue
		}
		item := LoopBehindSource{
			SourceID: src.ID, SourceType: src.SourceType, Identifier: src.Identifier,
			DisplayName: src.DisplayName.String, Hint: loopSyncHint(src, sync.LastSuccessAt.IsZero()),
		}
		if !sync.LastSuccessAt.IsZero() {
			item.LastSyncedAt = &sync.LastSuccessAt
		}
		out = append(out, item)
	}
	return out
}

func loopSource(cfg *config.Config, src *store.Source, sync store.SourceSync) bool {
	switch src.SourceType {
	case "gmail", "imap", "msmail", "teams", "slack", "beeper", "matrix",
		"inline", "telegram_sync", "chatwoot", "apple_messages", "facebook_messages", "instagram_messages":
		return sync.HasRun || !sync.HasImport
	case "whatsapp":
		return sync.HasRun || slices.ContainsFunc(cfg.WhatsAppApple, func(a config.WhatsAppAppleSource) bool {
			return a.Enabled && a.Phone == src.Identifier
		})
	case "synctech_sms":
		for _, sms := range cfg.SynctechSMS.Sources {
			if sms.Enabled && (sms.IncludeSMS || sms.IncludeMMS) && sms.OwnerPhone == src.Identifier {
				return true
			}
		}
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
