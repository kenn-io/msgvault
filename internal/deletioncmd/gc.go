package deletioncmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/store"
)

// GCOptions controls local archive garbage collection.
type GCOptions struct {
	Yes      bool
	NoBackup bool
	Labels   []string
}

// Run plans and confirms the purge while the caller owns the writable archive.
func (options GCOptions) Run(ctx context.Context, st *store.Store, cfg *config.Config, in io.Reader, out io.Writer) error {
	if st.IsPostgreSQL() {
		return store.ErrGCUnsupported
	}

	plan, err := st.PlanGCContext(ctx, store.GCFilter{Labels: options.Labels})
	if err != nil {
		return err
	}
	if len(plan.Labels) > 0 {
		if _, err := fmt.Fprintf(
			out,
			"Label filter: %s\nSource-deleted messages to purge: %d\nOther source-deleted messages retained: %d\nDedup-hidden messages retained: %d\n",
			strings.Join(plan.Labels, ", "),
			plan.SourceDeleted,
			plan.SourceDeletedRetained,
			plan.DedupHiddenRetained,
		); err != nil {
			return fmt.Errorf("write GC plan: %w", err)
		}
	} else if _, err := fmt.Fprintf(
		out,
		"Source-deleted messages to purge: %d\nDedup-hidden messages retained: %d\n",
		plan.SourceDeleted,
		plan.DedupHiddenRetained,
	); err != nil {
		return fmt.Errorf("write GC plan: %w", err)
	}

	if !options.Yes {
		confirmed, err := ConfirmPurge(in, out)
		if err != nil {
			return err
		}
		if !confirmed {
			if _, err := fmt.Fprintln(out, "Aborted."); err != nil {
				return fmt.Errorf("write GC aborted summary: %w", err)
			}
			return nil
		}
	}

	if plan.SourceDeleted > 0 {
		if err := purgeGCMessages(ctx, out, st, cfg, plan, options.NoBackup); err != nil {
			return err
		}
	} else {
		emptyMsg := "No source-deleted messages to purge."
		if len(plan.Labels) > 0 {
			emptyMsg = "No matching source-deleted messages to purge."
		}
		if _, err := fmt.Fprintln(out, emptyMsg); err != nil {
			return fmt.Errorf("write GC empty plan: %w", err)
		}
	}

	// The message delete cascades away attachment rows; reclaim the loose
	// blob files those rows were the last reference to. The sweep runs even
	// when nothing was purged so a rerun retries orphans an earlier sweep
	// failed to remove. The daemon holds the attachment mutation lease around
	// this whole subprocess (gc is an attachment-removal command) and runs an
	// automatic repack afterwards for packed dead bytes.
	removedBlobs, sweepErr := mediapurge.SweepLoose(
		ctx, st, cfg.AttachmentsDir(), os.Remove,
	)
	if _, err := fmt.Fprintf(
		out, "Removed %d unreferenced loose attachment blob(s).\n", removedBlobs,
	); err != nil {
		return fmt.Errorf("write GC blob sweep summary: %w", err)
	}
	if plan.SourceDeleted > 0 {
		if _, err := fmt.Fprintln(out,
			"Derived caches may contain deleted rows; rebuild each enabled cache:",
			"\n  msgvault build-cache --full-rebuild",
			"\n  msgvault embeddings build --full-rebuild",
		); err != nil {
			return fmt.Errorf("write GC cache guidance: %w", err)
		}
	}
	if sweepErr != nil {
		if plan.SourceDeleted > 0 {
			return fmt.Errorf(
				"GC deleted and compacted, but loose attachment cleanup failed: %w",
				sweepErr,
			)
		}
		return fmt.Errorf("loose attachment cleanup failed: %w", sweepErr)
	}
	return nil
}

// purgeGCMessages backs up the database unless disabled, deletes the planned
// source-deleted rows, and compacts the SQLite file.
func purgeGCMessages(
	ctx context.Context, out io.Writer, st *store.Store, cfg *config.Config, plan store.GCPlan, noBackup bool,
) error {
	if !noBackup {
		dbPath, err := cfg.DatabasePath()
		if err != nil {
			return fmt.Errorf("resolve database path for GC backup: %w", err)
		}
		backupPath := fmt.Sprintf(
			"%s.gc-backup-%s",
			dbPath,
			time.Now().UTC().Format("20060102-150405"),
		)
		if _, err := fmt.Fprintf(
			out, "Backing up database to %s...\n", filepath.Base(backupPath),
		); err != nil {
			return fmt.Errorf("write GC backup path: %w", err)
		}
		if err := st.BackupDatabaseContext(ctx, backupPath); err != nil {
			return fmt.Errorf("backup database before GC: %w", err)
		}
	}

	deleted, err := st.ExecuteGCContext(ctx, plan)
	if err != nil {
		return fmt.Errorf("execute GC: %w", err)
	}
	if _, err := fmt.Fprintf(
		out, "Deleted %d source-deleted message(s).\n", deleted,
	); err != nil {
		return fmt.Errorf("write GC deletion summary: %w", err)
	}
	if err := st.VacuumContext(ctx); err != nil {
		return fmt.Errorf(
			"deleted %d source-deleted message(s), but SQLite compaction failed: %w",
			deleted,
			err,
		)
	}
	if _, err := fmt.Fprintln(out, "SQLite archive compacted."); err != nil {
		return fmt.Errorf("write GC compaction summary: %w", err)
	}
	return nil
}
