package cmd

import "github.com/spf13/cobra"

func newMessageSendCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "send",
		Short: "Send text and/or one file to an archived Beeper chat",
		Long: `Send text, one local file, or both to an archived Beeper direct chat.

The source needs an enabled [[beeper.drafts]] grant, and the chat must be an
archive-verified direct route to one person. An account policy of off blocks
sending. Otherwise the person's policy must be send_allowed, or the account's
policy must be send_allowed if the person has no rule. Use 'msgvault person
read-delivery-policy' to inspect either rule. Text with draft lint errors is refused.

Each send is posted once and never retried. On remote_unknown, read the chat
before sending again. --file reads a file on the daemon host and needs the local
daemon. The sent message reaches the archive on the next Beeper sync.`,
		Example: "  msgvault message send --source-id 42 --to '!room:beeper.local' --body 'On my way'\n" +
			"  msgvault message send --source-id 42 --to '!room:beeper.local' --file ./photo.jpg --json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("file") {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, nil)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, nil)
		},
	}
	command.Flags().String("account", "", "source account or display name")
	command.Flags().Int64("source-id", 0, "exact source ID")
	command.Flags().String("to", "", "archived Beeper chat ID")
	command.Flags().String("body", "", "message text")
	command.Flags().String("file", "", "one local file to attach")
	command.Flags().Int64("reply-to", 0, "archived message ID in this chat to reply to")
	command.Flags().Bool("json", false, "emit one JSON result")
	return command
}
