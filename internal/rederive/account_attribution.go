package rederive

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
)

// healProgressInterval spaces the progress logs of a long account-attribution
// pass, so a first sync after upgrading does not look stalled.
const healProgressInterval = 10 * time.Second

// fullEmailWalkPending reports whether the resumable walk is stale and unfinished,
// rather than waiting only for sync to retry its failed rows.
func fullEmailWalkPending(ctx context.Context, s *store.Store, src *store.Source) (bool, error) {
	base := LedgerKey(src.SourceType, src.Identifier, emailVersion)
	for _, key := range []string{base, base + emailRetryPhase} {
		if applied, err := s.IsMigrationAppliedContext(ctx, key, 1); err != nil || applied {
			return false, err
		}
	}
	return true, nil
}

// HealEmailText resumes a stale full walk. Sync owns failed-row retries.
func HealEmailText(ctx context.Context, logger *slog.Logger, s *store.Store, src *store.Source) bool {
	pending, err := fullEmailWalkPending(ctx, s, src)
	if err != nil || !pending {
		logTextRepair(ctx, logger, src, nil, err)
		return false
	}
	sum, err := runPass(ctx, s, src.SourceType, src.Identifier, src.ID, nil, emailEntry(src.SourceType, src.Identifier, true))
	logTextRepair(ctx, logger, src, sum, err)
	return finishTextRepair(ctx, err)
}

// finishTextRepair counts a completed walk as progress: an account with no mail
// saves no checkpoint, and the scheduler would report its spent budget as failure.
func finishTextRepair(ctx context.Context, err error) bool {
	if err == nil {
		jobctx.RecordProgress(ctx)
	}
	return err == nil
}

func logTextRepair(ctx context.Context, logger *slog.Logger, src *store.Source, textSum *Summary, textErr error) {
	if textErr != nil || (textSum != nil && textSum.Errors > 0) {
		if ctx.Err() == nil {
			logger.Warn("rebuild archived message text failed; retrying later", "source_id", src.ID, "summary", textSum, "error", textErr)
		}
	} else if textSum != nil && textSum.MessagesScanned > 0 {
		logger.Info("checked archived message text", "source_id", src.ID, "messages", textSum.MessagesScanned,
			"bodies", textSum.BodiesRewritten, "undecodable", textSum.Undecodable, "duration", textSum.Duration)
	}
}

// Heal repairs pending invitations, other stale text, account attribution,
// and email linkage before a sync or import adds more mail.
func Heal(ctx context.Context, logger *slog.Logger, s *store.Store, src *store.Source) {
	lastTextReport := time.Now()
	textProgress := func(message string) {
		if time.Since(lastTextReport) < healProgressInterval {
			return
		}
		lastTextReport = time.Now()
		logger.Info("rebuilding archived message text", "source_id", src.ID, "progress", message)
	}
	selected := passes(src.SourceType, src.Identifier, true)
	// A new source finishes the empty pass before import, avoiding a second read
	// of newly parsed mail. Leave existing mail to the resumable background walk.
	skipEmail, err := fullEmailWalkPending(ctx, s, src)
	if err == nil && skipEmail {
		skipEmail, err = s.HasMessagesForSource(ctx, src.ID)
	}
	if err != nil {
		logTextRepair(ctx, logger, src, nil, err)
	}
	if skipEmail || err != nil {
		selected = slices.DeleteFunc(selected, func(pass entry) bool { return pass.version == emailVersion })
	}
	textSum, _, textErr := run(ctx, s, src.SourceType, src.Identifier, src.ID, textProgress, selected, true)
	logTextRepair(ctx, logger, src, textSum, textErr)

	start := time.Now()
	lastReport := start
	progress := func(sum store.AccountAttributionRepairSummary) {
		if time.Since(lastReport) < healProgressInterval {
			return
		}
		lastReport = time.Now()
		logger.Info("deriving account attribution of archived messages",
			"source_id", src.ID, "messages", sum.Scanned)
	}
	sum, err := s.RepairAccountAttributionContext(ctx, src.ID, progress)
	switch {
	case err != nil && ctx.Err() == nil:
		logger.Warn("derive account attribution of archived messages failed; retrying on the next sync",
			"source_id", src.ID, "messages", sum.Scanned, "error", err)
	case err == nil && sum.Scanned > 0:
		logger.Info("derived account attribution of archived messages",
			"source_id", src.ID, "messages", sum.Scanned, "undecodable", sum.Undecodable,
			"duration", time.Since(start).Round(time.Millisecond))
	}
	// Linkage does not read attribution, so one failing leaves the other to run.
	healEmailLinkage(ctx, logger, s, src)
}

// healEmailLinkage derives pending explicit MIME keys without provider calls.
func healEmailLinkage(ctx context.Context, logger *slog.Logger, s *store.Store, src *store.Source) {
	start := time.Now()
	lastReport := start
	sum, err := s.RepairEmailLinkageContext(ctx, src.ID, func(sum store.EmailLinkageRepairSummary) {
		if time.Since(lastReport) < healProgressInterval {
			return
		}
		lastReport = time.Now()
		logger.Info("deriving email linkage", "source_id", src.ID, "messages", sum.Scanned)
	})
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("derive email linkage failed; retrying on the next sync", "source_id", src.ID, "messages", sum.Scanned, "error", err)
		}
		return
	}
	if sum.Scanned > 0 {
		logger.Info("derived email linkage", "source_id", src.ID, "messages", sum.Scanned, "incomplete", sum.Incomplete, "duration", time.Since(start).Round(time.Millisecond))
	}
}
