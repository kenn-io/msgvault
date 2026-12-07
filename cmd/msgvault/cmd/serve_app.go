package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.uber.org/fx"
)

// The daemon is an fx application. Every component below is a constructor
// that takes what it uses, and each one that owns a resource registers the
// release next to the acquisition. The components are then released in
// reverse dependency order: the archive database closes after everything
// that reads it, and daemon ownership is released after the database.
//
// Startup has two phases. Building the components binds the listener, claims
// the archive, opens the database, and does everything else that can fail,
// without starting a goroutine that uses them. Only then do the start hooks
// run: serve the API, then start the background workers. A daemon that
// fails to start has run no worker, and slow work never delays the first
// response.
//
// Shutdown has one deadline, serveStopTimeout. The first stop hook refuses
// new archive operations, cancels every worker, scheduled job and archive
// operation a client asked for, ends the read requests still running after
// serveReadGrace, and joins the request handlers. The next joins the
// workers. The rest release resources. A request or worker still running at
// the deadline is named in the error, and no later hook runs: the archive
// database and daemon ownership stay as they are until the process exits,
// because the straggler may still be using them.

// serveFlags is the command that asked for the daemon.
type serveFlags struct {
	cmd   *cobra.Command
	state *invocation
}

// serveLaunch is what the startup preflight decided from the command line
// and the configuration. Every other component is built from it.
type serveLaunch struct {
	cmd   *cobra.Command
	state *invocation
	// cfg is the configuration in effect. configured is the one the command
	// loaded, which differs when a restart handed this daemon its listener.
	cfg        *config.Config
	configured *config.Config
	logger     *slog.Logger
	// cacheIntent is the analytics cache build the launcher asked for.
	cacheIntent startupCacheBuildIntent
}

// serveLifetime is the context the daemon's background work runs under.
type serveLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// serveExit records the failure that stops a running daemon, and reports on
// a stop that takes long.
type serveExit struct {
	shutdown fx.Shutdowner
	logger   *slog.Logger
	out      io.Writer
	mu       stdsync.Mutex
	err      error
	// stopReport says what a slow stop is waiting for. Nil until a stop
	// begins.
	stopReport *time.Timer
	// holdsArchive is true from the claim of the archive until its release.
	holdsArchive atomic.Bool
}

func provideServeExit(launch serveLaunch, shutdown fx.Shutdowner) *serveExit {
	return &serveExit{shutdown: shutdown, logger: launch.logger, out: launch.cmd.OutOrStdout()}
}

// fail stops the daemon and makes err the result of the serve command. The
// first failure is the one reported.
func (e *serveExit) fail(err error) {
	e.mu.Lock()
	if e.err == nil {
		e.err = err
	}
	e.mu.Unlock()
	_ = e.shutdown.Shutdown()
}

// reportSlowStop prints what the stop is still waiting for, once, if the
// daemon has not stopped after serveStopReportAfter. waiting returns the
// names of what is running then.
func (e *serveExit) reportSlowStop(waiting func() []string) {
	after := serveStopReportAfter
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopReport = time.AfterFunc(after, func() {
		names := waiting()
		if len(names) == 0 {
			_, _ = fmt.Fprintf(e.out, "Still stopping after %s: waiting for API requests to end.\n", after)
			return
		}
		_, _ = fmt.Fprintf(e.out, "Still stopping after %s: waiting for %s.\n", after, strings.Join(names, ", "))
	})
}

// result is what the serve command returns once the daemon has stopped.
// stopErr is a start or a shutdown that failed, which outranks the failure
// that began the shutdown.
func (e *serveExit) result(stopErr error) error {
	e.mu.Lock()
	if e.stopReport != nil {
		e.stopReport.Stop()
	}
	e.mu.Unlock()
	if stopErr != nil {
		if e.holdsArchive.Load() {
			// The stop gave up on something that may still use the archive,
			// so nothing was released. The user needs to know that the
			// archive was left open on purpose, and what frees it if this
			// process does not exit.
			stopErr = fmt.Errorf("%w; the archive was not closed because that work may still use it, and it is released when this process (pid %d) exits",
				stopErr, os.Getpid())
		}
		e.logger.Error("daemon stopped with an error", "error", stopErr)
		return stopErr
	}
	_, _ = fmt.Fprintln(e.out, "Shutdown complete.")
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

func runServe(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	state.liveMailClients = true
	ctx := cmd.Context()
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	var exit *serveExit
	app, err := lifecycle.New(ctx, state.logger,
		fx.StopTimeout(serveStopTimeout),
		fx.Supply(
			serveFlags{cmd: cmd, state: state},
			&serveLifetime{ctx: lifetime, cancel: cancel},
		),
		serveComponents,
		fx.Populate(&exit),
	)
	if err != nil {
		// The error is the one a component returned, worded for the user, and
		// callers match on its type.
		return err //nolint:wrapcheck // see above
	}
	return exit.result(app.Run(ctx))
}

var serveComponents = fx.Module("serve",
	fx.Provide(
		provideServeLaunch,
		provideServeExit,
		provideServeWorkers,
		provideServeListener,
		provideServeOwnership,
		provideServeTelemetry,
		provideServeStore,
		api.NewSerialOperationGate,
		provideServeIdle,
		provideServeAttachments,
		provideServeCacheRefresher,
		provideServeAnalytics,
		provideServeOAuth,
		provideServeSchedulers,
		provideServeCardDAV,
		provideServeCacheJobs,
		provideServeAPI,
		provideServeVectorInit,
		provideServeMetaWebhooks,
	),
	serveJobKinds,
	// Each of these registers workers and hooks for a part nothing else
	// depends on. serveDaemon is last: its start hooks must follow every
	// other start hook, and its stop hook must run before any of theirs.
	fx.Invoke(
		holdArchiveUpgrade,
		runServeConversationPolicy,
		runServeAnalyticsInit,
		runServeAPIBackground,
		watchServeSignals,
		serveDaemon,
	),
)

// provideServeWorkers holds every background worker until the daemon is
// serving, so that none competes with startup or runs on a start that
// failed.
//
// A worker that fails stops the daemon: one added with GoErr fails by
// returning an error, and any worker fails by panicking. The failure is the
// result of the serve command.
func provideServeWorkers(launch serveLaunch, life *serveLifetime, exit *serveExit) *lifecycle.Workers {
	workers := lifecycle.NewWorkers()
	workers.SetLogger(launch.logger)
	workers.Hold()
	workers.Go("worker-failure", func() {
		select {
		case <-workers.Failure():
			exit.fail(workers.Err())
		case <-life.ctx.Done():
		}
	})
	return workers
}

// backgroundTaskHealth reports the workers as the health route lists them.
func backgroundTaskHealth(workers *lifecycle.Workers) func() []api.BackgroundTaskHealth {
	return func() []api.BackgroundTaskHealth {
		snapshot := workers.Snapshot()
		tasks := make([]api.BackgroundTaskHealth, len(snapshot))
		for i, worker := range snapshot {
			task := api.BackgroundTaskHealth{Name: worker.Name, State: string(worker.State), Reason: worker.Reason}
			if !worker.StartedAt.IsZero() {
				task.StartedAt = &worker.StartedAt
			}
			if !worker.FinishedAt.IsZero() {
				task.FinishedAt = &worker.FinishedAt
			}
			// A cancelled worker's error is the cancellation.
			if worker.State == lifecycle.WorkerFailed {
				task.Error = worker.Err.Error()
			}
			tasks[i] = task
		}
		return tasks
	}
}

// provideServeLaunch runs the startup preflight: it resolves the listener a
// restart handed over, refuses to start beside a running daemon, and
// validates the configuration the other components are built from. Nothing
// is acquired before it passes.
func provideServeLaunch(flags serveFlags, life *serveLifetime) (serveLaunch, error) {
	state := flags.state
	// Resolve the interface before reserving a listener. Credential creation
	// waits until this process owns the daemon lock.
	configured := state.cfg
	cfg, _, err := restartServeConfig(flags.cmd, state)
	if err != nil {
		return serveLaunch{}, err
	}
	logger := state.logger
	if runtime := findAnyDaemonRuntimeContext(life.ctx, cfg.Data.DataDir); runtime != nil {
		return serveLaunch{}, daemonOwnerLockHeldError{url: urlFromDaemonRuntime(runtime)}
	}

	// Missing provider credentials should not prevent the daemon from serving
	// read-only HTTP requests against an import-only archive.
	if !hasServeOAuthConfig(cfg) {
		logger.Warn("OAuth/Microsoft credentials not configured - daemon will serve API requests, but scheduled provider syncs require credentials")
	}

	// Check for scheduled accounts (warn but don't fail - allows token upload first)
	if len(cfg.ScheduledAccounts()) == 0 {
		logger.Warn("no scheduled accounts configured - server will start but no syncs will run",
			"hint", "Add accounts to config.toml or upload tokens via API first")
	}
	if err := cfg.ConversationPolicySettings().Validate(); err != nil {
		return serveLaunch{}, fmt.Errorf("configure conversation policy: %w", err)
	}
	// Vector misconfiguration fails startup fast; the expensive backend
	// open/migrate/backfill runs in the background after the API server is
	// listening, so the TUI and other clients are not blocked by vector
	// maintenance.
	if err := precheckVectorFeatures(cfg.DatabaseDSN(), cfg); err != nil {
		return serveLaunch{}, fmt.Errorf("vector features: %w", err)
	}
	if !cfg.Vector.AnyLaneEnabled() {
		logger.Info("daemon startup step", "step", "skip_vector_backend", "enabled", false)
	}
	cacheIntent, err := startupCacheBuildIntentFromEnv()
	if err != nil {
		return serveLaunch{}, err
	}
	return serveLaunch{
		cmd: flags.cmd, state: state, cfg: cfg, configured: configured, logger: logger, cacheIntent: cacheIntent,
	}, nil
}

// serveListener is the API listener and the address clients discover. It is
// bound before the archive opens so the configured port is reserved first.
type serveListener struct {
	net.Listener

	bindAddr string
	// port is the port actually bound, not cfg.Server.APIPort: when api_port
	// is unset the listener binds an ephemeral port, and this is the one the
	// daemon runtime record advertises.
	port int
}

func provideServeListener(launch serveLaunch, life *serveLifetime, lc fx.Lifecycle) (serveListener, error) {
	cfg := launch.cfg
	bindAddr := cmp.Or(cfg.Server.BindAddr, defaultDaemonBindAddr)
	port, err := restartListenPort(cfg.Server.APIPort)
	if err != nil {
		return serveListener{}, err
	}
	listener, err := listenServeAPI(life.ctx, bindAddr, port)
	if err != nil {
		_ = os.Remove(restartPortPath(cfg.Data.DataDir))
		return serveListener{}, err
	}
	launch.logger.Info("Server listener bound", "address", listener.Addr().String(), "bind_source", cfg.BindAddressSource())
	boundPort, err := listenerPort(listener)
	if err != nil {
		_ = listener.Close()
		return serveListener{}, err
	}
	lc.Append(fx.StopHook(func() error {
		// The API server closes the listener when it shuts down. This close
		// is for a daemon that never served.
		_ = listener.Close()
		// Every other component has been released: a daemon that asked to
		// be restarted hands its address to the replacement.
		if launch.state.restart.Load() == nil {
			return nil
		}
		address := net.JoinHostPort(bindAddr, strconv.Itoa(boundPort))
		if err := os.WriteFile(restartPortPath(cfg.Data.DataDir), []byte(address), 0o600); err != nil {
			return fmt.Errorf("save restart listener: %w", err)
		}
		return nil
	}))
	return serveListener{Listener: listener, bindAddr: bindAddr, port: boundPort}, nil
}

// provideServeOwnership claims the archive for this process: the daemon
// lock, the write lock, and the runtime record that advertises the listener
// and the startup phase.
func provideServeOwnership(
	launch serveLaunch, life *serveLifetime, listener serveListener, workers *lifecycle.Workers, exit *serveExit, lc fx.Lifecycle,
) (*serveOwnership, error) {
	cfg, logger := launch.cfg, launch.logger
	ownership, err := claimServeOwnership(life.ctx, cfg, listener.bindAddr, listener.port, Version)
	if err != nil {
		return nil, fmt.Errorf("claim daemon ownership: %w", err)
	}
	exit.holdsArchive.Store(true)
	_ = os.Remove(restartPortPath(cfg.Data.DataDir))
	if !cfg.Server.HasCredentialSource() && !cfg.Server.AllowInsecure && cfg.Server.AuthenticationKey() != "" {
		logger.Info("Server API credential is persisted", "path", cfg.ServerKeyFilePath())
	}
	if cfg.Server.AuthenticationKey() != "" && len(cfg.Server.AuthenticationKey()) < 16 {
		logger.Warn("api_key is very short — use a randomly generated key of at least 32 characters")
	}
	workers.Go("runtime-record-heartbeat", func() {
		runtimeRecordHeartbeat(life.ctx, ownership, daemonRuntimeHeartbeatInterval)
	})
	lc.Append(fx.StopHook(func() {
		if err := ownership.Close(); err != nil {
			logger.Warn("release daemon ownership failed", "error", err)
		}
		exit.holdsArchive.Store(false)
	}))
	return ownership, nil
}

// setServeStartupPhase publishes what the starting daemon is doing.
func setServeStartupPhase(ownership *serveOwnership, logger *slog.Logger, phase string) {
	if err := ownership.SetStartupPhase(phase); err != nil {
		logger.Warn("update daemon startup phase failed", "error", err)
	}
}

// provideServeTelemetry takes the ownership so the reporter only touches a
// data directory this process owns.
func provideServeTelemetry(
	launch serveLaunch, life *serveLifetime, _ *serveOwnership, workers *lifecycle.Workers, lc fx.Lifecycle,
) *posthog.Reporter {
	reporter := telemetry.NewReporterOrDisabled(telemetry.Options{
		DataDir: launch.cfg.Data.DataDir, Version: Version, Commit: Commit,
	})
	workers.Go("telemetry-heartbeat", func() { posthog.RunHeartbeat(life.ctx, reporter, launch.logger) })
	lc.Append(fx.StopHook(func() { _ = reporter.Close() }))
	return reporter
}

// serveArchiveUpgrade is the part of an archive upgrade that runs after the
// daemon is serving, and what the rest of the daemon needs to know about it.
type serveArchiveUpgrade struct {
	// finish is the remaining work. It is nil when the archive needs none.
	finish          func(context.Context) error
	pending, failed atomic.Bool
	// ready is closed once the upgrade has finished, at once when none was
	// needed.
	ready chan struct{}
	// policyReady is closed once the conversation policy has caught up with
	// the upgraded archive. Background work that reads the whole archive
	// waits for it.
	policyReady chan struct{}
	// waiting are the workers that start when the upgrade finishes.
	waiting []func()
	// releaseGate gives up the operation gate the upgrade holds from the
	// moment the daemon starts. It does nothing when the gate is not held.
	releaseGate func()
}

// after adds a worker that has nothing to do until the upgrade has finished.
// The health route reports it as pending until then.
func (u *serveArchiveUpgrade) after(workers *lifecycle.Workers, name string, run func()) {
	if u.finish == nil {
		workers.Go(name, run)
		return
	}
	workers.Pending(name, "waiting for the archive upgrade")
	u.waiting = append(u.waiting, func() { workers.Go(name, run) })
}

// provideServeStore opens the archive database, which this process owns,
// installs the schema requests need, and recovers what the previous daemon
// left unfinished.
func provideServeStore(
	launch serveLaunch, life *serveLifetime, ownership *serveOwnership, lc fx.Lifecycle,
) (*store.Store, *serveArchiveUpgrade, error) {
	cfg, logger := launch.cfg, launch.logger
	dbPath := cfg.DatabaseDSN()
	setServeStartupPhase(ownership, logger, "opening archive database")
	logger.Info("daemon startup step", "step", "open_archive_database", "database", daemonStartupDatabaseLabel(dbPath))
	s, err := store.Open(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open database: %w", err)
	}
	lc.Append(fx.StopHook(func() {
		if err := s.Close(); err != nil {
			logger.Warn("close archive database failed", "error", err)
		}
	}))
	logger.Info("daemon startup step complete", "step", "open_archive_database")

	setServeStartupPhase(ownership, logger, "migrating archive schema")
	logger.Info("daemon startup step", "step", "init_archive_schema")
	// Under the daemon lifetime, not a background context: on an existing
	// archive this step can run long, and it runs before the daemon serves.
	// With a background context SIGINT and SIGTERM reach the process and
	// nothing happens. Cancelling here stops it at the next batch boundary,
	// keeps every batch already committed, and leaves the migration unmarked
	// so the next start resumes.
	finishUpgrade, err := prepareServeSchema(life.ctx, s)
	if err != nil {
		return nil, nil, fmt.Errorf("init schema: %w", err)
	}
	failedUnfinishedImports, err := s.FailUnfinishedSyncOperationsContext(life.ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("recover unfinished historical imports: %w", err)
	}
	if failedUnfinishedImports > 0 {
		logger.Warn("marked historical imports abandoned by the previous daemon as failed",
			"count", failedUnfinishedImports)
	}
	logger.Info("daemon startup step complete", "step", "init_archive_schema")
	if err := recoverNativeOperationRunsAtStartup(life.ctx, s, logger); err != nil {
		return nil, nil, err
	}
	// Legacy [identity] migration is deferred to the first scheduled sync's
	// runPostSourceCreateMigrations call, which fires AFTER that sync's
	// confirmDefaultIdentity. Calling the migration here would race
	// confirmDefaultIdentity for upgraded DBs with sources + a legacy
	// [identity] block — same ordering hole the ingest commands already
	// close by routing the legacy migration exclusively post-source-create.
	upgrade := &serveArchiveUpgrade{
		finish: finishUpgrade, ready: make(chan struct{}), policyReady: make(chan struct{}),
		releaseGate: func() {},
	}
	if finishUpgrade != nil {
		upgrade.pending.Store(true)
	} else {
		close(upgrade.ready)
	}
	return s, upgrade, nil
}

// provideServeIdle stops a background daemon nobody has used for a while.
// The tracker is nil for a daemon that does not stop when idle.
func provideServeIdle(launch serveLaunch, life *serveLifetime, workers *lifecycle.Workers, shutdown fx.Shutdowner) *api.IdleTracker {
	idle := newDaemonIdleTracker(launch.cfg, func() { _ = shutdown.Shutdown() }, launch.logger)
	if idle != nil {
		workers.Go("idle-shutdown", func() {
			idle.Touch()
			launch.logger.Info("background daemon idle shutdown enabled", "timeout", launch.cfg.Server.DaemonIdleTimeout)
			idle.Run(life.ctx)
		})
	}
	return idle
}

// provideServeAttachments opens attachment maintenance. It is closed on
// shutdown so cached pack readers don't hold attachment pack files open past
// the daemon's lifetime, which blocks deletion on Windows.
func provideServeAttachments(launch serveLaunch, s *store.Store, lc fx.Lifecycle) (*attachmentMaintenance, error) {
	cfg := launch.cfg
	maintenance, err := newAttachmentMaintenance(s, cfg.AttachmentsDir(), launch.logger, !cfg.Data.LooseAttachments)
	if err != nil {
		return nil, fmt.Errorf("open attachment maintenance: %w", err)
	}
	lc.Append(fx.StopHook(func() { _ = maintenance.close() }))
	return maintenance, nil
}

// provideServeCacheRefresher runs due analytics cache rebuilds off the
// scheduled job that asked for them, so a sync never holds the operation
// gate for a cache build.
func provideServeCacheRefresher(
	life *serveLifetime, idle *api.IdleTracker, upgrade *serveArchiveUpgrade, lc fx.Lifecycle,
) *backgroundCacheRefresher {
	refresher := newBackgroundCacheRefresher(life.ctx, nil, afterArchiveUpgrade{ready: upgrade.policyReady, work: idle})
	daemonCacheRefresher = refresher
	lc.Append(fx.StopHook(func(ctx context.Context) error {
		if err := refresher.Shutdown(ctx); err != nil {
			return fmt.Errorf("analytics cache refresh did not stop: %w", err)
		}
		daemonCacheRefresher = nil
		return nil
	}))
	return refresher
}

// serveAnalytics is the query engine the API starts with, and every engine
// the daemon opens after it. When async is set the analytics cache is
// prepared after the daemon is serving: init is the handle on that work, and
// the engine is replaced once the cache is ready.
type serveAnalytics struct {
	engine query.Engine
	mode   string
	async  bool
	init   *daemonAnalyticsInitHandle
}

func provideServeAnalytics(
	launch serveLaunch, life *serveLifetime, s *store.Store, ownership *serveOwnership,
	upgrade *serveArchiveUpgrade, lc fx.Lifecycle,
) (serveAnalytics, error) {
	cfg, logger := launch.cfg, launch.logger
	setServeStartupPhase(ownership, logger, "building analytics cache")
	logger.Info("daemon startup step", "step", "init_analytics_engine")
	engine, mode, cacheOutcome, async, err := prepareServeAnalyticsEngine(life.ctx, cfg, s, launch.cacheIntent)
	if launch.cacheIntent != startupCacheBuildIntentNone && !async {
		if outcomeErr := ownership.SetStartupCacheBuildOutcome(cacheOutcome); outcomeErr != nil {
			if engine != nil {
				_ = engine.Close()
			}
			return serveAnalytics{}, outcomeErr
		}
	}
	if err != nil {
		if engine != nil {
			_ = engine.Close()
		}
		return serveAnalytics{}, err
	}
	engine, mode, err = prepareUpgradeSQLReader(cfg, s, engine, mode, upgrade.finish != nil)
	if err != nil {
		return serveAnalytics{}, err
	}
	init := completedDaemonAnalyticsInitHandle()
	if async {
		init = newDaemonAnalyticsInitHandle()
	} else {
		logger.Info("daemon startup step complete", "step", "init_analytics_engine")
	}
	// Every request and worker that reads an engine has been joined by now.
	lc.Append(fx.StopHook(func() error { return closeDaemonAnalyticsEngines(engine, init) }))
	return serveAnalytics{engine: engine, mode: mode, async: async, init: init}, nil
}

// serveOAuthManagers returns the OAuth manager for a named app, building
// each one on first use.
type serveOAuthManagers func(ctx context.Context, appName string) (*oauth.Manager, error)

func provideServeOAuth(launch serveLaunch) serveOAuthManagers {
	return oauthManagerCache(launch.state)
}

// daemonSchedulers are the daemon scheduler, whose jobs hold the operation
// gate, and the one for media delivery. accounts is how many configured
// accounts were scheduled.
type daemonSchedulers struct {
	jobs, media *scheduler.Scheduler
	accounts    int
}

type serveSchedulerParams struct {
	fx.In

	Launch      serveLaunch
	Life        *serveLifetime
	Store       *store.Store
	Attachments *attachmentMaintenance
	Idle        *api.IdleTracker
	Gate        *api.SerialOperationGate
	Telemetry   *posthog.Reporter
	OAuth       serveOAuthManagers
	Workers     *lifecycle.Workers
	Kinds       []serveJobs `group:"serve_jobs"`
}

// provideServeSchedulers builds the schedulers and registers every job. No
// job runs until the schedulers start.
func provideServeSchedulers(in serveSchedulerParams) (daemonSchedulers, error) {
	cfg, logger, state, s, ctx := in.Launch.cfg, in.Launch.logger, in.Launch.state, in.Store, in.Life.ctx

	// Under scan-and-fill the Syncer needs no enqueuer: newly ingested
	// messages get embed_gen = NULL by column default and the embed worker
	// discovers them on its next run, so the sync path does not thread the
	// vector features.
	syncFunc := func(ctx context.Context, email string) error {
		ctx = withInvocation(ctx, state)
		return runScheduledSource(ctx, in.Attachments, true, func(ctx context.Context) error {
			return runScheduledSync(ctx, email, s, in.OAuth, state)
		})
	}

	state.syncFailures = &telemetry.SyncFailures{Capture: in.Telemetry.Capture}
	state.syncAttempts = newSyncAttempts(ctx, s, cfg.Sync.AlertCommand, logger)
	in.Workers.Go("sync-alerts", func() { state.syncAttempts.monitor.Run(ctx, syncAlertInterval) })
	sched, mediaSched := newServeSchedulers(syncFunc, logger, in.Idle, in.Gate, in.Telemetry.Capture)
	sched.WithRunWrapper(state.syncAttempts.wrap)
	sched.WithAccountPreemptionPolicy(func(identifier string) bool {
		return scheduledSyncPreemptible(ctx, s, identifier, logger)
	})

	count, errs := sched.AddAccountsFromConfig(cfg)
	for _, err := range errs {
		logger.Error("failed to schedule account", "error", err)
	}
	if count == 0 {
		logger.Warn("no accounts scheduled - upload tokens via API and add accounts to config.toml")
	}
	if err := registerServeJobs(in.Kinds, sched, mediaSched); err != nil {
		return daemonSchedulers{}, err
	}
	in.Workers.Go("scheduler", func() {
		// Stopping cancels the running jobs. The worker returns once they
		// have, so a job that ignores cancellation is named at the deadline.
		// Deferred, so a worker that panics still cancels the jobs it
		// started before the daemon closes the archive under them.
		defer func() { <-serveSchedulers{sched, mediaSched}.Stop().Done() }()
		sched.Start()
		startSQLiteMaintenanceJob(sched, s, logger)
		mediaSched.Start()
		for _, status := range sched.Status() {
			fmt.Printf("  %s: next sync at %s\n", status.Email, status.NextRun.Local().Format("2006-01-02 15:04:05"))
		}
		fmt.Println()
		<-ctx.Done()
		fmt.Println("Waiting for running syncs to complete...")
	})
	return daemonSchedulers{jobs: sched, media: mediaSched, accounts: count}, nil
}

func provideServeCardDAV(
	launch serveLaunch, life *serveLifetime, s *store.Store, schedulers daemonSchedulers,
	upgrade *serveArchiveUpgrade, workers *lifecycle.Workers,
) (*api.CardDAVController, error) {
	controller, err := api.NewCardDAVController(launch.cfg, s, launch.logger)
	if err != nil {
		return nil, fmt.Errorf("configure CardDAV: %w", err)
	}
	controller.SetConnectionScheduleReconciler(func(name string, cardDAVConfig config.CardDAVConfig, service api.CardDAVOperations) error {
		return reconcileCardDAVSchedulerJob(schedulers.jobs, cardDAVConfig, service, launch.logger, name, launch.state, upgrade.pending.Load)
	})
	workers.Go("carddav-schedule-reconcile", func() {
		runCardDAVScheduleReconcile(life.ctx, controller.ReconcileSchedule, launch.logger)
	})
	return controller, nil
}

func provideServeCacheJobs(launch serveLaunch, life *serveLifetime, idle *api.IdleTracker) *cacheBuildJobs {
	jobs := newCacheBuildJobs(life.ctx, idle, nil)
	jobs.logger = launch.logger
	return jobs
}

type serveAPIParams struct {
	fx.In

	Launch         serveLaunch
	Life           *serveLifetime
	Shutdown       fx.Shutdowner
	Listener       serveListener
	Ownership      *serveOwnership
	Telemetry      *posthog.Reporter
	Store          *store.Store
	Upgrade        *serveArchiveUpgrade
	Gate           *api.SerialOperationGate
	Idle           *api.IdleTracker
	Attachments    *attachmentMaintenance
	CacheRefresher *backgroundCacheRefresher
	Analytics      serveAnalytics
	OAuth          serveOAuthManagers
	Schedulers     daemonSchedulers
	CardDAV        *api.CardDAVController
	CacheJobs      *cacheBuildJobs
	Workers        *lifecycle.Workers
}

// provideServeAPI builds the API server and the store adapter it serves
// from. The two are one component: the adapter activates the analytics
// cache through the server it was built for.
func provideServeAPI(in serveAPIParams) (*api.Server, *storeAPIAdapter) {
	cfg, logger, state, cmd := in.Launch.cfg, in.Launch.logger, in.Launch.state, in.Launch.cmd
	ctx, s := in.Life.ctx, in.Store
	configured, bindAddr, boundPort := in.Launch.configured, in.Listener.bindAddr, in.Listener.port
	operationGate, idleTracker, attachmentMaint := in.Gate, in.Idle, in.Attachments
	sched, mediaSched, cacheJobs := in.Schedulers.jobs, in.Schedulers.media, in.CacheJobs
	getOAuthMgr, telemetryReporter := in.OAuth, in.Telemetry

	refreshCacheAfterWrite := func(_ context.Context, label string) error {
		// The write is already durable. Keep the refresh independent of the
		// client, but let daemon shutdown stop it before the store closes.
		return daemonCacheRefreshError(ctx, rebuildCacheAfterScheduledSync(ctx, label))
	}
	meetingImporter := meetingimport.NewImporter(s, meetingimport.Hooks{
		AfterSourceSetup: func() error {
			return runPostSourceCreateMigrationsForInvocation(ctx, s, state)
		},
		RefreshCache: refreshCacheAfterWrite,
	}).WithLogger(logger)
	messageImporter := messageimport.NewImporter(s, messageimport.Hooks{
		AfterSourceSetup: func() error {
			return runPostSourceCreateMigrationsForInvocation(ctx, s, state)
		},
		RefreshCache: refreshCacheAfterWrite,
	}).WithLogger(logger)
	storeAdapter := &storeAPIAdapter{
		store:                  s,
		operationGate:          operationGate,
		embeddingsScheduler:    sched,
		config:                 cfg,
		options:                state.options,
		logger:                 logger,
		draftPolicy:            snapshotIMAPDraftPolicy(cfg),
		gmailDraftPolicy:       snapshotGmailDraftPolicy(cfg),
		beeperDraftPolicy:      snapshotBeeperDraftPolicy(cfg),
		draftCacheRefresh:      refreshCacheAfterWrite,
		attachmentMaintenance:  attachmentMaint,
		meetingImporter:        meetingImporter,
		messageImporter:        messageImporter,
		analyticsDir:           cfg.AnalyticsDir(),
		cacheJobs:              cacheJobs,
		personEnrichmentConfig: cfg.People.Enrichment,
		lookupEnv:              personEnrichmentEnvironmentLookup(cfg),
	}
	schedAdapter := &schedulerAdapter{scheduler: sched, media: mediaSched}

	messageRecordings, err := newMessageRecordingReader(ctx, s, cfg.Integrations.Docbank)
	if err != nil {
		logger.Warn("Message transcripts unavailable", "error", err)
	}
	docbankAttachments, err := newDocbankAttachmentReader(ctx, s, cfg.Integrations.Docbank, messageRecordings.Client)
	if err != nil {
		logger.Warn("Attachment mirror status unavailable", "error", err)
	}

	// Create and start API server
	var apiServer *api.Server
	apiOpts := api.ServerOptions{
		Config:         cfg,
		Store:          storeAdapter,
		SavedViewStore: s,
		Engine:         in.Analytics.engine,
		SQLQueryRunner: func(requestCtx context.Context, sql string, fresh bool) (*query.QueryResult, *api.CacheBuildAccepted, error) {
			if apiServer == nil {
				return nil, nil, errors.New("daemon API server unavailable")
			}
			return runDaemonSQLQueryWithJobs(requestCtx, cfg, s, apiServer.QueryEngineForRequest(requestCtx), sql, daemonSQLQueryOptions{fresh: fresh}, cacheJobs)
		},
		ArchiveSQLQueryRunner: func(requestCtx context.Context, sql string, fresh bool) (*query.QueryResult, *api.CacheBuildAccepted, error) {
			return runDaemonSQLQueryWithJobs(requestCtx, cfg, s, nil, sql, daemonSQLQueryOptions{fresh: fresh, archiveOnly: true}, cacheJobs)
		},
		CacheBuildStatusReader: cacheJobs.status,
		ShutdownReadGrace:      serveReadGrace,
		BackupQuiesce:          daemonBackupQuiesce(in.CacheRefresher, cacheJobs, cfg.AnalyticsDir()),
		ShutdownToken:          in.Ownership.shutdownToken,
		ShutdownFunc:           func() { _ = in.Shutdown.Shutdown() },
		RestartFunc: func(ctx context.Context) error {
			fresh, err := config.LoadWithOverrides(state.options.cfgFile, state.options.homeDir, serveRuntimeOverrides(cmd))
			if err != nil {
				return err
			}
			if err := prepareServeConfig(fresh); err != nil {
				return err
			}
			if err := fresh.ValidateRemoteClientKeys(); err != nil {
				return err
			}
			if err := logging.ValidateLevel(cmp.Or(state.options.logLevel, fresh.Log.Level)); err != nil {
				return err
			}
			if fresh.Activity.Schedule != "" {
				if err := scheduler.ValidateCronExpr(fresh.Activity.Schedule); err != nil {
					return err
				}
			}
			if fresh.People.Sweep.Enabled {
				if err := scheduler.ValidateCronExpr(fresh.People.Sweep.Schedule); err != nil {
					return err
				}
			}
			connections := make(map[string]config.CardDAVConfig, len(fresh.CardDAVConnections)+1)
			connections[config.DefaultCardDAVConnection] = fresh.CardDAV
			maps.Copy(connections, fresh.CardDAVConnections)
			for name, connection := range connections {
				if connection.Enabled && connection.Schedule != "" {
					if err := scheduler.ValidateCronExpr(connection.Schedule); err != nil {
						return fmt.Errorf("CardDAV connection %q: %w", name, err)
					}
				}
			}
			if fresh.People.Enrichment.Enabled {
				if err := scheduler.ValidateCronExpr(fresh.People.Enrichment.Schedule); err != nil {
					return err
				}
				if _, err := personEnrichmentScheduleSuppressionHasher(personEnrichmentEnvironmentLookup(fresh), fresh.People.Enrichment.SuppressionKeyEnv); err != nil {
					return err
				}
				catalog, err := s.BuildPersonFactCatalogContext(ctx, true)
				if err != nil {
					return fmt.Errorf("build person enrichment target catalog: %w", err)
				}
				for _, provider := range fresh.People.Enrichment.Providers {
					if provider.Enabled {
						if _, err := provider.Profile(catalog); err != nil {
							return fmt.Errorf("build person enrichment profile %q: %w", provider.Name, err)
						}
					}
				}
			}
			if err := validateRestartListener(fresh, configured, bindAddr, boundPort); err != nil {
				return err
			}
			if err := precheckVectorFeatures(fresh.DatabaseDSN(), fresh); err != nil {
				return err
			}
			return recordRestart(ctx, state, boundPort)
		},
		Scheduler:                     schedAdapter,
		CardDAV:                       in.CardDAV,
		Logger:                        logger,
		DaemonVersion:                 Version,
		AnalyticsMode:                 in.Analytics.mode,
		AnalyticsInitializationActive: in.Analytics.async,
		IdleTracker:                   idleTracker,
		OperationGate:                 operationGate,
		ArchiveUpgradePending:         in.Upgrade.pending.Load,
		ArchiveUpgradeFailed:          in.Upgrade.failed.Load,
		OperationHistoryReader:        storeAdapter,
		BlobStore:                     attachmentMaint.blob,
		TelemetryCapture:              telemetry.CaptureHandler(telemetryReporter, cfg.Data.DataDir),
		MessageRecordings:             messageRecordings,
		DocbankAttachments:            docbankAttachments,
		FailingSources:                state.syncAttempts.monitor.Failing,
		BackgroundTasks:               backgroundTaskHealth(in.Workers),
	}
	apiOpts.GmailProfileAddress = func(ctx context.Context, source *store.Source) (string, error) {
		client, serviceAccount, err := newDaemonGmailClient(
			ctx, source.Identifier, source, getOAuthMgr, state, oauth.Scopes,
		)
		if err != nil {
			return "", err
		}
		defer func() { _ = client.Close() }()
		profile, err := client.GetProfile(ctx)
		if err != nil {
			classified := provideridentity.ClassifyGmailProfileError(err, serviceAccount)
			return "", fmt.Errorf("read authenticated Gmail profile: %w", classified)
		}
		if profile == nil {
			return "", errors.New("authenticated Gmail profile is missing")
		}
		return profile.EmailAddress, nil
	}
	applyServerRuntimeConfig(&apiOpts, cfg)
	if cfg.Vector.AnyLaneEnabled() {
		apiOpts.VectorStatus = api.VectorStatusInitializing
	}
	apiServer = api.NewServerWithOptions(apiOpts)
	storeAdapter.activateAnalyticsCache = newDaemonAnalyticsCacheActivator(cfg, s, apiServer, in.Upgrade.policyReady, in.Analytics.init)
	if cfg.People.Sweep.Enabled {
		// The daemon owns the people sweep worker, so it owns manual brief
		// generation: POST /api/v1/people/{id}/brief/generate reports
		// unavailable in every process that does not.
		apiServer.SetPersonBriefGenerator(newPersonBriefManualRun(cfg, s))
	}
	return apiServer, storeAdapter
}

// provideServeVectorInit returns the handle on the vector backend, which a
// worker opens, migrates, and backfills after the daemon is serving. Vector
// endpoints report it as initializing until then.
func provideServeVectorInit(
	launch serveLaunch, life *serveLifetime, s *store.Store, upgrade *serveArchiveUpgrade,
	gate *api.SerialOperationGate, idle *api.IdleTracker, attachments *attachmentMaintenance,
	analytics serveAnalytics, schedulers daemonSchedulers, server *api.Server,
	workers *lifecycle.Workers, lc fx.Lifecycle,
) *vectorInitHandle {
	handle := newServeVectorInit(
		life.ctx, s, launch.cfg.DatabaseDSN(),
		afterArchiveUpgrade{
			ready: upgrade.policyReady,
			work:  combineWorkTrackers(idle, labelWorkTracker(gate, "background embedding work")),
		},
		server, schedulers.jobs, attachments.blob,
	)
	if handle.work != nil {
		upgrade.after(workers, "vector-init", func() {
			// Wait for the analytics initializer to publish its startup
			// barrier before vector initialization can compete for shared
			// archive resources.
			_ = analytics.init.WaitStarted(life.ctx)
			handle.run()
		})
	}
	// The worker has been joined, so the backend it opened is final.
	lc.Append(fx.StopHook(func() { handle.CloseFeatures(launch.logger) }))
	return handle
}

// provideServeMetaWebhooks binds the Meta webhook receiver, which serves
// deliveries once the daemon is serving. A receiver that fails stops the
// daemon.
func provideServeMetaWebhooks(
	launch serveLaunch, life *serveLifetime, s *store.Store, gate *api.SerialOperationGate, idle *api.IdleTracker,
	workers *lifecycle.Workers, lc fx.Lifecycle,
) (*metaWebhookRuntime, error) {
	receiver, err := newMetaWebhooks(life.ctx, launch.cfg, s, idle,
		combineWorkTrackers(idle, labelWorkTracker(gate, "a Meta webhook delivery")))
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(receiver.close))
	workers.GoErr("meta-webhooks", func() error { return receiver.run(life.ctx) })
	return receiver, nil
}

// holdArchiveUpgrade takes the operation gate for an unfinished archive
// upgrade before the daemon serves, so that no request or scheduled job
// writes to the archive first, and finishes the upgrade in a worker.
// Constructors that take the gate for their own setup have returned by the
// time a start hook runs.
func holdArchiveUpgrade(
	launch serveLaunch, life *serveLifetime, s *store.Store, upgrade *serveArchiveUpgrade,
	gate *api.SerialOperationGate, idle *api.IdleTracker, workers *lifecycle.Workers, lc fx.Lifecycle,
) {
	if upgrade.finish == nil {
		return
	}
	lc.Append(fx.StartHook(func(ctx context.Context) error {
		held, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
		if !ok {
			return context.Cause(ctx)
		}
		upgrade.releaseGate = stdsync.OnceFunc(held)
		return nil
	}))
	workers.Go("archive-upgrade", func() {
		runArchiveUpgrade(life.ctx, upgrade.finish, s.SchemaWriteReady, gate, func() { upgrade.releaseGate() }, idle,
			&upgrade.pending, &upgrade.failed, upgrade.ready, launch.logger)
		select {
		case <-upgrade.ready:
			for _, start := range upgrade.waiting {
				start()
			}
		default:
			// The daemon is stopping with the upgrade unfinished.
		}
	})
}

// runServeConversationPolicy brings the conversation policy up to date once
// the archive upgrade has finished, and keeps it current.
func runServeConversationPolicy(
	launch serveLaunch, life *serveLifetime, s *store.Store, upgrade *serveArchiveUpgrade,
	idle *api.IdleTracker, refresher *backgroundCacheRefresher, workers *lifecycle.Workers,
) {
	cfg, logger, ctx := launch.cfg, launch.logger, life.ctx
	workers.Go("conversation-policy", func() {
		lastPolicyRevision, revErr := s.ConversationPolicyRevision(ctx)
		havePolicyRevision := revErr == nil
		if revErr != nil && ctx.Err() == nil {
			logger.Warn("read initial conversation policy revision failed", "error", revErr)
		}
		runConversationPolicyBackground(ctx, s, cfg, idle, upgrade.ready, upgrade.policyReady, currentConversationPolicySettingsSource(launch.state), nil, func(err error) {
			if err != nil && ctx.Err() == nil {
				logger.Warn("conversation policy refresh failed; retrying in 1 minute", "error", err)
			}
			// Existing cache admission rejects stale revisions while this rebuild runs.
			if ctx.Err() == nil {
				revision, readErr := s.ConversationPolicyRevision(ctx)
				if readErr == nil {
					if havePolicyRevision && revision != lastPolicyRevision && cfg.Analytics.AutoBuildCache && !s.IsPostgreSQL() {
						refresher.Request("conversation-policy")
					}
					lastPolicyRevision = revision
					havePolicyRevision = true
				}
			}
		})
	})
}

// runServeAnalyticsInit prepares the analytics cache after the daemon is
// serving. A required cache that cannot be prepared stops the daemon.
func runServeAnalyticsInit(
	launch serveLaunch, life *serveLifetime, s *store.Store, ownership *serveOwnership, upgrade *serveArchiveUpgrade,
	idle *api.IdleTracker, analytics serveAnalytics, server *api.Server, workers *lifecycle.Workers,
) {
	if !analytics.async {
		return
	}
	workers.GoErr("analytics-init", func() error {
		runDaemonAnalyticsInitializer(
			life.ctx, launch.cfg, s, launch.cacheIntent, server, ownership,
			afterArchiveUpgrade{ready: upgrade.policyReady, work: daemonAnalyticsCacheWorkTracker(idle)},
			upgrade.finish != nil, analytics.init,
		)
		if err := analytics.init.Err(); err != nil && life.ctx.Err() == nil {
			fmt.Printf("\nAnalytics initialization error: %v\n", err)
			return fmt.Errorf("analytics initialization: %w", err)
		}
		return nil
	})
}

// runServeAPIBackground starts the work the API server runs beside its
// requests: account attribution recovery, native MCP discovery, and local
// embeddings setup.
func runServeAPIBackground(
	launch serveLaunch, life *serveLifetime, s *store.Store, gate *api.SerialOperationGate,
	attachments *attachmentMaintenance, schedulers daemonSchedulers, server *api.Server,
	adapter *storeAPIAdapter, vectors *vectorInitHandle, workers *lifecycle.Workers,
) {
	localController := &localEmbeddingsController{
		state: launch.state, store: s, dbPath: launch.cfg.DatabaseDSN(), handle: vectors, server: server,
		scheduler: schedulers.jobs, gate: gate, runner: adapter, openers: []visual.StreamOpener{attachments.blob},
		inspect: embedlocal.Inspect, install: embedlocal.Install, choice: embedlocal.ChoiceRecorded,
		serverFor: embedlocal.ServerFor,
	}
	server.SetLocalEmbeddings(localController)
	workers.Go("api-background", func() {
		server.StartAccountAttributionRecovery()
		server.StartLocalEmbeddings(localController.Start)
	})
	workers.Go("mcp-init", func() { runServeMCP(life.ctx, launch.cmd, server, launch.state) })
}

// watchServeSignals reports the signal that stops a foreground daemon. The
// command's root context ends on the same signal and stops a daemon that is
// still starting.
func watchServeSignals(launch serveLaunch, life *serveLifetime, shutdown fx.Shutdowner, workers *lifecycle.Workers, lc fx.Lifecycle) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	lc.Append(fx.StopHook(func() { signal.Stop(signals) }))
	workers.Go("signals", func() {
		select {
		case sig := <-signals:
			launch.logger.Info("received shutdown signal", "signal", sig)
			fmt.Printf("\nReceived %s, shutting down...\n", sig)
			_ = shutdown.Shutdown()
		case <-life.ctx.Done():
		}
	})
}

type serveDaemonParams struct {
	fx.In

	Lifecycle fx.Lifecycle
	Launch    serveLaunch
	Life      *serveLifetime
	Exit      *serveExit
	Workers   *lifecycle.Workers
	Listener  serveListener
	Ownership *serveOwnership
	Upgrade   *serveArchiveUpgrade
	Gate      *api.SerialOperationGate
	// The schedulers start and stop in a worker.
	Schedulers daemonSchedulers
	CacheJobs  *cacheBuildJobs
	Server     *api.Server
	// The receiver and the vector backend have no consumer in every
	// configuration. Asking for them here builds them.
	MetaWebhooks *metaWebhookRuntime
	Vectors      *vectorInitHandle
}

// serveDaemon registers the order the daemon starts and stops in: serve the
// API, start the background workers, and (stop only) begin the drain. The
// hooks stop in the reverse order, so the drain begins first, and requests
// and workers are joined before any component they use is released.
func serveDaemon(in serveDaemonParams) {
	cfg, logger := in.Launch.cfg, in.Launch.logger
	// served is closed when the listener goroutine returns. It is nil until
	// the daemon serves.
	var served chan struct{}
	in.Lifecycle.Append(fx.StartHook(func(ctx context.Context) error {
		apiAddr := in.Listener.Addr().String()
		// Readiness is published before serving: a client that got a
		// response can rely on the runtime record saying startup finished.
		setServeStartupPhase(in.Ownership, logger, "")
		logger.Info("daemon startup step", "step", "start_api_server", "bind", apiAddr)
		served = make(chan struct{})
		// Not under ctx: a cancelled start may win this wait before the
		// listener goroutine is scheduled, and shutdown must not release
		// what that goroutine is about to use.
		settled, serveReturned := context.WithCancel(context.WithoutCancel(ctx))
		// The goroutine learns from serving whether its failure stops a
		// running daemon or is the reason this hook fails.
		result, serving := make(chan error, 1), make(chan bool, 1)
		go func() {
			defer close(served)
			err := startServeAPIServer(in.Server, in.Listener)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			result <- err
			serveReturned()
			if err != nil && <-serving {
				logger.Error("API server error", "error", err)
				fmt.Printf("\nAPI server error: %v\n", err)
				in.Exit.fail(fmt.Errorf("API server: %w", err))
			}
		}()
		if err := in.Server.WaitStarted(settled); err != nil {
			serving <- false
			if settled.Err() != nil {
				// The server returned before it reported a start.
				if serveErr := <-result; serveErr != nil {
					err = serveErr
				}
			}
			return fmt.Errorf("API server: %w", err)
		}
		serving <- true
		fmt.Printf("msgvault daemon started\n")
		fmt.Printf("  API server: http://%s\n", apiAddr)
		fmt.Printf("  Scheduled accounts: %d\n", in.Schedulers.accounts)
		fmt.Printf("  Data directory: %s\n", cfg.Data.DataDir)
		fmt.Println()
		fmt.Println("Press Ctrl+C to stop.")
		fmt.Println()
		return nil
	}))
	// Every holder of the operation gate is a request or a worker, and both
	// have been joined when this hook runs. It is the last check before the
	// components they wrote through are released.
	in.Lifecycle.Append(fx.StopHook(func(ctx context.Context) error {
		// The upgrade worker gives the gate up when it returns. This is for a
		// daemon that stopped before the worker started.
		in.Upgrade.releaseGate()
		if err := in.Gate.Wait(ctx); err != nil {
			label, _, _ := in.Gate.Holder()
			return fmt.Errorf("archive operation %q did not finish: %w", label, err)
		}
		return nil
	}))
	in.Workers.Attach(in.Lifecycle)
	in.Lifecycle.Append(fx.StopHook(func(ctx context.Context) error {
		in.Exit.reportSlowStop(func() []string { return stillRunning(in.Workers, in.Gate) })
		return drainServe(ctx, in.Launch.cmd.OutOrStdout(), in.Gate, in.Life.cancel, in.Server, served, in.CacheJobs)
	}))
}

// stillRunning names what a stopping daemon is waiting for: the archive
// operation that holds the gate, and the background tasks that have not
// returned.
func stillRunning(workers *lifecycle.Workers, gate *api.SerialOperationGate) []string {
	var names []string
	if label, _, busy := gate.Holder(); busy {
		names = append(names, label)
	}
	for _, worker := range workers.Snapshot() {
		if worker.State == lifecycle.WorkerRunning {
			names = append(names, worker.Name)
		}
	}
	return names
}

// drainServe is the first step of a daemon stop. It refuses new archive
// operations, tells the workers and the scheduled jobs to stop, and shuts
// the API server down, which waits for the request handlers.
//
// The server cancels an archive operation a client asked for at once. An
// import, a sync or a deletion run saves its progress and its caller runs it
// again, so a stop does not wait for one to finish. A request that only
// reads has serveReadGrace to finish and is then ended.
func drainServe(
	ctx context.Context, out io.Writer, gate *api.SerialOperationGate, cancel context.CancelFunc,
	server *api.Server, served <-chan struct{}, cacheJobs *cacheBuildJobs,
) error {
	gate.StartDrain()
	cancel()
	_, _ = fmt.Fprintln(out, "Shutting down API server...")
	if label, _, busy := gate.Holder(); busy {
		_, _ = fmt.Fprintf(out, "Cancelling %s...\n", label)
	}
	if err := server.Shutdown(ctx); err != nil {
		return fmt.Errorf("API requests did not finish: %w", err)
	}
	if served != nil {
		select {
		case <-served:
		case <-ctx.Done():
			return fmt.Errorf("API listener did not stop: %w", context.Cause(ctx))
		}
	}
	if !cacheJobs.waitContext(ctx) {
		return fmt.Errorf("analytics cache build did not stop: %w", context.Cause(ctx))
	}
	return nil
}
