package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importer"
)

func newMarkMissingCmd() *cobra.Command {
	var sourceID int64
	var dryRun bool
	var maxFraction float64
	cmd := &cobra.Command{
		Use:   "mark-missing <message-ids-file>",
		Short: "Mark imported mail deleted when its Message-ID is no longer at the source",
		Long: `Reconcile a file-imported mail source (Maildir, mbox, EML) against a complete
listing of the Message-IDs the source still holds, one per line (angle brackets
and a notmuch "id:" prefix are accepted). Messages whose Message-ID is absent
are marked deleted at the source: search stops showing them, and 'msgvault gc'
purges them later. A marked message whose Message-ID is listed again is
unmarked. Messages without a Message-ID are never marked.

The run refuses to mark more than --max-fraction of the source's live messages,
so a truncated listing cannot mark everything; a refused run changes nothing.
--max-fraction is above 0 and at most 1 (no limit). Use --dry-run to see the
counts.

Example:
  notmuch search --output=messages '*' > present.txt
  msgvault deletion mark-missing present.txt --source-id 1 --dry-run
`,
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
			listed, err := importer.ReadMessageIDs(f)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("read %s: %w", args[0], err)
			}
			if len(listed) == 0 {
				return fmt.Errorf("%s lists no Message-IDs", args[0])
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			res, err := importer.MarkMissingByMessageID(cmd.Context(), s, sourceID, listed,
				importer.PresenceOptions{DryRun: dryRun, MaxFraction: maxFraction})
			if err != nil && !errors.Is(err, importer.ErrTooManyMissing) {
				return err
			}
			summary := "%d live messages (%d without a Message-ID); marked %d deleted, restored %d\n"
			if dryRun || err != nil {
				summary = "%d live messages (%d without a Message-ID); would mark %d deleted, restore %d; nothing changed\n"
			}
			if _, werr := fmt.Fprintf(cmd.OutOrStdout(), summary, res.Live, res.NoMessageID, res.Missing, res.Restored); werr != nil {
				return fmt.Errorf("write mark-missing summary: %w", werr)
			}
			return err
		},
	}
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "source to reconcile (see account list)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report counts without changing anything")
	cmd.Flags().Float64Var(&maxFraction, "max-fraction", 0.02, "refuse to mark more than this share of live messages (above 0, at most 1)")
	return cmd
}
