package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/store"
)

func newDeletionMarkCommand(st *store.Store) *cobra.Command {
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
reappearing messages (such as Slack, Discord, msmail, CalDAV, or inline) clears
the mark before 'msgvault gc' runs. Signal Android backup imports keep deletion
marks across reruns so older backups cannot restore messages deleted for
everyone; clear a manual mark on a Signal message with --undo.`,
		Example: `  msgvault deletion mark --ids 101,102,103
  msgvault deletion mark --ids 101 --undo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if st == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			messageIDs, err := deletioncmd.ParseMessageIDs(ids)
			if err != nil {
				return validationErr(cmd, err)
			}
			finish, err := preparePolicyWrite(cmd.Context(), st)
			if err != nil {
				return err
			}
			defer finish()
			return deletioncmd.Mark(cmd.Context(), st, cmd.OutOrStdout(), messageIDs, undo)
		},
	}
	cmd.Flags().StringVar(&ids, "ids", "", "comma-separated internal message IDs to mark")
	cmd.Flags().BoolVar(&undo, "undo", false, "clear the mark instead")
	_ = cmd.MarkFlagRequired("ids")
	return cmd
}
