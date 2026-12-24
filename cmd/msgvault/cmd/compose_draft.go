package cmd

import (
	"errors"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newDraftComposeCommand())
}

func newDraftComposeCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "draft-compose",
		Short: "Create an email, native Beeper, or local chat draft",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			if !flags.Changed("conversation") {
				if flags.Changed("reply-to") {
					return usageErr(cmd, errors.New("--reply-to requires --conversation"))
				}
				if !flags.Changed("account") && !flags.Changed("source-id") {
					return usageErr(cmd, errors.New("--account or --source-id is required for drafts outside a conversation"))
				}
				if !flags.Changed("to") && !flags.Changed("cc") && !flags.Changed("bcc") {
					return usageErr(cmd, errors.New("at least one of --to, --cc, or --bcc is required for drafts outside a conversation"))
				}
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, nil)
		},
	}
	command.Flags().String("account", "", "source account or display name")
	command.Flags().Int64("source-id", 0, "exact source ID")
	command.Flags().String(draftFromFlag, "", "confirmed source identity for the draft")
	command.Flags().StringArray("to", nil, "recipient address, repeatable; for Beeper, the chat ID")
	command.Flags().StringArray("cc", nil, "Cc recipient address, repeatable")
	command.Flags().StringArray("bcc", nil, "Bcc recipient address, repeatable")
	command.Flags().String("subject", "", "draft subject")
	command.Flags().String("body", "", "draft body")
	command.Flags().Int64("conversation", 0, "chat conversation for a local draft")
	command.Flags().Int64("reply-to", 0, "archived chat message the local draft replies to")
	addDraftLintFlags(command)
	command.Flags().Bool(overrideReplyGatesFlag, false, "treat self-replies, addressing issues, and partial thread checks as warnings (requires --reply-to)")
	command.Flags().Bool("json", false, "emit one JSON result")
	return command
}
