package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportInstagramCmd(run importRunner) *cobra.Command {
	var opts importcmd.InstagramOptions
	command := &cobra.Command{
		Use:   "instagram --account <handle> --self-name <display-name> <export-dir>",
		Short: "Import Instagram message JSON from a Meta data export",
		Long: `Import retained Instagram inbox chats, message requests, and available media
from an extracted Meta JSON account download.

Only <thread>/message_<N>.json files in inbox and message_requests under
your_instagram_activity/messages are supported; HTML, ZIP files, and other
layouts are not imported.

--account identifies the Instagram handle and --self-name marks sent messages
on an exact decoded display-name match. By default, the account owner's
identity is confirmed automatically for this source unless
--no-default-identity is set. Each run rereads the export, adding missing
messages and media without deleting archived history.

Examples:
  msgvault import instagram --account orbit.example --self-name "Nova Example" ./export
  msgvault import instagram --account orbit.example --self-name "Nova Example" --limit 100 ./export
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Account == "" || opts.SelfName == "" {
				return errors.New("--account and --self-name are required")
			}
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Instagram(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.Account, "account", "", "Instagram account handle (@ is optional; required)")
	command.Flags().StringVar(&opts.SelfName, "self-name", "", "exact Instagram export display name for sent messages (required)")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "limit number of new messages per run (0 = unlimited)")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, "do not save the account's default identity automatically")
	return command
}

func init() { importCmd.AddCommand(newImportInstagramCmd(forwardImport)) }
