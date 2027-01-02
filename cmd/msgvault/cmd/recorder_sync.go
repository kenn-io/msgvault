package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/store"
)

func recorderFlags(cmd *cobra.Command) recorderSyncFlags {
	var flags recorderSyncFlags
	flags.after, _ = cmd.Flags().GetString("after")
	flags.limit, _ = cmd.Flags().GetInt("limit")
	flags.full, _ = cmd.Flags().GetBool("full")
	flags.watch, _ = cmd.Flags().GetBool("watch")
	flags.meetingID, _ = cmd.Flags().GetInt64("meeting-id")
	return flags
}

func syncRecorderSources[S recorderCommandSource, R any](cmd *cobra.Command, args []string, configured meetingSources[S], name string, importSource func(S, meetingsync.Options) (*R, error), summarize func(io.Writer, *R)) error {
	sources, err := configured.selected(args)
	if err != nil {
		return err
	}
	opts, err := manualMeetingOptions(cmd)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if _, err := source.EffectiveAccountEmail(); err != nil {
			return err
		}
	}
	var failures []error
	for _, source := range sources {
		opts.Identifier = configured.identifier(source)
		opts.AccountEmail, _ = source.EffectiveAccountEmail()
		if err := writeMeetingSyncStart(cmd, name, opts.Identifier); err != nil {
			return err
		}
		summary, err := importSource(source, opts)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s sync %s failed: %w", configured.table, opts.Identifier, err))
			if _, missing := errors.AsType[*hex.MissingMeetingsDirError](err); missing {
				continue
			}
			break
		}
		summarize(cmd.OutOrStdout(), summary)
	}
	return errors.Join(failures...)
}

// syncConfiguredRecorder keeps registration, attempt reporting and scheduled cache retries together.
func syncConfiguredRecorder[S recorderCommandSource, R any](ctx context.Context, st *store.Store, source S, kind, identifier string, importSource func() (*R, error), writes func(*R) int64, refresh func(context.Context, string) error) error {
	missing := fmt.Errorf("%s source %q is not registered; run msgvault add-%s %s first", kind, identifier, kind, identifier)
	registered, err := requireRegisteredMeetingSource(ctx, st, kind, identifier, missing)
	if err != nil {
		return recordSyncAttempt(ctx, kind, identifier, err)
	}
	if registered.MergedIntoSourceID != 0 {
		return nil
	}
	if _, err := source.EffectiveAccountEmail(); err != nil {
		return recordSyncAttempt(ctx, kind, identifier, err)
	}
	summary, importErr := importSource()
	var count int64
	if summary != nil {
		count = writes(summary)
	}
	run := meetingSyncRun{provider: kind, identifier: identifier, writes: count, err: importErr}
	_ = recordSyncAttempt(ctx, kind, identifier, importErr)
	// Retry the cache even when an earlier write was throttled and this scan has no changes.
	return run.finishScheduled(ctx, kind+":"+identifier, refresh)
}

func writeRecorderSummary(out io.Writer, name string, duration time.Duration, processed, added, updated, stored, deferred, inProgress int64) {
	_, _ = fmt.Fprintf(out, "\n%s sync complete!\n", name)
	_, _ = fmt.Fprintf(out, "  Duration:           %s\n", duration.Round(time.Second))
	_, _ = fmt.Fprintf(out, "  Meetings processed: %d\n", processed)
	_, _ = fmt.Fprintf(out, "  Meetings added:     %d\n", added)
	_, _ = fmt.Fprintf(out, "  Meetings updated:   %d\n", updated)
	if stored > 0 || deferred > 0 {
		_, _ = fmt.Fprintf(out, "  Recordings stored:  %d (deferred: %d)\n", stored, deferred)
	}
	if inProgress > 0 {
		_, _ = fmt.Fprintf(out, "  Still in progress:  %d (archived by a later sync)\n", inProgress)
	}
}
