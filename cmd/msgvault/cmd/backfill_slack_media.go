package cmd

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/textutil"
)

func newBackfillSlackMediaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "backfill-slack-media [team-id]",
		PreRunE: refuseBlankSelector("team ID"),
		Short:   "Retry pending Slack file downloads",
		Long: `Retry eligible Slack file downloads.

This command retries unfinished downloads and policy exclusions that are now
allowed, such as files whose configured size cap was raised. It re-reads the
archived message JSON and retries eligible downloads. Already-downloaded files
are never re-fetched.

Examples:
  msgvault backfill-slack-media
  msgvault backfill-slack-media T0123456789`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}

			flagTeam := ""
			if len(args) > 0 {
				flagTeam = args[0]
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			sources, err := resolveSlackSyncSources(cmd.Context(), s, flagTeam)
			if err != nil {
				return err
			}
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted.")
			defer stop()

			var runErrors []error
			for _, src := range sources {
				if ctx.Err() != nil {
					break
				}
				teamID, userID, ok := slack.SplitIdentifier(src.Identifier)
				if !ok {
					runErrors = append(runErrors, fmt.Errorf("%s: malformed slack identifier", src.Identifier))
					continue
				}
				client, terr := slack.LoadClient("", cfg.TokensDir(), teamID, userID)
				if terr != nil {
					runErrors = append(runErrors, fmt.Errorf("%s: %w", teamID, terr))
					continue
				}
				imp := slack.NewImporter(s, client, teamID)
				sum, berr := imp.BackfillMedia(ctx, slackImportOptions(teamID, userID, state.cfg))
				if ctx.Err() != nil {
					break
				}
				if berr != nil {
					runErrors = append(runErrors, fmt.Errorf("%s: %w", teamID, berr))
					continue
				}
				writeSlackMediaBackfillSummary(cmd.OutOrStdout(), teamID, sum)
			}
			return slackMediaBackfillExit(
				ctx.Err(),
				runErrors,
				rebuildCacheAfterWrite(ctx, cfg.DatabaseDSN(), state),
			)
		},
	}
	return cmd
}

func writeSlackMediaBackfillSummary(out io.Writer, teamID string, sum *slack.ImportSummary) {
	_, _ = fmt.Fprintf(out, "%s done in %s: %d messages, %d downloaded, %d still pending, %d skipped by policy",
		teamID, sum.Duration.Round(time.Second), sum.MessagesProcessed, sum.AttachmentsDownloaded,
		sum.AttachmentsPending, sum.AttachmentsSkipped)
	if sum.Errors > 0 {
		_, _ = fmt.Fprintf(out, ", %d errors", sum.Errors)
	}
	if sum.FirstMediaError != "" {
		_, _ = fmt.Fprintf(out, ", first media error: %s", textutil.SanitizeTerminal(sum.FirstMediaError))
	}
	_, _ = fmt.Fprintln(out)
}

func slackMediaBackfillExit(ctxErr error, runErrors []error, cacheErr error) error {
	if ctxErr != nil {
		return errors.Join(fmt.Errorf("interrupted: %w", ctxErr), cacheErr)
	}
	if len(runErrors) > 0 {
		return errors.Join(
			fmt.Errorf("%d workspace(s) failed: %w", len(runErrors), errors.Join(runErrors...)),
			cacheErr,
		)
	}
	return cacheErr
}

func init() {
	rootCmd.AddCommand(newBackfillSlackMediaCmd())
}
