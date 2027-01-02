//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

const listIDSchemaRequiredErrorText = "List-Id filter requires messages.list_id; open the archive with a writable msgvault version first"

// Compile-time check that *Backend satisfies the vector.Backend interface.
var _ vector.Backend = (*Backend)(nil)
var _ vector.ChunkScoringBackend = (*Backend)(nil)
var _ vector.FilteredCoverageBackend = (*Backend)(nil)
var _ vector.ConvergedGenerationActivator = (*Backend)(nil)
var _ vector.OrphanEmbeddingPruner = (*Backend)(nil)
var _ vector.IneligibleEmbeddingPruner = (*Backend)(nil)

// Options configures how Open establishes a Backend.
type Options struct {
	// PolicyStore is the authoritative archive; nil is only for archive-free fixtures.
	PolicyStore *store.Store
	Path        string
	MainPath    string            // filesystem path to msgvault.db; required for FusedSearch
	Dimension   int               // default dimension for EnsureVectorTable at open
	MainDB      *sql.DB           // handle to the main msgvault.db
	BuildScope  vector.BuildScope // empty means full corpus
	// ReadOnly indicates the main DB handle (MainDB) was opened read-only
	// — e.g. the MCP server's store.OpenReadOnly (_query_only=true). When
	// set, Open SKIPS BackfillEmbedGenForUpgrade, which would otherwise
	// WRITE messages.embed_gen + applied_migrations through the read-only
	// main handle and fail. This mirrors pgvector.Options.SkipMigrate's
	// read-only guard. Migrate still runs unless MetadataReadOnly also requests
	// a query-only vectors.db handle.
	ReadOnly bool
	// MetadataReadOnly opens existing vectors.db with query-only SQL and skips all writes.
	MetadataReadOnly bool
	// ExistingOnly opens writable storage with mode=rw, forbidding file creation.
	ExistingOnly bool
	// ANNWorkCeiling bounds rows considered by one accelerated search. Zero
	// selects the production default. Requests above the ceiling use exact
	// search so it does not cap the number of requested results.
	ANNWorkCeiling  int
	ANNOversample   int
	ANNNProbe       int
	AcceleratorMode string
}

// Backend implements vector.Backend and vector.FusingBackend against a
// SQLite database with the sqlite-vec extension.
type Backend struct {
	policyStore *store.Store
	db          *sql.DB // handle to vectors.db
	mainDB      *sql.DB // handle to msgvault.db
	path        string  // filesystem path to vectors.db
	mainPath    string  // filesystem path to msgvault.db (for ATTACH)
	dim         int
	scope       vector.BuildScope
	// readOnly is true when mainDB was opened read-only (MCP). The
	// one-time upgrade backfill self-guards on it so it never writes
	// through the read-only main handle. See Options.ReadOnly.
	readOnly bool
	// vec1Version is resolved once at open. Search eligibility compares this
	// bounded value with accelerator metadata instead of querying extension
	// state on every request.
	vec1Version     string
	annWorkCeiling  int
	annOversample   int
	annNProbe       int
	acceleratorMode string
	// exactFilterVectorThreshold bounds the filtered population served by the
	// exact-filter accelerator path; larger filtered populations run on the
	// ANN accelerator. Open applies the production default; tests lower it so
	// ANN-under-filter coverage does not need 32k-vector corpora.
	exactFilterVectorThreshold int
	// maxVec0KNN overrides the sqlite-vec vec0 KNN chunk cap (production
	// default maxVec0KNN = 4096) in tests so fallback paths past the cap can be
	// exercised without seeding thousands of vectors.
	maxVec0KNN int
}

func (b *Backend) vec0KNNLimit() int {
	if b.maxVec0KNN > 0 {
		return b.maxVec0KNN
	}
	return maxVec0KNN
}

// Open opens vectors.db, runs migrations, and retains the main database
// handle for seed queries. Caller must call Close.
func Open(ctx context.Context, opts Options) (*Backend, error) {
	if err := RegisterExtension(); err != nil {
		return nil, err
	}
	dsn := opts.Path
	fsPath := opts.Path
	if opts.MetadataReadOnly {
		var err error
		dsn, fsPath, err = sqliteutil.QueryOnlyDSN(opts.Path)
		if err != nil {
			return nil, fmt.Errorf("resolve vectors.db: %w", err)
		}
		if _, err := os.Stat(fsPath); err != nil {
			return nil, fmt.Errorf("existing vectors.db required: %w", err)
		}
		opts.ReadOnly = true
	} else if opts.ExistingOnly {
		var err error
		dsn, fsPath, err = sqliteutil.ExistingReadWriteDSN(dsn)
		if err != nil {
			return nil, fmt.Errorf("resolve existing vectors.db: %w", err)
		}
	} else if dsn != "" && dsn != ":memory:" {
		var err error
		dsn, fsPath, err = sqliteutil.ResolveDSN(dsn)
		if err != nil {
			return nil, fmt.Errorf("resolve vectors.db: %w", err)
		}
	}
	db, err := sql.Open(DriverName(), dsn)
	if err != nil {
		return nil, fmt.Errorf("open vectors.db: %w", err)
	}
	if !opts.MetadataReadOnly {
		if err := Migrate(ctx, db, opts.Dimension); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate vectors.db: %w", err)
		}
	} else if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read vectors.db: %w", err)
	}
	vec1Version, err := installedVec1Version(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("inspect Vec1 extension: %w", err)
	}
	b := &Backend{
		db:              db,
		mainDB:          opts.MainDB,
		policyStore:     opts.PolicyStore,
		path:            fsPath,
		mainPath:        opts.MainPath,
		dim:             opts.Dimension,
		scope:           vector.NewBuildScope(opts.BuildScope.MessageTypes, opts.BuildScope.SourceIDs),
		readOnly:        opts.ReadOnly,
		vec1Version:     vec1Version,
		annWorkCeiling:  opts.ANNWorkCeiling,
		annOversample:   opts.ANNOversample,
		annNProbe:       opts.ANNNProbe,
		acceleratorMode: opts.AcceleratorMode,
	}
	if b.annWorkCeiling <= 0 {
		b.annWorkCeiling = 2000
	}
	if b.annOversample <= 0 {
		b.annOversample = vector.DefaultANNOversample
	}
	if b.annNProbe <= 0 {
		b.annNProbe = vector.DefaultANNNProbe
	}
	if b.acceleratorMode == "" {
		b.acceleratorMode = "auto"
	}
	if b.exactFilterVectorThreshold <= 0 {
		b.exactFilterVectorThreshold = defaultExactFilterVectorThreshold
	}
	// Orphaned-stamp reset (vectors.db-recreate safety): clear embed_gen for
	// any message whose stamp points to a generation id that no longer exists
	// in index_generations. This MUST run BEFORE BackfillEmbedGenForUpgrade so
	// a freshly recreated vectors.db (empty index_generations, ids restarting
	// at 1) cannot reuse an old gen id whose stale stamps would mask coverage.
	// Not ledger-guarded: a recreate can happen between any two process
	// starts, so it re-checks on every writable Open (cheap + idempotent).
	// Self-guards on b.mainDB == nil / b.readOnly exactly like the backfill.
	if err := b.resetOrphanedEmbedGen(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("reset orphaned embed_gen: %w", err)
	}
	// One-time upgrade backfill (Package A): stamp embed_gen for messages
	// already embedded under the active generation, so an upgraded v0.14–
	// v0.15 archive does not read as entirely missing and trigger a full
	// re-embed. Ledger-guarded, so it runs at most once. No-ops when the
	// main DB handle is absent (management commands), already applied, or
	// the main handle is read-only (MCP) — the backfill self-guards on
	// b.readOnly so it never WRITES through a query-only main handle. Migrate
	// above still ran: it only writes vectors.db, which is read-write here.
	if err := b.BackfillEmbedGenForUpgrade(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("embed_gen upgrade backfill: %w", err)
	}
	// Drop the dead pending_embeddings queue table now that the backfill has
	// consulted it: the backfill preserves the table's legacy
	// re-embed signal, then we drop it here. Gated to the writable path —
	// mirrors the backfill's own b.readOnly / b.mainDB guards — so a read-only
	// Open leaves the table (and its signal) for a later writable open. Skipped
	// when the main handle is absent (management commands) so a backend opened
	// without a writable main DB does not mutate vectors.db schema unexpectedly.
	// Idempotent.
	if b.mainDB != nil && !b.readOnly {
		if err := b.dropDeadPendingEmbeddings(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("drop dead pending_embeddings: %w", err)
		}
	}
	return b, nil
}

// Close releases the vectors.db handle.
func (b *Backend) Close() error { return b.db.Close() }

// WithBuildScope pins message coverage without reopening or closing shared storage.
func (b *Backend) WithBuildScope(scope vector.BuildScope) vector.Backend {
	next := *b
	next.scope = vector.NewBuildScope(scope.MessageTypes, scope.SourceIDs)
	return &next
}

// DB returns the underlying *sql.DB for vectors.db. Exposed for callers
// that need to share the pool (e.g. the embed worker's VectorsDB field).
func (b *Backend) DB() *sql.DB { return b.db }

func (b *Backend) EmbeddingCheckpoints() vector.EmbeddingCheckpoints {
	return vector.EmbeddingCheckpoints{DB: b.db, Rebind: func(query string) string { return query }}
}

// Path returns the filesystem path of vectors.db.
func (b *Backend) Path() string { return b.path }

// CreateGeneration allocates a new building generation (§5.1 of the
// spec). Under the scan-and-fill design there is no pending_embeddings
// seed: a building generation is just a row, and the embed worker
// populates it by scanning messages whose embed_gen does not yet match
// the generation. seeded_at is stamped at creation as harmless vestigial
// metadata (it no longer gates a seed pass and no longer gates
// activation; coverage is the real gate).
//
// If a building generation already exists with the same fingerprint,
// returns its id so a crashed or interrupted rebuild can resume —
// scan-and-fill simply continues from wherever the previous attempt left
// off (covered rows are skipped by the scan predicate). A mismatched
// fingerprint returns an error wrapping vector.ErrBuildingInProgress so
// the caller can surface an actionable message rather than a raw
// unique-index violation.
func (b *Backend) CreateGeneration(ctx context.Context, model string, dim int, fingerprint string) (vector.GenerationID, error) {
	if err := EnsureVectorTable(ctx, b.db, dim); err != nil {
		return 0, err
	}
	if err := EnsurePersonVectorTable(ctx, b.db, dim); err != nil {
		return 0, err
	}
	fp := fingerprint
	if fp == "" {
		// Defensive default: a missing fingerprint loses the staleness
		// signal that callers depend on. Fall back to the legacy
		// model:dim format rather than write an empty string into the
		// DB, but log nothing — tests intentionally pass an empty
		// fingerprint to exercise the old shape, and adding noise
		// there hides real failures.
		fp = fmt.Sprintf("%s:%d", model, dim)
	}
	now := time.Now().Unix()

	gen, _, err := b.claimOrInsertBuilding(ctx, model, dim, fp, now)
	if err != nil {
		return 0, err
	}
	return gen, nil
}

// claimOrInsertBuilding returns (id, isNew, err). isNew=true means
// this call inserted a fresh building row; isNew=false means we
// reused an existing building row whose fingerprint matched. Reusing
// an existing row keeps interrupted rebuilds idempotent.
//
// On a UNIQUE-constraint failure during INSERT (a concurrent caller
// raced us between SELECT and INSERT), we re-read the now-visible
// building row and return it instead of bubbling the raw SQLite
// error: this closes the read-then-insert gap that would otherwise
// surface as "UNIQUE constraint failed" instead of a clean resume or
// a wrapped ErrBuildingInProgress.
func (b *Backend) claimOrInsertBuilding(ctx context.Context, model string, dim int, fp string, now int64) (vector.GenerationID, bool, error) {
	if id, existingFP, ok, err := b.lookupBuilding(ctx); err != nil {
		return 0, false, err
	} else if ok {
		if existingFP != fp {
			return 0, false, fmt.Errorf("%w: existing building fingerprint=%q, requested=%q — activate or retire it before starting a new rebuild",
				vector.ErrBuildingInProgress, existingFP, fp)
		}
		return id, false, nil
	}

	// seeded_at is stamped at creation as harmless vestigial metadata:
	// scan-and-fill has no separate seed pass, and activation no longer
	// gates on it (coverage is the real gate). Kept only so the column is
	// populated for legacy display.
	res, err := b.db.ExecContext(ctx,
		`INSERT INTO index_generations
		 (model, dimension, fingerprint, started_at, seeded_at, state)
		 VALUES (?, ?, ?, ?, ?, 'building')`,
		model, dim, fp, now, now)
	if err != nil {
		// A concurrent CreateGeneration may have inserted between our
		// SELECT and INSERT. The unique partial index on (state) where
		// state='building' rejects the second writer. Re-read and
		// return the existing row (clean resume) or wrap
		// ErrBuildingInProgress (mismatched fingerprint).
		if isUniqueConstraintErr(err) {
			id, existingFP, ok, lookupErr := b.lookupBuilding(ctx)
			if lookupErr != nil {
				return 0, false, fmt.Errorf("lookup after insert race: %w", lookupErr)
			}
			if !ok {
				// The concurrent writer already activated/retired
				// before we could re-read. Surface the original
				// constraint failure rather than swallow it.
				return 0, false, fmt.Errorf("insert generation: %w", err)
			}
			if existingFP != fp {
				return 0, false, fmt.Errorf("%w: existing building fingerprint=%q, requested=%q — activate or retire it before starting a new rebuild",
					vector.ErrBuildingInProgress, existingFP, fp)
			}
			return id, false, nil
		}
		return 0, false, fmt.Errorf("insert generation: %w", err)
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("new generation id: %w", err)
	}
	return vector.GenerationID(newID), true, nil
}

// lookupBuilding returns the current building generation's id and
// fingerprint. ok=false (with err=nil) means there is no building row.
func (b *Backend) lookupBuilding(ctx context.Context) (vector.GenerationID, string, bool, error) {
	var (
		id int64
		fp string
	)
	err := b.db.QueryRowContext(ctx,
		`SELECT id, fingerprint FROM index_generations WHERE state = 'building'`).
		Scan(&id, &fp)
	switch {
	case err == nil:
		return vector.GenerationID(id), fp, true, nil
	case errors.Is(err, sql.ErrNoRows):
		return 0, "", false, nil
	default:
		return 0, "", false, fmt.Errorf("lookup building generation: %w", err)
	}
}

// isUniqueConstraintErr reports whether err originates from SQLite's
// UNIQUE constraint enforcement, using the typed driver error code
// rather than message text so locale or version changes in the
// driver's error formatting don't silently break detection.
func isUniqueConstraintErr(err error) bool {
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique ||
		sqliteErr.Code == sqlite3.ErrConstraint &&
			sqliteErr.ExtendedCode == sqlite3.ErrConstraintPrimaryKey
}

// hasMissingForGen reports whether any live message in the main DB still
// needs embedding for gen (embed_gen IS NULL OR embed_gen <> gen). This is
// the scan-and-fill coverage gate. On SQLite the messages live in the main
// DB while the generation lifecycle lives in vectors.db, so the gate
// cannot be folded into the activation tx.
func (b *Backend) hasMissingForGen(ctx context.Context, gen vector.GenerationID) (bool, error) {
	var exists int
	where, args := b.missingCoverageWhere(int64(gen))
	err := b.mainDB.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM messages
			 WHERE `+where+`
		)`, args...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check missing coverage for generation %d: %w", gen, err)
	}
	return exists == 1, nil
}

func (b *Backend) missingCoverageWhere(gen int64) (string, []any) {
	liveWhere, liveArgs := b.liveScopeWhere()
	return "(embed_gen IS NULL OR embed_gen <> ?) AND " + liveWhere,
		append([]any{gen}, liveArgs...)
}

// liveScopeWhere is the predicate for live messages inside the backend's
// build scope — the generation's embedding universe. Shared by the
// coverage gate (missingCoverageWhere) and the empty-scope activation
// guard so both always agree on what "in scope" means.
func (b *Backend) liveScopeWhere() (string, []any) {
	where := b.liveMessageWhere("")
	args := make([]any, 0, len(b.scope.MessageTypes)+len(b.scope.SourceIDs))
	if len(b.scope.MessageTypes) > 0 {
		placeholders := make([]string, len(b.scope.MessageTypes))
		for i, typ := range b.scope.MessageTypes {
			placeholders[i] = "?"
			args = append(args, typ)
		}
		where += fmt.Sprintf(" AND message_type IN (%s)", strings.Join(placeholders, ","))
	}
	if len(b.scope.SourceIDs) > 0 {
		placeholders := make([]string, len(b.scope.SourceIDs))
		for i, id := range b.scope.SourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where += fmt.Sprintf(" AND source_id IN (%s)", strings.Join(placeholders, ","))
	}
	return where, args
}

// hasLiveInScope reports whether any live message falls inside the
// backend's build scope.
func (b *Backend) hasLiveInScope(ctx context.Context) (bool, error) {
	where, args := b.liveScopeWhere()
	var exists int
	err := b.mainDB.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM messages
			 WHERE `+where+`
		)`, args...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check live messages in build scope: %w", err)
	}
	return exists == 1, nil
}

// ActivateGeneration atomically retires the current active generation
// (if any) and promotes `gen` to active.
func (b *Backend) ActivateGeneration(ctx context.Context, gen vector.GenerationID, force bool) error {
	// Lifecycle pre-check: verify gen exists AND is in 'building' state
	// BEFORE the coverage pre-check below. The coverage predicate
	// (embed_gen IS NULL OR embed_gen <> gen) is true for an unknown gen id,
	// so an unknown/non-building gen would otherwise surface the misleading
	// "messages needing embedding" coverage error instead of the real
	// lifecycle error. The vectors.db tx's gated UPDATE re-derives this
	// invariant atomically (via activateGateError); this read-only lookup
	// just orders the errors correctly. Force does not bypass it — a force
	// activation of an unknown/non-building gen is still a lifecycle error,
	// matching the tx's WHERE id = ? AND state = 'building' clause.
	var state vector.GenerationState
	if err := b.db.QueryRowContext(ctx,
		`SELECT state FROM index_generations WHERE id = ?`, int64(gen)).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
		}
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	if state != vector.GenerationBuilding {
		return fmt.Errorf("generation %d not in 'building' state", gen)
	}

	// Coverage pre-check: refuse to activate a generation that still
	// has live messages needing embedding, unless force. Cross-DB on
	// SQLite, so it runs here as a Go pre-check before the vectors.db tx;
	// the backstop covers the TOCTOU window.
	if !force {
		missing, err := b.hasMissingForGen(ctx, gen)
		if err != nil {
			return err
		}
		if missing {
			return fmt.Errorf("generation %d still has messages needing embedding; run `msgvault embeddings resume` or pass --force", gen)
		}
		// Empty-scope guard: a source scope matching no live messages
		// trivially satisfies the no-missing gate, so without this check
		// every non-forced path (CLI drain, scheduler, `embeddings
		// activate`) would swap in an empty index and retire the serving
		// generation.
		if len(b.scope.SourceIDs) > 0 {
			live, err := b.hasLiveInScope(ctx)
			if err != nil {
				return err
			}
			if !live {
				return fmt.Errorf("generation %d: %w; sync the scoped account(s) or fix [vector.embed.scope], or pass --force", gen, vector.ErrRefuseActivateEmptyScope)
			}
		}
	}

	now := time.Now().Unix()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Demote the current active generation (if any). sqlitevec retains
	// retired generations' vectors (its vec0 PARTITION KEY isolates them),
	// so there is nothing else to reap. Done inside the tx so the demote is
	// atomic with the activation below.
	if _, err := tx.ExecContext(ctx,
		`UPDATE index_generations
		 SET state = 'retired', completed_at = COALESCE(completed_at, ?)
		 WHERE state = 'active'`, now); err != nil {
		return fmt.Errorf("retire previous active: %w", err)
	}
	// Promote gen to active. The coverage gate (no live message still
	// needs embedding for gen) was enforced by the Go pre-check above
	// against the main DB; here we only enforce the lifecycle invariant
	// (gen is in 'building' state). The seeded_at gate was removed: seeding
	// was the old queue-population phase, which scan-and-fill no longer has,
	// so a legacy/crashed gen with seeded_at=NULL but full coverage must be
	// activatable. Coverage (missing==0) is the real gate.
	res, err := tx.ExecContext(ctx,
		`UPDATE index_generations
		 SET state = 'active', activated_at = ?, completed_at = COALESCE(completed_at, ?)
		 WHERE id = ? AND state = 'building'`, now, now, int64(gen))
	if err != nil {
		return fmt.Errorf("activate: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return activateGateError(ctx, tx, gen)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.cleanupDocumentJournalAfterLifecycle(ctx, "activate generation")
	return nil
}

// ActivateGenerationIfConverged coordinates the source journal predicate and
// vector lifecycle in one SQLite transaction by opening main.db with
// vectors.db attached. The no-op clock update takes the source writer lock, so
// a metadata mutation cannot advance the journal between the predicate and the
// generation flip.
func (b *Backend) ActivateGenerationIfConverged(
	ctx context.Context, gen vector.GenerationID, expectedSequence int64,
) error {
	conn, err := b.openFusedConn(ctx)
	if err != nil {
		return fmt.Errorf("open coordinated contextual activation: %w", err)
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin coordinated contextual activation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var state vector.GenerationState
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM vec.index_generations WHERE id = ?`, int64(gen)).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
		}
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	if state != vector.GenerationBuilding {
		return fmt.Errorf("generation %d not in 'building' state", gen)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
		return fmt.Errorf("lock contextual journal clock for activation: %w", err)
	}
	var latest, consumed int64
	var reconcileCursor, journalCursor string
	if err := tx.QueryRowContext(ctx,
		`SELECT sequence FROM embedding_change_clock WHERE singleton = 1`).Scan(&latest); err != nil {
		return fmt.Errorf("read contextual journal clock for activation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE vec.embedding_document_progress
		   SET change_sequence = change_sequence
		 WHERE generation_id = ?`, int64(gen)); err != nil {
		return fmt.Errorf("lock contextual progress for activation: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT change_sequence, reconcile_cursor, journal_cursor
		  FROM vec.embedding_document_progress
		 WHERE generation_id = ?`, int64(gen)).Scan(&consumed, &reconcileCursor, &journalCursor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: generation %d has no contextual progress", vector.ErrGenerationNotConverged, gen)
		}
		return fmt.Errorf("read contextual progress for activation: %w", err)
	}
	if latest != expectedSequence || consumed != expectedSequence ||
		!strings.HasPrefix(reconcileCursor, "done:") || journalCursor != "" {
		return fmt.Errorf("%w: expected journal %d, latest %d, consumed %d, reconcile %q, journal cursor %q",
			vector.ErrGenerationNotConverged, expectedSequence, latest, consumed, reconcileCursor, journalCursor)
	}
	where, args := b.missingCoverageWhere(int64(gen))
	var missing int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM messages WHERE `+where+`)`, args...).Scan(&missing); err != nil {
		return fmt.Errorf("check contextual coverage for generation %d: %w", gen, err)
	}
	if missing != 0 {
		return fmt.Errorf("%w: generation %d still has messages needing embedding", vector.ErrGenerationNotConverged, gen)
	}
	// Empty-scope guard, mirroring ActivateGeneration: a source scope
	// matching no live messages trivially satisfies both the convergence
	// and the no-missing gates, and activating would demote the serving
	// generation in favor of an empty index. The fused connection sees the
	// main schema, so the same live-scope predicate runs inside this
	// transaction, before the demote.
	if len(b.scope.SourceIDs) > 0 {
		liveWhere, liveArgs := b.liveScopeWhere()
		var live int
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM messages WHERE `+liveWhere+`)`, liveArgs...).Scan(&live); err != nil {
			return fmt.Errorf("check live messages in build scope for generation %d: %w", gen, err)
		}
		if live == 0 {
			return fmt.Errorf("generation %d: %w; sync the scoped account(s) or fix [vector.embed.scope], or pass --force", gen, vector.ErrRefuseActivateEmptyScope)
		}
	}

	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `
		UPDATE vec.index_generations
		   SET state = 'retired', completed_at = COALESCE(completed_at, ?)
		 WHERE state = 'active'`, now); err != nil {
		return fmt.Errorf("retire previous active: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE vec.index_generations
		   SET state = 'active', activated_at = ?, completed_at = COALESCE(completed_at, ?)
		 WHERE id = ? AND state = 'building'`, now, now, int64(gen))
	if err != nil {
		return fmt.Errorf("activate: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return fmt.Errorf("generation %d not in 'building' state", gen)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit coordinated contextual activation: %w", err)
	}
	b.cleanupDocumentJournalAfterLifecycle(ctx, "activate converged generation")
	return nil
}

// activateGateError re-reads gen inside the activation tx to return a
// precise reason the gated promote affected zero rows: unknown
// generation or not in 'building' state. The coverage (missing) gate is
// handled by the Go pre-check in ActivateGeneration, so it is not
// re-derived here.
func activateGateError(ctx context.Context, tx *sql.Tx, gen vector.GenerationID) error {
	var state vector.GenerationState
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM index_generations WHERE id = ?`, int64(gen)).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
		}
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	return fmt.Errorf("generation %d not in 'building' state", gen)
}

// RetireGeneration marks the given generation as retired (a state flip
// only). sqlitevec retains the retired generation's vectors (vec0 PARTITION
// KEY isolation), so there is no queue to reap.
//
// Unless force is true, the state-flip UPDATE refuses to retire a generation
// in state='active' (WHERE state != 'active'): if it affects zero rows the
// active guard tripped, so the tx rolls back returning ErrRefuseRetireActive
// leaving state unchanged. SQLite serializes writers, so the guard and
// flip are atomic once inside the tx — closing the CLI's pre-flight TOCTOU so
// a concurrent activation cannot retire the now-serving generation without
// --force-active. force retires unconditionally (operator override).
func (b *Backend) RetireGeneration(ctx context.Context, gen vector.GenerationID, force bool) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin retire tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The active-gen guard is the WHERE clause itself: when force is false we
	// only retire a generation that is NOT active, so a concurrent activation
	// that flipped gen to active before this statement leaves zero rows
	// affected and we bail out before reaping anything. force=true drops the
	// guard (? OR ... is always satisfiable).
	res, err := tx.ExecContext(ctx,
		`UPDATE index_generations SET state = 'retired'
		 WHERE id = ? AND (? OR state != 'active')`, int64(gen), force)
	if err != nil {
		return fmt.Errorf("retire generation %d: %w", gen, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return retireGateError(ctx, tx, gen, force)
	}
	// Scan-and-fill has no per-generation queue to reap; sqlitevec retains
	// the retired generation's vectors (vec0 PARTITION KEY isolation).
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit retire generation %d: %w", gen, err)
	}
	b.cleanupDocumentJournalAfterLifecycle(ctx, "retire generation")
	return nil
}

// cleanupDocumentJournalAfterLifecycle runs after a lifecycle transaction has
// committed. Cleanup is safe to retry through CleanupDocumentJournalIfUnused,
// so a cleanup failure must not make callers believe the committed lifecycle
// transition failed.
func (b *Backend) cleanupDocumentJournalAfterLifecycle(ctx context.Context, operation string) {
	if err := b.CleanupDocumentJournalIfUnused(ctx); err != nil {
		slog.Warn("contextual journal cleanup deferred after committed lifecycle transition",
			"operation", operation, "error", err)
	}
}

// retireGateError re-reads gen inside the retire tx to explain why the gated
// state flip affected zero rows: the generation is active (and force was not
// passed) or it does not exist. Mirrors activateGateError so the management
// command gets precise, actionable errors now that the guard lives in the
// backend.
func retireGateError(ctx context.Context, tx *sql.Tx, gen vector.GenerationID, force bool) error {
	var state vector.GenerationState
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM index_generations WHERE id = ?`, int64(gen)).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
		}
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	if state == vector.GenerationActive && !force {
		return fmt.Errorf("%w: generation %d", vector.ErrRefuseRetireActive, gen)
	}
	// A non-active row always matches `state != 'active'`, so the gated UPDATE
	// would have affected it (a no-op flip still counts as a matched row).
	// Reaching here for a non-active, existing generation means the row
	// vanished mid-tx; surface it rather than reporting a phantom retire.
	return fmt.Errorf("retire generation %d: state flip affected no rows (state=%q)", gen, state)
}

// ActiveGeneration returns the current active generation, or
// vector.ErrNoActiveGeneration if none exists.
func (b *Backend) ActiveGeneration(ctx context.Context) (vector.Generation, error) {
	return b.generationByState(ctx, vector.GenerationActive)
}

// BuildingGeneration returns the current building generation, or nil if
// none exists.
func (b *Backend) BuildingGeneration(ctx context.Context) (*vector.Generation, error) {
	g, err := b.generationByState(ctx, vector.GenerationBuilding)
	if errors.Is(err, vector.ErrNoActiveGeneration) {
		return nil, nil //nolint:nilnil // (nil, nil) signals "no building generation"; callers nil-check the pointer
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

func (b *Backend) generationByState(ctx context.Context, state vector.GenerationState) (vector.Generation, error) {
	var g vector.Generation
	var startedAt int64
	var completedAt, activatedAt sql.NullInt64
	err := b.db.QueryRowContext(ctx,
		`SELECT id, model, dimension, fingerprint, state,
		        started_at, completed_at, activated_at, message_count
		 FROM index_generations WHERE state = ?`, string(state)).Scan(
		&g.ID, &g.Model, &g.Dimension, &g.Fingerprint, &g.State,
		&startedAt, &completedAt, &activatedAt, &g.MessageCount)
	if errors.Is(err, sql.ErrNoRows) {
		return vector.Generation{}, vector.ErrNoActiveGeneration
	}
	if err != nil {
		return vector.Generation{}, err
	}
	g.StartedAt = time.Unix(startedAt, 0)
	if completedAt.Valid {
		t := time.Unix(completedAt.Int64, 0)
		g.CompletedAt = &t
	}
	if activatedAt.Valid {
		t := time.Unix(activatedAt.Int64, 0)
		g.ActivatedAt = &t
	}
	return g, nil
}

// Upsert writes chunks to the given generation. Transactional. Dimension
// is verified per-chunk against the generation's recorded dimension.
// Returns an error wrapping vector.ErrUnknownGeneration if gen does not
// exist, and an error wrapping vector.ErrDimensionMismatch if any chunk's
// vector length does not match the generation's recorded dimension.
//
// Upsert does NOT touch messages.embed_gen — that is the worker's
// responsibility (it stamps embed_gen AFTER a successful upsert, an
// ordered idempotent step since the two live in different DBs on SQLite).
func (b *Backend) Upsert(ctx context.Context, gen vector.GenerationID, chunks []vector.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}

	release, err := b.acquirePolicyPublication(ctx, distinctMessageIDs(chunks))
	if err != nil {
		return err
	}
	defer release()

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Read the generation's dimension and lifecycle state inside the write
	// transaction and refuse to write to a retired generation. SQLite has
	// no SELECT ... FOR UPDATE, but a write tx serializes against other
	// writers (Activate/Retire), so this read is consistent for the life of
	// the upsert. sqlitevec's vec0 PARTITION KEY isolates retired rows so it
	// does not delete them on retire, making re-pollution impossible here;
	// the guard is kept for symmetry with the pgvector backend and to
	// document the invariant that retired generations are immutable.
	var dim int
	var state string
	err = tx.QueryRowContext(ctx,
		`SELECT dimension, state FROM index_generations WHERE id = ?`, int64(gen)).Scan(&dim, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
	}
	if err != nil {
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	if state == string(vector.GenerationRetired) {
		return fmt.Errorf("%w: %d", vector.ErrGenerationRetired, gen)
	}
	accelerator, err := b.readyAcceleratorForWrite(ctx, tx, gen, dim)
	if err != nil {
		return err
	}
	for _, c := range chunks {
		if len(c.Vector) != dim {
			return fmt.Errorf("%w: chunk %d for msg %d has %d dims, gen has %d",
				vector.ErrDimensionMismatch, c.ChunkIndex, c.MessageID, len(c.Vector), dim)
		}
	}

	// message_count tracks distinct messages, not chunks. Count how
	// many of the message_ids in this batch already have any row in
	// the generation so we can apply an O(1) delta instead of
	// rescanning the table. The "distinct" semantics matter because a
	// single upsert may carry multiple chunks for the same message.
	distinctIDs := distinctMessageIDs(chunks)
	preexisting, err := countExistingMessages(ctx, tx, gen, distinctIDs)
	if err != nil {
		return err
	}

	now := time.Now().Unix()
	vecTable := VectorTableName(dim)

	// Idempotency: clear any prior rows for the message_ids we're
	// about to replace. Chunking is not stable across upserts (the
	// same message may have produced 3 chunks last time and 2 this
	// time, e.g. after a preprocess change), so partial replacement
	// would leave orphaned tail chunks behind. Delete from vec0 first
	// — it references embedding_id values that vanish from embeddings
	// next.
	if err := deleteForMessageIDs(ctx, tx, vecTable, acceleratorTable(accelerator), gen, distinctIDs); err != nil {
		return err
	}

	if err := insertMessageChunks(ctx, tx, gen, dim, chunks, now, accelerator); err != nil {
		return err
	}

	delta := len(distinctIDs) - preexisting
	if err := applyMessageCountDelta(ctx, tx, gen, delta); err != nil {
		return err
	}
	if err := syncReadyAccelerator(ctx, tx, accelerator); err != nil {
		return err
	}
	return tx.Commit()
}

func acceleratorTable(accelerator *AcceleratorStatus) string {
	if accelerator == nil {
		return ""
	}
	return accelerator.TableName
}

// insertMessageChunks writes authoritative metadata, exact vectors, and an
// eligible accelerator row as one unit inside the caller's transaction.
func insertMessageChunks(
	ctx context.Context,
	tx *sql.Tx,
	gen vector.GenerationID,
	dim int,
	chunks []vector.Chunk,
	now int64,
	accelerator *AcceleratorStatus,
) error {
	if len(chunks) == 0 {
		return nil
	}
	embedStmt, err := tx.PrepareContext(ctx, `INSERT INTO embeddings
		(generation_id, message_id, chunk_index, embedded_at,
		 source_char_len, chunk_char_start, chunk_char_end, truncated, source_basis, embedding_revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING embedding_id`)
	if err != nil {
		return fmt.Errorf("prepare embeddings insert: %w", err)
	}
	defer func() { _ = embedStmt.Close() }()
	vecStmt, err := tx.PrepareContext(ctx, fmt.Sprintf(
		`INSERT INTO %s (generation_id, embedding_id, embedding) VALUES (?, ?, ?)`, VectorTableName(dim)))
	if err != nil {
		return fmt.Errorf("prepare vector insert: %w", err)
	}
	defer func() { _ = vecStmt.Close() }()
	var acceleratorStmt *sql.Stmt
	if accelerator != nil {
		acceleratorStmt, err = tx.PrepareContext(ctx, `INSERT INTO `+accelerator.TableName+` (rowid, embedding) VALUES (?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare accelerator insert: %w", err)
		}
		defer func() { _ = acceleratorStmt.Close() }()
	}
	for _, chunk := range chunks {
		truncated := 0
		if chunk.Truncated {
			truncated = 1
		}
		var embeddingID int64
		if err := embedStmt.QueryRowContext(ctx,
			int64(gen), chunk.MessageID, chunk.ChunkIndex, now,
			chunk.SourceCharLen, chunk.ChunkCharStart, chunk.ChunkCharEnd,
			truncated, int(chunk.SourceBasis), chunk.EmbeddingRevision,
		).Scan(&embeddingID); err != nil {
			return fmt.Errorf("insert embedding (msg %d chunk %d): %w", chunk.MessageID, chunk.ChunkIndex, err)
		}
		blob := float32SliceBlob(chunk.Vector)
		if _, err := vecStmt.ExecContext(ctx, int64(gen), embeddingID, blob); err != nil {
			return fmt.Errorf("insert vector (msg %d chunk %d): %w", chunk.MessageID, chunk.ChunkIndex, err)
		}
		if acceleratorStmt != nil {
			if _, err := acceleratorStmt.ExecContext(ctx, embeddingID, blob); err != nil {
				return fmt.Errorf("insert accelerator vector (msg %d chunk %d): %w", chunk.MessageID, chunk.ChunkIndex, err)
			}
		}
	}
	return nil
}

// distinctMessageIDs returns the unique message_ids referenced by
// chunks, preserving first-seen order. Order is irrelevant for
// idempotency but stable iteration helps in tests.
func distinctMessageIDs(chunks []vector.Chunk) []int64 {
	seen := make(map[int64]struct{}, len(chunks))
	out := make([]int64, 0, len(chunks))
	for _, c := range chunks {
		if _, ok := seen[c.MessageID]; ok {
			continue
		}
		seen[c.MessageID] = struct{}{}
		out = append(out, c.MessageID)
	}
	return out
}

const deleteVectorSQL = `DELETE FROM %s WHERE generation_id = ? AND embedding_id = ?`

// deleteForMessageIDs removes every chunk (in both vec0 and embeddings)
// belonging to the given message_ids under gen. Resolve embedding IDs before
// deleting metadata, then delete vec0 rows by primary key to avoid a full scan.
// Used by Upsert for idempotent replace.
func deleteForMessageIDs(ctx context.Context, tx *sql.Tx, vecTable, acceleratorTable string, gen vector.GenerationID, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	blob, err := json.Marshal(ids, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode msg ids: %w", err)
	}
	if acceleratorTable != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+acceleratorTable+` WHERE rowid IN (
			SELECT embedding_id FROM embeddings
			WHERE generation_id = ?
			  AND message_id IN (SELECT value FROM json_each(?))
		)`, int64(gen), string(blob)); err != nil {
			return fmt.Errorf("delete accelerator vectors: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT embedding_id FROM embeddings
		WHERE generation_id = ? AND message_id IN (SELECT value FROM json_each(?))`, int64(gen), string(blob))
	if err != nil {
		return fmt.Errorf("query embedding ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var embeddingIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scan embedding id: %w", err)
		}
		embeddingIDs = append(embeddingIDs, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read embedding ids: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, fmt.Sprintf(deleteVectorSQL, vecTable))
	if err != nil {
		return fmt.Errorf("prepare vector delete: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, id := range embeddingIDs {
		if _, err := stmt.ExecContext(ctx, int64(gen), id); err != nil {
			return fmt.Errorf("delete vector %d: %w", id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM embeddings
		WHERE generation_id = ?
		  AND message_id IN (SELECT value FROM json_each(?))`,
		int64(gen), string(blob)); err != nil {
		return fmt.Errorf("delete embeddings: %w", err)
	}
	return nil
}

// applyMessageCountDelta nudges index_generations.message_count by
// delta inside the caller's transaction. Used by Upsert and Delete to
// keep the generation metadata in sync without rescanning the whole
// embeddings table on every batch (a full COUNT(*) per Upsert turned
// large rebuilds quadratic). delta=0 is a no-op.
func applyMessageCountDelta(ctx context.Context, tx *sql.Tx, gen vector.GenerationID, delta int) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE index_generations SET message_count = message_count + ? WHERE id = ?`,
		delta, int64(gen))
	if err != nil {
		return fmt.Errorf("update message_count: %w", err)
	}
	return nil
}

// countExistingMessages returns how many of ids already have at least
// one row in embeddings for the given generation. Note "messages" not
// "embeddings": message_count tracks distinct messages, so a message
// with 5 chunks counts once. Used by Upsert to compute the O(1)
// message_count delta. ids is JSON-encoded and consumed via json_each
// so the bind-parameter count stays at 2 regardless of batch size.
func countExistingMessages(ctx context.Context, tx *sql.Tx, gen vector.GenerationID, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	blob, err := json.Marshal(ids, json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("encode ids: %w", err)
	}
	var n int
	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT message_id) FROM embeddings
		  WHERE generation_id = ?
		    AND message_id IN (SELECT value FROM json_each(?))`,
		int64(gen), string(blob)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count existing messages: %w", err)
	}
	return n, nil
}

// float32SliceBlob converts a float32 slice to the little-endian byte
// representation that sqlite-vec expects.
func float32SliceBlob(v []float32) []byte {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		bits := math.Float32bits(f)
		buf[4*i] = byte(bits & 0xff)
		buf[4*i+1] = byte((bits >> 8) & 0xff)
		buf[4*i+2] = byte((bits >> 16) & 0xff)
		buf[4*i+3] = byte(bits >> 24)
	}
	return buf
}

// blobToFloat32 decodes the little-endian byte representation produced
// by float32SliceBlob back into a float32 slice of length dim.
func blobToFloat32(b []byte, dim int) ([]float32, error) {
	if len(b) != 4*dim {
		return nil, fmt.Errorf("blob length %d does not match dimension %d", len(b), dim)
	}
	out := make([]float32, dim)
	for i := range dim {
		bits := uint32(b[4*i]) | uint32(b[4*i+1])<<8 | uint32(b[4*i+2])<<16 | uint32(b[4*i+3])<<24
		out[i] = math.Float32frombits(bits)
	}
	return out, nil
}

// LoadVector returns the embedding for a specific message in the active
// generation. Returns vector.ErrNoActiveGeneration if no active
// generation exists, or a descriptive error if the message is not
// embedded in the active generation.
func (b *Backend) LoadVector(ctx context.Context, messageID int64) ([]float32, error) {
	release, err := b.acquirePolicyPublication(ctx, []int64{messageID})
	if err != nil {
		return nil, err
	}
	defer release()
	var currentRevision int64
	if b.policyStore != nil {
		revisions, err := b.currentEmbeddingRevisions(ctx, []int64{messageID})
		if err != nil {
			return nil, err
		}
		var ok bool
		currentRevision, ok = revisions[messageID]
		if !ok {
			return nil, fmt.Errorf("no eligible embedding for message %d", messageID)
		}
	}
	// Keep the generation lookup, covering-index embedding_id lookup, and vec0
	// point-lookup inside a single read snapshot so concurrent indexing
	// replacing this message's vector cannot split the reads and surface a
	// spurious "no embedding" error.
	tx, err := b.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("begin load vector read tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	var genID int64
	var dimension int
	err = tx.QueryRowContext(ctx,
		`SELECT id, dimension FROM index_generations WHERE state = ? LIMIT 1`,
		string(vector.GenerationActive),
	).Scan(&genID, &dimension)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, vector.ErrNoActiveGeneration
	}
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("query active generation: %w", err))
	}

	var embeddingID int64
	var vectorRevision int64
	err = tx.QueryRowContext(ctx,
		`SELECT embedding_id, embedding_revision
		   FROM embeddings
		  WHERE generation_id = ?
		    AND message_id = ?
		    AND chunk_index = 0`,
		genID, messageID).Scan(&embeddingID, &vectorRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no embedding for message %d in generation %d", messageID, genID)
	}
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("load vector metadata for message %d: %w", messageID, err))
	}
	if b.policyStore != nil && vectorRevision != currentRevision {
		return nil, fmt.Errorf("no current embedding for message %d in generation %d", messageID, genID)
	}
	// vecTable name derives from VectorTableName(dimension) where
	// dimension is sourced from index_generations; safe to interpolate.
	q := fmt.Sprintf(`
		SELECT embedding
		  FROM %s
		 WHERE generation_id = ?
		   AND embedding_id = ?`,
		VectorTableName(dimension))
	var blob []byte
	err = tx.QueryRowContext(ctx, q, genID, embeddingID).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no embedding for message %d in generation %d", messageID, genID)
	}
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("load vector for message %d: %w", messageID, err))
	}
	if b.policyStore != nil {
		latest, err := b.currentEmbeddingRevisions(ctx, []int64{messageID})
		if err != nil {
			return nil, err
		}
		if latest[messageID] != currentRevision {
			return nil, fmt.Errorf("embedding inputs changed while loading message %d", messageID)
		}
	}
	return blobToFloat32(blob, dimension)
}

// ResetWatermarkBelow lowers the embed_watermark for EVERY generation to at
// most minID-1 (clamped at 0) so a subsequent incremental RunOnce re-scans
// from below minID and re-finds rows whose embed_gen was just reset to NULL
// by repair-encoding. The watermark lives in vectors.db on SQLite (b.db).
//
// SQLite's MIN(a, b) is the scalar two-argument minimum (not the aggregate),
// so `watermark_id = MIN(watermark_id, ?)` never raises a generation's
// cursor — it only lowers one that currently sits above the new floor. minID
// < 1 is a no-op (nothing below id 1). Idempotent: a second call with the
// same or higher minID changes nothing.
func (b *Backend) ResetWatermarkBelow(ctx context.Context, minID int64) error {
	if minID < 1 {
		return nil
	}
	floorID := minID - 1
	if _, err := b.db.ExecContext(ctx,
		`UPDATE embed_watermark SET watermark_id = MIN(watermark_id, ?)`, floorID); err != nil {
		return fmt.Errorf("reset watermark below %d: %w", minID, err)
	}
	return nil
}

// Search uses a ready accelerator when one is eligible and otherwise retains
// the exact sqlite-vec implementation as its fail-open fallback.
func (b *Backend) Search(ctx context.Context, gen vector.GenerationID, queryVec []float32, k int, filter vector.Filter) ([]vector.Hit, error) {
	hits, _, err := b.SearchWithMetadata(ctx, gen, queryVec, k, filter)
	return hits, err
}

// maxVec0KNN is sqlite-vec's compiled upper bound on k in a vec0 MATCH query.
const maxVec0KNN = 4096

// normalizeContextErr guarantees that SQLite interruptions triggered by ctx
// cancellation or deadline expiration still unwrap to ctx.Err().
func normalizeContextErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.Join(ctx.Err(), err)
}

// searchExact runs the authoritative exhaustive sqlite-vec query against the
// given generation. Hits are ordered by ascending distance and assigned
// 1-based ranks.
func (b *Backend) searchExact(ctx context.Context, gen vector.GenerationID, queryVec []float32, k int, filter vector.Filter) ([]vector.Hit, error) {
	if err := vector.ValidateFilter(filter); err != nil {
		return nil, err
	}
	if len(queryVec) == 0 {
		return nil, errors.New("search: empty query vector")
	}

	var dim int
	err := b.db.QueryRowContext(ctx,
		`SELECT dimension FROM index_generations WHERE id = ?`, int64(gen)).Scan(&dim)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
	}
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("lookup generation %d: %w", gen, err))
	}
	if len(queryVec) != dim {
		return nil, fmt.Errorf("%w: query has %d dims, gen has %d",
			vector.ErrDimensionMismatch, len(queryVec), dim)
	}
	if k <= 0 {
		return []vector.Hit{}, nil
	}
	vecTable := VectorTableName(dim)
	queryBlob := float32SliceBlob(queryVec)

	// Fast path: when no structured filter is set, run the ANN query
	// unconstrained and post-filter policy/deletions against the small hit
	// set. This avoids fetching every live message ID from main.db
	// just to satisfy the deletion predicate, which is an O(total live
	// messages) cost on every pure-vector search or find_similar call.
	//
	// Soft-deleted rows that land in the top-k would shrink the
	// returned set below what the caller asked for. sqlite-vec doesn't
	// page, so we start with a 2× over-fetch and keep doubling up to
	// the generation's total embedded count when deletions turn out
	// to cluster more densely than the initial pass covered. The loop
	// always terminates: each iteration either satisfies k or grows
	// fetch toward the fixed ceiling.
	if filter.IsEmpty() {
		// chunkCeiling is the actual number of rows in vec0 for this
		// generation — the upper bound for the over-fetch loop. Using
		// message_count (distinct messages) instead would under-shoot
		// when avg_chunks_per_msg > chunkOverfetchFactor and could
		// short-return when soft-deletions cluster densely. Counting
		// embeddings rows uses the existing idx_embeddings_gen_msg
		// index — O(rows-for-gen) but in practice fast because
		// SQLite optimises COUNT(*) on a covered index.
		var chunkCeiling int
		if err := b.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM embeddings WHERE generation_id = ?`,
			int64(gen)).Scan(&chunkCeiling); err != nil {
			return nil, normalizeContextErr(ctx, fmt.Errorf("lookup chunk count: %w", err))
		}
		if chunkCeiling == 0 {
			return nil, nil
		}
		// Group by message_id (each message may have multiple chunks);
		// MIN(distance) keeps the best-scoring chunk and discards the
		// rest. Order applies after the group, so the ranking is by
		// best-chunk distance per message.
		q := fmt.Sprintf(`
			SELECT e.message_id, e.embedding_revision, MIN(v.distance) AS distance
			  FROM %s v
			  JOIN embeddings e ON e.embedding_id = v.embedding_id
			 WHERE v.generation_id = ?
			   AND v.embedding MATCH ?
			   AND k = ?
			 GROUP BY e.message_id, e.embedding_revision
			 ORDER BY distance ASC, e.message_id ASC
		`, vecTable)
		// Start with room for ordinary chunk duplication and deletions.
		// The doubling loop handles either source of underfill; multiplying
		// both worst-case allowances up front over-fetches every search.
		knnLimit := b.vec0KNNLimit()
		if k > knnLimit && chunkCeiling > knnLimit {
			return b.searchExactUnfilteredDirect(ctx, vecTable, gen, queryBlob, k)
		}
		fetch := min(max(k*deletedOverfetchFactor, k), knnLimit)
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if fetch > chunkCeiling {
				fetch = chunkCeiling
			}
			revisionHits, err := b.scanRevisionHits(ctx, q, int64(gen), queryBlob, fetch)
			if err != nil {
				return nil, err
			}
			filtered, err := b.filterCurrentRevisionHits(ctx, revisionHits)
			if err != nil {
				return nil, err
			}
			if len(filtered) >= k || fetch >= chunkCeiling {
				if len(filtered) > k {
					filtered = filtered[:k]
				}
				// Re-rank so callers see 1,2,3… rather than the sparse
				// ranks sqlite-vec assigned (deleted rows were at
				// intermediate positions).
				for i := range filtered {
					filtered[i].Rank = i + 1
				}
				return filtered, nil
			}
			if fetch >= knnLimit {
				return b.searchExactUnfilteredDirect(ctx, vecTable, gen, queryBlob, k)
			}
			fetch = min(fetch*2, knnLimit)
		}
	}

	filteredIDs, err := b.filteredMessageIDs(ctx, filter)
	if err != nil {
		return nil, normalizeContextErr(ctx, err)
	}
	if len(filteredIDs) == 0 {
		return nil, nil
	}
	idsBlob, err := json.Marshal(filteredIDs, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode filter ids: %w", err)
	}
	idsJSON := string(idsBlob)

	// Count both filtered chunks and distinct filtered messages in one indexed
	// pass on embeddings(generation_id, message_id). Pushing v.embedding_id IN
	// (...) directly into vec0 restricts distance scoring and top-k selection
	// to the filtered population instead of scanning globally and post-filtering.
	var filteredChunkCeiling, filteredMessageCeiling int
	if err := b.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COUNT(DISTINCT message_id)
		   FROM embeddings e
		  WHERE e.generation_id = ?
		    AND e.message_id IN (SELECT value FROM json_each(?))`,
		int64(gen), idsJSON).Scan(&filteredChunkCeiling, &filteredMessageCeiling); err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("lookup filtered embedding counts: %w", err))
	}
	if filteredMessageCeiling == 0 || filteredChunkCeiling == 0 {
		return nil, nil
	}

	q := fmt.Sprintf(`
		SELECT e.message_id, e.embedding_revision, MIN(v.distance) AS distance
		  FROM %s v
		  JOIN embeddings e ON e.embedding_id = v.embedding_id
		 WHERE v.generation_id = ?
		   AND v.embedding_id IN (
		        SELECT embedding_id FROM embeddings
		         WHERE generation_id = ?
		           AND message_id IN (SELECT value FROM json_each(?))
		   )
		   AND v.embedding MATCH ?
		   AND k = ?
		 GROUP BY e.message_id, e.embedding_revision
		 ORDER BY distance ASC, e.message_id ASC
	`, vecTable)

	knnLimit := b.vec0KNNLimit()
	if k > knnLimit && filteredMessageCeiling > knnLimit {
		return b.searchExactFilteredDirect(ctx, vecTable, gen, queryBlob, k, idsJSON)
	}
	fetch := min(max(k*chunkOverfetchFactor, k), knnLimit)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fetch > filteredChunkCeiling {
			fetch = filteredChunkCeiling
		}
		revisionHits, err := b.scanRevisionHits(ctx, q, int64(gen), int64(gen), idsJSON, queryBlob, fetch)
		if err != nil {
			return nil, err
		}
		hits, err := b.filterCurrentRevisionHits(ctx, revisionHits)
		if err != nil {
			return nil, err
		}
		if len(hits) >= k || len(hits) >= filteredMessageCeiling || fetch >= filteredChunkCeiling {
			if len(hits) > k {
				hits = hits[:k]
			}
			return hits, nil
		}
		if fetch >= knnLimit {
			return b.searchExactFilteredDirect(ctx, vecTable, gen, queryBlob, k, idsJSON)
		}
		fetch = min(fetch*2, knnLimit)
	}
}

// searchExactFilteredDirect computes exact L2 distances over the filtered
// embeddings without vec0's k<=4096 MATCH limit. Only reached when a caller
// asks for k > 4096 or multi-chunk collapse exceeds 4096 matching chunks.
func (b *Backend) searchExactFilteredDirect(
	ctx context.Context, vecTable string, gen vector.GenerationID, queryBlob []byte, k int, idsJSON string,
) ([]vector.Hit, error) {
	q := fmt.Sprintf(`
		SELECT e.message_id, e.embedding_revision, MIN(vec_distance_L2(v.embedding, ?)) AS distance
		  FROM embeddings e
		  JOIN %s v ON v.embedding_id = e.embedding_id
		 WHERE e.generation_id = ?
		   AND v.generation_id = ?
		   AND e.message_id IN (SELECT value FROM json_each(?))
		 GROUP BY e.message_id, e.embedding_revision
		 ORDER BY distance ASC, e.message_id ASC`, vecTable)
	args := []any{queryBlob, int64(gen), int64(gen), idsJSON}
	if b.policyStore == nil {
		q += ` LIMIT ?`
		args = append(args, k)
	}
	revisionHits, err := b.scanRevisionHits(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	hits, err := b.filterCurrentRevisionHits(ctx, revisionHits)
	if err != nil {
		return nil, err
	}
	if len(hits) > k {
		hits = hits[:k]
	}
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits, nil
}

// searchExactUnfilteredDirect computes exact L2 distances across live messages
// when an unfiltered search needs more than vec0's k<=4096 MATCH limit (e.g.,
// dense soft-deletions at the top of the index or k > 4096).
func (b *Backend) searchExactUnfilteredDirect(
	ctx context.Context, vecTable string, gen vector.GenerationID, queryBlob []byte, k int,
) ([]vector.Hit, error) {
	liveIDs, err := b.filteredMessageIDs(ctx, vector.Filter{})
	if err != nil {
		return nil, normalizeContextErr(ctx, err)
	}
	if len(liveIDs) == 0 {
		return nil, nil
	}
	idsBlob, err := json.Marshal(liveIDs, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode live message ids: %w", err)
	}
	return b.searchExactFilteredDirect(ctx, vecTable, gen, queryBlob, k, string(idsBlob))
}

// chunkOverfetchFactor gives filtered vector queries room for duplicate chunks
// before widening. The doubling loop still covers messages with more chunks
// than this initial allowance.
const chunkOverfetchFactor = 4

// scanHits runs an ANN query and materializes hits in distance order
// (higher score = better). Extracted so Search can share the scan
// logic between its empty-filter fast path and the filtered path.
type revisionHit struct {
	messageID int64
	revision  int64
	score     float64
}

func (b *Backend) scanRevisionHits(ctx context.Context, query string, args ...any) ([]revisionHit, error) {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("ann query: %w", err))
	}
	defer func() { _ = rows.Close() }()

	var hits []revisionHit
	for rows.Next() {
		var hit revisionHit
		var dist float64
		if err := rows.Scan(&hit.messageID, &hit.revision, &dist); err != nil {
			return nil, normalizeContextErr(ctx, fmt.Errorf("scan hit: %w", err))
		}
		hit.score = 1.0 - dist
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("iterate hits: %w", err))
	}
	return hits, nil
}

// filterCurrentRevisionHits removes chunks built from stale message or
// contextual inputs. The main archive and vectors.db are separate SQLite
// databases, so compare the captured vector revision with the live archive
// revision after retrieval and rerank the surviving message hits.
func (b *Backend) filterCurrentRevisionHits(ctx context.Context, candidates []revisionHit) ([]vector.Hit, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(candidates))
	seen := make(map[int64]struct{}, len(candidates))
	for _, candidate := range candidates {
		if _, ok := seen[candidate.messageID]; ok {
			continue
		}
		seen[candidate.messageID] = struct{}{}
		ids = append(ids, candidate.messageID)
	}
	var current map[int64]int64
	var live map[int64]struct{}
	var err error
	if b.policyStore != nil {
		current, err = b.currentEmbeddingRevisions(ctx, ids)
		if err != nil {
			return nil, err
		}
	} else if b.mainDB != nil {
		liveIDs, err := b.filteredMessageIDs(ctx, vector.Filter{MessageIDs: ids})
		if err != nil {
			return nil, err
		}
		live = make(map[int64]struct{}, len(liveIDs))
		for _, id := range liveIDs {
			live[id] = struct{}{}
		}
	}
	hits := make([]vector.Hit, 0, len(candidates))
	for _, candidate := range candidates {
		if b.policyStore != nil {
			currentRevision, ok := current[candidate.messageID]
			if !ok || currentRevision != candidate.revision {
				continue
			}
		} else if b.mainDB != nil {
			if _, ok := live[candidate.messageID]; !ok {
				continue
			}
		}
		hits = append(hits, vector.Hit{MessageID: candidate.messageID, Score: candidate.score})
	}
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits, nil
}

// deletedOverfetchFactor is the starting multiplier applied to k on
// the empty-filter fast path to absorb soft-deleted rows that would
// otherwise shrink the returned set below the caller's requested
// count. When deletions cluster more densely than this first pass
// covers, Search keeps doubling fetch up to the generation's embedded
// count. 2× is a good opening bid: most archives have sparse deletions
// so the first pass succeeds, and the doubling fallback caps the worst
// case at O(embedded count) rather than leaving the caller short.
const deletedOverfetchFactor = 2

// dropDeletedFromSource takes ANN hits and returns the subset that
// are live messages (deleted_at IS NULL AND deleted_from_source_at IS NULL)
// in main.db, preserving the input order. Used by Search on the empty-
// filter fast path so that pure-vector/find_similar callers don't pay
// the cost of materializing the full live-corpus id list just to
// enforce the deletion check.
// filteredMessageIDs runs the filter against the main DB and returns
// matching message IDs. See spec §5.3.
func (b *Backend) filteredMessageIDs(ctx context.Context, f vector.Filter) ([]int64, error) {
	return b.filteredMessageIDsLimit(ctx, f, 0)
}

// filteredMessageIDsLimit runs the authoritative filter query and optionally
// stops after limit rows. A positive limit supports bounded cardinality probes
// without materializing a large filtered population.
// senderEligibility applies archive value eligibility to sender filters when
// the backend reads a policy-aware archive.
func (b *Backend) senderEligibility() search.SenderEligibility {
	if b.policyStore == nil {
		return nil
	}
	return store.SenderEligibility
}

func (b *Backend) filteredMessageIDsLimit(ctx context.Context, f vector.Filter, limit int) ([]int64, error) {
	if len(f.ListIDSubstrings) > 0 || len(f.ListIDExactGroups) > 0 || f.ListID != "" || len(f.Exclude.ListIDSubstrings) > 0 {
		hasListID, err := sqliteColumnExists(ctx, b.mainDB, "messages", "list_id")
		if err != nil {
			return nil, err
		}
		if !hasListID {
			return nil, errors.New(listIDSchemaRequiredErrorText)
		}
	}
	liveWhere := b.liveMessageWhere("m")
	clauses := []string{liveWhere}
	accountClauses, args := search.CandidateConditions(f.AccountScopes, f.ParticipantGroups, f.DomainGroups, "m")
	clauses = append(clauses, accountClauses...)
	if len(f.MessageIDs) > 0 {
		clauses = append(clauses, inClause("m.id", f.MessageIDs))
		for _, id := range f.MessageIDs {
			args = append(args, id)
		}
	}

	if len(f.SourceIDs) > 0 {
		clauses = append(clauses, inClause("m.source_id", f.SourceIDs))
		for _, id := range f.SourceIDs {
			args = append(args, id)
		}
	}
	if scope := f.ConversationScope.Condition("m."); scope != "" {
		clauses = append(clauses, scope)
	}
	if len(f.ConversationIDs) > 0 {
		clauses = append(clauses, inClause("m.conversation_id", f.ConversationIDs))
		for _, id := range f.ConversationIDs {
			args = append(args, id)
		}
	}
	if len(f.MessageTypes) > 0 {
		var exact []string
		includeLegacyEmail := false
		for _, typ := range f.MessageTypes {
			if strings.EqualFold(typ, "email") {
				includeLegacyEmail = true
			} else {
				exact = append(exact, typ)
			}
		}
		var messageTypeClauses []string
		if len(exact) > 0 {
			messageTypeClauses = append(messageTypeClauses, inStringClause("m.message_type", exact))
			for _, typ := range exact {
				args = append(args, typ)
			}
		}
		if includeLegacyEmail {
			messageTypeClauses = append(messageTypeClauses,
				"(m.message_type = ? OR m.message_type IS NULL OR m.message_type = '')")
			args = append(args, "email")
		}
		clauses = append(clauses, "("+strings.Join(messageTypeClauses, " OR ")+")")
	}
	for _, term := range f.SenderTerms {
		predicate, _, senderArgs := search.SenderLookup(term, (&store.SQLiteDialect{}).UnicodeLowerExpression, (&store.SQLiteDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", b.senderEligibility())
		clauses = append(clauses, predicate)
		args = append(args, senderArgs...)
	}
	if f.SenderDomain != "" {
		clauses = append(clauses, search.SenderDomainCondition("?", b.senderEligibility()))
		args = append(args, f.SenderDomain)
	}
	for _, group := range f.SenderGroups {
		if len(group) == 0 {
			continue
		}
		inRecipient := inClause("mr.participant_id", group)
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = 'from'
				   AND %s
			)`, inRecipient))
		for _, id := range group {
			args = append(args, id)
		}
	}
	for _, group := range f.SenderExactGroups {
		if len(group) == 0 {
			continue
		}
		direct := inClause("m.sender_id", group)
		from := inClause("mr.participant_id", group)
		clauses = append(clauses, fmt.Sprintf(
			`((%s AND %s) OR EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = 'from'
				   AND NOT mr.is_relayed
				   AND %s
			))`, direct, identityindex.RelayAbsentExpr("m.id", "message_recipients"), from))
		for _, id := range group {
			args = append(args, id)
		}
		for _, id := range group {
			args = append(args, id)
		}
	}
	for _, group := range f.RecipientAnyGroups {
		if len(group) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type IN ('to', 'cc', 'bcc')
				   AND %s
			)`, inClause("mr.participant_id", group)))
		for _, id := range group {
			args = append(args, id)
		}
	}
	// Recipient filters: one EXISTS per group, matching participant_id.
	// Multiple groups for the same recipient type are AND'd so that
	// `to:alice to:bob` requires the message to have a `to` recipient
	// matching alice AND a `to` recipient matching bob.
	addRecipientGroups := func(recipientType string, groups [][]int64) {
		for _, ids := range groups {
			if len(ids) == 0 {
				continue
			}
			clauses = append(clauses, fmt.Sprintf(
				`EXISTS (
					SELECT 1 FROM message_recipients mr
					 WHERE mr.message_id = m.id
					   AND mr.recipient_type = '%s'
					   AND %s
				)`, recipientType, inClause("mr.participant_id", ids)))
			for _, id := range ids {
				args = append(args, id)
			}
		}
	}
	addRecipientGroups("to", f.ToGroups)
	addRecipientGroups("cc", f.CcGroups)
	addRecipientGroups("bcc", f.BccGroups)

	if f.HasAttachment != nil {
		clauses = append(clauses, "m.has_attachments = ?")
		args = append(args, *f.HasAttachment)
	}
	clauses = append(clauses, search.DateConditions(f.After, f.Before, f.TimedAfter, f.TimedBefore, "julianday(m.sent_at)", false, func(t time.Time) string {
		args = append(args, t.UTC().Format(time.RFC3339Nano))
		return "julianday(?)"
	})...)
	if f.LargerThan != nil {
		clauses = append(clauses, "m.size_estimate > ?")
		args = append(args, *f.LargerThan)
	}
	if f.SmallerThan != nil {
		clauses = append(clauses, "m.size_estimate < ?")
		args = append(args, *f.SmallerThan)
	}
	for _, term := range f.SubjectSubstrings {
		clauses = append(clauses, `m.subject IS NOT NULL AND `+sqliteutil.FoldFunction+`(m.subject) LIKE `+sqliteutil.FoldFunction+`(?) ESCAPE '\'`)
		args = append(args, "%"+escapeLikeSubject(term)+"%")
	}
	for _, filename := range f.FilenameSubstrings {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND `+sqliteutil.FoldFunction+`(fa.filename) LIKE `+sqliteutil.FoldFunction+`(?) ESCAPE '\')`)
		args = append(args, "%"+escapeLikeSubject(filename)+"%")
	}
	for _, term := range f.ListIDSubstrings {
		clauses = append(clauses, sqliteutil.UnicodeLowerFunction+`(COALESCE(m.list_id, '')) LIKE `+sqliteutil.UnicodeLowerFunction+`(?) ESCAPE '\'`)
		args = append(args, "%"+escapeLikeSubject(term)+"%")
	}
	for _, group := range f.ListIDExactGroups {
		if len(group) == 0 {
			continue
		}
		parts := make([]string, len(group))
		for i, listID := range group {
			parts[i] = sqliteutil.UnicodeLowerFunction + `(COALESCE(m.list_id, '')) = ` + sqliteutil.UnicodeLowerFunction + `(?)`
			args = append(args, listID)
		}
		clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
	}
	if f.ListID != "" {
		clauses = append(clauses, sqliteutil.UnicodeLowerFunction+`(COALESCE(m.list_id, '')) = `+sqliteutil.UnicodeLowerFunction+`(?)`)
		args = append(args, f.ListID)
	}
	// Label filters: one EXISTS per group, AND'd across groups so that
	// `label:promo label:billing` requires both labels to be present.
	for _, ids := range f.LabelGroups {
		if len(ids) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM message_labels ml WHERE ml.message_id = m.id AND %s)`,
			inClause("ml.label_id", ids)))
		for _, id := range ids {
			args = append(args, id)
		}
	}

	if !f.Exclude.IsEmpty() {
		clauses = append(clauses, b.buildSQLiteExclusionClauses(f.Exclude, func(v any) string {
			args = append(args, v)
			return "?"
		})...)
	}

	query := `SELECT m.id FROM messages m WHERE ` + strings.Join(clauses, " AND ")
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := b.mainDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("filter query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan filter id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate filter ids: %w", err)
	}
	return out, nil
}

func (b *Backend) buildSQLiteExclusionClauses(excl vector.FilterExclusions, bind func(any) string) []string {
	var clauses []string
	bindInt64In := func(col string, ids []int64) string {
		placeholders := make([]string, len(ids))
		for i, id := range ids {
			placeholders[i] = bind(id)
		}
		return col + " IN (" + strings.Join(placeholders, ",") + ")"
	}
	bindStringIn := func(col string, values []string) string {
		placeholders := make([]string, len(values))
		for i, v := range values {
			placeholders[i] = bind(v)
		}
		return col + " IN (" + strings.Join(placeholders, ",") + ")"
	}

	if len(excl.ConversationIDs) > 0 {
		clauses = append(clauses, "(m.conversation_id IS NULL OR NOT ("+bindInt64In("m.conversation_id", excl.ConversationIDs)+"))")
	}
	if len(excl.MessageTypes) > 0 {
		var exact []string
		includeLegacyEmail := false
		for _, typ := range excl.MessageTypes {
			if strings.EqualFold(typ, "email") {
				includeLegacyEmail = true
			} else {
				exact = append(exact, typ)
			}
		}
		var parts []string
		if len(exact) > 0 {
			parts = append(parts, bindStringIn("COALESCE(m.message_type, '')", exact))
		}
		if includeLegacyEmail {
			parts = append(parts, "(m.message_type = "+bind("email")+" OR m.message_type IS NULL OR m.message_type = '')")
		}
		clauses = append(clauses, "NOT ("+strings.Join(parts, " OR ")+")")
	}
	for _, term := range excl.SenderTerms {
		predicate, _, senderArgs := search.SenderLookup(term, (&store.SQLiteDialect{}).UnicodeLowerExpression, (&store.SQLiteDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", b.senderEligibility())
		for _, arg := range senderArgs {
			predicate = strings.Replace(predicate, "?", bind(arg), 1)
		}
		clauses = append(clauses, "NOT ("+predicate+")")
	}
	addExcludeRecipientGroups := func(recipientType string, groups [][]int64) {
		for _, ids := range groups {
			if len(ids) == 0 {
				continue
			}
			clauses = append(clauses, fmt.Sprintf(
				`NOT EXISTS (
					SELECT 1 FROM message_recipients mr
					 WHERE mr.message_id = m.id
					   AND mr.recipient_type = '%s'
					   AND %s
				)`, recipientType, bindInt64In("mr.participant_id", ids)))
		}
	}
	addExcludeRecipientGroups("to", excl.ToGroups)
	addExcludeRecipientGroups("cc", excl.CcGroups)
	addExcludeRecipientGroups("bcc", excl.BccGroups)

	for _, ids := range excl.LabelGroups {
		if len(ids) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`NOT EXISTS (SELECT 1 FROM message_labels ml WHERE ml.message_id = m.id AND %s)`,
			bindInt64In("ml.label_id", ids)))
	}
	if excl.HasAttachment != nil && *excl.HasAttachment {
		clauses = append(clauses, "COALESCE(m.has_attachments, 0) = 0")
	}
	if excl.After != nil {
		clauses = append(clauses, "(m.sent_at IS NULL OR julianday(m.sent_at) < julianday("+bind(excl.After.UTC().Format(time.RFC3339Nano))+"))")
	}
	if excl.Before != nil {
		clauses = append(clauses, "(m.sent_at IS NULL OR julianday(m.sent_at) >= julianday("+bind(excl.Before.UTC().Format(time.RFC3339Nano))+"))")
	}
	if excl.LargerThan != nil {
		clauses = append(clauses, "(m.size_estimate IS NULL OR m.size_estimate <= "+bind(*excl.LargerThan)+")")
	}
	if excl.SmallerThan != nil {
		clauses = append(clauses, "(m.size_estimate IS NULL OR m.size_estimate >= "+bind(*excl.SmallerThan)+")")
	}
	for _, term := range excl.SubjectSubstrings {
		clauses = append(clauses, `NOT (`+sqliteutil.FoldFunction+`(COALESCE(m.subject, '')) LIKE `+sqliteutil.FoldFunction+`(`+bind("%"+escapeLikeSubject(term)+"%")+`) ESCAPE '\')`)
	}
	for _, filename := range excl.FilenameSubstrings {
		clauses = append(clauses, `NOT EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND `+sqliteutil.FoldFunction+`(COALESCE(fa.filename, '')) LIKE `+sqliteutil.FoldFunction+`(`+bind("%"+escapeLikeSubject(filename)+"%")+`) ESCAPE '\')`)
	}
	for _, term := range excl.ListIDSubstrings {
		clauses = append(clauses, `NOT (`+sqliteutil.UnicodeLowerFunction+`(COALESCE(m.list_id, '')) LIKE `+sqliteutil.UnicodeLowerFunction+`(`+bind("%"+escapeLikeSubject(term)+"%")+`) ESCAPE '\')`)
	}
	clauses = append(clauses, search.ExcludedAccountConditionsBound(search.Exclusions{
		AccountAddrs:  excl.AccountAddrs,
		ReceivedAddrs: excl.ReceivedAddrs,
	}, "m", bind)...)
	if len(excl.TextTerms) > 0 {
		if ftsExpr := sqldialect.SQLiteFTSExcludeExpr(excl.TextTerms); ftsExpr != "" {
			clauses = append(clauses, "m.id NOT IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH "+bind(ftsExpr)+")")
		}
	}
	return clauses
}

// inClause returns "col IN (?,?,?)" for len(ids) placeholders. Caller
// must append the ids to the args slice in the same order.
func inClause(col string, ids []int64) string {
	placeholders := make([]string, len(ids))
	for i := range ids {
		placeholders[i] = "?"
	}
	return fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ","))
}

// inStringClause returns "col IN (?,?,?)" for string values. Caller must
// append the values to the args slice in the same order.
func inStringClause(col string, values []string) string {
	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = "?"
	}
	return fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ","))
}

// escapeLikeSubject escapes SQL LIKE special characters (%, _, \) so
// they match literally. Used with ESCAPE '\' to preserve semantics
// from the existing subject filter in internal/store/api.go.
func escapeLikeSubject(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// Delete removes the given messages from the specified generation in
// one transaction. Empty messageIDs is a no-op. Returns an error
// wrapping vector.ErrUnknownGeneration if gen does not exist.
func (b *Backend) Delete(ctx context.Context, gen vector.GenerationID, messageIDs []int64) error {
	if len(messageIDs) == 0 {
		return nil
	}

	var dim int
	err := b.db.QueryRowContext(ctx,
		`SELECT dimension FROM index_generations WHERE id = ?`, int64(gen)).Scan(&dim)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
	}
	if err != nil {
		return fmt.Errorf("lookup generation %d: %w", gen, err)
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Count distinct messages that will actually be removed before
	// issuing the deletes so we can apply a precise message_count
	// delta. Counting up-front keeps the helper symmetric with the
	// Upsert path and works correctly for multi-chunk messages — one
	// message contributes one to message_count regardless of how many
	// chunks it has.
	willDelete, err := countExistingMessages(ctx, tx, gen, messageIDs)
	if err != nil {
		return err
	}

	// deleteForMessageIDs removes vec0 rows by embedding ID before metadata.
	accelerator, err := b.readyAcceleratorForWrite(ctx, tx, gen, dim)
	if err != nil {
		return err
	}
	if err := deleteForMessageIDs(ctx, tx, VectorTableName(dim), acceleratorTable(accelerator), gen, messageIDs); err != nil {
		return err
	}
	if err := applyMessageCountDelta(ctx, tx, gen, -willDelete); err != nil {
		return err
	}
	if err := syncReadyAccelerator(ctx, tx, accelerator); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete tx: %w", err)
	}
	return nil
}

// PruneOrphanEmbeddings removes every message embedding whose authoritative
// message row has been hard-deleted. The main archive and vectors live in
// separate SQLite files, so the maintenance transaction opens the main file
// and attaches vectors.db on one pinned connection. Soft-deleted messages
// remain present in main.messages and are intentionally preserved.
func (b *Backend) PruneOrphanEmbeddings(ctx context.Context) (int64, error) {
	n, _, err := b.pruneEmbeddingBatch(ctx, false, false)
	return n, err
}

// PruneIneligibleEmbeddings reconciles current full eligibility in every generation.
func (b *Backend) PruneIneligibleEmbeddings(ctx context.Context) (int64, error) {
	if b.policyStore == nil {
		return 0, errors.New("policy cleanup requires PolicyStore")
	}
	var total int64
	first := true
	for {
		n, ledger, err := b.pruneEmbeddingBatch(ctx, true, first)
		first = false
		total += n
		if err != nil || (n == 0 && ledger == 0) {
			return total, err
		}
	}
}

func (b *Backend) pruneEmbeddingBatch(ctx context.Context, policy, resetProgress bool) (int64, int64, error) {
	var ledger int64
	if policy {
		release, err := b.policyStore.AcquireSQLiteConversationPolicyFence(ctx, store.ConversationPolicyExclusive)
		if err != nil {
			return 0, 0, err
		}
		defer release()
	}

	if b.mainPath == "" {
		return 0, 0, errors.New("prune orphan embeddings requires MainPath in Options")
	}
	conn, err := b.openFusedConn(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("open coordinated orphan prune: %w", err)
	}
	defer func() { _ = conn.Close() }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin orphan prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	orphanWhere := `NOT EXISTS (
		SELECT 1 FROM messages m WHERE m.id = e.message_id
	)`
	if policy {
		orphanWhere = `e.message_id IN (SELECT candidate.message_id FROM vec.embeddings candidate WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.id=candidate.message_id AND ` + store.FullMessageWhere("m") + `) GROUP BY candidate.message_id ORDER BY candidate.message_id LIMIT 500)`
	}

	var orphanDocsTombstoned bool
	if !policy {
		if _, err := tx.ExecContext(ctx, `DELETE FROM vec.embedding_checkpoints
			WHERE owner LIKE 'message:%'
			  AND NOT EXISTS (
				SELECT 1 FROM messages m
				WHERE m.id = CAST(substr(owner, 9) AS INTEGER)
				  AND 'message:' || m.id = owner
			  )`); err != nil {
			return 0, 0, fmt.Errorf("delete orphan embedding checkpoints: %w", err)
		}
		tombstoneRes, err := tx.ExecContext(ctx, `UPDATE vec.embedding_documents
			SET state = 'tombstoned'
			WHERE state = 'current'
			  AND EXISTS (
				SELECT 1 FROM vec.embedding_document_members dm
				WHERE dm.generation_id = vec.embedding_documents.generation_id
				  AND dm.document_key = vec.embedding_documents.document_key
				  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = dm.message_id)
			  )`)
		if err != nil {
			return 0, 0, fmt.Errorf("tombstone orphan embedding documents: %w", err)
		}
		if n, rowsErr := tombstoneRes.RowsAffected(); rowsErr == nil && n > 0 {
			orphanDocsTombstoned = true
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vec.embedding_checkpoints
			WHERE owner LIKE 'context:%'
			  AND EXISTS (
				SELECT 1 FROM vec.embedding_documents d
				WHERE d.generation_id = vec.embedding_checkpoints.generation_id
				  AND d.state = 'tombstoned'
				  AND 'context:' || d.document_key = vec.embedding_checkpoints.owner
			  )`); err != nil {
			return 0, 0, fmt.Errorf("delete tombstoned contextual embedding checkpoints: %w", err)
		}
		orphanWhere = `(NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = e.message_id) OR EXISTS (
			SELECT 1 FROM vec.embedding_document_members dm
			JOIN vec.embedding_documents d
			  ON d.generation_id = dm.generation_id AND d.document_key = dm.document_key
			WHERE dm.generation_id = e.generation_id
			  AND dm.message_id = e.message_id
			  AND d.state = 'tombstoned'
		))`
	}

	if policy {
		released, err := b.prunePolicyLedgerBatch(ctx, tx)
		if err != nil {
			return 0, 0, err
		}
		ledger = int64(len(released))
		if where := releasedMemberWhere("e", released); where != "" {
			orphanWhere = "(" + orphanWhere + " OR " + where + ")"
		}
		if resetProgress {
			if _, err := tx.ExecContext(ctx, `UPDATE vec.embed_watermark SET watermark_id=0 WHERE watermark_id<>0`); err != nil {
				return 0, 0, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE vec.embedding_document_progress SET reconcile_cursor='', journal_cursor='' WHERE reconcile_cursor<>'' OR journal_cursor<>''`); err != nil {
				return 0, 0, err
			}
			// Work captured before this reset must not write progress over it.
			if err := b.policyStore.InvalidateConversationPolicyWorkTx(ctx, tx); err != nil {
				return 0, 0, err
			}
		}
	}

	affectedRows, err := tx.QueryContext(ctx, `SELECT e.generation_id FROM vec.embeddings e WHERE `+orphanWhere+` GROUP BY e.generation_id ORDER BY e.generation_id`)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = affectedRows.Close() }()
	var affected []string
	for affectedRows.Next() {
		var id int64
		if err := affectedRows.Scan(&id); err != nil {
			return 0, 0, err
		}
		affected = append(affected, strconv.FormatInt(id, 10))
	}
	if err := affectedRows.Err(); err != nil {
		return 0, 0, err
	}

	var pruned int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT e.generation_id, e.message_id
			  FROM vec.embeddings e
			 WHERE `+orphanWhere+`
			 GROUP BY e.generation_id, e.message_id
		)`).Scan(&pruned); err != nil {
		return 0, 0, fmt.Errorf("count orphan embeddings: %w", err)
	}
	if pruned == 0 {
		if !policy {
			if _, err := tx.ExecContext(ctx, `DELETE FROM vec.embedding_document_members
				WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = message_id)
				   OR EXISTS (
					SELECT 1 FROM vec.embedding_documents d
					WHERE d.generation_id = vec.embedding_document_members.generation_id
					  AND d.document_key = vec.embedding_document_members.document_key
					  AND d.state = 'tombstoned'
				   )`); err != nil {
				return 0, 0, fmt.Errorf("delete orphan embedding document members: %w", err)
			}
			if orphanDocsTombstoned {
				if _, err := tx.ExecContext(ctx, `UPDATE vec.embedding_document_progress SET reconcile_cursor='', journal_cursor='' WHERE reconcile_cursor<>'' OR journal_cursor<>''`); err != nil {
					return 0, 0, fmt.Errorf("reset embedding document progress: %w", err)
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return 0, 0, fmt.Errorf("commit empty orphan prune: %w", err)
		}
		return 0, ledger, nil
	}

	accelerators, err := b.readyAcceleratorsForOrphanPrune(ctx, tx, orphanWhere)
	if err != nil {
		return 0, 0, err
	}
	for i := range accelerators {
		accelerator := &accelerators[i]
		if _, err := tx.ExecContext(ctx, `DELETE FROM vec.`+accelerator.TableName+` WHERE rowid IN (
			SELECT e.embedding_id FROM vec.embeddings e
			WHERE e.generation_id = ? AND `+orphanWhere+`
		)`, int64(accelerator.GenerationID)); err != nil {
			return 0, 0, fmt.Errorf("delete orphan accelerator vectors for generation %d: %w",
				accelerator.GenerationID, err)
		}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT g.dimension
		  FROM vec.embeddings e
		  JOIN vec.index_generations g ON g.id = e.generation_id
		 WHERE `+orphanWhere+`
		 GROUP BY g.dimension
		 ORDER BY g.dimension`)
	if err != nil {
		return 0, 0, fmt.Errorf("list orphan embedding dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var dimensions []int
	for rows.Next() {
		var dimension int
		if err := rows.Scan(&dimension); err != nil {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("scan orphan embedding dimension: %w", err)
		}
		if dimension <= 0 {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("invalid orphan embedding dimension %d", dimension)
		}
		dimensions = append(dimensions, dimension)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, fmt.Errorf("close orphan embedding dimensions: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate orphan embedding dimensions: %w", err)
	}

	for _, dimension := range dimensions {
		vecTable := "vec." + VectorTableName(dimension)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			DELETE FROM %s
			 WHERE embedding_id IN (
				SELECT e.embedding_id
				  FROM vec.embeddings e
				  JOIN vec.index_generations g ON g.id = e.generation_id
				 WHERE g.dimension = ? AND %s
			 )`, vecTable, orphanWhere), dimension); err != nil {
			return 0, 0, fmt.Errorf("delete orphan vectors for dimension %d: %w", dimension, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM vec.embeddings AS e
		 WHERE `+orphanWhere); err != nil {
		return 0, 0, fmt.Errorf("delete orphan embedding metadata: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE vec.index_generations AS g
		   SET message_count = (
			SELECT COUNT(DISTINCT e.message_id)
			  FROM vec.embeddings e
			 WHERE e.generation_id = g.id
		   ) WHERE g.id IN (`+strings.Join(affected, ",")+`)`); err != nil {
		return 0, 0, fmt.Errorf("repair generation message counts: %w", err)
	}
	for i := range accelerators {
		if err := syncReadyAcceleratorSchema(ctx, tx, &accelerators[i], "vec."); err != nil {
			return 0, 0, err
		}
	}
	if !policy {
		if _, err := tx.ExecContext(ctx, `DELETE FROM vec.embedding_document_members
			WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = message_id)
			   OR EXISTS (
				SELECT 1 FROM vec.embedding_documents d
				WHERE d.generation_id = vec.embedding_document_members.generation_id
				  AND d.document_key = vec.embedding_document_members.document_key
				  AND d.state = 'tombstoned'
			   )`); err != nil {
			return 0, 0, fmt.Errorf("delete orphan embedding document members: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE vec.embed_watermark SET watermark_id=0 WHERE watermark_id<>0`); err != nil {
			return 0, 0, fmt.Errorf("reset embed watermark after orphan prune: %w", err)
		}
		if orphanDocsTombstoned {
			if _, err := tx.ExecContext(ctx, `UPDATE vec.embedding_document_progress SET reconcile_cursor='', journal_cursor='' WHERE reconcile_cursor<>'' OR journal_cursor<>''`); err != nil {
				return 0, 0, fmt.Errorf("reset embedding document progress: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit orphan prune: %w", err)
	}
	return pruned, ledger, nil
}

func (b *Backend) readyAcceleratorsForOrphanPrune(
	ctx context.Context,
	tx *sql.Tx,
	orphanWhere string,
) ([]AcceleratorStatus, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT a.generation_id, a.dimension FROM vec.vector_accelerators a
		 WHERE a.state = 'ready' AND EXISTS (
		     SELECT 1 FROM vec.embeddings e
		      WHERE e.generation_id = a.generation_id AND `+orphanWhere+`
		 )`)
	if err != nil {
		return nil, fmt.Errorf("list accelerators for orphan prune: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []AcceleratorStatus
	for rows.Next() {
		var candidate AcceleratorStatus
		if err := rows.Scan(&candidate.GenerationID, &candidate.Dimension); err != nil {
			return nil, fmt.Errorf("scan orphan-prune generation: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate orphan-prune generations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close orphan-prune generations: %w", err)
	}
	var eligible []AcceleratorStatus
	for _, candidate := range candidates {
		accelerator, err := b.readyAcceleratorQuery(ctx, tx, candidate.GenerationID, candidate.Dimension, "vec.")
		if err != nil {
			return nil, err
		}
		if accelerator != nil {
			eligible = append(eligible, *accelerator)
		}
	}
	return eligible, nil
}

// Stats returns counts for the given generation. When gen == 0, counts
// are aggregated across all generations. Returns an error wrapping
// vector.ErrUnknownGeneration if gen != 0 and the generation does not
// exist, so callers can distinguish a bad gen id from a valid-but-empty
// generation. StorageBytes is left zero here; it is derived from the
// vectors.db file size by the caller.
func (b *Backend) Stats(ctx context.Context, gen vector.GenerationID) (vector.Stats, error) {
	var s vector.Stats
	where := "WHERE generation_id = ?"
	args := []any{int64(gen)}
	if gen == 0 {
		where, args = "", nil
	} else {
		var exists int
		err := b.db.QueryRowContext(ctx,
			`SELECT 1 FROM index_generations WHERE id = ?`, int64(gen)).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return s, fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
		}
		if err != nil {
			return s, fmt.Errorf("lookup generation %d: %w", gen, err)
		}
	}

	// Count distinct messages, not rows. After chunking each long
	// message occupies multiple rows in the embeddings table, but the
	// "EmbeddingCount" semantic across the codebase (progress bar
	// denominator, generation summary, etc.) is "how many messages are
	// embedded" — counting rows would inflate by avg_chunks_per_msg
	// and break Done/Total invariants in internal/vector/stats.go.
	//
	// The aggregate path (gen == 0) counts DISTINCT (generation_id,
	// message_id) pairs rather than DISTINCT message_id alone: a
	// message that lives in both the active and a building generation
	// represents two units of embedded work, and the aggregate Stats
	// view exists precisely so operators can see total work done
	// across generations. Per-generation paths are already constrained
	// by the WHERE clause, so DISTINCT message_id there has no
	// undercount hazard.
	embeddingCountSQL := `SELECT COUNT(DISTINCT message_id) FROM embeddings ` + where
	if gen == 0 {
		embeddingCountSQL = `SELECT COUNT(*) FROM (SELECT DISTINCT generation_id, message_id FROM embeddings)`
	}
	if err := b.db.QueryRowContext(ctx, embeddingCountSQL, args...).Scan(&s.EmbeddingCount); err != nil {
		return s, fmt.Errorf("count embeddings: %w", err)
	}
	// PendingCount is now "messages still needing embedding for this
	// generation" (embed_gen <> gen), read from the main DB rather than a
	// queue table. The aggregate path (gen == 0) has no single target
	// generation, so it reports 0 — the StatsView consumer sums per-gen
	// pending across the active/building generations anyway. A nil mainDB
	// (e.g. management commands that open the backend without the main
	// handle) reports 0 rather than failing Stats.
	if gen != 0 && b.mainDB != nil {
		missingWhere, missingArgs := b.missingCoverageWhere(int64(gen))
		if err := b.mainDB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE `+missingWhere,
			missingArgs...).Scan(&s.PendingCount); err != nil {
			return s, fmt.Errorf("count missing: %w", err)
		}
	}
	return s, nil
}

// EmbeddedMessageCount returns the number of in-scope LIVE messages that
// are stamped for gen (embed_gen = gen) AND actually have at least one
// vector for the generation. Used by the coverage readout to split stamped
// messages into embedded vs blank. Counts distinct messages (not chunk
// rows) so a long, multi-chunk message counts once, matching the
// EmbeddingCount semantic elsewhere.
//
// The liveness + stamped filter is REQUIRED for the coverage invariant
// live == embedded + blank + missing to hold. A non-live message
// (soft-deleted via deleted_at / deleted_from_source_at, or a dedup
// loser) keeps its embedding rows — Backend.Delete has no production
// callers — so an unfiltered COUNT(DISTINCT message_id) over the
// embeddings table can exceed stamped (which is live-only), driving
// blank = stamped - embedded negative (clamped to 0) and breaking the
// invariant (EMBEDDED could display larger than LIVE).
//
// Cross-DB on SQLite: embeddings live in vectors.db (b.db) while messages
// + embed_gen live in main.db (b.mainDB), two separate *sql.DB handles, so
// this cannot be a single JOIN. ATTACH is not used because it does not
// persist reliably across database/sql pooled connections. Instead we
// mirror the established cross-DB pattern (see dropDeletedFromSource):
// pull the distinct embedded message ids from vectors.db, then intersect
// them against the live+stamped set in main.db via json_each. A nil
// mainDB (management commands that opened the backend without the main
// handle) falls back to the unfiltered vectors.db count.
func (b *Backend) EmbeddedMessageCount(ctx context.Context, gen vector.GenerationID) (int64, error) {
	if b.mainDB == nil {
		var n int64
		if err := b.db.QueryRowContext(ctx,
			`SELECT COUNT(DISTINCT message_id) FROM embeddings WHERE generation_id = ?`,
			int64(gen)).Scan(&n); err != nil {
			return 0, fmt.Errorf("count embedded messages: %w", err)
		}
		return n, nil
	}

	// Step 1 (vectors.db): distinct message ids with >=1 vector for gen.
	rows, err := b.db.QueryContext(ctx,
		`SELECT DISTINCT message_id FROM embeddings WHERE generation_id = ?`,
		int64(gen))
	if err != nil {
		return 0, fmt.Errorf("list embedded message ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("scan embedded message id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate embedded message ids: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// Step 2 (main.db): how many of those are in-scope, live, AND stamped for gen.
	blob, err := json.Marshal(ids, json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("encode embedded ids: %w", err)
	}
	where := `id IN (SELECT value FROM json_each(?))
		    AND embed_gen = ?
		    AND ` + b.liveMessageWhere("")
	args := []any{string(blob), int64(gen)}
	if len(b.scope.MessageTypes) > 0 {
		placeholders := make([]string, len(b.scope.MessageTypes))
		for i, typ := range b.scope.MessageTypes {
			placeholders[i] = "?"
			args = append(args, typ)
		}
		where += fmt.Sprintf(" AND message_type IN (%s)", strings.Join(placeholders, ","))
	}
	if len(b.scope.SourceIDs) > 0 {
		placeholders := make([]string, len(b.scope.SourceIDs))
		for i, id := range b.scope.SourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where += fmt.Sprintf(" AND source_id IN (%s)", strings.Join(placeholders, ","))
	}
	var n int64
	if err := b.mainDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE `+where,
		args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count live embedded messages: %w", err)
	}
	return n, nil
}

// Materialize the bounded input once and probe the generation/message index.
// CROSS JOIN keeps the batch outermost; SQLite otherwise may scan the whole
// generation and build an automatic index over the revision batch.
const filteredEmbeddedMessageCountSQL = `
 WITH current_revisions(message_id, embedding_revision) AS MATERIALIZED (
  SELECT CAST(json_extract(pair.value, '$[0]') AS INTEGER),
         CAST(json_extract(pair.value, '$[1]') AS INTEGER)
  FROM json_each(?) pair
 )
 SELECT COUNT(DISTINCT e.message_id)
 FROM current_revisions current_revision
 CROSS JOIN embeddings e ON e.generation_id = ?
  AND e.message_id = current_revision.message_id
  AND e.embedding_revision = current_revision.embedding_revision`

// EmbeddedMessageCountForIDs intersects a DuckDB-resolved canonical context
// with the selected vector generation inside vectors.db.
func (b *Backend) EmbeddedMessageCountForIDs(ctx context.Context, gen vector.GenerationID, messageIDs []int64) (int64, error) {
	if len(messageIDs) == 0 {
		return 0, nil
	}
	if len(messageIDs) > vector.FilteredCoverageBatchSize {
		return 0, fmt.Errorf("%w: got %d, maximum %d", vector.ErrCoverageBatchTooLarge, len(messageIDs), vector.FilteredCoverageBatchSize)
	}
	if b.mainDB == nil {
		return 0, errors.New("filtered coverage requires the main message database")
	}
	encoded, err := json.Marshal(messageIDs, json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("encode coverage message ids: %w", err)
	}
	rows, err := b.mainDB.QueryContext(ctx, `
		SELECT m.id, m.embedding_revision
		FROM messages m
		WHERE m.id IN (SELECT value FROM json_each(?))
		  AND m.embed_gen = ?
		  AND `+b.liveMessageWhere("m"), string(encoded), int64(gen))
	if err != nil {
		return 0, fmt.Errorf("list live stamped coverage messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	revisions := make(map[int64]int64, len(messageIDs))
	for rows.Next() {
		var id, revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return 0, fmt.Errorf("scan live stamped coverage message: %w", err)
		}
		revisions[id] = revision
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate live stamped coverage messages: %w", err)
	}
	if len(revisions) == 0 {
		return 0, nil
	}
	revisionPairs, err := encodeEmbeddingRevisionPairs(revisions)
	if err != nil {
		return 0, err
	}
	var count int64
	if err := b.db.QueryRowContext(ctx, filteredEmbeddedMessageCountSQL,
		revisionPairs, int64(gen)).Scan(&count); err != nil {
		return 0, fmt.Errorf("count filtered embedded messages: %w", err)
	}
	return count, nil
}

// EmbeddedMessageCountForSnapshot counts generation vectors among the
// live, stamped message IDs captured by a main-database read snapshot.
func (b *Backend) EmbeddedMessageCountForSnapshot(
	ctx context.Context, gen vector.GenerationID, stampedRevisions map[int64]int64,
) (int64, error) {
	if len(stampedRevisions) == 0 {
		return 0, nil
	}
	if len(stampedRevisions) > vector.FilteredCoverageBatchSize {
		return 0, fmt.Errorf("%w: got %d, maximum %d",
			vector.ErrCoverageBatchTooLarge, len(stampedRevisions), vector.FilteredCoverageBatchSize)
	}
	revisionPairs, err := encodeEmbeddingRevisionPairs(stampedRevisions)
	if err != nil {
		return 0, err
	}
	var count int64
	if err := b.db.QueryRowContext(ctx, filteredEmbeddedMessageCountSQL,
		revisionPairs, int64(gen)).Scan(&count); err != nil {
		return 0, fmt.Errorf("count snapshot embedded messages: %w", err)
	}
	return count, nil
}

// ScoreMessageChunks scores every embedded chunk of messageID in gen
// against queryVec. Results are sorted by score descending (best first).
func (b *Backend) ScoreMessageChunks(ctx context.Context, gen vector.GenerationID, messageID int64, queryVec []float32) ([]vector.ChunkHit, error) {
	release, err := b.acquirePolicyPublication(ctx, []int64{messageID})
	if errors.Is(err, store.ErrConversationPolicyStale) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer release()
	var currentRevision int64
	if b.policyStore != nil {
		revisions, err := b.currentEmbeddingRevisions(ctx, []int64{messageID})
		if err != nil {
			return nil, err
		}
		var ok bool
		currentRevision, ok = revisions[messageID]
		if !ok {
			return nil, nil
		}
	}

	if len(queryVec) == 0 {
		return nil, errors.New("score message chunks: empty query vector")
	}

	var dim int
	err = b.db.QueryRowContext(ctx,
		`SELECT dimension FROM index_generations WHERE id = ?`, int64(gen)).Scan(&dim)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, gen)
	}
	if err != nil {
		return nil, fmt.Errorf("lookup generation %d: %w", gen, err)
	}
	if len(queryVec) != dim {
		return nil, fmt.Errorf("%w: query has %d dims, gen has %d",
			vector.ErrDimensionMismatch, len(queryVec), dim)
	}
	vecTable := VectorTableName(dim)

	q := fmt.Sprintf(`
		SELECT e.embedding_revision, e.chunk_index, e.chunk_char_start, e.chunk_char_end, e.source_basis, v.embedding
		  FROM embeddings e
		  JOIN %s v ON v.embedding_id = e.embedding_id
		 WHERE e.generation_id = ?
		   AND v.generation_id = ?
		   AND e.message_id = ?
		 ORDER BY e.chunk_index ASC`, vecTable)

	rows, err := b.db.QueryContext(ctx, q, int64(gen), int64(gen), messageID)
	if err != nil {
		return nil, normalizeContextErr(ctx, fmt.Errorf("load message chunks: %w", err))
	}
	defer func() { _ = rows.Close() }()

	var hits []vector.ChunkHit
	for rows.Next() {
		var revision int64
		var idx, start, end int
		var basis vector.SourceBasis
		var blob []byte
		if err := rows.Scan(&revision, &idx, &start, &end, &basis, &blob); err != nil {
			return nil, fmt.Errorf("scan chunk row: %w", err)
		}
		if b.policyStore != nil && revision != currentRevision {
			continue
		}
		vec, err := blobToFloat32(blob, dim)
		if err != nil {
			return nil, fmt.Errorf("decode chunk %d vector: %w", idx, err)
		}
		dist := l2Distance(vec, queryVec)
		hits = append(hits, vector.ChunkHit{
			ChunkIndex:     idx,
			ChunkCharStart: start,
			ChunkCharEnd:   end,
			SourceBasis:    basis,
			Score:          1.0 - dist,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunk rows: %w", err)
	}
	if b.policyStore != nil {
		latest, err := b.currentEmbeddingRevisions(ctx, []int64{messageID})
		if err != nil {
			return nil, err
		}
		if latest[messageID] != currentRevision {
			return nil, nil
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ChunkIndex < hits[j].ChunkIndex
	})
	return hits, nil
}

// l2Distance returns the Euclidean distance between two equal-length
// vectors. sqlite-vec's MATCH distance uses L2, so this keeps
// within-message chunk scores aligned with corpus search scores.
func l2Distance(a, b []float32) float64 {
	var sum float64
	for i := range a {
		d := float64(a[i] - b[i])
		sum += d * d
	}
	return math.Sqrt(sum)
}
