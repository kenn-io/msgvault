package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportXCmd(run importRunner) *cobra.Command {
	var opts importcmd.XOptions
	cmd := &cobra.Command{
		Use: "import-x <archive-dir>", Short: "Import X direct-message archives",
		Long: `Import supplied direct and group DMs from an extracted X account archive.

Accepts direct-messages.js, direct-messages-group.js and numbered parts in
an archive root or its data directory. Uses account.js to identify the owner;
conflicting --me overrides are rejected. Available local media is copied;
URLs are never fetched.

Re-running safely skips archived messages and retries missing media. Original
message JSON is retained. Service events are skipped as messages.
Adds observed group members without inferring message recipients.
Only supplied archive history is covered, without claims about deleted or
newer encrypted chats. HTML-only exports and ZIP files are not supported.

Examples:
  msgvault import-x ~/Downloads/x-archive
  msgvault import-x --me 100001 ./archive/data
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.X(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Me, "me", "", "your numeric X account ID (required without account.js)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}
func init() { rootCmd.AddCommand(newImportXCmd(forwardImport)) }
