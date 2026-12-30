package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.uber.org/fx"
)

type commandRuntime struct {
	fx.In
	Config    *config.Config
	Logger    *slog.Logger
	LogResult *logging.Result `optional:"true"`
}

// Cobra has parsed the flags and checked command admission at this point.
// Delegated clients never construct the local config or file logger.
func (inv *invocation) start(cmd *cobra.Command) error {
	inv.stop(cmd.Context()) // A reused command can re-enter PersistentPreRunE.
	providers := fx.Provide(loadCommandConfig, newCommandLogger)
	if isAgentMode(inv) {
		providers = fx.Supply(&config.Config{}, slog.New(slog.DiscardHandler))
	}
	ctx := cmd.Context()
	app, err := lifecycle.New(ctx, nil, fx.Supply(cmd, inv.options), providers,
		fx.Invoke(func(lc fx.Lifecycle, deps commandRuntime) {
			inv.cfg, inv.logResult, inv.logger = deps.Config, deps.LogResult, deps.Logger
			// Daemon clients use the command context for requests that outlive
			// RunE. Give pending reports their usual grace period before canceling.
			child, cancel := context.WithCancel(ctx)
			cmd.SetContext(child)
			lc.Append(fx.StopHook(func() {
				inv.sends.Wait(50 * time.Millisecond)
				cancel()
				cmd.SetContext(ctx)
				inv.cfg, inv.logResult = nil, nil
			}))
		}),
	)
	if err != nil {
		return err
	}
	if err := app.Start(ctx); err != nil {
		return err
	}
	inv.app = app
	return nil
}

func (inv *invocation) stop(ctx context.Context) {
	if inv.app != nil {
		// A signal must still allow the exit record to flush and the log to close.
		_ = inv.app.Stop(context.WithoutCancel(ctx))
		inv.app = nil
	}
}

func loadCommandConfig(cmd *cobra.Command, options invocationOptions) (*config.Config, error) {
	load := config.LoadClientWithOverrides
	if requiresStrictConfig(cmd) {
		load = config.LoadWithOverrides
	}
	cfg, err := load(options.cfgFile, options.homeDir, serveRuntimeOverrides(cmd))
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if options.remoteName != "" {
		if options.useLocal {
			return nil, withHint(usageErr(cmd, errors.New("--local and --remote are incompatible")), "drop --local to use the named remote, or drop --remote to use the local daemon")
		}
		if err := cfg.SelectRemote(options.remoteName); err != nil {
			return nil, err
		}
	}
	if err := cfg.EnsureHomeDir(); err != nil {
		return nil, fmt.Errorf(
			"create data directory %s: %w",
			cfg.HomeDir, err,
		)
	}

	return cfg, nil
}

func newCommandLogger(lc fx.Lifecycle, cmd *cobra.Command, options invocationOptions, cfg *config.Config) (*logging.Result, *slog.Logger, error) {
	// Resolve logging options. CLI flags override config;
	// --verbose forces debug level regardless of other
	// settings.
	var levelOverride *slog.Level
	if options.verbose {
		lv := slog.LevelDebug
		levelOverride = &lv
	}
	levelString := options.logLevel
	if levelString == "" {
		levelString = cfg.Log.Level
	}
	if err := logging.ValidateLevel(levelString); err != nil {
		if options.logLevel != "" {
			return nil, nil, withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
		}
		return nil, nil, err
	}
	logsDir := cfg.LogsDir()
	// File logging is opt-in: requires [log].enabled,
	// [log].dir, or --log-file. --no-log-file overrides.
	fileDisabled := options.noLogFile || (options.logFile == "" && !cfg.Log.Enabled && cfg.Log.Dir == "")

	// SQL tracing (--log-sql or [log].sql_trace) emits at INFO, so treat
	// it as an implicit request for info-level logging: skip the
	// interactive-terminal quieting below that would otherwise raise the
	// console level to WARN and suppress the very output the user asked for.
	sqlTrace := options.logSQL || cfg.Log.SQLTrace

	// When the stderr fallback is the only sink and the user
	// hasn't asked for a level, quiet routine INFO noise on an
	// interactive terminal. The terminal check preserves INFO
	// for the background daemon child (stderr → serve.log).
	// The same condition means a person is reading stderr, so
	// render records human-style (no timestamps or run_id)
	// instead of logfmt.
	humanConsole := false
	if levelOverride == nil && !sqlTrace {
		stderrIsTerminal := isatty.IsTerminal(os.Stderr.Fd()) ||
			isatty.IsCygwinTerminal(os.Stderr.Fd())
		if consoleLevel := logging.ResolveConsoleLevel(
			levelString, options.verbose, fileDisabled, stderrIsTerminal, isDaemonConsoleSubprocess(),
		); consoleLevel != nil {
			levelOverride = consoleLevel
			humanConsole = true
		}
	}

	result, err := logging.BuildHandler(logging.Options{
		LogsDir:       logsDir,
		FilePath:      options.logFile,
		FileDisabled:  fileDisabled,
		LevelOverride: levelOverride,
		LevelString:   levelString,
		HumanConsole:  humanConsole,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("build logger: %w", err)
	}
	logger := slog.New(result.Handler)
	previous := slog.Default()
	lc.Append(fx.StopHook(func() {
		slog.SetDefault(previous)
		result.Close()
	}))
	slog.SetDefault(logger)

	// Configure the store's SQL logging adapter now that
	// slog.Default is set. Flag overrides config; a zero
	// SlowMs falls back to the built-in default (100 ms).
	slowMs := options.logSQLSlow
	if slowMs == 0 {
		slowMs = cfg.Log.SQLSlowMs
	}
	sqltrace.Configure(sqltrace.Options{
		SlowMs:    slowMs,
		FullTrace: sqlTrace,
	})

	return result, logger, nil
}

// Commands acquire resources after validating their arguments. Some return a
// release function to the caller, others run entirely inside runClientCommand.
func startCommandGraph[P any](ctx context.Context, opts ...fx.Option) (P, *lifecycle.App, error) {
	var deps P
	app, err := lifecycle.New(ctx, nil, fx.Provide(func() context.Context { return ctx }), fx.Options(opts...), fx.Populate(&deps))
	if err != nil {
		return deps, nil, err
	}
	if err := app.Start(ctx); err != nil {
		return deps, nil, err
	}
	return deps, app, nil
}

// The root recovers panics outside RunE. Stop the graph even on that path.
func runClientCommand[P any](ctx context.Context, run func(context.Context, P) error, opts ...fx.Option) (err error) {
	deps, app, err := startCommandGraph[P](ctx, opts...)
	if err != nil {
		return err
	}
	defer func() {
		// A canceled request still needs to join workers and release the client.
		if stopErr := app.Stop(context.WithoutCancel(ctx)); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
	}()
	return run(ctx, deps)
}

func openCommandClient(ctx context.Context, lc fx.Lifecycle) (*daemonclient.Client, HTTPStoreInfo, error) {
	client, info, err := OpenHTTPStore(ctx)
	if err == nil {
		lc.Append(fx.StopHook(client.Close))
	}
	return client, info, err
}
