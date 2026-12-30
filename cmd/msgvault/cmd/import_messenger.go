package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportMessengerCmd(run importRunner) *cobra.Command {
	var opts importcmd.MessengerOptions
	command := &cobra.Command{
		Use:   "import-messenger <dyi-export-dir>",
		Short: "Import Facebook Messenger from a Meta data export",
		Long: `Import Facebook Messenger conversations from a DYI export (JSON or HTML).

Both JSON and HTML DYI formats are supported. When a thread contains both, the
JSON form wins because it preserves timestamps at millisecond precision and
reactions with relational fidelity. Use --format both to import both copies
into a single conversation with disambiguated source_message_id values.

Participants are synthesized as <slug>@facebook.messenger addresses. Two
participants whose display names produce the same slug are merged with a
warning — DYI exports do not expose stable user IDs, so this is the best we
can do without false-splitting one person into two phantom participants.

Your own identifier is required via --me and must itself be a
<slug>@facebook.messenger address; this value becomes the source identifier
and drives is_from_me on outbound messages.

HTML exports do not expose timezone information; timestamps are stored as
UTC. JSON exports have millisecond-precision timestamps that are preserved
verbatim.

Examples:
  msgvault import-messenger --me test.user@facebook.messenger ~/downloads/facebook-export
  msgvault import-messenger --me test.user@facebook.messenger --format both ./dyi
  msgvault import-messenger --me test.user@facebook.messenger --limit 100 ./dyi
  `,

		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Messenger(ctx, opts) })
		},
	}
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	command.Flags().StringVar(&opts.Me, "me", "", "your <slug>@facebook.messenger identifier (required)")
	command.Flags().StringVar(&opts.Format, "format", "auto", "format to import: auto|json|html|both")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "limit number of messages (for testing)")
	command.Flags().BoolVar(&opts.NoResume, "no-resume", false, "ignore any existing checkpoint and start fresh")
	command.Flags().IntVar(&opts.CheckpointEvery, "checkpoint-interval", 200, "checkpoint every N messages")
	_ = command.MarkFlagRequired("me")
	return command
}

func init() { rootCmd.AddCommand(newImportMessengerCmd(forwardImport)) }
