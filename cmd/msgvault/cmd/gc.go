package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
)

type gcOptions struct {
	yes      bool
	noBackup bool
	labels   []string
}

func newGCCmd() *cobra.Command {
	options := gcOptions{}
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Purge source-deleted messages and compact the SQLite archive",
		Long: `Permanently delete local archive rows already marked deleted from their
source, then compact the SQLite database and remove loose attachment blobs
that no remaining message references. Active messages and rows hidden only
by deduplication are retained.

Pass --label to limit deletion to source-deleted messages carrying a matching
label (case-insensitive exact name match). Repeat --label to match messages
carrying any of the listed labels; other source-deleted messages stay in the
archive.

GC creates a point-in-time SQLite backup before deletion by default and asks
for confirmation. Use --yes for non-interactive confirmation or --no-backup to
explicitly opt out of the backup. This command never deletes remote messages.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := store.NormalizeGCLabels(options.labels); err != nil {
				return usageErr(cmd, err)
			}
			if !isDaemonCLISubprocess() {
				if !options.yes {
					confirmed, err := confirmDestructive(
						cmd.InOrStdin(), cmd.OutOrStdout(), ConfirmModeYesNo,
					)
					if err != nil {
						return err
					}
					if !confirmed {
						if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Aborted."); err != nil {
							return fmt.Errorf("write GC aborted summary: %w", err)
						}
						return nil
					}
					if err := cmd.Flags().Set("yes", "true"); err != nil {
						return fmt.Errorf("record GC confirmation: %w", err)
					}
				}
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			return runGCLocal(cmd, options)
		},
	}
	cmd.Flags().BoolVarP(&options.yes, "yes", "y", false, "skip confirmation prompt")
	cmd.Flags().BoolVar(&options.noBackup, "no-backup", false, "skip the pre-delete SQLite backup")
	cmd.Flags().StringArrayVar(
		&options.labels,
		"label",
		nil,
		"limit purge to source-deleted messages with this exact label (repeatable; matches any)",
	)
	return cmd
}

func runGCLocal(cmd *cobra.Command, options gcOptions) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	ctx := cmd.Context()
	return withArchive(ctx, state, func(_ context.Context, archive writableStore) error {
		st := archive.Store
		if st.IsPostgreSQL() {
			return store.ErrGCUnsupported
		}

		plan, err := st.PlanGCContext(ctx, store.GCFilter{Labels: options.labels})
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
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

		if !options.yes {
			confirmed, err := confirmDestructive(
				cmd.InOrStdin(), out, ConfirmModeYesNo,
			)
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
			if err := purgeGCMessages(cmd, st, plan, options.noBackup); err != nil {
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
		removedBlobs, sweepErr := sweepUnreferencedLooseMedia(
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
	})
}

// purgeGCMessages backs up the database unless disabled, deletes the planned
// source-deleted rows, and compacts the SQLite file.
func purgeGCMessages(
	cmd *cobra.Command, st *store.Store, plan store.GCPlan, noBackup bool,
) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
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

func init() {
	rootCmd.AddCommand(newGCCmd())
}
