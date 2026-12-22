package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/weechat"
)

func newImportWeechatCmd() *cobra.Command {
	var me []string
	var timezone string
	var settled bool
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
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			return runImportWeechat(cmd, weechat.ImportOptions{LogDir: args[0], Me: me, Location: location, Settled: settled})
		},
	}
	cmd.Flags().StringArrayVar(&me, "me", nil, "your IRC nick; repeat for each nick you have used (required)")
	cmd.Flags().StringVar(&timezone, "timezone", "", "IANA timezone of local log times; UTC times ignore it (required on Windows)")
	cmd.Flags().BoolVar(&settled, "settled", false, "WeeChat is not writing the logs: also import the last message of a log changed in the last three minutes")
	_ = cmd.MarkFlagRequired("me")
	return cmd
}

func runImportWeechat(cmd *cobra.Command, opts weechat.ImportOptions) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Re-run to continue.")
	defer stop()
	opts.Logger = state.logger
	summary, importErr := weechat.Import(ctx, st, opts)
	if summary.Networks == 0 {
		return importErr
	}
	// The importer confirms the --me nicks itself; a network name is not an
	// address, so no default identity is added here. The import committed:
	// a stop request that lands now must not skip the migration that follows.
	migrationErr := runPostSourceCreateMigrationsForInvocation(context.WithoutCancel(ctx), st, state)
	cacheErr := rebuildCacheAfterWrite(ctx, state.cfg.DatabaseDSN(), state)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "WeeChat IRC import: %d logs on %d networks\n  Messages: %d added, %d already archived\n  Skipped:  %d joins, parts and notices, %d malformed lines\n",
		summary.Files, summary.Networks, summary.MessagesAdded, summary.MessagesSkipped, summary.EventsSkipped, summary.MalformedLines)
	if summary.MessagesDeferred > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Deferred: %d (re-run after logs settle, or pass --settled if WeeChat is not writing them)\n",
			summary.MessagesDeferred)
	}
	return errors.Join(importErr, migrationErr, cacheErr)
}

func init() { importCmd.AddCommand(newImportWeechatCmd()) }
