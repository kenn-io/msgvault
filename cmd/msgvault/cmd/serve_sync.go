package cmd

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// Each attempt owns its credentials, logger and output. The stream can be
// written by provider workers as well as the foreground progress reporter.
func (a *storeAPIAdapter) syncAttempt(ctx context.Context, req api.CLISyncRequest, emit func(api.CLISyncEvent) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	run := func(ctx context.Context) (err error) {
		defer a.store.ReloadSQLitePlannerStatistics(ctx)
		defer func() {
			if r := recover(); r != nil {
				repairLogger(a.logger).Error("mail sync panicked", "panic", r)
				err = errors.New("mail sync failed unexpectedly")
			}
		}()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var mu sync.Mutex
		var streamErr error
		send := func(stream, data string) error {
			mu.Lock()
			defer mu.Unlock()
			if emit != nil && streamErr == nil {
				streamErr = emit(api.CLISyncEvent{Type: stream, Data: data})
				if streamErr != nil {
					cancel()
				}
			}
			return streamErr
		}
		stdout := archiveOutput(func(data string) error { return send(cliStreamStdout, data) })
		stderr := archiveOutput(func(data string) error { return send(cliStreamStderr, data) })
		err = a.syncMail(ctx, req, stdout, stderr)
		if streamErr != nil {
			return streamErr
		}
		if err == nil {
			return nil
		}
		if req.Full && ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
			if err := send("outcome", "interrupted"); err != nil {
				return err
			}
			return errCLIInterrupted
		}
		renderCLIError(stderr, classifyCLIError(nil, err), false)
		if streamErr != nil {
			return streamErr
		}
		return errors.New(cliSubprocessExitSentinel)
	}
	return a.store.OwnSyncRuns(ctx, func(ctx context.Context) error {
		return attachmentjobs.Ingest(ctx, a.attachmentMaintenance, run)
	})
}

func (a *storeAPIAdapter) syncMail(ctx context.Context, req api.CLISyncRequest, out, stderr io.Writer) error {
	if !req.Full {
		// The incremental route accepts only history recovery and folder filters.
		req.Query, req.After, req.Before, req.Limit, req.NoResume = "", "", "", 0, false
	}
	if err := validateMailRequest(req); err != nil {
		name := "sync"
		if req.Full {
			name = "sync-full"
		}
		return withHint(err, "run 'msgvault "+name+" --help' for flags and examples")
	}
	if a.config == nil {
		return errors.New("configuration is unavailable")
	}
	// Manual sync previously loaded the saved mail settings on each run.
	// Keep the daemon's storage locations paired with its open archive.
	state := newInvocationWithLogger(a.logger)
	state.options = a.options
	cfg, err := savedRequestConfig(a.config)
	if err != nil {
		return err
	}
	state.cfg = cfg
	// Registration may have stopped after saving the first source. Retry
	// deferred migrations with the daemon logger before opening the stream.
	daemonState := *state
	daemonCtx := withInvocation(ctx, &daemonState)
	migrate := func() error { return runServeMigrations(daemonCtx, a.store, &daemonState) }
	if err := migrate(); err != nil {
		return err
	}
	logger, trace, closeLogs, err := requestLogger(state, stderr)
	if err != nil {
		return err
	}
	defer closeLogs()
	state.logger = logger
	ctx = withInvocation(ctx, state)
	ctx = sqltrace.WithLogger(ctx, logger, trace)
	if err := initializeConversationPolicy(ctx, a.store, state.cfg, time.Now()); err != nil {
		return err
	}
	defer func() {
		// Finish derived cleanup even after an interrupted sync.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanupCtx, a.store); err != nil {
			state.logger.Warn("conversation policy derived cleanup pending", "error", err)
		}
	}()
	return runManualSync(ctx, a.store, req, out, migrate)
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

// requestLogger writes one request's log to its caller, at the level the caller
// chose or else warnings only. SQL tracing asks for info-level output.
func requestLogger(state *invocation, stderr io.Writer) (*slog.Logger, sqltrace.Options, func(), error) {
	trace := sqltrace.Options{
		FullTrace: state.options.logSQL || state.cfg.Log.SQLTrace,
		SlowMs:    cmp.Or(state.options.logSQLSlow, state.cfg.Log.SQLSlowMs),
	}
	level := cmp.Or(state.options.logLevel, state.cfg.Log.Level)
	if err := logging.ValidateLevel(level); err != nil {
		return nil, trace, nil, err
	}
	override := logging.ResolveConsoleLevel(level, state.options.verbose, true, false, true)
	human := override != nil
	if state.options.verbose {
		override = new(slog.LevelDebug)
	} else if trace.FullTrace {
		override = nil
		human = false
	}
	logs, err := logging.BuildHandler(logging.Options{FileDisabled: true, LevelString: level, LevelOverride: override, HumanConsole: human, Stderr: stderr})
	if err != nil {
		return nil, trace, nil, err
	}
	return slog.New(logs.Handler), trace, logs.Close, nil
}

// Direct HTTP callers bypass the CLI's flag checks. Never let a blank
// selector or filter silently widen a sync.
func validateMailRequest(req api.CLISyncRequest) error {
	if req.Email != "" && strings.TrimSpace(req.Email) == "" {
		return errors.New("invalid account: blank value")
	}
	if req.RecoverExpiredHistory && req.Email == "" && !req.SourceIDSet {
		return errors.New("--recover-expired-history requires one explicit Gmail account or --source-id")
	}
	if req.Query != "" && strings.TrimSpace(req.Query) == "" {
		return errors.New("invalid --query: blank value")
	}
	for _, v := range req.Folders {
		if strings.TrimSpace(v) == "" {
			return errors.New("--folder cannot be blank")
		}
	}
	for _, v := range req.SkipFolders {
		if strings.TrimSpace(v) == "" {
			return errors.New("invalid --skip-folder: blank value")
		}
	}
	return validateSyncDates(req.After, req.Before)
}
