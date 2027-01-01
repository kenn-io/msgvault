package cmd

import (
	"github.com/spf13/cobra"
)

func newBackfillDiscordMediaCmd(run func(cmd *cobra.Command, guild string, onlyIncomplete bool) error) *cobra.Command {
	var onlyIncomplete bool
	cmd := &cobra.Command{
		Use:     "backfill-discord-media [guild-id-or-name]",
		PreRunE: refuseBlankSelector("guild"),
		Short:   "Retry pending Discord attachment downloads",
		Long: `Refresh Discord message attachment metadata and retry pending media.

By default, every archived message with Discord attachments is scanned; already
complete messages are counted but require no download work. --only-incomplete
limits selection to messages that still have pending attachment rows.

Channels left out by the guild's include and exclude settings are not scanned.

With no guild argument, every registered guild is processed sequentially.
Source URLs are treated as private provenance and are never printed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			guild := ""
			if len(args) == 1 {
				guild = args[0]
			}
			return run(cmd, guild, onlyIncomplete)
		},
	}
	cmd.Flags().BoolVar(&onlyIncomplete, "only-incomplete", false, "retry only attachments that remain incomplete")
	return cmd
}

func init() {
	rootCmd.AddCommand(newBackfillDiscordMediaCmd(nil))
}
