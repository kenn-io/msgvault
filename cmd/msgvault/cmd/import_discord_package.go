package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportDiscordPackageCmd(run importRunner) *cobra.Command {
	var opts importcmd.DiscordPackageOptions
	command := &cobra.Command{
		Use:   "import-discord-package <package-dir>",
		Short: "Import a Discord sent-message package",
		Long: `Import sent messages from an extracted official Discord data package.

Supports JSON or legacy CSV transcripts.
Sent messages only, including DMs.
Attachment URLs remain links. No media is downloaded.
Re-importing updates existing messages and completes interrupted imports.
Run on the daemon host with a local extracted directory; ZIP input is unsupported.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.DiscordPackage(ctx, opts) })
		},
	}
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return command
}

func init() { rootCmd.AddCommand(newImportDiscordPackageCmd(forwardImport)) }
