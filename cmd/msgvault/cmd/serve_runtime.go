package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/promo"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/scheduler/pushsync"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// serveRuntime owns the work started after the graph has been built.
// Kit also calls stop on partial startup, including a failed readiness check.
type serveRuntime struct {
	in             serveInputs
	server         *api.Server
	adapter        *storeAPIAdapter
	events         *mcpevents.Service
	workers        *lifecycle.Workers
	cardDAVDone    chan struct{}
	beeper         *beeperEventsRuntime
	startEmailPush func() *pushsync.Runtime
	email          *pushsync.Runtime
	webhooks       *metaWebhookRuntime
	mcpDone        <-chan struct{}
}

func (r *serveRuntime) listen(ctx context.Context) error {
	in := r.in
	a, logger := in.Archive, in.State.logger
	// Reserve the gate before accepting requests, but only launch the
	// upgrade once the listener is ready to serve health checks.
	var release func()
	if a.finishUpgrade != nil {
		var ok bool
		release, ok = in.Gate.BeginLabeledWorkContext(ctx, "archive upgrade")
		if !ok {
			return ctx.Err()
		}
	}
	in.Endpoint.phase(logger, "")
	logger.Info("daemon startup step", "step", "start_api_server", "bind", in.Endpoint.listener.Addr().String())
	// Even after cancellation, shutdown must wait for StartOnListener to
	// install the listener or exit. An early worker failure also ends the wait.
	barrier, finish := context.WithCancelCause(context.WithoutCancel(ctx))
	defer finish(nil)
	r.workers.Add(lifecycle.Worker{
		Name: "API server",
		Run: func() error {
			err := startServeAPIServer(r.server, in.Endpoint.listener)
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		},
		Finished: func(result lifecycle.WorkerSnapshot) { finish(result.Err) },
	})
	if err := r.server.WaitStarted(barrier); err != nil {
		if release != nil {
			release()
		}
		if cause := context.Cause(barrier); cause != nil {
			err = cause
		}
		return fmt.Errorf("API server: %w", err)
	}
	if release != nil {
		done := startArchiveUpgrade(ctx, a.finishUpgrade, func() bool { return a.writesReady }, in.Gate, release, in.Idle, &a.upgradePending, &a.upgradeFailed, a.upgradeReady, logger)
		r.workers.Go("archive upgrade", func() { <-done })
	}
	return nil
}

func (r *serveRuntime) startServices(ctx context.Context) error {
	in := r.in
	state, jobs := in.State, in.Schedule
	cfg, logger, s := state.cfg, state.logger, in.Archive.store
	var err error
	r.webhooks, err = startMetaWebhooks(ctx, cfg, s, in.Idle, daemonjobs.Combine(in.Idle, daemonjobs.Label(in.Gate, "a Meta webhook delivery")))
	if err != nil {
		return fmt.Errorf("start Meta webhook receiver: %w", err)
	}
	// Scheduled jobs wait for the initial sync alert baseline.
	r.workers.Go("sync alerts", func() { state.syncAttempts.Monitor.Run(ctx, syncattempt.RefreshInterval) })
	startSyncScheduler(jobs.primary, logger)
	jobs.media.Start()
	r.email = r.startEmailPush()
	r.server.StartAccountAttributionRecovery()
	r.beeper = startBeeperEvents(ctx, cfg, jobs.primary, jobs.beeperRegistered, beeperWakeupWindow, logger)
	startSQLiteMaintenanceJob(jobs.primary, s, logger)
	if !s.IsPostgreSQL() {
		r.workers.Go("SQLite WAL watcher", func() { runSQLiteWALWatcher(ctx, s, in.Gate, sqliteWALCheckInterval) })
	}
	r.workers.Go("conversation policy", func() { r.runPolicy(ctx) })
	r.cardDAVDone = make(chan struct{})
	r.workers.Go("CardDAV schedules", func() {
		defer close(r.cardDAVDone)
		runCardDAVScheduleReconcile(ctx, in.CardDAV.ReconcileSchedule, logger)
	})
	r.workers.Go("telemetry", func() { posthog.RunHeartbeat(ctx, in.Reporter, logger) })
	r.startIndexes(ctx)
	r.startMCP(ctx)
	return nil
}

func (r *serveRuntime) runPolicy(ctx context.Context) {
	a, state := r.in.Archive, r.in.State
	s, cfg, logger := a.store, state.cfg, state.logger
	lastPolicyRevision, revErr := s.ConversationPolicyRevision(ctx)
	havePolicyRevision := revErr == nil
	if revErr != nil && ctx.Err() == nil {
		logger.Warn("read initial conversation policy revision failed", "error", revErr)
	}
	runConversationPolicyBackground(ctx, s, cfg, r.in.Idle, a.upgradeReady, a.policyReady, currentConversationPolicySettingsSource(state), nil, func(err error) {
		if err != nil && ctx.Err() == nil {
			logger.Warn("conversation policy refresh failed; retrying in 1 minute", "error", err)
		}
		// Existing cache admission rejects stale revisions while this rebuild runs.
		if ctx.Err() == nil {
			revision, readErr := s.ConversationPolicyRevision(ctx)
			if readErr == nil {
				if havePolicyRevision && revision != lastPolicyRevision && cfg.Analytics.AutoBuildCache && !s.IsPostgreSQL() {
					r.in.Analytics.refresher.Request("conversation-policy")
				}
				lastPolicyRevision = revision
				havePolicyRevision = true
			}
		}
	})
}

func (r *serveRuntime) startIndexes(ctx context.Context) {
	in := r.in
	a, analytics, state := in.Archive, in.Analytics, in.State
	s, cfg, logger := a.store, state.cfg, state.logger
	if analytics.async {
		a.analyticsInit = analytics.startup.Start(ctx, cfg, s, analytics.intent, r.server, in.Endpoint.SetStartupCacheBuildOutcome,
			afterArchiveUpgrade{ready: a.policyReady, work: daemonAnalyticsCacheWorkTracker(in.Idle, analytics.gate)}, a.finishUpgrade != nil)
	} else {
		a.analyticsInit = daemonanalytics.Completed()
	}
	close(analytics.ready)
	// Let analytics publish its startup barrier before vector initialization
	// can compete for shared archive resources.
	_ = a.analyticsInit.WaitStarted(ctx)
	if r.events != nil && r.events.Enabled() {
		r.events.SyncIdleHold(ctx)
	}
	if in.Idle != nil {
		in.Idle.Touch()
		r.workers.Go("idle shutdown", func() { in.Idle.Run(ctx) })
		logger.Info("background daemon idle shutdown enabled", "timeout", cfg.Server.DaemonIdleTimeout)
	}
	dbPath := cfg.DatabaseDSN()
	a.vectorInit = startServeVectorInit(ctx, s, dbPath, afterArchiveUpgrade{
		ready: a.policyReady, work: daemonjobs.Combine(in.Idle, daemonjobs.Label(in.Gate, "background embedding work")),
	}, r.server, in.Schedule.primary, in.Attachments.Blob)
	localController := &localEmbeddingsController{
		state: state, store: s, dbPath: dbPath, handle: a.vectorInit, server: r.server, scheduler: in.Schedule.primary,
		gate: in.Gate, policyReady: a.policyReady, runner: r.adapter, openers: []visual.StreamOpener{in.Attachments.Blob},
		inspect: embedlocal.Inspect, install: embedlocal.Install, choice: embedlocal.ChoiceRecorded, serverFor: embedlocal.ServerFor,
	}
	r.server.SetLocalEmbeddings(localController)
	r.server.StartLocalEmbeddings(localController.Start)
}

func (r *serveRuntime) startMCP(ctx context.Context) {
	r.mcpDone = startServeMCP(ctx, r.in.Command, r.server, r.in.State)
	if r.events != nil && r.events.Enabled() {
		r.workers.Go("MCP events", func() {
			defer r.events.ReleaseIdleHold()
			select {
			case <-ctx.Done():
				return
			case <-r.in.Archive.policyReady:
			}
			r.events.Run(ctx, mcpevents.DefaultPollInterval)
		})
	}
}

func waitForDaemon(ctx context.Context, r *serveRuntime) error {
	logger, cfg := r.in.State.logger, r.in.State.cfg
	apiAddr := r.in.Endpoint.listener.Addr().String()
	sched, count := r.in.Schedule.primary, r.in.Schedule.count
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	fmt.Printf("msgvault daemon started\n")
	fmt.Printf("  API server: http://%s\n", apiAddr)
	fmt.Printf("  Scheduled accounts: %d\n", count)
	fmt.Printf("  Data directory: %s\n", cfg.Data.DataDir)
	fmt.Println()
	fmt.Println("Press Ctrl+C to stop.")
	promo.Show(cfg.Data.DataDir, cfg.DisablePromo, os.Stdout, os.Stderr)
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
	case err := <-r.webhooks.Errors():
		return fmt.Errorf("serve Meta webhooks: %w", err)
	case err := <-r.in.Archive.analyticsInit.Fatal():
		if ctx.Err() == nil {
			return fmt.Errorf("analytics initialization: %w", err)
		}
	case <-r.workers.Failure():
		return r.workers.Err()
	case <-ctx.Done():
		logger.Info("context cancelled")
	}
	return nil
}

func (r *serveRuntime) stop(ctx context.Context) error {
	in := r.in
	a := in.Archive
	// Cancel gate users before draining. The hook's deadline is shared by
	// every shutdown step, including joins after a partially failed start.
	in.Cancel()
	if a.analyticsInit == nil {
		// Release requests waiting for cache activation if startup failed.
		close(in.Analytics.ready)
	}
	r.beeper.Stop()
	r.email.Stop()
	var err error
	if r.mcpDone != nil {
		select {
		case <-r.mcpDone:
		case <-ctx.Done():
			err = errors.New("native MCP initialization did not stop during shutdown")
		}
	}
	if r.cardDAVDone != nil {
		select {
		case <-r.cardDAVDone:
		case <-ctx.Done():
			err = errors.Join(err, errors.New("CardDAV schedule reconciliation did not stop during shutdown"))
		}
	}
	err = errors.Join(err,
		r.webhooks.Shutdown(ctx),
		daemonjobs.Shutdown(ctx, in.Command.OutOrStdout(), r.server,
			daemonjobs.Group{in.Schedule.primary, in.Schedule.media}, in.Gate, in.State.restart.Load()),
		r.workers.Wait(ctx),
	)
	if !in.Analytics.jobs.WaitContext(ctx) {
		err = errors.Join(err, errors.New("analytics cache build did not stop during shutdown"))
	}
	if a.vectorInit != nil {
		if !a.vectorInit.WaitContext(ctx) {
			err = errors.Join(err, errors.New("vector initialization did not stop during shutdown"))
		} else if err == nil {
			a.vectorInit.CloseFeatures(in.State.logger)
		}
	}
	if !a.analyticsInit.WaitContext(ctx) {
		err = errors.Join(err, errors.New("analytics initialization did not stop during shutdown"))
	}
	a.retain = err != nil
	return err
}
