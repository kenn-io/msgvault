package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/logging/logview"
)

func newLogsCmd() *cobra.Command {
	var (
		logsFollow bool
		logsLines  int
		logsRunID  string
		logsLevel  string
		logsAll    bool
		logsGrep   string
		logsPath   bool
	)

	logsCmd := &cobra.Command{
		Use:   "logs",
		Short: "View and tail msgvault's structured log files",
		Long: `Show msgvault's structured log output from the selected daemon's
on-disk logs: the JSON logs under <data dir>/logs and the background
daemon's <data dir>/serve.log. With [remote].url configured, this shows the
remote daemon's logs; otherwise it starts or contacts the local daemon.

By default this prints the last 50 lines of today's log file in a
compact, human-friendly format (level + run_id + message + the
interesting attrs). Use --follow to tail the file live, --run-id
to filter to a single invocation, --level to filter by severity,
or --grep to filter on a substring match across the whole record.

Examples:

  msgvault logs                       # last 50 lines of today's log
  msgvault logs -n 200 --follow       # tail with --follow
  msgvault logs --run-id a1b2c3d4     # just one run
  msgvault logs --level error         # only errors
  msgvault logs --grep deduplicate    # substring over the JSON
  msgvault logs --all                 # every log file we still have
  msgvault logs --path                # print the log path and exit`,
		Args: cobra.NoArgs,
	}

	logsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Validate --level up front (on the client, before proxying to the
		// daemon) so a typo fails fast with the allowed set instead of
		// silently matching nothing.
		if logsLevel != "" && !slices.Contains(validLogLevels, strings.ToLower(logsLevel)) {
			return usageErr(cmd, fmt.Errorf(
				"invalid --level: %q (want one of: %s)",
				logsLevel, strings.Join(validLogLevels, ", "),
			))
		}

		if sourceRequestFrom(cmd) == nil {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg

		dir := cfg.LogsDir()

		if logsPath {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), dir)
			return nil
		}

		files, err := logview.Files(dir, serveLogPath(cfg.Data.DataDir), logsAll)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No log files in %s\n", dir)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "(Nothing has been logged yet, or --no-log-file was used.)")
			return nil
		}

		filter := logview.Filter{
			RunID: logsRunID,
			Level: strings.ToLower(logsLevel),
			Grep:  logsGrep,
		}

		// Non-follow mode: load the requested file(s) and print the
		// last N filtered lines. "Last N" is computed against the
		// filtered subset so --run-id and --level behave intuitively.
		if !logsFollow {
			return logview.PrintTail(cmd.Context(), files, logsLines, filter, cmd.OutOrStdout())
		}

		// Follow mode: print the tail of the most recent file and
		// then stream new lines. --all is ignored because tailing
		// rotated files would be a trap.
		latest := files[len(files)-1]
		if err := logview.PrintTail(cmd.Context(),
			[]string{latest}, logsLines, filter, cmd.OutOrStdout(),
		); err != nil {
			return err
		}
		return logview.Follow(cmd.Context(), latest, filter, cmd.OutOrStdout())
	}

	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false,
		"follow today's log file as new lines are written")
	logsCmd.Flags().IntVarP(&logsLines, "lines", "n", 50,
		"number of trailing lines to show before following")
	logsCmd.Flags().StringVar(&logsRunID, "run-id", "",
		"filter to a single run (matches on prefix)")
	logsCmd.Flags().StringVar(&logsLevel, "level", "",
		"filter by log level: debug, info, warn, error")
	logsCmd.Flags().StringVar(&logsGrep, "grep", "",
		"substring filter applied to the raw JSON record")
	logsCmd.Flags().BoolVar(&logsAll, "all", false,
		"read every log file in the logs directory, not just today's")
	logsCmd.Flags().BoolVar(&logsPath, "path", false,
		"print the log directory path and exit")
	return logsCmd
}

// validLogLevels lists the accepted --level values, matching slog's levels.
var validLogLevels = []string{"debug", "info", "warn", "error"}

func init() { rootCmd.AddCommand(newLogsCmd()) }
