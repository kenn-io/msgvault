package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/synccmd"
)

// newDaemonSourceCommand returns a command tree for a source command that the
// daemon runs on its open archive, or nil for any other command. Every request
// gets its own tree, so parsed flags are never shared.
func newDaemonSourceCommand(args []string) *cobra.Command {
	if len(args) == 0 {
		return nil
	}
	root := &cobra.Command{Use: daemonService, SilenceErrors: true, SilenceUsage: true}
	switch args[0] {
	case "sync-calendar":
		root.AddCommand(newSyncCalendarCmd())
	case "add-chatwoot":
		root.AddCommand(newAddChatwootCmd())
	case "sync-chatwoot":
		root.AddCommand(newSyncChatwootCmd())
	case "add-twenty":
		root.AddCommand(newAddTwentyCmd())
	case "sync-twenty":
		root.AddCommand(newSyncTwentyCmd())
	case "sync-synctech-sms":
		root.AddCommand(newSyncSynctechSMSCmd())
	case "source":
		if len(args) < 2 {
			return nil
		}
		provider := &cobra.Command{Use: args[1]}
		switch args[1] {
		case "caldav":
			provider.AddCommand(newAddCalDAVCmd(), newSyncCalDAVCmd())
		case "feeds":
			provider.AddCommand(newAddFeedCmd(), newListFeedsCmd(), newRemoveFeedCmd(), newSyncFeedsCmd())
		case "github":
			provider.AddCommand(newSyncGitHubCmd())
		case "parcel":
			provider.AddCommand(newSyncParcelCmd())
		default:
			return nil
		}
		source := &cobra.Command{Use: "source"}
		source.AddCommand(provider)
		root.AddCommand(source)
	default:
		return nil
	}
	clirun.AddLoggingFlags(root.PersistentFlags())
	silenceUsageInRunE(root)
	return root
}

// sourceRequest is one source command running in the daemon.
type sourceRequest struct {
	cfg *config.Config
	cwd string
	env synccmd.SourceEnv
}

type sourceRequestKey struct{}

// sourceRequestFrom returns nil in the CLI, which sends the command to the daemon.
func sourceRequestFrom(cmd *cobra.Command) *sourceRequest {
	request, _ := cmd.Context().Value(sourceRequestKey{}).(*sourceRequest)
	return request
}

// path resolves a relative file name against the caller's directory.
func (r *sourceRequest) path(name string) string {
	if r.cwd == "" || filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(r.cwd, name)
}

// open prepares the archive for new messages. The returned function finishes
// derived cleanup, even after an interruption.
func (r *sourceRequest) open(ctx context.Context) (synccmd.SourceEnv, func(), error) {
	if err := initializeConversationPolicy(ctx, r.env.Store, r.cfg, time.Now()); err != nil {
		return r.env, nil, err
	}
	return r.env, func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanupCtx, r.env.Store); err != nil {
			r.env.Logger.Warn("conversation policy derived cleanup pending", "error", err)
		}
	}, nil
}

// noteInterrupt tells a caller that is still connected why the command is
// stopping. The returned function waits for a note that has started.
func (r *sourceRequest) noteInterrupt(cmd *cobra.Command, note string) func() {
	noted := make(chan struct{})
	stop := context.AfterFunc(cmd.Context(), func() {
		defer close(noted)
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
	})
	return func() {
		if !stop() {
			<-noted
		}
	}
}

// sourceEnv gives a source sync the configuration, logger and sync history of
// the current invocation.
func sourceEnv(ctx context.Context, st *store.Store) (synccmd.SourceEnv, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return synccmd.SourceEnv{}, errors.New("configuration is unavailable")
	}
	return synccmd.SourceEnv{
		Store: st, Config: state.cfg, Logger: loggerFromContext(ctx), Record: state.recordSyncOutcome,
		Migrate: func(ctx context.Context) error {
			return runPostSourceCreateMigrationsForInvocation(ctx, st, state)
		},
	}, nil
}

// runSourceCommand runs a source command on the open archive. It holds the
// attachment lease its caller took and streams output as the command writes it.
func (a *storeAPIAdapter) runSourceCommand(ctx context.Context, root *cobra.Command, req api.CLIRunRequest, emit func(stream, data string) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Provider workers can write while the command does.
	var mu sync.Mutex
	var streamErr error
	stream := func(name string) archiveOutput {
		return func(data string) error {
			mu.Lock()
			defer mu.Unlock()
			if streamErr == nil {
				if streamErr = emit(name, data); streamErr != nil {
					cancel()
				}
			}
			return streamErr
		}
	}
	stderr := stream(cliStreamStderr)
	root.SetArgs(req.Args)
	root.SetIn(http.NoBody)
	root.SetOut(stream(cliStreamStdout))
	root.SetErr(stderr)
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := cmd.ValidateFlagGroups(); err != nil {
			return usageErr(cmd, err)
		}
		return a.prepareSourceRequest(cmd, req.Cwd)
	}
	command := root
	func() {
		defer func() {
			if r := recover(); r != nil {
				repairLogger(a.logger).Error("source command panicked", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
				err = errors.New("unexpected internal failure")
			}
		}()
		command, err = root.ExecuteContextC(runCtx)
	}()
	mu.Lock()
	failed := streamErr
	mu.Unlock()
	if failed != nil {
		return failed
	}
	if err == nil {
		return nil
	}
	diagnostic := classifyCommandError(command, err, true)
	if ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
		diagnostic.Message, diagnostic.Hint = "Interrupted", ""
	}
	renderCLIError(stderr, diagnostic, cliJSONRequested(command, req.Args))
	if streamErr != nil {
		return streamErr
	}
	// The caller already has the error, so the client must not print another.
	return errors.New(cliSubprocessExitSentinel)
}

// prepareSourceRequest gives the command the saved configuration, which can be
// newer than the daemon's, and a logger that writes to the caller.
func (a *storeAPIAdapter) prepareSourceRequest(cmd *cobra.Command, cwd string) error {
	if a.config == nil {
		return errors.New("configuration is unavailable")
	}
	// Listener settings are the running daemon's, so a saved change to them
	// cannot fail a sync.
	bind := cmp.Or(a.config.Server.BindAddr, defaultDaemonBindAddr)
	cfg, err := config.LoadClientWithOverrides(a.options.cfgFile, a.config.HomeDir, config.RuntimeOverrides{
		BindAddr: &bind, APIPort: &a.config.Server.APIPort,
	})
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	// Tokens, attachments and the vector index stay with the archive the
	// daemon has open.
	cfg.Data = a.config.Data
	cfg.Vector = a.publishedConfig(cmd.Context()).Vector

	state := newInvocationWithLogger(a.logger)
	state.cfg, state.options, state.stderr = cfg, a.options, cmd.ErrOrStderr()
	flags := cmd.Flags()
	level := state.options.logLevel
	if flags.Changed("log-level") {
		level = invocationStringFlag(flags, "log-level")
	}
	explicit := level != ""
	if !explicit {
		level = cfg.Log.Level
	}
	if err := logging.ValidateLevel(level); err != nil {
		if explicit {
			return withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
		}
		return err
	}
	verbose := state.options.verbose
	if flags.Changed("verbose") {
		verbose = invocationBoolFlag(flags, "verbose")
	}
	trace := state.options.logSQL
	if flags.Changed("log-sql") {
		trace = invocationBoolFlag(flags, "log-sql")
	}
	trace = trace || cfg.Log.SQLTrace
	slow := state.options.logSQLSlow
	if flags.Changed("log-sql-slow-ms") {
		slow = invocationInt64Flag(flags, "log-sql-slow-ms")
	}
	if slow == 0 {
		slow = cfg.Log.SQLSlowMs
	}
	var override *slog.Level
	human := false
	if verbose {
		override = new(slog.LevelDebug)
	} else if !trace {
		override = logging.ResolveConsoleLevel(level, false, true, false, true)
		human = override != nil
	}
	logs, err := logging.BuildHandler(logging.Options{
		FileDisabled: true, LevelString: level, LevelOverride: override, HumanConsole: human, Stderr: cmd.ErrOrStderr(),
	})
	if err != nil {
		return fmt.Errorf("build logger: %w", err)
	}
	state.logger = slog.New(logs.Handler)

	ctx := withInvocation(cmd.Context(), state)
	ctx = sqltrace.WithLogger(ctx, state.logger, sqltrace.Options{FullTrace: trace, SlowMs: slow})
	env, err := sourceEnv(ctx, a.store)
	if err != nil {
		return err
	}
	cmd.SetContext(context.WithValue(ctx, sourceRequestKey{}, &sourceRequest{cfg: cfg, cwd: cwd, env: env}))
	return nil
}
