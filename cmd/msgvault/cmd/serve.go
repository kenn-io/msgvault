package cmd

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/identityops"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/imapsync"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/kataevidence"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/msmail"
	"go.kenn.io/msgvault/internal/muesli"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personmatch"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/readonly"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/syncerr"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/teams"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/twilio"
	"go.kenn.io/msgvault/internal/vector/visual"
	"golang.org/x/oauth2"
)

var serveCmd = &cobra.Command{
	Use:         "serve",
	Annotations: map[string]string{strictConfigAnnotation: "required"},
	Short:       "Run msgvault as a daemon with scheduled sync",
	Long: `Run msgvault as a long-running daemon that syncs email accounts on schedule.

The daemon runs in the foreground and performs:
  - HTTP API server (auto-selects an open port unless [server] api_port is set)
  - Scheduled incremental syncs based on account config
  - Automatic cache rebuilds after each sync

Configure schedules in config.toml:
  [[accounts]]
  email = "you@gmail.com"
  schedule = "0 2 * * *"   # 2am daily (cron format)
  enabled = true

Cron format: minute hour day-of-month month day-of-week
  Examples:
    0 2 * * *     = 2:00 AM daily
    */15 * * * *  = Every 15 minutes
    0 0 * * 0     = Midnight on Sundays
    0 8,18 * * *  = 8 AM and 6 PM daily

Use Ctrl+C to stop the daemon gracefully.`,
	RunE: runServe,
}

const daemonIdleTimeoutEnv = "MSGVAULT_DAEMON_IDLE_TIMEOUT"

// buildCacheSubprocessForRun is the daemon's staleness-derived build entry
// point (a test seam). auto=true re-evaluates the rebuild decision under the
// cache build lock, so a build that waited on another process's build does
// not redo (or erase) its work.
var buildCacheSubprocessForRun = func(ctx context.Context, fullRebuild bool) error {
	return buildCacheSubprocess(ctx, fullRebuild, true)
}

var buildStartupCacheSubprocessForRun = func(
	ctx context.Context,
	intent startupCacheBuildIntent,
) error {
	mode := buildCacheModeAuto
	if intent == startupCacheBuildIntentFull {
		mode = buildCacheModeFull
	}
	return buildCacheSubprocessMode(ctx, mode)
}

var executeBuildCacheSubprocessMode = buildCacheSubprocessMode

var runDerivedCacheSubprocess = func(ctx context.Context, analyticsDir string) error {
	err := executeBuildCacheSubprocessMode(ctx, buildCacheModeDerived)
	if err == nil {
		return nil
	}
	if errors.Is(err, cachebuild.ErrDerivedRefreshRequiresFullBuild) ||
		strings.Contains(err.Error(), cachebuild.ErrDerivedRefreshRequiresFullBuild.Error()) {
		// Escalate only to repair an existing cache. A derived refresh must
		// never create a cache that configuration (engine="sql",
		// auto_build_cache=false, PostgreSQL) deliberately leaves absent;
		// the caller reports the cache stale instead.
		readiness, inspectErr := cachepub.InspectCacheReadiness(analyticsDir)
		if inspectErr == nil && readiness == cachepub.CacheAbsent {
			return api.ErrIdentityCacheBuildRequired
		}
		if inspectErr != nil {
			return err
		}
		return executeBuildCacheSubprocessMode(ctx, buildCacheModeFull)
	}
	return err
}

var (
	prepareServeSchema = func(ctx context.Context, s *store.Store) (func(context.Context) error, error) {
		return s.PrepareSchemaForDaemonContext(ctx)
	}
	prepareServeAnalyticsEngine         = prepareDaemonAnalyticsEngine
	registerServePersonEnrichmentJob    = registerPersonEnrichmentJob
	startServeVectorInit                = startVectorInit
	importDiscordSourceForScheduledRun  = importDiscordSource
	rebuildCacheAfterScheduledSourceRun = rebuildCacheAfterScheduledSync
	startServeAPIServer                 = func(server *api.Server, listener net.Listener) error {
		return server.StartOnListener(listener)
	}
)

type serveRuntimeAPIServer interface {
	Shutdown(ctx context.Context) error
}

type serveRuntimeScheduler interface {
	Stop() context.Context
}

// serveSchedulers stops every daemon scheduler and reports when all have drained.
type serveSchedulers []serveRuntimeScheduler

func (s serveSchedulers) Stop() context.Context {
	stopped := make([]context.Context, 0, len(s))
	for _, sched := range s {
		stopped = append(stopped, sched.Stop())
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, done := range stopped {
			<-done.Done()
		}
		cancel()
	}()
	return ctx
}

// newServeSchedulers returns the daemon scheduler, whose jobs hold the
// operation gate, and one for Beeper media delivery. A media upload can run
// for minutes, so that job takes the gate only around its Store writes.
// Media passes do not count as activity; shutdown cancels and drains them.
func newServeSchedulers(
	syncFunc scheduler.SyncFunc, logger *slog.Logger, idle scheduler.WorkTracker, gate api.LabeledOperationGate,
	capture func(string, map[string]any) error,
) (*scheduler.Scheduler, *scheduler.Scheduler) {
	sched := scheduler.New(syncFunc).WithLogger(logger).
		WithWorkTracker(combineWorkTrackers(scheduleIdleWorkTracker(idle), labelWorkTracker(gate, "a scheduled sync")))
	media := scheduler.New(nil).WithLogger(logger)
	if capture != nil {
		for _, target := range []*scheduler.Scheduler{sched, media} {
			target.WithCompletion(func() { _ = capture(telemetry.EventSyncFinished, map[string]any{"surface": "web"}) })
		}
	}
	return sched, media
}

type serveRuntimeOperationGate interface {
	Holder() (string, time.Time, bool)
	StartDrain()
	Wait(ctx context.Context) error
}

func init() {
	addServeConfigFlags(serveCmd)
	rootCmd.AddCommand(serveCmd)
	rootCmd.AddCommand(daemonCmd)
	addServeLifecycleCommands(serveCmd)
}

func runServe(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	state.liveMailClients = true
	// Resolve the interface before reserving a listener. Credential creation
	// waits until this process owns the daemon lock.
	configured := state.cfg
	cfg, _, err := restartServeConfig(cmd, state)
	if err != nil {
		return err
	}
	logger := state.logger
	if runtime := findAnyDaemonRuntimeContext(cmd.Context(), cfg.Data.DataDir); runtime != nil {
		return daemonOwnerLockHeldError{url: urlFromDaemonRuntime(runtime)}
	}

	// Missing provider credentials should not prevent the daemon from serving
	// read-only HTTP requests against an import-only archive.
	if !hasServeOAuthConfig(cfg) {
		logger.Warn("OAuth/Microsoft credentials not configured - daemon will serve API requests, but scheduled provider syncs require credentials")
	}

	// Check for scheduled accounts (warn but don't fail - allows token upload first)
	scheduled := cfg.ScheduledAccounts()
	if len(scheduled) == 0 {
		logger.Warn("no scheduled accounts configured - server will start but no syncs will run",
			"hint", "Add accounts to config.toml or upload tokens via API first")
	}

	bindAddr := cfg.Server.BindAddr
	if bindAddr == "" {
		bindAddr = defaultDaemonBindAddr
	}
	port, err := restartListenPort(cfg.Server.APIPort)
	if err != nil {
		return err
	}
	apiListener, err := listenServeAPI(cmd.Context(), bindAddr, port)
	if err != nil {
		_ = os.Remove(restartPortPath(cfg.Data.DataDir))
		return err
	}
	logger.Info("Server listener bound", "address", apiListener.Addr().String(), "bind_source", cfg.BindAddressSource())
	listenerReserved := true
	defer func() {
		if listenerReserved {
			_ = apiListener.Close()
		}
	}()

	// Record the ACTUAL bound port, not cfg.Server.APIPort: when api_port is
	// unset (0) the listener binds an ephemeral port, and this is the port
	// clients discover through the daemon runtime record.
	boundPort, err := listenerPort(apiListener)
	if err != nil {
		return err
	}

	ownership, err := claimServeOwnership(cmd.Context(), cfg, bindAddr, boundPort, Version)
	if err != nil {
		return fmt.Errorf("claim daemon ownership: %w", err)
	}
	_ = os.Remove(restartPortPath(cfg.Data.DataDir))
	if !cfg.Server.HasCredentialSource() && !cfg.Server.AllowInsecure && cfg.Server.AuthenticationKey() != "" {
		logger.Info("Server API credential is persisted", "path", cfg.ServerKeyFilePath())
	}
	if cfg.Server.AuthenticationKey() != "" && len(cfg.Server.AuthenticationKey()) < 16 {
		logger.Warn("api_key is very short — use a randomly generated key of at least 32 characters")
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(cmd.Context())
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		runtimeRecordHeartbeat(heartbeatCtx, ownership, daemonRuntimeHeartbeatInterval)
	}()
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
		if err := ownership.Close(); err != nil {
			logger.Warn("release daemon ownership failed", "error", err)
		}
	}()
	telemetryReporter := telemetry.NewReporterOrDisabled(telemetry.Options{
		DataDir: cfg.Data.DataDir, Version: Version, Commit: Commit,
	})
	defer func() {
		_ = telemetryReporter.Close()
	}()
	setStartupPhase := func(phase string) {
		if err := ownership.SetStartupPhase(phase); err != nil {
			logger.Warn("update daemon startup phase failed", "error", err)
		}
	}

	// Open database
	dbPath := cfg.DatabaseDSN()
	setStartupPhase("opening archive database")
	logger.Info("daemon startup step", "step", "open_archive_database", "database", cfg.DatabaseLabel())
	s, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	var analyticsInit *daemonAnalyticsInitHandle
	var vectorInit *vectorInitHandle
	var mcpInitDone <-chan struct{}
	var cardDAVReconcileDone <-chan struct{}
	var policyDone <-chan struct{}
	resourceCleanupSafe := true
	defer func() {
		if !resourceCleanupSafe {
			logger.Warn("archive database cleanup skipped", "error", "daemon shutdown did not complete safely")
			return
		}
		if err := closeDaemonStoreAfterInitializers(s, analyticsInit, vectorInit); err != nil {
			logger.Warn("archive database cleanup skipped", "error", err)
		}
	}()
	logger.Info("daemon startup step complete", "step", "open_archive_database")

	setStartupPhase("migrating archive schema")
	logger.Info("daemon startup step", "step", "init_archive_schema")
	// Under the signal-cancelled root context, not a background one: on an
	// existing archive this step runs a one-time full-table backfill that can
	// take hours, and it runs before the port is bound. With a background
	// context SIGINT and SIGTERM reach the process and nothing happens — the
	// backfill and its open transaction carry on, and the operator's only
	// remaining move is SIGKILL on a writing process. Cancelling here stops it
	// at the next batch boundary, keeps every batch already committed, and
	// leaves the migration unmarked so the next start resumes.
	finishUpgrade, err := prepareServeSchema(cmd.Context(), s)
	if err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	if err := carryLocalPersonConsent(cmd.Context(), s, cfg.Vector); err != nil {
		return fmt.Errorf("carry people search consent: %w", err)
	}
	failedUnfinishedImports, err := s.FailUnfinishedSyncOperationsContext(cmd.Context())
	if err != nil {
		return fmt.Errorf("recover unfinished historical imports: %w", err)
	}
	if failedUnfinishedImports > 0 {
		logger.Warn("marked historical imports abandoned by the previous daemon as failed",
			"count", failedUnfinishedImports)
	}
	logger.Info("daemon startup step complete", "step", "init_archive_schema")
	if err := recoverNativeOperationRunsAtStartup(cmd.Context(), s, logger); err != nil {
		return err
	}
	if cfg == nil {
		return errors.New("conversation policy configuration is unavailable")
	}
	if err := cfg.ConversationPolicySettings().Validate(); err != nil {
		return fmt.Errorf("configure conversation policy: %w", err)
	}
	// Legacy [identity] migration is deferred to the first scheduled sync's
	// runPostSourceCreateMigrations call, which fires AFTER that sync's
	// ConfirmDefaultIdentity. Calling the migration here would race
	// ConfirmDefaultIdentity for upgraded DBs with sources + a legacy
	// [identity] block — same ordering hole the ingest commands already
	// close by routing the legacy migration exclusively post-source-create.

	// Set up cancellable context early so vector-backend initialization
	// (which may open files and run migrations) respects Ctrl+C.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	idleTracker := newDaemonIdleTracker(cfg, cancel, logger)
	operationGate := api.NewSerialOperationGate()
	analyticsInitGate := api.NewSerialOperationGate()
	var upgradePending, upgradeFailed atomic.Bool
	var upgradeRelease func()
	upgradeReady := make(chan struct{})
	policyReady := make(chan struct{})
	if finishUpgrade != nil {
		upgradePending.Store(true)
	} else {
		close(upgradeReady)
	}
	// Closed on shutdown so cached pack readers don't hold attachment pack
	// files open past the daemon's lifetime (blocks deletion on Windows).
	attachmentMaint, err := newAttachmentMaintenance(
		s, cfg.AttachmentsDir(), logger, !cfg.Data.LooseAttachments,
	)
	if err != nil {
		return fmt.Errorf("open attachment maintenance: %w", err)
	}
	defer func() {
		if resourceCleanupSafe {
			_ = attachmentMaint.close()
		}
	}()
	var initialAnalyticsEngine query.Engine
	analyticsServerStarted := false
	defer func() {
		if resourceCleanupSafe && !analyticsServerStarted && initialAnalyticsEngine != nil {
			_ = initialAnalyticsEngine.Close()
		}
	}()
	// Due analytics cache rebuilds run here, off the scheduled job that asked
	// for them, so a sync never holds the operation gate for a cache build.
	cacheRefresher := newBackgroundCacheRefresher(ctx, nil, afterArchiveUpgrade{ready: policyReady, work: idleTracker})
	daemonCacheRefresher = cacheRefresher
	defer func() { daemonCacheRefresher = nil }()
	cacheRefresherShutdown := false
	defer func() {
		if cacheRefresherShutdown {
			return
		}
		if err := shutdownBackgroundCacheRefresher(cacheRefresher); err != nil {
			resourceCleanupSafe = false
			return
		}
		cacheRefresherShutdown = true
	}()
	defer func() {
		if policyDone == nil {
			return
		}
		cancel()
		select {
		case <-policyDone:
		case <-time.After(serveAPIShutdownTimeout):
			resourceCleanupSafe = false
			logger.Warn("conversation policy refresh did not stop; retaining archive resources")
		}
	}()
	blobStore := attachmentMaint.blob

	// Vector misconfiguration still fails startup fast; the expensive
	// backend open/migrate/backfill runs in the background after the API
	// server is listening (startVectorInit below), so the TUI and other
	// clients are not blocked by vector maintenance.
	if err := precheckVectorFeatures(dbPath, cfg); err != nil {
		return fmt.Errorf("vector features: %w", err)
	}
	if !cfg.Vector.AnyLaneEnabled() {
		logger.Info("daemon startup step", "step", "skip_vector_backend", "enabled", false)
	}

	setStartupPhase("building analytics cache")
	logger.Info("daemon startup step", "step", "init_analytics_engine")
	startupCacheIntent, err := startupCacheBuildIntentFromEnv()
	if err != nil {
		return err
	}
	engine, analyticsMode, cacheOutcome, analyticsAsync, engineErr := prepareServeAnalyticsEngine(
		ctx, cfg, s, startupCacheIntent,
	)
	if startupCacheIntent != startupCacheBuildIntentNone && !analyticsAsync {
		if outcomeErr := ownership.SetStartupCacheBuildOutcome(cacheOutcome); outcomeErr != nil {
			if engine != nil {
				_ = engine.Close()
			}
			return outcomeErr
		}
	}
	if engineErr != nil {
		if engine != nil {
			_ = engine.Close()
		}
		return engineErr
	}
	engine, analyticsMode, engineErr = prepareUpgradeSQLReader(cfg, s, engine, analyticsMode, finishUpgrade != nil)
	if engineErr != nil {
		return engineErr
	}
	initialAnalyticsEngine = engine
	if !analyticsAsync {
		logger.Info("daemon startup step complete", "step", "init_analytics_engine")
	}

	getOAuthMgr := oauthManagerCache(invocationFromCommand(cmd))

	// Create sync function for the scheduler. Under scan-and-fill the
	// Syncer no longer needs an enqueuer — newly-ingested messages get
	// embed_gen = NULL by column default and the embed worker (registered
	// by the background startVectorInit) discovers them on its next run, so
	// the sync path no longer threads the vector features.
	var sched *scheduler.Scheduler
	syncFunc := func(ctx context.Context, email string) error {
		ctx = withInvocation(ctx, state)
		err := runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
			return runScheduledSync(ctx, email, s, getOAuthMgr, state)
		})
		queueActivityProjection(sched, logger)
		return err
	}

	// Create and configure scheduler
	state.syncFailures = &telemetry.SyncFailures{Capture: telemetryReporter.Capture}
	state.syncAttempts = newSyncAttempts(ctx, s, cfg, logger)
	// The monitor loads its baseline in the background, so a long sync
	// history never holds up the listener. Stop it before the store closes.
	syncAlertsCtx, stopSyncAlerts := context.WithCancel(ctx)
	syncAlertsDone := make(chan struct{})
	go func() {
		defer close(syncAlertsDone)
		state.syncAttempts.monitor.Run(syncAlertsCtx, syncAlertInterval)
	}()
	defer func() {
		stopSyncAlerts()
		<-syncAlertsDone
	}()
	if !s.IsPostgreSQL() {
		walWatcherCtx, stopWALWatcher := context.WithCancel(ctx)
		walWatcherDone := make(chan struct{})
		go func() {
			defer close(walWatcherDone)
			runSQLiteWALWatcher(walWatcherCtx, s, operationGate, sqliteWALCheckInterval)
		}()
		defer func() {
			stopWALWatcher()
			<-walWatcherDone
		}()
	}
	var mediaSched *scheduler.Scheduler
	sched, mediaSched = newServeSchedulers(syncFunc, logger, idleTracker, operationGate, telemetryReporter.Capture)
	sched.WithRunWrapper(state.syncAttempts.wrap)
	sched.WithAccountPreemptionPolicy(func(identifier string) bool {
		return scheduledSyncPreemptible(ctx, s, identifier, logger)
	})
	cardDAVController, err := api.NewCardDAVController(cfg, s, logger)
	if err != nil {
		return fmt.Errorf("configure CardDAV: %w", err)
	}
	cardDAVController.SetConnectionScheduleReconciler(func(name string, cardDAVConfig config.CardDAVConfig, service api.CardDAVOperations) error {
		return reconcileCardDAVSchedulerJob(sched, cardDAVConfig, service, logger, name, state, upgradePending.Load)
	})

	// Add all scheduled accounts
	count, errs := sched.AddAccountsFromConfig(cfg)
	if len(errs) > 0 {
		for _, err := range errs {
			logger.Error("failed to schedule account", "error", err)
		}
	}
	if count == 0 {
		logger.Warn("no accounts scheduled - upload tokens via API and add accounts to config.toml")
	}

	scheduledSourceRun := func(run func(context.Context) error) func(context.Context) error {
		return projectionAfterScheduledSource(sched, invocationBoundJobRun(state, run))
	}

	for _, src := range cfg.ScheduledSynctechSMSSources() {
		source := src
		// The job name must match the store identity (OwnerPhone) that
		// synctechsms.Importer uses for GetOrCreateSource, so
		// api.SchedulerJobNameForSource can find this job from a source
		// row. See internal/api/scheduler_jobs.go.
		jobName, ok := api.SchedulerJobNameForSource(synctechsms.SourceType, source.OwnerPhone)
		if !ok {
			logger.Error("no scheduler job mapping for synctech-sms source", "source", source.Name)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runScheduledSynctechSMSSource(ctx, s, source)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule synctech-sms source", "source", source.Name, "error", err)
		} else {
			logger.Info("scheduled synctech-sms source", "source", source.Name, "schedule", source.Schedule)
		}
	}

	for _, source := range cfg.WhatsAppApple {
		if source.Enabled && source.Schedule == "" {
			logger.Warn("whatsapp apple source is enabled without a schedule", "source", source.Name)
		}
	}
	for _, source := range cfg.ScheduledWhatsAppAppleSources() {
		jobName, _ := api.SchedulerJobNameForSource("whatsapp", source.Phone)
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, false, func(ctx context.Context) error {
					return runScheduledWhatsAppApple(ctx, s, source)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule whatsapp apple source", "source", source.Name, "error", err)
		}
	}
	if cfg.IMessage.Enabled {
		if cfg.IMessage.Schedule == "" {
			logger.Warn("imessage is enabled without a schedule")
		} else {
			jobName, _ := api.SchedulerJobNameForSource(sourceTypeAppleMessages, localValue)
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: cfg.IMessage.Schedule,
				Run: scheduledSourceRun(func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runScheduledIMessage(ctx, s, cfg.IMessage)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule imessage", "error", err)
			}
		}
	}

	// Warn about enabled calendar sources with no schedule: they are never
	// daemon-synced, so once a manual sync seeds the source row its freshness
	// drifts stale and the freshness monitor eventually alarms RED.
	for _, src := range cfg.GCal {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("gcal source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Name, "email", src.Email,
				"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[gcal]] entry`)
		}
	}

	for _, src := range cfg.ScheduledGCalSources() {
		source := src
		// The job name is keyed on the normalized account email so it
		// matches every per-calendar store source's identity
		// ("<accountEmail>/<calendarID>", see internal/calsync/calsync.go
		// sourceIdentifier) via api.SchedulerJobNameForSource, even when
		// the config [[gcal]] entry's Name differs from its Email.
		jobName := api.GCalJobNameForAccountEmail(normalizeCalendarAccountEmail(source.Email))
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, false, func(ctx context.Context) error {
					return runConfiguredGCalSync(ctx, s, source)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule gcal source", "source", source.Name, "error", err)
		} else {
			logger.Info("scheduled gcal source", "source", source.Name, "schedule", source.Schedule)
		}
	}
	if err := registerAttachmentMaintenanceJob(sched, attachmentMaint); err != nil {
		return fmt.Errorf("schedule attachment maintenance: %w", err)
	}
	if err := registerAttachmentPackJob(sched, attachmentMaint); err != nil {
		return fmt.Errorf("schedule attachment packing: %w", err)
	}
	if err := registerSQLiteMaintenanceJob(sched, s); err != nil {
		return fmt.Errorf("schedule SQLite maintenance: %w", err)
	}
	if err := registerFilenameDiscoveryJob(sched, s); err != nil {
		return fmt.Errorf("schedule filename discovery: %w", err)
	}
	if cfg.Server.AgentAccess {
		if err := registerMessageCodeCheckJob(sched, s); err != nil {
			return fmt.Errorf("schedule sign-in code checks: %w", err)
		}
	}
	if err := configureBeeperMediaJob(ctx, mediaSched, operationGate, s, blobStore,
		filepath.Join(cfg.Data.DataDir, "tmp", "beeper-media"), cfg.AttachmentsDir(), cfg.Integrations.Docbank, logger); err != nil {
		logger.Warn("Beeper media submission unavailable", "error", err)
	}
	if err := configureRecordingReferenceJob(ctx, mediaSched, operationGate, s, cfg.Integrations.Docbank, logger); err != nil {
		logger.Warn("Recording reference submission unavailable", "error", err)
	}
	if err := registerActivityProjectionJob(
		sched, s, cfg.Activity, logger); err != nil {
		return fmt.Errorf("schedule activity projection: %w", err)
	}
	if cfg.People.Sweep.Enabled {
		if err := cfg.People.Sweep.Validate(); err != nil {
			return fmt.Errorf("validate people sweep: %w", err)
		}
	}
	if err := addPeopleSweepJob(
		sched, cfg.People.Sweep, newPeopleSweepScheduledRun(cfg, s),
	); err != nil {
		return fmt.Errorf("schedule people sweep: %w", err)
	}
	if err := registerServePersonEnrichmentJob(
		ctx, sched, s, cfg.People.Enrichment, personEnrichmentRuntimeCredentials{
			Suppression: personEnrichmentEnvironmentLookup(cfg),
			Provider:    personEnrichmentProviderCredentialLookup(cfg),
		}); err != nil {
		logger.Error("Person enrichment is off until its setup is fixed and msgvault restarts", "error", err)
	}

	beeperJobRegistered := false
	if cfg.Beeper.Enabled && cfg.Beeper.Schedule == "" {
		logger.Warn("beeper is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
			"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [beeper] entry`)
	}
	if cfg.Beeper.Enabled && cfg.Beeper.Schedule != "" {
		if err := registerScheduledBeeperJob(sched, cfg.Beeper.Schedule, attachmentMaint, scheduledSourceRun(func(ctx context.Context) error {
			return runConfiguredBeeperSync(ctx, s)
		})); err != nil {
			logger.Error("failed to schedule beeper sync", "error", err)
		} else {
			beeperJobRegistered = true
			logger.Info("scheduled beeper sync", "schedule", cfg.Beeper.Schedule)
		}
	}

	if cfg.Matrix.Enabled && cfg.Matrix.Schedule == "" {
		logger.Warn("matrix is enabled but has no schedule — the daemon will not sync it",
			"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [matrix] entry`)
	}
	if cfg.Matrix.Enabled && cfg.Matrix.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{
			Name: api.MatrixJobName, Schedule: cfg.Matrix.Schedule, Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredMatrixSync(ctx, s, matrixMediaMutation(attachmentMaint))
			}),
		}); err != nil {
			logger.Error("failed to schedule matrix sync", "error", err)
		} else {
			logger.Info("scheduled matrix sync", "schedule", cfg.Matrix.Schedule)
		}
	}

	if cfg.Telegram.Enabled && cfg.Telegram.Schedule == "" {
		logger.Warn("telegram is enabled but has no schedule — the daemon will not sync it",
			"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [telegram] entry`)
	}
	if cfg.Telegram.Enabled && cfg.Telegram.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{
			Name: api.TelegramSyncJobName, Schedule: cfg.Telegram.Schedule, Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runConfiguredTelegramSync(ctx, s, defaultTelegramAccountSyncer)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule telegram sync", "error", err)
		} else {
			logger.Info("scheduled telegram sync", "schedule", cfg.Telegram.Schedule)
		}
	}

	if cfg.Slack.Enabled && cfg.Slack.Schedule == "" {
		logger.Warn("slack is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
			"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [slack] entry`)
	}
	if cfg.Slack.Enabled && cfg.Slack.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{
			Name:        api.SlackJobName,
			Schedule:    cfg.Slack.Schedule,
			Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runConfiguredSlackSync(ctx, s)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule slack sync", "error", err)
		} else {
			logger.Info("scheduled slack sync", "schedule", cfg.Slack.Schedule)
		}
	}

	if cfg.Inline.Enabled && cfg.Inline.Schedule == "" {
		logger.Warn("inline is enabled but has no schedule; set [inline].schedule to sync automatically")
	}
	if cfg.Inline.Enabled && cfg.Inline.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{
			Name: api.InlineJobName, Schedule: cfg.Inline.Schedule, Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runConfiguredInlineSync(ctx, s)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule inline sync", "error", err)
		}
	}

	for _, source := range cfg.FacebookComments {
		if source.Enabled && source.Schedule == "" {
			logger.Warn("Facebook comments profile is enabled but has no schedule", "profile", source.Identifier)
		}
	}
	for _, source := range cfg.ScheduledFacebookCommentsSources() {
		if err := registerScheduledFacebookCommentsJob(sched, source, attachmentMaint, scheduledSourceRun(func(ctx context.Context) error {
			return runConfiguredFacebookCommentsSync(ctx, s, source)
		})); err != nil {
			logger.Error("failed to schedule Facebook comments", "profile", source.Identifier, "error", err)
		}
	}

	for _, source := range cfg.InstagramComments {
		if source.Enabled && source.Schedule == "" {
			logger.Warn("Instagram comments profile is enabled but has no schedule", "profile", source.Identifier)
		}
	}
	for _, source := range cfg.ScheduledInstagramCommentsSources() {
		if err := registerScheduledInstagramCommentsJob(sched, source, attachmentMaint, scheduledSourceRun(func(ctx context.Context) error {
			return runConfiguredInstagramCommentsSync(ctx, s, source)
		})); err != nil {
			logger.Error("failed to schedule Instagram comments", "profile", source.Identifier, "error", err)
		}
		if !source.Mentions {
			continue
		}
		if err := registerScheduledInstagramMentionsJob(sched, source, attachmentMaint, scheduledSourceRun(func(ctx context.Context) error {
			return runConfiguredInstagramMentionsSync(ctx, s, source)
		})); err != nil {
			logger.Error("failed to schedule Instagram mentions", "profile", source.Identifier, "error", err)
		}
	}
	for _, provider := range []inboxProvider{facebookInbox, instagramInbox} {
		for _, err := range provider.scheduleJobs(sched, cfg, s, attachmentMaint, state) {
			logger.Error("failed to schedule Meta inbox sync", "error", err)
		}
	}

	if err := registerScheduledParcelJob(sched, s, state); err != nil {
		logger.Error("failed to schedule Parcel sync", "error", err)
	}

	if cfg.GitHub.Enabled && cfg.GitHub.Schedule == "" {
		logger.Warn("GitHub is enabled but has no schedule; set [github].schedule to sync automatically")
	}
	if cfg.GitHub.Enabled && cfg.GitHub.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{Name: api.GitHubJobName, Schedule: cfg.GitHub.Schedule, Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error { return runConfiguredGitHubSync(ctx, s) }),
		}); err != nil {
			logger.Error("failed to schedule GitHub sync", "error", err)
		}
	}

	if cfg.Feeds.Enabled && cfg.Feeds.Schedule == "" {
		logger.Warn("feeds are enabled but have no schedule; set [feeds].schedule to fetch them automatically")
	}
	if cfg.Feeds.Enabled && cfg.Feeds.Schedule != "" {
		if err := sched.AddJob(scheduler.Job{
			Name: api.FeedsJobName, Schedule: cfg.Feeds.Schedule, Preemptible: true,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredFeedSync(ctx, s)
			}),
		}); err != nil {
			logger.Error("failed to schedule feed sync", "error", err)
		} else {
			logger.Info("scheduled feed sync", "schedule", cfg.Feeds.Schedule)
		}
	}

	for _, source := range cfg.Chatwoot {
		if source.Enabled && source.Schedule == "" {
			logger.Warn("chatwoot profile is enabled but has no schedule", "profile", source.Identifier,
				"hint", `set a cron schedule on the [[chatwoot]] profile`)
		}
	}
	for _, source := range cfg.ScheduledChatwootSources() {
		if err := registerScheduledChatwootJob(sched, source, attachmentMaint, scheduledSourceRun(func(ctx context.Context) error {
			return runConfiguredChatwootSync(ctx, s, source)
		})); err != nil {
			logger.Error("failed to schedule Chatwoot", "profile", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled Chatwoot", "profile", source.Identifier, "schedule", source.Schedule)
		}
	}

	for _, src := range cfg.Pocket {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("pocket source is enabled but has no schedule; the daemon will not sync it", "source", src.Identifier)
		}
	}
	for _, src := range cfg.ScheduledPocketSources() {
		source := src
		jobName, _ := api.SchedulerJobNameForSource(pocket.SourceType, source.Identifier)
		if err := sched.AddJob(scheduler.Job{
			Name: jobName, Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredPocketSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule pocket source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled pocket source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}

	// Meeting sources mirror the gcal treatment: warn
	// when enabled but unscheduled, then register the scheduled ones.
	for _, src := range cfg.Omi {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("omi source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[omi]] entry`)
		}
	}
	for _, src := range cfg.ScheduledOmiSources() {
		source := src
		if err := registerScheduledOmiJob(sched, state, s, source); err != nil {
			logger.Error("failed to schedule omi source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled omi source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Granola {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("granola source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[granola]] entry`)
		}
	}
	for _, src := range cfg.ScheduledGranolaSources() {
		source := src
		// Already matches the store identity (config Identifier ==
		// GetOrCreateSource identifier); routed through the shared helper
		// so registration and api.sourceStatus can never drift.
		jobName, ok := api.SchedulerJobNameForSource(granola.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for granola source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredGranolaSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule granola source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled granola source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Circleback {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("circleback source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "30 */6 * * *") on the [[circleback]] entry`)
		}
	}
	for _, src := range cfg.ScheduledCirclebackSources() {
		source := src
		// Already matches the store identity (config Identifier ==
		// GetOrCreateSource identifier); routed through the shared helper
		// so registration and api.sourceStatus can never drift.
		jobName, ok := api.SchedulerJobNameForSource(circleback.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for circleback source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredCirclebackSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule circleback source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled circleback source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Plaud {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("plaud source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "30 */6 * * *") on the [[plaud]] entry`)
		}
	}
	for _, src := range cfg.ScheduledPlaudSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(plaud.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for plaud source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredPlaudSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule plaud source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled plaud source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.NotionMeetings {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("notion meeting source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[notion_meetings]] entry`)
		}
	}
	for _, src := range cfg.ScheduledNotionMeetingsSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(notionmeetings.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for notion meeting source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredNotionMeetingsSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule notion meeting source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled notion meeting source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Twilio {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("twilio source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[twilio]] entry`)
		}
	}
	for _, src := range cfg.ScheduledTwilioSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(twilio.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for twilio source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runConfiguredTwilioSync(ctx, s, source)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule twilio source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled twilio source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Bland {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("bland source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[bland]] entry`)
		}
	}
	for _, src := range cfg.ScheduledBlandSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(bland.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for bland source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
					return runConfiguredBlandSync(ctx, s, source)
				})
			}),
		}); err != nil {
			logger.Error("failed to schedule bland source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled bland source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Muesli {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("muesli source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [[muesli]] entry`)
		}
	}
	for _, src := range cfg.ScheduledMuesliSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(muesli.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for muesli source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredMuesliSync(ctx, s, source, cfg.AttachmentsDir())
			}),
		}); err != nil {
			logger.Error("failed to schedule muesli source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled muesli source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.Hex {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("hex source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"source", src.Identifier,
				"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [[hex]] entry`)
		}
	}
	for _, src := range cfg.ScheduledHexSources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(hex.SourceType, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for hex source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name:     jobName,
			Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredHexSync(ctx, s, source, cfg.AttachmentsDir())
			}),
		}); err != nil {
			logger.Error("failed to schedule hex source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled hex source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}

	for _, src := range cfg.Twenty {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("Twenty source is enabled but has no schedule; the daemon will not sync it",
				"source", src.Identifier, "hint", `set schedule on the [[twenty]] entry`)
		}
	}
	for _, src := range cfg.ScheduledTwentySources() {
		source := src
		jobName, ok := api.SchedulerJobNameForSource(sourceTypeTwenty, source.Identifier)
		if !ok {
			logger.Error("no scheduler job mapping for Twenty source", "source", source.Identifier)
			continue
		}
		if err := sched.AddJob(scheduler.Job{
			Name: jobName, Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredTwentySync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule Twenty source", "source", source.Identifier, "error", err)
		} else {
			logger.Info("scheduled Twenty source", "source", source.Identifier, "schedule", source.Schedule)
		}
	}
	for _, src := range cfg.CalDAV {
		if src.Enabled && src.Schedule == "" {
			logger.Warn("CalDAV account is enabled but has no schedule; the daemon will not sync it",
				"account", src.Name, "hint", `set schedule on the [[caldav]] entry`)
		}
	}
	for _, src := range cfg.ScheduledCalDAVSources() {
		source := src
		if err := sched.AddJob(scheduler.Job{
			Name: api.CalDAVJobName(source.Name), Schedule: source.Schedule,
			Run: scheduledSourceRun(func(ctx context.Context) error {
				return runConfiguredCalDAVSync(ctx, s, source)
			}),
		}); err != nil {
			logger.Error("failed to schedule CalDAV account", "account", source.Name, "error", err)
		} else {
			logger.Info("scheduled CalDAV account", "account", source.Name, "schedule", source.Schedule)
		}
	}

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
	beeperEvents := startBeeperEvents(ctx, cfg, sched, beeperJobRegistered, beeperWakeupWindow, logger)
	defer beeperEvents.Stop()
	startSQLiteMaintenanceJob(sched, s, logger)
	mediaSched.Start()

	// Email listeners own separate read-only sessions; provider hints only
	// enter the existing scheduled ingestion gate.
	emailPush, err := startEmailPush(ctx, cfg, s, sched, state, attachmentMaint, getOAuthMgr)
	if err != nil {
		<-serveSchedulers{sched, mediaSched}.Stop().Done()
		return fmt.Errorf("configure email push: %w", err)
	}
	defer emailPush.Stop()

	// Create adapters for the API interfaces
	refreshCacheAfterWrite := func(_ context.Context, label string) error {
		// The write is already durable. Keep the refresh independent of the
		// client, but let daemon shutdown stop it before the store closes.
		return daemonCacheRefreshError(ctx, rebuildCacheAfterScheduledSync(ctx, label))
	}
	refreshAfterImport := func(ctx context.Context, label string) error {
		queueActivityProjection(sched, logger)
		return refreshCacheAfterWrite(ctx, label)
	}
	meetingImporter := meetingimport.NewImporter(s, meetingimport.Hooks{
		AfterSourceSetup: func() error {
			return runPostSourceCreateMigrationsForInvocation(ctx, s, state)
		},
		RefreshCache: refreshAfterImport,
	}).WithLogger(logger).WithLocation(cfg.DayLocation())
	messageImporter := messageimport.NewImporter(s, messageimport.Hooks{
		AfterSourceSetup: func() error {
			return runPostSourceCreateMigrationsForInvocation(ctx, s, state)
		},
		RefreshCache: refreshAfterImport,
	}).WithLogger(logger)
	cacheJobs := newCacheBuildJobs(ctx, idleTracker, nil)
	cacheJobs.logger = logger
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
		lookupProvider:         personEnrichmentProviderCredentialLookup(cfg),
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
		Engine:         engine,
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
		TelegramChats:          newTelegramChats(s, cfg.TokensDir(), daemonTelegramDialogsLister),
		BackupQuiesce:          daemonBackupQuiesce(cacheRefresher, cacheJobs, cfg.AnalyticsDir(), analyticsInitGate),
		ShutdownToken:          ownership.shutdownToken,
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
			if err := validateRestartListener(fresh, configured, bindAddr, boundPort); err != nil {
				return err
			}
			if err := precheckVectorFeatures(fresh.DatabaseDSN(), fresh); err != nil {
				return err
			}
			return recordRestart(ctx, state, boundPort)
		},
		Scheduler:                     schedAdapter,
		CardDAV:                       cardDAVController,
		Logger:                        logger,
		DaemonVersion:                 Version,
		AnalyticsMode:                 analyticsMode,
		AnalyticsInitializationActive: analyticsAsync,
		AnalyticsRefreshPending:       cacheRefresher.Outstanding,
		IdleTracker:                   idleTracker,
		OperationGate:                 operationGate,
		ArchiveUpgradePending:         upgradePending.Load,
		ArchiveUpgradeFailed:          upgradeFailed.Load,
		OperationHistoryReader:        storeAdapter,
		BlobStore:                     blobStore,
		TelemetryCapture:              telemetry.CaptureHandler(telemetryReporter, cfg.Data.DataDir),
		MessageRecordings:             messageRecordings,
		DocbankAttachments:            docbankAttachments,
		SyncAlerts:                    state.syncAttempts.monitor.Snapshot,
		OnSourceLifecycleChanged:      state.syncAttempts.monitor.Poke,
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
	var eventsService *mcpevents.Service
	if cfg.MCPEvents.Enabled {
		var eventsErr error
		eventsService, eventsErr = newServeMCPEventsService(cfg, s, idleTracker, logger)
		if eventsErr != nil {
			logger.Warn("MCP Events disabled because state could not be loaded", "error", eventsErr)
		} else {
			apiOpts.MCPEvents = eventsService
		}
	}
	apiServer = api.NewServerWithOptions(apiOpts)
	if finishUpgrade != nil {
		upgradeDone := startArchiveUpgrade(ctx, finishUpgrade, s.SchemaWriteReady, operationGate, upgradeRelease, idleTracker, &upgradePending, &upgradeFailed, upgradeReady, logger)
		defer func() {
			cancel()
			select {
			case <-upgradeDone:
			case <-time.After(serveOperationDrainTimeout):
				resourceCleanupSafe = false
				logger.Warn("archive upgrade did not stop before shutdown")
			}
		}()
	}
	analyticsReady := make(chan struct{})
	storeAdapter.activateAnalyticsCache = newDaemonAnalyticsCacheActivator(cfg, s, apiServer, analyticsReady, policyReady, &analyticsInit)

	apiServer.StartAccountAttributionRecovery()
	if cfg.People.Sweep.Enabled {
		// The daemon owns the people sweep worker, so it owns manual brief
		// generation: POST /api/v1/people/{id}/brief/generate reports
		// unavailable in every process that does not.
		apiServer.SetPersonBriefGenerator(newPersonBriefManualRun(cfg, s))
	}

	// Start API server in goroutine
	apiAddr := apiListener.Addr().String()
	setStartupPhase("")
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
			listenerReserved = false
			resourceCleanupSafe = false
		}
		cancel()
		close(analyticsReady)
	} else {
		listenerReserved = false
		analyticsServerStarted = true
		resourceCleanupSafe = false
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
			analyticsInit = startDaemonAnalyticsInitializer(
				ctx, cfg, s, startupCacheIntent, apiServer, ownership,
				afterArchiveUpgrade{ready: policyReady, work: daemonAnalyticsCacheWorkTracker(idleTracker, analyticsInitGate)}, finishUpgrade != nil,
			)
		} else {
			analyticsInit = completedDaemonAnalyticsInitHandle()
		}
		close(analyticsReady)
		// Wait for the initializer to publish its startup barrier before vector
		// initialization can compete for shared archive resources.
		_ = analyticsInit.WaitStarted(ctx)
		if eventsService != nil && eventsService.Enabled() {
			eventsService.SyncIdleHold(ctx)
			defer eventsService.ReleaseIdleHold()
		}
		if idleTracker != nil {
			idleTracker.Touch()
			go idleTracker.Run(ctx)
			logger.Info("background daemon idle shutdown enabled", "timeout", cfg.Server.DaemonIdleTimeout)
		}

		vectorInit = startServeVectorInit(
			ctx, s, dbPath,
			afterArchiveUpgrade{
				ready: policyReady,
				work:  combineWorkTrackers(idleTracker, labelWorkTracker(operationGate, "background embedding work")),
			},
			apiServer, sched, blobStore,
		)
		mcpInitDone = startServeMCP(ctx, cmd, apiServer, state)
		localController := &localEmbeddingsController{
			state: state, store: s, dbPath: dbPath, handle: vectorInit, server: apiServer, scheduler: sched,
			gate: operationGate, runner: storeAdapter, openers: []visual.StreamOpener{blobStore},
			inspect: embedlocal.Inspect, install: embedlocal.Install, choice: embedlocal.ChoiceRecorded,
			serverFor: embedlocal.ServerFor,
		}
		apiServer.SetLocalEmbeddings(localController)
		apiServer.StartLocalEmbeddings(localController.Start)
		if eventsService != nil && eventsService.Enabled() {
			mcpEventsDone := make(chan struct{})
			go func() {
				defer close(mcpEventsDone)
				// Wait for archive upgrades and initial policy setup before polling changed messages.
				select {
				case <-ctx.Done():
					return
				case <-policyReady:
				}
				eventsService.Run(ctx, mcpevents.DefaultPollInterval)
			}()
			// Stop MCP Events delivery before the store closes.
			defer func() {
				cancel()
				<-mcpEventsDone
			}()
		}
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
		case err := <-analyticsInit.Fatal():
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
	beeperEvents.Stop()
	emailPush.Stop()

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
		resourceCleanupSafe = true
	}
	if err := cacheRefresher.Shutdown(shutdownCtx); err != nil {
		logger.Warn("analytics cache refresh did not stop within the shutdown drain timeout", "error", err)
		if retryErr := shutdownBackgroundCacheRefresher(cacheRefresher); retryErr != nil {
			resourceCleanupSafe = false
		} else {
			cacheRefresherShutdown = true
		}
	} else {
		cacheRefresherShutdown = true
	}
	// Wait for the background vector init regardless of the shutdown
	// outcome: the deferred s.Close() must not run under a still-running
	// init goroutine, and vectors.db needs closing whenever init finished.
	// Bound the wait by the time REMAINING on shutdownCtx rather than a
	// fresh full drain window — shutdownServeRuntime already consumed part
	// of it, and `daemon stop` budgets only one drain window before it kills
	// the daemon (serveStopGraceTimeout).
	if vectorInit != nil {
		if vectorInit.WaitContext(shutdownCtx) {
			if resourceCleanupSafe {
				vectorInit.CloseFeatures(logger)
			}
		} else {
			logger.Warn("vector init did not stop within the shutdown drain timeout; skipping vectors.db close")
		}
	}
	if analyticsInit != nil {
		analyticsReady := analyticsInit.WaitContext(shutdownCtx)
		if analyticsReady && resourceCleanupSafe {
			if err := closeDaemonAnalyticsEngines(apiServer, initialAnalyticsEngine, analyticsInit); err != nil {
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

func snapshotIMAPDraftPolicy(cfg *config.Config) []config.IMAPDraftSource {
	if cfg == nil {
		return nil
	}
	return append([]config.IMAPDraftSource(nil), cfg.IMAP.Drafts...)
}

func snapshotGmailDraftPolicy(cfg *config.Config) []config.GmailDraftSource {
	if cfg == nil {
		return nil
	}
	return append([]config.GmailDraftSource(nil), cfg.Gmail.Drafts...)
}

func snapshotBeeperDraftPolicy(cfg *config.Config) []config.GmailDraftSource {
	if cfg == nil {
		return nil
	}
	return append([]config.GmailDraftSource(nil), cfg.Beeper.Drafts...)
}

func runCardDAVScheduleReconcile(ctx context.Context, reconcile func(context.Context) error, logger *slog.Logger) {
	retry := backoff.NewExponentialBackOff()
	retry.InitialInterval = 5 * time.Second
	retry.MaxInterval = time.Minute
	_, _ = backoff.Retry(ctx, func() (struct{}, error) {
		if ctx.Err() != nil {
			return struct{}{}, backoff.Permanent(ctx.Err())
		}
		return struct{}{}, reconcile(ctx)
	}, backoff.WithBackOff(retry), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0), backoff.WithNotify(func(err error, wait time.Duration) {
		if ctx.Err() == nil && logger != nil {
			logger.Warn("CardDAV schedule reconciliation failed; retrying", "retry_in", wait, "error", err)
		}
	}))
}

func reconcileCardDAVSchedulerJob(sched *scheduler.Scheduler, cardDAVConfig config.CardDAVConfig, service api.CardDAVOperations, logger *slog.Logger, name string, state *invocation, upgradePending func() bool) error {
	jobName := api.CardDAVJobNameForConnection(name)
	if !cardDAVConfig.Enabled || cardDAVConfig.Schedule == "" {
		sched.RemoveJob(jobName)
		if cardDAVConfig.Enabled && cardDAVConfig.Schedule == "" {
			logger.Warn("carddav is enabled but has no schedule — the daemon will not sync it",
				"connection", name, "hint", `set a cron schedule (e.g. "0 */6 * * *") in [carddav]`)
		}
		return nil
	}
	if service == nil {
		sched.RemoveJob(jobName)
		hint := "save the CardDAV account with its password to repair the connection"
		switch cardDAVConfig.Provider {
		case "google":
			hint = "connect Google in CardDAV account settings, then test and save the account"
		case "microsoft":
			hint = "connect Microsoft in CardDAV account settings, then test and save the account"
		}
		logger.Warn("carddav credentials are unavailable or do not match saved discovery; skipping scheduled sync",
			"connection", name, "hint", hint)
		return nil
	}
	if err := sched.AddJob(scheduler.Job{
		Name: jobName, Schedule: cardDAVConfig.Schedule,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			if upgradePending != nil && upgradePending() {
				logger.Warn("skipping scheduled CardDAV sync while archive upgrade is pending", "connection", name)
				return errors.New("scheduled CardDAV sync skipped while archive upgrade is running; it runs at the next scheduled time")
			}
			_, err := service.Sync(ctx, carddav.SyncOptions{Trigger: store.CardDAVSyncTriggerScheduled})
			// Completed books remain committed after cancellation.
			if refreshErr := rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), jobName); refreshErr != nil {
				logger.Error("identity cache refresh failed", "error", refreshErr)
			}
			return recordSyncAttempt(ctx, "carddav", name, err)
		}),
	}); err != nil {
		return fmt.Errorf("schedule CardDAV connection %s: %w", name, err)
	}
	return nil
}

func recoverCardDAVSyncRunsAtStartup(ctx context.Context, st *store.Store, logger *slog.Logger) error {
	recovered, err := st.RecoverCardDAVSyncRunsContext(ctx)
	if err != nil {
		return fmt.Errorf("recover CardDAV sync runs at daemon startup: %w", err)
	}
	if recovered > 0 {
		logger.Info("recovered orphaned CardDAV sync runs", "count", recovered)
	}
	return nil
}

func recoverNativeOperationRunsAtStartup(ctx context.Context, st *store.Store, logger *slog.Logger) error {
	recoveredAt := time.Now().UTC()
	sourceRuns, err := st.RecoverSyncRunsContext(ctx, recoveredAt)
	if err != nil {
		return fmt.Errorf("recover source sync runs at daemon startup: %w", err)
	}
	if err := recoverCardDAVSyncRunsAtStartup(ctx, st, logger); err != nil {
		return err
	}
	if err := st.RecoverOperationInvocations(ctx, recoveredAt); err != nil {
		return fmt.Errorf("recover operation invocations at daemon startup: %w", err)
	}
	sweepRuns, err := st.RecoverPersonSweepRunsContext(ctx)
	if err != nil {
		return fmt.Errorf("recover person sweep runs at daemon startup: %w", err)
	}
	enrichmentRuns, err := st.RecoverPersonEnrichmentRunsContext(ctx, recoveredAt)
	if err != nil {
		return fmt.Errorf("recover person enrichment runs at daemon startup: %w", err)
	}
	if sourceRuns+sweepRuns+enrichmentRuns > 0 {
		logger.Info("recovered orphaned operation runs",
			"source_sync", sourceRuns, "person_sweep", sweepRuns,
			"person_enrichment", enrichmentRuns)
	}
	return nil
}

func daemonCacheRefreshError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func applyServerRuntimeConfig(options *api.ServerOptions, cfg *config.Config) {
	options.VectorCfg = cfg.Vector
}

func restartListenerChangedError(setting string) error {
	return fmt.Errorf("%s changed; msgvault is still running. Restore the old value, or restart msgvault on its computer and open the new address", setting)
}

func restartListenPort(configPort int) (int, error) {
	restartPort := os.Getenv(restartPortEnv)
	_ = os.Unsetenv(restartPortEnv)
	if configPort != 0 {
		return configPort, nil
	}
	if restartPort == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(restartPort)
	if err != nil {
		return 0, fmt.Errorf("invalid restart port: %w", err)
	}
	return port, nil
}

func listenServeAPI(ctx context.Context, bindAddr string, port int) (net.Listener, error) {
	resolved, err := resolveServeBind(bindAddr)
	if err != nil {
		return nil, err
	}
	bindAddr = resolved
	if bindAddr == "" {
		bindAddr = defaultDaemonBindAddr
	}
	addr := net.JoinHostPort(bindAddr, strconv.Itoa(port))
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		if port != 0 {
			return nil, fmt.Errorf(
				"API server address unavailable at %s: %w "+
					"(set a different [server] api_port, or unset it to auto-select an open port)",
				addr, err)
		}
		return nil, fmt.Errorf("API server address unavailable at %s: %w", addr, err)
	}
	return ln, nil
}

// listenerPort extracts the TCP port a listener bound to. With an ephemeral
// (api_port = 0) bind this is the OS-assigned port that clients discover
// through the daemon runtime record.
func listenerPort(ln net.Listener) (int, error) {
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		return tcpAddr.Port, nil
	}
	_, portText, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return 0, fmt.Errorf("parse API listener address %q: %w", ln.Addr().String(), err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return 0, fmt.Errorf("parse API listener port %q: %w", portText, err)
	}
	return port, nil
}

// withStopCause adds why ctx was canceled to err and keeps err.
func withStopCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); err != nil && !errors.Is(err, cause) {
		return errors.Join(cause, err)
	}
	return err
}

func serveStopContext(ctx context.Context, gate serveRuntimeOperationGate) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(serveAPIShutdownTimeout)
	var active bool
	if gate != nil {
		_, _, active = gate.Holder()
	}
	if !active {
		return context.WithTimeout(ctx, serveAPIShutdownTimeout)
	}

	// Close the listener now, but give the active operation's HTTP
	// handler time to send its response after it releases the gate.
	stopCtx, cancel := context.WithCancelCause(ctx)
	go func() {
		if gate.Wait(stopCtx) != nil {
			return
		}
		select {
		case <-stopCtx.Done():
		case <-time.After(max(time.Until(deadline), time.Second)):
			cancel(context.DeadlineExceeded)
		}
	}()
	return stopCtx, func() { cancel(nil) }
}

func shutdownServeRuntime(
	ctx context.Context,
	out io.Writer,
	apiServer serveRuntimeAPIServer,
	sched serveRuntimeScheduler,
	gate serveRuntimeOperationGate,
	restarting bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if out == nil {
		out = io.Discard
	}
	if gate != nil {
		gate.StartDrain()
	}
	_, _ = fmt.Fprintln(out, "Shutting down API server...")
	shutdownCtx := ctx
	if !restarting {
		var shutdownCancel context.CancelFunc
		shutdownCtx, shutdownCancel = serveStopContext(ctx, gate)
		defer shutdownCancel()
	}
	var schedCtx context.Context
	if sched != nil {
		schedCtx = sched.Stop()
	}
	if gate != nil {
		if _, _, active := gate.Holder(); active {
			_, _ = fmt.Fprintln(out, "Waiting for active archive operations to complete...")
		}
	}
	var shutdownErr error
	if apiServer != nil {
		shutdownErr = withStopCause(shutdownCtx, apiServer.Shutdown(shutdownCtx))
	}

	_, _ = fmt.Fprintln(out, "Waiting for running syncs to complete...")
	if schedCtx != nil {
		select {
		case <-schedCtx.Done():
		case <-time.After(serveSchedulerStopTimeout):
			_, _ = fmt.Fprintln(out, "Shutdown timed out after 30 seconds.")
		}
	}

	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return fmt.Errorf("wait for active archive operations: %w", err)
		}
	}
	_, _ = fmt.Fprintln(out, "Shutdown complete.")
	if shutdownErr != nil {
		return fmt.Errorf("API server shutdown: %w", shutdownErr)
	}
	return nil
}

type daemonSQLQueryOptions struct {
	fresh       bool
	archiveOnly bool
}

// runDaemonSQLQueryWithJobs serves committed data while refresh work runs in
// the daemon's background job registry. The request never waits for a cache
// builder; a fresh request or unusable publication receives a job ID instead.
func runDaemonSQLQueryWithJobs(
	ctx context.Context, c *config.Config, s *store.Store, engine query.Engine,
	sqlStr string, options daemonSQLQueryOptions, jobs *cacheBuildJobs,
) (*query.QueryResult, *api.CacheBuildAccepted, error) {
	if jobs == nil || c == nil || s == nil {
		return nil, nil, errors.New("daemon cache refresh unavailable")
	}
	if err := readonly.EnsureReadOnly(sqlStr); err != nil {
		return nil, nil, err
	}
	if s.IsPostgreSQL() {
		if options.archiveOnly {
			return nil, nil, api.ErrSQLQueryEngineUnavailable
		}
		if querier, ok := engine.(query.SQLQuerier); ok {
			result, err := querier.QuerySQL(ctx, sqlStr)
			return result, nil, err
		}
		return nil, nil, api.ErrSQLQueryEngineUnavailable
	}
	staleness, err := cachebuild.NeedsBuildForServing(ctx, c.DatabaseDSN(), c.AnalyticsDir())
	if err != nil {
		return nil, nil, fmt.Errorf("inspect analytics cache: %w", err)
	}
	if options.fresh {
		job, err := jobs.acceptAfterWrite(buildCacheModeAuto)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
		}
		return nil, &api.CacheBuildAccepted{
			Status: job.Status, JobID: job.JobID,
		}, nil
	}
	if staleness.NeedsBuild {
		if !c.Analytics.AutoBuildCache {
			if !staleness.HasUsablePublication {
				return nil, nil, api.ErrSQLQueryEngineUnavailable
			}
		} else if !staleness.HasUsablePublication {
			job, err := jobs.accept(buildCacheModeAuto)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
			}
			return nil, &api.CacheBuildAccepted{
				Status: job.Status, JobID: job.JobID, Cache: cacheFreshnessFromStaleness(staleness),
			}, nil
		}
		if c.Analytics.AutoBuildCache {
			if _, deferBuild := cachebuild.ScheduledCacheBuildDelay(staleness, c.Analytics.MinRebuildInterval, time.Now()); !deferBuild {
				if _, err := jobs.accept(buildCacheModeScheduledAuto); err != nil {
					return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
				}
			}
		}
	} else if c.Analytics.AutoBuildCache && staleness.HasUsablePublication {
		if err := jobs.verifyWhenDue(staleness.PublishedAt, c.Analytics.MinRebuildInterval, time.Now()); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
		}
	}
	// Raw SQL over a SQLite archive must use the committed Parquet views,
	// even if the aggregate engine is a SQL-capable fallback.
	current, ok := engine.(*analytics.Engine)
	var querier query.SQLQuerier = current
	if options.archiveOnly {
		duckOptions, err := cachebuild.RequestDuckDBOptions(c)
		if err != nil {
			return nil, nil, err
		}
		duckOptions.PolicyStore = s
		duckOptions.ConversationPolicyRevision = s.ConversationPolicyRevision
		duckEngine, err := query.NewArchiveDuckDBEngine(ctx, c.AnalyticsDir(), duckOptions)
		if err != nil {
			if errors.Is(err, cachepub.ErrCacheUnavailable) {
				return acceptUnavailableCacheQuery(c, jobs, options.fresh)
			}
			return nil, nil, fmt.Errorf("open archive SQL engine: %w", err)
		}
		defer func() { _ = duckEngine.Close() }()
		querier = duckEngine
	} else if !ok {
		duckEngine, err := cachebuild.OpenRequestDuckDBEngine(ctx, c, s)
		if err != nil {
			if errors.Is(err, cachepub.ErrCacheUnavailable) {
				return acceptUnavailableCacheQuery(c, jobs, options.fresh)
			}
			return nil, nil, fmt.Errorf("open DuckDB query engine: %w", err)
		}
		defer func() { _ = duckEngine.Close() }()
		querier = duckEngine
	}
	result, err := queryCommittedSQL(ctx, querier, sqlStr, staleness)
	if err != nil {
		if errors.Is(err, cachepub.ErrCacheUnavailable) {
			return acceptUnavailableCacheQuery(c, jobs, options.fresh)
		}
		return nil, nil, err
	}
	if result.Cache != nil {
		result.Cache.Building = jobs.active()
	}
	return result, nil, nil
}

func acceptUnavailableCacheQuery(
	c *config.Config, jobs *cacheBuildJobs, fresh bool,
) (*query.QueryResult, *api.CacheBuildAccepted, error) {
	if !fresh && !c.Analytics.AutoBuildCache {
		return nil, nil, api.ErrSQLQueryEngineUnavailable
	}
	job, err := jobs.accept(buildCacheModeAuto)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
	}
	return nil, &api.CacheBuildAccepted{Status: job.Status, JobID: job.JobID}, nil
}

func cacheFreshnessFromStaleness(staleness cachebuild.Staleness) *query.CacheFreshness {
	if !staleness.HasUsablePublication {
		return nil
	}
	return &query.CacheFreshness{
		Generation: staleness.Generation, PublishedAt: staleness.PublishedAt,
		StaleReason: staleness.Reason, PendingAdditions: staleness.PendingAdditions, Building: true,
	}
}

func queryCommittedSQL(
	ctx context.Context, querier query.SQLQuerier, sqlStr string, staleness cachebuild.Staleness,
) (*query.QueryResult, error) {
	result, err := querier.QuerySQL(ctx, sqlStr)
	if err != nil || result == nil || result.Cache == nil {
		return result, err
	}
	if result.Cache.Generation != staleness.Generation ||
		!result.Cache.PublishedAt.Equal(staleness.PublishedAt) {
		// A publication may have landed between the staleness probe and the
		// engine's read lock. Keep the engine's actual generation metadata.
		return result, nil
	}
	if staleness.NeedsBuild {
		result.Cache.StaleReason = staleness.Reason
		result.Cache.PendingAdditions = staleness.PendingAdditions
	}
	return result, nil
}

// openDaemonAnalyticsEngine picks the daemon's analytics engine once at
// startup and also returns the api.AnalyticsMode constant describing that
// choice, which /health reports so clients (the TUI launch notice) can tell
// cache-backed aggregates from live-SQL fallback.
func openDaemonAnalyticsEngine(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent startupCacheBuildIntent,
) (query.Engine, string, startupCacheBuildOutcome, error) {
	return openDaemonAnalyticsEngineWithRebuild(ctx, c, s, intent, nil, nil)
}

func openDaemonAnalyticsEngineWithRebuild(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent startupCacheBuildIntent,
	onFullRebuild func(),
	onProvisional func(query.Engine),
) (query.Engine, string, startupCacheBuildOutcome, error) {
	if c == nil || s == nil {
		return nil, "", startupCacheBuildOutcomeNone,
			errors.New("daemon analytics engine unavailable")
	}
	logger := loggerFromContext(ctx)
	if s.IsPostgreSQL() {
		outcome := startupCacheBuildOutcomeNone
		if intent != startupCacheBuildIntentNone {
			outcome = startupCacheBuildOutcomeUnconsumed
		}
		return query.NewEngine(s.DB(), true), api.AnalyticsModePostgres, outcome, nil
	}

	engineMode := c.Analytics.Engine
	if engineMode == "" {
		engineMode = config.AnalyticsEngineAuto
	}
	if engineMode == config.AnalyticsEngineSQL {
		logger.Info("using live SQL analytics engine",
			"engine", engineMode)
		outcome := startupCacheBuildOutcomeNone
		if intent != startupCacheBuildIntentNone {
			outcome = startupCacheBuildOutcomeUnconsumed
		}
		return newDaemonSQLiteEngine(s), api.AnalyticsModeSQL, outcome, nil
	}

	dbPath := c.DatabaseDSN()
	analyticsDir := c.AnalyticsDir()
	// A clean light check installs the published cache before the archive-wide
	// hashes run, so the first cache-backed list does not wait for them.
	light := intent == startupCacheBuildIntentNone && engineMode == config.AnalyticsEngineAuto &&
		c.Analytics.AutoBuildCache && onProvisional != nil
	staleness := inspectStartupCacheForRun(ctx, dbPath, analyticsDir, !light)
	var provisional query.Engine
	if light {
		if !staleness.NeedsBuild && staleness.HasUsablePublication {
			if duckEngine, err := openDaemonDuckDBEngineForRun(ctx, c, s); err == nil {
				provisional = duckEngine
				onProvisional(duckEngine)
			}
		}
		// The shared publication lock excludes only publication, so this check
		// never waits for a builder.
		staleness = inspectStartupCacheForRun(ctx, dbPath, analyticsDir, true)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", startupCacheBuildOutcomeNone, err
	}
	outcome := startupCacheBuildOutcomeNone
	automaticBuild := intent == startupCacheBuildIntentNone &&
		staleness.NeedsBuild && c.Analytics.AutoBuildCache
	if automaticBuild {
		// A restart must not force the full rebuild the post-sync path is
		// throttling: serve the recent publication and refresh once the
		// interval has elapsed.
		if remaining, throttle := cachebuild.ScheduledCacheBuildDelay(
			staleness, c.Analytics.MinRebuildInterval, scheduledCacheBuildNow(),
		); throttle {
			logger.Info("serving existing analytics cache; rebuild deferred by min_rebuild_interval",
				"published_at", staleness.PublishedAt,
				"remaining", remaining.String(),
				"reason", staleness.Reason)
			if refresher := daemonCacheRefresher; refresher != nil {
				refresher.RequestAfter(remaining, "startup")
			}
			automaticBuild = false
		}
	}
	shouldBuild := intent != startupCacheBuildIntentNone || automaticBuild
	var automaticBuildErr error
	if shouldBuild {
		// Incremental builds keep the brief cache wait. Full builds let auto
		// mode serve live entries until the replacement cache opens.
		fullBuild := staleness.FullRebuild
		reason := staleness.Reason
		if intent == startupCacheBuildIntentFull {
			fullBuild = true
			reason = "explicit full rebuild requested"
		}
		logger.Info("daemon startup step",
			"step", "build_analytics_cache",
			"reason", reason,
			"full_rebuild", fullBuild)

		// A provisional cache lacks the changes this build will publish, so
		// current results come from the live engine until it finishes.
		if (fullBuild || provisional != nil) && engineMode == config.AnalyticsEngineAuto && onFullRebuild != nil {
			onFullRebuild()
		}

		var buildErr error
		if intent != startupCacheBuildIntentNone {
			buildErr = buildStartupCacheSubprocessForRun(ctx, intent)
		} else {
			buildErr = buildCacheSubprocessForRun(ctx, staleness.FullRebuild)
		}
		if err := ctx.Err(); err != nil {
			if intent != startupCacheBuildIntentNone {
				outcome = startupCacheBuildOutcomeFailed
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = startupCacheBuildOutcomeFatal
				}
			}
			return nil, "", outcome, err
		}
		if buildErr != nil {
			if intent != startupCacheBuildIntentNone {
				outcome = startupCacheBuildOutcomeFailed
			}
			logger.Warn("daemon startup step failed",
				"step", "build_analytics_cache",
				"reason", reason,
				"full_rebuild", fullBuild,
				"error", buildErr)
			if intent != startupCacheBuildIntentNone {
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = startupCacheBuildOutcomeFatal
					return nil, "", outcome, fmt.Errorf("build analytics cache: %w", buildErr)
				}
				return newDaemonSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
			}
			// A usable publication can still be served below, including a
			// partial snapshot awaiting a full repair.
			automaticBuildErr = buildErr
		} else {
			logger.Info("daemon startup step complete",
				"step", "build_analytics_cache",
				"reason", reason,
				"full_rebuild", fullBuild)
		}
		staleness = inspectStartupCacheForRun(ctx, dbPath, analyticsDir, true)
		if err := ctx.Err(); err != nil {
			if intent != startupCacheBuildIntentNone {
				outcome = startupCacheBuildOutcomeFailed
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = startupCacheBuildOutcomeFatal
				}
			}
			return nil, "", outcome, err
		}
	}

	// A stale but usable publication is still served while automatic refresh
	// is on (the post-sync path throttles rebuilds the same way at runtime),
	// and always for engine="duckdb", which never falls back to live SQL.
	servesStale := staleness.HasUsablePublication &&
		(c.Analytics.AutoBuildCache || engineMode == config.AnalyticsEngineDuckDB)
	if !staleness.NeedsBuild || servesStale {
		if err := ctx.Err(); err != nil {
			return nil, "", outcome, err
		}
		duckEngine := provisional
		var err error
		if duckEngine == nil {
			duckEngine, err = openDaemonDuckDBEngineForRun(ctx, c, s)
		}
		if err != nil {
			if intent != startupCacheBuildIntentNone {
				outcome = startupCacheBuildOutcomeFailed
			}
			if engineMode == config.AnalyticsEngineDuckDB {
				if intent != startupCacheBuildIntentNone {
					outcome = startupCacheBuildOutcomeFatal
				}
				return nil, "", outcome, err
			}
			logger.Warn("DuckDB engine failed, falling back to live SQL",
				"error", err)
			return newDaemonSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
		}
		if intent != startupCacheBuildIntentNone {
			outcome = startupCacheBuildOutcomeFulfilled
		}
		if !c.Analytics.AutoBuildCache {
			logger.Warn(
				`automatic analytics cache refresh disabled; DuckDB analytics can become stale; engine = "sql" selects live aggregate data`,
				"auto_build_cache", false,
				"engine", engineMode,
			)
		}
		return duckEngine, api.AnalyticsModeDuckDB, outcome, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, "", outcome, err
	}
	if intent != startupCacheBuildIntentNone {
		outcome = startupCacheBuildOutcomeFailed
	}
	if engineMode == config.AnalyticsEngineDuckDB {
		if intent != startupCacheBuildIntentNone {
			outcome = startupCacheBuildOutcomeFatal
		}
		if automaticBuildErr != nil {
			return nil, "", outcome, fmt.Errorf("build analytics cache: %w", automaticBuildErr)
		}
		reason := staleness.Reason
		if reason == "" {
			reason = "analytics cache is missing or incomplete"
		}
		return nil, "", outcome,
			fmt.Errorf("analytics engine=duckdb requires a usable cache: %s", reason)
	}
	if staleness.Reason != "" {
		logger.Info("analytics cache not usable, using live SQL engine",
			"reason", staleness.Reason,
			"auto_build_cache", c.Analytics.AutoBuildCache)
	} else {
		logger.Info("analytics cache not built - using live SQL engine (run 'msgvault build-cache' for faster aggregates)",
			"auto_build_cache", c.Analytics.AutoBuildCache)
	}
	return newDaemonSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
}

var openDaemonDuckDBEngineForRun = cachebuild.OpenDaemonDuckDBEngine

var inspectStartupCacheForRun = cachebuild.NeedsBuildForStartup

func hasServeOAuthConfig(c *config.Config) bool {
	if c == nil {
		return false
	}
	return c.OAuth.HasAnyConfig() || hasMicrosoftServeConfig(c.Microsoft)
}

func hasMicrosoftServeConfig(c config.MicrosoftConfig) bool {
	if c.ClientID != "" {
		return true
	}
	for _, app := range c.Apps {
		if app.ClientID != "" {
			return true
		}
	}
	return false
}

func effectiveDaemonIdleTimeout(c *config.Config, logger *slog.Logger) time.Duration {
	if c == nil || os.Getenv(serveBackgroundChildEnv) != "1" || os.Getenv(servePersistentChildEnv) == runtimeBackgroundValue {
		return 0
	}
	logger = repairLogger(logger)
	timeout := c.Server.DaemonIdleTimeout
	if raw := os.Getenv(daemonIdleTimeoutEnv); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			logger.Warn("invalid daemon idle timeout override ignored",
				"env", daemonIdleTimeoutEnv,
				"value", raw,
				"error", err)
		} else {
			timeout = parsed
		}
	}
	return max(timeout, 0)
}

func newDaemonIdleTracker(c *config.Config, stop context.CancelFunc, logger *slog.Logger) *idletrack.Tracker {
	timeout := effectiveDaemonIdleTimeout(c, logger)
	if timeout <= 0 {
		return nil
	}
	return idletrack.New(timeout, func() {
		repairLogger(logger).Info("background daemon idle timeout elapsed; shutting down", "timeout", timeout)
		stop()
	})
}

func newServeMCPEventsService(cfg *config.Config, st mcpevents.Store, idleTracker *idletrack.Tracker, logger *slog.Logger) (*mcpevents.Service, error) {
	var idleHold mcpevents.IdleHold
	if idleTracker != nil {
		idleHold = idleTracker
	}
	return mcpevents.NewService(mcpevents.ServiceOptions{
		StatePath: filepath.Join(cfg.TokensDir(), "mcp-events.json"),
		Store:     st,
		IdleHold:  idleHold,
		Logger:    logger,
	})
}

// storeAPIAdapter adapts store.Store to the API store interfaces.
// Since api.APIMessage, api.StoreStats, etc. are type aliases for store types,
// the adapter methods are simple pass-throughs with no conversion needed.
type storeAPIAdapter struct {
	operationGate             api.OperationGate
	embeddingsOptimizeMu      stdsync.Mutex
	embeddingsBuildRunning    atomic.Bool
	embeddingsScheduler       *scheduler.Scheduler
	store                     *store.Store
	config                    *config.Config
	options                   invocationOptions
	logger                    *slog.Logger
	draftPolicy               []config.IMAPDraftSource
	draftClientFactory        func(context.Context, *store.Source) (*imaplib.Client, error)
	gmailDraftPolicy          []config.GmailDraftSource
	beeperDraftPolicy         []config.GmailDraftSource
	gmailDraftClientFactory   func(context.Context, *store.Source) (gmail.DraftAPI, error)
	calendarClientFactory     func(context.Context, config.GCalSource, bool) (gcal.ControlAPI, error)
	emailTagClientFactory     func(context.Context, *store.Source) (gmail.API, error)
	microsoftTagClientFactory func(context.Context, *store.Source, bool) (*msmail.Client, error)
	// draftCacheRefresh rebuilds the analytics cache after a draft is durable,
	// the same best-effort hook the meeting importer uses.
	draftCacheRefresh     func(context.Context, string) error
	attachmentMaintenance *attachmentMaintenance
	meetingImporter       *meetingimport.Importer
	messageImporter       *messageimport.Importer
	// analyticsDir is the daemon's Parquet analytics cache directory, used
	// to read the revision committed by the derived-refresh child.
	analyticsDir           string
	activateAnalyticsCache func(context.Context) error
	cacheJobs              *cacheBuildJobs
	personEnrichmentConfig personenrichment.Config
	lookupEnv              personenrichment.CredentialLookup
	lookupProvider         personenrichment.ProviderCredentialLookup
}

// publishedConfig applies live mail clients and vector activation without adopting
// other saved edits that remain pending until their runtime is activated.
func (a *storeAPIAdapter) publishedConfig(ctx context.Context) *config.Config {
	cfg := a.config.ReloadMailClients()
	vectorCfg, ok := api.PublishedVectorConfig(ctx)
	if !ok || cfg == nil {
		return cfg
	}
	current := *cfg
	current.Vector = vectorCfg
	return &current
}

func (a *storeAPIAdapter) invocationContext(ctx context.Context) context.Context {
	if a == nil {
		return ctx
	}
	state := newInvocation()
	state.cfg = a.publishedConfig(ctx)
	state.options = a.options
	if a.logger != nil {
		state.logger = a.logger
	}
	return withInvocation(ctx, state)
}

// OpenMessageExport serves GET /api/v1/cli/messages/export.
func (a *storeAPIAdapter) OpenMessageExport(ctx context.Context, request export.MessagesRequest) (*export.MessagesExport, error) {
	return export.OpenMessages(ctx, a.store, request)
}

func (a *storeAPIAdapter) GrantPersonMatchConsentContext(ctx context.Context, disclosure personmatch.Disclosure, actor string, mutationGate func(context.Context) (func(), error)) (*store.PersonMatchConsent, bool, error) {
	return a.store.GrantPersonMatchConsentContext(ctx, disclosure, actor, mutationGate)
}

func (a *storeAPIAdapter) RevokePersonMatchConsentContext(ctx context.Context, fingerprint, actor string, mutationGate func(context.Context) (func(), error)) (bool, error) {
	return a.store.RevokePersonMatchConsentContext(ctx, fingerprint, actor, mutationGate)
}

func (a *storeAPIAdapter) HasPersonMatchConsentContext(ctx context.Context, fingerprint string) (bool, error) {
	return a.store.HasPersonMatchConsentContext(ctx, fingerprint)
}

func (a *storeAPIAdapter) PersonMatchConsentEgressContext(
	ctx context.Context, fingerprint string, dispatch func() error,
) (bool, error) {
	return a.store.PersonMatchConsentEgressContext(ctx, fingerprint, dispatch)
}

func (a *storeAPIAdapter) EnsurePersonMatchScoringCandidatesContext(ctx context.Context, limit int) (int, error) {
	return a.store.EnsurePersonMatchScoringCandidatesContext(ctx, limit)
}

func (a *storeAPIAdapter) CaptureConversationPolicyWork(ctx context.Context) (context.Context, error) {
	return a.store.CaptureConversationPolicyWork(ctx)
}

func (a *storeAPIAdapter) ClaimNextIdentityMatchJudgmentContext(ctx context.Context, owner string, leaseDuration time.Duration, scoringVersion ...string) (*store.IdentityMatchJudgmentLease, error) {
	return a.store.ClaimNextIdentityMatchJudgmentContext(ctx, owner, leaseDuration, scoringVersion...)
}

func (a *storeAPIAdapter) RecordIdentityMatchJudgmentContext(ctx context.Context, lease store.IdentityMatchJudgmentLease, input store.IdentityMatchJudgmentInput) (*store.IdentityMatchJudgment, error) {
	return a.store.RecordIdentityMatchJudgmentContext(ctx, lease, input)
}

func (a *storeAPIAdapter) ListIdentityMatchJudgmentsContext(ctx context.Context, candidateID int64, limit int, beforeID ...int64) ([]store.IdentityMatchJudgment, error) {
	return a.store.ListIdentityMatchJudgmentsContext(ctx, candidateID, limit, beforeID...)
}

func (a *storeAPIAdapter) DirectoryPeopleForParticipantsAtContext(
	ctx context.Context, participantIDs []int64, evaluatedAt time.Time,
) (map[int64]store.DirectoryPersonSummary, error) {
	return a.store.DirectoryPeopleForParticipantsAtContext(ctx, participantIDs, evaluatedAt)
}

func (a *storeAPIAdapter) ProfilePeersContext(
	ctx context.Context, participantIDs []int64,
) (map[int64][]int64, error) {
	return a.store.ProfilePeersContext(ctx, participantIDs)
}

var _ api.MessageStore = (*storeAPIAdapter)(nil)
var _ api.CtxMessageStore = (*storeAPIAdapter)(nil)
var _ api.MessageIdentityStore = (*storeAPIAdapter)(nil)
var _ api.PersonFactStore = (*storeAPIAdapter)(nil)
var _ api.PersonBriefStore = (*storeAPIAdapter)(nil)
var _ api.MeetingImporter = (*storeAPIAdapter)(nil)
var _ api.MessageImporter = (*storeAPIAdapter)(nil)
var _ api.MuesliImporter = (*storeAPIAdapter)(nil)
var _ api.HexImporter = (*storeAPIAdapter)(nil)
var _ api.HexRecordingImporter = (*storeAPIAdapter)(nil)
var _ api.SourceStatusStore = (*storeAPIAdapter)(nil)
var _ api.CLIStore = (*storeAPIAdapter)(nil)
var _ api.ContextCLIStore = (*storeAPIAdapter)(nil)
var _ api.CLIStartupMigrationStore = (*storeAPIAdapter)(nil)
var _ api.CLICacheBuilder = (*storeAPIAdapter)(nil)
var _ api.CLISyncRunner = (*storeAPIAdapter)(nil)
var _ api.CLIVerifyRunner = (*storeAPIAdapter)(nil)
var _ api.CLIRepairEncodingRunner = (*storeAPIAdapter)(nil)
var _ api.CLIRepairMessageRunner = (*storeAPIAdapter)(nil)
var _ api.CLIRunner = (*storeAPIAdapter)(nil)
var _ api.CLIAddCalendarPlanner = (*storeAPIAdapter)(nil)
var _ api.CLIDeleteStagedPlanner = (*storeAPIAdapter)(nil)
var _ api.CLIDeletionManifestSaver = (*storeAPIAdapter)(nil)
var _ api.DeletionManifestLister = (*storeAPIAdapter)(nil)
var _ api.DeletionManifestCanceller = (*storeAPIAdapter)(nil)
var _ api.CLIDeduplicatePlanner = (*storeAPIAdapter)(nil)
var _ api.CLIEmbeddingsPlanner = (*storeAPIAdapter)(nil)
var _ api.CLIDedupDeleteStore = (*storeAPIAdapter)(nil)
var _ api.ContextCLIDedupDeleteStore = (*storeAPIAdapter)(nil)
var _ api.CLIDeletionPurgeStore = (*storeAPIAdapter)(nil)
var _ api.IdentityLinkStore = (*storeAPIAdapter)(nil)
var _ api.IdentityMatchStore = (*storeAPIAdapter)(nil)
var _ api.PersonProfileStore = (*storeAPIAdapter)(nil)
var _ api.PersonCompletionStore = (*storeAPIAdapter)(nil)
var _ api.PersonTrackingStore = (*storeAPIAdapter)(nil)
var _ api.PersonNetworkStore = (*storeAPIAdapter)(nil)
var _ api.PersonProfileValueStore = (*storeAPIAdapter)(nil)
var _ api.CommunicationServiceStore = (*storeAPIAdapter)(nil)
var _ api.AttributeDefinitionStore = (*storeAPIAdapter)(nil)
var _ api.PersonAttributeStore = (*storeAPIAdapter)(nil)
var _ api.PersonRelationshipStore = (*storeAPIAdapter)(nil)
var _ api.OrganizationStore = (*storeAPIAdapter)(nil)
var _ api.EmploymentStore = (*storeAPIAdapter)(nil)
var _ api.IdentityCacheRefresher = (*storeAPIAdapter)(nil)
var _ api.ClusterLookupStore = (*storeAPIAdapter)(nil)
var _ api.ConversationWindowStore = (*storeAPIAdapter)(nil)
var _ api.ChangedMessageLister = (*storeAPIAdapter)(nil)
var _ api.ArchiveIdentifier = (*storeAPIAdapter)(nil)
var _ operations.HistoryReader = (*storeAPIAdapter)(nil)
var _ api.ActivityStore = (*storeAPIAdapter)(nil)
var _ api.ParticipantIdentityContextStore = (*storeAPIAdapter)(nil)
var _ interface {
	ProfilePeersContext(ctx context.Context, participantIDs []int64) (map[int64][]int64, error)
} = (*storeAPIAdapter)(nil)

// personagenda.IdentityStore backs the live person agenda routes; without the
// forwarding method below the backend starts nil and every agenda endpoint
// answers 503 task_integration_unavailable.
var _ personagenda.IdentityStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) ContactStateContext(
	ctx context.Context, personID int64, now time.Time,
) (store.ContactState, error) {
	return a.store.ContactStateContext(ctx, personID, now)
}

func (a *storeAPIAdapter) PersonDaysContext(
	ctx context.Context, request store.PersonDaysRequest,
) (*store.PersonDaysPage, error) {
	return a.store.PersonDaysContext(ctx, request)
}

func (a *storeAPIAdapter) PersonDayContext(
	ctx context.Context, request store.PersonDayRequest,
) (*store.PersonDayPage, error) {
	return a.store.PersonDayContext(ctx, request)
}

// Kata issue evidence reaches the API through the adapter.
func (a *storeAPIAdapter) LoadKataEvidenceSource(ctx context.Context, selector kataevidence.Selector) (kataevidence.SourceRecord, error) {
	return a.store.LoadKataEvidenceSource(ctx, selector)
}

func (a *storeAPIAdapter) ReadKataEvidenceSource(ctx context.Context, ref kataevidence.Reference) (kataevidence.SourceRecord, error) {
	return a.store.ReadKataEvidenceSource(ctx, ref)
}

func (a *storeAPIAdapter) KataCitationSource(ctx context.Context, messageID, attachmentID int64) ([]kataevidence.Reference, error) {
	return a.store.KataCitationSource(ctx, messageID, attachmentID)
}

func (a *storeAPIAdapter) KataDocbankBinding(ctx context.Context, destination string, attachmentID int64) (kataevidence.DocbankBinding, error) {
	return a.store.KataDocbankBinding(ctx, destination, attachmentID)
}

func (a *storeAPIAdapter) MediaRevision(ctx context.Context, attachmentID int64) (string, error) {
	revision, err := mediasubmit.MediaRevision(ctx, a.store, attachmentID)
	if mediasubmit.MediaRevisionUnavailable(err) {
		return "", kataevidence.ErrUnavailable
	}
	if mediasubmit.MediaRevisionChanged(err) {
		return "", kataevidence.ErrChanged
	}
	return revision, err
}

// ListPersonUIDsContext forwards to the store so the daemon's adapter, not a
// bare *store.Store, satisfies the agenda identity lookup.
func (a *storeAPIAdapter) ListPersonUIDsContext(ctx context.Context, personID int64) ([]string, error) {
	return a.store.ListPersonUIDsContext(ctx, personID)
}

func (a *storeAPIAdapter) DayContext(
	ctx context.Context, request store.DayRequest,
) (*store.DayPage, error) {
	return a.store.DayContext(ctx, request)
}

func (a *storeAPIAdapter) ListDailyNoteEntriesContext(
	ctx context.Context, localDate string, limit, offset int,
) ([]store.DailyNoteEntry, error) {
	return a.store.ListDailyNoteEntriesContext(ctx, localDate, limit, offset)
}

func (a *storeAPIAdapter) CreateDailyNoteEntryContext(
	ctx context.Context, input store.DailyNoteEntryInput,
) (*store.DailyNoteEntry, error) {
	return a.store.CreateDailyNoteEntryContext(ctx, input)
}

func (a *storeAPIAdapter) DeleteDailyNoteEntryContext(ctx context.Context, id int64) error {
	return a.store.DeleteDailyNoteEntryContext(ctx, id)
}

func (a *storeAPIAdapter) ConversationExistsContext(ctx context.Context, conversationID int64) (bool, error) {
	return a.store.ConversationExistsContext(ctx, conversationID)
}

func (a *storeAPIAdapter) RefreshChatMembersContext(ctx context.Context) error {
	return a.store.RefreshChatMembersContext(ctx)
}

func (a *storeAPIAdapter) SearchChatsMetadataContext(ctx context.Context, q store.ChatDiscoveryQuery) (*store.ChatDiscoveryPage, error) {
	return a.store.SearchChatsMetadataContext(ctx, q)
}

func (a *storeAPIAdapter) GetConversationWindowContext(
	ctx context.Context,
	conversationID, anchorID int64,
	before, after int,
	start, end *time.Time,
) (*store.ConversationWindow, error) {
	return a.store.GetConversationWindowContext(ctx, conversationID, anchorID, before, after, start, end)
}

// ListChangedMessages exposes the content-change feed to the API server. The
// daemon passes this adapter -- not *store.Store -- as ServerOptions.Store, so
// without this method the route's optional-interface check fails and the
// endpoint reports itself unavailable on every production request.
func (a *storeAPIAdapter) ListChangedMessages(
	ctx context.Context, since store.ChangedMessagesCursor, limit int,
) (store.ChangedMessagePage, error) {
	return a.store.ListChangedMessages(ctx, since, limit)
}

// ArchiveUIDContext exposes the archive's durable identity to the API server, which
// binds every change-feed cursor to it so a cursor cannot be resumed against a
// different archive. Same reason as ListChangedMessages above: the daemon
// passes this adapter, not *store.Store, so without this method the route
// reports itself unavailable on every production request.
func (a *storeAPIAdapter) ArchiveUIDContext(ctx context.Context) (string, error) {
	return a.store.ArchiveUIDContext(ctx)
}

func (a *storeAPIAdapter) ActiveOperationTokenKey(ctx context.Context) (store.OperationTokenKey, error) {
	return a.store.ActiveOperationTokenKey(ctx)
}

func (a *storeAPIAdapter) OperationTokenKey(
	ctx context.Context, keyID string,
) (store.OperationTokenKey, error) {
	return a.store.OperationTokenKey(ctx, keyID)
}

func (a *storeAPIAdapter) Kinds() []operations.Kind {
	return a.store.Kinds()
}

func (a *storeAPIAdapter) ListRuns(ctx context.Context, query operations.Query) (operations.HistorySnapshot, error) {
	return a.store.ListRuns(ctx, query)
}

func (a *storeAPIAdapter) GetRun(ctx context.Context, id operations.StableID) (operations.Run, error) {
	return a.store.GetRun(ctx, id)
}

func (a *storeAPIAdapter) LaneStatus(
	ctx context.Context, kind operations.Kind,
) (operations.LaneHistoryStatus, error) {
	return a.store.LaneStatus(ctx, kind)
}

func (a *storeAPIAdapter) GetStats() (*api.StoreStats, error) {
	return a.store.GetStats()
}

func (a *storeAPIAdapter) ImportMeeting(
	ctx context.Context,
	req meetingimport.Request,
) (meetingimport.Result, error) {
	if a == nil || a.meetingImporter == nil {
		return meetingimport.Result{}, meetingimport.ErrUnavailable
	}
	return a.meetingImporter.Import(ctx, req)
}

func (a *storeAPIAdapter) ImportMessage(
	ctx context.Context,
	req messageimport.Request,
) (messageimport.Result, error) {
	if a == nil || a.messageImporter == nil {
		return messageimport.Result{}, messageimport.ErrUnavailable
	}
	return a.messageImporter.Import(ctx, req)
}

// ImportMuesliRecording uses the shared attachment writer; Docbank discovers it
// through ordinary stored audio classification and attachment journal changes.
func (a *storeAPIAdapter) ImportMuesliRecording(ctx context.Context, upload muesli.RecordingUpload, input io.Reader, maxBytes int64) (bool, error) {
	if a == nil || a.store == nil || a.config == nil {
		return false, errors.New("muesli recording import unavailable")
	}
	changed, err := muesli.NewImporter(a.store).ImportRecording(ctx, upload, a.config.AttachmentsDir(), input, maxBytes)
	if changed {
		queueActivityProjection(a.embeddingsScheduler, a.logger)
	}
	if changed && !upload.NoBuildCache {
		refreshCtx := context.WithoutCancel(a.invocationContext(ctx))
		if refreshErr := rebuildMuesliCacheAfterScheduledSync(refreshCtx, "muesli"); refreshErr != nil && a.logger != nil {
			a.logger.Warn("Muesli cache refresh deferred", "error_class", "internal")
		}
	}
	return changed, err
}

// ImportMuesli receives bounded recorder-local evidence under the API gate.
func (a *storeAPIAdapter) ImportMuesli(ctx context.Context, req muesli.RemoteRequest) (muesli.RemoteResult, error) {
	if a == nil || a.store == nil {
		return muesli.RemoteResult{}, errors.New("muesli import unavailable")
	}
	result, err := muesli.NewImporter(a.store).
		WithLocation(dayLocation(invocationFromContext(a.invocationContext(ctx)))).
		ImportRemote(ctx, req)
	if result.Changed {
		queueActivityProjection(a.embeddingsScheduler, a.logger)
	}
	refreshCtx := context.WithoutCancel(a.invocationContext(ctx))
	if req.Action == "refresh" && err == nil && req.BuildCache {
		err = a.queueCacheRefreshAfterManualSync(true, req.NoBuildCache)
	} else if result.Changed && !req.NoBuildCache {
		// A committed write still needs a refresh when checkpoint/link work fails.
		if refreshErr := rebuildMuesliCacheAfterScheduledSync(refreshCtx, "muesli"); refreshErr != nil && a.logger != nil {
			a.logger.Warn("Muesli cache refresh deferred", "error_class", "internal")
		}
	}
	return result, err
}

// ImportHexRecording uses the shared attachment writer; Docbank discovers it
// through ordinary stored audio classification and attachment journal changes.
func (a *storeAPIAdapter) ImportHexRecording(ctx context.Context, upload hex.RecordingUpload, input io.Reader, maxBytes int64) (bool, error) {
	if a == nil || a.store == nil || a.config == nil {
		return false, errors.New("hex recording import unavailable")
	}
	changed, err := hex.NewImporter(a.store).ImportRecording(ctx, upload, a.config.AttachmentsDir(), input, maxBytes)
	if changed {
		queueActivityProjection(a.embeddingsScheduler, a.logger)
	}
	if changed && !upload.NoBuildCache {
		refreshCtx := context.WithoutCancel(a.invocationContext(ctx))
		if refreshErr := rebuildHexCacheAfterScheduledSync(refreshCtx, "hex"); refreshErr != nil && a.logger != nil {
			a.logger.Warn("Hex cache refresh deferred", "error_class", "internal")
		}
	}
	return changed, err
}

// ImportHex receives bounded recorder-local evidence under the API gate.
func (a *storeAPIAdapter) ImportHex(ctx context.Context, req hex.RemoteRequest) (hex.RemoteResult, error) {
	if a == nil || a.store == nil {
		return hex.RemoteResult{}, errors.New("hex import unavailable")
	}
	result, err := hex.NewImporter(a.store).ImportRemote(ctx, req)
	if result.Changed {
		queueActivityProjection(a.embeddingsScheduler, a.logger)
	}
	refreshCtx := context.WithoutCancel(a.invocationContext(ctx))
	if req.Action == "refresh" && err == nil && req.BuildCache {
		err = a.queueCacheRefreshAfterManualSync(true, req.NoBuildCache)
	} else if result.Changed && !req.NoBuildCache {
		// A committed write still needs a refresh when checkpoint/link work fails.
		if refreshErr := rebuildHexCacheAfterScheduledSync(refreshCtx, "hex"); refreshErr != nil && a.logger != nil {
			a.logger.Warn("Hex cache refresh deferred", "error_class", "internal")
		}
	}
	return result, err
}

func (a *storeAPIAdapter) GetStatsContext(ctx context.Context) (*api.StoreStats, error) {
	return a.store.GetStatsContext(ctx)
}

func (a *storeAPIAdapter) BeginReadSnapshotContext(ctx context.Context) (context.Context, func(), error) {
	return a.store.BeginReadSnapshotContext(ctx)
}
func (a *storeAPIAdapter) DB() *sql.DB          { return a.store.DB() }
func (a *storeAPIAdapter) IsPostgreSQL() bool   { return a.store.IsPostgreSQL() }
func (a *storeAPIAdapter) FTSSearchReady() bool { return a.store.FTSSearchReady() }
func (a *storeAPIAdapter) RepairAccountAttributionContext(ctx context.Context, sourceID int64, progress func(store.AccountAttributionRepairSummary)) (store.AccountAttributionRepairSummary, error) {
	return a.store.RepairAccountAttributionContext(ctx, sourceID, progress)
}

func (a *storeAPIAdapter) ListMessagesContext(
	ctx context.Context, offset, limit int, sourceIDs []int64,
) ([]api.APIMessage, int64, error) {
	return a.store.ListMessagesContext(ctx, offset, limit, sourceIDs)
}

var _ api.MessageBodyLoader = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) ForeignContactValuesContext(ctx context.Context, messageIDs []int64) (map[int64]store.ForeignContactValues, error) {
	return a.store.ForeignContactValuesContext(ctx, messageIDs)
}

func (a *storeAPIAdapter) PopulateMessageBodiesContext(ctx context.Context, messages []store.APIMessage) error {
	return a.store.PopulateMessageBodiesContext(ctx, messages)
}

func (a *storeAPIAdapter) GetMessageContext(ctx context.Context, id int64) (*api.APIMessage, error) {
	return a.store.GetMessageContext(ctx, id)
}

func (a *storeAPIAdapter) GetMessagesSummariesByIDsContext(
	ctx context.Context, ids []int64,
) ([]api.APIMessage, error) {
	return a.store.GetMessagesSummariesByIDsContext(ctx, ids)
}

func (a *storeAPIAdapter) GetFileMetadata(ctx context.Context, id int64) (*store.FileMetadata, error) {
	return a.store.GetFileMetadata(ctx, id)
}

func (a *storeAPIAdapter) GetFileMetadataBatch(ctx context.Context, ids []int64) (map[int64]store.FileMetadata, error) {
	return a.store.GetFileMetadataBatch(ctx, ids)
}

func (a *storeAPIAdapter) SenderClassCeilingsContext(ctx context.Context, participantIDs, personIDs, allowedSourceIDs []int64) (store.SenderClassCeilings, error) {
	return a.store.SenderClassCeilingsContext(ctx, participantIDs, personIDs, allowedSourceIDs)
}

func (a *storeAPIAdapter) MessageHeaderBlockContext(ctx context.Context, id int64) ([]byte, error) {
	return a.store.MessageHeaderBlockContext(ctx, id)
}

func (a *storeAPIAdapter) MessageSenderEvidenceContext(ctx context.Context, messageID int64, sourceIDs []int64) (store.MessageSenderEvidence, error) {
	return a.store.MessageSenderEvidenceContext(ctx, messageID, sourceIDs)
}

func (a *storeAPIAdapter) GetArchivedMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.store.GetMessageRawContext(ctx, id)
}

func (a *storeAPIAdapter) GetStatsForScope(sourceIDs []int64) (*store.Stats, error) {
	return a.store.GetStatsForScope(sourceIDs)
}

func (a *storeAPIAdapter) GetStatsForScopeContext(
	ctx context.Context,
	sourceIDs []int64,
) (*store.Stats, error) {
	return a.store.GetStatsForScopeContext(ctx, sourceIDs)
}

func (a *storeAPIAdapter) ListMessages(offset, limit int) ([]api.APIMessage, int64, error) {
	return a.store.ListMessages(offset, limit)
}

func (a *storeAPIAdapter) GetMessage(id int64) (*api.APIMessage, error) {
	return a.store.GetMessage(id)
}

func (a *storeAPIAdapter) MessageRemoteImagesContext(ctx context.Context, id int64) (map[string]store.AttachmentRef, error) {
	return a.store.MessageRemoteImagesContext(ctx, id)
}

func (a *storeAPIAdapter) GetMessagesSummariesByIDs(ids []int64) ([]api.APIMessage, error) {
	return a.store.GetMessagesSummariesByIDs(ids)
}

func (a *storeAPIAdapter) SearchMessages(query string, offset, limit int) ([]api.APIMessage, int64, error) {
	return a.store.SearchMessages(query, offset, limit)
}

func (a *storeAPIAdapter) SearchMessagesQuery(q *search.Query, offset, limit int) ([]api.APIMessage, int64, error) {
	return a.store.SearchMessagesQuery(q, offset, limit)
}

func (a *storeAPIAdapter) SearchMessagesContext(ctx context.Context, query string, offset, limit int) ([]api.APIMessage, int64, error) {
	return a.store.SearchMessagesContext(ctx, query, offset, limit)
}

func (a *storeAPIAdapter) SearchMessagesQueryContext(ctx context.Context, q *search.Query, offset, limit int) ([]api.APIMessage, int64, error) {
	return a.store.SearchMessagesQueryContext(ctx, q, offset, limit)
}

func (a *storeAPIAdapter) SearchMessageIDsQueryContext(
	ctx context.Context, q *search.Query, limit int,
) ([]int64, int64, error) {
	return a.store.SearchMessageIDsQueryContext(ctx, q, limit)
}

func (a *storeAPIAdapter) SearchMessageIDsFTSContext(
	ctx context.Context, q *search.Query, limit int,
) ([]int64, int64, error) {
	return a.store.SearchMessageIDsFTSContext(ctx, q, limit)
}

func (a *storeAPIAdapter) NeedsFTSBackfillContext(ctx context.Context) (bool, error) {
	return a.store.NeedsFTSBackfillContext(ctx)
}
func (a *storeAPIAdapter) NeedsFTSBackfill() bool {
	return a.store.NeedsFTSBackfill()
}

func (a *storeAPIAdapter) NeedsFTSBackfillQuick() bool {
	return a.store.NeedsFTSBackfillQuick()
}

func (a *storeAPIAdapter) NeedsFTSBackfillQuickContext(ctx context.Context) bool {
	return a.store.NeedsFTSBackfillQuickContext(ctx)
}

func (a *storeAPIAdapter) BackfillFTS(progress func(done, total int64)) (int64, error) {
	return a.store.BackfillFTS(progress)
}

func (a *storeAPIAdapter) BackfillFTSContext(ctx context.Context, progress func(done, total int64)) (int64, error) {
	return a.store.BackfillFTSContext(ctx, progress)
}

func (a *storeAPIAdapter) RebuildFTS(progress func(done, total int64)) (int64, error) {
	return a.store.RebuildFTS(progress)
}

func (a *storeAPIAdapter) RebuildFTSContext(
	ctx context.Context,
	progress func(done, total int64),
) (int64, error) {
	return a.store.RebuildFTSContext(ctx, progress)
}

func (a *storeAPIAdapter) RunStartupMigrationsContext(
	ctx context.Context,
	legacyIdentityAddresses []string,
) (store.StartupMigrationResult, error) {
	return a.store.RunStartupMigrationsContext(ctx, legacyIdentityAddresses)
}

func (a *storeAPIAdapter) BuildCLICache(
	ctx context.Context,
	fullRebuild bool,
	emit func(api.CLICacheBuildEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	if err := buildCacheSubprocessStream(ctx, fullRebuild, false, emit); err != nil {
		return err
	}
	if a.activateAnalyticsCache != nil {
		return a.activateAnalyticsCache(ctx)
	}
	return nil
}

func (a *storeAPIAdapter) RunCLISync(
	ctx context.Context,
	req api.CLISyncRequest,
	emit func(api.CLISyncEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	return a.runCLISyncOperationWithRunner(ctx, req, emit, func(ctx context.Context, args []string, emit func(string, string) error) error {
		return a.runChild(ctx, args, nil, "", emit)
	})
}

func (a *storeAPIAdapter) runCLISyncOperationWithRunner(
	ctx context.Context,
	req api.CLISyncRequest,
	emit func(api.CLISyncEvent) error,
	run cliSyncSubprocessRunner,
) error {
	defer queueActivityProjection(a.embeddingsScheduler, a.logger)
	var err error
	for {
		if req.YieldGate == nil || a.embeddingsScheduler == nil {
			err = a.runCLISyncWithRunner(ctx, req, emit, run)
			break
		}
		attempt, stop := a.embeddingsScheduler.YieldingJobContext(ctx, "msgvault historical import")
		err = a.runCLISyncWithRunner(attempt, req, emit, run)
		stop()
		if !errors.Is(err, errCLIInterrupted) || !jobctx.YieldedToWaiter(attempt) || ctx.Err() != nil {
			break
		}
		if err = a.store.PauseSyncOperationRuns(ctx, req.OperationID); err != nil {
			break
		}
		if !req.YieldGate() {
			err = context.Canceled
			break
		}
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if req.OperationID != "" {
		status := "done"
		if err != nil {
			status = "failed"
		}
		// A canceled run still records its terminal state.
		if finishErr := a.store.FinishSyncOperation(context.WithoutCancel(ctx), req.OperationID, status); finishErr != nil {
			return errors.Join(err, fmt.Errorf("finish sync operation: %w", finishErr))
		}
	}
	if queueErr := a.queueCacheRefreshAfterManualSync(req.BuildCache, req.NoBuildCache); queueErr != nil {
		err = errors.Join(err, queueErr)
	}
	return err
}

type cliSyncSubprocessRunner func(
	context.Context,
	[]string,
	func(stream, data string) error,
) error

func (a *storeAPIAdapter) runCLISyncWithRunner(
	ctx context.Context,
	req api.CLISyncRequest,
	emit func(api.CLISyncEvent) error,
	run cliSyncSubprocessRunner,
) error {
	emitSubprocess := func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLISyncEvent{Type: stream, Data: data})
	}
	return runAttachmentIngest(ctx, a.attachmentMaintenance, func(ctx context.Context) error {
		return run(ctx, cliSyncSubprocessArgs(req), emitSubprocess)
	})
}

// emitFolderArgs appends a --folder/--skip-folder flag for each
// element in values, e.g. "--folder Inbox --folder Archive".

func emitFolderArgs(args []string, flag string, values []string) []string {
	for _, v := range values {
		args = append(args, flag, v)
	}
	return args
}

func cliSyncSubprocessArgs(req api.CLISyncRequest) []string {
	if req.Full {
		args := []string{"sync-full"}
		if req.BuildCache {
			args = append(args, "--build-cache")
		}
		if req.NoBuildCache {
			args = append(args, "--no-build-cache")
		}
		if req.SourceIDSet {
			args = append(args, "--source-id", strconv.FormatInt(req.SourceID, 10))
		}
		if req.OperationID != "" {
			args = append(args, "--sync-operation-id", req.OperationID)
		}
		if req.Query != "" {
			args = append(args, "--query", req.Query)
		}
		if req.NoResume {
			args = append(args, "--noresume")
		}
		if req.RefreshLabels {
			args = append(args, "--refresh-labels")
		}
		if req.Before != "" {
			args = append(args, "--before", req.Before)
		}
		if req.After != "" {
			args = append(args, "--after", req.After)
		}
		if req.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(req.Limit))
		}
		args = emitFolderArgs(args, "--folder", req.Folders)
		args = emitFolderArgs(args, "--skip-folder", req.SkipFolders)
		if req.Email != "" {
			args = append(args, "--", req.Email)
		}
		return args
	}
	args := []string{syncIncrementalCmd.Name()}
	if req.RecoverExpiredHistory {
		args = append(args, "--recover-expired-history")
	}
	if req.BuildCache {
		args = append(args, "--build-cache")
	}
	if req.NoBuildCache {
		args = append(args, "--no-build-cache")
	}
	if req.SourceIDSet {
		args = append(args, "--source-id", strconv.FormatInt(req.SourceID, 10))
	}
	args = emitFolderArgs(args, "--folder", req.Folders)
	args = emitFolderArgs(args, "--skip-folder", req.SkipFolders)
	if req.Email != "" {
		args = append(args, "--", req.Email)
	}
	return args
}

func (a *storeAPIAdapter) RunCLIVerify(
	ctx context.Context,
	req api.CLIVerifyRequest,
	emit func(api.CLIVerifyEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	return a.runChild(ctx, cliVerifySubprocessArgs(req), nil, "", func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIVerifyEvent{Type: stream, Data: data})
	})
}

func cliVerifySubprocessArgs(req api.CLIVerifyRequest) []string {
	args := []string{"verify"}
	if req.SampleSize != 100 {
		args = append(args, "--sample", strconv.Itoa(req.SampleSize))
	}
	if req.SkipDBCheck {
		args = append(args, "--skip-db-check")
	}
	if req.JSON {
		args = append(args, "--json")
	}
	// The address is user data and must not be read as a flag.
	return append(args, "--", req.Email)
}

func (a *storeAPIAdapter) RunCLIRepairEncoding(
	ctx context.Context,
	emit func(api.CLIRepairEncodingEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	return a.runChild(ctx, []string{"repair-encoding"}, nil, "", func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIRepairEncodingEvent{Type: stream, Data: data})
	})
}

func (a *storeAPIAdapter) RunCLIRepairMessage(
	ctx context.Context,
	req api.CLIRepairMessageRequest,
	emit func(api.CLIRepairMessageEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	return a.runCLIRepairMessageWithRunner(ctx, req, emit, func(ctx context.Context, args []string, emit func(string, string) error) error {
		return a.runChild(ctx, args, nil, "", emit)
	})
}

func (a *storeAPIAdapter) runCLIRepairMessageWithRunner(
	ctx context.Context,
	req api.CLIRepairMessageRequest,
	emit func(api.CLIRepairMessageEvent) error,
	run cliSyncSubprocessRunner,
) error {
	emitSubprocess := func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIRepairMessageEvent{Type: stream, Data: data})
	}
	runRepair := func(ctx context.Context) error {
		return run(ctx, cliRepairMessageSubprocessArgs(req), emitSubprocess)
	}
	if req.Audit {
		return runRepair(ctx)
	}
	return runAttachmentIngest(ctx, a.attachmentMaintenance, runRepair)
}

func cliRepairMessageSubprocessArgs(req api.CLIRepairMessageRequest) []string {
	args := []string{"repair-message", "--local"}
	if req.Audit {
		args = append(args, "--audit")
	}
	if req.SourceID > 0 {
		args = append(args, "--source-id", strconv.FormatInt(req.SourceID, 10))
	}
	if req.JSON {
		args = append(args, "--json")
	}
	if req.Reference != "" {
		// The reference is user data. Terminate flag parsing so a value such
		// as "--audit" reaches the subprocess as a positional argument.
		args = append(args, "--", req.Reference)
	}
	return args
}

func (a *storeAPIAdapter) RunCLICommand(
	ctx context.Context,
	req api.CLIRunRequest,
	emit func(api.CLIRunEvent) error,
) error {
	ctx = a.invocationContext(ctx)
	return a.runCLICommandWithRunner(ctx, req, emit, a.runChild)
}

func (a *storeAPIAdapter) runChild(ctx context.Context, args []string, env map[string]string, cwd string, emit func(string, string) error) error {
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	return runDaemonCLISubprocessStreamWithEnv(ctx, args, env, cwd, emit)
}

// cliChildEnv adds what a command needs to know about the running daemon. The
// daemon keeps the people provider it started with, while the command reads the
// saved configuration, so revoking consent has to cover both.
func (a *storeAPIAdapter) cliChildEnv(req api.CLIRunRequest) map[string]string {
	env := maps.Clone(req.Env)
	delete(env, runningPeopleProviderEnv)
	if a.config == nil || !a.config.People.Sweep.Enabled ||
		len(req.Args) < 3 || req.Args[0] != "person" || req.Args[1] != "provider" || req.Args[2] != "revoke" {
		return env
	}
	profile, err := a.config.People.Sweep.Profile()
	if err != nil {
		return env // an invalid profile cannot run, so there is nothing to revoke
	}
	if env == nil {
		env = make(map[string]string, 1)
	}
	env[runningPeopleProviderEnv] = profile.Fingerprint + " " + a.config.People.Sweep.Provider.Name
	return env
}

type cliCommandSubprocessRunner func(
	context.Context,
	[]string,
	map[string]string,
	string,
	func(stream, data string) error,
) error

func (a *storeAPIAdapter) runCLICommandWithRunner(
	ctx context.Context,
	req api.CLIRunRequest,
	emit func(api.CLIRunEvent) error,
	run cliCommandSubprocessRunner,
) (runErr error) {
	if api.IsCLIRunEmbeddingsBuild(req.Args) {
		return a.runCLIEmbeddingsBuild(ctx, req, emit)
	}
	req.Args = cligrammar.Legacy(req.Args)
	defer a.queueProjectionAfterCLI(req.Args)
	if len(req.Args) >= 2 && req.Args[0] == "attachment" && req.Args[1] == "verify" {
		command := a.newDaemonVerifyAttachmentsCmd(req.Args[2:], emit)
		if err := command.ExecuteContext(ctx); err != nil {
			return fmt.Errorf("attachment verify: %w", err)
		}
		return nil
	}
	if api.IsCLIRunEmbeddingsOptimize(req.Args) {
		return a.runCLIEmbeddingsOptimize(ctx, req, emit)
	}
	if len(req.Args) >= 2 && req.Args[0] == "policy" && (req.Args[1] == "set" || req.Args[1] == "reset") {
		defer func() { runErr = errors.Join(runErr, a.queueCacheRefreshAfterManualSync(false, false)) }()
	}
	if deduplicateWriteCLICommand(req.Args) || (len(req.Args) >= 2 && req.Args[0] == "deletion" && req.Args[1] == "mark") {
		defer func() {
			runErr = errors.Join(runErr, a.queueCacheRefreshAfterWrite(false, false, true))
		}()
	} else if manualSyncCLICommand(req.Args) || commentWriteCLICommand(req.Args) {
		defer func() {
			force, skip := manualSyncCacheFlagValues(req.Args)
			runErr = errors.Join(runErr, a.queueCacheRefreshAfterManualSync(force, skip))
		}()
	}
	emitSubprocess := func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIRunEvent{Type: stream, Data: data})
	}
	if api.IsCLIRunMessageSend(req.Args) {
		return a.runCLIMessageSend(ctx, req, emit)
	}
	if api.IsCLIRunDraftCreate(req.Args) {
		if api.IsCLIRunDraftForward(req.Args) {
			return a.runCLIForwardDraft(ctx, req, emit)
		}
		if api.IsCLIRunDraftCompose(req.Args) {
			return a.runCLIComposeDraft(ctx, req, emit)
		}
		return a.runCLIReplyDraft(ctx, req, emit)
	}
	if api.IsCLIRunDraftSendAs(req.Args) {
		return a.runCLIDraftSendAs(ctx, req, emit)
	}
	if api.IsCLIRunDraftLifecycle(req.Args) {
		return a.runCLIDraftLifecycle(ctx, req, emit)
	}
	runSubprocess := func(ctx context.Context) error {
		args := req.Args
		if req.GrantDecided {
			args = append([]string{args[0], "--" + addAccountGrantDecidedFlag + "=true"}, args[1:]...)
		}
		return run(ctx, args, a.cliChildEnv(req), req.Cwd, emitSubprocess)
	}
	if len(req.Args) > 0 && req.Args[0] == "repack-attachments" {
		if !repackAttachmentsParentArgsAllowed(req.Args[1:]) {
			return errors.New("repack-attachments accepts no command-specific arguments")
		}
		if a.attachmentMaintenance == nil {
			return errors.New("attachment maintenance is unavailable")
		}
		stats, err := a.attachmentMaintenance.repack(ctx, 0)
		if err != nil {
			return err
		}
		if emit != nil {
			var output bytes.Buffer
			writeRepackAttachmentsStats(&output, stats)
			if err := emit(api.CLIRunEvent{Type: cliStreamStdout, Data: output.String()}); err != nil {
				return err
			}
		}
		return nil
	}
	if !attachmentProducingCommand(req.Args) {
		if !attachmentRemovalCommand(req.Args) {
			return runSubprocess(ctx)
		}
		emitWarning := func(message string) error {
			if emit == nil {
				return nil
			}
			return emit(api.CLIRunEvent{Type: cliStreamStderr, Data: message})
		}
		return runAfterSuccessfulAttachmentRemoval(
			ctx, a.attachmentMaintenance, runSubprocess, emitWarning,
		)
	}
	return runAttachmentIngest(ctx, a.attachmentMaintenance, runSubprocess)
}

// Lease each media write so downloads can proceed while packing runs.
func matrixMediaMutation(maintenance *attachmentMaintenance) func(context.Context, func() error) error {
	if maintenance == nil {
		return nil
	}
	return func(ctx context.Context, write func() error) error {
		return runScheduledSource(ctx, maintenance, true, func(context.Context) error { return write() })
	}
}

func attachmentRemovalCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == removeAccountCommandName {
		return true
	}
	if args[0] == "gc" {
		return true
	}
	if args[0] != purgeExcludedMediaCommandName {
		return false
	}
	confirmed := false
	for _, arg := range args[1:] {
		switch arg {
		case "--dry-run", "--dry-run=true":
			return false
		case purgeExcludedMediaYesFlag, "-y", purgeExcludedMediaYesFlag + "=true", "--" + purgeExcludedMediaConfirmedFlag,
			"--" + purgeExcludedMediaConfirmedFlag + "=true":
			confirmed = true
		}
	}
	return confirmed
}

// repackAttachmentsParentArgsAllowed accepts only root logging flags that
// daemonCLIArgsFromCobra deliberately forwards after the command word. The
// parent performs repack itself rather than spawning a child, so those flags
// need no further interpretation here, but they must not be mistaken for
// command-specific arguments.
func repackAttachmentsParentArgsAllowed(args []string) bool {
	flags := clirun.NewFlagSet()
	return clirun.Parse(flags, args) == nil && flags.NArg() == 0
}

func (a *storeAPIAdapter) PlanCLIAddCalendar(
	ctx context.Context,
	req api.CLIAddCalendarPlanRequest,
) (api.CLIAddCalendarPlanResponse, error) {
	ctx = a.invocationContext(ctx)
	return planCLIAddCalendar(ctx, a.store, req)
}

func (a *storeAPIAdapter) PlanCLIEmbeddings(
	ctx context.Context,
	req api.CLIEmbeddingsPlanRequest,
) (api.CLIEmbeddingsPlanResponse, error) {
	ctx = a.invocationContext(ctx)
	return planCLIEmbeddings(ctx, req)
}

func (a *storeAPIAdapter) PlanCLIDeleteStaged(
	ctx context.Context,
	req api.CLIDeleteStagedPlanRequest,
) (api.CLIDeleteStagedPlanResponse, error) {
	ctx = a.invocationContext(ctx)
	return planCLIDeleteStaged(ctx, a.store, req)
}

func (a *storeAPIAdapter) deletionManager() (*deletion.Manager, error) {
	if a.config == nil {
		return nil, errors.New("configuration is unavailable")
	}
	mgr, err := deletion.NewManager(filepath.Join(a.config.Data.DataDir, "deletions"))
	if err != nil {
		return nil, fmt.Errorf("create deletion manager: %w", err)
	}
	return mgr, nil
}

func (a *storeAPIAdapter) SaveCLIDeletionManifest(ctx context.Context, manifest *deletion.Manifest) error {
	mgr, err := a.deletionManager()
	if err != nil {
		return err
	}
	if err := manifest.BindMailboxes(ctx, a.store); err != nil {
		return err
	}
	return mgr.SaveManifest(manifest)
}

func (a *storeAPIAdapter) ListDeletionManifests(_ context.Context, status deletion.Status) ([]*deletion.Manifest, error) {
	mgr, err := a.deletionManager()
	if err != nil {
		return nil, err
	}
	if status != "" {
		return mgr.ListByStatus(status)
	}
	var all []*deletion.Manifest
	for _, s := range deletion.PersistedStatuses() {
		manifests, err := mgr.ListByStatus(s)
		if err != nil {
			return nil, err
		}
		all = append(all, manifests...)
	}
	return all, nil
}

func (a *storeAPIAdapter) GetDeletionManifest(_ context.Context, id string) (*deletion.Manifest, deletion.Status, error) {
	mgr, err := a.deletionManager()
	if err != nil {
		return nil, "", err
	}
	return mgr.GetManifestWithStatus(id)
}

func (a *storeAPIAdapter) CancelDeletionManifest(_ context.Context, id string) error {
	mgr, err := a.deletionManager()
	if err != nil {
		return err
	}
	return mgr.CancelManifest(id)
}

func (a *storeAPIAdapter) PlanCLIDeduplicate(
	ctx context.Context,
	req api.CLIDeduplicatePlanRequest,
) (api.CLIDeduplicatePlanResponse, error) {
	ctx = a.invocationContext(ctx)
	return planCLIDeduplicate(ctx, a.store, req)
}

func (a *storeAPIAdapter) CountAllDeduped() (int64, int64, error) {
	return a.store.CountAllDeduped()
}

func (a *storeAPIAdapter) CountAllDedupedContext(ctx context.Context) (int64, int64, error) {
	return a.store.CountAllDedupedContext(ctx)
}

func (a *storeAPIAdapter) CountDedupedBatches(batchIDs []string) ([]store.DedupedBatchCount, int64, error) {
	return a.store.CountDedupedBatches(batchIDs)
}

func (a *storeAPIAdapter) CountDedupedBatchesContext(
	ctx context.Context,
	batchIDs []string,
) ([]store.DedupedBatchCount, int64, error) {
	return a.store.CountDedupedBatchesContext(ctx, batchIDs)
}

func (a *storeAPIAdapter) DeleteAllDeduped() (int64, int64, error) {
	return a.store.DeleteAllDeduped()
}

func (a *storeAPIAdapter) DeleteAllDedupedContext(ctx context.Context) (int64, int64, error) {
	return a.store.DeleteAllDedupedContext(ctx)
}

func (a *storeAPIAdapter) DeleteDedupedBatch(batchID string) (int64, error) {
	return a.store.DeleteDedupedBatch(batchID)
}

func (a *storeAPIAdapter) DeleteDedupedBatchContext(
	ctx context.Context,
	batchID string,
) (int64, error) {
	return a.store.DeleteDedupedBatchContext(ctx, batchID)
}

func (a *storeAPIAdapter) DeleteDedupedBatches(batchIDs []string) (int64, error) {
	return a.store.DeleteDedupedBatches(batchIDs)
}

func (a *storeAPIAdapter) DeleteDedupedBatchesContext(
	ctx context.Context,
	batchIDs []string,
) (int64, error) {
	return a.store.DeleteDedupedBatchesContext(ctx, batchIDs)
}

func (a *storeAPIAdapter) BackupDatabase(dst string) error {
	return a.store.BackupDatabase(dst)
}

func (a *storeAPIAdapter) BackupDatabaseContext(ctx context.Context, dst string) error {
	return a.store.BackupDatabaseContext(ctx, dst)
}

func (a *storeAPIAdapter) PlanCLIDeletionPurge(
	ctx context.Context,
	filter store.PurgeFilter,
) (store.PurgePlan, error) {
	return a.store.PlanPurgeContext(ctx, filter)
}

func (a *storeAPIAdapter) ExecuteCLIDeletionPurge(
	ctx context.Context,
	filter store.PurgeFilter,
	expectedTotal int64,
	expectedDigest string,
	noBackup bool,
) (api.CLIDeletionPurgeResult, error) {
	var result api.CLIDeletionPurgeResult
	emitWarning := func(message string) error {
		if trimmed := strings.TrimSpace(message); trimmed != "" && a.logger != nil {
			a.logger.Warn("attachment repack warning after local purge", "warning", trimmed)
		}
		return nil
	}
	err := runAfterSuccessfulAttachmentRemoval(ctx, a.attachmentMaintenance, func(ctx context.Context) error {
		if !noBackup {
			if a.config == nil {
				return errors.New("configuration is unavailable")
			}
			dbPath, err := a.config.DatabasePath()
			if err != nil {
				return fmt.Errorf("resolve database path for purge backup: %w", err)
			}
			backupPath := fmt.Sprintf(
				"%s.purge-backup-%s",
				dbPath,
				time.Now().UTC().Format("20060102-150405"),
			)
			if err := a.store.BackupDatabaseContext(ctx, backupPath); err != nil {
				return fmt.Errorf("backup database before purge: %w", err)
			}
			result.BackupPath = backupPath
		}

		deleted, err := a.store.ExecutePurgeContext(ctx, filter, expectedTotal, expectedDigest)
		if err != nil {
			return err
		}
		result.Deleted = deleted

		if err := a.store.VacuumContext(ctx); err != nil {
			return fmt.Errorf("deleted %d message(s), but SQLite compaction failed: %w", deleted, err)
		}

		if a.config != nil {
			removedBlobs, sweepErr := sweepUnreferencedLooseMedia(
				ctx, a.store, a.config.AttachmentsDir(), os.Remove,
			)
			result.RemovedLooseBlobs = removedBlobs
			if sweepErr != nil {
				result.LooseSweepError = sweepErr.Error()
			}
		}
		return nil
	}, emitWarning)
	if err != nil {
		return api.CLIDeletionPurgeResult{}, err
	}
	return result, nil
}

func (a *storeAPIAdapter) SourceMessageCountsContext(ctx context.Context) (map[int64]store.SourceMessageCounts, error) {
	return a.store.SourceMessageCountsContext(ctx)
}

func (a *storeAPIAdapter) ListSources(sourceType string) ([]*store.Source, error) {
	return a.store.ListSources(sourceType)
}

func (a *storeAPIAdapter) ListSourcesContext(
	ctx context.Context,
	sourceType string,
) ([]*store.Source, error) {
	return a.store.ListSourcesContext(ctx, sourceType)
}

func (a *storeAPIAdapter) GetSourcesByIdentifierOrDisplayName(query string) ([]*store.Source, error) {
	return a.store.GetSourcesByIdentifierOrDisplayName(query)
}

func (a *storeAPIAdapter) GetSourcesByIdentifierOrDisplayNameContext(
	ctx context.Context,
	query string,
) ([]*store.Source, error) {
	return a.store.GetSourcesByIdentifierOrDisplayNameContext(ctx, query)
}

func (a *storeAPIAdapter) GetSourcesByTypeAndAccount(
	sourceType, accountEmail string,
) ([]*store.Source, error) {
	return a.store.GetSourcesByTypeAndAccount(sourceType, accountEmail)
}

func (a *storeAPIAdapter) GetSourcesByTypeAndAccountContext(
	ctx context.Context,
	sourceType, accountEmail string,
) ([]*store.Source, error) {
	return a.store.GetSourcesByTypeAndAccountContext(ctx, sourceType, accountEmail)
}

func (a *storeAPIAdapter) GetCollectionByName(name string) (*store.CollectionWithSources, error) {
	return a.store.GetCollectionByName(name)
}

func (a *storeAPIAdapter) GetCollectionByNameContext(
	ctx context.Context,
	name string,
) (*store.CollectionWithSources, error) {
	return a.store.GetCollectionByNameContext(ctx, name)
}

func (a *storeAPIAdapter) GetCollectionSourceIDs(name string) ([]int64, error) {
	return a.store.GetCollectionSourceIDs(name)
}

func (a *storeAPIAdapter) GetCollectionSourceIDsContext(ctx context.Context, name string) ([]int64, error) {
	return a.store.GetCollectionSourceIDsContext(ctx, name)
}

func (a *storeAPIAdapter) ListCollections() ([]*store.CollectionWithSources, error) {
	return a.store.ListCollections()
}

func (a *storeAPIAdapter) ListCollectionsContext(
	ctx context.Context,
) ([]*store.CollectionWithSources, error) {
	return a.store.ListCollectionsContext(ctx)
}

func (a *storeAPIAdapter) CreateCollection(
	name, description string,
	sourceIDs []int64,
) (*store.Collection, error) {
	return a.store.CreateCollection(name, description, sourceIDs)
}

func (a *storeAPIAdapter) CreateCollectionContext(
	ctx context.Context,
	name, description string,
	sourceIDs []int64,
) (*store.Collection, error) {
	return a.store.CreateCollectionContext(ctx, name, description, sourceIDs)
}

func (a *storeAPIAdapter) AddSourcesToCollection(name string, sourceIDs []int64) error {
	return a.store.AddSourcesToCollection(name, sourceIDs)
}

func (a *storeAPIAdapter) AddSourcesToCollectionContext(
	ctx context.Context,
	name string,
	sourceIDs []int64,
) error {
	return a.store.AddSourcesToCollectionContext(ctx, name, sourceIDs)
}

func (a *storeAPIAdapter) RemoveSourcesFromCollection(name string, sourceIDs []int64) error {
	return a.store.RemoveSourcesFromCollection(name, sourceIDs)
}

func (a *storeAPIAdapter) RemoveSourcesFromCollectionContext(
	ctx context.Context,
	name string,
	sourceIDs []int64,
) error {
	return a.store.RemoveSourcesFromCollectionContext(ctx, name, sourceIDs)
}

func (a *storeAPIAdapter) RenameCollectionContext(ctx context.Context, name, newName string) error {
	return a.store.RenameCollectionContext(ctx, name, newName)
}

func (a *storeAPIAdapter) DeleteCollection(name string) error {
	return a.store.DeleteCollection(name)
}

func (a *storeAPIAdapter) DeleteCollectionContext(ctx context.Context, name string) error {
	return a.store.DeleteCollectionContext(ctx, name)
}

func (a *storeAPIAdapter) UpdateSourceDisplayName(sourceID int64, displayName string) error {
	return a.store.UpdateSourceDisplayName(sourceID, displayName)
}

func (a *storeAPIAdapter) UpdateSourceDisplayNameContext(
	ctx context.Context,
	sourceID int64,
	displayName string,
) error {
	return a.store.UpdateSourceDisplayNameContext(ctx, sourceID, displayName)
}

func (a *storeAPIAdapter) GetSourceByID(id int64) (*store.Source, error) {
	return a.store.GetSourceByID(id)
}

func (a *storeAPIAdapter) GetSourceByIDContext(ctx context.Context, id int64) (*store.Source, error) {
	return a.store.GetSourceByIDContext(ctx, id)
}

func (a *storeAPIAdapter) ListAccountIdentities(sourceID int64) ([]store.AccountIdentity, error) {
	return a.store.ListAccountIdentities(sourceID)
}

func (a *storeAPIAdapter) ListAccountIdentitiesContext(
	ctx context.Context,
	sourceID int64,
) ([]store.AccountIdentity, error) {
	return a.store.ListAccountIdentitiesContext(ctx, sourceID)
}

func (a *storeAPIAdapter) ListVirtualAccountsContext(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	return a.store.ListVirtualAccountsContext(ctx)
}

func (a *storeAPIAdapter) PendingAccountAttributionSourcesContext(ctx context.Context) ([]int64, error) {
	return a.store.PendingAccountAttributionSourcesContext(ctx)
}

func (a *storeAPIAdapter) ConversationPolicyRevision(ctx context.Context) (int64, error) {
	return a.store.ConversationPolicyRevision(ctx)
}

// AccountIdentityRevisionContext lets the API tell a catalog read from before
// an identity change from a current one.
func (a *storeAPIAdapter) AccountIdentityRevisionContext(ctx context.Context) (int64, error) {
	return a.store.AccountIdentityRevisionContext(ctx)
}

// AccountCatalogRevisionContext reports attribution rewrites, including ones
// committed outside the daemon's repair queue.
func (a *storeAPIAdapter) AccountCatalogRevisionContext(ctx context.Context) (int64, error) {
	return a.store.AccountCatalogRevisionContext(ctx)
}

// The API serves the account catalog only from a store that also reports
// the identity and catalog revisions, so the adapter must keep all three.
var _ interface {
	ListVirtualAccountsContext(ctx context.Context) (map[int64][]store.VirtualAccount, error)
	AccountIdentityRevisionContext(ctx context.Context) (int64, error)
	AccountCatalogRevisionContext(ctx context.Context) (int64, error)
} = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) ResolveAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	identifier string,
) (store.ResolvedAccountIdentity, error) {
	return a.store.ResolveAccountIdentityContext(ctx, sourceID, identifier)
}

func (a *storeAPIAdapter) MatchMessageIdentitiesContext(
	ctx context.Context,
	messageIDs []int64,
) (map[int64]store.MessageIdentityMatch, error) {
	return a.store.MatchMessageIdentitiesContext(ctx, messageIDs)
}

func (a *storeAPIAdapter) AddAccountIdentity(sourceID int64, address, signal string) error {
	return a.store.AddAccountIdentity(sourceID, address, signal)
}

func (a *storeAPIAdapter) AddAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	address, signal string,
) error {
	return a.store.AddAccountIdentityContext(ctx, sourceID, address, signal)
}

func (a *storeAPIAdapter) RemoveAccountIdentity(sourceID int64, address string) (int64, error) {
	return a.store.RemoveAccountIdentity(sourceID, address)
}

func (a *storeAPIAdapter) RemoveAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	address string,
) (int64, error) {
	return a.store.RemoveAccountIdentityContext(ctx, sourceID, address)
}

func (a *storeAPIAdapter) CountIdentityDiscoveryMessagesContext(
	ctx context.Context,
	sourceID int64,
) (int64, error) {
	return a.store.CountIdentityDiscoveryMessagesContext(ctx, sourceID)
}

func (a *storeAPIAdapter) ScanIdentityDiscoveryPageContext(
	ctx context.Context,
	sourceID, afterID int64,
	limit int,
) (store.IdentityDiscoveryPage, error) {
	return a.store.ScanIdentityDiscoveryPageContext(ctx, sourceID, afterID, limit)
}

func (a *storeAPIAdapter) ScanIdentityObservationsForSourceMessageIDsContext(
	ctx context.Context,
	sourceID int64,
	sourceMessageIDs []string,
) ([]store.IdentityObservation, error) {
	return a.store.ScanIdentityObservationsForSourceMessageIDsContext(ctx, sourceID, sourceMessageIDs)
}

func (a *storeAPIAdapter) AddAccountIdentitiesBatchContext(
	ctx context.Context,
	sourceID int64,
	candidates []store.IdentityConfirmation,
) ([]store.IdentityConfirmationOutcome, error) {
	return a.store.AddAccountIdentitiesBatchContext(ctx, sourceID, candidates)
}

func (a *storeAPIAdapter) MergeConfirmedAccountIdentitySignalsContext(
	ctx context.Context,
	sourceID int64,
	candidates []store.IdentityConfirmation,
) ([]store.IdentityConfirmationOutcome, error) {
	return a.store.MergeConfirmedAccountIdentitySignalsContext(ctx, sourceID, candidates)
}

func (a *storeAPIAdapter) LinkParticipants(participantA, participantB int64) (int64, error) {
	return a.store.LinkParticipants(participantA, participantB)
}

func (a *storeAPIAdapter) UnlinkParticipants(participantA, participantB int64) (int64, error) {
	return a.store.UnlinkParticipants(participantA, participantB)
}

func (a *storeAPIAdapter) IdentityRevision() (int64, error) {
	return a.store.IdentityRevision()
}

func (a *storeAPIAdapter) ListIdentityMatchCandidatesContext(
	ctx context.Context, states []store.IdentityMatchState, limit, offset int,
) ([]store.IdentityMatchCandidate, error) {
	return a.store.ListIdentityMatchCandidatesContext(ctx, states, limit, offset)
}

func (a *storeAPIAdapter) ListIdentityMatchReviewsContext(
	ctx context.Context, states []store.IdentityMatchState, limit, offset int,
) ([]store.IdentityMatchCandidate, error) {
	return a.store.ListIdentityMatchReviewsContext(ctx, states, limit, offset)
}

func (a *storeAPIAdapter) GetIdentityMatchReviewContext(
	ctx context.Context, candidateID int64,
) (*store.IdentityMatchCandidate, error) {
	return a.store.GetIdentityMatchReviewContext(ctx, candidateID)
}

func (a *storeAPIAdapter) DecideIdentityMatchReviewedContext(
	ctx context.Context, candidateID int64, token string,
	decision store.IdentityMatchState, notes *string,
) (*store.IdentityMatchCandidate, int64, error) {
	return a.store.DecideIdentityMatchReviewedContext(ctx, candidateID, token, decision, notes)
}

func (a *storeAPIAdapter) GetIdentityMatchCandidateContext(
	ctx context.Context, candidateID int64,
) (*store.IdentityMatchCandidate, error) {
	return a.store.GetIdentityMatchCandidateContext(ctx, candidateID)
}

func (a *storeAPIAdapter) CreatePersonFromParticipantWithDisplayNameContext(
	ctx context.Context, participantID int64, displayName *string,
) (*store.Person, bool, error) {
	return a.store.CreatePersonFromParticipantWithDisplayNameContext(ctx, participantID, displayName)
}

func (a *storeAPIAdapter) GetPersonContext(ctx context.Context, id int64) (*store.Person, error) {
	return a.store.GetPersonContext(ctx, id)
}

func (a *storeAPIAdapter) GetPersonByUIDContext(ctx context.Context, uid string) (*store.Person, error) {
	return a.store.GetPersonByUIDContext(ctx, uid)
}

func (a *storeAPIAdapter) EnsurePersonInferenceProfile(ctx context.Context, profile peoplesweep.ProviderProfile) (bool, error) {
	return a.store.EnsurePersonInferenceProfile(ctx, profile)
}

func (a *storeAPIAdapter) RecordPersonInferenceCheck(ctx context.Context, check store.PersonInferenceCheck) error {
	return a.store.RecordPersonInferenceCheck(ctx, check)
}

func (a *storeAPIAdapter) HasSuccessfulPersonInferenceCheck(ctx context.Context, fingerprint string) (bool, error) {
	return a.store.HasSuccessfulPersonInferenceCheck(ctx, fingerprint)
}

func (a *storeAPIAdapter) ListPersonInferenceProfiles(ctx context.Context) ([]peoplesweep.ProviderProfile, error) {
	return a.store.ListPersonInferenceProfiles(ctx)
}

func (a *storeAPIAdapter) InvalidatePersonInferenceCheck(ctx context.Context, fingerprint string) (bool, error) {
	return a.store.InvalidatePersonInferenceCheck(ctx, fingerprint)
}

func (a *storeAPIAdapter) GrantPersonInferenceConsent(ctx context.Context, fingerprint, actor string) (*store.ProviderConsent, bool, error) {
	return a.store.GrantPersonInferenceConsent(ctx, fingerprint, actor)
}

func (a *storeAPIAdapter) HasActivePersonInferenceConsent(ctx context.Context, fingerprint string) (bool, error) {
	return a.store.HasActivePersonInferenceConsent(ctx, fingerprint)
}

func (a *storeAPIAdapter) RevokePersonInferenceConsent(ctx context.Context, fingerprint, actor string) (bool, error) {
	return a.store.RevokePersonInferenceConsent(ctx, fingerprint, actor)
}

func (a *storeAPIAdapter) GetPersonTrackingContext(
	ctx context.Context, id int64,
) (*store.PersonTracking, error) {
	return a.store.GetPersonTrackingContext(ctx, id)
}

func (a *storeAPIAdapter) SetPersonTrackingContext(
	ctx context.Context, id int64, tracked bool,
) (*store.PersonTracking, error) {
	return a.store.SetPersonTrackingContext(ctx, id, tracked)
}

func (a *storeAPIAdapter) PreviewPersonTiersContext(
	ctx context.Context, options store.PersonTierOptions,
) (*store.PersonTierPreview, error) {
	return a.store.PreviewPersonTiersContext(ctx, options)
}

func (a *storeAPIAdapter) ExplainPersonTierContext(
	ctx context.Context, personID int64, options store.PersonTierOptions,
) (*store.PersonTierExplanation, error) {
	return a.store.ExplainPersonTierContext(ctx, personID, options)
}

func (a *storeAPIAdapter) GetPersonBriefContext(
	ctx context.Context, personID int64, version int,
) (*store.PersonBrief, error) {
	return a.store.GetPersonBriefContext(ctx, personID, version)
}

func (a *storeAPIAdapter) ListPersonBriefVersionsContext(
	ctx context.Context, personID int64, beforeVersion, limit int,
) ([]store.PersonBrief, error) {
	return a.store.ListPersonBriefVersionsContext(ctx, personID, beforeVersion, limit)
}

func (a *storeAPIAdapter) HasOlderPersonBriefVersionContext(ctx context.Context, personID int64, beforeVersion int) (bool, error) {
	return a.store.HasOlderPersonBriefVersionContext(ctx, personID, beforeVersion)
}

func (a *storeAPIAdapter) ListPersonBriefEvidenceContext(
	ctx context.Context, briefID int64,
) ([]store.PersonBriefEvidencePointer, error) {
	return a.store.ListPersonBriefEvidenceContext(ctx, briefID)
}

func (a *storeAPIAdapter) RejectPersonBriefContext(
	ctx context.Context, personID int64, version int, reason string, at time.Time,
) (*store.PersonBrief, error) {
	return a.store.RejectPersonBriefContext(ctx, personID, version, reason, at)
}

func (a *storeAPIAdapter) GetPersonBriefEnrollmentContext(
	ctx context.Context, personID int64,
) (*store.PersonBriefEnrollment, error) {
	return a.store.GetPersonBriefEnrollmentContext(ctx, personID)
}

func (a *storeAPIAdapter) SetPersonBriefEnrollmentContext(
	ctx context.Context, personID int64, enabled bool, actor string, track bool,
) (*store.PersonBriefEnrollment, error) {
	return a.store.SetPersonBriefEnrollmentContext(ctx, personID, enabled, actor, track)
}

func (a *storeAPIAdapter) ResolveEnabledEnrichmentProfiles(ctx context.Context, providers []personenrichment.ProviderConfig, catalog personfacts.Catalog, updated *personenrichment.ProviderConfig) (map[string]personenrichment.ProviderProfile, error) {
	return a.store.ResolveEnabledEnrichmentProfiles(ctx, providers, catalog, updated)
}

func (a *storeAPIAdapter) BuildPersonFactCatalogContext(
	ctx context.Context, includeSensitive bool,
) (personfacts.Catalog, error) {
	return a.store.BuildPersonFactCatalogContext(ctx, includeSensitive)
}

func (a *storeAPIAdapter) ListPersonFactEvidenceContext(
	ctx context.Context, personID int64, filter personfacts.EvidenceFilter,
) ([]personfacts.Evidence, error) {
	return a.store.ListPersonFactEvidenceContext(ctx, personID, filter)
}

func (a *storeAPIAdapter) ListPersonFactEvidenceStatusEventsContext(
	ctx context.Context, personID int64, filter personfacts.EvidenceStatusFilter,
) ([]personfacts.EvidenceStatusEvent, error) {
	return a.store.ListPersonFactEvidenceStatusEventsContext(ctx, personID, filter)
}

func (a *storeAPIAdapter) ListPersonFactClaimsContext(
	ctx context.Context, personID int64, filter personfacts.ClaimFilter,
) ([]personfacts.Claim, error) {
	return a.store.ListPersonFactClaimsContext(ctx, personID, filter)
}

func (a *storeAPIAdapter) ListPersonFactDecisionsContext(
	ctx context.Context, personID int64, filter personfacts.DecisionFilter,
) ([]personfacts.Decision, error) {
	return a.store.ListPersonFactDecisionsContext(ctx, personID, filter)
}

func (a *storeAPIAdapter) PersonFactSummaryContext(ctx context.Context, personID int64) (personfacts.FactSummary, error) {
	return a.store.PersonFactSummaryContext(ctx, personID)
}

func (a *storeAPIAdapter) ListPersonFactPinsContext(
	ctx context.Context, personID int64,
) ([]personfacts.PinState, error) {
	return a.store.ListPersonFactPinsContext(ctx, personID)
}

func (a *storeAPIAdapter) SetPersonFactPinContext(
	ctx context.Context, personID int64, target personfacts.TargetRef,
	pinned bool, actor string,
) (*personfacts.PinWrite, error) {
	return a.store.SetPersonFactPinContext(ctx, personID, target, pinned, actor)
}

func (a *storeAPIAdapter) ListPersonsContext(ctx context.Context) ([]store.Person, error) {
	return a.store.ListPersonsContext(ctx)
}

func (a *storeAPIAdapter) DirectoryPeoplePageContext(
	ctx context.Context, query store.DirectoryPeopleQuery,
) (*store.DirectoryPeoplePage, error) {
	return a.store.DirectoryPeoplePageContext(ctx, query)
}

func (a *storeAPIAdapter) GetPersonNetworkContext(
	ctx context.Context, personID int64, opts store.PersonNetworkOptions,
) (store.PersonNetwork, error) {
	return a.store.GetPersonNetworkContext(ctx, personID, opts)
}

func (a *storeAPIAdapter) UpdatePersonDisplayNameContext(
	ctx context.Context, id, expectedRevision int64, displayName *string,
) (*store.Person, error) {
	return a.store.UpdatePersonDisplayNameContext(ctx, id, expectedRevision, displayName)
}

func (a *storeAPIAdapter) DeletePersonContext(ctx context.Context, id, expectedRevision int64) error {
	if !a.personEnrichmentConfig.Enabled {
		var hasHistory bool
		if err := a.store.DB().QueryRowContext(ctx, a.store.Rebind(`SELECT EXISTS (
			SELECT 1 FROM person_enrichment_attempts WHERE person_id = ?)`), id).Scan(&hasHistory); err != nil {
			return fmt.Errorf("check person enrichment history for deletion: %w", err)
		}
		if !hasHistory {
			return a.store.DeletePersonContext(ctx, id, expectedRevision)
		}
	}
	lookup := a.lookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	key, ok := lookup(a.personEnrichmentConfig.SuppressionKeyEnv)
	if !ok || key == "" {
		return fmt.Errorf("person enrichment suppression key environment %q is not set",
			a.personEnrichmentConfig.SuppressionKeyEnv)
	}
	keyBytes := []byte(key)
	hasher, err := personenrichment.NewSuppressionHasher(keyBytes)
	clear(keyBytes)
	if err != nil {
		return fmt.Errorf("load person enrichment suppression key for deletion: %w", err)
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return fmt.Errorf("load person enrichment suppression key ID for deletion: %w", err)
	}
	keyIDs, err := a.store.ListPersonEnrichmentSuppressionKeyIDsContext(ctx)
	if err != nil {
		return fmt.Errorf("load person enrichment suppression key state for deletion: %w", err)
	}
	for _, keyID := range keyIDs {
		if keyID != configuredKeyID {
			return personenrichment.ErrSuppressionKeyMismatch
		}
	}
	current, _, err := a.personEnrichmentDeletionDigests(ctx, id, hasher)
	if err != nil {
		return err
	}
	return a.store.DeletePersonWithEnrichmentSuppressionsContext(ctx,
		store.DeletePersonEnrichmentInput{
			PersonID: id, ExpectedRevision: expectedRevision, Actor: "api",
			Reason: store.PersonEnrichmentSuppressionDeletion, ConfiguredKeyID: configuredKeyID,
			CurrentIdentifiers: current,
		})
}

func (a *storeAPIAdapter) personEnrichmentDeletionDigests(
	ctx context.Context,
	personID int64,
	hasher *personenrichment.SuppressionHasher,
) ([]store.PersonEnrichmentSuppressionInput, int64, error) {
	person, err := a.store.GetPersonContext(ctx, personID)
	if err != nil {
		return nil, 0, err
	}
	input, err := a.store.LoadRequestInput(ctx, personenrichment.WorkLease{PersonID: person.ID})
	if err != nil {
		return nil, 0, fmt.Errorf("load current person enrichment identifiers for deletion: %w", err)
	}
	defer func() {
		clearPersonEnrichmentCandidates(input.Names)
		clearPersonEnrichmentCandidates(input.CurrentCompanies)
		clearPersonEnrichmentCandidates(input.Emails)
		clearPersonEnrichmentCandidates(input.Phones)
		clearPersonEnrichmentCandidates(input.PublicProfileURLs)
	}()
	rows, err := a.store.DB().QueryContext(ctx, `
		SELECT provider_namespace FROM person_enrichment_profiles
		GROUP BY provider_namespace ORDER BY provider_namespace`)
	if err != nil {
		return nil, 0, fmt.Errorf("list persisted person enrichment namespaces for deletion: %w", err)
	}
	defer func() { _ = rows.Close() }()
	namespaces := make([]string, 0)
	for rows.Next() {
		var namespace string
		if err := rows.Scan(&namespace); err != nil {
			_ = rows.Close()
			return nil, 0, fmt.Errorf("read persisted person enrichment namespace for deletion: %w", err)
		}
		namespaces = append(namespaces, namespace)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("close persisted person enrichment namespaces for deletion: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate persisted person enrichment namespaces for deletion: %w", err)
	}

	digests := make([]store.PersonEnrichmentSuppressionInput, 0)
	seen := make(map[string]struct{})
	appendDigest := func(namespace string, class personenrichment.SuppressionIdentifierClass, values ...string) error {
		normalized, normalizeErr := personenrichment.NormalizeSuppressionIdentifier(class, values)
		for i := range values {
			values[i] = ""
		}
		if normalizeErr != nil {
			return normalizeErr
		}
		digest := hasher.Digest(namespace, normalized.Class, normalized.NormalizationVersion, normalized.Value)
		normalized.Value = ""
		key := digest.ProviderNamespace + "\x00" + string(digest.IdentifierClass) + "\x00" +
			digest.NormalizationVersion + "\x00" + digest.KeyID + "\x00" + string(digest.Digest)
		if _, exists := seen[key]; exists {
			return nil
		}
		seen[key] = struct{}{}
		digests = append(digests, store.PersonEnrichmentSuppressionInput{
			ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
			NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID,
			Digest: digest.Digest,
		})
		return nil
	}
	for _, namespace := range namespaces {
		for i := range input.Emails {
			if err := appendDigest(namespace, personenrichment.SuppressionEmail, input.Emails[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current email for deletion: %w", err)
			}
		}
		for i := range input.Phones {
			if err := appendDigest(namespace, personenrichment.SuppressionPhone, input.Phones[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current phone for deletion: %w", err)
			}
		}
		for i := range input.PublicProfileURLs {
			if err := appendDigest(namespace, personenrichment.SuppressionPublicProfileURL,
				input.PublicProfileURLs[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current public profile URL for deletion: %w", err)
			}
		}
		for i := range input.Names {
			for j := range input.CurrentCompanies {
				if err := appendDigest(namespace, personenrichment.SuppressionNameCompany,
					input.Names[i].Value, input.CurrentCompanies[j].Value); err != nil {
					return nil, 0, fmt.Errorf("normalize current name-company identity for deletion: %w", err)
				}
			}
		}
		for _, uid := range input.PersonUIDs {
			if err := appendDigest(namespace, personenrichment.SuppressionProviderPersonID,
				personenrichment.LocalPersonIdentifier(uid)); err != nil {
				return nil, 0, fmt.Errorf("normalize person ID for deletion: %w", err)
			}
		}
		providerIDs, loadErr := a.store.LoadProviderPersonIDs(ctx, personID, namespace)
		if loadErr != nil {
			return nil, 0, loadErr
		}
		for i := range providerIDs {
			if err := appendDigest(namespace, personenrichment.SuppressionProviderPersonID, providerIDs[i]); err != nil {
				clearPersonEnrichmentStrings(providerIDs)
				return nil, 0, fmt.Errorf("normalize stored provider identity for deletion: %w", err)
			}
		}
		clearPersonEnrichmentStrings(providerIDs)
	}
	return digests, person.Revision, nil
}

func clearPersonEnrichmentCandidates(values []personenrichment.IdentityCandidate) {
	for i := range values {
		values[i].Value = ""
	}
}

func clearPersonEnrichmentStrings(values []string) {
	for i := range values {
		values[i] = ""
	}
}

func (a *storeAPIAdapter) PersonForParticipantsContext(
	ctx context.Context, participantIDs []int64,
) (*store.Person, error) {
	return a.store.PersonForParticipantsContext(ctx, participantIDs)
}

func (a *storeAPIAdapter) MergePersonsContext(
	ctx context.Context, request store.PersonMergeRequest,
) (*store.PersonMergeResult, error) {
	return a.store.MergePersonsContext(ctx, request)
}

func (a *storeAPIAdapter) SplitPersonMergeContext(
	ctx context.Context, request store.PersonSplitRequest,
) (*store.PersonSplitResult, error) {
	return a.store.SplitPersonMergeContext(ctx, request)
}

func (a *storeAPIAdapter) ListPersonMergesPageContext(
	ctx context.Context, personID int64, limit, offset int,
) ([]store.PersonMergeSummary, error) {
	return a.store.ListPersonMergesPageContext(ctx, personID, limit, offset)
}

func (a *storeAPIAdapter) GetPersonMergeContext(
	ctx context.Context, mergeID int64,
) (*store.PersonMergeDetail, error) {
	return a.store.GetPersonMergeContext(ctx, mergeID)
}

func (a *storeAPIAdapter) GetPersonMergeSnapshotContext(
	ctx context.Context, mergeID int64,
) (*store.PersonMergeSnapshotResponse, error) {
	return a.store.GetPersonMergeSnapshotContext(ctx, mergeID)
}

func (a *storeAPIAdapter) DecidePersonMergeCandidateContext(
	ctx context.Context, request store.PersonMergeCandidateDecisionRequest,
) (*store.PersonMergeCandidateDecisionResult, error) {
	return a.store.DecidePersonMergeCandidateContext(ctx, request)
}

func (a *storeAPIAdapter) CompletePersonProfilesContext(
	ctx context.Context, request store.PersonCompletionQuery,
) ([]store.PersonCompletion, error) {
	return a.store.CompletePersonProfilesContext(ctx, request)
}

func (a *storeAPIAdapter) GetPersonProfileContext(
	ctx context.Context, personID int64,
) (*store.PersonProfile, error) {
	return a.store.GetPersonProfileContext(ctx, personID)
}

func (a *storeAPIAdapter) ApplyPersonProfilePatchContext(
	ctx context.Context,
	personID, expectedRevision int64,
	patch store.PersonProfilePatch,
) (*store.PersonProfile, error) {
	return a.store.ApplyPersonProfilePatchContext(ctx, personID, expectedRevision, patch)
}

func (a *storeAPIAdapter) GetPersonProfileHistoryContext(
	ctx context.Context, personID int64,
) (*store.PersonProfileHistory, error) {
	return a.store.GetPersonProfileHistoryContext(ctx, personID)
}

func (a *storeAPIAdapter) ReadPersonMediaDataContext(
	ctx context.Context, personID, mediaID int64,
) ([]byte, string, error) {
	return a.store.ReadPersonMediaDataContext(ctx, personID, mediaID)
}

func (a *storeAPIAdapter) ListCommunicationServicesContext(
	ctx context.Context, includeInactive bool,
) ([]store.CommunicationService, error) {
	return a.store.ListCommunicationServicesContext(ctx, includeInactive)
}

func (a *storeAPIAdapter) EnsureCommunicationServiceContext(
	ctx context.Context, input store.CommunicationServiceInput,
) (*store.CommunicationService, bool, error) {
	return a.store.EnsureCommunicationServiceContext(ctx, input)
}

func (a *storeAPIAdapter) ListAttributeDefinitionsContext(
	ctx context.Context, filter store.AttributeDefinitionFilter,
) ([]store.AttributeDefinition, error) {
	return a.store.ListAttributeDefinitionsContext(ctx, filter)
}

func (a *storeAPIAdapter) GetAttributeDefinitionContext(
	ctx context.Context, id int64,
) (*store.AttributeDefinition, error) {
	return a.store.GetAttributeDefinitionContext(ctx, id)
}

func (a *storeAPIAdapter) GetAttributeDefinitionBySlugContext(
	ctx context.Context, objectType store.AttributeObjectType, slug string,
) (*store.AttributeDefinition, error) {
	return a.store.GetAttributeDefinitionBySlugContext(ctx, objectType, slug)
}

func (a *storeAPIAdapter) CreateAttributeDefinitionContext(
	ctx context.Context, input store.AttributeDefinitionInput,
) (*store.AttributeDefinition, error) {
	return a.store.CreateAttributeDefinitionContext(ctx, input)
}

func (a *storeAPIAdapter) UpdateAttributeDefinitionContext(
	ctx context.Context, id, expectedRevision int64, update store.AttributeDefinitionUpdate,
) (*store.AttributeDefinition, error) {
	return a.store.UpdateAttributeDefinitionContext(ctx, id, expectedRevision, update)
}

func (a *storeAPIAdapter) DeleteAttributeDefinitionContext(
	ctx context.Context, id, expectedRevision int64,
) error {
	return a.store.DeleteAttributeDefinitionContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) ListPersonAttributeValuesContext(
	ctx context.Context, personID int64, query store.PersonAttributeQuery,
) ([]store.PersonAttributeValue, error) {
	return a.store.ListPersonAttributeValuesContext(ctx, personID, query)
}

func (a *storeAPIAdapter) SetPersonAttributeValueContext(
	ctx context.Context, input store.PersonAttributeValueInput,
) (*store.PersonAttributeWrite, error) {
	return a.store.SetPersonAttributeValueContext(ctx, input)
}

func (a *storeAPIAdapter) AppendPersonNoteContext(
	ctx context.Context, input store.PersonNoteAppendInput,
) (*store.PersonAttributeWrite, error) {
	return a.store.AppendPersonNoteContext(ctx, input)
}

func (a *storeAPIAdapter) SupersedePersonAttributeValueContext(
	ctx context.Context, input store.PersonAttributeSupersedeInput,
) (*store.PersonAttributeWrite, error) {
	return a.store.SupersedePersonAttributeValueContext(ctx, input)
}

func (a *storeAPIAdapter) ListRelationshipTypesContext(
	ctx context.Context,
) ([]store.RelationshipType, error) {
	return a.store.ListRelationshipTypesContext(ctx)
}

func (a *storeAPIAdapter) GetRelationshipTypeContext(
	ctx context.Context, id int64,
) (*store.RelationshipType, error) {
	return a.store.GetRelationshipTypeContext(ctx, id)
}

func (a *storeAPIAdapter) CreateRelationshipTypeContext(
	ctx context.Context, input store.RelationshipTypeInput,
) (*store.RelationshipType, error) {
	return a.store.CreateRelationshipTypeContext(ctx, input)
}

func (a *storeAPIAdapter) UpdateRelationshipTypeContext(
	ctx context.Context, id, expectedRevision int64, update store.RelationshipTypeUpdate,
) (*store.RelationshipType, error) {
	return a.store.UpdateRelationshipTypeContext(ctx, id, expectedRevision, update)
}

func (a *storeAPIAdapter) DeleteRelationshipTypeContext(
	ctx context.Context, id, expectedRevision int64,
) error {
	return a.store.DeleteRelationshipTypeContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) AddPersonRelationshipContext(
	ctx context.Context, input store.PersonRelationshipInput,
) (*store.PersonRelationship, error) {
	return a.store.AddPersonRelationshipContext(ctx, input)
}

func (a *storeAPIAdapter) GetPersonRelationshipContext(
	ctx context.Context, id int64,
) (*store.PersonRelationship, error) {
	return a.store.GetPersonRelationshipContext(ctx, id)
}

func (a *storeAPIAdapter) PatchPersonRelationshipContext(
	ctx context.Context, id, expectedRevision int64, patch store.PersonRelationshipPatch, actor string,
) (*store.PersonRelationship, error) {
	return a.store.PatchPersonRelationshipContext(ctx, id, expectedRevision, patch, actor)
}

func (a *storeAPIAdapter) DeletePersonRelationshipContext(
	ctx context.Context, id, expectedRevision int64,
) error {
	return a.store.DeletePersonRelationshipContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) ListPersonRelationshipsContext(
	ctx context.Context, personID int64, opts store.PersonRelationshipListOptions,
) ([]store.PersonRelationshipView, error) {
	return a.store.ListPersonRelationshipsContext(ctx, personID, opts)
}

func (a *storeAPIAdapter) ListRelationshipReviewsContext(
	ctx context.Context, opts store.RelationshipReviewListOptions,
) ([]store.RelationshipReview, error) {
	return a.store.ListRelationshipReviewsContext(ctx, opts)
}

func (a *storeAPIAdapter) CreateOrganizationContext(
	ctx context.Context, input store.OrganizationInput,
) (*store.Organization, error) {
	return a.store.CreateOrganizationContext(ctx, input)
}

func (a *storeAPIAdapter) GetOrganizationContext(
	ctx context.Context, id int64,
) (*store.Organization, error) {
	return a.store.GetOrganizationContext(ctx, id)
}

func (a *storeAPIAdapter) ListOrganizationsContext(
	ctx context.Context, filter store.OrganizationFilter,
) ([]store.Organization, error) {
	return a.store.ListOrganizationsContext(ctx, filter)
}

func (a *storeAPIAdapter) CountOrganizationsContext(
	ctx context.Context, filter store.OrganizationFilter,
) (int64, error) {
	return a.store.CountOrganizationsContext(ctx, filter)
}

func (a *storeAPIAdapter) ReplaceOrganizationContext(
	ctx context.Context, id, expectedRevision int64, input store.OrganizationInput, retired bool,
) (*store.Organization, error) {
	return a.store.ReplaceOrganizationContext(ctx, id, expectedRevision, input, retired)
}

func (a *storeAPIAdapter) DeleteOrganizationContext(
	ctx context.Context, id, expectedRevision int64,
) error {
	return a.store.DeleteOrganizationContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) MergeOrganizationsContext(
	ctx context.Context, survivorID, survivorRevision, losingID, losingRevision int64,
) (*store.Organization, error) {
	return a.store.MergeOrganizationsContext(
		ctx, survivorID, survivorRevision, losingID, losingRevision,
	)
}

func (a *storeAPIAdapter) GetOrganizationProfileContext(
	ctx context.Context, id int64, includeSuperseded bool,
) (*store.OrganizationProfile, error) {
	return a.store.GetOrganizationProfileContext(ctx, id, includeSuperseded)
}

func (a *storeAPIAdapter) ReplaceOrganizationProfileContext(
	ctx context.Context, id, expectedRevision int64, input store.OrganizationProfileInput,
) (*store.OrganizationProfile, error) {
	return a.store.ReplaceOrganizationProfileContext(ctx, id, expectedRevision, input)
}

func (a *storeAPIAdapter) ListOrganizationAttributeValuesContext(
	ctx context.Context, organizationID int64, query store.OrganizationAttributeQuery,
) ([]store.OrganizationAttributeValue, error) {
	return a.store.ListOrganizationAttributeValuesContext(ctx, organizationID, query)
}

func (a *storeAPIAdapter) SetOrganizationAttributeValueContext(
	ctx context.Context, input store.OrganizationAttributeValueInput,
) (*store.OrganizationAttributeWrite, error) {
	return a.store.SetOrganizationAttributeValueContext(ctx, input)
}

func (a *storeAPIAdapter) SupersedeOrganizationAttributeValueContext(
	ctx context.Context, input store.OrganizationAttributeSupersedeInput,
) (*store.OrganizationAttributeWrite, error) {
	return a.store.SupersedeOrganizationAttributeValueContext(ctx, input)
}

func (a *storeAPIAdapter) ReadOrganizationMediaDataContext(
	ctx context.Context, organizationID, mediaID int64,
) ([]byte, string, error) {
	return a.store.ReadOrganizationMediaDataContext(ctx, organizationID, mediaID)
}

func (a *storeAPIAdapter) AddEmploymentContext(
	ctx context.Context, input store.EmploymentInput,
) (*store.Employment, error) {
	return a.store.AddEmploymentContext(ctx, input)
}

func (a *storeAPIAdapter) GetEmploymentContext(
	ctx context.Context, id int64,
) (*store.Employment, error) {
	return a.store.GetEmploymentContext(ctx, id)
}

func (a *storeAPIAdapter) UpdateEmploymentContext(
	ctx context.Context, id, expectedRevision int64, input store.EmploymentInput,
) (*store.Employment, error) {
	return a.store.UpdateEmploymentContext(ctx, id, expectedRevision, input)
}

func (a *storeAPIAdapter) EndEmploymentContext(
	ctx context.Context, id, expectedRevision int64, endDate store.PartialDate,
) (*store.Employment, error) {
	return a.store.EndEmploymentContext(ctx, id, expectedRevision, endDate)
}

func (a *storeAPIAdapter) SetPrimaryEmploymentContext(
	ctx context.Context, id, expectedRevision int64,
) (*store.Employment, error) {
	return a.store.SetPrimaryEmploymentContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) DeleteEmploymentContext(
	ctx context.Context, id, expectedRevision int64,
) error {
	return a.store.DeleteEmploymentContext(ctx, id, expectedRevision)
}

func (a *storeAPIAdapter) ListEmploymentsContext(
	ctx context.Context, filter store.EmploymentFilter,
) ([]store.Employment, error) {
	return a.store.ListEmploymentsContext(ctx, filter)
}

func (a *storeAPIAdapter) PrimaryCurrentEmploymentContext(
	ctx context.Context, personID int64,
) (store.EmploymentProjection, bool, error) {
	return a.store.PrimaryCurrentEmploymentContext(ctx, personID)
}

func (a *storeAPIAdapter) ClusterMembers(id int64) ([]int64, error) {
	return a.store.ClusterMembers(id)
}

func (a *storeAPIAdapter) ClusterEdges(id int64) ([]store.LinkEdge, error) {
	return a.store.ClusterEdges(id)
}

func (a *storeAPIAdapter) GetFullParticipantIdentityContext(
	ctx context.Context, participantIDs []int64,
) (*store.ParticipantIdentityContext, error) {
	return a.store.GetFullParticipantIdentityContext(ctx, participantIDs)
}

// RefreshIdentityDatasets rebuilds identity-derived Parquet in a short-lived,
// resource-bounded child. The child owns the cache lock and its DuckDB
// allocator exits with the process; the long-lived daemon does neither.
func (a *storeAPIAdapter) RefreshIdentityDatasets(ctx context.Context) (int64, error) {
	ctx = a.invocationContext(ctx)
	if a.store.IsPostgreSQL() {
		return 0, api.ErrIdentityCacheUnsupported
	}
	if err := runDerivedCacheSubprocess(ctx, a.analyticsDir); err != nil {
		if ctx.Err() == nil {
			a.QueueCardDAVIdentityCacheRefresh(ctx)
		}
		return 0, err
	}
	state, err := cachepub.ReadCacheSyncState(a.analyticsDir)
	if err != nil {
		if ctx.Err() == nil {
			a.QueueCardDAVIdentityCacheRefresh(ctx)
		}
		return 0, fmt.Errorf("read refreshed cache revision: %w", err)
	}
	if a.activateAnalyticsCache != nil {
		if err := a.activateAnalyticsCache(ctx); err != nil {
			return 0, err
		}
	}
	return state.IdentityRevision, nil
}

func (a *storeAPIAdapter) QueueCardDAVIdentityCacheRefresh(ctx context.Context) {
	if daemonCacheRefresher == nil {
		return
	}
	// The identity write is durable even when the request or sync context ends.
	if err := rebuildCacheAfterScheduledSync(context.WithoutCancel(a.invocationContext(ctx)), "carddav"); err != nil {
		repairLogger(a.logger).Warn("failed to queue CardDAV identity cache recovery", "error", err)
	}
}

func (a *storeAPIAdapter) GetActiveSyncReadOnly(ctx context.Context, sourceID int64) (*store.SyncRun, error) {
	return a.store.GetActiveSyncReadOnly(ctx, sourceID)
}

func (a *storeAPIAdapter) GetLatestSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*store.SyncRun, error) {
	return a.store.GetLatestSyncExcludingTypeContext(ctx, sourceID, syncType)
}

func (a *storeAPIAdapter) GetSyncOperation(operationID string) (*store.SyncOperation, error) {
	return a.store.GetSyncOperation(operationID)
}

func (a *storeAPIAdapter) CreateSyncOperation(sourceID int64, operationID string) (*store.SyncOperation, error) {
	return a.store.CreateSyncOperation(sourceID, operationID)
}

func (a *storeAPIAdapter) GetLastErrorFreeSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*store.SyncRun, error) {
	return a.store.GetLastErrorFreeSyncExcludingTypeContext(ctx, sourceID, syncType)
}

func (a *storeAPIAdapter) GetLastSuccessfulSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*store.SyncRun, error) {
	return a.store.GetLastSuccessfulSyncExcludingTypeContext(ctx, sourceID, syncType)
}

func (a *storeAPIAdapter) CountSyncRunItemsContext(ctx context.Context, syncRunID int64, status string) (int64, error) {
	return a.store.CountSyncRunItemsContext(ctx, syncRunID, status)
}

func (a *storeAPIAdapter) ListSyncRunItemsContext(ctx context.Context, syncRunID int64, status string, limit int) ([]store.SyncRunItem, error) {
	return a.store.ListSyncRunItemsContext(ctx, syncRunID, status, limit)
}

func (a *storeAPIAdapter) SummarizeUnresolved(ctx context.Context, sourceID int64) (store.UnresolvedSummary, error) {
	return a.store.SummarizeUnresolved(ctx, sourceID)
}

func (a *storeAPIAdapter) HasMailImportsContext(ctx context.Context, sourceID int64) (bool, error) {
	return a.store.HasMailImportsContext(ctx, sourceID)
}

const personEnrichmentJob = "person-enrichment"

type personEnrichmentScheduleWorker interface {
	RunOnce(ctx context.Context, runID int64) (bool, error)
}

// personEnrichmentSchedule owns only wake-up ordering. Runs, attempts, retry
// times, provider jobs, and spend remain database-owned.
type personEnrichmentSchedule struct {
	Store                     *store.Store
	Worker                    personEnrichmentScheduleWorker
	CatchUpLimit              int
	ActiveProfileFingerprints []string
}

func (r *personEnrichmentSchedule) Wake(ctx context.Context, occurrence time.Time) error {
	if r == nil || r.Store == nil || r.Worker == nil || occurrence.IsZero() ||
		r.CatchUpLimit < 1 || r.CatchUpLimit > 200 {
		return errors.New("person enrichment schedule is invalid")
	}
	runs := make([]personenrichment.DurableRun, 0)
	var afterID int64
	var afterRequestedAt time.Time
	for {
		page, err := r.Store.ListRunningRuns(ctx, personenrichment.RunningRunFilter{
			AfterRequestedAt: afterRequestedAt, AfterID: afterID, Limit: 200,
		})
		if err != nil {
			return fmt.Errorf("list running person enrichment runs: %w", err)
		}
		runs = append(runs, page...)
		if len(page) < 200 {
			break
		}
		afterID = page[len(page)-1].ID
		afterRequestedAt = page[len(page)-1].RequestedAt
	}
	for _, run := range runs {
		if err := r.drainRun(ctx, run.ID); err != nil {
			return err
		}
	}
	for {
		queued, err := r.Store.ListQueuedPersonEnrichmentRunsContext(ctx, 200)
		if err != nil {
			return fmt.Errorf("list queued person enrichment runs: %w", err)
		}
		if len(queued) == 0 {
			break
		}
		for _, queuedRun := range queued {
			claimed, ok, err := r.Store.ClaimQueuedPersonEnrichmentRunContext(ctx, queuedRun.ID)
			if err != nil {
				return fmt.Errorf("claim queued person enrichment run %d: %w", queuedRun.ID, err)
			}
			if !ok {
				continue
			}
			if err := r.drainRun(ctx, claimed.ID); err != nil {
				return err
			}
		}
	}

	requestedAt := occurrence.UTC().Truncate(time.Minute)
	run, _, err := r.Store.StartRun(ctx, personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: canonicalPersonEnrichmentOccurrence(requestedAt),
		RequestedAt: requestedAt,
	})
	if err != nil {
		return fmt.Errorf("start scheduled person enrichment run: %w", err)
	}
	if run.State != "running" {
		return nil
	}
	if err := r.catchUp(ctx, requestedAt); err != nil {
		return err
	}
	if err := r.drainRun(ctx, run.ID); err != nil {
		return err
	}
	// A rejected key drops the person's queue row; queue them again so status counts them.
	return r.catchUp(ctx, requestedAt)
}

func (r *personEnrichmentSchedule) catchUp(ctx context.Context, now time.Time) error {
	for {
		count, err := r.Store.EnqueueDuePersonEnrichmentContext(
			ctx, now, r.CatchUpLimit, r.ActiveProfileFingerprints)
		if err != nil {
			return fmt.Errorf("catch up person enrichment work: %w", err)
		}
		if count < r.CatchUpLimit {
			return nil
		}
	}
}

func (r *personEnrichmentSchedule) drainRun(ctx context.Context, runID int64) error {
	for {
		processed, err := r.Worker.RunOnce(ctx, runID)
		if err != nil {
			return fmt.Errorf("run person enrichment work for run %d: %w", runID, err)
		}
		if !processed {
			break
		}
	}
	err := r.Store.CompleteRun(ctx, runID, personenrichment.RunCompletion{
		State: "", CompletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrRunNotTerminal) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("complete person enrichment run %d: %w", runID, err)
	}
	return nil
}

func canonicalPersonEnrichmentOccurrence(occurrence time.Time) string {
	return occurrence.UTC().Truncate(time.Minute).Format(time.RFC3339)
}

type personEnrichmentRuntimeCredentials struct {
	Suppression personenrichment.CredentialLookup
	Provider    personenrichment.ProviderCredentialLookup
}

func (a *storeAPIAdapter) PersonEnrichmentProviderStatesContext(ctx context.Context, cfg personenrichment.Config) ([]store.PersonEnrichmentProviderState, error) {
	states, _, err := personEnrichmentStates(ctx, a.store, cfg, a.lookupEnv, a.lookupProvider)
	return states, err
}

func preparePersonEnrichment(ctx context.Context, st *store.Store, cfg personenrichment.Config, lookup personenrichment.CredentialLookup) (*personenrichment.SuppressionHasher, map[string]personenrichment.ProviderProfile, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	if !cfg.Enabled {
		return nil, nil, nil
	}
	hasher, err := loadPersonEnrichmentSuppressionHasher(ctx, st, cfg, lookup)
	if err != nil {
		return nil, nil, err
	}
	catalog, err := st.BuildPersonFactCatalogContext(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	profiles, err := st.ResolveEnabledEnrichmentProfiles(ctx, cfg.Providers, catalog, nil)
	return hasher, profiles, err
}

func registerPersonEnrichmentJob(
	ctx context.Context,
	sched *scheduler.Scheduler,
	st *store.Store,
	enrichmentConfig personenrichment.Config,
	credentials personEnrichmentRuntimeCredentials,
) error {
	if enrichmentConfig.Enabled && (sched == nil || st == nil) {
		return errors.New("person enrichment schedule requires scheduler and store")
	}
	if enrichmentConfig.Enabled && (credentials.Suppression == nil || credentials.Provider == nil) {
		return errors.New("person enrichment schedule requires suppression and provider credential lookups")
	}
	hasher, profiles, err := preparePersonEnrichment(ctx, st, enrichmentConfig, credentials.Suppression)
	if err != nil {
		return err
	}
	if !enrichmentConfig.Enabled {
		if st == nil {
			return nil
		}
		if err := st.CancelPersonEnrichmentWorkOutsideProfilesContext(ctx, nil); err != nil {
			return fmt.Errorf("cancel disabled person enrichment work: %w", err)
		}
		return nil
	}
	factories := make(map[string]personenrichment.ProviderFactory)
	providerConfigs := make(map[string]personenrichment.ProviderConfig)
	providerFingerprints := make(map[string]string)
	activeFingerprints := make([]string, 0, len(enrichmentConfig.Providers))
	for _, configured := range enrichmentConfig.Providers {
		provider := configured
		profile, ok := profiles[provider.Name]
		if !ok {
			continue
		}
		if _, err := st.EnsurePersonEnrichmentProfile(ctx, profile); err != nil {
			return fmt.Errorf("ensure person enrichment profile %q: %w", provider.Name, err)
		}
		activeFingerprints = append(activeFingerprints, profile.Fingerprint)
		providerConfigs[provider.Name] = provider
		providerFingerprints[provider.Name] = profile.Fingerprint
		switch provider.Kind {
		case personenrichment.ProviderExa:
			factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
				return personenrichment.NewExaProvider(config, credential, http.DefaultClient)
			}
		case personenrichment.ProviderSixtyfour:
			factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
				return personenrichment.NewSixtyfourProvider(config, credential, http.DefaultClient)
			}
		default:
			return fmt.Errorf("unsupported person enrichment provider kind %q", provider.Kind)
		}
	}
	if len(factories) == 0 {
		return errors.New("person enrichment has no structurally valid enabled provider")
	}
	if err := st.CancelPersonEnrichmentWorkOutsideProfilesContext(ctx, activeFingerprints); err != nil {
		return fmt.Errorf("cancel unavailable person enrichment work: %w", err)
	}
	gate, err := personenrichment.NewProviderBoundEgressGate(st, st, hasher, credentials.Provider)
	if err != nil {
		return fmt.Errorf("configure person enrichment egress: %w", err)
	}
	worker, err := personenrichment.NewWorker(st, st, *gate, factories, personenrichment.WorkerOptions{
		Owner: "daemon-person-enrichment", LeaseDuration: enrichmentConfig.LeaseDuration,
		RenewEvery: enrichmentConfig.LeaseDuration / 4, Clock: time.Now,
		Jitter:               func(delay time.Duration) time.Duration { return delay },
		ProviderConfigs:      providerConfigs,
		ProviderFingerprints: providerFingerprints,
	})
	if err != nil {
		return fmt.Errorf("configure person enrichment worker: %w", err)
	}
	runner := &personEnrichmentSchedule{
		Store: st, Worker: worker, CatchUpLimit: min(enrichmentConfig.BatchSize, 200),
		ActiveProfileFingerprints: activeFingerprints,
	}
	return sched.AddJob(scheduler.Job{
		Name: personEnrichmentJob, Schedule: enrichmentConfig.Schedule,
		Run: func(ctx context.Context) error {
			return runner.Wake(ctx, time.Now())
		},
	})
}

// schedulerAdapter adapts scheduler.Scheduler to api.SyncScheduler.
// Since api.AccountStatus is a type alias for scheduler.AccountStatus,
// the adapter methods are simple pass-throughs. Jobs on the media scheduler
// join the same job status and trigger by name.
type schedulerAdapter struct {
	scheduler *scheduler.Scheduler
	media     *scheduler.Scheduler
}

func (a *schedulerAdapter) jobScheduler(name string) *scheduler.Scheduler {
	if a.media != nil && a.media.IsJobScheduled(name) {
		return a.media
	}
	return a.scheduler
}

func (a *schedulerAdapter) IsScheduled(email string) bool {
	return a.scheduler.IsScheduled(email)
}

func (a *schedulerAdapter) TriggerSync(email string, manual bool) error {
	return a.scheduler.TriggerSync(email, manual)
}

func (a *schedulerAdapter) AddAccount(email, schedule string) error {
	return a.scheduler.AddAccount(email, schedule)
}

func (a *schedulerAdapter) IsRunning() bool {
	return a.scheduler.IsRunning()
}

func (a *schedulerAdapter) Status() []api.AccountStatus {
	return a.scheduler.Status()
}

func (a *schedulerAdapter) JobStatus() []api.JobStatus {
	jobs := a.scheduler.JobStatus()
	if a.media != nil {
		jobs = append(jobs, a.media.JobStatus()...)
		slices.SortFunc(jobs, func(x, y api.JobStatus) int { return strings.Compare(x.Name, y.Name) })
	}
	return jobs
}

func (a *schedulerAdapter) IsJobScheduled(name string) bool {
	return a.jobScheduler(name).IsJobScheduled(name)
}

func (a *schedulerAdapter) TriggerJob(name string) error {
	return a.jobScheduler(name).TriggerJob(name)
}

func (a *schedulerAdapter) StartJob(name string, manual bool) (scheduler.JobDisposition, error) {
	return a.jobScheduler(name).StartJob(name, manual)
}

// runScheduledSync performs a sync for a scheduled account. It resolves
// ALL syncable source rows for the identifier (gmail, imap, teams, discord) and
// dispatches each in turn. When no source row matches, it falls back to
// the Gmail token-first workflow (tokens uploaded via API before the
// source row exists) so that legacy deployments keep working.
//
// Under scan-and-fill there is no enqueue step — newly-ingested messages
// get embed_gen = NULL by column default, so subsequent embed runs
// discover and pick them up by scanning; the sync path therefore needs
// no vector-feature wiring.
//
// Per-source errors are collected with errors.Join; the cache rebuild
// runs once after all sources regardless of per-source errors.
//
// The identifier passed in is whatever the scheduler holds — for Gmail
// this is the email address, for IMAP it's the full
// `imaps://user@host:port` URL recorded by `add-imap`, for Teams it is
// the UPN/email recorded by `add-o365`.
func runScheduledSync(ctx context.Context, identifier string, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), state *invocation) error {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	logger := state.logger
	ctx = withInvocation(ctx, state)
	logger.Info("starting scheduled sync", "identifier", identifier)

	// The source lookup is a short local read. It ignores cancellation, as it
	// did before, so a yielded run still reaches the importer, which reports
	// the yield.
	srcs, retiredMatch, srcErr := findScheduledSyncSources(context.WithoutCancel(ctx), s, identifier)
	if srcErr != nil {
		return fmt.Errorf("look up sources for %s: %w", identifier, srcErr)
	}

	// No source row found: fall back to the Gmail token-first workflow
	// (preserves behaviour for tokens uploaded via API before the source
	// row exists).
	if len(srcs) == 0 {
		if retiredMatch {
			logger.Info("skipping scheduled sync for retired source", "identifier", identifier)
			return scheduler.ErrDeferUntilNextTrigger
		}
		startTime := time.Now()
		summary, syncErr := runScheduledGmailSync(ctx, identifier, nil, s, getOAuthMgr, state)
		if scheduledSyncYielded(ctx) {
			return scheduledSyncYieldResult(ctx, syncErr)
		}
		state.recordSyncOutcome(ctx, sourceTypeGmail, identifier, syncErr)
		if syncErr == nil {
			logger.Info("sync completed",
				"identifier", identifier,
				"source_type", sourceTypeGmail,
				"messages_added", summary.MessagesAdded,
				"duration", time.Since(startTime),
			)
		}
		return errors.Join(syncErr, rebuildCacheAfterScheduledSourceRun(context.WithoutCancel(ctx), identifier))
	}

	var errs []error
	for _, src := range srcs {
		startTime := time.Now()
		sourceType := src.SourceType
		if sourceType == "" {
			sourceType = sourceTypeGmail
		}

		var (
			summary *gmail.SyncSummary
			err     error
		)
		switch sourceType {
		case sourceTypeGmail:
			summary, err = runScheduledGmailSync(ctx, identifier, src, s, getOAuthMgr, state)
		case sourceTypeIMAP:
			summary, err = runScheduledIMAPSync(ctx, src, s, state)
		case sourceTypeTeams:
			err = runScheduledTeamsSync(ctx, src, s, state)
		case sourceTypeMSMail:
			err = runScheduledMSMailSync(ctx, src, s, state)
		case sourceTypeDiscord:
			var discordSummary *discord.ImportSummary
			discordSummary, err = importDiscordSourceForScheduledRun(
				ctx, s, src, defaultDiscordCommandDeps().bind(ctx), false, time.Time{}, nil,
			)
			logScheduledDiscordIssues(identifier, discordSummary, logger)
		default:
			err = fmt.Errorf("source %q has type %q which is not supported by the daemon scheduler", identifier, sourceType)
		}
		if scheduledSyncYielded(ctx) {
			if err != nil {
				errs = append(errs, fmt.Errorf("%s (%s): %w", identifier, sourceType, err))
			}
			return scheduledSyncYieldResult(ctx, errs...)
		}
		state.recordSyncOutcome(ctx, sourceType, src.Identifier, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", identifier, sourceType, err))
			continue
		}

		if summary != nil {
			logger.Info("sync completed",
				"identifier", identifier,
				"source_type", sourceType,
				"messages_added", summary.MessagesAdded,
				"duration", time.Since(startTime),
			)
		} else {
			logger.Info("sync completed",
				"identifier", identifier,
				"source_type", sourceType,
				"duration", time.Since(startTime),
			)
		}
	}

	// Rebuild cache once after all sources, regardless of per-source errors.
	if err := rebuildCacheAfterScheduledSourceRun(context.WithoutCancel(ctx), identifier); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

func scheduledSyncYielded(ctx context.Context) bool {
	return jobctx.YieldedToWaiter(ctx) || jobctx.PreemptionRequested(ctx)
}

func scheduledSyncYieldResult(ctx context.Context, errs ...error) error {
	if jobctx.YieldedToWaiter(ctx) {
		errs = append(errs, scheduler.ErrYieldedToWaiter)
	}
	return errors.Join(errs...)
}

func logScheduledDiscordIssues(identifier string, summary *discord.ImportSummary, logger *slog.Logger) {
	logger = repairLogger(logger)
	if summary == nil {
		return
	}
	for _, issue := range summary.CatalogIssues {
		logger.Warn("discord catalog issue",
			"identifier", identifier,
			"scope", issue.Scope,
			"kind", issue.Kind,
			"guild_id", issue.GuildID,
			"parent_id", issue.ParentID,
			"status_code", issue.StatusCode,
			"discord_code", issue.DiscordCode,
		)
	}
	for _, issue := range summary.ContainerIssues {
		logger.Warn("discord container issue",
			"identifier", identifier,
			"container_id", issue.ContainerID,
			"kind", issue.Kind,
			"status_code", issue.StatusCode,
			"discord_code", issue.DiscordCode,
		)
	}
}

// findScheduledSyncSources resolves ALL syncable source rows for a
// scheduler identifier. Returns at most one row per syncable type
// (gmail, imap, msmail, teams, discord), in that stable order. Non-syncable types
// (mbox, apple-mail, etc.) are skipped.
//
// Returns an empty slice (not nil) when no active syncable source matches.
// retiredMatch distinguishes a merged source from an identifier with no
// registered row, which alone is eligible for the Gmail token-first fallback.
//
// Matches against both sources.identifier and sources.display_name.
func findScheduledSyncSources(ctx context.Context, s *store.Store, identifier string) ([]*store.Source, bool, error) {
	rows, err := s.GetSourcesByIdentifierOrDisplayNameContext(ctx, identifier)
	if err != nil {
		return nil, false, err
	}

	selected, retired := scheduler.SelectSyncSources(rows, identifier)
	return selected, retired, nil
}

// scheduledSyncPreemptible disables scheduler-job preemption when an account
// dispatch includes archive repair or a full IMAP pass, whose paging cannot resume
// after the syncer stops. An unavailable source lookup also takes the safe
// path and lets the current pass finish.
func scheduledSyncPreemptible(ctx context.Context, s *store.Store, identifier string, logger *slog.Logger) bool {
	sources, _, err := findScheduledSyncSources(ctx, s, identifier)
	if err != nil {
		logger.Warn("could not determine scheduled sync preemption safety; allowing current pass to finish",
			"identifier", identifier,
			"error", err,
		)
		return false
	}
	for _, source := range sources {
		if source.SourceType == sourceTypeIMAP {
			return false
		}
		switch source.SourceType {
		case sourceTypeGmail, sourceTypeMSMail, sourceTypeDiscord:
			// These scheduled sync paths execute re-derivation passes.
		default:
			continue
		}
		pending, err := rederive.Pending(context.Background(), s, source.SourceType, source.Identifier)
		if err != nil {
			logger.Warn("could not determine archive repair state; allowing current pass to finish", "source_id", source.ID, "error", err)
			return false
		}
		if pending {
			return false
		}
	}
	return true
}

// newDaemonGmailClient reuses source-bound credentials without interactive reauth.
// serviceAccount reports which credentials the returned client uses.
func newDaemonGmailClient(
	ctx context.Context, email string, src *store.Source,
	getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), state *invocation,
	scopes []string,
) (client gmail.API, serviceAccount bool, err error) {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, false, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	appName := ""
	if src != nil {
		appName = sourceOAuthApp(src)
	}

	var tokenSource oauth2.TokenSource
	var tsErr error

	saKeyPath := cfg.OAuth.ServiceAccountKeyFor(appName)
	if saKeyPath != "" {
		saMgr, saErr := oauth.NewServiceAccountManager(saKeyPath, scopes)
		if saErr != nil {
			return nil, false, provideridentity.NewGmailCredentialError(
				provideridentity.GmailServiceAccountConfiguration,
				fmt.Errorf("service account for %s: %w", email, saErr),
			)
		}
		tokenSource, tsErr = saMgr.TokenSource(ctx, email)
		if tsErr != nil {
			return nil, false, provideridentity.NewGmailCredentialError(
				provideridentity.GmailServiceAccountConfiguration,
				fmt.Errorf("service account token for %s: %w", email, tsErr),
			)
		}
	} else {
		oauthMgr, oaErr := getOAuthMgr(ctx, appName)
		if oaErr != nil {
			if !errors.Is(oaErr, oauth.ErrClientConfig) {
				return nil, false, fmt.Errorf("resolve OAuth credentials for %s: %w", email, oaErr)
			}
			return nil, false, provideridentity.NewGmailCredentialError(
				provideridentity.GmailOAuthConfiguration,
				fmt.Errorf("resolve OAuth credentials for %s: %w", email, oaErr),
			)
		}
		tokenSource, tsErr = oauthMgr.TokenSource(ctx, email)
		if tsErr != nil {
			// Distinguish transient network failures (DNS lookup timeout,
			// dial timeout after laptop sleep/wake, Wi-Fi flap) from real
			// auth errors. Suggesting reauth on every network blip sends
			// the user down the wrong path.
			if syncerr.IsTransientNetwork(tsErr) {
				return nil, false, fmt.Errorf(
					"get token source: %w (transient network error; will retry on next schedule)", tsErr,
				)
			}
			if errors.Is(tsErr, os.ErrNotExist) {
				return nil, false, provideridentity.NewGmailCredentialError(provideridentity.GmailTokenMissing,
					fmt.Errorf("get token source: %w (run 'msgvault add-account %s' first)", tsErr, email))
			}
			if isAuthInvalidError(tsErr) || errors.Is(tsErr, oauth.ErrTokenUnrefreshable) || errors.Is(tsErr, oauth.ErrInvalidTokenJSON) {
				return nil, false, provideridentity.NewGmailCredentialError(provideridentity.GmailAuthorizationRevoked, fmt.Errorf("get token source: %w (token may be expired; %s)", tsErr, gmailReauthHint(email, accountIsNarrowed(ctx, oauthMgr, email))))
			}
			return nil, false, fmt.Errorf("get token source: %w", tsErr)
		}
	}

	rateLimiter := gmail.NewRateLimiter(float64(cfg.Sync.RateLimitQPS))
	return gmail.NewClient(tokenSource,
		gmail.WithLogger(logger),
		gmail.WithRateLimiter(rateLimiter),
	), saKeyPath != "", nil
}

// runScheduledGmailSync runs a Gmail sync for the daemon: incremental, or a
// resumable full sync when a stopped first sync left no history position.
// Token-source lookup uses oauthMgr.TokenSource directly (not
// getTokenSourceWithReauth) because serve runs as a daemon and cannot
// open a browser for OAuth — the error path tells the user how to
// re-authorize from a terminal.
func runScheduledGmailSync(ctx context.Context, email string, src *store.Source, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), state *invocation) (*gmail.SyncSummary, error) {
	return runScheduledGmailSyncWithOptions(ctx, email, src, s, getOAuthMgr, state, false)
}

func runScheduledGmailSyncWithOptions(ctx context.Context, email string, src *store.Source, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), state *invocation, verifyProfile bool) (*gmail.SyncSummary, error) {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	accountEmail := scheduledGmailAccountIdentifier(email, src)
	client, serviceAccount, err := newDaemonGmailClient(ctx, accountEmail, src, getOAuthMgr, state, oauth.Scopes)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	if verifyProfile {
		if src == nil {
			return nil, errEmailPushBinding
		}
		profile, err := client.GetProfile(ctx)
		if err != nil {
			return nil, provideridentity.ClassifyGmailProfileError(err, serviceAccount)
		}
		if profile == nil {
			return nil, errors.New("gmail profile response is empty")
		}
		if _, err := provideridentity.GmailProfileEvidence(src, profile.EmailAddress); err != nil {
			return nil, err
		}
	}

	var source *store.Source
	if verifyProfile {
		if src == nil {
			return nil, errEmailPushBinding
		}
		source, err = s.GetSourceByID(src.ID)
		if err != nil {
			return nil, fmt.Errorf("get source: %w", err)
		}
		if source == nil {
			return nil, errEmailPushBinding
		}
	} else {
		source, err = s.GetOrCreateSource(sourceTypeGmail, accountEmail)
		if err != nil {
			return nil, fmt.Errorf("get source: %w", err)
		}
	}

	opts := sync.DefaultOptions()
	opts.GmailSkipSpamTrash, err = gmailSkipsSpamTrash(ctx, cfg, s, source)
	if err != nil {
		return nil, err
	}
	opts.GmailStopOnExpiredHistory, err = gmailStopsOnExpiredHistory(ctx, cfg, s, source)
	if err != nil {
		return nil, err
	}
	opts.AttachmentsDir = cfg.AttachmentsDir()

	syncer := newMessageSyncer(client, s, opts, state).WithLogger(logger)

	// Auto-default-identity must run BEFORE the legacy migration retry
	// — see comment in account_identity.go. serve is a daemon, so the
	// confirmation message has no terminal; discard it. Helper logs any
	// failure path through its own logger.Warn.
	identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, source.ID, accountEmail, accountEmail, "account-identifier", logger)
	if err := runPostSourceCreateMigrationsForInvocation(ctx, s, state); err != nil {
		return nil, fmt.Errorf("post-source-create migrations: %w", err)
	}

	var summary *gmail.SyncSummary
	// Only a stopped unlimited first sync may resume. A completed or narrowed
	// sync also leaves no history position, and a removed account that kept its
	// schedule has no run; none of these may download the whole mailbox.
	resumeFirstSync := false
	if source.SyncCursor.String == "" {
		run, runErr := s.GetLatestStartedSyncContext(ctx, source.ID, 0)
		resumeFirstSync = runErr == nil && run.Status != store.SyncStatusCompleted && syncer.CanResumeFullSync(run)
	}
	if resumeFirstSync {
		summary, err = syncer.FullWithFinalizer(ctx, source, nil)
	} else {
		summary, err = syncer.IncrementalWithHistoryRecovery(ctx, source, func(resumed bool) {
			if resumed {
				logger.Warn("resuming interrupted Gmail history recovery", keyEmail, email)
			} else {
				logger.Warn("gmail history expired; reconciling complete mailbox", keyEmail, email)
			}
		})
	}
	if err != nil {
		return nil, fmt.Errorf("gmail sync failed: %w", err)
	}
	return summary, nil
}

// scheduledGmailAccountIdentifier resolves archive selectors to the provider
// identifier used for credentials and source creation. With no source, the
// selector remains the token-first account key.
func scheduledGmailAccountIdentifier(selector string, src *store.Source) string {
	if src != nil && src.Identifier != "" {
		return src.Identifier
	}
	return selector
}

// runScheduledIMAPSync runs a full IMAP sync for the daemon. IMAP has
// no incremental/history API, so we do a full pass, skipping mailboxes
// unchanged since the last completed sync (saved UIDVALIDITY/UIDNEXT)
// and relying on the store to dedupe by message-id. NoResume is forced
// on because IMAP page tokens are numeric offsets that don't survive
// across processes (see syncfull.go).
func runScheduledIMAPSync(ctx context.Context, src *store.Source, s *store.Store, state *invocation) (*gmail.SyncSummary, error) {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	state = liveMailInvocation(state)
	ctx = withInvocation(ctx, state)
	cfg := state.cfg
	logger := state.logger
	imapOpts := imapsync.FolderStateOptions(s, src, false, cfg, logger)
	imapOpts = append(imapOpts, imapSyncFolderFilter(ctx, s, src.Identifier, state, nil, nil))
	apiClient, err := buildAPIClient(ctx, src, nil, nil, imapOpts...)
	if err != nil {
		return nil, fmt.Errorf("build IMAP client: %w", err)
	}
	defer func() { _ = apiClient.Close() }()

	opts := sync.DefaultOptions()
	opts.SourceType = sourceTypeIMAP
	opts.AttachmentsDir = cfg.AttachmentsDir()
	opts.NoResume = true

	syncer := newMessageSyncer(apiClient, s, opts, state).WithLogger(logger)

	// runPostSourceCreateMigrations is keyed off Gmail-only legacy
	// state, so it's a no-op for fresh IMAP installs; we still call it
	// for parity with the Gmail path so the daemon converges legacy
	// DBs that happen to mix sources.
	//
	// Pass display_name (the IMAP username/email recorded by `add-imap`),
	// not Identifier (the `imaps://...` URL), so the auto-default-identity
	// matches what add-imap wrote and won't pollute account_identities
	// with a URL if the user has cleared identities. ConfirmDefaultIdentity
	// silently no-ops when the identifier arg is empty, so a legacy IMAP
	// row with NULL display_name skips the write rather than re-injecting
	// the URL.
	displayName := src.DisplayName.String
	identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, src.ID, displayName, displayName, "account-identifier", logger)
	if err := runPostSourceCreateMigrationsForInvocation(ctx, s, state); err != nil {
		return nil, fmt.Errorf("post-source-create migrations: %w", err)
	}

	summary, err := syncer.FullWithFinalizer(
		ctx,
		src,
		func(summary *gmail.SyncSummary) error {
			if err := imapsync.SaveFolderStates(ctx, s, src, apiClient, summary, 0); err != nil {
				return fmt.Errorf("save IMAP incremental state: %w", err)
			}
			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("IMAP sync failed: %w", err)
	}
	return summary, nil
}

// runScheduledTeamsSync runs a Teams sync for the daemon.
func runScheduledTeamsSync(ctx context.Context, src *store.Source, s *store.Store, state *invocation) error {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	email := src.Identifier

	// Seed the default identity and converge legacy migrations before
	// syncing, for parity with the Gmail/IMAP daemon paths. add-teams
	// already does both, so this is a no-op in the normal flow, but it
	// ensures a Teams source created by another path still gets its
	// "me" identity. Auto-default-identity must run BEFORE the legacy
	// migration retry (see account_identity.go); serve is a daemon, so
	// the confirmation message has no terminal and is discarded.
	identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, src.ID, email, email, "account-identifier", logger)
	if err := runPostSourceCreateMigrationsForInvocation(ctx, s, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	if err := refreshConversationPolicyForSync(ctx, s, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	client, err := newTeamsClient(ctx, cfg, logger, email)
	if err != nil {
		return err
	}
	opts := scheduledTeamsImportOptions(email, cfg)
	_, err = teams.NewImporter(s, client).WithLocation(cfg.DayLocation()).Import(ctx, opts)
	return err
}

func scheduledTeamsImportOptions(email string, cfg *config.Config) teams.ImportOptions {
	return teams.ImportOptions{
		Email:           email,
		AttachmentsDir:  cfg.AttachmentsDir(),
		MediaPolicy:     cfg.Teams.MediaPolicy(email),
		IncludeChannels: true,
	}
}

func (a *storeAPIAdapter) LoadMessageMarks(ctx context.Context, ids []int64) (map[int64]store.MessageMarks, error) {
	return a.store.LoadMessageMarks(ctx, ids)
}

func (a *storeAPIAdapter) GetSearchMetadata(ctx context.Context, ids []int64, q *search.Query, includeSnippet bool) (map[int64]store.SearchMetadata, error) {
	return a.store.GetSearchMetadata(ctx, ids, q, includeSnippet)
}

func (a *storeAPIAdapter) BeginChangedMessagesReadSnapshotContext(ctx context.Context) (context.Context, func(), error) {
	return a.store.BeginChangedMessagesReadSnapshotContext(ctx)
}

func (a *storeAPIAdapter) PersonInSources(ctx context.Context, participants, sources []int64) (bool, error) {
	return a.store.PersonInSources(ctx, participants, sources)
}
