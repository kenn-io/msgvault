package cmd

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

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
including these copies, and ends undo availability. It requires separate
interactive confirmation even with --yes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if apply && cmd.Flags().Changed("undo") {
				return usageErr(cmd, errors.New("--yes and --undo are mutually exclusive"))
			}
			if cmd.Flags().Changed("undo") && strings.TrimSpace(undo) == "" {
				return usageErr(cmd, errors.New("--undo requires a batch"))
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			ctx := cmd.Context()
			state := invocationFromCommand(cmd)
			var st *store.Store
			var cleanup func()
			var err error
			if apply || undo != "" {
				st, cleanup, err = openWritableStoreAndInitForInvocation(ctx, state)
			} else {
				st, cleanup, err = openReadOnlyStoreForInvocation(ctx, state)
			}
			if err != nil {
				return err
			}
			defer cleanup()
			out := cmd.OutOrStdout()
			if undo != "" {
				count, err := st.UndoBeeperMergedCopies(ctx, undo)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(out, "Restored %d message(s).\n", count)
				return err
			}
			if apply {
				batch, count, err := st.ApplyBeeperMergedCopies(ctx)
				if err != nil {
					return err
				}
				if _, err = fmt.Fprintf(out, "Hidden %d message(s).\n", count); err != nil {
					return err
				}
				if batch != "" {
					if _, err = fmt.Fprintf(out, "Undo with: msgvault sync-beeper repair-merged --undo %s\n", batch); err != nil {
						return err
					}
				}
				_, err = fmt.Fprintln(out, "The separate deletion purge-deduped --all-hidden operation permanently deletes all hidden duplicates and ends undo availability; it requires separate interactive confirmation even with --yes.")
				return err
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
		return err
	}
	for _, account := range accounts {
		if _, err := fmt.Fprintf(out, "  %s: %d hide, %d keep\n", textutil.SanitizeTerminal(account), counts[account], kept[account]); err != nil {
			return err
		}
	}
	reasonNames := make([]string, 0, len(reasons))
	for reason := range reasons {
		reasonNames = append(reasonNames, reason)
	}
	sort.Strings(reasonNames)
	for _, reason := range reasonNames {
		if _, err := fmt.Fprintf(out, "  %s: %d kept\n", reason, reasons[reason]); err != nil {
			return err
		}
	}
	const maxDetails = 20
	for i, row := range report.Keep {
		if i == maxDetails {
			if _, err := fmt.Fprintf(out, "  ... %d more kept messages\n", len(report.Keep)-i); err != nil {
				return err
			}
			break
		}
		if _, err := fmt.Fprintf(out, "  message %d, %s: %s\n", row.MessageID, textutil.SanitizeTerminal(row.Account), row.Reason); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(out, "Preview only. Use --yes to apply. The separate deletion purge-deduped --all-hidden operation permanently deletes all hidden duplicates and ends undo availability; it requires separate interactive confirmation even with --yes.")
	return err
}
