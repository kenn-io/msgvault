package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// Each request gets the same flags as the CLI and its own command and writers.
// Remote recorder uploads and the two interactive OAuth registrations use their own paths.
func (a *storeAPIAdapter) meetingCommand(name string, env map[string]string) *cobra.Command {
	var cmd *cobra.Command
	switch name {
	case "add-bland":
		cmd = newAddBlandCmd()
		cmd.RunE = a.addBland
	case "add-twilio":
		cmd = newAddTwilioCmd()
		cmd.RunE = a.addTwilio
	case "add-granola":
		cmd = newAddGranolaCmd()
		cmd.RunE = a.addGranola
	case "add-omi":
		cmd = newAddOmiCmd()
		cmd.RunE = a.addOmi
	case "add-hex":
		cmd = newAddHexCmd()
		cmd.RunE = a.addHex
	case "add-muesli":
		cmd = newAddMuesliCmd()
		cmd.RunE = a.addMuesli
	case "add-notion-meetings":
		cmd = newAddNotionMeetingsCmd()
		cmd.RunE = a.addNotionMeetings
	case "add-pocket":
		cmd = newAddPocketCmd()
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.addPocket(cmd, args, env) }
	case "sync-granola":
		cmd = newSyncGranolaCmd()
		cmd.RunE = a.syncGranola
	case "sync-omi":
		cmd = newSyncOmiCmd()
		cmd.RunE = a.syncOmi
	case "sync-hex":
		cmd = newSyncHexCmd()
		cmd.RunE = a.syncHex
	case "sync-muesli":
		cmd = newSyncMuesliCmd()
		cmd.RunE = a.syncMuesli
	case "sync-notion-meetings":
		cmd = newSyncNotionMeetingsCmd()
		cmd.RunE = a.syncNotionMeetings
	case "sync-circleback":
		cmd = newSyncCirclebackCmd()
		cmd.RunE = a.syncCircleback
	case "sync-plaud":
		cmd = newSyncPlaudCmd()
		cmd.RunE = a.syncPlaud
	case "sync-pocket":
		cmd = newSyncPocketCmd()
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.syncPocket(cmd, args, env) }
	case "sync-bland", "sync-twilio":
		var flags callSyncFlags
		if name == "sync-bland" {
			cmd = newSyncBlandCmd(&flags)
		} else {
			cmd = newSyncTwilioCmd(&flags)
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.syncCalls(cmd, flags, args) }
	default:
		return nil
	}
	return cmd
}

func (a *storeAPIAdapter) runMeetingCommand(ctx context.Context, cmd *cobra.Command, args []string, emit func(string, string) error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("unexpected internal failure")
		}
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	clirun.AddLoggingFlags(cmd.Flags())
	// A diagnostic can be emitted while the store holds a source lock or
	// transaction. Turn callback panics into write failures at that boundary
	// so the store can finish its normal cancellation and cleanup.
	send := func(stream, data string) (err error) {
		defer func() {
			if recover() != nil {
				err = errors.New("unexpected internal failure")
			}
		}()
		return emit(stream, data)
	}
	var writeErr error
	writer := func(stream string) archiveOutput {
		return func(data string) error {
			if writeErr == nil {
				writeErr = send(stream, data)
				if writeErr != nil {
					cancel()
				}
			}
			return writeErr
		}
	}
	out := writer(cliStreamStdout)
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(out)
	cmd.SetErr(writer(cliStreamStderr))

	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if a.config == nil {
			return errors.New("configuration is unavailable")
		}
		// Pick up saved credentials as the CLI did. Storage paths still belong to
		// the running daemon, even if the next startup will use another archive.
		cfg := a.config
		snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		if snapshot.Exists {
			cfg, err = a.config.ReloadClientConfigFile(snapshot)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			cfg.Data = a.config.Data
		}

		level, _ := cmd.Flags().GetString("log-level")
		if level == "" {
			level = cfg.Log.Level
		}
		if err := logging.ValidateLevel(level); err != nil {
			return err
		}
		trace, _ := cmd.Flags().GetBool("log-sql")
		trace = trace || cfg.Log.SQLTrace
		slow, _ := cmd.Flags().GetInt64("log-sql-slow-ms")
		if slow == 0 {
			slow = cfg.Log.SQLSlowMs
		}
		if verbose, _ := cmd.Flags().GetBool("verbose"); verbose {
			level = "debug"
		} else if level == "" && !trace {
			level = "warn"
		}
		logs, err := logging.BuildHandler(logging.Options{FileDisabled: true, Stderr: cmd.ErrOrStderr(), LevelString: level})
		if err != nil {
			return err
		}
		defer logs.Close()
		state := newInvocationWithLogger(slog.New(logs.Handler))
		state.cfg = cfg
		ctx := sqltrace.WithLogger(cmd.Context(), state.logger, sqltrace.Options{FullTrace: trace, SlowMs: slow})

		cmd.SetContext(withInvocation(ctx, state))
		if probe, _ := cmd.Flags().GetBool("probe"); !probe {
			defer a.store.ReloadSQLitePlannerStatistics(ctx)
		}
		return run(cmd, args)
	}
	err = cmd.ExecuteContext(ctx)
	if writeErr != nil {
		return writeErr
	}
	if errors.Is(err, ErrSyncPaused) {
		return send("outcome", "paused")
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", cmd.Name(), err)
	}
	// The proxy suppresses its own error line after a streamed diagnostic.
	var message strings.Builder
	renderCLIError(&message, classifyCommandError(cmd, err, true), false)
	if err := send(cliStreamStderr, message.String()); err != nil {
		return err
	}
	return errors.New(cliSubprocessExitSentinel)
}

func manualMeetingOptions(cmd *cobra.Command) (meetingsync.Options, error) {
	flags := cmd.Flags()
	var opts meetingsync.Options
	opts.Location = dayLocation(invocationFromCommand(cmd))
	opts.Limit, _ = flags.GetInt("limit")
	opts.Full, _ = flags.GetBool("full")
	after, _ := flags.GetString("after")
	if after != "" {
		parsed, err := time.Parse(time.DateOnly, after)
		if err != nil {
			return opts, usageErr(cmd, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD): %w", after, err))
		}
		opts.After = &parsed
	}
	opts.Progress = meetingProgress(cmd)
	return opts, nil
}

func meetingProgress(cmd *cobra.Command) func(string) {
	return func(line string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+line) }
}

func (a *storeAPIAdapter) registerMeeting(ctx context.Context, cmd *cobra.Command, kind, identifier, email string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := registerMeetingSource(ctx, cmd.OutOrStdout(), a.store, kind, identifier, email); err != nil {
		return err
	}
	if err := runStartupMigrationsTo(ctx, a.store, invocationFromCommand(cmd), cmd.ErrOrStderr()); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}

func writeMeetingSyncStart(cmd *cobra.Command, label, identifier string) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Syncing %s for %s\n\n", label, identifier); err != nil {
		return fmt.Errorf("write sync progress: %w", err)
	}
	return nil
}
