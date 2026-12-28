package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// markMissingSampleSize is how many missing messages a real or refused run
// names. A dry run names them all.
const markMissingSampleSize = 20

func newMarkMissingCmd() *cobra.Command {
	var sourceID int64
	var dryRun, notmuch bool
	var maxFraction float64
	cmd := &cobra.Command{
		Use:   "mark-missing <message-ids-file>",
		Short: "Mark imported mail deleted when its Message-ID is no longer at the source",
		Long: `Compare a file-imported mail source (Maildir, mbox, EML, or Apple Mail) with a
complete listing of the Message-IDs the source still holds, one per line (angle
brackets and a notmuch "id:" prefix are accepted). Messages whose Message-ID is
absent are marked deleted at the source: search stops showing them, and
'msgvault gc' purges them later. A marked message whose Message-ID is listed
again is unmarked.

Messages without a usable Message-ID are skipped rather than marked. For a
listing from 'notmuch search', pass --notmuch to mark them too: notmuch lists
such a Maildir message under a hash, which this command works out as well.
Messages without a From, To, and Subject are always skipped, because notmuch
does not list them.

The listing must cover every folder and file ever imported into the source.
Import first, then make the listing, then run this command, so mail that
arrives in between is not marked.

The run refuses to mark more than --max-fraction of the source's live messages,
so a truncated listing cannot mark everything; a refused run changes nothing.
--max-fraction is above 0 and at most 1 (no limit). Use --dry-run to list every
message that would be marked. To clear a wrong mark before 'msgvault gc', use
'msgvault deletion mark --undo' or run again with a complete listing.`,
		Example: `  notmuch new
  notmuch search --exclude=false --output=messages '*' > present.txt
  msgvault deletion mark-missing present.txt --source-id 1 --notmuch --dry-run`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			if sourceID <= 0 {
				return errors.New("--source-id is required")
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			listed, err := importer.ReadMessageIDs(f, notmuch)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("read %s: %w", args[0], err)
			}
			if len(listed.IDs) == 0 {
				return fmt.Errorf("%s lists no Message-IDs", args[0])
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			changed, err := markMissing(cmd.Context(), cmd.OutOrStdout(), s, sourceID, listed, maxFraction, dryRun)
			if changed {
				err = errors.Join(err, rebuildCacheAfterWrite(cmd.Context(), state.cfg.DatabaseDSN(), state))
			}
			return err
		},
	}
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "source to compare (see account list)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list every message that would be marked, without changing anything")
	cmd.Flags().BoolVar(&notmuch, "notmuch", false, "the listing is from notmuch search; also mark messages without a usable Message-ID")
	cmd.Flags().Float64Var(&maxFraction, "max-fraction", 0.02, "refuse to mark more than this share of live messages (above 0, at most 1)")
	return cmd
}

// markMissing reports what the listing changes and, unless dryRun is set,
// applies it. changed is true once a write was attempted.
func markMissing(ctx context.Context, out io.Writer, s *store.Store, sourceID int64, listed importer.MessagePresenceListing, maxFraction float64, dryRun bool) (changed bool, err error) {
	plan, planErr := importer.PlanMissingByMessageID(ctx, s, sourceID, listed, maxFraction)
	if planErr != nil && !errors.Is(planErr, importer.ErrTooManyMissing) {
		return false, planErr
	}
	limit := markMissingSampleSize
	if dryRun && planErr == nil {
		limit = len(plan.Missing)
	}
	if err := writeMissingMessages(ctx, out, s, plan, limit); err != nil {
		return false, err
	}
	summary := "%d live messages (%d without a usable Message-ID); marked %d deleted, restored %d\n"
	if dryRun || planErr != nil {
		summary = "%d live messages (%d without a usable Message-ID); would mark %d deleted, restore %d; nothing changed\n"
	} else {
		changed = len(plan.Missing)+len(plan.Restored) > 0
		if err := plan.Apply(ctx, s); err != nil {
			return changed, err
		}
	}
	if _, err := fmt.Fprintf(out, summary, plan.Live, plan.Unverifiable, len(plan.Missing), len(plan.Restored)); err != nil {
		return changed, fmt.Errorf("write mark-missing summary: %w", err)
	}
	return changed, planErr
}

func writeMissingMessages(ctx context.Context, out io.Writer, s *store.Store, plan importer.PresencePlan, limit int) error {
	if _, err := fmt.Fprintf(out, "Source %d: %s %s\n", plan.Source.ID, plan.Source.SourceType, textutil.SanitizeTerminal(plan.Source.Identifier)); err != nil {
		return fmt.Errorf("write mark-missing source: %w", err)
	}
	if len(plan.Missing) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(out, "Missing from the listing (ID, date, subject):"); err != nil {
		return fmt.Errorf("write missing messages: %w", err)
	}
	shown := plan.Missing[:min(limit, len(plan.Missing))]
	for ids := range slices.Chunk(shown, 500) {
		messages, err := s.GetArchivedMessagesSummariesByIDsContext(ctx, ids)
		if err != nil {
			return fmt.Errorf("load missing messages: %w", err)
		}
		for _, m := range messages {
			date := "undated"
			if !m.SentAt.IsZero() {
				date = m.SentAt.Format("2006-01-02")
			}
			if _, err := fmt.Fprintf(out, "  %d  %s  %s\n", m.ID, date, textutil.SanitizeTerminal(m.Subject)); err != nil {
				return fmt.Errorf("write missing messages: %w", err)
			}
		}
	}
	if more := len(plan.Missing) - len(shown); more > 0 {
		if _, err := fmt.Fprintf(out, "  and %d more\n", more); err != nil {
			return fmt.Errorf("write missing messages: %w", err)
		}
	}
	return nil
}
