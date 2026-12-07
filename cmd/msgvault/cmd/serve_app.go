package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/lifecycle"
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

// serveRun is what the serving loop tells the release hooks: which resources
// it handed to the API server, and whether shutdown left anything running
// that may still use the archive.
type serveRun struct {
	cleanupSafe            bool
	listenerReserved       bool
	analyticsServerStarted bool
	cacheRefresherStopped  bool
	analyticsInit          *daemonAnalyticsInitHandle
	vectorInit             *vectorInitHandle
	// analyticsReady is closed once analyticsInit has its final value.
	analyticsReady chan struct{}
}

func runServe(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	state.liveMailClients = true
	lifetime, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	return lifecycle.OneShot(cmd.Context(), serveUntilStopped,
		fx.StopTimeout(serveStopGraceTimeout),
		fx.Supply(
			serveFlags{cmd: cmd, state: state},
			&serveLifetime{ctx: lifetime, cancel: cancel},
			&serveRun{cleanupSafe: true, listenerReserved: true, analyticsReady: make(chan struct{})},
		),
		serveComponents,
	)
}

var serveComponents = fx.Module("serve",
	fx.Provide(
		provideServeLaunch,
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
	),
	serveJobKinds,
)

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

func provideServeListener(launch serveLaunch, life *serveLifetime, run *serveRun, lc fx.Lifecycle) (serveListener, error) {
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
	lc.Append(fx.StopHook(func() {
		if run.listenerReserved {
			_ = listener.Close()
		}
	}))
	boundPort, err := listenerPort(listener)
	if err != nil {
		return serveListener{}, err
	}
	return serveListener{Listener: listener, bindAddr: bindAddr, port: boundPort}, nil
}

// provideServeOwnership claims the archive for this process: the daemon
// lock, the write lock, and the runtime record that advertises the listener
// and the startup phase.
func provideServeOwnership(launch serveLaunch, life *serveLifetime, listener serveListener, lc fx.Lifecycle) (*serveOwnership, error) {
	cfg, logger := launch.cfg, launch.logger
	ownership, err := claimServeOwnership(life.ctx, cfg, listener.bindAddr, listener.port, Version)
	if err != nil {
		return nil, fmt.Errorf("claim daemon ownership: %w", err)
	}
	_ = os.Remove(restartPortPath(cfg.Data.DataDir))
	if !cfg.Server.HasCredentialSource() && !cfg.Server.AllowInsecure && cfg.Server.AuthenticationKey() != "" {
		logger.Info("Server API credential is persisted", "path", cfg.ServerKeyFilePath())
	}
	if cfg.Server.AuthenticationKey() != "" && len(cfg.Server.AuthenticationKey()) < 16 {
		logger.Warn("api_key is very short — use a randomly generated key of at least 32 characters")
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(life.ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		runtimeRecordHeartbeat(heartbeatCtx, ownership, daemonRuntimeHeartbeatInterval)
	}()
	lc.Append(fx.StopHook(func() {
		stopHeartbeat()
		<-heartbeatDone
		if err := ownership.Close(); err != nil {
			logger.Warn("release daemon ownership failed", "error", err)
		}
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
func provideServeTelemetry(launch serveLaunch, _ *serveOwnership, lc fx.Lifecycle) *posthog.Reporter {
	reporter := telemetry.NewReporterOrDisabled(telemetry.Options{
		DataDir: launch.cfg.Data.DataDir, Version: Version, Commit: Commit,
	})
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
}

// provideServeStore opens the archive database, which this process owns,
// installs the schema requests need, and recovers what the previous daemon
// left unfinished.
func provideServeStore(
	launch serveLaunch, life *serveLifetime, ownership *serveOwnership, run *serveRun, lc fx.Lifecycle,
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
		if !run.cleanupSafe {
			logger.Warn("archive database cleanup skipped", "error", "daemon shutdown did not complete safely")
			return
		}
		if err := closeDaemonStoreAfterInitializers(s, run.analyticsInit, run.vectorInit); err != nil {
			logger.Warn("archive database cleanup skipped", "error", err)
		}
	}))
	lc.Append(fx.StopHook(life.cancel))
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
	}
	if finishUpgrade != nil {
		upgrade.pending.Store(true)
	} else {
		close(upgrade.ready)
	}
	return s, upgrade, nil
}

func provideServeIdle(launch serveLaunch, life *serveLifetime) *api.IdleTracker {
	return newDaemonIdleTracker(launch.cfg, life.cancel, launch.logger)
}

// provideServeAttachments opens attachment maintenance. It is closed on
// shutdown so cached pack readers don't hold attachment pack files open past
// the daemon's lifetime, which blocks deletion on Windows.
func provideServeAttachments(launch serveLaunch, s *store.Store, run *serveRun, lc fx.Lifecycle) (*attachmentMaintenance, error) {
	cfg := launch.cfg
	maintenance, err := newAttachmentMaintenance(s, cfg.AttachmentsDir(), launch.logger, !cfg.Data.LooseAttachments)
	if err != nil {
		return nil, fmt.Errorf("open attachment maintenance: %w", err)
	}
	lc.Append(fx.StopHook(func() {
		if run.cleanupSafe {
			_ = maintenance.close()
		}
	}))
	return maintenance, nil
}

// provideServeCacheRefresher runs due analytics cache rebuilds off the
// scheduled job that asked for them, so a sync never holds the operation
// gate for a cache build.
func provideServeCacheRefresher(
	life *serveLifetime, idle *api.IdleTracker, upgrade *serveArchiveUpgrade, run *serveRun, lc fx.Lifecycle,
) *backgroundCacheRefresher {
	refresher := newBackgroundCacheRefresher(life.ctx, nil, afterArchiveUpgrade{ready: upgrade.policyReady, work: idle})
	daemonCacheRefresher = refresher
	lc.Append(fx.StopHook(func() {
		defer func() { daemonCacheRefresher = nil }()
		if run.cacheRefresherStopped {
			return
		}
		if err := shutdownBackgroundCacheRefresher(refresher); err != nil {
			run.cleanupSafe = false
			return
		}
		run.cacheRefresherStopped = true
	}))
	return refresher
}

// serveAnalytics is the query engine the API starts with. When async is
// set the analytics cache is prepared after the daemon is serving, and the
// engine is replaced once it is ready.
type serveAnalytics struct {
	engine query.Engine
	mode   string
	async  bool
}

func provideServeAnalytics(
	launch serveLaunch, life *serveLifetime, s *store.Store, ownership *serveOwnership,
	upgrade *serveArchiveUpgrade, run *serveRun, lc fx.Lifecycle,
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
	lc.Append(fx.StopHook(func() {
		if run.cleanupSafe && !run.analyticsServerStarted && engine != nil {
			_ = engine.Close()
		}
	}))
	if !async {
		logger.Info("daemon startup step complete", "step", "init_analytics_engine")
	}
	return serveAnalytics{engine: engine, mode: mode, async: async}, nil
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
	return daemonSchedulers{jobs: sched, media: mediaSched, accounts: count}, nil
}

func provideServeCardDAV(
	launch serveLaunch, s *store.Store, schedulers daemonSchedulers, upgrade *serveArchiveUpgrade,
) (*api.CardDAVController, error) {
	controller, err := api.NewCardDAVController(launch.cfg, s, launch.logger)
	if err != nil {
		return nil, fmt.Errorf("configure CardDAV: %w", err)
	}
	controller.SetConnectionScheduleReconciler(func(name string, cardDAVConfig config.CardDAVConfig, service api.CardDAVOperations) error {
		return reconcileCardDAVSchedulerJob(schedulers.jobs, cardDAVConfig, service, launch.logger, name, launch.state, upgrade.pending.Load)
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
	Run            *serveRun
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
}

// provideServeAPI builds the API server and the store adapter it serves
// from. The two are one component: the adapter activates the analytics
// cache through the server it was built for.
func provideServeAPI(in serveAPIParams) (*api.Server, *storeAPIAdapter, error) {
	cfg, logger, state, cmd := in.Launch.cfg, in.Launch.logger, in.Launch.state, in.Launch.cmd
	ctx, cancel, s := in.Life.ctx, in.Life.cancel, in.Store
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
		BackupQuiesce:          daemonBackupQuiesce(in.CacheRefresher, cacheJobs, cfg.AnalyticsDir()),
		ShutdownToken:          in.Ownership.shutdownToken,
		ShutdownFunc:           cancel,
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
	storeAdapter.activateAnalyticsCache = newDaemonAnalyticsCacheActivator(cfg, s, apiServer, in.Run.analyticsReady, in.Upgrade.policyReady, &in.Run.analyticsInit)
	if cfg.People.Sweep.Enabled {
		// The daemon owns the people sweep worker, so it owns manual brief
		// generation: POST /api/v1/people/{id}/brief/generate reports
		// unavailable in every process that does not.
		apiServer.SetPersonBriefGenerator(newPersonBriefManualRun(cfg, s))
	}
	return apiServer, storeAdapter, nil
}

// serveDaemon is every component the serving loop drives.
type serveDaemon struct {
	fx.In

	Launch         serveLaunch
	Life           *serveLifetime
	Run            *serveRun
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
	Schedulers     daemonSchedulers
	CardDAV        *api.CardDAVController
	CacheJobs      *cacheBuildJobs
	Server         *api.Server
	Adapter        *storeAPIAdapter
}

// serveUntilStopped starts the daemon's background work, serves the API
// until a signal, a fatal error, or an idle timeout, and then shuts down.
func serveUntilStopped(_ context.Context, d serveDaemon) error {
	cfg, logger, state, cmd := d.Launch.cfg, d.Launch.logger, d.Launch.state, d.Launch.cmd
	ctx, cancel, s, run := d.Life.ctx, d.Life.cancel, d.Store, d.Run
	apiListener, bindAddr, boundPort := d.Listener, d.Listener.bindAddr, d.Listener.port
	operationGate, idleTracker, blobStore := d.Gate, d.Idle, d.Attachments.blob
	sched, mediaSched, count := d.Schedulers.jobs, d.Schedulers.media, d.Schedulers.accounts
	apiServer, storeAdapter, cardDAVController := d.Server, d.Adapter, d.CardDAV
	cacheJobs, cacheRefresher, ownership, telemetryReporter := d.CacheJobs, d.CacheRefresher, d.Ownership, d.Telemetry
	finishUpgrade, upgradeReady, policyReady := d.Upgrade.finish, d.Upgrade.ready, d.Upgrade.policyReady
	dbPath, analyticsAsync, startupCacheIntent := cfg.DatabaseDSN(), d.Analytics.async, d.Launch.cacheIntent
	initialAnalyticsEngine := d.Analytics.engine
	var mcpInitDone <-chan struct{}
	var cardDAVReconcileDone <-chan struct{}
	var policyDone <-chan struct{}
	var upgradeRelease func()
	defer func() {
		if policyDone == nil {
			return
		}
		cancel()
		select {
		case <-policyDone:
		case <-time.After(serveAPIShutdownTimeout):
			run.cleanupSafe = false
			logger.Warn("conversation policy refresh did not stop; retaining archive resources")
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Setup above takes the gate for index-independent writes; finish it before
	// holding the gate for the upgrade, schedulers, and listener.
	if finishUpgrade != nil {
		var ok bool
		upgradeRelease, ok = operationGate.BeginLabeledWorkContext(ctx, "archive upgrade")
		if !ok {
			return ctx.Err()
		}
		upgradeRelease = stdsync.OnceFunc(upgradeRelease)
		defer upgradeRelease()
	}

	// Start the schedulers
	sched.Start()
	startSQLiteMaintenanceJob(sched, s, logger)
	mediaSched.Start()
	if finishUpgrade != nil {
		upgradeDone := startArchiveUpgrade(ctx, finishUpgrade, s.SchemaWriteReady, operationGate, upgradeRelease, idleTracker, &d.Upgrade.pending, &d.Upgrade.failed, d.Upgrade.ready, logger)
		defer func() {
			cancel()
			select {
			case <-upgradeDone:
			case <-time.After(serveOperationDrainTimeout):
				run.cleanupSafe = false
				logger.Warn("archive upgrade did not stop before shutdown")
			}
		}()
	}
	apiServer.StartAccountAttributionRecovery()

	// Start API server in goroutine
	apiAddr := apiListener.Addr().String()
	setServeStartupPhase(ownership, logger, "")
	logger.Info("daemon startup step", "step", "start_api_server", "bind", apiAddr)
	serverErr := make(chan error, 1)
	go func() {
		if err := startServeAPIServer(apiServer, apiListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()
	var serverStartupErr error
	var metaWebhooks *metaWebhookRuntime
	startErr := apiServer.WaitStarted(ctx)
	if startErr != nil {
		if ctx.Err() == nil {
			serverStartupErr = startErr
		}
		// A cancelled context may win the readiness wait before the listener
		// goroutine gets scheduled. Wait for its startup barrier to settle before
		// shutdown or deferred cleanup can release resources used by startup.
		if barrierErr := apiServer.WaitStarted(context.Background()); barrierErr != nil && serverStartupErr == nil {
			serverStartupErr = barrierErr
		} else if barrierErr == nil {
			run.listenerReserved = false
			run.cleanupSafe = false
		}
		cancel()
		close(run.analyticsReady)
	} else {
		run.listenerReserved = false
		run.analyticsServerStarted = true
		run.cleanupSafe = false
		var webhookErr error
		metaWebhooks, webhookErr = startMetaWebhooks(ctx, cfg, s, idleTracker, combineWorkTrackers(idleTracker, labelWorkTracker(operationGate, "a Meta webhook delivery")))
		if webhookErr != nil {
			logger.Error("Meta webhook receiver failed to start", "error", webhookErr)
			serverStartupErr = webhookErr
			cancel()
		}
		policyCh := make(chan struct{})
		policyDone = policyCh
		go func() {
			defer close(policyCh)
			lastPolicyRevision, revErr := s.ConversationPolicyRevision(ctx)
			havePolicyRevision := revErr == nil
			if revErr != nil && ctx.Err() == nil {
				logger.Warn("read initial conversation policy revision failed", "error", revErr)
			}
			runConversationPolicyBackground(ctx, s, cfg, idleTracker, upgradeReady, policyReady, currentConversationPolicySettingsSource(state), nil, func(err error) {
				if err != nil && ctx.Err() == nil {
					logger.Warn("conversation policy refresh failed; retrying in 1 minute", "error", err)
				}
				// Existing cache admission rejects stale revisions while this rebuild runs.
				if ctx.Err() == nil {
					revision, readErr := s.ConversationPolicyRevision(ctx)
					if readErr == nil {
						if havePolicyRevision && revision != lastPolicyRevision && cfg.Analytics.AutoBuildCache && !s.IsPostgreSQL() {
							cacheRefresher.Request("conversation-policy")
						}
						lastPolicyRevision = revision
						havePolicyRevision = true
					}
				}
			})
		}()
		cardDAVCh := make(chan struct{})
		cardDAVReconcileDone = cardDAVCh
		go func() {
			defer close(cardDAVCh)
			runCardDAVScheduleReconcile(ctx, cardDAVController.ReconcileSchedule, logger)
		}()
		if analyticsAsync {
			run.analyticsInit = startDaemonAnalyticsInitializer(
				ctx, cfg, s, startupCacheIntent, apiServer, ownership,
				afterArchiveUpgrade{ready: policyReady, work: daemonAnalyticsCacheWorkTracker(idleTracker)}, finishUpgrade != nil,
			)
		} else {
			run.analyticsInit = completedDaemonAnalyticsInitHandle()
		}
		close(run.analyticsReady)
		// Wait for the initializer to publish its startup barrier before vector
		// initialization can compete for shared archive resources.
		_ = run.analyticsInit.WaitStarted(ctx)
		if idleTracker != nil {
			idleTracker.Touch()
			go idleTracker.Run(ctx)
			logger.Info("background daemon idle shutdown enabled", "timeout", cfg.Server.DaemonIdleTimeout)
		}

		run.vectorInit = startServeVectorInit(
			ctx, s, dbPath,
			afterArchiveUpgrade{
				ready: policyReady,
				work:  combineWorkTrackers(idleTracker, labelWorkTracker(operationGate, "background embedding work")),
			},
			apiServer, sched, blobStore,
		)
		mcpInitDone = startServeMCP(ctx, cmd, apiServer, state)
		localController := &localEmbeddingsController{
			state: state, store: s, dbPath: dbPath, handle: run.vectorInit, server: apiServer, scheduler: sched,
			gate: operationGate, runner: storeAdapter, openers: []visual.StreamOpener{blobStore},
			inspect: embedlocal.Inspect, install: embedlocal.Install, choice: embedlocal.ChoiceRecorded,
			serverFor: embedlocal.ServerFor,
		}
		apiServer.SetLocalEmbeddings(localController)
		apiServer.StartLocalEmbeddings(localController.Start)
		syncAlertsDone := make(chan struct{})
		go func() {
			defer close(syncAlertsDone)
			state.syncAttempts.monitor.Run(ctx, syncAlertInterval)
		}()
		// Stop the monitor before the store closes.
		defer func() {
			cancel()
			<-syncAlertsDone
		}()
		telemetryHeartbeatDone := make(chan struct{})
		go func() {
			defer close(telemetryHeartbeatDone)
			posthog.RunHeartbeat(ctx, telemetryReporter, logger)
		}()
		// Stop the heartbeat before the deferred telemetryReporter.Close.
		defer func() {
			cancel()
			<-telemetryHeartbeatDone
		}()

		fmt.Printf("msgvault daemon started\n")
		fmt.Printf("  API server: http://%s\n", apiAddr)
		fmt.Printf("  Scheduled accounts: %d\n", count)
		fmt.Printf("  Data directory: %s\n", cfg.Data.DataDir)
		fmt.Println()
		fmt.Println("Press Ctrl+C to stop.")
		fmt.Println()

		// Print schedule info
		for _, status := range sched.Status() {
			fmt.Printf("  %s: next sync at %s\n", status.Email, status.NextRun.Local().Format("2006-01-02 15:04:05"))
		}
		fmt.Println()

		// Wait for shutdown signal or server error
		select {
		case sig := <-sigChan:
			logger.Info("received shutdown signal", "signal", sig)
			fmt.Printf("\nReceived %s, shutting down...\n", sig)
		case err := <-serverErr:
			logger.Error("API server error", "error", err)
			fmt.Printf("\nAPI server error: %v\n", err)
			serverStartupErr = err
		case err := <-metaWebhooks.Errors():
			logger.Error("Meta webhook receiver error", "error", err)
			serverStartupErr = err
		case err := <-run.analyticsInit.Fatal():
			if ctx.Err() == nil {
				logger.Error("analytics initialization error", "error", err)
				fmt.Printf("\nAnalytics initialization error: %v\n", err)
				serverStartupErr = err
				cancel()
			}
		case <-ctx.Done():
			logger.Info("context cancelled")
		}
	}

	// Stop background work first: vector init honors ctx, so cancelling
	// lets the operation-gate drain inside shutdownServeRuntime complete.
	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), serveOperationDrainTimeout)
	defer shutdownCancel()
	// Stop the in-process capability probes before draining the API and
	// releasing resources they may still be reading.
	var mcpInitErr error
	if mcpInitDone != nil {
		select {
		case <-mcpInitDone:
		case <-shutdownCtx.Done():
			mcpInitErr = errors.New("native MCP initialization did not stop during shutdown")
		}
	}
	var cardDAVReconcileErr error
	if cardDAVReconcileDone != nil {
		select {
		case <-cardDAVReconcileDone:
		case <-shutdownCtx.Done():
			cardDAVReconcileErr = errors.New("CardDAV schedule reconciliation did not stop during shutdown")
		}
	}
	shutdownErr := errors.Join(mcpInitErr, cardDAVReconcileErr, metaWebhooks.Shutdown(shutdownCtx), shutdownServeRuntime(shutdownCtx, cmd.OutOrStdout(), apiServer, serveSchedulers{sched, mediaSched}, operationGate, state.restart.Load() != nil))
	if !cacheJobs.waitContext(shutdownCtx) {
		logger.Warn("analytics cache build did not stop within the shutdown drain timeout")
		shutdownErr = errors.Join(shutdownErr, errors.New("analytics cache build did not stop during shutdown"))
	}
	if shutdownErr == nil {
		run.cleanupSafe = true
	}
	if err := cacheRefresher.Shutdown(shutdownCtx); err != nil {
		logger.Warn("analytics cache refresh did not stop within the shutdown drain timeout", "error", err)
		if retryErr := shutdownBackgroundCacheRefresher(cacheRefresher); retryErr != nil {
			run.cleanupSafe = false
		} else {
			run.cacheRefresherStopped = true
		}
	} else {
		run.cacheRefresherStopped = true
	}
	// Wait for the background vector init regardless of the shutdown
	// outcome: the deferred s.Close() must not run under a still-running
	// init goroutine, and vectors.db needs closing whenever init finished.
	// Bound the wait by the time REMAINING on shutdownCtx rather than a
	// fresh full drain window — shutdownServeRuntime already consumed part
	// of it, and `daemon stop` budgets only one drain window before it kills
	// the daemon (serveStopGraceTimeout).
	if run.vectorInit != nil {
		if run.vectorInit.WaitContext(shutdownCtx) {
			if run.cleanupSafe {
				run.vectorInit.CloseFeatures(logger)
			}
		} else {
			logger.Warn("vector init did not stop within the shutdown drain timeout; skipping vectors.db close")
		}
	}
	if run.analyticsInit != nil {
		analyticsReady := run.analyticsInit.WaitContext(shutdownCtx)
		if analyticsReady && run.cleanupSafe {
			if err := closeDaemonAnalyticsEngines(apiServer, initialAnalyticsEngine, run.analyticsInit); err != nil {
				shutdownErr = errors.Join(shutdownErr, err)
			}
		} else if !analyticsReady {
			logger.Warn("analytics initialization did not stop within the shutdown drain timeout; skipping analytics engine close")
		}
	}
	if shutdownErr != nil {
		logger.Error("daemon shutdown error", "error", shutdownErr)
		return shutdownErr
	}
	if serverStartupErr != nil {
		return fmt.Errorf("API server: %w", serverStartupErr)
	}
	if state.restart.Load() != nil {
		if err := os.WriteFile(restartPortPath(cfg.Data.DataDir), []byte(net.JoinHostPort(bindAddr, strconv.Itoa(boundPort))), 0o600); err != nil {
			return fmt.Errorf("save restart listener: %w", err)
		}
	}

	return nil
}
