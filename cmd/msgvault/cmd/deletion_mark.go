package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/deletioncmd"
)

func newDeletionMarkCommand() *cobra.Command {
	var ids string
	var undo bool
	cmd := &cobra.Command{
		Use:   "mark",
		Short: "Mark archived messages deleted at their source without purging them",
		Long: `Mark messages deleted at the source by internal message ID. Fast search and
sender totals update after the next cache refresh.
'msgvault gc' purges marked messages later, so many removals
share one database compaction. --undo clears the mark. The command changes
nothing unless every ID names an archived message, and it never contacts
message providers. Note that re-syncing live sources whose sync restores
reappearing messages (such as Slack, Discord, Signal, msmail, CalDAV, or
inline) clears the mark before 'msgvault gc' runs.`,
		Example: `  msgvault deletion mark --ids 101,102,103
  msgvault deletion mark --ids 101 --undo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			messageIDs, err := deletioncmd.ParseMessageIDs(ids)
			if err != nil {
				return validationErr(cmd, err)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			if err := s.SetMessagesDeletedFromSourceByID(cmd.Context(), messageIDs, !undo); err != nil {
				return err
			}
			if undo {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Cleared the deleted mark on %d message(s).\n", len(messageIDs))
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Marked %d message(s) deleted at the source.\n", len(messageIDs))
			}
			if err != nil {
				return fmt.Errorf("write output: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&ids, "ids", "", "comma-separated internal message IDs to mark")
	cmd.Flags().BoolVar(&undo, "undo", false, "clear the mark instead")
	_ = cmd.MarkFlagRequired("ids")
	return cmd
}
