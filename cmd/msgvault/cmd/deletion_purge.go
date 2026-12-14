package cmd

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
)

type deletionPurgeOptions struct {
	sourceID      int64
	account       string
	labels        []string
	ids           string
	includeSynced bool
	dryRun        bool
	yes           bool
	noBackup      bool
	asJSON        bool
}

type deletionPurgeJSONOutput struct {
	DryRun                bool                                  `json:"dry_run"`
	RequiresIncludeSynced bool                                  `json:"requires_include_synced,omitempty"`
	Plan                  *daemonclient.CLIDeletionPurgePlan    `json:"plan"`
	Result                *daemonclient.CLIDeletionPurgeExecute `json:"result,omitempty"`
}

func newDeletionPurgeCommand() *cobra.Command {
	opts := deletionPurgeOptions{}
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Permanently purge selected messages from the local SQLite archive",
		Long: `Permanently delete matching messages from the local SQLite archive, compact the
database, and remove unreferenced loose attachment blobs. This command never
contacts mail servers or deletes remote messages.

Select messages with one or more --label flags (case-insensitive exact name
match; optionally narrowed by --source-id or --account) or with --ids for
explicit internal message IDs. Every matching local row state (active,
source-deleted, and dedup-hidden) is purged; managed draft rows are retained.

Offline imports (such as MBOX, PST, EML, and Maildir) and retired/history-only
sources can be purged directly. Active messages on synced sources (such as
Gmail, IMAP, or Microsoft 365) are refused unless --include-synced is passed,
because a later sync or re-import can re-archive them.

If a purged message was a deduplication survivor, duplicates hidden in other
sources remain hidden unless deduplication is undone.

Purge creates a point-in-time SQLite backup before deletion by default. Use
--dry-run to preview counts and affected sources first, --yes to skip the
confirmation prompt, or --no-backup to skip the SQLite backup.`,
		Example: `  # Preview purging all messages labeled IPCamera from an MBOX import
  msgvault deletion purge --label IPCamera --dry-run

  # Purge messages labeled IPCamera from one specific source
  msgvault deletion purge --source-id 2 --label IPCamera

  # Purge explicit internal message IDs found with search
  msgvault deletion purge --ids 101,102,103 --dry-run

  # Purge active Spam from a synced Gmail source
  msgvault deletion purge --account you@gmail.com --label SPAM --include-synced`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDeletionPurge(cmd, opts)
		},
	}
	cmd.Flags().StringArrayVar(&opts.labels, "label", nil, "exact label name to match (case-insensitive, repeatable; matches any)")
	cmd.Flags().StringVar(&opts.ids, "ids", "", "comma-separated internal message IDs to purge")
	cmd.Flags().Int64Var(&opts.sourceID, "source-id", 0, "restrict --label purge to one exact source ID")
	cmd.Flags().StringVar(&opts.account, "account", "", "restrict --label purge to one account or display name")
	cmd.Flags().BoolVar(&opts.includeSynced, "include-synced", false, "allow purging active messages from synced sources")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "preview matching counts and sources without deleting")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "skip confirmation prompt")
	cmd.Flags().BoolVar(&opts.noBackup, "no-backup", false, "skip the pre-delete SQLite backup")
	cmd.Flags().BoolVar(&opts.asJSON, flagJSON, false, "output structured JSON")
	cmd.MarkFlagsMutuallyExclusive("source-id", "account")
	cmd.MarkFlagsMutuallyExclusive("ids", "source-id")
	cmd.MarkFlagsMutuallyExclusive("ids", "account")
	return cmd
}

func runDeletionPurge(cmd *cobra.Command, opts deletionPurgeOptions) error {
	req, err := buildDeletionPurgeRequest(cmd, opts)
	if err != nil {
		return err
	}

	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	plan, err := st.PlanCLIDeletionPurge(cmd.Context(), req)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	requiresIncludeSynced := plan.SyncedActiveCount > 0 && !opts.includeSynced

	if opts.dryRun {
		if opts.asJSON {
			return printJSONTo(out, deletionPurgeJSONOutput{
				DryRun:                true,
				RequiresIncludeSynced: requiresIncludeSynced,
				Plan:                  plan,
			})
		}
		if err := printDeletionPurgePlan(out, plan, opts.includeSynced); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "Dry run - no messages were deleted."); err != nil {
			return fmt.Errorf("write purge dry-run summary: %w", err)
		}
		return nil
	}

	if plan.Total == 0 {
		if opts.asJSON {
			return printJSONTo(out, deletionPurgeJSONOutput{
				DryRun: false,
				Plan:   plan,
				Result: &daemonclient.CLIDeletionPurgeExecute{},
			})
		}
		if err := printDeletionPurgePlan(out, plan, opts.includeSynced); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "No matching messages to purge."); err != nil {
			return fmt.Errorf("write empty purge summary: %w", err)
		}
		return nil
	}

	if requiresIncludeSynced {
		if !opts.asJSON {
			if err := printDeletionPurgePlan(out, plan, opts.includeSynced); err != nil {
				return err
			}
		}
		return &cliError{
			Kind:     "conflict",
			Code:     "synced_source_requires_opt_in",
			Message:  formatSyncedPurgeRefusal(plan),
			Hint:     "pass --include-synced to purge active messages from synced sources, or narrow with --source-id <id>",
			ExitCode: 6,
		}
	}

	if !opts.yes {
		if err := printDeletionPurgePlan(out, plan, opts.includeSynced); err != nil {
			return err
		}
		confirmed, err := confirmDestructive(cmd.InOrStdin(), out, ConfirmModeYesNo)
		if err != nil {
			return err
		}
		if !confirmed {
			if _, err := fmt.Fprintln(out, "Aborted."); err != nil {
				return fmt.Errorf("write purge aborted summary: %w", err)
			}
			return nil
		}
	}

	expectedTotal := plan.Total
	req.ExpectedTotal = &expectedTotal
	req.ExpectedDigest = plan.Digest
	executed, err := st.ExecuteCLIDeletionPurge(cmd.Context(), req)
	if err != nil {
		return err
	}

	if opts.asJSON {
		if err := printJSONTo(out, deletionPurgeJSONOutput{
			DryRun: false,
			Plan:   plan,
			Result: executed,
		}); err != nil {
			return err
		}
		if executed.LooseSweepError != "" {
			return fmt.Errorf(
				"purged %d message(s) and compacted SQLite, but loose attachment cleanup failed: %s",
				executed.Deleted,
				executed.LooseSweepError,
			)
		}
		return nil
	}

	if executed.BackupPath != "" {
		if _, err := fmt.Fprintf(out, "Backed up database to %s.\n", filepath.Base(executed.BackupPath)); err != nil {
			return fmt.Errorf("write purge backup summary: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "Deleted %d message(s) from the local archive.\n", executed.Deleted); err != nil {
		return fmt.Errorf("write purge deletion summary: %w", err)
	}
	if executed.Vacuumed {
		if _, err := fmt.Fprintln(out, "SQLite archive compacted."); err != nil {
			return fmt.Errorf("write purge compaction summary: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "Removed %d unreferenced loose attachment blob(s).\n", executed.RemovedLooseBlobs); err != nil {
		return fmt.Errorf("write purge blob sweep summary: %w", err)
	}
	if executed.RepackWarning != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), executed.RepackWarning)
	}
	if executed.Deleted > 0 {
		if _, err := fmt.Fprint(out,
			"Derived caches may contain deleted rows; rebuild each enabled cache:\n"+
				"  msgvault cache build --full-rebuild\n"+
				"  msgvault embeddings build --full-rebuild\n",
		); err != nil {
			return fmt.Errorf("write purge cache guidance: %w", err)
		}
	}
	if executed.LooseSweepError != "" {
		return withHint(
			fmt.Errorf(
				"purged %d message(s) and compacted SQLite, but loose attachment cleanup failed: %s",
				executed.Deleted,
				executed.LooseSweepError,
			),
			"run 'msgvault gc' to retry removing unreferenced loose attachment blobs",
		)
	}
	return nil
}

func buildDeletionPurgeRequest(cmd *cobra.Command, opts deletionPurgeOptions) (daemonclient.CLIDeletionPurgeRequest, error) {
	idsChanged := cmd.Flags().Changed("ids")
	sourceIDChanged := cmd.Flags().Changed("source-id")
	account := strings.TrimSpace(opts.account)

	if opts.asJSON && !opts.dryRun && !opts.yes {
		return daemonclient.CLIDeletionPurgeRequest{}, usageErr(cmd, errors.New("--json requires --dry-run or --yes"))
	}
	if sourceIDChanged && opts.sourceID <= 0 {
		return daemonclient.CLIDeletionPurgeRequest{}, validationErr(cmd, errors.New("--source-id must be positive"))
	}
	if idsChanged && (len(opts.labels) > 0 || sourceIDChanged || account != "") {
		return daemonclient.CLIDeletionPurgeRequest{}, usageErr(cmd, errors.New("--ids cannot be combined with --label, --source-id, or --account"))
	}
	if len(opts.labels) == 0 && !idsChanged {
		if sourceIDChanged || account != "" {
			return daemonclient.CLIDeletionPurgeRequest{}, withHint(
				usageErr(cmd, errors.New("specify --label with --source-id or --account")),
				"to remove an entire source, run 'msgvault account remove <account>' or add --label <name>",
			)
		}
		return daemonclient.CLIDeletionPurgeRequest{}, usageErr(cmd, errors.New("specify at least one --label or --ids selector"))
	}

	req := daemonclient.CLIDeletionPurgeRequest{
		SourceID:      opts.sourceID,
		Account:       account,
		IncludeSynced: opts.includeSynced,
		NoBackup:      opts.noBackup,
	}
	if len(opts.labels) > 0 {
		normalized, err := store.NormalizeGCLabels(opts.labels)
		if err != nil {
			return daemonclient.CLIDeletionPurgeRequest{}, validationErr(cmd, err)
		}
		req.Labels = normalized
	}
	if idsChanged {
		messageIDs, err := parseStageDeleteMessageIDs(opts.ids)
		if err != nil {
			return daemonclient.CLIDeletionPurgeRequest{}, validationErr(cmd, err)
		}
		req.MessageIDs = messageIDs
	}
	return req, nil
}

func printDeletionPurgePlan(out io.Writer, plan *daemonclient.CLIDeletionPurgePlan, includeSynced bool) error {
	if len(plan.Labels) > 0 {
		if _, err := fmt.Fprintf(out, "Label filter: %s\n", strings.Join(plan.Labels, ", ")); err != nil {
			return fmt.Errorf("write purge plan: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "Messages to purge locally: %d (%s)\n", plan.Total, formatSize(plan.EstimatedBytes)); err != nil {
		return fmt.Errorf("write purge plan: %w", err)
	}
	if plan.ManagedDraftsRetained > 0 {
		if _, err := fmt.Fprintf(out, "Managed draft messages retained: %d\n", plan.ManagedDraftsRetained); err != nil {
			return fmt.Errorf("write purge plan: %w", err)
		}
	}
	if plan.MissingIDs > 0 {
		if _, err := fmt.Fprintf(out, "Message IDs not found: %d\n", plan.MissingIDs); err != nil {
			return fmt.Errorf("write purge plan: %w", err)
		}
	}
	if len(plan.Sources) > 0 {
		if _, err := fmt.Fprintln(out, "Sources:"); err != nil {
			return fmt.Errorf("write purge plan: %w", err)
		}
		for _, src := range plan.Sources {
			syncTag := ""
			if src.Synced {
				syncTag = " [synced]"
			}
			var parts []string
			if src.ActiveCount > 0 {
				parts = append(parts, fmt.Sprintf("%d active", src.ActiveCount))
			}
			if src.SourceDeletedCount > 0 {
				parts = append(parts, fmt.Sprintf("%d source-deleted", src.SourceDeletedCount))
			}
			if src.DedupHiddenCount > 0 {
				parts = append(parts, fmt.Sprintf("%d dedup-hidden", src.DedupHiddenCount))
			}
			if _, err := fmt.Fprintf(
				out,
				"  %s:%s (id=%d)%s: %s (%s)\n",
				src.SourceType,
				src.Identifier,
				src.SourceID,
				syncTag,
				strings.Join(parts, ", "),
				formatSize(src.EstimatedBytes),
			); err != nil {
				return fmt.Errorf("write purge plan: %w", err)
			}
		}
	}
	if plan.SyncedActiveCount > 0 {
		if includeSynced {
			if _, err := fmt.Fprintf(
				out,
				"Warning: %d active message(s) belong to synced source(s); a future sync may re-archive them.\n",
				plan.SyncedActiveCount,
			); err != nil {
				return fmt.Errorf("write purge plan: %w", err)
			}
		} else {
			if _, err := fmt.Fprintf(
				out,
				"Blocked: %d active message(s) belong to synced source(s); pass --include-synced or narrow with --source-id.\n",
				plan.SyncedActiveCount,
			); err != nil {
				return fmt.Errorf("write purge plan: %w", err)
			}
		}
	}
	return nil
}

func formatSyncedPurgeRefusal(plan *daemonclient.CLIDeletionPurgePlan) string {
	var names []string
	for _, src := range plan.Sources {
		if !src.Synced || src.ActiveCount == 0 {
			continue
		}
		names = append(names, fmt.Sprintf("%s:%s (id=%d)", src.SourceType, src.Identifier, src.SourceID))
	}
	return fmt.Sprintf(
		"selection includes %d active message(s) in synced source(s) (%s) that a future sync may re-archive",
		plan.SyncedActiveCount,
		strings.Join(names, ", "),
	)
}
