package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/syncerr"
)

// commandRequest is one caller's command line for the daemon to run.
type commandRequest struct {
	api.CLIRunRequest

	emit func(stream, data string) error
	// interrupted reports a run that only its cancellation stopped. Without it
	// the caller sees "Interrupted".
	interrupted func(out *commandOutput, err error) error
}

// openArchive is what a command running in the daemon has besides its
// invocation. A command in the CLI has none and forwards itself instead.
type openArchive struct {
	api.CLIRunRequest

	store *store.Store
	// runningSweep is the people provider the daemon uses, which can differ from
	// the saved one.
	runningSweep peoplesweep.Config
}

type openArchiveKey struct{}

// runRequest runs command on the open archive with the saved settings, a log
// for its caller and its own output stream. The caller holds the operation gate
// and any attachment lease. An error that the command's caller has already seen
// comes back as cliSubprocessExitSentinel.
func (a *storeAPIAdapter) runRequest(ctx context.Context, req commandRequest, commands ...*cobra.Command) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	out := &commandOutput{emit: req.emit}
	defer out.close()
	var tree *cobra.Command
	err := func() (err error) {
		defer func() { syncerr.Recovered(recover(), &err) }()
		// A panic used to end the child process and with it the sync runs it had
		// open. End them here, before the panic is recovered.
		return a.store.OwnSyncRuns(ctx, func(ctx context.Context) error {
			return runManagedCLI(ctx, req.Args, out, func(root *cobra.Command) {
				tree = root
				root.AddCommand(commands...)
				root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error { return a.prepareRequest(cmd, req.CLIRunRequest) }
				silenceUsageInRunE(root)
			})
		})
	}()
	if failure := out.failure(); failure != nil {
		return failure
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrSyncPaused) {
		return out.write("outcome", "paused")
	}
	// After an unknown command or a panic, Cobra does not return the command.
	executed, _, _ := tree.Find(req.Args)
	diagnostic := classifyCommandError(executed, err, true)
	reported := errors.New(cliSubprocessExitSentinel)
	if ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
		if req.interrupted != nil {
			return req.interrupted(out, err)
		}
		diagnostic.Message, diagnostic.Hint = "Interrupted", ""
		reported = fmt.Errorf("%s: %w", cliSubprocessExitSentinel, err)
	} else {
		repairLogger(a.logger).Warn("command failed", "command", executed.CommandPath(), "error", err)
	}
	// Some commands print their own result for a failure.
	if executed == tree || !executed.SilenceErrors {
		renderCLIError(executed.ErrOrStderr(), diagnostic, cliJSONRequested(executed, req.Args))
	}
	if diagnostic.ExitCode > 0 {
		_ = out.write("exit_code", strconv.Itoa(diagnostic.ExitCode))
	}
	if failure := out.failure(); failure != nil {
		return failure
	}
	return reported
}

// runManagedCLI runs one request's command tree inside the daemon. A command that
// finishes before it notices a cancellation has succeeded.
func runManagedCLI(ctx context.Context, args []string, out *commandOutput, configure func(*cobra.Command)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out.cancel = cancel
	// This tree is private to the request: never reuse the global Cobra tree
	// or its root initialization, which changes process-wide logging state.
	root := &cobra.Command{Use: daemonService, SilenceErrors: true, SilenceUsage: true}
	clirun.AddLoggingFlags(root.PersistentFlags())
	configure(root)
	root.SetIn(strings.NewReader(""))
	root.SetOut(out.stream(cliStreamStdout))
	root.SetErr(out.stream(cliStreamStderr))
	root.SetArgs(args)
	return errors.Join(root.ExecuteContext(ctx), out.failure())
}

// commandOutput streams a command's output to its caller. Provider workers can
// write while the command does. The first failed write cancels the command.
type commandOutput struct {
	emit   func(stream, data string) error
	cancel context.CancelFunc
	mu     sync.Mutex
	err    error
	closed bool
}

func (o *commandOutput) stream(name string) io.Writer {
	return archiveOutput(func(data string) error { return o.write(name, data) })
}

func (o *commandOutput) write(stream, data string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil || o.closed {
		return o.err
	}
	if o.err = o.send(stream, data); o.err != nil {
		o.cancel()
	}
	return o.err
}

// send turns a panic into a failed write. The store can write a diagnostic while
// it holds a lock, and must still clean up.
func (o *commandOutput) send(stream, data string) (err error) {
	defer func() { syncerr.Recovered(recover(), &err) }()
	return o.emit(stream, data)
}

func (o *commandOutput) failure() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err
}

// close drops later writes, because the HTTP response ends with the command.
func (o *commandOutput) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
}

// prepareRequest gives cmd the saved configuration, which can be newer than the
// daemon's, and a logger that writes to its caller. Nothing changes for the
// daemon or other requests.
func (a *storeAPIAdapter) prepareRequest(cmd *cobra.Command, req api.CLIRunRequest) error {
	if err := cmd.ValidateFlagGroups(); err != nil {
		return usageErr(cmd, err)
	}
	if a.config == nil {
		return errors.New("configuration is unavailable")
	}
	saved, err := savedRequestConfig(a.config)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cfg := *saved
	running := a.publishedConfig(cmd.Context()).Vector
	if parent := cmd.Parent(); parent != nil && parent.Name() == personProviderCommandName {
		// Consent and its status are about the saved provider and policy. Only
		// the index stays the one that belongs to the open archive.
		cfg.Vector.Backend, cfg.Vector.DBPath, cfg.Vector.SkipExtensionCreate = running.Backend, running.DBPath, running.SkipExtensionCreate
	} else {
		// Everything else works on the index as the daemon uses it. A saved model
		// that is not in use yet must not change what an activation does.
		cfg.Vector = running
	}
	state := newInvocationWithLogger(a.logger)
	state.cfg, state.options, state.command, state.archive = &cfg, a.options, cmd, a.store
	// The caller and the saved settings choose the logging, not the flags that
	// the daemon was started with.
	flags := cmd.Flags()
	state.options.logLevel = invocationStringFlag(flags, "log-level")
	state.options.verbose = invocationBoolFlag(flags, "verbose")
	state.options.logSQL = invocationBoolFlag(flags, "log-sql")
	state.options.logSQLSlow = invocationInt64Flag(flags, "log-sql-slow-ms")
	if err := logging.ValidateLevel(state.options.logLevel); err != nil {
		return withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
	}
	trace, err := requestLogger(state, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	ctx := logging.WithLogger(withInvocation(cmd.Context(), state), state.logger)
	ctx = sqltrace.WithLogger(ctx, state.logger, trace)
	cmd.SetContext(context.WithValue(ctx, openArchiveKey{}, openArchive{CLIRunRequest: req, store: a.store, runningSweep: a.config.People.Sweep}))
	return nil
}

// savedRequestConfig applies settings saved since the daemon started. Storage
// locations stay with the archive the daemon has open.
func savedRequestConfig(running *config.Config) (*config.Config, error) {
	snapshot, err := config.ReadConfigFile(running.ConfigFilePath())
	if err != nil || !snapshot.Exists {
		return running, err
	}
	saved, err := running.ReloadClientConfigFile(snapshot)
	if err != nil {
		return nil, err
	}
	saved.Data = running.Data
	return saved, nil
}

// requestLogger makes state log to the request's caller, at the level the caller
// chose or else warnings only. SQL tracing asks for info-level output. Warnings
// also reach the logger that state had, the daemon's.
func requestLogger(state *invocation, stderr io.Writer) (sqltrace.Options, error) {
	trace := sqltrace.Options{
		FullTrace: state.options.logSQL || state.cfg.Log.SQLTrace,
		SlowMs:    cmp.Or(state.options.logSQLSlow, state.cfg.Log.SQLSlowMs),
	}
	level := cmp.Or(state.options.logLevel, state.cfg.Log.Level)
	if err := logging.ValidateLevel(level); err != nil {
		return trace, err
	}
	override := logging.ResolveConsoleLevel(level, state.options.verbose, true, false, true)
	human := override != nil
	if state.options.verbose {
		override = new(slog.LevelDebug)
	} else if trace.FullTrace {
		override = nil
		human = false
	}
	// Without a log file there is nothing to close.
	logs, err := logging.BuildHandler(logging.Options{FileDisabled: true, LevelString: level, LevelOverride: override, HumanConsole: human, Stderr: stderr})
	if err != nil {
		return trace, fmt.Errorf("build logger: %w", err)
	}
	state.logger = slog.New(slog.NewMultiHandler(logs.Handler, warningHandler{state.logger.Handler()}))
	return trace, nil
}

// warningHandler passes on warnings and errors only.
type warningHandler struct{ slog.Handler }

func (h warningHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn && h.Handler.Enabled(ctx, level)
}

func (h warningHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return warningHandler{h.Handler.WithAttrs(attrs)}
}

func (h warningHandler) WithGroup(name string) slog.Handler {
	return warningHandler{h.Handler.WithGroup(name)}
}

// noteInterrupt tells a caller that is still connected why the command is
// stopping. Call the returned function when the command ends. A command that
// stops at once may end before the note.
func noteInterrupt(cmd *cobra.Command, note string) func() bool {
	return context.AfterFunc(cmd.Context(), func() { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), note) })
}

// applySavedPolicy applies the conversation policy in the configuration file. It
// reads the file each time, because the settings can change during a long
// command. Without a readable file the archive keeps the policy it has, which can
// be newer than the settings the daemon started with.
func applySavedPolicy(ctx context.Context, st *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("conversation policy configuration is unavailable")
	}
	if file, err := config.ReadConfigFile(state.cfg.ConfigFilePath()); err == nil && file.Exists {
		if saved, err := state.cfg.ReloadClientConfigFile(file); err == nil {
			return initializeConversationPolicy(ctx, st, saved, time.Now())
		}
	}
	settings, err := st.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return fmt.Errorf("read retained conversation policy: %w", err)
	}
	return initializeConversationPolicySettings(ctx, st, settings, time.Now())
}

// preparePolicyWrite applies the conversation policy before a command writes
// messages. The returned function finishes derived cleanup, even after an
// interruption.
func preparePolicyWrite(ctx context.Context, st *store.Store) (func(), error) {
	if err := applySavedPolicy(ctx, st); err != nil {
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanup, st); err != nil {
			loggerFromContext(ctx).Warn("conversation policy derived cleanup pending", "error", err)
		}
	}, nil
}

// streamCacheBuild keeps DuckDB's SQLite library out of the daemon. Tests replace
// it, because the test binary has no build-cache command.
var streamCacheBuild = buildCacheSubprocessStream

// callerStderr discards what a scheduled job writes, because it has no caller.
func callerStderr(state *invocation) io.Writer {
	if state.command == nil {
		return io.Discard
	}
	return state.command.ErrOrStderr()
}

// refreshRequestCache is refreshCacheAfterDaemonWrite for a command that shows
// the build's progress to its caller.
func refreshRequestCache(ctx context.Context) error {
	state := invocationFromContext(ctx)
	return refreshCache(ctx, state.cfg, callerStderr(state), func(ctx context.Context) error {
		return buildRequestCache(ctx, state.command, buildCacheModeAuto)
	})
}

// refreshCacheAfterDaemonWrite publishes committed changes before a command
// finishes. The build runs in a separate process to keep DuckDB's SQLite out of
// the daemon.
func refreshCacheAfterDaemonWrite(ctx context.Context, cfg *config.Config, stderr io.Writer) error {
	return refreshCache(ctx, cfg, stderr, func(ctx context.Context) error { return buildCacheSubprocessForRun(ctx, false) })
}

// refreshCache runs build if the cache is stale, even if the caller
// disconnected. A canceled command gets canceledRefreshGrace, because it holds
// the archive meanwhile; a later refresh then finishes the work.
// stderr gets a line when another build has to end first.
func refreshCache(ctx context.Context, cfg *config.Config, stderr io.Writer, build func(context.Context) error) error {
	ctx, cancel := withCancelGrace(ctx)
	defer cancel()
	// A failed write would count as a failed check and force a full rebuild.
	notice := archiveOutput(func(data string) error {
		_, _ = io.WriteString(stderr, data)
		return nil
	})
	if !cachebuild.NeedsBuildWithNotice(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), notice).NeedsBuild {
		return nil
	}
	if err := build(ctx); err != nil {
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	return nil
}

// rebuildLockedCache rebuilds the cache for a command that holds its lock.
func rebuildLockedCache(ctx context.Context) error {
	return rebuildRequestCache(ctx, buildCacheModeLocked)
}

func rebuildRequestCache(ctx context.Context, mode buildCacheMode) error {
	ctx, cancel := withCancelGrace(ctx)
	defer cancel()
	if err := buildRequestCache(ctx, invocationFromContext(ctx).command, mode); err != nil {
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	return nil
}

func buildRequestCache(ctx context.Context, cmd *cobra.Command, mode buildCacheMode) error {
	return streamCacheBuild(ctx, mode, func(event api.CLICacheBuildEvent) error {
		out := cmd.OutOrStdout()
		if event.Type == cliStreamStderr {
			out = cmd.ErrOrStderr()
		}
		_, _ = io.WriteString(out, event.Data)
		return nil
	})
}

// canceledRefreshGrace matches the time a canceled child process gets to stop.
const canceledRefreshGrace = 30 * time.Second

// withCancelGrace returns a context that ends canceledRefreshGrace after ctx is
// canceled.
func withCancelGrace(ctx context.Context) (context.Context, context.CancelFunc) {
	graced, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(canceledRefreshGrace, cancel) })
	return graced, func() { stop(); cancel() }
}
