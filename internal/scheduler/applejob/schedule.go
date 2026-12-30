// Package applejob runs scheduled imports from local Apple message databases.
package applejob

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/whatsapp"
)

// Runtime supplies the daemon logger and post-source identity migration.
type Runtime struct {
	Logger  *slog.Logger
	Migrate func(context.Context, *store.Store) error
}

func (r Runtime) RunWhatsApp(ctx context.Context, s *store.Store, src config.WhatsAppAppleSource, path string) error {
	opts := whatsapp.DefaultOptions()
	opts.Phone = src.Phone
	opts.DisplayName = src.DisplayName
	existing, _ := s.GetSourceByTypeAndIdentifier(ctx, "whatsapp", src.Phone)
	previousRunID := latestSyncRunID(ctx, s, existing)
	var summary *whatsapp.ImportSummary
	err := s.OwnImport(ctx, func(ctx context.Context) error {
		var err error
		summary, err = whatsapp.NewImporter(s, scheduledWhatsAppProgress{logger: r.Logger, source: src.Name}).Import(ctx, path, opts)
		return err
	})
	if err != nil {
		err = fmt.Errorf("whatsapp apple source %q: %w", src.Name, err)
		recordNotStartedAttempt(ctx, s, existing, previousRunID, err, r.Logger)
		return err
	}
	// The import committed; record its owner and finish the migration even
	// when a stop request arrives now.
	post := context.WithoutCancel(ctx)
	identityops.ConfirmDefaultIdentity(post, io.Discard, s, summary.SourceID, src.Phone, src.Phone, "phone-e164", r.Logger)
	if err := r.Migrate(post, s); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	r.Logger.Info("whatsapp apple import finished", "source", src.Name, "added", summary.MessagesAdded, "updated", summary.MessagesUpdated, "skipped", summary.MessagesSkipped)
	return nil
}

func (r Runtime) RunIMessage(ctx context.Context, s *store.Store, path, today string, opts ...imessage.ClientOption) error {
	var existing *store.Source
	if sources, err := s.ListSourcesContext(ctx, sourceTypeAppleMessages); err == nil {
		existing = store.SelectImessageSource(sources)
	}
	client, err := imessage.NewClient(ctx, path, opts...)
	if err != nil {
		err = fmt.Errorf("open iMessage database: %w", err)
		recordNotStartedAttempt(ctx, s, existing, latestSyncRunID(ctx, s, existing), err, r.Logger)
		return err
	}
	defer func() { _ = client.Close() }()
	src, err := ResolveIMessageSource(ctx, s)
	if err != nil {
		return fmt.Errorf("get or create source: %w", err)
	}
	var cursor imessage.SyncCursor
	var hasCursor bool
	if src.SyncCursor.Valid {
		parsed, ok, parseErr := imessage.ParseSyncCursor(src.SyncCursor.String)
		if parseErr != nil {
			recordNotStartedAttempt(ctx, s, src, latestSyncRunID(ctx, s, src), parseErr, r.Logger)
			return parseErr
		}
		cursor, hasCursor = parsed, ok
	}
	if hasCursor && cursor.Version == imessage.CursorVersion && cursor.FullReadDay == today && cursor.ROWID > 0 {
		client.ResumeAfter(ctx, cursor.ROWID, cursor.GUID)
	}
	if err := r.Migrate(ctx, s); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	summary, err := ImportIMessage(ctx, s, client, src.ID)
	if err == nil && summary.Errors() == 0 && summary.FirstROWID > 0 {
		next := imessage.SyncCursor{
			Version:     imessage.CursorVersion,
			FullReadDay: today,
			ROWID:       summary.LastROWID,
			GUID:        summary.LastGUID,
			FirstROWID:  summary.FirstROWID,
			FirstGUID:   summary.FirstGUID,
		}
		// An overlap with archived payloads proves the check compared something; anchor
		// matches alone must not stand in for it. A run that wrote advances the archive
		// revision past the one saved here, so its evidence expires on its own.
		if summary.ArchiveMatched > 0 && summary.ArchiveRevisionKnown {
			next.CheckedDigest = summary.CheckedDigest
			next.ArchiveRevision = summary.ArchiveRevision
		}
		encoded, marshalErr := json.Marshal(next)
		if marshalErr == nil {
			// Save the completed import even if a stop request arrived.
			marshalErr = s.UpdateSourceSyncState(context.WithoutCancel(ctx), src.ID, string(encoded))
		}
		if marshalErr != nil {
			r.Logger.Warn("could not save iMessage cursor", "error", marshalErr)
		}
	}
	if importer.OnlyErrorsOf(err, imessage.ErrAttachmentImport) {
		r.Logger.Warn("imessage attachment import warning", "error", err)
	} else if err != nil {
		return fmt.Errorf("imessage import: %w", err)
	}
	r.Logger.Info("imessage import finished", "imported", summary.MessagesImported, "added", summary.MessagesAdded, "updated", summary.MessagesUpdated)
	// The import committed; refresh titles even when a stop request arrives now.
	if count, err := s.RetitleImessageChats(context.WithoutCancel(ctx)); err != nil {
		r.Logger.Warn("could not refresh iMessage chat titles", "error", err)
	} else if count > 0 {
		r.Logger.Info("imessage chat titles refreshed", "count", count)
	}
	return nil
}

// scheduledWhatsAppProgress keeps importer warnings visible in daemon logs.
type scheduledWhatsAppProgress struct {
	whatsapp.NullProgress

	logger *slog.Logger
	source string
}

func (p scheduledWhatsAppProgress) OnError(err error) {
	p.logger.Warn("whatsapp apple import warning", "source", p.source, "error", err)
}

// latestSyncRunID returns the newest run recorded for src, or 0 when src is
// nil or has none.
func latestSyncRunID(ctx context.Context, s *store.Store, src *store.Source) int64 {
	if src == nil {
		return 0
	}
	run, err := s.GetLatestSyncContext(ctx, src.ID, 0)
	if err != nil || run == nil {
		return 0
	}
	return run.ID
}

// recordNotStartedAttempt gives an archived source a failed run when its
// scheduled import failed before recording one, for example because macOS
// denied access to the database. Without it, Sources keeps showing the
// previous run's result. A source that was never imported is left alone.
func recordNotStartedAttempt(
	ctx context.Context, s *store.Store, src *store.Source, previousRunID int64, cause error, logger *slog.Logger,
) {
	// A stop request is not a source failure.
	if src == nil || ctx.Err() != nil || latestSyncRunID(ctx, s, src) != previousRunID {
		return
	}
	// Finish the record once begun, so a stop request cannot leave it running.
	if err := s.RecordNotStartedSync(context.WithoutCancel(ctx), src.ID, cause.Error()); err != nil {
		logger.Warn("could not record failed scheduled import", "source_id", src.ID, "error", err)
	}
}
