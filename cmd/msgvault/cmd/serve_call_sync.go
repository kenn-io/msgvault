package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/callsync"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

type callSyncFlags struct {
	limit       int
	after       string
	full, probe bool
}

// runCallSync runs inside the attachment lease. Keep flag values, output and
// errors local to the request, including when a provider or writer panics.
func (a *storeAPIAdapter) runCallSync(ctx context.Context, args []string, emit func(string, string) error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("unexpected internal failure")
		}
	}()
	var flags callSyncFlags
	var cmd *cobra.Command
	if args[0] == "sync-bland" {
		cmd = newSyncBlandCmd(&flags)
	} else {
		cmd = newSyncTwilioCmd(&flags)
	}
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
	cmd.SetArgs(args[1:])
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(out)
	cmd.SetErr(writer(cliStreamStderr))
	cmd.RunE = func(cmd *cobra.Command, positional []string) error {
		return a.syncCalls(ctx, cmd, flags, positional, out)
	}
	err = cmd.ExecuteContext(ctx)
	if writeErr != nil {
		return writeErr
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

func (a *storeAPIAdapter) syncCalls(ctx context.Context, cmd *cobra.Command, flags callSyncFlags, args []string, out archiveOutput) error {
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
	ctx = sqltrace.WithLogger(ctx, slog.New(logs.Handler), sqltrace.Options{FullTrace: trace, SlowMs: slow})

	var after time.Time
	if flags.after != "" {
		after, err = time.Parse(time.DateOnly, flags.after)
		if err != nil {
			return usageErr(cmd, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD): %w", flags.after, err))
		}
	}
	var sources []callsync.Source
	if cmd.Name() == "sync-bland" {
		entries := blandSources(cfg)
		if flags.probe {
			src, err := entries.one(args)
			if err != nil {
				return err
			}
			client, err := newBlandSourceClient(*src)
			if err != nil {
				return err
			}
			return runBlandProbe(ctx, out, client)
		}
		selected, err := entries.selected(args)
		if err != nil {
			return err
		}
		for _, src := range selected {
			sources = append(sources, blandCallSource(src))
		}
	} else {
		entries := twilioSources(cfg)
		if flags.probe {
			src, err := entries.one(args)
			if err != nil {
				return err
			}
			client, err := newTwilioSourceClient(*src)
			if err != nil {
				return err
			}
			return runTwilioProbe(ctx, out, client)
		}
		selected, err := entries.selected(args)
		if err != nil {
			return err
		}
		for _, src := range selected {
			sources = append(sources, twilioCallSource(src))
		}
	}

	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	var errs []error
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := src.Options.Identifier
		src.Options.AttachmentsDir = a.config.AttachmentsDir()
		src.Options.Limit = flags.limit
		src.Options.Full = flags.full || !after.IsZero()
		src.Options.CreatedAfter = after
		summary, err := src.Sync(ctx, a.store, len(args) > 0, func() error {
			return out(fmt.Sprintf("Syncing %s calls for %s\n\n", src.Label, id))
		})
		if summary != nil {
			writeCallSyncSummary(out, src.Label, cmd.Name(), id, summary, err != nil, callResumeFlags(flags.limit, flags.after, flags.full))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s sync %s failed: %w", src.Type, id, err))
		}
	}
	return errors.Join(errs...)
}
