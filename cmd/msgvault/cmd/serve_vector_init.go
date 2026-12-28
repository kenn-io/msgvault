package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// setupVectorFeaturesForRun is a test seam for the build-tag-selected
// setupVectorFeatures implementation.
var setupVectorFeaturesForRun = setupVectorFeatures

// resolveActiveGeneration is a test seam for the staleness check
// startVectorInit runs at init completion. It defaults to the same
// vector.ResolveActiveForFingerprint the hybrid engine calls at query time,
// so init-time detection and query-time 503s share one comparison.
var resolveActiveGeneration = vector.ResolveActiveForFingerprint

// vectorInitHandle tracks the background vector init goroutine so shutdown
// can wait for it and close the opened backend.
type vectorInitHandle struct {
	done chan struct{}
	mu   sync.Mutex
	vf   *vectorFeatures
}

// WaitContext blocks until the init goroutine finishes or ctx is done.
// Returns true if the goroutine finished, false if ctx ended first. When both
// h.done and ctx are ready it deterministically prefers h.done so a completed
// init still reports true (and its backend gets closed) even if the shutdown
// budget expired in the same instant.
func (h *vectorInitHandle) WaitContext(ctx context.Context) bool {
	select {
	case <-h.done:
		return true
	default:
	}
	select {
	case <-h.done:
		return true
	case <-ctx.Done():
		// ctx won the race: re-check h.done in case it was also ready, so a
		// finished init is never misreported as timed out.
		select {
		case <-h.done:
			return true
		default:
			return false
		}
	}
}

// WaitTimeout blocks until the init goroutine finishes or d elapses.
// Returns false on timeout.
func (h *vectorInitHandle) WaitTimeout(d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return h.WaitContext(ctx)
}

// CloseFeatures closes the vector backend if the init goroutine opened one.
// Only call after WaitTimeout reports the goroutine finished.
func (h *vectorInitHandle) CloseFeatures(logger *slog.Logger) {
	h.mu.Lock()
	vf := h.vf
	h.vf = nil
	h.mu.Unlock()
	if vf != nil && vf.Close != nil {
		if err := vf.Close(); err != nil {
			repairLogger(logger).Warn("closing vectors.db failed", "error", err)
		}
	}
}

// startVectorInit runs the expensive vector backend setup (open, schema
// migrations, embed_gen backfill) in the background so the daemon API can
// serve archive requests immediately. The tracker (idle tracker + operation
// gate) serializes the init's msgvault.db writes against scheduled syncs
// and keeps a background daemon from idle-stopping mid-migration. On
// success the components are installed into apiServer and the embed job is
// registered; on failure the daemon keeps serving with vector endpoints
// reporting the error.
func startVectorInit(
	ctx context.Context,
	s *store.Store,
	dbPath string,
	tracker scheduler.WorkTracker,
	apiServer *api.Server,
	sched *scheduler.Scheduler,
	openers ...visual.StreamOpener,
) *vectorInitHandle {
	h := &vectorInitHandle{done: make(chan struct{})}
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		close(h.done)
		return h
	}
	cfg := state.cfg
	logger := state.logger
	if !cfg.Vector.AnyLaneEnabled() {
		close(h.done)
		return h
	}
	go func() {
		defer close(h.done)
		logger.Info("daemon startup step",
			"step", "init_vector_backend",
			"detail", "running in background; may run vector schema migrations and embed_gen backfill on large archives")
		if tracker != nil {
			release, ok := tracker.BeginWorkContext(ctx)
			if !ok {
				logger.Info("vector init aborted", "reason", "daemon shutting down")
				return
			}
			defer release()
		}
		vf, err := setupVectorFeaturesForRun(ctx, s, dbPath, false, openers...)
		if err != nil {
			if ctx.Err() != nil {
				logger.Info("vector init cancelled during daemon shutdown")
				return
			}
			logger.Error("vector init failed; vector search unavailable until fixed",
				"error", err)
			apiServer.SetVectorInitError(err)
			return
		}
		if vf == nil {
			// setupVectorFeaturesForRun returns non-nil whenever
			// cfg.Vector.Enabled is true and err is nil; this guards test
			// seams (and any future caller) that don't uphold that
			// invariant instead of panicking on a nil dereference below.
			logger.Warn("vector init returned no components despite no error; leaving vector search uninitialized")
			return
		}
		h.mu.Lock()
		h.vf = vf
		h.mu.Unlock()
		publish := cfg.Vector.Enabled
		if publish && cfg.Vector.Embeddings.Model == embedlocal.Nemotron35Embed8BModel {
			// A crash can leave the new recipe on disk before activation.
			// Let Start verify the archive and scope before scheduling work.
			file, err := config.ReadConfigFile(cfg.ConfigFilePath())
			if err != nil {
				apiServer.SetVectorInitError(err)
				return
			}
			digest, marker, err := graniteMigrationDigest(file)
			if err != nil {
				apiServer.SetVectorInitError(err)
				return
			}
			publish = marker["target"] != "nemotron" || !graniteMigrationPending(digest, marker)
		}
		if publish {
			if err := publishTextVectorFeatures(ctx, s, apiServer, sched, vf, state); err != nil {
				logger.Error("register vector jobs failed", "error", err)
			}
		}
		publishVisualVectorFeatures(s, apiServer, sched, vf, state)
		logger.Info("daemon startup step complete", "step", "init_vector_backend")
	}()
	return h
}

func publishVisualVectorFeatures(s *store.Store, apiServer *api.Server, sched *scheduler.Scheduler, vf *vectorFeatures, state *invocation) {
	if vf.Visual == nil {
		return
	}
	cfg, logger := state.cfg, state.logger
	builtin, _ := vf.Visual.Provider.(*visual.BuiltinProvider)
	if err := registerVisualJob(sched, vf.Visual, cfg); err != nil {
		logger.Error("register multimodal job failed", "error", err)
	}
	setup := builtinVisualSetup(apiServer, sched, builtin, logger)
	searchService, searchErr := visual.NewSearchService(s, vf.Visual.Provider, vf.Visual.Backend,
		cfg.Vector.Multimodal.ImageQueriesEnabled())
	if searchErr == nil {
		searchService.ExpectFingerprint(vf.Visual.Generation.Fingerprint)
		searchService.SetScopeCheck(vf.Visual.ScopeCheck)
		if builtin != nil {
			searchService.SetSetup(func(ctx context.Context) error {
				generation, err := vf.Visual.Archive.GetVisualGeneration(ctx, vf.Visual.Generation.ID)
				if err != nil {
					return err
				}
				if generation.State == store.VisualGenerationRetired {
					return visual.ErrSearchNotReady
				}
				if err := setup(ctx, "Search again once ready."); err != nil {
					return err
				}
				if _, err := sched.StartJob("multimodal-attachments", false); err != nil {
					return err
				}
				return visual.SetupError("Indexing photos. Search again once ready.")
			})
		}
	}
	if searchErr != nil {
		logger.Error("configure multimodal search failed", "error", searchErr)
	} else {
		apiServer.SetVisualSearch(searchService)
	}
	build := func(runCtx context.Context, scope operations.PassScope) error {
		if builtin != nil {
			if _, err := currentVisualGeneration(runCtx, vf.Visual); err != nil {
				return err
			}
			if err := setup(runCtx, "Photos are indexed once the download finishes."); err != nil {
				return err
			}
		}
		return runVisualOperation(runCtx, vf.Visual, scope, func(ctx context.Context) (visual.WorkerResult, error) {
			if err := vf.Visual.Archive.ConsentVisualGeneration(
				ctx, vf.Visual.Generation.ID, vf.Visual.PolicyFingerprint); err != nil {
				return visual.WorkerResult{}, err
			}
			if err := vf.Visual.Reconciler.IncludeInlinePhotos(ctx, vf.Visual.PolicyFingerprint); err != nil {
				return visual.WorkerResult{}, err
			}
			return runVisualOnce(ctx, vf.Visual)
		})
	}
	resume := func(runCtx context.Context, scope operations.PassScope) error {
		return runVisualOperation(runCtx, vf.Visual, scope, func(ctx context.Context) (visual.WorkerResult, error) {
			if err := requireVisualConsent(ctx, vf.Visual); err != nil {
				return visual.WorkerResult{}, err
			}
			return runVisualOnce(ctx, vf.Visual)
		})
	}
	apiServer.SetVisualOperations(build, resume, func(
		runCtx context.Context, scope operations.PassScope, messageID int64, hash string,
	) error {
		return runVisualOperation(runCtx, vf.Visual, scope, func(ctx context.Context) (visual.WorkerResult, error) {
			if err := requireVisualConsent(ctx, vf.Visual); err != nil {
				return visual.WorkerResult{}, err
			}
			if vf.Visual.ScopeCheck != nil {
				if err := vf.Visual.ScopeCheck(ctx); err != nil {
					return visual.WorkerResult{}, err
				}
			}
			result, err := vf.Visual.Reconciler.RetryOwner(ctx, messageID, hash)
			if err != nil || len(result.Work) == 0 {
				return visual.WorkerResult{}, err
			}
			return vf.Visual.Worker.Run(ctx, result.Work)
		})
	}, func(statusCtx context.Context, includeCoverage bool) (visual.Status, error) {
		status, err := vf.Visual.Reconciler.Status(statusCtx, visual.ProviderUsage{}, false, includeCoverage)
		_, status.Local = vf.Visual.Provider.(*visual.BuiltinProvider)
		if !status.Local && status.Generation.ConsentPolicyFingerprint != vf.Visual.PolicyFingerprint {
			status.Generation.Consented = false
		}
		return status, err
	}, func(retireCtx context.Context) error {
		// Retire FIRST: prepare and commit refuse retired
		// generations, so no publisher can add a token after this
		// point and the enumeration below is complete.
		if err := vf.Visual.Reconciler.Retire(retireCtx); err != nil {
			return err
		}
		tokens, err := vf.Visual.Reconciler.GenerationTokens(retireCtx)
		if err != nil {
			return err
		}
		visualTokens := make([]visual.VectorToken, len(tokens))
		for i, token := range tokens {
			visualTokens[i] = visual.VectorToken(token)
		}
		return vf.Visual.Backend.DeleteTokens(retireCtx, visualTokens)
	})
}

// builtinVisualSetup returns nil when the caller can index immediately. While
// models download, its message ends with what the caller should expect next.
func builtinVisualSetup(server *api.Server, sched *scheduler.Scheduler, builtin *visual.BuiltinProvider, logger *slog.Logger) func(context.Context, string) error {
	var pending atomic.Bool
	return func(ctx context.Context, next string) error {
		if err := builtin.Connect(ctx); !errors.Is(err, visual.ErrModelsMissing) {
			return err
		}
		message := "Downloading photo models (about 650 MB). "
		if builtin.DownloadFailed() {
			message = "The last photo model download failed. Trying again (about 650 MB). "
		}
		if pending.CompareAndSwap(false, true) && !server.StartPhotoDownload(func(ctx context.Context) {
			defer pending.Store(false)
			if err := builtin.Download(ctx); err != nil {
				logger.Error("download photo models failed", "error", err)
				return
			}
			if _, err := sched.StartJob("multimodal-attachments", false); err != nil {
				logger.Error("start photo indexing failed", "error", err)
			}
		}) {
			return visual.ErrSearchNotReady
		}
		return visual.SetupError(message + next)
	}
}

func currentVisualGeneration(ctx context.Context, vf *visualFeatures) (store.VisualGeneration, error) {
	generation, err := vf.Archive.GetVisualGeneration(ctx, vf.Generation.ID)
	if err != nil {
		return store.VisualGeneration{}, err
	}
	// A retired generation is never revisited: letting the installed resume
	// and retry callbacks run against it would repopulate vectors that
	// activation can never expose and upload media for nothing.
	if generation.State != store.VisualGenerationBuilding && generation.State != store.VisualGenerationActive {
		return store.VisualGeneration{}, errors.New("the configured visual generation is retired; restart the daemon to begin a new build")
	}
	return generation, nil
}

// requireVisualConsent verifies durable hosted-processing consent AND that it
// was recorded against the docbank policy fingerprint of the manifest now in
// force. A re-probed manifest changes the fingerprint and needs new consent.
func requireVisualConsent(ctx context.Context, vf *visualFeatures) error {
	generation, err := currentVisualGeneration(ctx, vf)
	if err != nil {
		return err
	}
	if _, local := vf.Provider.(*visual.BuiltinProvider); local {
		return nil
	}
	if !generation.Consented {
		return errors.New("visual generation requires explicit hosted-processing consent")
	}
	if generation.ConsentPolicyFingerprint == vf.PolicyFingerprint {
		if vf.Reconciler != nil {
			return vf.Reconciler.IncludeInlinePhotos(ctx, vf.PolicyFingerprint)
		}
		return nil
	}
	if vf.ProviderFingerprint == "" || generation.ConsentPolicyFingerprint != vf.ProviderFingerprint || !vf.Reconciler.StandaloneOnly() {
		return errors.New("the provider settings changed since you consented; run `msgvault multimodal build --yes` to consent again")
	}
	return nil
}

func runVisualOperation(
	ctx context.Context,
	vf *visualFeatures,
	scope operations.PassScope,
	execute func(context.Context) (visual.WorkerResult, error),
) (runErr error) {
	pass, terminal, err := beginCommandOperationPass(
		ctx, vf.Archive, operations.KindVisualEmbedding, scope,
	)
	if err != nil {
		return err
	}
	if terminal != nil {
		return operations.TerminalReplayOutcome(terminal)
	}
	var result visual.WorkerResult
	defer func() {
		counters := visualEmbeddingCounters(result)
		pass.checkpoint(ctx, counters)
		pass.finish(ctx, counters, runErr)
	}()
	result, runErr = execute(ctx)
	return runErr
}

func visualEmbeddingCounters(result visual.WorkerResult) operations.InvocationCounters {
	return operations.InvocationCounters{
		Attempted: result.Attempted, Succeeded: result.Succeeded,
		Failed: result.Failed, Skipped: result.Skipped,
	}
}

func runVisualPass(ctx context.Context, vf *visualFeatures, scope operations.PassScope) error {
	return runVisualOperation(ctx, vf, scope, func(ctx context.Context) (visual.WorkerResult, error) {
		return runVisualOnce(ctx, vf)
	})
}

func runVisualOnce(ctx context.Context, vf *visualFeatures) (visual.WorkerResult, error) {
	result, passErr := executeVisualPass(ctx, vf)
	// The pass's own worker mutations (commit replacements, drift discards)
	// park obsolete tokens after the opening sweep already ran; drain them
	// now so an unscheduled installation's final pass does not leave
	// unreachable backend vectors behind. Best-effort on a failed pass.
	if cleanupErr := cleanupObsoleteVisualVectors(ctx, vf); cleanupErr != nil && passErr == nil {
		return result, cleanupErr
	}
	return result, passErr
}

func executeVisualPass(ctx context.Context, vf *visualFeatures) (visual.WorkerResult, error) {
	if vf.ScopeCheck != nil {
		if err := vf.ScopeCheck(ctx); err != nil {
			return visual.WorkerResult{}, err
		}
	}
	if err := cleanupObsoleteVisualVectors(ctx, vf); err != nil {
		return visual.WorkerResult{}, err
	}
	if err := cleanupRetiredVisualGenerations(ctx, vf); err != nil {
		return visual.WorkerResult{}, err
	}
	needsFull, err := vf.Reconciler.NeedsFullReconcile(ctx)
	if err != nil {
		return visual.WorkerResult{}, err
	}
	if needsFull {
		result, reconcileErr := vf.Reconciler.FullReconcile(ctx)
		if reconcileErr != nil {
			return visual.WorkerResult{}, reconcileErr
		}
		if len(result.Work) > 0 {
			worked, err := vf.Worker.Run(ctx, result.Work)
			if err == nil && worked.Retryable > 0 {
				worked.PageLimitReached = true
			}
			return worked, err
		}
		// A page-bounded pass can find no work without reaching the end of
		// the archive. Replay rejects consumers whose baseline is still
		// open, so report the resumable progress as success and let a later
		// pass continue the scan.
		stillNeedsFull, err := vf.Reconciler.NeedsFullReconcile(ctx)
		if err != nil {
			return visual.WorkerResult{}, err
		}
		if stillNeedsFull {
			return visual.WorkerResult{PageLimitReached: result.PageLimitReached && result.ActiveClaims == 0}, nil
		}
	}
	result, err := vf.Reconciler.Replay(ctx)
	if err != nil {
		return visual.WorkerResult{}, err
	}
	var worked visual.WorkerResult
	if len(result.Work) > 0 {
		worked, err = vf.Worker.Run(ctx, result.Work)
		if err != nil {
			return worked, err
		}
	}
	if result.PageLimitReached {
		worked.PageLimitReached = result.ActiveClaims == 0
		return worked, nil
	}
	status, err := vf.Reconciler.Status(ctx, visual.ProviderUsage{}, false, false)
	if err != nil {
		return visual.WorkerResult{}, err
	}
	_, builtin := vf.Provider.(*visual.BuiltinProvider)
	converged := status.Retryable == 0 && status.Converged == status.ConvergenceTotal
	if builtin && !converged {
		active, activeErr := vf.Archive.ActiveVisualGeneration(ctx)
		if activeErr != nil && !errors.Is(activeErr, sql.ErrNoRows) {
			return visual.WorkerResult{}, activeErr
		}
		converged = (activeErr == nil && active.ID == vf.Generation.ID) || (errors.Is(activeErr, sql.ErrNoRows) && status.Current > 0)
	}
	if status.ReconciliationComplete && status.JournalLag == 0 && status.ActiveLeases == 0 &&
		status.Stale == 0 && converged {
		if _, err := vf.Reconciler.Activate(ctx); err != nil {
			return visual.WorkerResult{}, err
		}
		return worked, cleanupRetiredVisualGenerations(ctx, vf)
	}
	return worked, nil
}

// cleanupRetiredVisualGenerations deletes retired generations' backend
// vectors and unregisters their journal consumers. Leaving either behind
// would accumulate unreachable vectors and pin journal pruning forever.
// Targets are re-derived from the store rather than taken from the
// activation swap, so a transient cleanup failure is retried on the next
// pass instead of permanently orphaning an already-retired generation.
func cleanupRetiredVisualGenerations(ctx context.Context, vf *visualFeatures) error {
	retired, err := vf.Archive.ListRetiredVisualGenerations(ctx)
	if err != nil {
		return err
	}
	for _, generation := range retired {
		tokens, err := vf.Archive.ListVisualGenerationTokens(ctx, generation.ID)
		if err != nil {
			return err
		}
		if len(tokens) > 0 {
			vectorTokens := make([]visual.VectorToken, len(tokens))
			for index, token := range tokens {
				vectorTokens[index] = visual.VectorToken(token)
			}
			if err := vf.Backend.DeleteTokens(ctx, vectorTokens); err != nil {
				return err
			}
			if err := vf.Archive.PurgeRetiredVisualGeneration(ctx, generation.ID); err != nil {
				return err
			}
		}
		consumerKey := "visual/" + generation.Fingerprint
		if _, err := vf.Archive.GetAttachmentChangeConsumer(ctx, consumerKey); err != nil {
			if errors.Is(err, store.ErrAttachmentChangeConsumerMissing) {
				continue
			}
			return err
		}
		if err := vf.Archive.UnregisterAttachmentChangeConsumer(ctx, consumerKey); err != nil {
			return err
		}
	}
	return nil
}

func cleanupObsoleteVisualVectors(ctx context.Context, vf *visualFeatures) error {
	// Drain every page: one bounded pass can park far more than a page of
	// obsolete tokens, and an installation without a schedule would never
	// revisit the leftovers. Each cleared token shrinks the ledger, so this
	// terminates.
	for {
		tokens, err := vf.Reconciler.ObsoleteTokens(ctx, 100)
		if err != nil {
			return err
		}
		if len(tokens) == 0 {
			return nil
		}
		for _, token := range tokens {
			if err := vf.Backend.DeleteTokens(ctx, []visual.VectorToken{visual.VectorToken(token)}); err != nil {
				return err
			}
			if err := vf.Reconciler.ClearObsoleteToken(ctx, token); err != nil {
				return err
			}
		}
	}
}

func runBuiltinVisualJob(ctx context.Context, vf *visualFeatures, builtin *visual.BuiltinProvider) error {
	if err := builtin.Connect(ctx); err != nil {
		return err
	}
	return runVisualOperation(ctx, vf, newOperationPassScope("scheduled:visual", operations.TriggerScheduled), func(ctx context.Context) (visual.WorkerResult, error) {
		if err := vf.Archive.ConsentVisualGeneration(ctx, vf.Generation.ID, vf.PolicyFingerprint); err != nil {
			return visual.WorkerResult{}, err
		}
		var total visual.WorkerResult
		for {
			result, err := runVisualOnce(ctx, vf)
			total.Attempted += result.Attempted
			total.Succeeded += result.Succeeded
			total.Failed += result.Failed
			total.Skipped += result.Skipped
			if err != nil || (result.Published == 0 && result.Terminal == 0 && !result.PageLimitReached) {
				return total, err
			}
		}
	})
}

func registerVisualJob(sched *scheduler.Scheduler, vf *visualFeatures, cfg *config.Config) error {
	if cfg == nil {
		return errors.New("configuration is unavailable")
	}
	runScheduled := func(ctx context.Context) error {
		generation, err := vf.Archive.GetVisualGeneration(ctx, vf.Generation.ID)
		if err != nil ||
			(generation.State != store.VisualGenerationBuilding && generation.State != store.VisualGenerationActive) {
			return err
		}
		if builtin, ok := vf.Provider.(*visual.BuiltinProvider); ok {
			err := runBuiltinVisualJob(ctx, vf, builtin)
			if generation.State == store.VisualGenerationBuilding && errors.Is(err, visual.ErrModelsMissing) {
				return nil
			}
			return err
		}
		// Consent (bound to the manifest in force) gates every scheduled
		// pass; before it is recorded the schedule is a silent no-op.
		if consentErr := requireVisualConsent(ctx, vf); consentErr != nil {
			return nil //nolint:nilerr // missing consent is an expected idle state, not a job failure
		}
		return runVisualPass(ctx, vf,
			newOperationPassScope("scheduled:visual", operations.TriggerScheduled))
	}
	if cfg.Vector.Multimodal.Schedule.RunAfterSync {
		sched.SetVisualPostSyncJob(runScheduled)
	}
	schedule := cfg.Vector.Multimodal.Schedule.Cron
	if _, builtin := vf.Provider.(*visual.BuiltinProvider); schedule == "" && !builtin {
		return nil
	}
	return sched.AddJob(scheduler.Job{Name: "multimodal-attachments", Schedule: schedule, Preemptible: true, Run: func(ctx context.Context) error {
		return runScheduled(ctx)
	}})
}

// checkVectorIndexFreshness runs the same generation-vs-configured
// fingerprint check the query path uses (vector.ResolveActiveForFingerprint)
// once init completes, so the daemon's reported status reflects a stale
// index instead of claiming "ready" while every vector search 503s with
// index_stale. Only ErrIndexStale flips the status: a still-building or
// not-yet-configured index (ErrIndexBuilding/ErrNotEnabled) and transient
// backend errors leave the freshly-installed "ready" status untouched, since
// those are not the "index does not match the configured embedding settings" failure this
// status exists to expose.
func checkVectorIndexFreshness(ctx context.Context, apiServer *api.Server, vf *vectorFeatures, logger *slog.Logger) {
	_, err := resolveActiveGeneration(ctx, vf.Backend, vf.Cfg.GenerationFingerprint())
	if !errors.Is(err, vector.ErrIndexStale) {
		return
	}
	detail := apiServer.MarkVectorIndexStale(ctx, err)
	repairLogger(logger).Warn("vector index does not match configured embedding settings; vector search unavailable",
		"error", err, "detail", detail)
}

// restartVectorFingerprint computes the text index fingerprint after a restart.
func restartVectorFingerprint(s *store.Store, state *invocation) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		cfg := state.cfg
		snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
		if err != nil {
			return "", err
		}
		loaded, err := cfg.ReloadConfigFile(snapshot)
		if err != nil {
			return "", err
		}
		if !loaded.Vector.Enabled {
			return "", vector.ErrNotEnabled
		}
		resolved, err := resolvedVectorConfig(ctx, s, loaded.Vector)
		if err != nil {
			return "", err
		}
		return resolved.GenerationFingerprint(), nil
	}
}

// embedScopeDriftDetail is the operator-facing explanation for a latched
// scope-drift stale: what changed and how to recover.
func embedScopeDriftDetail(resolved, initialized vector.BuildScope) string {
	return fmt.Sprintf(
		"the configured embedding scope now resolves to %q but vector search was initialized with %q; restart the daemon to reinitialize, then run `msgvault embeddings build --full-rebuild` if the new scope is intended",
		resolved.Fingerprint(), initialized.Fingerprint())
}

// embedScopeDriftCheck is the daemon's preflight scope-drift check: it
// re-resolves the durable account configuration against the open store and
// reports a stale-latching detail when the scope has drifted OR become
// deterministically unresolvable (a configured account removed or
// ambiguous). Transient resolution failures (a busy database) pass through
// as errors so the preflight logs and retries them instead of latching.
func embedScopeDriftCheck(s *store.Store, initialized vector.BuildScope, state *invocation) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		resolved, err := configuredEmbedBuildScope(ctx, s, state)
		if errors.Is(err, vector.ErrScopeUnresolvable) {
			return err.Error() + "; fix [vector.embed.scope] accounts and restart the daemon", nil
		}
		if err != nil {
			return "", err
		}
		if resolved.Fingerprint() == initialized.Fingerprint() {
			return "", nil
		}
		return embedScopeDriftDetail(resolved, initialized), nil
	}
}

// registerEmbedJob wires the embed worker into the scheduler (cron-driven
// plus optional post-sync hook). Extracted from runServe so the background
// vector init can register it once the backend is ready.
type embedJobRegistrar interface {
	SetEmbedJob(job *scheduler.EmbedJob, schedule string, runAfterSync bool) error
}

func registerEmbedJob(sched embedJobRegistrar, vf *vectorFeatures, s *store.Store, apiServer *api.Server, cfg *config.Config, logger *slog.Logger) error {
	if cfg == nil {
		return errors.New("configuration is unavailable")
	}
	embedJob := newSchedulerEmbedJob(vf, s, logger)
	scopeState := &invocation{cfg: cfg}
	embedJob.ResolveBuildScope = func(ctx context.Context) (vector.BuildScope, error) {
		return configuredEmbedBuildScope(ctx, s, scopeState)
	}
	// Scope drift also has to reach searchers, not just the log: the
	// installed components still match the active generation's
	// fingerprint, so without this latch the API keeps reporting
	// "ready" while serving the wrongly-scoped index. Tests may register
	// without an API server.
	if apiServer != nil {
		embedJob.OnScopeDrift = apiServer.SetVectorScopeDrift
	}
	schedule := cfg.Vector.Embed.Schedule.Cron
	if err := sched.SetEmbedJob(embedJob, schedule, cfg.Vector.Embed.Schedule.RunAfterSync); err != nil {
		return fmt.Errorf("register embed job: %w", err)
	}
	repairLogger(logger).Info("embed scheduled",
		"cron", schedule,
		"run_after_sync", cfg.Vector.Embed.Schedule.RunAfterSync,
	)
	return nil
}

func newSchedulerEmbedJob(vf *vectorFeatures, s *store.Store, logger *slog.Logger) *scheduler.EmbedJob {
	return &scheduler.EmbedJob{
		Worker:      vf.Runner,
		Backend:     vf.Backend,
		Store:       s,
		Convergence: vf.Convergence,
		SequenceBoundActivation: vf.Cfg.Embeddings.EffectiveAPIFormat() ==
			vector.APIFormatVoyageContextual,
		Fingerprint:      vf.Cfg.GenerationFingerprint(),
		RequestTimeout:   vf.Cfg.Embeddings.Timeout,
		BatchSize:        vf.Cfg.Embeddings.BatchSize,
		BackstopInterval: vf.Cfg.Embed.BackstopInterval,
		BuildScope:       vf.Cfg.Embed.Scope.BuildScope(),
		Log:              repairLogger(logger),
	}
}

func publishEmbeddingStatus(ctx context.Context, s *store.Store, apiServer *api.Server, vf *vectorFeatures) {
	status := embeddingStatusSource{st: s, backend: vf.Backend, cfg: vf.Cfg, coverage: newEmbeddingCoverageCache(ctx, nil)}
	apiServer.SetEmbeddingStatus(status.read, vf.Cfg.Embeddings.ETAWindow)
}

func publishTextVectorFeatures(ctx context.Context, s *store.Store, apiServer *api.Server, sched *scheduler.Scheduler, vf *vectorFeatures, state *invocation) error {
	logger := state.logger
	publishEmbeddingStatus(ctx, s, apiServer, vf)
	apiServer.SetVectorFeatures(
		vf.HybridEngine, vf.PersonSearchEngine, vf.Backend, vf.Cfg,
	)
	// Preflight drift detection: vector-search requests re-resolve the
	// durable account scope (throttled) so drift latches index_stale
	// even on daemons whose embed job never runs (empty cron,
	// run_after_sync=false). The embed job's own per-run check remains
	// the detection path for scheduled embeds.
	apiServer.SetVectorScopeCheck(embedScopeDriftCheck(s, vf.Cfg.Embed.Scope.BuildScope(), state))
	apiServer.SetVectorRestartFingerprint(restartVectorFingerprint(s, state))
	checkVectorIndexFreshness(ctx, apiServer, vf, logger)
	return registerEmbedJob(sched, vf, s, apiServer, state.cfg, logger)
}
