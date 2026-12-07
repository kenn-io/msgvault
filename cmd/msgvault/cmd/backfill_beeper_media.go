package cmd

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
)

var backfillBeeperMediaAccounts []string

func newBackfillBeeperMediaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backfill-beeper-media",
		Short: "Retry pending Beeper attachment downloads",
		Long: `Retry eligible Beeper attachment downloads.

This command retries unfinished downloads and policy exclusions that are now
allowed, such as media whose configured size cap was raised. It re-fetches
eligible messages from Beeper Desktop and downloads their media into the
attachment store. Already-downloaded attachments are content-addressed and
skipped.

Examples:
  msgvault backfill-beeper-media
  msgvault backfill-beeper-media --account signal`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}

			return withBeeperImporter(cmd.Context(), backfillBeeperMediaAccounts, state, true, func(open beeperImport) error {
				ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Stopping...")
				defer stop()

				for _, accountID := range open.accountIDs {
					opts := beeperImportOptions(accountID, state.cfg)
					opts.Progress = func(s string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+s) }
					sum, err := open.importer.BackfillMedia(ctx, opts)
					if ctx.Err() != nil {
						_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nInterrupted — re-run backfill-beeper-media to resume (idempotent).")
						return rebuildCacheAfterWrite(ctx, state.cfg.DatabaseDSN(), state)
					}
					if err != nil {
						return errors.Join(
							fmt.Errorf("beeper media backfill failed for %s: %w", accountID, err),
							rebuildCacheAfterWrite(ctx, state.cfg.DatabaseDSN(), state),
						)
					}
					writeBeeperMediaBackfillSummary(cmd.OutOrStdout(), accountID, sum)
					writeBeeperRunFailures(ctx, cmd.OutOrStdout(), open.store, sum, accountID, "backfill-beeper-media")
				}

				return rebuildCacheAfterWrite(ctx, state.cfg.DatabaseDSN(), state)
			})
		},
	}
	cmd.Flags().StringArrayVar(&backfillBeeperMediaAccounts, "account", nil, "Beeper accountID to backfill (repeatable; default: all registered accounts)")
	return cmd
}

func writeBeeperMediaBackfillSummary(out io.Writer, accountID string, sum *beeper.ImportSummary) {
	_, _ = fmt.Fprintf(out,
		"%s: %d messages checked, %d attachments downloaded, %d still pending",
		accountID, sum.MessagesProcessed, sum.AttachmentsDownloaded, sum.AttachmentsPending)
	writeBeeperMediaSkipSummary(out, sum)
	_, _ = fmt.Fprintf(out, " (%s)\n", sum.Duration.Round(time.Second))
}

func init() {
	rootCmd.AddCommand(newBackfillBeeperMediaCmd())
}
