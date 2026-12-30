package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
)

func init() {
	rootCmd.AddCommand(newDraftForwardCommand())
}

func newDraftForwardCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "draft-forward <message-id>",
		Short: "Create an IMAP or Gmail draft forwarding an archived message",
		Args:  cobra.ExactArgs(1),
		RunE:  runDraftCommand(api.DraftForward),
	}
	command.Flags().String(draftFromFlag, "", "confirmed destination source identity for the draft")
	command.Flags().StringArray("to", nil, "recipient address, repeatable")
	command.Flags().StringArray("cc", nil, "Cc recipient address, repeatable")
	command.Flags().StringArray("bcc", nil, "Bcc recipient address, repeatable")
	command.Flags().String("account", "", "destination source account or display name")
	command.Flags().Int64("source-id", 0, "exact destination source ID")
	command.Flags().String("body", "", "forwarding note")
	addDraftLintFlags(command)
	command.Flags().Bool("json", false, "emit one JSON result")
	command.MarkFlagsOneRequired("account", "source-id")
	command.MarkFlagsOneRequired("to", "cc", "bcc")
	return command
}
