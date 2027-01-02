package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/callsync"
	"go.kenn.io/msgvault/internal/store"
)

// callResumeFlags repeats the bounds of a limited run in its resume hint.
func callResumeFlags(limit int, after string, full bool) string {
	flags := ""
	if limit > 0 {
		flags += fmt.Sprintf(" --limit %d", limit)
	}
	if after != "" {
		flags += " --after " + after
	} else if full {
		flags += " --full"
	}
	return flags
}

// writeCallSyncSummary prints one source's sync result, its diagnostics, and
// the command that continues a paused or failed run.
func writeCallSyncSummary(out io.Writer, label, command, identifier string, summary *callsync.Summary, failed bool, resumeFlags string) {
	switch {
	case failed:
		_, _ = fmt.Fprintf(out, "\n%s sync failed; later syncs retry the calls that errored, even after they leave the seven-day window.\n", label)
	case summary.DiscoveryPending:
		_, _ = fmt.Fprintf(out, "\n%s sync paused with more calls to discover.\n", label)
	default:
		_, _ = fmt.Fprintf(out, "\n%s sync complete!\n", label)
	}
	_, _ = fmt.Fprintf(out, "  Meetings processed: %d\n", summary.MeetingsProcessed)
	_, _ = fmt.Fprintf(out, "  Meetings added:     %d\n", summary.MeetingsAdded)
	_, _ = fmt.Fprintf(out, "  Meetings updated:   %d\n", summary.MeetingsUpdated)
	_, _ = fmt.Fprintf(out, "  Recordings stored: %d\n", summary.AttachmentsStored)
	for _, diagnostic := range summary.Diagnostics {
		_, _ = fmt.Fprintln(out, "  "+diagnostic)
	}
	if summary.DiscoveryPending || failed {
		_, _ = fmt.Fprintf(out, "Run: msgvault %s %s%s\n", command, identifier, resumeFlags)
	}
}

func runScheduledCallSync(ctx context.Context, st *store.Store, source callsync.Source, refresh func(context.Context, string) error) error {
	state := invocationFromContext(ctx)
	if state != nil && state.cfg != nil {
		source.Options.AttachmentsDir = state.cfg.AttachmentsDir()
	}
	id := source.Options.Identifier
	summary, err := source.Sync(ctx, st, false, nil)
	if summary == nil {
		if err == nil {
			return nil
		}
		return recordSyncAttempt(ctx, source.Type, id, err)
	}
	if state.logger != nil {
		for _, diagnostic := range summary.Diagnostics {
			state.logger.Warn(source.Type+" sync diagnostic", "source", id, "diagnostic", diagnostic)
		}
	}
	_ = recordSyncAttempt(ctx, source.Type, id, err)
	if err != nil {
		err = fmt.Errorf("%s sync %s failed: %w", source.Type, id, err)
	}
	return finishCallSync(err, summary, func() error {
		// Committed calls still need a refresh after cancellation.
		return refresh(context.WithoutCancel(ctx), source.Type+":"+id)
	})
}

// finishCallSync refreshes caches after a successful sync, or after a failed
// one that still wrote meetings or audio.
func finishCallSync(syncErr error, written *callsync.Summary, refresh func() error) error {
	if syncErr != nil && (written == nil || written.MeetingsAdded+written.MeetingsUpdated+written.AttachmentsStored == 0) {
		return syncErr
	}
	return errors.Join(syncErr, refresh())
}
