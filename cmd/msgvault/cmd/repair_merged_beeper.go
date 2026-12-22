package cmd

import (
	"fmt"
	"io"
	"sort"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newSyncBeeperRepairMergedCmd() *cobra.Command {
	var apply bool
	var undo string
	cmd := &cobra.Command{
		Use:   "repair-merged",
		Short: "Hide proven duplicate copies from merged Beeper chats",
		Long: `Preview duplicate copies using archived evidence. Use --yes to hide proven copies, or --undo <batch> to restore a repair.

The separate purge-deduped operation permanently deletes all hidden duplicates,
including these copies, and ends undo availability. Purging with --all-hidden
requires separate interactive confirmation even with --yes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			ctx := cmd.Context()
			state := invocationFromCommand(cmd)
			var st *store.Store
			var cleanup func()
			var err error
			if apply || cmd.Flags().Changed("undo") {
				st, cleanup, err = openWritableStoreAndInitForInvocation(ctx, state)
			} else {
				st, cleanup, err = openReadOnlyStoreForInvocation(ctx, state)
			}
			if err != nil {
				return err
			}
			defer cleanup()
			out := cmd.OutOrStdout()
			if cmd.Flags().Changed("undo") {
				count, err := st.UndoBeeperMergedCopies(ctx, undo)
				if err != nil {
					return err
				}
				if _, err = fmt.Fprintf(out, "Restored %d message(s).\n", count); err != nil {
					return fmt.Errorf("write repair output: %w", err)
				}
				return nil
			}
			if apply {
				batch, count, err := st.ApplyBeeperMergedCopies(ctx)
				if err != nil {
					return err
				}
				if _, err = fmt.Fprintf(out, "Hidden %d message(s).\n", count); err != nil {
					return fmt.Errorf("write repair output: %w", err)
				}
				if batch != "" {
					if _, err = fmt.Fprintf(out, "Undo with: msgvault source beeper sync repair-merged --undo %s\n", batch); err != nil {
						return fmt.Errorf("write repair output: %w", err)
					}
				}
				return nil
			}
			report, err := st.PreviewBeeperMergedCopies(ctx)
			if err != nil {
				return err
			}
			return writeBeeperMergedPreview(out, report)
		},
	}
	cmd.Flags().BoolVar(&apply, "yes", false, "Hide proven copies (default: preview)")
	cmd.Flags().StringVar(&undo, "undo", "", "Restore a repair batch")
	cmd.MarkFlagsMutuallyExclusive("yes", "undo")
	return cmd
}

func writeBeeperMergedPreview(out io.Writer, report store.BeeperMergedCopies) error {
	counts := map[string]int{}
	kept := map[string]int{}
	reasons := map[string]int{}
	for _, row := range report.Hide {
		counts[row.Account]++
	}
	for _, row := range report.Keep {
		kept[row.Account]++
		reasons[row.Reason]++
		if _, ok := counts[row.Account]; !ok {
			counts[row.Account] = 0
		}
	}
	accounts := make([]string, 0, len(counts))
	for account := range counts {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	if _, err := fmt.Fprintf(out, "Preview: %d message(s) can be hidden.\n", len(report.Hide)); err != nil {
		return fmt.Errorf("write repair preview: %w", err)
	}
	for _, account := range accounts {
		if _, err := fmt.Fprintf(out, "  %s: %d hide, %d keep\n", textutil.SanitizeTerminal(account), counts[account], kept[account]); err != nil {
			return fmt.Errorf("write repair preview: %w", err)
		}
	}
	reasonNames := make([]string, 0, len(reasons))
	for reason := range reasons {
		reasonNames = append(reasonNames, reason)
	}
	sort.Strings(reasonNames)
	for _, reason := range reasonNames {
		if _, err := fmt.Fprintf(out, "  %s: %d kept\n", reason, reasons[reason]); err != nil {
			return fmt.Errorf("write repair preview: %w", err)
		}
	}
	const maxDetails = 20
	for i, row := range report.Keep {
		if i == maxDetails {
			if _, err := fmt.Fprintf(out, "  ... %d more kept messages\n", len(report.Keep)-i); err != nil {
				return fmt.Errorf("write repair preview: %w", err)
			}
			break
		}
		if _, err := fmt.Fprintf(out, "  message %d, %s: %s\n", row.MessageID, textutil.SanitizeTerminal(row.Account), row.Reason); err != nil {
			return fmt.Errorf("write repair preview: %w", err)
		}
	}
	if _, err := fmt.Fprintln(out, "Preview only. Use --yes to apply."); err != nil {
		return fmt.Errorf("write repair preview: %w", err)
	}
	return nil
}
