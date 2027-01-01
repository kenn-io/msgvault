package applejob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

const sourceTypeAppleMessages = "apple_messages"

// ResolveIMessageSource finds or creates the apple_messages source.
// Among non-"local" sources, prefers the one with the highest ID
// (most recently created), which is more likely in active use.
func ResolveIMessageSource(ctx context.Context, s *store.Store) (*store.Source, error) {
	// Finish source selection once the local database has opened, as in the manual import.
	ctx = context.WithoutCancel(ctx)
	sources, err := s.ListSourcesContext(ctx, sourceTypeAppleMessages)
	if err != nil {
		return nil, err
	}
	if src := store.SelectImessageSource(sources); src != nil {
		return src, nil
	}
	return s.GetOrCreateSourceContext(ctx, sourceTypeAppleMessages, "local")
}

// ImportIMessage preserves partial progress even when an import fails.
func ImportIMessage(ctx context.Context, s *store.Store, client *imessage.Client, sourceID int64) (summary *imessage.ImportSummary, err error) {
	err = s.OwnImport(ctx, func(ctx context.Context) error {
		var err error
		summary, err = importIMessage(ctx, s, client, sourceID)
		return err
	})
	return summary, err
}

func importIMessage(ctx context.Context, s *store.Store, client *imessage.Client, sourceID int64) (summary *imessage.ImportSummary, retErr error) {
	syncID, err := s.StartSyncContext(ctx, sourceID, "imessage_import")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	scoped := s.ScopedToSync(sourceID, syncID)
	// The run record stays complete after cancellation.
	recordCtx := context.WithoutCancel(ctx)
	record := func(sum imessage.ImportSummary) error {
		return scoped.UpdateSyncCheckpointContext(recordCtx, syncID, imessageCheckpoint(sum))
	}
	defer func() {
		if summary != nil {
			recordUnreadable(ctx, scoped, syncID, summary.Unreadable)
			if err := record(*summary); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("record sync progress: %w", err))
			}
		}
		if retErr != nil && !importer.OnlyErrorsOf(retErr, imessage.ErrAttachmentImport) {
			if summary != nil {
				retErr = errors.Join(retErr, scoped.FailSyncWithCheckpointContext(recordCtx, syncID, retErr.Error(), imessageCheckpoint(*summary)))
			} else {
				retErr = errors.Join(retErr, scoped.FailSyncContext(recordCtx, syncID, retErr.Error()))
			}
			return
		}
		if err := scoped.CompleteSyncAndPreserveSourceCursorContext(recordCtx, syncID, sourceID, ""); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("complete sync: %w", err))
		}
	}()
	return client.ImportWithProgress(ctx, scoped, sourceID, func(sum imessage.ImportSummary) {
		_ = record(sum)
	})
}

func recordUnreadable(ctx context.Context, s *store.Store, syncID int64, items []imessage.UnreadableMessage) {
	// Preserve run details even when the import was canceled.
	ctx = context.WithoutCancel(ctx)
	for _, item := range items {
		message := "Couldn't read the text of a message"
		if item.ChatName != "" {
			message += " in " + item.ChatName
		}
		if !item.Date.IsZero() {
			message += " on " + item.Date.Local().Format("2006-01-02")
		}
		if err := s.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: strconv.FormatInt(item.RowID, 10),
			Phase: "ingest", Status: store.SyncRunItemStatusError,
			ErrorKind: "imessage_text_unreadable", ErrorMessage: message,
		}); err != nil {
			slog.WarnContext(ctx, "failed to record unreadable message", "error", err)
		}
	}
}

func imessageCheckpoint(sum imessage.ImportSummary) *store.Checkpoint {
	return &store.Checkpoint{
		MessagesProcessed: int64(sum.MessagesImported + sum.Skipped),
		MessagesAdded:     int64(sum.MessagesAdded),
		MessagesUpdated:   int64(sum.MessagesUpdated),
		ErrorsCount:       int64(sum.Errors()),
	}
}
