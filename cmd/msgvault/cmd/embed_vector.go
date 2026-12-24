//go:build sqlite_vec || pgvector

package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/pgvector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func runEmbed(cmd *cobra.Command) error {
	return runEmbedWithOptions(cmd, managedEmbedOptions{fullRebuild: embedFullRebuild, yes: embedYes, backstop: embedBackstop, accounts: embedAccounts, collections: embedCollections})
}

func runEmbedWithOptions(cmd *cobra.Command, opts managedEmbedOptions) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	configCopy := *state.cfg
	stateCopy := *state
	stateCopy.cfg = &configCopy
	state = &stateCopy
	cfg := state.cfg
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	errOut := cmd.ErrOrStderr()
	if opts.yield == nil {
		release, err := acquireDirectSQLiteWriteLock(ctx, cfg, state)
		if err != nil {
			return err
		}
		defer release()
	}

	s, err := store.OpenContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return fmt.Errorf("open main db: %w", err)
	}
	defer func() { _ = s.Close() }()

	// Older archives need the full upgrade to add embed_gen before vector access.
	if err := s.InitSchemaUnlessCurrentContext(ctx); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}

	if err := initializeConversationPolicy(ctx, s, cfg, time.Now()); err != nil {
		return err
	}
	// Resolve the account dimension of the build scope before anything
	// derives a fingerprint or coverage predicate from the config: the
	// --account/--collection flags (or [vector.embed.scope] accounts)
	// become source IDs here, and unknown identifiers fail the run loudly
	// rather than silently widening the embedded corpus.
	if err := resolveEmbedScopeSourceIDsFor(ctx, s, state, opts.accounts, opts.collections); err != nil {
		return err
	}
	scope := cfg.Vector.Embed.Scope.BuildScope()
	if err := checkRebuildScope(ctx, s, scope, opts); err != nil {
		return err
	}
	var scopedSources []*store.Source
	if opts.yield != nil {
		for _, id := range cfg.Vector.Embed.Scope.SourceIDs {
			source, err := s.GetSourceByIDContext(ctx, id)
			if err != nil {
				return fmt.Errorf("read embedding scope source: %w", err)
			}
			scopedSources = append(scopedSources, source)
		}
	}

	cfg.Vector, err = resolveLocalVectorConfig(ctx, cfg.Vector)
	if err != nil {
		return err
	}

	var (
		backend   vector.Backend
		vectorsDB *sql.DB
		closeFn   func() error
		rebind    func(string) string
		// lastModifiedExpr is the dialect-correct SELECT expression for the
		// embed worker's last_modified CAS token. SQLite needs CAST(... AS
		// TEXT) to defeat go-sqlite3's DATETIME→time.Time coercion (which
		// would break round-trip equality); PG uses the bare column.
		lastModifiedExpr = "CAST(m.last_modified AS TEXT)"
	)
	if s.IsPostgreSQL() {
		// pgvector embeddings live in the same Postgres database as
		// messages — no separate vectors.db. The queue/worker layer is
		// dialect-aware via rebind, so the build pipeline runs directly
		// against pgx.
		pgb, err := pgvector.Open(ctx, pgvector.Options{
			PolicyStore:   s,
			DB:            s.DB(),
			Dimension:     cfg.Vector.Embeddings.Dimension,
			BuildScope:    cfg.Vector.Embed.Scope.BuildScope(),
			SkipExtension: cfg.Vector.SkipExtensionCreate,
		})
		if err != nil {
			return fmt.Errorf("open pgvector backend: %w", err)
		}
		backend = pgb
		vectorsDB = pgb.DB()
		closeFn = pgb.Close
		rebind = (&store.PostgreSQLDialect{}).Rebind
		lastModifiedExpr = "m.last_modified"
	} else {
		if err := sqlitevec.RegisterExtension(); err != nil {
			return fmt.Errorf("register sqlite-vec: %w", err)
		}
		vecPath := cfg.Vector.DBPath
		if vecPath == "" {
			vecPath = filepath.Join(cfg.Data.DataDir, "vectors.db")
		}
		sb, err := sqlitevec.Open(ctx, sqlitevec.Options{
			PolicyStore:     s,
			Path:            vecPath,
			MainPath:        cfg.DatabaseDSN(),
			Dimension:       cfg.Vector.Embeddings.Dimension,
			MainDB:          s.DB(),
			BuildScope:      cfg.Vector.Embed.Scope.BuildScope(),
			ANNOversample:   cfg.Vector.Search.ANNOversample,
			ANNNProbe:       cfg.Vector.Search.ANNNProbe,
			AcceleratorMode: cfg.Vector.Search.SQLiteAccelerator,
		})
		if err != nil {
			return fmt.Errorf("open vectors.db: %w", err)
		}
		backend = sb
		vectorsDB = sb.DB()
		closeFn = sb.Close
	}
	defer func() { _ = closeFn() }()
	if before := api.BeforeGeneration(ctx); before != nil {
		// Account families may have gained sources while a staged build
		// waited for the operation gate. Compare the scope the worker will use.
		approved, ok := api.PublishedVectorConfig(ctx)
		if !ok || approved.Embed.Scope.BuildScope().Fingerprint() != cfg.Vector.Embed.Scope.BuildScope().Fingerprint() {
			return errors.New("embedding scope changed while waiting to build; review setup again")
		}
		if err := before(ctx, backend); err != nil {
			return err
		}
	}

	genOpts := embedGenerationOpts{
		FullRebuild:   opts.fullRebuild,
		SetupIfNeeded: opts.setupIfNeeded,
		Model:         cfg.Vector.Embeddings.Model,
		Dimension:     cfg.Vector.Embeddings.Dimension,
		Fingerprint:   cfg.Vector.GenerationFingerprint(),
		Confirm:       func(prompt string) bool { return opts.yes || confirmEmbed(cmd, prompt) },
		Stderr:        errOut,
	}
	gen, rebuildInProgress, err := pickEmbedGeneration(ctx, backend, genOpts)
	if err != nil {
		return err
	}

	// "Pending" is now the count of live messages still needing work for
	// this generation (embed_gen <> gen), read from the main DB coverage
	// rather than a queue table.
	if !scope.IsEmpty() {
		_, _ = fmt.Fprintf(errOut, "Embedding scope: %s\n", scope.Fingerprint())
	}
	live, _, _, missing, err := s.CoverageCountsScoped(ctx, int64(gen), scope.MessageTypes, scope.SourceIDs)
	if err != nil {
		return fmt.Errorf("coverage counts: %w", err)
	}
	if len(scope.SourceIDs) > 0 && live == 0 {
		if rebuildInProgress {
			// Draining a build whose scope matches nothing would reach
			// remaining == 0 immediately and activate an EMPTY generation,
			// auto-retiring the currently active index (on pgvector that
			// deletes its embeddings). An existing-but-unsynced account is
			// the likely cause, so refuse instead of destroying a working
			// index behind a stderr notice.
			return fmt.Errorf("embedding scope %s matched 0 live messages; activating generation %d would replace the current index with an empty one — sync the scoped account(s) first, or retire the building generation (msgvault embeddings retire %d) and fix [vector.embed.scope]/--account/--collection", scope.Fingerprint(), gen, gen)
		}
		_, _ = fmt.Fprintln(errOut, "Embedding scope matched 0 live messages.")
	}
	totalPending := int(missing)
	personConfigSource := currentSemanticPersonVectorConfigSource(state)
	if api.ExplicitVectorConfig(ctx) {
		liveSource := personConfigSource
		personConfigSource = func() (vector.Config, error) {
			live, err := liveSource()
			if err == nil {
				live.Embeddings = cfg.Vector.Embeddings
			}
			return live, err
		}
	}
	personGate := vector.NewPinnedExactSemanticPersonEmbeddingGate(cfg.Vector, personConfigSource, s)
	credentialSnapshot, err := providercredentials.Read(cfg.TokensDir())
	if err != nil {
		return fmt.Errorf("load provider credentials: %w", err)
	}
	lookup := opts.lookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	embeddingAPIKey, err := resolveTextEmbeddingCredentialWithLookup(credentialSnapshot, cfg.Vector, lookup)
	if err != nil {
		return fmt.Errorf("resolve text embedding credential: %w", err)
	}

	runtime, err := newEmbeddingRuntime(cfg.Vector, embeddingRuntimeDeps{
		Backend: backend, VectorsDB: vectorsDB, MainDB: s.DB(), Store: s,
		Rebind: rebind, LastModifiedExpr: lastModifiedExpr,
		TotalPending: totalPending,
		Progress:     newProgressPrinter(errOut, totalPending, cfg.Vector.Embeddings.ETAWindow),
		PersonGate:   personGate,
		APIKey:       embeddingAPIKey,
		Log:          state.logger,
	})
	if err != nil {
		return fmt.Errorf("configure embedding runtime: %w", err)
	}

	var res embed.RunResult
	yielded := false
	for {
		passCtx := ctx
		stop := func() {}
		if opts.passContext != nil {
			passCtx, stop = opts.passContext(ctx)
		}
		pass, passErr := runEmbeddingPasses(passCtx, runtime.Runner, gen, opts.backstop,
			cfg.Vector.Embeddings.EffectiveAPIFormat(), errOut)
		preempted := jobctx.PreemptionRequested(passCtx)
		stop()
		res.Claimed += pass.Claimed
		res.Succeeded += pass.Succeeded
		res.Failed += pass.Failed
		res.Truncated += pass.Truncated
		if passErr != nil {
			return fmt.Errorf("embed run: %w", passErr)
		}
		if !preempted {
			break
		}
		if err := opts.yield(); err != nil {
			return err
		}
		for _, original := range scopedSources {
			current, err := s.GetSourceByIDContext(ctx, original.ID)
			if errors.Is(err, store.ErrSourceNotFound) {
				return fmt.Errorf("embedding scope changed while the build was paused: account %q was removed", original.Identifier)
			}
			if err != nil {
				return fmt.Errorf("check embedding scope after pause: %w", err)
			}
			if current.SourceType != original.SourceType || current.Identifier != original.Identifier {
				return fmt.Errorf("embedding scope changed while the build was paused: account %q was replaced", original.Identifier)
			}
		}
		yielded = true
		// A sync may have changed a message below the forward watermark.
		opts.backstop = true
	}
	_, _ = fmt.Fprintf(out, "Scanned: %d, succeeded: %d, failed: %d, truncated: %d\n",
		res.Claimed, res.Succeeded, res.Failed, res.Truncated)

	// Activation is a function of the generation's final coverage, not
	// of the cumulative retry counter — transient failures that the
	// worker later recovers from must not block activation, and an
	// active generation must not be re-activated.
	if rebuildInProgress {
		activated := false
		if yielded {
			active, activeErr := backend.ActiveGeneration(ctx)
			if activeErr == nil && active.ID == gen {
				coverage, err := runtime.Convergence.CheckConvergence(ctx, gen)
				if err != nil {
					return fmt.Errorf("check generation convergence: %w", err)
				}
				if !coverage.Complete() {
					return convergenceError(gen, coverage)
				}
				activated = true
			}
			if activeErr != nil && !errors.Is(activeErr, vector.ErrNoActiveGeneration) {
				return fmt.Errorf("read active generation: %w", activeErr)
			}
		}
		if !activated {
			activated, err = activateBuiltGeneration(ctx, backend, runtime.Convergence, gen,
				cfg.Vector.Embeddings.EffectiveAPIFormat(), out, errOut, opts.setupIfNeeded)
			if err != nil {
				return err
			}
		}
		if activated && (len(opts.accounts) > 0 || len(opts.collections) > 0) {
			_, _ = fmt.Fprintln(errOut, "This active generation was scoped with --account/--collection. To keep it usable after a daemon restart, add equivalent accounts to [vector.embed.scope] in config.toml and restart the daemon; otherwise vector search reports index_stale.")
		}
	}
	return nil
}

func runEmbeddingPasses(
	ctx context.Context,
	runner scheduler.EmbedRunner,
	gen vector.GenerationID,
	backstop bool,
	apiFormat vector.EmbeddingAPIFormat,
	stderr io.Writer,
) (embed.RunResult, error) {
	var total embed.RunResult
	first := true
	for {
		var pass embed.RunResult
		var err error
		phase := "forward"
		if first && backstop {
			phase = "backstop"
		}
		scope := operations.PassScope{
			Key:     fmt.Sprintf("cli:%s:g:%d:%s", uuid.NewString(), gen, phase),
			Trigger: operations.TriggerManual, StartedAt: time.Now().UTC(),
		}
		if first && backstop {
			pass, err = runner.RunBackstop(ctx, gen, scope)
		} else {
			pass, err = runner.RunOnce(ctx, gen, scope)
		}
		if generationErr, ok := errors.AsType[*embed.GenerationRunError](err); ok {
			if generationErr.Person != nil {
				_, _ = fmt.Fprintf(stderr, "Person embedding run failed: %v\n", generationErr.Person)
			}
			err = generationErr.Message
		}
		if err != nil {
			return total, err
		}
		first = false
		total.Claimed += pass.Claimed
		total.Succeeded += pass.Succeeded
		total.Failed += pass.Failed
		total.Truncated += pass.Truncated
		total.Contextual = pass.Contextual
		if jobctx.PreemptionRequested(ctx) || apiFormat != vector.APIFormatVoyageContextual || pass.Contextual == nil || pass.Contextual.Converged {
			return total, nil
		}
		if pass.Claimed == 0 && pass.Succeeded == 0 && pass.Failed == 0 && pass.Truncated == 0 {
			return total, errors.New("contextual embed run made no progress before convergence")
		}
	}
}

func activateBuiltGeneration(
	ctx context.Context,
	backend vector.Backend,
	checker scheduler.ConvergenceChecker,
	gen vector.GenerationID,
	apiFormat vector.EmbeddingAPIFormat,
	stdout io.Writer,
	stderr io.Writer,
	strict bool,
) (bool, error) {
	state, err := checker.CheckConvergence(ctx, gen)
	if err != nil {
		return false, fmt.Errorf("check generation convergence: %w", err)
	}
	if !state.Complete() {
		var incomplete error
		if apiFormat.PerMessage() && state.PersonCoverageComplete {
			incomplete = errors.New(strings.TrimSpace(remainingCoverageHint(gen, state.MessageCoverageMissing)))
		} else {
			incomplete = convergenceError(gen, state)
		}
		if strict {
			return false, incomplete
		}
		_, _ = fmt.Fprintln(stderr, incomplete)
		return false, nil
	}
	if before := api.BeforeActivation(ctx); before != nil {
		if err := before(ctx); err != nil {
			return false, err
		}
	}
	if apiFormat.PerMessage() {
		if err := backend.ActivateGeneration(ctx, gen, false); err != nil {
			return false, fmt.Errorf("activate generation: %w", err)
		}
		_, _ = fmt.Fprintf(stdout, "Generation %d activated.\n", gen)
		return true, nil
	}
	activator, ok := backend.(vector.ConvergedGenerationActivator)
	if !ok {
		return false, errors.New("contextual backend lacks sequence-bound activation")
	}
	if err := activator.ActivateGenerationIfConverged(ctx, gen, state.LatestJournalSequence); err != nil {
		return false, fmt.Errorf("activate generation: %w", err)
	}
	_, _ = fmt.Fprintf(stdout, "Generation %d activated.\n", gen)
	return true, nil
}

func checkRebuildScope(ctx context.Context, s *store.Store, scope vector.BuildScope, opts managedEmbedOptions) error {
	if !opts.fullRebuild || len(scope.SourceIDs) == 0 {
		return nil
	}
	live, _, _, _, err := s.CoverageCountsScoped(ctx, 0, scope.MessageTypes, scope.SourceIDs) //nolint:dogsled // Only the live count matters before a generation exists.
	if err != nil {
		return fmt.Errorf("coverage counts: %w", err)
	}
	if live == 0 {
		return fmt.Errorf("embedding scope %s matched 0 live messages; sync the scoped accounts first or change --account, --collection, or [vector.embed.scope]", scope.Fingerprint())
	}
	return nil
}

// embedGenerationOpts bundles the inputs pickEmbedGeneration needs.
// Externalized so tests can drive the logic without the command-line
// globals.
type embedGenerationOpts struct {
	FullRebuild   bool
	SetupIfNeeded bool
	Model         string
	Dimension     int
	Fingerprint   string // must equal Model:Dimension
	// Confirm is only called when FullRebuild is true. Returns
	// true if the user agreed to proceed.
	Confirm func(prompt string) bool
	Stderr  io.Writer
}

func (opts embedGenerationOpts) checkBuildingGeneration(building *vector.Generation) error {
	replacing := building != nil && building.Fingerprint != opts.Fingerprint
	if replacing {
		if err := refuseNewerBuilding(building); err != nil {
			return fmt.Errorf("in-progress rebuild has fingerprint=%q, config has %q — %w", building.Fingerprint, opts.Fingerprint, err)
		}
	}
	if opts.FullRebuild && opts.Confirm != nil {
		prompt := "Start a full rebuild? "
		if replacing {
			prompt = "Discard the unfinished index and start a full rebuild? "
		}
		if !opts.Confirm(prompt + "Any active index stays available until the rebuild finishes. ") {
			return errors.New("aborted")
		}
	}
	return nil
}

// pickEmbedGeneration resolves which generation this embed run
// should target. Returns (gen, rebuildInProgress, err):
//
//   - FullRebuild: after confirmation, resume a matching build or
//     replace an unfinished build with a known policy.
//   - default mode with a building generation matching the configured
//     fingerprint: resume it. Building takes precedence over active so
//     that an in-flight rebuild for the configured embedding settings gets drained
//     to completion before the next activation, even if a stale active
//     generation from a different model still exists.
//   - default mode with no matching building but an active generation
//     matching the configured fingerprint: target the active one
//     (incremental top-up).
//   - default mode with a building generation whose fingerprint
//     differs from the config: error — activating it would silently
//     swap models. The user must explicitly rebuild or
//     change config.
//   - otherwise: error with a hint to use --full-rebuild.
//
// rebuildInProgress is true whenever the target is a building
// generation; activation is considered only in that case.
func pickEmbedGeneration(ctx context.Context, backend vector.Backend, opts embedGenerationOpts) (vector.GenerationID, bool, error) {
	// Check building first. The order here matters in two directions:
	//
	//  1. A matching in-flight rebuild gets drained even if an
	//     (older / stale) active generation also exists — otherwise
	//     `msgvault embeddings build` would top up the active index forever and
	//     leave the new build stranded in `building`.
	//
	//  2. An incremental run rejects a mismatched build,
	//     regardless of whether an active generation matches the
	//     config. If we deferred to the active path on a config-match
	//     here, the user could keep embedding into an active index
	//     while the wrong-model build sat unfinished and untouched
	//     beside it.
	building, bErr := backend.BuildingGeneration(ctx)
	if bErr != nil {
		return 0, false, fmt.Errorf("lookup building generation: %w", bErr)
	}
	serving, err := setupActiveGeneration(ctx, backend, opts.Fingerprint)
	if err != nil {
		return 0, false, err
	}
	if err := opts.checkBuildingGeneration(building); err != nil {
		return 0, false, err
	}
	if building != nil {
		if building.Fingerprint == opts.Fingerprint {
			// Resume the matching build. Under scan-and-fill there is no
			// seed pass to re-run on resume — the worker discovers work by
			// scanning messages.embed_gen, so a crash before any embedding
			// simply leaves the whole corpus needing work. If the build was
			// already activated by a concurrent actor, the worker's scan is
			// still harmless (covered rows are skipped) and the subsequent
			// activation gate will report it is not building.
			_, _ = fmt.Fprintf(opts.Stderr, "Resuming building generation %d (%s).\n",
				building.ID, building.Fingerprint)
			return building.ID, true, nil
		}
		if !opts.SetupIfNeeded && !opts.FullRebuild {
			advice := "run msgvault embeddings build --full-rebuild to replace the unfinished index"
			if serving != nil && serving.Fingerprint == opts.Fingerprint {
				advice = fmt.Sprintf("run msgvault embeddings retire %d to keep using the active index", building.ID)
			}
			return 0, false, fmt.Errorf("in-progress rebuild has fingerprint=%q, config has %q — to resume, restore the original model and rerun with the same --account or --collection flags or [vector.embed.scope] settings. Otherwise, %s", building.Fingerprint, opts.Fingerprint, advice)
		}
		if err := backend.RetireGeneration(ctx, building.ID, false); err != nil {
			return 0, false, fmt.Errorf("retire unfinished generation: %w", err)
		}
		_, _ = fmt.Fprintf(opts.Stderr, "Discarded unfinished generation %d (%s).\n", building.ID, building.Fingerprint)
	}

	if opts.FullRebuild {
		gen, err := backend.CreateGeneration(ctx, opts.Model, opts.Dimension, opts.Fingerprint)
		if err != nil {
			return 0, false, fmt.Errorf("create generation: %w", err)
		}
		_, _ = fmt.Fprintf(opts.Stderr, "Building generation %d (%s).\n",
			gen, opts.Fingerprint)
		return gen, true, nil
	}
	active, err := vector.ResolveActiveForFingerprint(ctx, backend, opts.Fingerprint)
	if opts.SetupIfNeeded && (errors.Is(err, vector.ErrIndexStale) || errors.Is(err, vector.ErrNotEnabled)) {
		opts.FullRebuild = true
		return pickEmbedGeneration(ctx, backend, opts)
	}
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(opts.Stderr, "Using active generation %d (%s).\n", active.ID, active.Fingerprint)
		return active.ID, false, nil
	case errors.Is(err, vector.ErrIndexBuilding):
		// Building row vanished between our BuildingGeneration call
		// and ResolveActive's lookup (e.g. concurrent activation).
		// Surface the underlying sentinel so the caller can hint at
		// --full-rebuild.
		return 0, false, fmt.Errorf("resolve active generation: %w (hint: run with --full-rebuild to start)", err)
	default:
		return 0, false, fmt.Errorf("resolve active generation: %w (hint: run with --full-rebuild to start)", err)
	}
}

// newProgressPrinter returns an embed.Worker Progress callback that
// emits a rate-limited one-line summary to w. Rate limit is ~2s to
// keep stderr quiet on fast backends (ANE sustains ~500 msg/s at
// batch=100, which would be 5 updates/sec unthrottled). total is the
// pending snapshot at run start; zero disables ETA/percent.
// windowSize controls how many recent batches are used for the
// windowed rate estimate shown in the "(last K)" annotation.
func newProgressPrinter(w io.Writer, total int, windowSize int) func(embed.ProgressReport) {
	return newProgressPrinterWithMinInterval(w, total, windowSize, 2*time.Second)
}

func newProgressPrinterWithMinInterval(w io.Writer, total int, windowSize int, minInterval time.Duration) func(embed.ProgressReport) {
	var lastPrint time.Time
	window := vector.NewEmbeddingRateWindow(windowSize)
	return func(p embed.ProgressReport) {
		// Always feed the window — including events the throttle is
		// about to suppress. Otherwise a fast downshift drain (where
		// each singleton report arrives much faster than the 2s
		// throttle) would leak almost all of its samples and the
		// "(last K)" annotation would never reflect drain throughput.
		window.Add(p.BatchMsgs, p.BatchElapsed)

		now := time.Now()
		if now.Sub(lastPrint) < minInterval {
			return
		}
		lastPrint = now

		windowedRate := window.Rate()
		samples := window.Samples()

		msPerMsg := float64(p.BatchElapsed.Milliseconds()) / float64(max1(p.BatchMsgs))
		usPerChar := float64(p.BatchElapsed.Microseconds()) / float64(max1(p.BatchChars))

		if total > 0 && windowedRate > 0 {
			remaining := max(total-p.Done, 0)
			eta := time.Duration(float64(remaining)/windowedRate) * time.Second
			pct := 100 * float64(p.Done) / float64(total)
			_, _ = fmt.Fprintf(w,
				"progress: %d/%d (%.1f%%) — %.0f msg/s (last %d), %.1f ms/msg, %.2f µs/char, ETA %s\n",
				p.Done, total, pct, windowedRate, samples, msPerMsg, usPerChar, formatETA(eta))
		} else {
			_, _ = fmt.Fprintf(w,
				"progress: %d embedded — %.0f msg/s (last %d), %.1f ms/msg, %.2f µs/char\n",
				p.Done, windowedRate, samples, msPerMsg, usPerChar)
		}
	}
}

// max1 floors a denominator at 1 so per-unit averages never divide by
// zero on the rare empty or single-char batch.
func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}
