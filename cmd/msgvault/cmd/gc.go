package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/store"
)

func newGCCmd(st *store.Store) *cobra.Command {
	options := deletioncmd.GCOptions{}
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
			if _, err := store.NormalizeGCLabels(options.Labels); err != nil {
				return usageErr(cmd, err)
			}
			if st != nil {
				return options.Run(cmd.Context(), st, invocationFromCommand(cmd).cfg, cmd.InOrStdin(), cmd.OutOrStdout())
			}
			if !options.Yes {
				confirmed, err := deletioncmd.ConfirmPurge(cmd.InOrStdin(), cmd.OutOrStdout())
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
		},
	}
	cmd.Flags().BoolVarP(&options.Yes, "yes", "y", false, "skip confirmation prompt")
	cmd.Flags().BoolVar(&options.NoBackup, "no-backup", false, "skip the pre-delete SQLite backup")
	cmd.Flags().StringArrayVar(
		&options.Labels,
		"label",
		nil,
		"limit purge to source-deleted messages with this exact label (repeatable; matches any)",
	)
	return cmd
}

func init() {
	rootCmd.AddCommand(newGCCmd(nil))
}
