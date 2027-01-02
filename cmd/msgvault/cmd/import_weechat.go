package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/weechat"
)

func newImportWeechatCmd(run importRunner) *cobra.Command {
	var opts weechat.ImportOptions
	var timezone string
	cmd := &cobra.Command{
		Use:   "weechat <log-dir>",
		Short: "Import WeeChat IRC logs",
		Long: `Import IRC channels and private messages from the log files written by
WeeChat's logger plugin (irc.<network>.<buffer>.weechatlog) in its default
format. Both default time layouts are read, even in one log: UTC, the
default since WeeChat 4.8 (2025-12-06 10:00:01.123456Z), and local time, the
default before it (2025-12-06 10:00:01). An upgraded WeeChat keeps writing
local time until you run /reset logger.file.time_format.

Each chat line and /me action becomes one message; each network becomes one
account. Joins, parts, quits, mode and topic changes, notices and server
buffers are not imported. --me names your nick, and is repeated for every nick
you have used. Every --me nick applies to every imported network, so if nick
ownership differs across networks, import each network's logs from a separate
directory. --timezone names the zone WeeChat ran in and applies only to local
times; UTC times ignore it. On Unix, an omitted --timezone resolves the local
IANA zone; Windows has no dependable local IANA zone, so --timezone is
required there.

Re-running adds only the lines the archive lacks, so a growing log directory
can be imported again and again. Archived messages stay as first imported.
WeeChat may still be writing a log changed in the last three minutes, so that
log's last message waits for a later run unless --settled says the logs are
copies or WeeChat has stopped.

Examples:
  msgvault import weechat ~/.local/share/weechat/logs --me alex
  msgvault import weechat ./logs --me alex --me alex_ --timezone Europe/Berlin
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if timezone == "" {
				zone, err := resolveLocalTimezone()
				if err != nil {
					return fmt.Errorf("resolve local timezone; pass --timezone with an IANA name: %w", err)
				}
				timezone = zone
				if err := cmd.Flags().Set("timezone", zone); err != nil {
					return fmt.Errorf("forward resolved timezone: %w", err)
				}
			}
			location, err := time.LoadLocation(timezone)
			if err != nil {
				return usageErr(cmd, fmt.Errorf("--timezone: %w", err))
			}
			opts.LogDir, opts.Location = args[0], location
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Weechat(ctx, opts) })
		},
	}
	cmd.Flags().StringArrayVar(&opts.Me, "me", nil, "your IRC nick; repeat for each nick you have used (required)")
	cmd.Flags().StringVar(&timezone, "timezone", "", "IANA timezone of local log times; UTC times ignore it (required on Windows)")
	cmd.Flags().BoolVar(&opts.Settled, "settled", false, "WeeChat is not writing the logs: also import the last message of a log changed in the last three minutes")
	_ = cmd.MarkFlagRequired("me")
	return cmd
}

func init() { importCmd.AddCommand(newImportWeechatCmd(forwardImport)) }
