// Package store provides database access for msgvault.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/sqliteplanner"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

//go:embed schema.sql schema_sqlite.sql schema_pg.sql
var schemaFS embed.FS

// HNSWEfSearch is the per-connection value applied to pgvector's
// hnsw.ef_search GUC (via RuntimeParams in postgresConnConfig). It must
// be >= the largest inner ANN LIMIT the vector backend issues so the
// HNSW index does not throttle the over-fetch below k. The fused ANN
// path's inner LIMIT is (KPerSignal+1)*fusedANNChunksPerMessage ≈ 808 at
// the default KPerSignal=100; 1000 covers that worst case with headroom
// while keeping per-query latency bounded. The candidate-widening loop in
// the pgvector backend can grow the inner LIMIT beyond this for
// pathological multi-chunk corpora; in that regime recall is best-effort.
const HNSWEfSearch = 1000

// Store provides database operations for msgvault.
//
// The db field wraps a *sql.DB with a thin logging adapter that
// emits slog records for every Query / Exec / QueryRow call.
// Because loggedDB embeds *sql.DB and overrides the instrumented
// methods, existing store code that does s.db.Query(...) compiles
// unchanged and automatically routes through the logger.
type Store struct {
	version              archiveVersion
	db                   *loggedDB
	dbPath               string
	sqliteFilesystemPath string
	dialect              Dialect
	readOnly             bool        // Opened via OpenReadOnly; skips WAL checkpoint on close
	fts5Available        atomic.Bool // Whether messages_fts exists and writes should maintain it
	fts5SearchReady      atomic.Bool // Whether messages_fts is populated for search reads
	schemaWriteUnready   atomic.Bool // True while deferred ON CONFLICT uniqueness migrations have not completed
	evidenceErasePending atomic.Bool // True while deferred deleted-message evidence erasure has not completed
	closeCleanup         func()
	// directoryProjectionReady becomes true only after InitSchema has created
	// the projection tables and dirty-marking triggers. Every writable Store
	// transaction then refreshes its affected Directory rows before commit.
	directoryProjectionReady bool

	// syncGeneration is immutable metadata on a per-run Store view.
	// Mutating transactions on that view fence the exact running source
	// generation before touching archive rows. The shared Store remains
	// unscoped so unrelated maintenance and concurrent source syncs do not
	// share mutable run state.
	syncGeneration *syncGeneration
	syncBase       *Store
	// syncExecutionLocks is shared with sync-scoped views. Each held lock is
	// owned by the worker process, not by a durable sync_runs row.
	syncExecutionLocks *syncExecutionLockState

	cardDAVPersonOperationsMu sync.Mutex
	cardDAVPersonOperations   map[int64]*cardDAVPersonOperation

	// The daemon owns one Store. Consent changes wait for in-flight provider
	// requests, without holding an archive transaction during network I/O.
	personMatchConsentMu       sync.RWMutex
	conversationPolicyMu       sync.RWMutex
	conversationPolicyLockPath string

	planner sqliteplanner.Pool
	// ingestPlannerMu serializes mid-import SQLite planner refreshes.
	ingestPlannerMu          sync.Mutex
	ingestMessagesPending    atomic.Int64
	ingestPlannerNextCheck   atomic.Int64
	ingestStatsReloadPending atomic.Bool
	// syncOptimizeMu guards lastSyncOptimize, which throttles the planner
	// maintenance a successful sync triggers (see optimizeAfterSync).
	syncOptimizeMu   sync.Mutex
	lastSyncOptimize time.Time
	// walTruncateMu guards lastWALTruncateAttempt, which throttles post-sync
	// oversized-WAL truncation so a long-lived reader does not stall every sync.
	walTruncateMu          sync.Mutex
	lastWALTruncateAttempt time.Time
	// syncOptimizeNow, walTruncateNow, walTruncateThreshold,
	// checkpointRetryBackoff, ingestPlannerMinGrowth, and ingestPlannerHook
	// are test seams, nil/zero in production.
	syncOptimizeNow        func() time.Time
	syncOptimizeHook       func()
	ingestPlannerMinGrowth int64
	ingestPlannerHook      func()
	walTruncateNow         func() time.Time
	walTruncateThreshold   atomic.Int64
	checkpointRetryBackoff []time.Duration
	// meetingChoiceBatch is a test seam for the endpoints that one meeting choice
	// lookup reads. Zero uses meetingChoiceBatchSize.
	meetingChoiceBatch int

	// scoringCandidatesPerClaim is a test seam for the candidates that one
	// judgment claim examines. Zero uses maxScoringCandidatesPerClaim.
	scoringCandidatesPerClaim int
	// Test-only seams into migration, backfill, and transaction paths, nil in
	// production and settable only from test files. They belong to the
	// Store rather than the package because more than one Store can be
	// active at once inside a single test binary — test fixtures build their
	// schemas concurrently — and a hook installed by one test must never fire
	// on another Store's work. As package-level variables
	// they were also a data race between a test that installs one and any
	// concurrent migration that reads it.
	initSchemaWindowHook                  func()
	beforeLargeIndexBuildHook             func()
	attributeSeedReadHook                 func(slug string)
	relationshipSeedReadHook              func(slug string)
	organizationProfileRootReadHook       func()
	contentChangedBackfillBatchHook       func(fromID, toID int64) error
	gmailSnippetUnescapeBatchHook         func(fromID, toID int64) error
	backfillFTSBatchErrHook               func(fromID, toID int64) error
	attachmentRoleRepairPreparedHook      func()
	listIDRepairBeforeApplyHook           func()
	listIDRepairAfterScanHook             func(context.Context, *loggedTx, []listIDRepairUpdate) error
	listIDRepairAfterFingerprintLockHook  func()
	imapLabelRepairPerMessageHook         func(messageID int64)
	attributionAfterLockHook              func(sourceIDs []int64)
	accountAttributionAfterReadHook       func(messageID int64)
	chatMembersAfterClaimHook             func()
	cardDAVConflictResolveSnapshotHook    func()
	cardDAVReviewPersonLockHook           func()
	cardDAVCollisionIdentityLockHook      func()
	cardDAVPublicationStateReadHook       func()
	identityMatchAcceptBeforeDecisionHook func()
	identityMatchReviewAfterDecisionHook  func()
	senderRepairMessageLockHook           func()
	personOperationBeforeIdentityLockHook func()
	sourceMergeBeforeIdentityLockHook     func()
	sourceMergeAfterJournalCheckHook      func()
	personMergeAfterSnapshotHook          func()
	personMatchBlockingBeforeLockHook     func()
	personEnrichmentClock                 func() time.Time
	enrichmentHooks                       ledger.Hooks
	ensureConversationFastPathHook        func()
	policyCommitBeforeClaimHook           func()
	personEnrichmentOwnershipBarrier      func(phase string, tx *loggedTx)

	// Zero means "use the production batch size"; see
	// contentChangedBackfillBatch and rfc822IDBackfillBatch. Per-Store for
	// the same reason.
	contentChangedBackfillBatchSizeOverride int64
	gmailSnippetUnescapeBatchSizeOverride   int
	// accountRepairPageSizeOverride shrinks account-attribution repair pages in tests.
	accountRepairPageSizeOverride     int
	rfc822IDBackfillBatchSizeOverride int
	// Zero means "use the production limit"; tests shrink these so paging and
	// cap paths run against small fixtures.
	accountRawPrefixOverride              int
	accountHeaderBytesOverride            int64
	emailReplyBatchSizeOverride           int
	loopChunkConversationsOverride        int
	filenameDiscoveryBatchSizeOverride    int
	filenameCandidateLimitOverride        int
	filenamePostingLimitOverride          int
	filenamePostingPageOverride           int
	filenameProvenanceLimitOverride       int
	sourceMergeBatchSizeOverride          int
	directoryInitialChunkOverride         int
	personTierPageSizeOverride            int
	employmentPageSizeOverride            int
	maxMeetingRawBytesOverride            int64
	meetingSuggestionCandidateCapOverride int
	maxSenderRelationshipMessagesOverride int
}

// Hot import writes carry trigger programs whose compilation dominated CPU time.
// Cache statements per connection; reset entries hold no transactions or locks.
// 128 fits ~33-64 statements plus recipient variants; larger caches were no faster and use more memory.
const sqliteStmtCacheParams = "&_stmt_cache_size=128"

// Placeholders for SQL that runs for every saved message. SQLite lets the value
// bound to a bare "column = ?" influence the plan when the query has a join or
// ORDER BY, or when a partial index compares that column to a constant. The
// driver clears bindings before each reuse, which expires such a statement and
// recompiles it, with all its triggers, on every call. The planner does not look
// inside a cast, so these keep the cached statement usable.
//
// The cast also hides the value when it could pick a better plan. Go back to a
// bare "?" in a query that should use a partial index on the compared column,
// and review every use before building SQLite with STAT4 statistics.
const (
	bigintParam = "CAST(? AS BIGINT)"
	textParam   = "CAST(? AS TEXT)"
)

// synchronous=FULL + fullfsync=true protects WAL writes against OS/power crashes
// (NORMAL only protects against process crashes). msgvault is commonly run as a
// laptop daemon (`msgvault serve`) where sleep/wake, forced reboots, and OOM kills
// give many opportunities to leave a torn page on disk; the write volume is tiny
// so the durability cost is negligible. fullfsync is macOS-only (F_FULLFSYNC
// fcntl) and a no-op on other platforms.
const defaultSQLiteParams = "?_journal_mode=WAL&_busy_timeout=30000&_synchronous=FULL&_fullfsync=true&_foreign_keys=ON" + sqliteStmtCacheParams

// sqlitePoolSize bounds open SQLite connections. All of them stay idle in the
// pool: each connection has its own page cache and preloads the metadata FTS
// tables when it opens, and RunIndependentReads uses several at once, so
// closing and reopening extras would repeat that work on every request.
const sqlitePoolSize = 4

func setSQLitePoolSize(db *sql.DB) {
	db.SetMaxOpenConns(sqlitePoolSize)
	db.SetMaxIdleConns(sqlitePoolSize)
}

// IsPostgresURL returns true if the path looks like a PostgreSQL connection URL
// or libpq keyword/value connection string.
// Exported so cmd-side helpers can decide whether to skip SQLite-only code
// paths (e.g., the Parquet analytics cache) without first opening a Store.
func IsPostgresURL(dbPath string) bool {
	return sqliteutil.IsPostgresDSN(dbPath)
}

// testSQLiteParams configures SQLite for ephemeral test databases: WAL mode
// for concurrency parity with production, but synchronous=OFF (no fsync per
// commit). Test DBs live in t.TempDir() and are discarded at test exit, so
// durability against OS crashes is irrelevant — and on slow-fsync platforms
// like Windows CI runners, the production FULL setting can push bulk-import
// tests past their timing tripwires. The statement cache is larger because the
// tests of a package share connections and run far more kinds of statements
// than one daemon.
const testSQLiteParams = "?_journal_mode=WAL&_busy_timeout=30000&_synchronous=OFF&_foreign_keys=ON&_stmt_cache_size=1024"

// Open opens or creates the database at the given path.
// If dbPath is a postgres:// or postgresql:// URL, opens a PostgreSQL connection.
// Otherwise, opens a SQLite database at the file path.
func Open(dbPath string) (*Store, error) {
	return OpenContext(context.Background(), dbPath)
}

// OpenContext opens or creates a database at dbPath and cancels connection
// setup and capability probes when ctx is canceled.
func OpenContext(ctx context.Context, dbPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if IsPostgresURL(dbPath) {
		return OpenPostgresContext(ctx, dbPath)
	}
	if err := sqliteutil.ValidateSQLiteDSN(dbPath); err != nil {
		return nil, err
	}
	return openSQLiteContext(ctx, dbPath, defaultSQLiteParams)
}

// OpenForTest opens or creates a database tuned for test use: ephemeral,
// fast, with durability disabled. PostgreSQL URLs go through the normal
// connection path (durability is a server-side concern there).
//
// Not for production use — a process crash mid-test can leave a corrupt
// database, which is fine because tests recreate it from scratch.
func OpenForTest(ctx context.Context, dbPath string) (*Store, error) {
	if IsPostgresURL(dbPath) {
		return openPostgres(ctx, dbPath)
	}
	return openSQLiteContext(ctx, dbPath, testSQLiteParams)
}

// openSQLiteContext opens a SQLite database at the given file path with the
// supplied DSN parameters appended.
func openSQLiteContext(ctx context.Context, dbPath, params string) (opened *Store, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !sqliteutil.Available {
		return nil, errors.New("SQLite requires a build with CGO enabled; use PostgreSQL with this build")
	}
	normalizedDSN, filesystemPath, err := sqliteutil.ResolveDSN(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve SQLite database path: %w", err)
	}
	// Ensure directory exists (skip for in-memory databases)
	if dbPath != ":memory:" && !strings.Contains(dbPath, ":memory:") {
		dir := filepath.Dir(filesystemPath)
		// #nosec G703 -- dbPath is the caller-selected database location; creating its parent is intentional.
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	dsn := appendSQLiteParams(normalizedDSN, params)
	db, err := sql.Open(sqliteutil.DriverName(), dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// A request's SQL logger can panic during the initial probes.
	defer func() {
		if opened == nil {
			_ = db.Close()
		}
	}()

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping database: %w", err)
	}

	// SQLite with WAL supports one writer + multiple readers.
	// Allow enough connections for concurrent reads (TUI async
	// queries, FTS backfill) while SQLite handles write serialization.
	// Exception: :memory: databases are per-connection, so multiple
	// connections would create separate databases.
	if dbPath == ":memory:" || strings.Contains(dbPath, ":memory:") {
		db.SetMaxOpenConns(1)
	} else {
		setSQLitePoolSize(db)
	}

	return newSQLiteStore(ctx, db, dbPath, filesystemPath)
}

// newSQLiteStore wraps an open SQLite pool. The caller closes db on error.
func newSQLiteStore(ctx context.Context, db *sql.DB, dbPath, filesystemPath string) (*Store, error) {
	dialect := &SQLiteDialect{}
	if err := dialect.InitConn(db); err != nil {
		return nil, fmt.Errorf("init connection: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s := &Store{
		db:                   newLoggedDB(db, dialect.Rebind),
		dbPath:               dbPath,
		sqliteFilesystemPath: filesystemPath,
		dialect:              dialect,
		syncExecutionLocks:   newSyncExecutionLockState(),
	}

	if err := s.initializeConversationPolicyFence(ctx); err != nil {
		return nil, err
	}

	// Probe like the read-only opens do: a Store must know whether full-text
	// search is available in the database it just opened. InitSchema re-probes
	// after creating the FTS objects, so a caller that initializes a fresh
	// database still gets the right answer; a caller that opens an already
	// initialized one no longer has to run InitSchema to learn it.
	//
	available, err := dialect.FTSAvailable(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("probe FTS availability: %w", err)
	}
	s.setFTS5Available(available)
	if err := s.detectDirectoryProjectionReadiness(ctx); err != nil {
		return nil, err
	}

	return s, nil
}

// RenewForTest returns a new SQLite Store on the connections of s, which the
// caller must stop using. It keeps none of the caches, hooks or limits that a
// test set on s. Loading the schema and compiling SQL again for every test
// archive would take most of the time of a small test.
func (s *Store) RenewForTest(ctx context.Context) (*Store, error) {
	if s.IsPostgreSQL() {
		return nil, errors.New("RenewForTest needs a SQLite store")
	}
	if err := s.releaseAllSyncExecutionLocks(); err != nil {
		return nil, err
	}
	s.version.close()
	setSQLitePoolSize(s.db.DB)
	return newSQLiteStore(ctx, s.db.DB, s.dbPath, s.sqliteFilesystemPath)
}

func appendSQLiteParams(dsn, params string) string {
	if params == "" {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&" + strings.TrimPrefix(params, "?")
	}
	return dsn + params
}

// openPostgres opens a PostgreSQL database using the given connection URL.
func openPostgres(ctx context.Context, dbURL string) (*Store, error) {
	return OpenPostgresContext(ctx, dbURL)
}

// OpenPostgresContext opens PostgreSQL explicitly, accepting a URL or libpq keyword DSN.
// Unlike OpenContext, it does not interpret a non-URL input as a SQLite path.
func OpenPostgresContext(ctx context.Context, dbURL string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, cleanup, err := openPostgresDB(dbURL, false)
	if err != nil {
		return nil, err
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		cleanup()
		return nil, fmt.Errorf("ping PostgreSQL: %w", err)
	}

	// PostgreSQL supports full concurrency — use a larger pool than SQLite.
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	dialect := &PostgreSQLDialect{}
	if err := dialect.InitConn(db); err != nil {
		_ = db.Close()
		cleanup()
		return nil, fmt.Errorf("init PostgreSQL connection: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = db.Close()
		cleanup()
		return nil, err
	}

	s := &Store{
		db:                 newPostgresLoggedDB(db, dialect.Rebind),
		dbPath:             dbURL,
		dialect:            dialect,
		closeCleanup:       cleanup,
		syncExecutionLocks: newSyncExecutionLockState(),
	}

	// See openSQLite: availability is a property of the database, not of
	// whether this caller happened to run InitSchema.
	available, err := dialect.FTSAvailable(ctx, db)
	if err != nil {
		_ = db.Close()
		cleanup()
		return nil, fmt.Errorf("probe FTS availability: %w", err)
	}
	s.setFTS5Available(available)
	if err := s.detectDirectoryProjectionReadiness(ctx); err != nil {
		_ = db.Close()
		cleanup()
		return nil, err
	}

	return s, nil
}

// detectDirectoryProjectionReadiness distinguishes an old database without
// the optional Directory projection from one whose dirty queue must be
// respected by a read-only Store. It does not create or migrate anything.
func (s *Store) detectDirectoryProjectionReadiness(ctx context.Context) error {
	var installed bool
	query := `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'directory_projection_dirty')`
	if s.IsPostgreSQL() {
		query = `SELECT to_regclass('directory_projection_dirty') IS NOT NULL`
	}
	if err := s.db.QueryRowContext(ctx, query).Scan(&installed); err != nil {
		return fmt.Errorf("detect directory projection: %w", err)
	}
	s.directoryProjectionReady = installed
	return nil
}

// OpenReadOnly opens an existing database in read-only mode. Suitable for
// query-only workloads (MCP server) where multiple processes access the
// same database concurrently. Does not create the database, run migrations,
// or checkpoint WAL on close.
func OpenReadOnly(dbPath string) (*Store, error) {
	return OpenReadOnlyContext(context.Background(), dbPath)
}

// OpenReadOnlyContext opens an existing database for queries and cancels
// connection setup and capability probes when ctx is canceled.
func OpenReadOnlyContext(ctx context.Context, dbPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if IsPostgresURL(dbPath) {
		return openPostgresReadOnly(ctx, dbPath)
	}
	if err := sqliteutil.ValidateSQLiteDSN(dbPath); err != nil {
		return nil, err
	}

	if !sqliteutil.Available {
		return nil, errors.New("SQLite requires a build with CGO enabled; use PostgreSQL with this build")
	}
	dsn, filesystemPath, err := sqliteutil.QueryOnlyDSN(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve SQLite database path: %w", err)
	}
	if _, err := os.Stat(filesystemPath); err != nil {
		return nil, fmt.Errorf(
			"database not found: %s "+
				"(run 'msgvault migrate' first)", sqliteutil.RedactDatabaseDSN(dbPath),
		)
	}

	db, err := sql.Open(sqliteutil.DriverName(), dsn)
	if err != nil {
		return nil, fmt.Errorf("open database (read-only): %w", err)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	setSQLitePoolSize(db)

	dialect := &SQLiteDialect{}
	if err := dialect.InitConn(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init connection: %w", err)
	}

	s := &Store{
		db:                   newLoggedDB(db, dialect.Rebind),
		dbPath:               dbPath,
		sqliteFilesystemPath: filesystemPath,
		dialect:              dialect,
		readOnly:             true,
		syncExecutionLocks:   newSyncExecutionLockState(),
	}
	if err := s.initializeConversationPolicyFence(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	available, err := dialect.FTSAvailable(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("probe FTS availability: %w", err)
	}
	s.setFTS5Available(available)
	if err := s.detectDirectoryProjectionReadiness(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return s, nil
}

// openPostgresReadOnly opens a PostgreSQL database in read-only mode.
//
// Read-only enforcement uses pgx's RuntimeParams so that
// default_transaction_read_only=on is sent in the startup packet of every
// connection in the pool, not just the first one. Setting it via
// `db.Exec("SET ...")` on a pooled *sql.DB only affects whichever connection
// happened to serve the Exec — subsequent operations on a different pooled
// connection would run as writable.
func openPostgresReadOnly(ctx context.Context, dbURL string) (opened *Store, err error) {
	db, cleanup, err := openPostgresDB(dbURL, true)
	if err != nil {
		return nil, err
	}

	// The reader owns the pool and its registered configuration only on success.
	defer func() {
		if opened == nil {
			defer cleanup()
			_ = db.Close()
		}
	}()

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping PostgreSQL: %w", err)
	}

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	dialect := &PostgreSQLDialect{}
	if err := dialect.InitConn(db); err != nil {
		return nil, fmt.Errorf("init PostgreSQL connection: %w", err)
	}

	s := &Store{
		db:                 newPostgresLoggedDB(db, dialect.Rebind),
		dbPath:             dbURL,
		dialect:            dialect,
		readOnly:           true,
		closeCleanup:       cleanup,
		syncExecutionLocks: newSyncExecutionLockState(),
	}

	available, err := dialect.FTSAvailable(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("probe FTS availability: %w", err)
	}
	s.setFTS5Available(available)
	if err := s.detectDirectoryProjectionReadiness(ctx); err != nil {
		return nil, err
	}

	return s, nil
}

func postgresConnConfig(dbURL string, readOnly bool) (*pgx.ConnConfig, error) {
	connConfig, err := pgx.ParseConfig(sqliteutil.NormalizePostgresDSN(dbURL))
	if err != nil {
		// pgx.ParseConfig embeds the raw connection string (including passwords)
		// in its error text, so always replace it with the redacted label.
		return nil, fmt.Errorf("parse PostgreSQL URL %s: invalid connection string", sqliteutil.RedactDatabaseDSN(dbURL))
	}
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	connConfig.RuntimeParams["statement_timeout"] = "30s"
	// Generated search and meeting SQL has hundreds of subplans. Once the
	// planner's cost estimate crosses jit_above_cost, compiling them takes far
	// longer than running them, and LLVM ignores cancellation, so
	// statement_timeout cannot stop it.
	connConfig.RuntimeParams["jit"] = "off"
	// Raise pgvector's HNSW ef_search so the vector backend's over-fetch
	// (inner ORDER BY <=> LIMIT) is not silently capped at the pgvector
	// default of 40. The fused ANN path issues the largest inner LIMIT —
	// (KPerSignal+1)*fusedANNChunksPerMessage, ≈808 at the default
	// KPerSignal=100 — and Search over-fetches k*annOverFetchFactor; with
	// ef_search=40 the HNSW index would return at most ~40 candidates and
	// short-return below k on multi-chunk corpora. Sizing ef_search to
	// HNSWEfSearch keeps the over-fetch design intact. Setting a GUC is not
	// a data write, so this is safe even under default_transaction_read_only.
	// Larger values raise per-query latency, so it is sized to the worst-case
	// inner LIMIT for the default config rather than unboundedly.
	connConfig.RuntimeParams["hnsw.ef_search"] = strconv.Itoa(HNSWEfSearch)
	if readOnly {
		connConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	return connConfig, nil
}

func openPostgresDB(dbURL string, readOnly bool) (*sql.DB, func(), error) {
	connConfig, err := postgresConnConfig(dbURL, readOnly)
	if err != nil {
		return nil, nil, err
	}

	dsn := stdlib.RegisterConnConfig(connConfig)
	cleanup := func() { stdlib.UnregisterConnConfig(dsn) }
	db, err := sql.Open(postgresDriverName, dsn)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open PostgreSQL: %w", err)
	}
	return db, cleanup, nil
}

// OpenPostgresDB opens a raw *sql.DB handle for the given PostgreSQL URL using
// the same connection config (statement_timeout, runtime params) as Store.Open.
// The returned cleanup func must be called when the handle is no longer needed.
// Use this for lightweight consumers that only need the *sql.DB handle without
// the full Store wrapper (e.g. embeddings metadata queries that live in the
// same PG database as messages but do not need store-level operations).
func OpenPostgresDB(dbURL string) (*sql.DB, func(), error) {
	return openPostgresDB(dbURL, false)
}

// Close checkpoints the WAL (unless read-only) and closes the database.
func (s *Store) Close() error {
	if !s.readOnly {
		if !s.IsPostgreSQL() {
			// Persist statistics for short-lived commands without draining a pool
			// that may still have a checked-out connection during shutdown.
			ctx, cancel := context.WithTimeout(context.Background(), sqliteplanner.Timeout)
			conn, err := s.db.Conn(ctx)
			if err == nil {
				_, err = conn.ExecContext(ctx, sqliteplanner.SampleLimitPragma())
				if err == nil {
					err = sqliteplanner.OptimizeConnection(ctx, conn)
				}
				_ = conn.Close()
			}
			// Log maintenance errors here so expected deadlines do not also emit SQL warnings.
			sqliteplanner.LogError("store close", err)
			cancel()
		}

		// Checkpoint WAL before closing to fold it back into the main
		// database. This prevents WAL accumulation across sessions and
		// reduces the risk of corruption from stale WAL entries.
		_ = s.CheckpointWAL()
	}
	return s.closeConnections()
}

// CloseForTest closes a store whose database is about to be deleted. It leaves
// out the statistics refresh and WAL checkpoint that Close runs for the next
// process to open the file. It is the counterpart of OpenForTest.
func (s *Store) CloseForTest() error {
	return s.closeConnections()
}

func (s *Store) closeConnections() error {
	s.version.close()
	lockErr := s.releaseAllSyncExecutionLocks()
	err := s.db.Close()
	if s.closeCleanup != nil {
		s.closeCleanup()
		s.closeCleanup = nil
	}
	return errors.Join(lockErr, err)
}

// CheckpointWAL forces a WAL checkpoint, folding the WAL back into the main
// database file. Uses TRUNCATE mode which also resets the WAL file to zero
// bytes. Returns nil on success; callers may log but should not fail on error.
// No-op for non-SQLite backends.
func (s *Store) CheckpointWAL() error {
	return s.dialect.CheckpointWAL(s.db.DB)
}

// CheckpointWALContext forces a WAL checkpoint using ctx. SQLite checkpoints
// can wait for readers, so scheduled maintenance should pass its job context.
func (s *Store) CheckpointWALContext(ctx context.Context) error {
	return s.dialect.CheckpointWALContext(ctx, s.db.DB)
}

// optimizeSQLite refreshes persistent query-planner statistics when SQLite
// decides they are missing or stale. The 0x10000 bit makes SQLite consider all
// tables instead of relying on query history from whichever pooled connection
// database/sql selects. PostgreSQL maintains planner statistics server-side.
func (s *Store) optimizeSQLite(ctx context.Context) error {
	return s.optimizeSQLiteWithin(ctx, sqliteplanner.Timeout, false)
}

// optimizeSQLiteWithin is optimizeSQLite with a caller-chosen budget covering
// the pool reservation and sampled refresh. Full message analysis has its own budget.
func (s *Store) optimizeSQLiteWithin(ctx context.Context, timeout time.Duration, full bool) error {
	root := s.withoutSyncScope()
	if root.IsPostgreSQL() || root.readOnly {
		return nil
	}
	err := root.planner.Optimize(ctx, root.db.DB, timeout, full)
	if err == nil {
		root.ingestMessagesPending.Store(0)
		root.ingestPlannerNextCheck.Store(0)
		root.ingestStatsReloadPending.Store(false)
	}
	return err
}

const (
	// defaultIngestPlannerMinGrowth is the minimum number of newly inserted
	// messages before ingest checks whether SQLite planner statistics are stale.
	defaultIngestPlannerMinGrowth int64 = 500
	// ingestPlannerGrowthMultiplier triggers a sampled refresh once new
	// messages since the last refresh reach 3x the analyzed row count (4x total).
	ingestPlannerGrowthMultiplier int64 = 3
)

func (s *Store) ingestMinGrowth() int64 {
	if s.ingestPlannerMinGrowth > 0 {
		return s.ingestPlannerMinGrowth
	}
	return defaultIngestPlannerMinGrowth
}

// recordSQLiteIngestMessages tracks newly inserted SQLite messages and runs a
// bounded sampled ANALYZE when the archive grows several times past its stored
// sqlite_stat1 row count, keeping concurrent searches fast during large imports.
func (s *Store) recordSQLiteIngestMessages(ctx context.Context, count int) {
	if count <= 0 {
		return
	}
	root := s.withoutSyncScope()
	if root.IsPostgreSQL() || root.readOnly {
		return
	}
	pending := root.ingestMessagesPending.Add(int64(count))
	threshold := root.ingestPlannerNextCheck.Load()
	if threshold <= 0 {
		threshold = root.ingestMinGrowth()
	}
	if pending < threshold {
		return
	}
	root.maybeRefreshSQLitePlannerDuringIngest(ctx)
}

func (s *Store) maybeRefreshSQLitePlannerDuringIngest(ctx context.Context) {
	if !s.ingestPlannerMu.TryLock() {
		return
	}
	defer s.ingestPlannerMu.Unlock()

	minGrowth := s.ingestMinGrowth()
	pending := s.ingestMessagesPending.Load()
	threshold := s.ingestPlannerNextCheck.Load()
	if threshold <= 0 {
		threshold = minGrowth
	}
	if pending < threshold {
		return
	}

	if s.ingestStatsReloadPending.Load() {
		skipped, reloadErr := s.planner.Reload(ctx, s.db.DB, sqliteplanner.Timeout)
		if reloadErr != nil {
			sqliteplanner.LogError("ingest reload", reloadErr)
			s.ingestPlannerNextCheck.Store(pending + minGrowth)
			return
		}
		if skipped {
			s.ingestPlannerNextCheck.Store(pending + minGrowth)
			return
		}
		s.ingestStatsReloadPending.Store(false)
	}

	statRows, _, err := s.sqliteMessagesStatRows(ctx)
	if err != nil {
		sqliteplanner.LogError("ingest refresh", err)
		s.ingestPlannerNextCheck.Store(pending + minGrowth)
		return
	}
	needed := max(minGrowth, statRows*ingestPlannerGrowthMultiplier)
	if pending < needed {
		s.ingestPlannerNextCheck.Store(needed)
		return
	}

	if s.ingestPlannerHook != nil {
		s.ingestPlannerHook()
	}
	committed, refreshErr := s.planner.RefreshSampled(ctx, s.db.DB, sqliteplanner.Timeout)
	if !committed {
		if refreshErr != nil {
			sqliteplanner.LogError("ingest refresh", refreshErr)
		}
		s.ingestPlannerNextCheck.Store(pending + minGrowth)
		return
	}
	s.ingestMessagesPending.Store(0)
	s.ingestPlannerNextCheck.Store(0)
	if refreshErr != nil {
		// Statistics committed to disk, but a busy connection could not be
		// reloaded yet. Retry a lightweight reload on a later batch.
		s.ingestStatsReloadPending.Store(true)
		sqliteplanner.LogError("ingest refresh", refreshErr)
		return
	}
	s.ingestStatsReloadPending.Store(false)
}

// sqliteMessagesStatRows returns the row count SQLite's planner currently
// records for the messages table in sqlite_stat1. Using MAX across all indexes
// on messages ignores partial indexes whose subset count is smaller than the
// table's total row count.
func (s *Store) sqliteMessagesStatRows(ctx context.Context) (rows int64, present bool, err error) {
	var hasStat1 bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'sqlite_stat1')`,
	).Scan(&hasStat1); err != nil {
		return 0, false, err
	}
	if !hasStat1 {
		return 0, false, nil
	}
	var maxRows sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(CAST(stat AS INTEGER)) FROM sqlite_stat1 WHERE tbl = 'messages' AND stat IS NOT NULL`,
	).Scan(&maxRows); err != nil {
		return 0, false, err
	}
	if !maxRows.Valid {
		return 0, false, nil
	}
	return maxRows.Int64, true, nil
}

// ReloadSQLitePlannerStatistics loads committed statistics on every serving connection.
func (s *Store) ReloadSQLitePlannerStatistics(ctx context.Context) {
	if !s.IsPostgreSQL() && !s.readOnly {
		sqliteplanner.Reload(context.WithoutCancel(ctx), s.db.DB)
	}
}

func (s *Store) optimizeSQLiteBestEffort(ctx context.Context, trigger string, full bool) {
	sqliteplanner.LogError(trigger, s.optimizeSQLiteWithin(ctx, sqliteplanner.Timeout, full))
}

// syncOptimizeInterval throttles the planner maintenance successful syncs
// trigger; the daemon's daily SQLite maintenance job covers the rest.
const syncOptimizeInterval = 6 * time.Hour

// optimizeAfterSync runs planner maintenance after a successful sync at most
// once per syncOptimizeInterval, so busy archives do not pay a full pool
// reservation after every sync.
func (s *Store) optimizeAfterSync(ctx context.Context) {
	now := time.Now()
	if s.syncOptimizeNow != nil {
		now = s.syncOptimizeNow()
	}
	s.syncOptimizeMu.Lock()
	due := s.lastSyncOptimize.IsZero() || now.Sub(s.lastSyncOptimize) >= syncOptimizeInterval
	if due {
		s.lastSyncOptimize = now
	}
	s.syncOptimizeMu.Unlock()
	if due {
		if s.syncOptimizeHook != nil {
			s.syncOptimizeHook()
		}
		s.optimizeSQLiteBestEffort(ctx, "successful sync", true)
	}
}

// WriteOnce runs a single transaction under the same sync fence as Core.Write,
// without retrying the callback on contention.
func (s *Store) WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error { return fn(s.coreTx(tx)) })
}

// WriteWithSharedIdentity runs a single transaction that takes the shared
// identity lock before the sync fence. It serializes with source removal and
// identity changes, and does not block other shared holders.
func (s *Store) WriteWithSharedIdentity(ctx context.Context, fn func(dbcore.BoundTx) error) error {
	return s.withAttributionTxContext(ctx, attributionLock{}, func(tx *loggedTx) error { return fn(s.coreTx(tx)) })
}

func (s *Store) TimestampParam(t time.Time) any { return s.dialect.TimestampParam(t) }

func (s *Store) coreTx(tx *loggedTx) dbcore.BoundTx {
	return dbcore.BoundTx{
		Tx: storeCoreTx{loggedTx: tx, store: s}, Dialect: s.dialect, Postgres: s.IsPostgreSQL(),
	}
}

// LoggedReader exposes the store's query methods with placeholder rebinding
// and SQL logging, without exposing the connection or transaction methods.
type LoggedReader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sqltrace.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sqltrace.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Store) LoggedReader() LoggedReader {
	return s.db
}

// DB returns the underlying *sql.DB for consumers that need to
// pass the raw handle elsewhere (e.g. the DuckDB engine's
// sqlite_scan wrapper). The wrapper's structured-logging
// behaviour is bypassed for those consumers — they're operating
// at a different abstraction layer.
func (s *Store) DB() *sql.DB {
	return s.db.DB
}

// BackupDatabase writes a point-in-time consistent copy of the SQLite database
// to dst using VACUUM INTO. Publishing requires hard links or an atomic
// no-replace rename; it fails rather than risk overwriting an existing target
// when neither is available. PostgreSQL deployments should be backed up with
// pg_dump, pg_basebackup, or replication tooling outside msgvault.
func (s *Store) BackupDatabase(dst string) error {
	return s.BackupDatabaseContext(context.Background(), dst)
}

// BackupDatabaseContext is the request-aware form of BackupDatabase.
func (s *Store) BackupDatabaseContext(ctx context.Context, dst string) (returnErr error) {
	if s.IsPostgreSQL() {
		return errors.New("backup-before-dedup is SQLite-only (uses VACUUM INTO); " +
			"snapshot the PostgreSQL database with pg_dump out-of-band, " +
			"then rerun with --no-backup",
		)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("backup target already exists: %s", dst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect backup target %s: %w", dst, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	tempDir, err := os.MkdirTemp(
		filepath.Dir(dst),
		"."+filepath.Base(dst)+".tmp-*",
	)
	if err != nil {
		return fmt.Errorf("create temporary backup directory for %s: %w", dst, err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			cleanupErr := fmt.Errorf("remove temporary backup directory %s: %w", tempDir, err)
			returnErr = errors.Join(returnErr, cleanupErr)
		}
	}()

	tempPath := filepath.Join(tempDir, "backup.db")
	if _, err := s.DB().ExecContext(ctx, "VACUUM INTO ?", tempPath); err != nil {
		return fmt.Errorf("vacuum into temporary backup for %s: %w", dst, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Publish without replacing: a file created at dst while VACUUM INTO ran
	// must survive. Deferred staging directory cleanup removes any staged name.
	publish := atomicfile.PublishNoReplace
	if runtime.GOOS == "windows" {
		// Hard links are not written through on Windows. Kit's no-replace
		// rename uses MOVEFILE_WRITE_THROUGH instead.
		publish = atomicfile.RenameNoReplace
	}
	if err := publish(tempPath, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("backup target already exists: %s", dst)
		}
		return fmt.Errorf("publish backup %s: %w", dst, err)
	}
	return nil
}

// IsPostgreSQL reports whether this store is backed by PostgreSQL.
// Engine factories use this to choose between the SQLite and PostgreSQL
// query paths.
func (s *Store) IsPostgreSQL() bool {
	return s.dialect.DriverName() == postgresDriverName
}

// WithExclusiveLock executes fn while holding an exclusive write lock on the
// database. In WAL mode this blocks concurrent writers (e.g. StartSync) while
// allowing reads (e.g. IsAttachmentPathReferenced) to proceed. Use this to
// serialize destructive file operations against concurrent sync attachment
// ingestion. The context controls both lock acquisition and the lifetime of
// the underlying connection; cancelling it aborts a pending BEGIN EXCLUSIVE
// and rolls back any held transaction.
//
// fn must NOT write through the store. The EXCLUSIVE lock is held on a
// dedicated connection (conn below), while every store write goes to the
// pool — a *different* connection. On PostgreSQL the EXCLUSIVE lock conflicts
// with the ROW EXCLUSIVE lock any INSERT/UPDATE/DELETE acquires, so a write
// issued from fn would block on the pool waiting for a lock this same call is
// holding, deadlocking until statement_timeout cancels it. fn is for reads
// (ACCESS SHARE, which EXCLUSIVE permits) plus filesystem work only.
func (s *Store) WithExclusiveLock(ctx context.Context, fn func() error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := s.dialect.BeginExclusive(ctx, conn); err != nil {
		return fmt.Errorf("begin exclusive: %w", err)
	}

	committed := false
	defer rollbackManualUnlessDone(ctx, conn, &committed)

	if err := fn(); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit exclusive: %w", err)
	}
	committed = true
	return nil
}

// withTx executes fn within a database transaction. If fn returns an error,
// the transaction is rolled back; otherwise it is committed. The callback
// receives *loggedTx so every statement inside the transaction goes through
// the dialect's Rebind automatically.
func (s *Store) withTx(fn func(tx *loggedTx) error) error {
	return s.withTxContext(context.Background(), fn)
}

// withTxContext is the request-aware form of withTx. Cancelling ctx aborts
// connection acquisition and every context-aware statement in the
// transaction.
func (s *Store) withTxContext(ctx context.Context, fn func(tx *loggedTx) error) error {
	return s.withTxOptionsContext(ctx, nil, fn)
}

// withSourceMaintenanceGateContext fences writers that acquire cascade-child
// locks before parent FK checks or touch several maintenance tables in a
// different order. Take sync_runs in ROW EXCLUSIVE mode before any such locks so
// BeginExclusive waits without holding tables the writer still needs. SQLite
// needs no extra lock; its ordinary transaction already serializes writers.
func (s *Store) withSourceMaintenanceGateContext(ctx context.Context, fn func(tx *loggedTx) error) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// withConversationPolicySourceMaintenanceGate publishes policy-checked work
// that writes source cascade children. It takes the shared policy lock before
// the maintenance gate, the order source removal and channel purge use.
func (s *Store) withConversationPolicySourceMaintenanceGate(ctx context.Context, fn func(tx *loggedTx) error) error {
	return s.withConversationPolicyPublicationLogged(ctx, func(tx *loggedTx) error {
		if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// withReadSnapshotContext gives a multi-statement aggregate read one stable,
// read-only database snapshot. PostgreSQL needs REPEATABLE READ because its
// default READ COMMITTED isolation takes a new snapshot for each statement.
// SQLite's driver maps these options to its existing transaction snapshot.
func (s *Store) withReadSnapshotContext(
	ctx context.Context, fn func(tx *loggedTx) error,
) error {
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return err
	}
	defer release()
	snapshot, _ := ctx.Value(readSnapshotKey{}).(*readSnapshot)
	if err := fn(snapshot.tx); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Store) withTxOptionsContext(
	ctx context.Context, opts *sql.TxOptions, fn func(tx *loggedTx) error,
) error {
	return s.withTxLockedContext(ctx, opts, nil, fn)
}

type sqliteWriterKey struct{}

// withSQLiteWriter reserves the WAL writer at BEGIN for operations that
// validate a plan before writing. Upgrading an existing read snapshot can
// return SQLITE_BUSY immediately while an automatic cache build commits.
func withSQLiteWriter(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteWriterKey{}, true)
}

type pgManualTxKey struct{}

func withPGManualTxContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, pgManualTxKey{}, true)
}

func (s *Store) beginTx(ctx context.Context, opts *sql.TxOptions) (*loggedTx, error) {
	if opts == nil && ctx.Value(sqliteWriterKey{}) == true && !s.IsPostgreSQL() {
		return s.db.BeginManualTx(ctx, s.dialect.BeginWriteSQL())
	}
	return s.db.BeginTx(ctx, opts)
}

// withTxLockedContext runs preFence after BEGIN and before the sync-generation
// fence, so locks that must precede sync_runs are taken first.
func (s *Store) withTxLockedContext(
	ctx context.Context, opts *sql.TxOptions,
	preFence func(*loggedTx) error, fn func(tx *loggedTx) error,
) error {
	start := time.Now()
	trace := sqltrace.FromContext(ctx)
	trace.Logger.Debug("sql tx begin")
	tx := writableSnapshot(ctx, s.db.DB)
	joined := tx != nil
	var err error
	if !joined {
		evidenceErasePending := s.evidenceErasurePendingContext(ctx)
		if opts == nil && ctx.Value(pgManualTxKey{}) == true && s.dialect != nil && s.IsPostgreSQL() {
			tx, err = s.db.BeginManualTx(ctx, s.dialect.BeginWriteSQL())
		} else {
			tx, err = s.beginTx(ctx, opts)
		}
		if err != nil {
			level := slog.LevelWarn
			if errors.Is(err, context.Canceled) {
				level = slog.LevelDebug
			}
			trace.Logger.Log(ctx, level, "sql tx begin failed", "error", err.Error())
			return fmt.Errorf("begin tx: %w", err)
		}
		defer dbcore.RollbackUnlessDone(tx)
		tx.evidenceErasePending = evidenceErasePending
	}
	if preFence != nil {
		if err := preFence(tx); err != nil {
			return err
		}
	}
	// A joined transaction that already passed the fence keeps the run's row
	// locked until it commits, so the run cannot have stopped since.
	if s.syncGeneration != nil && (opts == nil || !opts.ReadOnly) && (!joined || !tx.syncGenerationFenced) {
		if err := s.fenceSyncGenerationTx(ctx, tx); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		if joined {
			return err
		}
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) && !errors.Is(rbErr, context.Canceled) {
			trace.Logger.Warn("sql tx rollback failed",
				"error", rbErr.Error(),
				"fn_error", err.Error(),
				"duration_ms", time.Since(start).Milliseconds())
		} else {
			trace.Logger.Info("sql tx rollback",
				"reason", err.Error(),
				"duration_ms", time.Since(start).Milliseconds())
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if joined {
		return nil
	}
	if s.directoryProjectionReady && !s.readOnly && (opts == nil || !opts.ReadOnly) {
		if err := s.refreshDirectoryProjectionsBeforeCommitTx(ctx, tx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		trace.Logger.Warn("sql tx commit failed",
			"error", err.Error(),
			"duration_ms", time.Since(start).Milliseconds())
		if errors.Is(err, sql.ErrTxDone) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
		}
		return err
	}
	trace.Commit(time.Since(start))
	return nil
}

// runMaintenance runs fn inside a single transaction with the per-statement
// execution timeout disabled (finding S1). It is the one chokepoint for
// maintenance operations whose cost scales with archive size — cascade source
// deletes, FTS clear/backfill rewrites, GIN index builds, the attachment-dedup
// unique-index migration — which would otherwise be cancelled by the pool-wide
// 30s statement_timeout (postgresConnConfig) with SQLSTATE 57014 on a large
// archive.
//
// On PostgreSQL the first statement issued on the transaction is
// `SET LOCAL statement_timeout = 0`; SET LOCAL auto-resets at COMMIT/ROLLBACK,
// so the disabled timeout is scoped to this transaction and can never leak to
// another pooled connection. On SQLite MaintenanceTimeoutResetSQL is "" so no
// reset statement runs, and fn simply executes inside an ordinary transaction —
// SQLite has no statement_timeout, so behavior is unchanged. The reset and all
// of fn's statements run on the SAME tx (one connection), which is required for
// SET LOCAL to take effect.
//
// fn receives a *loggedTx, so its Exec/Query calls are Rebind-translated
// (? → $N on PG) just like withTx. The reset statement itself has no
// placeholders, so Rebind is a no-op on it.
func (s *Store) runMaintenance(ctx context.Context, fn func(ctx context.Context, tx *loggedTx) error) error {
	tx := writableSnapshot(ctx, s.db.DB)
	joined := tx != nil
	var err error
	if !joined {
		tx, err = s.beginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin maintenance tx: %w", err)
		}
		defer dbcore.RollbackUnlessDone(tx)
	}

	if reset := s.dialect.MaintenanceTimeoutResetSQL(); reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return fmt.Errorf("disable maintenance statement timeout: %w", err)
		}
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if joined {
		return nil
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
		}
		return fmt.Errorf("commit maintenance tx: %w", err)
	}
	return nil
}

const messagesAccountIndexDefinition = "ON messages(account_address, account_path)"

// messagesAccountPendingIndexDefinition lets each sync find a source's pending
// rows without scanning the source; it holds only rows awaiting attribution.
const messagesAccountPendingIndexDefinition = "ON messages(source_id, id) WHERE " + accountPendingPredicate

// messagesEmailLinkagePendingIndexDefinition does the same for email linkage;
// it holds only emails whose email_link_keys are not derived yet.
const messagesEmailLinkagePendingIndexDefinition = "ON messages(source_id, id) WHERE " + emailLinkagePendingPredicate

const messageRecipientsNormalizedEmailIndexDefinition = "ON message_recipients(LOWER(TRIM(email_address)), message_id) WHERE email_address IS NOT NULL AND TRIM(email_address) <> ''"

// The first SQLite index build can take minutes, so log its start and finish.
func (s *Store) ensureFromAddressIndex(ctx context.Context) error {
	const name = "idx_message_recipients_email_from"
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`, name).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	started := time.Now()
	slog.Info("building index", slog.String("index", name), slog.String("table", "message_recipients"))
	if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+name+` ON message_recipients(LOWER(email_address), message_id) WHERE recipient_type = 'from'`)
		return err
	}); err != nil {
		return err
	}
	slog.Info("built index", slog.String("index", name), slog.Duration("elapsed", time.Since(started)))
	return nil
}

// ensureMessageRecipientsNormalizedEmailIndex supports batched lookups by the
// immutable recipient address snapshot. The address column is added by legacy
// migrations, so this index is created after that migration loop.
func (s *Store) ensureMessageRecipientsNormalizedEmailIndex(ctx context.Context) error {
	const name = "idx_message_recipients_normalized_email"
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`, name).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	started := time.Now()
	slog.Info("building index", slog.String("index", name), slog.String("table", "message_recipients"))
	if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+name+` `+messageRecipientsNormalizedEmailIndexDefinition)
		return err
	}); err != nil {
		return err
	}
	slog.Info("built index", slog.String("index", name), slog.Duration("elapsed", time.Since(started)))
	return nil
}

// buildLargeIndexesConcurrently creates big-table indexes without blocking
// writers. CREATE INDEX CONCURRENTLY cannot run inside a transaction (unlike
// the runMaintenance escape hatch, which only disables the pool-wide
// statement_timeout for one transaction), so this runs on a dedicated
// autocommit connection acquired directly from the pool.
//
// PostgreSQL's IF NOT EXISTS matches by name only: it treats an INVALID
// leftover (from a process killed mid-build) as "already exists" and
// returns success with a NOTICE instead of rebuilding. So a bad index from
// an earlier crashed run would otherwise persist forever — degrading writes
// on every subsequent start — because a name-matched no-op never reaches the
// error path. This checks pg_index.indisvalid for a leftover BEFORE the
// first attempt, and keeps the on-error check too for a build that goes
// INVALID during this run.
//
// Both an initial failure and a failed retry are logged and swallowed: a
// full initializer run (upgrade, msgvault migrate, or setup) retries the
// build. SQLite has no CONCURRENTLY equivalent and does not need
// one — its index build over a working-set-sized archive is fast enough to
// run inline in schema.sql — so this is a no-op there.
func (s *Store) buildLargeIndexesConcurrently(ctx context.Context) {
	if !s.IsPostgreSQL() {
		return
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		slog.Warn("acquire connection for concurrent index build failed", "error", err.Error())
		return
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "SET statement_timeout = 0"); err != nil {
		slog.Warn("disable statement timeout for concurrent index build failed", "error", err.Error())
		return
	}
	// The conn returned by s.db.Conn goes back to the pool on Close, not to
	// the OS: pgx's stdlib driver does not run DISCARD ALL on release, so a
	// session-level SET here would otherwise leak the disabled timeout onto
	// whichever pooled connection this physical one becomes for its
	// lifetime. RESET restores the role/database startup value. Deferred
	// before any fallible step below so it always runs, and on a bounded
	// context detached from ctx's cancellation so a caller-cancelled ctx
	// cannot skip it — but, unlike context.Background(), also cannot hang
	// the shutdown path indefinitely on an unresponsive server.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(cleanupCtx, "RESET statement_timeout"); err != nil {
			slog.Warn("reset statement timeout after concurrent index build failed", "error", err.Error())
		}
	}()

	// Every index on a table that can already be large in an existing archive
	// belongs here rather than inline in schema_pg.sql, where it would build
	// under the pool-wide statement_timeout and could fail InitSchema outright.
	concurrentIndexes := []struct{ name, definition string }{
		{"idx_messages_conversation_id", "ON messages(conversation_id, id)"},
		{"idx_messages_conversation_content_changed", "ON messages(conversation_id, content_changed_at)"},
		{"idx_messages_conversation_timeline", "ON messages(conversation_id, COALESCE(sent_at, received_at, internal_date), id) WHERE deleted_at IS NULL"},
		{"idx_messages_beeper_conversation", "ON messages(conversation_id, message_type) WHERE deleted_at IS NULL"},
		{"idx_messages_source_id", "ON messages(source_id, id)"},
		{"idx_messages_mbox_key", `ON messages(source_id, source_message_id COLLATE "C") WHERE source_message_id LIKE 'mbox-%'`},
		{"idx_messages_source_sent_at", "ON messages(source_id, sent_at DESC, id DESC)"},
		{"idx_messages_source_conversation_snowflake", "ON messages(source_id, conversation_id, LENGTH(source_message_id), source_message_id)"},
		{"idx_messages_reply_to_message_id", "ON messages(reply_to_message_id) WHERE reply_to_message_id IS NOT NULL"},
		{"idx_messages_account", messagesAccountIndexDefinition},
		{"idx_messages_account_pending", messagesAccountPendingIndexDefinition},
		{"idx_messages_email_linkage_pending", messagesEmailLinkagePendingIndexDefinition},
		{rfc822CanonicalIndexName, s.dialect.RFC822CanonicalIDIndexDefinition()},
		{"idx_participants_email_lower", "ON participants(LOWER(email_address))"},
		{"idx_participant_identifiers_value_lower", "ON participant_identifiers(LOWER(identifier_value))"},
		{"idx_person_match_scoring_contact_lookup", "ON participant_contact_observations(address_kind, normalized_value, participant_id) WHERE active_until IS NULL AND superseded_at IS NULL"},
		{"idx_beeper_media_occurrences_source", "ON beeper_media_occurrences(source_type, source_identifier, source_message_id, destination_key)"},
		{"idx_message_recipients_email_from", "ON message_recipients(LOWER(email_address), message_id) WHERE recipient_type = 'from'"},
		{"idx_message_recipients_normalized_email", messageRecipientsNormalizedEmailIndexDefinition},
		{"idx_source_merge_archive_only_original", "ON source_merge_archive_only_messages(original_source_message_id)"},
		{"idx_calendar_events_series_id", "ON calendar_events(series_provider_id, message_id)"},
		{"idx_calendar_events_ical_uid", "ON calendar_events(ical_uid)"},
		{"idx_meeting_details_link_key", "ON meeting_details(link_key) WHERE link_key IS NOT NULL"},
		{"idx_imap_message_memberships_message", "ON imap_message_memberships(message_id)"},
		{"idx_reactions_participant", "ON reactions(participant_id)"},
		{"idx_visual_publications_current_token", "ON visual_publications(current_vector_token) WHERE current_vector_token IS NOT NULL"},
		{"idx_visual_publications_pending_token", "ON visual_publications(pending_vector_token) WHERE pending_vector_token IS NOT NULL"},
	}
	for _, index := range concurrentIndexes {
		if ctx.Err() != nil {
			return
		}
		if dropErr := dropInvalidIndexConcurrently(ctx, conn, index.name); dropErr != nil {
			slog.Warn("drop invalid leftover index failed", "index", index.name, "error", dropErr.Error())
		}

		build := func() error {
			_, err := conn.ExecContext(ctx,
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS `+index.name+` `+index.definition)
			return err
		}

		if err := build(); err != nil {
			slog.Warn("concurrent index build failed, checking for an invalid leftover to retry",
				"index", index.name, "error", err.Error())
			if dropErr := dropInvalidIndexConcurrently(ctx, conn, index.name); dropErr != nil {
				slog.Warn("drop invalid leftover index failed", "index", index.name, "error", dropErr.Error())
			}
			if err := build(); err != nil {
				slog.Warn("index retry failed; retry on upgrade, msgvault migrate, or setup",
					"index", index.name, "error", err.Error())
			}
		}
	}
}

// dropInvalidIndexConcurrently drops indexName only if PostgreSQL left it in
// the INVALID state (a CREATE INDEX CONCURRENTLY that failed or was
// cancelled partway through). A valid index that failed to build for some
// other transient reason (e.g. a concurrent CREATE already in flight) is
// left alone rather than dropped. The namespace check keeps this from
// matching an INVALID index of the same name in a different schema — the
// unqualified build/drop below both resolve the bare name via search_path,
// so this must resolve against that same current_schema() to stay
// consistent with what they will actually touch.
func dropInvalidIndexConcurrently(ctx context.Context, conn *sql.Conn, indexName string) error {
	var invalid bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_class c
			JOIN pg_index i ON i.indexrelid = c.oid
			WHERE c.relname = $1
			  AND c.relnamespace = current_schema()::regnamespace
			  AND i.indisvalid = false
		)
	`, indexName).Scan(&invalid); err != nil {
		return fmt.Errorf("check invalid index: %w", err)
	}
	if !invalid {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+indexName); err != nil {
		return fmt.Errorf("drop invalid index: %w", err)
	}
	return nil
}

// queryInChunks executes a parameterized IN-query in chunks to stay within
// SQLite's parameter limit. queryTemplate must contain a single %s placeholder
// for the comma-separated "?" list. The prefix args are prepended before each
// chunk's args (e.g., a source_id filter).
// chunkQuerier abstracts the subset of *loggedDB that queryInChunks
// and execInChunks actually use. The Query path returns *sqltrace.Rows
// so streaming-query timing reflects scan-close, not just prepare.
type chunkQuerier interface {
	Query(query string, args ...any) (*sqltrace.Rows, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sqltrace.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func queryInChunksContext[T any](ctx context.Context, db chunkQuerier, ids []T, prefixArgs []any, queryTemplate string, fn func(*sqltrace.Rows) error) error {
	return queryInChunksWithValueExprContext(ctx, db, ids, prefixArgs, queryTemplate, "?", fn)
}

// valueExpr is trusted SQL with one bind, so indexed lookups can use database case folding.
func queryInChunksWithValueExprContext[T any](ctx context.Context, db chunkQuerier, ids []T, prefixArgs []any, queryTemplate, valueExpr string, fn func(*sqltrace.Rows) error) error {
	const chunkSize = 500
	for i := 0; i < len(ids); i += chunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}

		end := min(i+chunkSize, len(ids))
		chunk := ids[i:end]

		placeholders := make([]string, len(chunk))
		args := slices.Clone(prefixArgs)
		for j, id := range chunk {
			placeholders[j] = valueExpr
			args = append(args, id)
		}

		query := fmt.Sprintf(queryTemplate, strings.Join(placeholders, ","))
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}

		for rows.Next() {
			if err := fn(rows); err != nil {
				_ = rows.Close()
				return err
			}
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// chunkInsert describes a multi-row INSERT for insertInChunks.
// Prefix is everything up to "VALUES ", suffix is anything after the values
// (e.g. " ON CONFLICT DO NOTHING" for PostgreSQL). ValuesPerRow counts the
// parameters in one row's tuple (used to stay under the driver's parameter
// limit).
type chunkInsert struct {
	totalRows    int
	valuesPerRow int
	prefix       string
	suffix       string
}

// insertInChunks executes a multi-value INSERT in chunks to stay within SQLite's
// parameter limit (999). valueBuilder generates the VALUES placeholders and
// args for each chunk of row indices. Rebinding to the dialect's placeholder
// form happens inside tx.Exec (loggedTx wraps the dialect's Rebind).
func insertInChunks(tx interface {
	Exec(query string, args ...any) (sql.Result, error)
}, c chunkInsert, valueBuilder func(start, end int) ([]string, []any)) error {
	// SQLite default SQLITE_MAX_VARIABLE_NUMBER is 999
	// Leave some margin for safety
	const maxParams = 900
	chunkSize := max(maxParams/c.valuesPerRow, 1)

	for i := 0; i < c.totalRows; i += chunkSize {
		end := min(i+chunkSize, c.totalRows)

		values, args := valueBuilder(i, end)
		query := c.prefix + strings.Join(values, ",") + c.suffix
		if _, err := tx.Exec(query, args...); err != nil {
			return err
		}
	}
	return nil
}

// execInChunksContext executes a parameterized DELETE/UPDATE with an IN-clause
// in chunks to stay within SQLite's parameter limit. queryTemplate must contain
// a single %s placeholder for the comma-separated "?" list. The prefix args are
// prepended before each chunk's args (e.g., a message_id filter). Every chunk's
// statement carries ctx, and the walk stops at the next chunk boundary once it
// is cancelled.
func execInChunksContext[T any](
	ctx context.Context, db chunkQuerier, ids []T, prefixArgs []any, queryTemplate string,
) error {
	const chunkSize = 500
	for i := 0; i < len(ids); i += chunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}

		end := min(i+chunkSize, len(ids))
		chunk := ids[i:end]

		placeholders := make([]string, len(chunk))
		args := slices.Clone(prefixArgs)
		for j, id := range chunk {
			placeholders[j] = "?"
			args = append(args, id)
		}

		query := fmt.Sprintf(queryTemplate, strings.Join(placeholders, ","))
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

// Rebind converts a query with ? placeholders to the appropriate format
// for the current database driver. No-op for SQLite; converts to $1, $2, ...
// for PostgreSQL.
func (s *Store) Rebind(query string) string {
	return s.dialect.Rebind(query)
}

// FTS5Available returns whether FTS5 tables exist and writes should maintain them.
func (s *Store) FTS5Available() bool {
	if s.syncBase != nil {
		return s.syncBase.fts5Available.Load()
	}
	return s.fts5Available.Load()
}

func (s *Store) setFTS5Available(available bool) {
	if s.syncBase != nil {
		s.syncBase.fts5Available.Store(available)
		s.syncBase.fts5SearchReady.Store(available)
		return
	}
	s.fts5Available.Store(available)
	s.fts5SearchReady.Store(available)
}

// FTSSearchReady reports whether the full-text search index is populated for
// search reads. During deferred SQLite FTS restoration, FTS5Available is true
// so live writes maintain messages_fts while FTSSearchReady stays false until
// backfill finishes.
func (s *Store) FTSSearchReady() bool {
	if s.syncBase != nil {
		return s.syncBase.fts5SearchReady.Load()
	}
	return s.fts5SearchReady.Load()
}

func (s *Store) setFTSSearchReady(ready bool) {
	if s.syncBase != nil {
		s.syncBase.fts5SearchReady.Store(ready)
		return
	}
	s.fts5SearchReady.Store(ready)
}

// SchemaWriteReady reports whether the uniqueness constraints required by live
// ON CONFLICT write statements are installed. It is false on a legacy daemon
// archive upgrade until the deferred uniqueness migrations complete.
func (s *Store) SchemaWriteReady() bool {
	if s.syncBase != nil {
		return !s.syncBase.schemaWriteUnready.Load()
	}
	return !s.schemaWriteUnready.Load()
}

func (s *Store) setSchemaWriteReady(ready bool) {
	if s.syncBase != nil {
		s.syncBase.schemaWriteUnready.Store(!ready)
		return
	}
	s.schemaWriteUnready.Store(!ready)
}

func (s *Store) evidenceErasurePending() bool {
	if s.syncBase != nil {
		return s.syncBase.evidenceErasePending.Load()
	}
	return s.evidenceErasePending.Load()
}

func (s *Store) setEvidenceErasurePending(pending bool) {
	if s.syncBase != nil {
		s.syncBase.evidenceErasePending.Store(pending)
		return
	}
	s.evidenceErasePending.Store(pending)
}

// IsBusyError reports whether err indicates another process holds the
// database (SQLITE_BUSY or SQLITE_LOCKED). Callers running maintenance
// operations that need exclusive access can use this to produce a
// user-actionable "stop other processes and retry" message.
func (s *Store) IsBusyError(err error) bool {
	return s.dialect.IsBusyError(err)
}

// SchemaStale checks whether the database schema is missing columns
// added by recent migrations. Returns (stale, column, err). Only
// reports stale when the query succeeds and the column is absent;
// query errors are returned separately so callers don't misdiagnose
// corruption or permission problems as outdated schema.
func (s *Store) SchemaStale() (bool, string, error) {
	var count int
	err := s.db.QueryRow(s.dialect.SchemaStaleCheck()).Scan(&count)
	if err != nil {
		return false, "", fmt.Errorf("check schema version: %w", err)
	}
	if count == 0 {
		return true, "messages.embed_gen", nil
	}
	return false, "", nil
}

// initSchemaWindowHook is a test-only seam. It fires at the point in InitSchema
// where a message inserted by another connection is at its most exposed: the
// one-time content_changed_at backfill has already run AND recorded itself in
// the migration ledger, so it will never look for NULL watermarks again, while
// the remaining whole-table index builds still have minutes of work to do on a
// large archive. A row that lands here has to be stamped by the INSERT trigger
// or it never appears in the change feed at all, which is why the watermark
// triggers are created before the backfill rather than after the indexes. Nil
// in production, and per-Store: see the field's declaration.

// InitSchema initializes the database schema, uninterruptibly.
//
// Kept for callers that have no context to offer — short-lived tooling and test
// fixtures. Anything with a cancellable context, and in particular anything that
// opens an archive on behalf of a signal-handling process, must use
// InitSchemaContext: on an existing archive this runs a one-time full-table
// backfill that can take hours, and a background context makes SIGINT and
// SIGTERM unable to reach it.
func (s *Store) InitSchema() error {
	return s.InitSchemaContext(context.Background())
}

// InitSchemaContext initializes the database schema, honouring ctx.
// This creates all tables if they don't exist.
//
// EVERY statement this method issues carries ctx — with no exceptions, which is
// the property to preserve rather than a summary of the current call list.
// Directly or through the transaction it runs in, that covers the schema
// scripts, the legacy ADD COLUMN migrations, every migration-ledger read and
// write (runOnceMigration owns them), the maintenance transactions and the
// dialect DDL they carry, the legacy phone-unique migration including the
// participant merge and its link-graph rewrite, the attribution backfill
// including its chunked calendar UPDATE, the FTS schema, the FTS index build,
// the FTS availability probe, the archive-UID transaction, and the default
// collection. That matters most on PostgreSQL, where each of them can queue
// behind a conflicting lock on a table an import is already writing — a
// statement issued on context.Background() ignores SIGINT and SIGTERM for as
// long as that lock is held, leaving SIGKILL mid-write as the operator's only
// move.
//
// The closure is mechanically checkable and was established that way rather
// than by reading: walk every call this method makes, transitively, and look
// for one that reaches loggedDB/loggedTx Exec, Query, QueryRow or Begin, each
// of which substitutes context.Background(). Anything a helper hands to a
// dialect must be a boundQuerier, not the raw transaction. Three earlier rounds
// each bound part of this method and each left this comment claiming the whole
// of it; if you add a step, run that walk again before you touch this
// paragraph.
//
// Cancelling ctx stops the one-time content_changed_at backfill at the batch
// boundary it reaches. Every batch already committed is kept, the migration
// ledger is NOT marked, and the next open resumes where this one stopped — so an
// interrupted upgrade costs the batch in flight and nothing else. The same holds
// for the other ledger-gated migrations: a cancelled one is not marked applied,
// so the next open runs it again.
func (s *Store) InitSchemaContext(ctx context.Context) error {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return fmt.Errorf("read archive schema version: %w", err)
	}
	if version > SchemaVersion {
		return fmt.Errorf("archive schema version %d is newer than supported version %d", version, SchemaVersion)
	}
	if !s.IsPostgreSQL() && version == 0 {
		fresh := false
		err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			var tables bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table')").Scan(&tables); err != nil {
				return fmt.Errorf("inspect SQLite schema freshness: %w", err)
			}
			if tables {
				return nil
			}
			// Fresh SQLite migrations take the policy fence inside this transaction.
			// The daemon finishes them before serving requests or starting syncs.
			// On a live archive, imports take the fence first, so reversing that
			// order could deadlock with a writer.
			fresh = true
			return s.initSchemaContext(withWritableSnapshot(ctx, s.db.DB, tx))
		})
		if err != nil {
			return err
		}
		if fresh {
			s.optimizeSQLiteBestEffort(ctx, "schema initialization", false)
			return nil
		}
	}
	if err := s.initSchemaContext(ctx); err != nil {
		return err
	}
	s.optimizeSQLiteBestEffort(ctx, "schema initialization", false)
	return nil
}

func (s *Store) initSchemaContext(ctx context.Context) error {
	return s.initSchemaPhasesContext(ctx, nil)
}

func (s *Store) initSchemaPhasesContext(ctx context.Context, deferred *[]func(context.Context) error) error {
	runOrDefer := func(work func(context.Context) error) error {
		if deferred != nil {
			*deferred = append(*deferred, work)
			return nil
		}
		return work(ctx)
	}
	// A missing messages table identifies a fresh PostgreSQL schema. Build the
	// canonical Message-ID expression index inline after the schema files create
	// the empty table: CREATE INDEX is cheap there, while making every fresh test
	// schema pay CREATE INDEX CONCURRENTLY adds the multi-phase coordination cost
	// that concurrent DDL exists to tolerate on populated archives. Existing
	// schemas deliberately skip the inline build; if their index is missing or
	// INVALID, buildLargeIndexesConcurrently repairs it without blocking writers.
	freshPostgreSQLSchema := false
	if s.IsPostgreSQL() {
		if err := EnsurePostgresFoldFunction(ctx, s.db.DB); err != nil {
			return err
		}
		var messagesTableExists bool
		if err := s.db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_class
				WHERE relname = 'messages'
				  AND relnamespace = current_schema()::regnamespace
				  AND relkind IN ('r', 'p')
			)
		`).Scan(&messagesTableExists); err != nil {
			return fmt.Errorf("inspect PostgreSQL schema freshness: %w", err)
		}
		freshPostgreSQLSchema = !messagesTableExists
	}

	if !s.IsPostgreSQL() && writableSnapshot(ctx, s.db.DB) == nil {
		if err := s.migrateConversationIDs(ctx); err != nil {
			return fmt.Errorf("preserve conversation IDs: %w", err)
		}
	}
	if err := s.prepareCardDAVSyncRunAccountColumn(ctx); err != nil {
		return err
	}

	// Load and execute schema files provided by the dialect.
	// In deferred mode, non-unique CREATE INDEX statements are collected and
	// scheduled after structural unique-index migrations so a failed later pass
	// still leaves every ON CONFLICT target installed, and each index builds in
	// its own maintenance transaction so PostgreSQL does not accumulate SHARE
	// locks across tables.
	type deferredSchemaFileIndexes struct {
		filename string
		stmts    []string
	}
	var deferredSchemaIndexes []deferredSchemaFileIndexes
	for _, filename := range s.dialect.SchemaFiles() {
		schema, err := schemaFS.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("read %s: %w", filename, err)
		}
		// ExecContext, not Exec: Exec substitutes context.Background(), and on
		// PostgreSQL these statements queue behind any conflicting lock on the
		// tables they touch, so a background context makes SIGINT and SIGTERM
		// unable to reach an upgrade that has not started moving yet.
		if deferred == nil {
			if _, err := s.db.ExecContext(ctx, string(schema)); err != nil {
				return fmt.Errorf("execute %s: %w", filename, err)
			}
			continue
		}
		immediate, deferredIndexes := splitSchemaDDL(string(schema))
		// Keep immediate DDL atomic in one transaction so PostgreSQL
		// DROP TRIGGER / CREATE TRIGGER pairs never leave a window without
		// guard triggers or drop triggers on cancellation.
		if err := s.withTxContext(ctx, func(tx *loggedTx) error {
			for _, stmt := range immediate {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("execute %s: %w", filename, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if len(deferredIndexes) > 0 {
			deferredSchemaIndexes = append(deferredSchemaIndexes, deferredSchemaFileIndexes{
				filename: filename,
				stmts:    deferredIndexes,
			})
		}
	}
	if !s.IsPostgreSQL() {
		if err := ensureRecipientCacheJournalTriggers(boundQuerier{ctx: ctx, q: s.db}); err != nil {
			return err
		}
	}
	if freshPostgreSQLSchema {
		if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+
			rfc822CanonicalIndexName+` `+s.dialect.RFC822CanonicalIDIndexDefinition()); err != nil {
			return fmt.Errorf("create fresh-schema canonical RFC822 Message-ID index: %w", err)
		}
	}
	if err := s.ensureMigrationLedgerVersionColumn(ctx); err != nil {
		return fmt.Errorf("ensure migration ledger version column: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonInferenceProviderV2, 1, false,
		s.migratePersonInferenceProviderV2,
	); err != nil {
		return fmt.Errorf("migrate people inference provider profiles: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationProviderConsentsV1, 1, false, s.migrateProviderConsents,
	); err != nil {
		return fmt.Errorf("migrate provider consents: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonSweepCallsV2, 1, false,
		s.migratePersonSweepCallsV2,
	); err != nil {
		return fmt.Errorf("migrate person sweep call journal: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonSweepBatchPurposeV2, 1, false,
		s.migratePersonSweepBatchPurposeV2,
	); err != nil {
		return fmt.Errorf("migrate person sweep call journal purposes: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonFactClaimOriginBrief, 1, false,
		s.migratePersonFactClaimOriginBrief,
	); err != nil {
		return fmt.Errorf("migrate person fact claim origins: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonSweepAttemptBriefFailure, 1, false,
		s.migratePersonSweepAttemptBriefFailure,
	); err != nil {
		return fmt.Errorf("migrate person sweep attempt brief failure class: %w", err)
	}
	if deferred != nil {
		applied, err := s.IsMigrationAppliedContext(ctx, migrationPersonFactEvidenceErase, 1)
		if err != nil {
			return fmt.Errorf("check person fact evidence erasure migration: %w", err)
		}
		s.setEvidenceErasurePending(!applied)
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationPersonFactEvidenceErase, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					return s.eraseDeletedMessageEvidence(ctx, tx.callerTransaction())
				})
			},
		); err != nil {
			return fmt.Errorf("erase person fact evidence of deleted messages: %w", err)
		}
		s.setEvidenceErasurePending(false)
		return nil
	}); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationMatrixEncryptedEventsV1, 1, false,
			s.registerLegacyMatrixPlaceholders,
		); err != nil {
			return fmt.Errorf("register Matrix placeholders: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.ensureDirectoryProjectionInfrastructure(ctx); err != nil {
		return err
	}
	// The Directory projection is derived from the person tables, so an
	// archive that predates it gets every person marked dirty and refreshed
	// once. Later opens find the ledger entry and skip the backfill; triggers
	// keep the projection current from then on.
	if err := s.runOnceMigration(ctx, migrationDirectoryProjectionV1, TextFoldVersion, false, s.backfillDirectoryProjectionContext); err != nil {
		return err
	}
	// Legacy databases may hold duplicate (message_id, content_hash)
	// attachment rows from the old SELECT-then-INSERT UpsertAttachment.
	// Dedupe before creating the partial unique index that enforces
	// idempotency going forward. Gated on the applied_migrations ledger:
	// the dedupe's GROUP BY over the full attachments table is not free on
	// a large archive, and it never finds work after the first run.
	//
	// Both steps run under runMaintenance: on a large archive the dedupe
	// DELETE and the unique-index build over the full attachments table
	// exceed the pool-wide 30s statement_timeout, so the maintenance escape
	// hatch disables it for this transaction (finding S1). They share one tx
	// so the index is built against the just-deduped table. No-op timeout
	// reset on SQLite.
	if deferred != nil {
		s.setSchemaWriteReady(false)
	}
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(
			ctx, migrationAttachmentsContentHashUnique, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					if err := s.dedupeAttachmentsBeforeUniqueIndex(ctx, tx); err != nil {
						return fmt.Errorf("dedupe attachments: %w", err)
					}
					if _, err := tx.ExecContext(ctx, `
						CREATE UNIQUE INDEX IF NOT EXISTS idx_attachments_msg_content_hash
						    ON attachments(message_id, content_hash)
						    WHERE content_hash IS NOT NULL AND content_hash != ''
					`); err != nil {
						return fmt.Errorf("create idx_attachments_msg_content_hash: %w", err)
					}
					return nil
				})
			},
		)
	}); err != nil {
		return err
	}

	// The source-support tables were added after generated identity candidates
	// and evidence. Preserve old rows before source-removal cleanup starts using
	// support absence as proof that a row is stale.
	if err := s.ensureIdentityMatchCandidateSourceSupportColumns(ctx); err != nil {
		return fmt.Errorf("prepare identity match source support provenance: %w", err)
	}
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(
			ctx, migrationIdentityMatchSourceSupport, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					return s.backfillLegacyIdentityMatchSourceSupport(ctx, tx)
				})
			},
		)
	}); err != nil {
		return err
	}

	// Legacy databases may have idx_participants_phone as a non-unique
	// partial index (it was created that way before the schema flipped
	// to UNIQUE). `CREATE UNIQUE INDEX IF NOT EXISTS` in schema.sql
	// silently leaves the non-unique index in place, so
	// EnsureParticipantByPhone's ON CONFLICT (phone_number) finds no
	// matching unique constraint on upgraded DBs. Run a one-shot
	// migration that dedupes phone rows, drops the index, and
	// recreates it as UNIQUE.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.ensureParticipantsPhoneUniqueIndex(ctx); err != nil {
			return fmt.Errorf("ensure idx_participants_phone unique: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Seed the open communication-service catalog. The catalog is
	// presentation and normalization metadata, not an enum: unknown bridges
	// are registered as rows at runtime. The migration ledger prevents
	// startup from fighting later user edits or deletions.
	if err := s.seedCommunicationServices(ctx); err != nil {
		return fmt.Errorf("seed communication services: %w", err)
	}

	// Migrations: add columns for databases created before these features.
	// The dialect determines the list. Both backends return ADD COLUMN
	// migrations for DBs created before later columns were introduced:
	// SQLite emits ALTER TABLE ADD COLUMN, PostgreSQL emits the equivalent
	// ALTER TABLE ADD COLUMN IF NOT EXISTS list (including search_fts).
	//
	// lastModifiedColumnAdded tracks whether the last_modified ALTER
	// actually fired, which forces the last_modified backfill below even if
	// its ledger sentinel is present: a just-added column holds NULLs that
	// must be stamped. Only SQLite can signal this — its ALTER errors with
	// a duplicate-column error when the column exists, while PostgreSQL's
	// IF NOT EXISTS form always succeeds; PG never needs the forced path
	// because its ADD COLUMN carries DEFAULT CURRENT_TIMESTAMP, which
	// backfills existing rows in the same statement.
	//
	// Bound to ctx for the same reason as the schema scripts above: ALTER TABLE
	// takes an exclusive lock and waits for one, and this loop is where
	// content_changed_at itself arrives on an upgraded archive.
	lastModifiedColumnAdded := false
	for _, m := range s.dialect.LegacyColumnMigrations() {
		if _, err := s.db.ExecContext(ctx, m.SQL); err != nil {
			if !s.dialect.IsDuplicateColumnError(err) {
				return fmt.Errorf("migrate schema (%s): %w", m.Desc, err)
			}
		} else if m.Desc == "last_modified" && !s.IsPostgreSQL() {
			lastModifiedColumnAdded = true
		}
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationPersonFactOutcomes, 1, false, s.backfillPersonFactOutcomes); err != nil {
			return fmt.Errorf("backfill person fact outcomes: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.runOnceMigration(
		ctx, migrationParticipantObservationIdentity, 1, false,
		s.ensureParticipantObservationIdentityIndex,
	); err != nil {
		return fmt.Errorf("upgrade participant observation identity index: %w", err)
	}
	// account: and received: filter on the account columns, and each sync
	// looks up pending rows; created here because the columns arrive through
	// the legacy migrations above. PostgreSQL builds them concurrently in
	// buildLargeIndexesConcurrently.
	if !s.IsPostgreSQL() {
		if err := runOrDefer(func(ctx context.Context) error {
			for _, index := range []struct{ name, definition string }{
				{"idx_meeting_details_link_key", "ON meeting_details(link_key) WHERE link_key IS NOT NULL"},
				{"idx_messages_account", messagesAccountIndexDefinition},
				{"idx_messages_account_pending", messagesAccountPendingIndexDefinition},
				{"idx_messages_email_linkage_pending", messagesEmailLinkagePendingIndexDefinition},
			} {
				if _, err := s.db.ExecContext(ctx,
					`CREATE INDEX IF NOT EXISTS `+index.name+` `+index.definition); err != nil {
					return fmt.Errorf("create message index %s: %w", index.name, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !s.IsPostgreSQL() {
		if err := s.runOnceMigration(ctx, "source_ids", 1, false, s.migrateSourceIDs); err != nil {
			return fmt.Errorf("migrate source IDs: %w", err)
		}
	}
	if err := s.runOnceMigration(ctx, "attribute_value_json", 1, false, s.migrateAttributeValueJSON); err != nil {
		return err
	}
	if err := s.runOnceMigration(ctx, migrationCardDAVMultipleAccounts, 1, false, s.ensureCardDAVMultiAccountSchema); err != nil {
		return fmt.Errorf("migrate CardDAV connections: %w", err)
	}
	if err := s.ensureCacheSourceAttribution(ctx); err != nil {
		return err
	}
	if err := s.ensureCacheSourceSizeAttribution(ctx); err != nil {
		return err
	}
	if err := s.ensureCacheMessageRFC822Journal(ctx); err != nil {
		return err
	}
	// Older runs predate typed checkpoints. Restore types only when the source
	// or pinned Gmail handoff cursor identifies them unambiguously, then tag
	// unfinished Gmail recovery runs for the strict resume matcher.
	if err := s.runOnceMigration(
		ctx, migrationSyncRunResumeMetadata, 1, false,
		func(ctx context.Context) error {
			return s.withTxContext(ctx, func(tx *loggedTx) error {
				return s.backfillSyncRunResumeMetadata(ctx, tx)
			})
		},
	); err != nil {
		return fmt.Errorf("backfill sync run resume metadata: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_sync_runs_operation
		ON sync_runs(operation_id, id)
		WHERE operation_id IS NOT NULL
	`); err != nil {
		return fmt.Errorf("create sync operation index: %w", err)
	}
	if err := s.ensureCardDAVConflictPendingInvariant(ctx); err != nil {
		return fmt.Errorf("migrate CardDAV conflict pending state: %w", err)
	}
	if err := s.ensureVCardSourceResourceIdentityIndexes(ctx); err != nil {
		return fmt.Errorf("scope vCard identities to source resources: %w", err)
	}
	if err := s.runOnceMigration(ctx, migrationCardDAVDisplayNameOwnership, 1, false, func(ctx context.Context) error {
		return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET owns_display_name = TRUE
				WHERE person_id IS NOT NULL AND (governance = 'remote' OR EXISTS (
				  SELECT 1 FROM carddav_publications publication WHERE publication.person_id = carddav_resources.person_id
				  AND publication.address_book_id = carddav_resources.address_book_id AND publication.href = carddav_resources.href
				  AND publication.desired = TRUE AND publication.pending_operation IS NULL))
				AND NOT EXISTS (SELECT 1 FROM carddav_resources other WHERE other.person_id = carddav_resources.person_id
				  AND other.id <> carddav_resources.id) AND EXISTS (
					SELECT 1 FROM persons p JOIN person_names n ON n.person_id = p.id
					WHERE p.id = carddav_resources.person_id AND p.revision = carddav_resources.person_revision_at_bind
					  AND p.display_name = n.formatted AND n.source = 'carddav_import'
					  AND n.source_ref = 'carddav:' || CAST(carddav_resources.address_book_id AS TEXT)
					  AND n.source_resource_uid = carddav_resources.href AND n.name_kind = 'formatted'
					  AND n.active_until IS NULL AND n.superseded_at IS NULL
					  AND NOT EXISTS (SELECT 1 FROM person_names other WHERE other.person_id = n.person_id
						AND other.source = n.source AND other.source_ref = n.source_ref
						AND other.source_resource_uid = n.source_resource_uid AND other.name_kind = n.name_kind
						AND other.active_until IS NULL AND other.superseded_at IS NULL AND other.id <> n.id))`)
			return err
		})
	}); err != nil {
		return fmt.Errorf("migrate CardDAV display-name ownership: %w", err)
	}
	// A local create writes its publication before its resource. Existing SQLite
	// timestamps have one-second resolution, so equal values are ambiguous: a
	// remote card matched by the person's UID can also be published in the same
	// second. Backfill only strict ordering evidence; newly created local
	// resources set locally_published after publication succeeds. Desired and
	// pending state do not affect origin.
	if err := s.runOnceMigration(ctx, migrationCardDAVLocalPublicationOrigin, 1, false, func(ctx context.Context) error {
		return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET locally_published = TRUE
				WHERE EXISTS (
					SELECT 1 FROM carddav_publications publication
					WHERE publication.person_id = carddav_resources.person_id
					  AND publication.address_book_id = carddav_resources.address_book_id
					  AND publication.href = carddav_resources.href
					  AND publication.created_at < carddav_resources.created_at
				)`)
			return err
		})
	}); err != nil {
		return fmt.Errorf("migrate CardDAV local publication origin: %w", err)
	}

	// Organization domains written before IDNA normalization may still contain
	// Unicode. Canonicalize them before fact resolution compares incoming ASCII
	// references with persisted roots and identifiers.
	if err := s.runOnceMigration(
		ctx, migrationOrganizationDomainIDNA, 1, false,
		func(ctx context.Context) error {
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				return s.canonicalizeLegacyOrganizationDomains(ctx, tx)
			})
		},
	); err != nil {
		return fmt.Errorf("canonicalize organization domains: %w", err)
	}
	// Recovery reads only acceptances whose link transaction may not have
	// committed. Create this after the legacy-column loop: schema.sql is
	// executed before that loop, so an upgraded table does not have the column
	// yet when its CREATE TABLE IF NOT EXISTS is skipped.
	if _, err := s.db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_identity_match_candidates_application_pending
		ON identity_match_candidates(application_pending, id)
		WHERE state = 'accepted'
	`); err != nil {
		return fmt.Errorf("index pending identity match applications: %w", err)
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.ensureParticipantIdentifierServiceScopeIndex(ctx); err != nil {
			return fmt.Errorf("create participant identifier service-scope index: %w", err)
		}
		// This one-shot backfill must run after LegacyColumnMigrations so upgraded
		// databases have the nullable service/scope columns before they are read.
		if err := s.ensureParticipantIdentifierServiceScope(ctx); err != nil {
			return fmt.Errorf("classify participant identifier service scope: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Stable source-part identity supersedes content hash for attachment rows
	// that have it. The legacy hash index remains only for rows whose source
	// cannot provide an occurrence key. This runs after the column migrations
	// because upgraded archives do not have source_part_key before this point.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.ensureAttachmentOccurrenceUniqueIndexes(ctx)
	}); err != nil {
		return err
	}

	// Relax message_recipients uniqueness to include the normalized envelope
	// address before installing triggers that read the table. SQLite rebuilds a
	// legacy table-level UNIQUE away; installing the triggers first lets SQLite
	// rewrite their definitions during that swap and leaves them pointing at a
	// temporary table after it is dropped. The migration itself restores any
	// pre-existing sweep definitions transactionally, while this ordering keeps
	// fresh and normally upgraded archives on the simple repair-before-install
	// path. PostgreSQL does not rebuild the table but shares the ordering.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.ensureRecipientEnvelopeUniqueIndex(ctx); err != nil {
			return fmt.Errorf("ensure idx_message_recipients_envelope unique: %w", err)
		}
		// Legacy archives gain is_relayed before the envelope table rebuild.
		if !s.IsPostgreSQL() {
			if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_message_recipients_relayed_domain
				ON message_recipients(`+identityindex.SenderEnvelopeDomainExpr("email_address")+`, message_id) WHERE is_relayed;
				CREATE INDEX IF NOT EXISTS idx_participants_domain_lower ON participants(LOWER(domain))`); err != nil {
				return fmt.Errorf("index recipient domains: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// Create the message watermark, contextual embedding journal, and attachment
	// change journal triggers. This must run after the migration loop above,
	// which adds the legacy columns referenced by those triggers.
	//
	// It runs HERE, immediately after the columns exist, rather than at the end
	// of the upgrade: everything below is index builds and whole-table backfills
	// that take minutes on a large archive, and until the INSERT trigger exists
	// a message written by another connection lands with content_changed_at
	// NULL. That is terminal — the feed's range predicate excludes NULL and the
	// backfill's ledger sentinel means it never runs again — so the row would
	// never appear in the change feed. Ordering the triggers first makes the
	// INSERT trigger the writer for those rows and leaves the backfill's
	// `WHERE content_changed_at IS NULL` correctly finding nothing to do for
	// them.
	//
	// Safe with respect to the backfills below. Neither is re-stamped by the
	// content_changed_at triggers: those are scoped to INSERT or to
	// `UPDATE OF <content columns>`, and content_changed_at is not one of those
	// columns, so a statement naming only the watermark never matches. The
	// last_modified backfill writes a value that differs from the old NULL,
	// which is what both dialects' last_modified triggers yield to. The reverse
	// interaction — the content_changed_at backfill tripping the last_modified
	// trigger — is now backend-specific and documented at that backfill: on
	// PostgreSQL the trigger is blanket and still fires; on SQLite its UPDATE OF
	// scope excludes content_changed_at, so a statement naming only the
	// watermark no longer bumps last_modified.
	//
	// On SQLite this covers the content_changed_at triggers plus the messages
	// last_modified trigger, which needs an UPDATE OF scope built from the live
	// column list (see lastModifiedUpdateOfColumns) and so cannot be static SQL;
	// only the message_bodies last_modified pair still rides schema.sql. On
	// PostgreSQL it covers both sets.
	// Both dialects drop and recreate. The versioned migration makes that repair
	// once per trigger definition instead of taking trigger locks on every open;
	// bump the migration name whenever the definition or tracked column list
	// changes. Run under runMaintenance for consistency with EnsureFTSIndex (no
	// statement_timeout cap on the DDL).
	//
	// The dialect gets the transaction BOUND to ctx, not the raw one: runMaintenance
	// has just disabled the pool-wide statement_timeout, and on PostgreSQL a DROP or
	// CREATE TRIGGER queues behind any conflicting lock on `messages` with nothing
	// left to cut it off. Handed the raw transaction, whose Exec and QueryRow bottom
	// out in context.Background(), that wait ignores SIGINT and SIGTERM for as long
	// as the lock is held.
	if err := s.dialect.ValidateMessageWatermarks(boundQuerier{ctx: ctx, q: s.db}); err != nil {
		return fmt.Errorf("validate message watermarks: %w", err)
	}
	watermarkTriggersAlreadyApplied, err := s.IsMigrationAppliedContext(
		ctx, migrationMessageWatermarkTriggers, 1)
	if err != nil {
		return fmt.Errorf("check message watermark trigger migration: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationMessageWatermarkTriggers, 1, false,
		func(ctx context.Context) error {
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				return s.dialect.EnsureTriggers(boundQuerier{ctx: ctx, q: tx})
			})
		},
	); err != nil {
		return fmt.Errorf("ensure message watermark triggers: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationEmbeddingChangeJournalTriggers, 1, false,
		func(ctx context.Context) error {
			// A fresh archive (or a pre-watermark archive) just ran the current
			// EnsureTriggers above, which already includes the journal definitions.
			// Only an archive that entered this InitSchema with watermark v1 applied
			// needs a second pass to upgrade its existing trigger set.
			if !watermarkTriggersAlreadyApplied {
				return nil
			}
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				return s.dialect.EnsureTriggers(boundQuerier{ctx: ctx, q: tx})
			})
		},
	); err != nil {
		return fmt.Errorf("ensure embedding change journal triggers: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationPersonSweepChangeTriggers, 1, false,
		func(ctx context.Context) error {
			// Fresh archives installed the current definitions with the watermark
			// triggers above. Existing archives and explicit repair runs need a
			// second pass because EnsureTriggers owns the shared mutation tables.
			if !watermarkTriggersAlreadyApplied {
				return nil
			}
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				return s.dialect.EnsureTriggers(boundQuerier{ctx: ctx, q: tx})
			})
		},
	); err != nil {
		return fmt.Errorf("ensure person sweep change triggers: %w", err)
	}
	// Replace callers before dropping the document helper they used. Each
	// committed migration boundary must leave message writes usable.
	if err := s.runOnceMigration(ctx, "drop_document_index_v1", 1, false, s.dropDocumentIndex); err != nil {
		return err
	}
	activityTriggersApplied, err := s.IsMigrationAppliedContext(
		ctx, migrationActivityProjectionTriggers, 1)
	if err != nil {
		return fmt.Errorf("check activity projection trigger migration: %w", err)
	}
	if !activityTriggersApplied && deferred != nil {
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			return s.dialect.EnsureActivityProjectionTriggers(
				boundQuerier{ctx: ctx, q: tx},
			)
		}); err != nil {
			return fmt.Errorf("ensure activity projection triggers: %w", err)
		}
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationActivityProjectionTriggers, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					if deferred == nil {
						if err := s.dialect.EnsureActivityProjectionTriggers(
							boundQuerier{ctx: ctx, q: tx},
						); err != nil {
							return err
						}
					}
					_, err := tx.ExecContext(ctx, activityrecord.RequeueSQL(`
						SELECT ae.message_id, 1, CURRENT_TIMESTAMP
						FROM activity_events ae JOIN messages m ON m.id = ae.message_id
						LEFT JOIN sources src ON src.id = m.source_id
						WHERE `+s.activityUnsentSQL()))
					return err
				})
			},
		); err != nil {
			return fmt.Errorf("ensure activity projection triggers: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// A repeat import can skip unchanged messages, so repair previously
	// observed direct messages even when the owner hasn't supplied a handle.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(ctx, migrationAppleDirectActivity, 1, false, func(ctx context.Context) error {
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				_, err := tx.ExecContext(ctx, activityrecord.RequeueSQL(`
					SELECT ae.message_id, 1, CURRENT_TIMESTAMP
					FROM activity_events ae
					JOIN sources src ON src.id = ae.source_id
					JOIN conversations c ON c.id = ae.conversation_id
					WHERE src.source_type = 'apple_messages' AND c.conversation_type = 'direct_chat'
					  AND ae.direction = 'observed'`))
				return err
			})
		})
	}); err != nil {
		return fmt.Errorf("requeue received Apple Messages: %w", err)
	}

	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationMessagesHiddenTextBackfill, 1, false, s.backfillMessagesHiddenText); err != nil {
			return fmt.Errorf("backfill messages hidden text flags: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Gmail exposes archived chat transcripts as MIME messages carrying its
	// system CHAT label. Older syncs stored every Gmail payload as email, which
	// made the archive present these transcripts as separate email items. Run
	// after the message and activity triggers exist so reclassified rows
	// invalidate analytical and relationship projections like a normal update.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(
			ctx, migrationGmailChatClassification, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					return s.classifyLegacyGmailChats(ctx, tx)
				})
			},
		)
	}); err != nil {
		return err
	}

	if deferred != nil {
		if err := s.captureGmailSnippetUnescapeBound(ctx); err != nil {
			return err
		}
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationGmailSnippetUnescape, 1, false, s.backfillGmailSnippetUnescape); err != nil {
			return fmt.Errorf("unescape legacy Gmail snippets: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Initialize explicit attribution provenance for every legacy message once
	// under the maintenance timeout escape hatch. Granola and Circleback
	// historically derived is_from_me from confirmed organizer identities.
	// Google Calendar combined that signal with Organizer.Self, so its archived
	// event payload separates source-native ownership from identity-derived
	// ownership. Other providers' existing values are source-native. Runtime
	// identity mutations can then update only rows whose derived attribution
	// actually changes instead of rewriting an entire source to initialize NULL
	// provenance.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(
			ctx, migrationMessageAttributionProvenance, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(
					ctx,
					func(ctx context.Context, tx *loggedTx) error {
						if err := backfillLegacyMessageAttributionProvenance(ctx, tx); err != nil {
							return err
						}

						// Published message shards used to trust the effective
						// is_from_me value. The provenance migration changes cache
						// inputs even when no identity is added or removed, so advance
						// the account-identity revision in the same transaction as the
						// repaired rows. Empty archives have no stale shards to
						// invalidate.
						var hasMessages bool
						if err := tx.QueryRowContext(
							ctx,
							`SELECT EXISTS (SELECT 1 FROM messages)`,
						).Scan(&hasMessages); err != nil {
							return fmt.Errorf("check attribution migration cache impact: %w", err)
						}
						if !hasMessages {
							return nil
						}
						return s.bumpAccountIdentityRevisionContext(ctx, tx)
					},
				)
			},
		)
	}); err != nil {
		return err
	}

	// Runs after the legacy-column loop (upgraded archives need the
	// address_key column before it is read, backfilled, and uniquely
	// indexed) and after the attribution-provenance migration above: a
	// duplicate collapse refreshes message attribution, and that refresh
	// folds identity matches into is_from_me. On a pre-provenance archive
	// the backfill would then read those identity-derived values as
	// source-native, permanently mislabeling ownership provenance.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.ensureAccountIdentityAddressKeys(ctx); err != nil {
			return fmt.Errorf("ensure account identity address keys: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	// Mark schema writes ready only after required ON CONFLICT unique indexes,
	// legacy attribution provenance, and account identity address keys are all
	// installed so failed retries cannot expose writes to missing constraints
	// or mislabeled message ownership.
	if err := runOrDefer(func(context.Context) error {
		s.setSchemaWriteReady(true)
		return nil
	}); err != nil {
		return err
	}
	// Schedule non-unique schema-file indexes after write-readiness prerequisites
	// above, with one maintenance transaction per statement so PostgreSQL
	// releases each table's SHARE lock immediately.
	if len(deferredSchemaIndexes) > 0 {
		files := deferredSchemaIndexes
		if err := runOrDefer(func(ctx context.Context) error {
			for _, file := range files {
				for _, stmt := range file.stmts {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
						if _, err := tx.ExecContext(ctx, stmt); err != nil {
							return fmt.Errorf("execute deferred index from %s: %w", file.filename, err)
						}
						return nil
					}); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Identity discovery scans one source in message-ID order. On SQLite the
	// plain idx_messages_source index already orders ties by rowid, so no
	// separate composite index is needed there (see schema.sql). PostgreSQL
	// still needs the explicit composite indexes. Fresh schemas build the
	// canonical RFC822 index inline above while messages is empty; the helper's
	// IF NOT EXISTS is then a no-op. Missing indexes on existing archives are
	// built via CREATE INDEX CONCURRENTLY on a dedicated connection so the
	// one-time build never blocks writers or needs the pool-wide
	// statement_timeout escape hatch (CONCURRENTLY cannot run inside a
	// transaction at all, so runMaintenance does not apply here). Carries ctx
	// like every other statement in this method: a cancelled build leaves at
	// worst an INVALID leftover, rebuilt on upgrade, msgvault migrate, or setup.
	if err := runOrDefer(func(ctx context.Context) error {
		if s.beforeLargeIndexBuildHook != nil {
			s.beforeLargeIndexBuildHook()
		}
		s.buildLargeIndexesConcurrently(ctx)
		return ctx.Err()
	}); err != nil {
		return err
	}

	// Partial expression indexes for live-message listing and date filtering.
	// The first is a covering index for the ListMessages page
	// (GET /api/v1/messages).
	// That query counts and paginates live messages ordered by
	// COALESCE(sent_at, received_at, internal_date) DESC, id DESC. Without an
	// index matching both the live-messages predicate and that sort key, SQLite
	// falls back to a full scan of the messages table (multiple GB on a large
	// archive) plus a temp-B-tree sort for every page — measured at seconds per
	// 5-row page. The partial expression index lets COUNT read only the compact
	// index and lets the page query walk it in order and stop at LIMIT,
	// eliminating both the full scan and the sort (~29x faster COUNT, no sort).
	// The second serves query-engine filters that compare julianday(sent_at) so
	// mixed-offset timestamps remain correct without scanning the plain sent_at
	// index. The third matches SearchMessages' COALESCE-based Julian-day
	// predicate; without it, date-bounded counts scan every live message.
	//
	// Runs after the legacy ADD COLUMN loop above so deleted_at /
	// deleted_from_source_at exist on upgraded DBs. SQLite only: PostgreSQL
	// autovacuum keeps planner statistics current and picks its own plan, and
	// the index expression syntax differs; the measured regression is specific
	// to the statistics-free SQLite archive. Built under runMaintenance so the
	// one-time index build over a large table is not cut off by the pool-wide
	// 30s statement_timeout (finding S1). IF NOT EXISTS is idempotent per start.
	if !s.IsPostgreSQL() {
		indexes := func(ctx context.Context) error {
			if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_source_sent_at ON messages(coalesce(source_id, source_id), sent_at)`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_calendar_events_ical_uid ON calendar_events(ical_uid)`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_conversation_id ON messages(conversation_id, id)`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_source_conversation_snowflake
				    ON messages(source_id, conversation_id, LENGTH(source_message_id), source_message_id)
			`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_conversation_content_changed
				    ON messages(conversation_id, content_changed_at)
			`); err != nil {
					return err
				}
				// Beeper context guards on membership and title triggers seek live messages by conversation.
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_beeper_conversation
				    ON messages(conversation_id, message_type) WHERE deleted_at IS NULL
			`); err != nil {
					return err
				}
				// Conversation windows retain source-deleted messages and seek by timestamp and ID.
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_conversation_timeline
				    ON messages(conversation_id, COALESCE(sent_at, received_at, internal_date), id)
				    WHERE deleted_at IS NULL
			`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_conversation_sent_at_julianday
				    ON messages(conversation_id, NULLIF(julianday(sent_at), `+sqliteutil.ZeroTimeJulianDay+`), id, source_id)
				    WHERE deleted_at IS NULL
			`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_live_sent_at
				    ON messages(COALESCE(sent_at, received_at, internal_date) DESC, id DESC)
				    WHERE deleted_at IS NULL AND deleted_from_source_at IS NULL
			`); err != nil {
					return err
				}
				// Attachment searches include both live and source-deleted messages.
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_live_attachment_sent_at
				    ON messages(has_attachments, COALESCE(sent_at, received_at, internal_date) DESC, id DESC)
				    WHERE has_attachments = 1 AND deleted_at IS NULL
			`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_sent_at_julianday
				    ON messages(julianday(sent_at))
			`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_live_timestamp_julianday
				    ON messages(julianday(COALESCE(sent_at, received_at, internal_date)))
				    WHERE deleted_at IS NULL AND deleted_from_source_at IS NULL
			`)
				return err
			}); err != nil {
				return fmt.Errorf("create live message timestamp indexes: %w", err)
			}

			// Partial indexes over the deletion timestamps. The analytics cache
			// staleness check (cacheNeedsBuild) counts messages source-deleted or
			// dedup-hidden since the last build on every daemon start, before the
			// API server binds. Neither predicate is served by an existing index
			// (idx_messages_deleted leads with source_id), so each COUNT was a
			// full scan of the messages table — measured at ~4.5s on a cold page
			// cache over a 2.5M-row archive, which was the entire cold-start
			// latency of `msgvault search`. The partial form keeps the indexes
			// proportional to the deleted rows only, so live-message insert and
			// update paths pay no maintenance for them.
			if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_deleted_from_source_at
				    ON messages(deleted_from_source_at)
				    WHERE deleted_from_source_at IS NOT NULL
			`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_deleted_at
				    ON messages(deleted_at)
				    WHERE deleted_at IS NOT NULL
			`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
				CREATE INDEX IF NOT EXISTS idx_messages_scoped_stats
				    ON messages(source_id, deleted_from_source_at, deleted_at, conversation_id)
			`)
				return err
			}); err != nil {
				return fmt.Errorf("create deletion timestamp indexes: %w", err)
			}

			return nil
		}
		if err := runOrDefer(indexes); err != nil {
			return err
		}
		if err := runOrDefer(func(ctx context.Context) error {
			if err := s.ensureFromAddressIndex(ctx); err != nil {
				return fmt.Errorf("create identity From-envelope index: %w", err)
			}
			if err := s.ensureMessageRecipientsNormalizedEmailIndex(ctx); err != nil {
				return fmt.Errorf("create normalized recipient-envelope index: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Indexes over attachment thumbnail hash/path serve pack enumeration and
	// remove-account's per-candidate reference checks. The LOWER(hash)
	// expression indexes serve alias-aware pack reads, pruning, and repack
	// liveness without scanning the full attachments table for every packed
	// entry. PostgreSQL only here:
	// schema_pg.sql executes before any maintenance hatch is available, and on
	// an existing large archive the one-time builds can exceed the pool-wide
	// 30s statement_timeout, so they run under runMaintenance (finding S1) like
	// the other one-time index builds above. SQLite keeps both in schema.sql —
	// it has no statement_timeout. IF NOT EXISTS is idempotent per start.
	if s.IsPostgreSQL() {
		if err := runOrDefer(func(ctx context.Context) error {
			if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				if _, err := tx.ExecContext(ctx, `
					CREATE INDEX IF NOT EXISTS idx_attachments_thumbnail_hash
					    ON attachments(thumbnail_hash)
				`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					CREATE INDEX IF NOT EXISTS idx_attachments_thumbnail_path
					    ON attachments(thumbnail_path)
				`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					CREATE INDEX IF NOT EXISTS idx_attachments_content_hash_lower
					    ON attachments(LOWER(content_hash))
				`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
					CREATE INDEX IF NOT EXISTS idx_attachments_thumbnail_hash_lower
					    ON attachments(LOWER(thumbnail_hash))
				`)
				return err
			}); err != nil {
				return fmt.Errorf("create attachment lookup indexes: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Indexes over rfc822_message_id serve dedup. The plain index serves the
	// per-group message lookup (GetDuplicateGroupMessages /
	// GetDuplicateGroupMessagesBatch). Without it, each lookup was a full
	// scan of the messages table — measured at ~190ms/lookup, with one
	// lookup per duplicate group, so a scan with 22k groups burned the
	// entire 30-minute CLI plan-request timeout before content-hash
	// comparison even started (kenn-io/msgvault#510). Plain (non-partial)
	// index: a partial WHERE rfc822_message_id IS NOT NULL AND != '' form is
	// not usable by the planner for this table's bound `= ?` / `IN (...)`
	// lookups — SQLite can't prove col = ? implies col != '' since ? could
	// bind to '' — so it would silently fall back to SCAN (verified via
	// EXPLAIN QUERY PLAN before writing this).
	//
	// The composite expression/source index serves duplicate discovery
	// (FindDuplicatesByRFC822ID), whose GROUP BY runs the canonical
	// (bracket-unwrapped) Message-ID expression — a computed CASE/SUBSTR the
	// plain index cannot serve. Canonical ID leads the index so grouping can
	// stream in index order; source_id lets Engine.Scan's mandatory source scope
	// be evaluated from the same index. The indexed expression is generated by
	// the same dialect method as the query, keeping them byte-identical so the
	// planner matches them; dedup_index_test.go and dedup_index_pg_test.go pin
	// scoped query plans against drift.
	//
	// PostgreSQL creates this index inline near the start of InitSchema when the
	// messages table did not exist beforehand. Existing archives build it earlier
	// through buildLargeIndexesConcurrently: CREATE INDEX CONCURRENTLY must run
	// outside a transaction to avoid blocking writers, and that path also drops
	// INVALID leftovers before retrying. SQLite has no concurrent DDL and creates
	// it here. IF NOT EXISTS keeps every path idempotent.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_messages_rfc822_message_id
			    ON messages(rfc822_message_id)
		`)
			return err
		})
	}); err != nil {
		return fmt.Errorf("create rfc822 message id index: %w", err)
	}
	if !s.IsPostgreSQL() {
		if err := runOrDefer(func(ctx context.Context) error {
			if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS `+rfc822CanonicalIndexName+` `+s.dialect.RFC822CanonicalIDIndexDefinition())
				return err
			}); err != nil {
				return fmt.Errorf("create canonical rfc822 message id index: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Backfill last_modified for rows that predate the column. SQLite cannot
	// ADD COLUMN with a non-constant default, so the legacy ADD COLUMN above
	// leaves existing rows NULL; this one-shot UPDATE sets them to
	// CURRENT_TIMESTAMP so the embed worker's CAS token is a comparable value
	// (a NULL token would never satisfy `last_modified = ?` and the row would
	// loop "needs embedding" forever). Idempotent and portable: on a fresh
	// DB (or PostgreSQL, whose ADD COLUMN ... DEFAULT CURRENT_TIMESTAMP
	// backfills automatically) no rows are NULL, so this is a no-op. Gated
	// on the applied_migrations ledger: last_modified has no index, so the
	// UPDATE's WHERE clause is a full scan of the messages table — the
	// dominant cost of daemon startup on a large archive — and it never
	// finds work after the first run. Run under runMaintenance so the
	// full-table UPDATE on a large archive is not cut off by the pool-wide
	// statement_timeout (no-op reset on SQLite).
	forceLastModifiedBackfill := lastModifiedColumnAdded
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationMessagesLastModifiedBackfill, 1, forceLastModifiedBackfill,
			func(ctx context.Context) error {
				if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					_, err := tx.ExecContext(ctx,
						`UPDATE messages SET last_modified = `+s.dialect.Now()+
							` WHERE last_modified IS NULL`)
					return err
				}); err != nil {
					return fmt.Errorf("backfill last_modified: %w", err)
				}
				return nil
			},
		); err != nil {
			return err
		}
		forceLastModifiedBackfill = false
		return nil
	}); err != nil {
		return err
	}

	// Upgraded SQLite tables have no last_modified DEFAULT. Bodyless imports
	// could therefore create new NULLs after the original backfill completed.
	// The shared message upsert now stamps inserts and updates explicitly;
	// repair existing NULLs once, without changing valid concurrency tokens.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runOnceMigration(
			ctx, migrationMessagesLastModifiedNullRepair, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
					_, err := tx.ExecContext(ctx,
						`UPDATE messages SET last_modified = `+s.dialect.Now()+
							` WHERE last_modified IS NULL`)
					if err != nil {
						return fmt.Errorf("repair NULL last_modified: %w", err)
					}
					return nil
				})
			},
		)
	}); err != nil {
		return err
	}

	// Pre-revision workers cleared embed_gen when source or contextual inputs
	// changed. Their vectors and the new embedding_revision column both start
	// at zero, so baseline unstamped messages once before a later rebuild can
	// publish a new-generation vector and accidentally make an old-generation
	// vector look current again.
	if err := s.runOnceMigration(
		ctx, migrationMessageEmbeddingRevisionBaseline, 1, false,
		func(ctx context.Context) error {
			return s.backfillMessageEmbeddingRevisionBaseline(ctx)
		},
	); err != nil {
		return fmt.Errorf("backfill message embedding revisions: %w", err)
	}

	// Archives that classified rooms before derived cleanup existed have cold
	// rooms whose vectors were never pruned, and no cleanup target to say so.
	if err := s.runOnceMigration(
		ctx, migrationConversationPolicyCleanupSeed, 1, false,
		s.seedConversationPolicyCleanup,
	); err != nil {
		return fmt.Errorf("seed conversation policy cleanup: %w", err)
	}

	// Backfill content_changed_at for rows that predate the column, in
	// committed batches (backfillContentChangedAt). Gated on the ledger
	// because the scan never finds work after the first completed run; no
	// forced-rerun path is needed (unlike last_modified's) because the column
	// and its sentinel ship in the same release. The ledger is marked only
	// after every batch has committed, so an interrupted upgrade re-enters the
	// loop on the next open rather than declaring itself done.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationMessagesContentChangedAtBackfill, 1, false,
			func(ctx context.Context) error {
				if err := s.backfillContentChangedAt(ctx); err != nil {
					return fmt.Errorf("backfill content_changed_at: %w", err)
				}
				return nil
			},
		); err != nil {
			return err
		}
		if s.initSchemaWindowHook != nil {
			s.initSchemaWindowHook()
		}
		return nil
	}); err != nil {
		return err
	}

	// Keyset index for the content-change feed, on both backends. Composite
	// (content_changed_at, id) because the feed's cursor is exactly that pair.
	// Created here rather than in the schema files because those run before the
	// ADD COLUMN migration above (cr2-10). Under runMaintenance: the one-time
	// build over a large archive can exceed the pool-wide statement_timeout.
	if err := runOrDefer(func(ctx context.Context) error {
		return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx,
				`CREATE INDEX IF NOT EXISTS idx_messages_content_changed_at
			     ON messages(content_changed_at, id)`)
			return err
		})
	}); err != nil {
		return fmt.Errorf("create content_changed_at index: %w", err)
	}
	// Incremental IMAP capture checks whether this index exists before hinting it.
	if !s.IsPostgreSQL() {
		if err := runOrDefer(func(ctx context.Context) error {
			if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_source_content_changed ON messages(source_id, content_changed_at)`)
				return err
			}); err != nil {
				return fmt.Errorf("create source content_changed_at index: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Create FTS indexes that depend on columns just added by the legacy
	// migrations (PostgreSQL's GIN index on messages.search_fts). No-op on
	// SQLite. Must run after the migration loop above. [cr2-10]
	//
	// Run under runMaintenance: the GIN build over a populated messages
	// table can exceed the pool-wide 30s statement_timeout on a large
	// archive, so the maintenance hatch disables it for this tx (finding
	// S1). No-op timeout reset on SQLite.
	//
	// The dialect gets the transaction BOUND to ctx, not the raw one, for the
	// same reason the trigger DDL above does: runMaintenance has just disabled
	// the pool-wide statement_timeout, and a GIN or partial index build queued
	// behind a conflicting lock on `messages` has nothing else left to cut it
	// off. Handed the raw transaction, whose Exec bottoms out in
	// context.Background(), that wait ignores SIGINT and SIGTERM for as long as
	// the lock is held.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			return s.dialect.EnsureFTSIndex(boundQuerier{ctx: ctx, q: tx})
		}); err != nil {
			return fmt.Errorf("ensure FTS index: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Drop the obsolete partial index over messages needing embedding. It was
	// redundant with the per-generation embed watermark (the work-finder scan
	// rides the messages PRIMARY KEY B-tree via `id > :watermark ORDER BY id`)
	// and useless during a rebuild (old-gen leftovers carry a non-NULL embed_gen
	// that an `embed_gen IS NULL` index never covers), while costing index
	// maintenance on the two hottest write paths (message insert + embed_gen
	// stamp). DROP IF EXISTS is idempotent and portable across SQLite/PG; it
	// cleans up any dev DB that already created the index. Run under
	// runMaintenance to match the original CREATE's transaction context.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx,
				`DROP INDEX IF EXISTS idx_messages_embed_gen`)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_sync_runs_completed`)
			return err
		}); err != nil {
			return fmt.Errorf("drop obsolete indexes: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Load the optional FTS schema, if the dialect keeps one separate.
	// PostgreSQL returns "" here because its tsvector lives in the main schema.
	if ftsFile := s.dialect.SchemaFTS(); ftsFile != "" {
		ftsSchema, err := schemaFS.ReadFile(ftsFile)
		if err != nil {
			return fmt.Errorf("read %s: %w", ftsFile, err)
		}
		// Bound to ctx like the rest of the DDL above. A cancellation here is
		// not a missing module: IsNoSuchModuleError does not match it, so it is
		// reported rather than swallowed by the fall-through below.
		if _, err := s.db.ExecContext(ctx, string(ftsSchema)); err != nil {
			if !s.dialect.IsNoSuchModuleError(err) {
				return fmt.Errorf("init FTS schema: %w", err)
			}
			// Module not compiled in; availability stays false. Fall
			// through so the rest of schema init still runs.
		}
	}
	if err := s.ensureArchiveUIDContext(ctx); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationMeetingProjectionV1, meetingProjectionVersion, false, s.backfillMeetingProjectionsContext); err != nil {
			return fmt.Errorf("initialize meeting projections: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if deferred != nil {
		if err := s.runMaintenance(ctx, s.installChatMembersSchema); err != nil {
			return err
		}
		if err := s.runMaintenance(ctx, s.installSourceMessageCounts); err != nil {
			return err
		}
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runMaintenance(ctx, s.installChatMembersOwnerIndex); err != nil {
			return err
		}
		if err := s.runOnceMigration(ctx, migrationChatMembers, 1, false, s.rebuildChatMembersContext); err != nil {
			return fmt.Errorf("initialize chat members projection: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationSourceMessageCounts, 1, false, s.initSourceMessageCountsContext); err != nil {
			return fmt.Errorf("initialize source message counts: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationChatMessageParticipants, 1, false, s.initChatMessageParticipantsContext); err != nil {
			return fmt.Errorf("initialize chat message participants: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationCalendarEventProjectionV1, calendarEventProjectionVersion, false, s.backfillCalendarEventProjectionsContext); err != nil {
			return fmt.Errorf("initialize calendar event projections: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Probe availability through the dialect so it works uniformly for
	// backends that carry FTS inside their main schema. The probe is a query
	// like any other and carries ctx: it returns a bool, so a cancellation that
	// was not reported as an error would be recorded as "search is unavailable"
	// on a store the daemon is about to hand to callers.
	available, err := s.dialect.FTSAvailable(ctx, ReadDBContext(ctx, s.db.DB))
	if err != nil {
		return fmt.Errorf("probe FTS availability: %w", err)
	}
	s.setFTS5Available(available)
	if !s.IsPostgreSQL() {
		rebuildRequired, err := s.ftsRebuildRequiredContext(ctx)
		if err != nil {
			return fmt.Errorf("read FTS rebuild state: %w", err)
		}
		if !available {
			if !rebuildRequired {
				hasFTSTable, err := s.sqliteFTSTableExistsContext(ctx)
				if err != nil {
					return fmt.Errorf("check messages_fts presence: %w", err)
				}
				if hasFTSTable {
					if err := s.setFTSRebuildRequiredContext(ctx, true); err != nil {
						return fmt.Errorf("record FTS rebuild marker: %w", err)
					}
				}
			}
		} else if rebuildRequired {
			s.setFTSSearchReady(false)
			if err := runOrDefer(func(ctx context.Context) error {
				if !rebuildRequired {
					return nil
				}
				s.setFTSSearchReady(false)
				if _, err := s.RebuildFTSContext(ctx, nil); err != nil {
					return fmt.Errorf("rebuild full-text search index: %w", err)
				}
				if err := s.setFTSRebuildRequiredContext(ctx, false); err != nil {
					return fmt.Errorf("clear FTS rebuild marker: %w", err)
				}
				rebuildRequired = false
				return nil
			}); err != nil {
				return err
			}
		}
	}

	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.ensureMetadataFTS(ctx, available); err != nil {
			return fmt.Errorf("initialize metadata substring index: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := s.EnsureSeededAttributeDefinitionsContext(ctx); err != nil {
		return fmt.Errorf("ensure seeded attribute definitions: %w", err)
	}

	// The CardDAV inference export backfill projects every person's vCard
	// attributes, so it must run after LegacyColumnMigrations has added the
	// attribute_definitions columns it selects and after seeding has installed
	// the vCard mappings that decide which inferred facts are exportable.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationCardDAVInferenceExportState, 1, false,
			s.backfillCardDAVInferenceExportState,
		); err != nil {
			return fmt.Errorf("backfill CardDAV inference export state: %w", err)
		}
		if err := s.runOnceMigration(
			ctx, migrationCardDAVInferenceExportStateV2, 1, false,
			s.backfillCardDAVInferenceExportStateV2,
		); err != nil {
			return fmt.Errorf("backfill CardDAV inference export state for names and contacts: %w", err)
		}
		if err := s.runOnceMigration(ctx, migrationCardDAVInferenceExportStateV3, 1, false, s.backfillCardDAVInferenceExportStateV3); err != nil {
			return fmt.Errorf("backfill CardDAV inference export state for bound cards: %w", err)
		}
		if err := s.runOnceMigration(ctx, migrationCardDAVInferenceExportStateV4, 1, false, s.backfillCardDAVInferenceExportStateV4); err != nil {
			return fmt.Errorf("backfill CardDAV inference export state for dates, categories, and media: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Archived attachment bytes are named by their hash. Run after the legacy
	// attachment columns and triggers exist so repaired rows reach the change
	// journal.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationAttachmentBytesHash, 1, false,
			func(ctx context.Context) error {
				return s.runMaintenance(ctx, s.enforceAttachmentBytesHash)
			},
		); err != nil {
			return fmt.Errorf("enforce attachment bytes hash: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := s.runOnceMigration(ctx, migrationAppleWhatsAppNameProvenance, 1, false, s.backfillAppleParticipantNamesContext); err != nil {
		return fmt.Errorf("backfill Apple WhatsApp name provenance: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationNativeEmailObservationProvenance, 1, false,
		s.backfillNativeEmailObservationProvenanceContext,
	); err != nil {
		return fmt.Errorf("backfill native email observation provenance: %w", err)
	}
	if err := s.runOnceMigration(
		ctx, migrationMessageImportSenderEvidence, 1, false,
		s.backfillMessageImportSenderEvidenceContext,
	); err != nil {
		return fmt.Errorf("backfill message import sender evidence: %w", err)
	}

	// The old importer recorded a To recipient only for an incoming message
	// from a verified peer. For outgoing-only DMs, use the saved membership.
	if err := s.runOnceMigration(ctx, migrationGoogleChatDirect, 1, false, func(ctx context.Context) error {
		_, err := s.db.ExecContext(ctx, `UPDATE conversations SET conversation_type = 'direct_chat'
			WHERE conversation_type = 'chat' AND source_conversation_id LIKE 'DM %'
			  AND source_id IN (SELECT id FROM sources WHERE source_type = 'google_chat')
			  AND (EXISTS (
				SELECT 1 FROM messages m
				JOIN message_recipients r ON r.message_id = m.id
				WHERE m.conversation_id = conversations.id AND r.recipient_type = 'to'
			  ) OR EXISTS (
				SELECT 1 FROM conversation_participants cp
				JOIN participants p ON p.id = cp.participant_id
				JOIN sources s ON s.id = conversations.source_id
				WHERE cp.conversation_id = conversations.id
				  AND NOT EXISTS (
					SELECT 1 FROM messages m WHERE m.conversation_id = conversations.id AND m.is_from_me = FALSE
				  )
				GROUP BY cp.conversation_id
				HAVING COUNT(*) = 2 AND SUM(CASE WHEN LOWER(p.email_address) = LOWER(s.identifier) OR EXISTS (
					SELECT 1 FROM participant_identifiers pi
					WHERE pi.participant_id = p.id AND pi.identifier_type = 'email'
					  AND LOWER(pi.identifier_value) = LOWER(s.identifier)
				) THEN 1 ELSE 0 END) = 1
			  ))`)
		return err
	}); err != nil {
		return fmt.Errorf("classify Google Chat direct messages: %w", err)
	}

	// Reconcile the system relationship type catalog on every open: insert
	// missing seeds, repair structural drift, and leave user-owned labels,
	// vCard mappings, colours, icons, and descriptions alone. See
	// EnsureSeededRelationshipTypes for the two column classes.
	if err := s.EnsureSeededRelationshipTypesContext(ctx); err != nil {
		return err
	}

	// Ensure the default "All" collection exists and contains every source.
	if err := s.EnsureDefaultCollectionContext(ctx); err != nil {
		return fmt.Errorf("ensure default collection: %w", err)
	}

	if err := s.ensureFilenameDiscoveryInfrastructure(ctx); err != nil {
		return err
	}
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationFilenameDiscoveryTextFold, TextFoldVersion, false, s.refoldFilenameDiscovery); err != nil {
			return fmt.Errorf("refold filename suggestions: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Search requires policy rows for existing chats. Direct callers run this
	// synchronously before publishing readiness; daemon upgrades defer it into
	// the background upgrade pass before schema_version is stamped.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(ctx, migrationConversationPolicyBootstrap, 1, false, s.bootstrapConversationPolicy); err != nil {
			return fmt.Errorf("initialize conversation policy: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	// After the bootstrap: a room without a policy row reads as not Full, and
	// the migration queues people of messages outside Full rooms.
	if err := runOrDefer(func(ctx context.Context) error {
		if err := s.runOnceMigration(
			ctx, migrationPersonFactEvidenceCitedMessage, 1, false,
			s.backfillPersonFactEvidenceCitedMessage,
		); err != nil {
			return fmt.Errorf("index person fact evidence by cited message: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	return runOrDefer(func(ctx context.Context) error {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO archive_metadata (key, value)
			VALUES ('schema_version', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, strconv.Itoa(SchemaVersion)); err != nil {
			return fmt.Errorf("record completed archive schema version: %w", err)
		}
		return nil
	})
}

// runOnceMigration runs fn when the applied_migrations ledger has no entry for
// name or records a version below the requested minimum (or when force
// overrides that), and writes the entry only after fn returns successfully, so
// a migration that failed or was cancelled runs again on the next open.
//
// It is the single owner of the ledger statements for every one-time step in
// InitSchemaContext, and both of them carry ctx. That is not incidental. The
// read is a gate: answered on a cancelled context it lets the whole migration
// below it run to completion after the operator asked the daemon to stop. The
// write is worse: reached on a cancelled context it stamps "done" on a
// migration that was cut off, and every later open skips it. Keeping both in
// one place is what stops the next migration added to InitSchemaContext from
// reintroducing a contextless pair.
func (s *Store) runOnceMigration(
	ctx context.Context, name string, version int, force bool, fn func(ctx context.Context) error,
) error {
	applied, err := s.IsMigrationAppliedContext(ctx, name, version)
	if err != nil {
		return err
	}
	if applied && !force {
		return nil
	}
	if err := fn(ctx); err != nil {
		return err
	}
	return s.markMigrationAppliedContext(ctx, s.db, name, version)
}

// contentChangedBackfillBatchSize is how many ROWS one backfill batch stamps —
// rows needing the stamp, not ids walked past. Same 5000 the FTS backfill uses
// (backfillFTSRangeContext): large enough that the per-transaction overhead
// disappears against the row work, small enough that one batch's transaction is
// short and its PostgreSQL dead tuples are reclaimable by autovacuum while the
// next batches run. Nothing overrides it in production; a test shrinks it for
// one Store at a time through the per-Store override, never by writing here.
const contentChangedBackfillBatchSize int64 = 5000

// contentChangedBackfillBatch is the batch size this Store's backfill uses:
// the production default unless a test has overridden it for this Store.
func (s *Store) contentChangedBackfillBatch() int64 {
	if s.contentChangedBackfillBatchSizeOverride > 0 {
		return s.contentChangedBackfillBatchSizeOverride
	}
	return contentChangedBackfillBatchSize
}

// contentChangedBackfillBatchHook is a test-only seam: when non-nil it is
// consulted before each batch with the batch's first and last id (inclusive),
// and a non-nil return aborts the backfill at that batch boundary. It lets a
// test interrupt an upgrade exactly between two committed batches — the case
// that decides whether the backfill is resumable — without racing a real crash,
// and it lets a test count the transactions an archive's shape costs. Nil (and
// thus a no-op) in production; only export_test.go ever sets it, and it is
// per-Store: see the field's declaration.

// backfillContentChangedAt seeds content_changed_at on rows that predate the
// column, walking the rows that still need it in committed batches.
//
// Seeded from last_modified rather than "now": an existing archive's
// last_modified is a reasonable estimate of when the row last moved, so each
// backfilled row reports a change time close to its real one. It does NOT
// shorten the first walk — an empty cursor selects every non-NULL watermark, so
// a first-run consumer still receives the whole archive, oldest change first,
// which is what an empty cursor means. What "now" would cost instead is the
// meaning: every pre-existing row would report the upgrade instant as its
// change time, one undifferentiated block, and a consumer resuming mid-walk
// would be paging by id through a single instant rather than through history.
// SQLite runs the seed through strftime so a legacy last_modified in any other
// textual form lands in the one format the triggers write -- its cursor
// comparison is lexical, and a single stray "2024-03-04T05:06:07Z" would sort
// into the wrong place and be skipped or repeated forever. PostgreSQL compares
// TIMESTAMPTZ natively and needs no normalisation.
//
// Batched rather than one whole-table UPDATE, on both backends, for two
// reasons that matter on a large archive at daemon startup:
//
//   - Resumability. Each batch is its own committed transaction, so a restart
//     mid-upgrade keeps every row already stamped and the next run does the
//     remainder. A single transaction over the whole table would roll all of it
//     back, so an archive big enough to take longer than the operator's
//     patience could never finish -- and on PostgreSQL each abandoned attempt
//     would leave a full table's worth of dead tuples behind.
//   - Bounded cost per transaction. PostgreSQL's MVCC rewrites every row it
//     updates, so one whole-table statement holds a transaction open for the
//     entire rewrite, doubles the table's on-disk size until VACUUM catches up
//     (autovacuum cannot reclaim anything while the transaction is open), and
//     writes WAL proportional to the whole table before a single byte is
//     reclaimable. SQLite has no MVCC bloat, but a whole-table UPDATE there
//     holds the single write lock for its full duration, blocking every writer
//     in the process, and grows the WAL by the size of the change before the
//     commit lets a checkpoint truncate it.
//
// Each batch runs under runMaintenance so PostgreSQL's pool-wide 30s
// statement_timeout does not cut a batch off (no-op reset on SQLite).
//
// The walk is a KEYSET walk over the rows that still need work — the next batch
// is "the first N rows with `content_changed_at IS NULL` above the last id
// stamped", ordered by id — rather than a march through the numeric span from
// MIN(id) to MAX(id). It carries the last id seen, so it never adds anything to
// an id and cannot overflow int64 at the top of the id space (where a computed
// batch end wraps negative, matches nothing, and wraps the cursor instead of
// terminating), it makes no assumption about which ids are legal (0 and negative
// ones both are: SQLite's INTEGER PRIMARY KEY is the rowid and the schema
// constrains it no further), and it costs one transaction per batch of ROWS
// rather than one per batch of ids — so a sparse archive, which is what a
// long-lived one looks like after deletions and subset copies, does not pay
// millions of empty transactions at daemon startup before the port is bound.
//
// Re-entry is correct because the predicate is `content_changed_at IS NULL`:
// an already-stamped row is selected by no batch, so a resumed run rewrites
// nothing it already did, and a row stamped by the INSERT trigger or column
// DEFAULT while the backfill is running is left alone. It is not free: the walk
// keeps its cursor in memory only, so a resumed run reads once past the stamped
// prefix before it reaches the remaining work (see the batch loop).
//
// On PostgreSQL each batch bumps last_modified on every row it touches, once,
// at upgrade: that trigger fires on any UPDATE leaving last_modified alone, and
// this statement names only content_changed_at. It cannot be suppressed from
// here — the trigger yields only to a statement writing a DIFFERENT
// last_modified, so preserving the old value is not expressible, and dropping
// the trigger around the backfill would leave the embed worker's CAS token
// unmaintained if the upgrade were interrupted. The consequence is bounded —
// embedding candidate selection keys off embed_gen, not last_modified, and the
// bump happens once per archive — so it is documented rather than worked
// around.
//
// SQLite does not bump: its last_modified trigger is scoped
// `UPDATE OF <every column except content_changed_at>`, which it must be so the
// content_changed_at stamp cannot clobber an explicit last_modified write (see
// lastModifiedUpdateOfColumns). This statement names only the watermark, so it
// no longer matches.
func (s *Store) backfillContentChangedAt(ctx context.Context) error {
	// The batch is chosen by reading ids first, then stamping exactly the range
	// they span. Selecting the ids is what makes the walk a keyset walk; the
	// UPDATE can then use a plain BETWEEN because the selected ids are, by
	// construction, every unstamped row in [first,last] -- they are a
	// contiguous run of the unstamped set in id order -- so a bounded range
	// beats an N-element IN list and matches nothing extra.
	//
	// The first batch has no lower bound at all rather than starting from some
	// smallest-imaginable id: an id of 0, or a negative one, is legal, and
	// there is no sentinel below math.MinInt64 to start a `>` comparison from.
	firstBatchSQL := s.dialect.Rebind(
		`SELECT id FROM messages WHERE content_changed_at IS NULL ORDER BY id LIMIT ?`)
	nextBatchSQL := s.dialect.Rebind(
		`SELECT id FROM messages WHERE content_changed_at IS NULL AND id > ? ORDER BY id LIMIT ?`)

	// The outer COALESCE is load-bearing, not belt-and-braces. strftime
	// returns NULL -- not an error -- for any input its parser rejects: a unix
	// epoch integer, an empty string, free text. last_modified is an untyped
	// SQLite DATETIME column, so such a value is storable, and the resulting
	// NULL watermark is terminal: the feed's range predicate excludes NULL and
	// the caller's ledger gate means this scan never runs again. Falling back
	// to "now" keeps the row in the feed at the cost of one over-fresh
	// watermark.
	stampSQL := `UPDATE messages
	             SET content_changed_at = COALESCE(
	                     strftime('%Y-%m-%d %H:%M:%f', last_modified),
	                     strftime('%Y-%m-%d %H:%M:%f', 'now'))
	             WHERE content_changed_at IS NULL AND id >= ? AND id <= ?`
	if s.IsPostgreSQL() {
		stampSQL = `UPDATE messages
		            SET content_changed_at = COALESCE(last_modified, clock_timestamp())
		            WHERE content_changed_at IS NULL AND id >= ? AND id <= ?`
	}
	stampSQL = s.dialect.Rebind(stampSQL)

	batchSize := s.contentChangedBackfillBatch()
	started := time.Now()
	lastLog := started
	var stamped int64
	var cursor int64
	for batch := 0; ; batch++ {
		// Selecting the batch inside the batch's own transaction, not before
		// it, so it runs under the same maintenance hatch as the stamp. The
		// select is not always cheap: a RESUMED run starts its walk at the
		// bottom of the table again -- there is nowhere durable to have kept
		// the cursor -- so its first statement reads past every row the
		// previous run already stamped, which on a large archive can exceed
		// PostgreSQL's pool-wide 30s statement_timeout and cancel the upgrade
		// (SQLSTATE 57014). There is no index to lean on either: the one on
		// content_changed_at is built later in InitSchema, after this walk.
		var firstID, lastID, count, affected int64
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			var err error
			firstID, lastID, count, err = nextContentChangedBackfillBatch(
				ctx, tx, firstBatchSQL, nextBatchSQL, batch == 0, cursor, batchSize)
			if err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
			if s.contentChangedBackfillBatchHook != nil {
				// Before the stamp, so a test that aborts here aborts a batch
				// that has written nothing -- the transaction rolls back and
				// the committed batches before it are what an interrupted
				// upgrade leaves behind.
				if err := s.contentChangedBackfillBatchHook(firstID, lastID); err != nil {
					return err
				}
			}
			result, err := tx.ExecContext(ctx, stampSQL, firstID, lastID)
			if err != nil {
				return err
			}
			affected, err = result.RowsAffected()
			return err
		}); err != nil {
			return fmt.Errorf("batch above id %d: %w", cursor, err)
		}
		if count == 0 {
			break
		}
		stamped += affected
		cursor = lastID

		// Progress on the terms an operator watching a stalled startup needs:
		// how much has been stamped, and where the walk has reached. Time-
		// throttled rather than per-batch so a small archive logs nothing.
		if time.Since(lastLog) >= 30*time.Second {
			slog.Info("backfilling content_changed_at",
				slog.Int64("stamped", stamped),
				slog.Int64("stamped_to_id", lastID),
				slog.Duration("elapsed", time.Since(started)))
			lastLog = time.Now()
		}

		// A short batch is the last one: the SELECT found fewer unstamped rows
		// above the cursor than it asked for, so there are none beyond this
		// batch. Stopping here rather than on an empty batch saves the archive
		// one query per upgrade; rows inserted after this point are stamped by
		// the INSERT trigger, not by this walk.
		if count < batchSize {
			break
		}
	}
	if stamped > 0 {
		slog.Info("backfilled content_changed_at",
			slog.Int64("stamped", stamped),
			slog.Duration("elapsed", time.Since(started)))
	}
	return nil
}

// nextContentChangedBackfillBatch reads the next batch of ids needing the
// content_changed_at stamp: up to limit rows with a NULL watermark, in id
// order, above afterID (or from the start of the table when first is set).
// It returns the batch's first and last id and how many rows it spans; a count
// of zero means there is no work left above the cursor.
func nextContentChangedBackfillBatch(
	ctx context.Context,
	tx *loggedTx,
	firstBatchSQL, nextBatchSQL string,
	first bool,
	afterID, limit int64,
) (firstID, lastID, count int64, err error) {
	var rows *sqltrace.Rows
	if first {
		rows, err = tx.QueryContext(ctx, firstBatchSQL, limit)
	} else {
		rows, err = tx.QueryContext(ctx, nextBatchSQL, afterID, limit)
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("select rows needing content_changed_at above id %d: %w", afterID, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, 0, 0, fmt.Errorf("scan message id needing content_changed_at: %w", err)
		}
		if count == 0 {
			firstID = id
		}
		lastID = id
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, fmt.Errorf("read rows needing content_changed_at above id %d: %w", afterID, err)
	}
	return firstID, lastID, count, nil
}

// dedupeAttachmentsBeforeUniqueIndex removes duplicate
// (message_id, content_hash) rows from attachments so the partial
// unique index idx_attachments_msg_content_hash can be created. Pre-fix
// UpsertAttachment used a SELECT-then-INSERT pattern that could create
// duplicates under concurrency; this cleans them up once. Idempotent.
func (s *Store) dedupeAttachmentsBeforeUniqueIndex(ctx context.Context, tx *loggedTx) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM attachments
		WHERE content_hash IS NOT NULL AND content_hash != ''
		  AND id NOT IN (
			SELECT MIN(id) FROM attachments
			WHERE content_hash IS NOT NULL AND content_hash != ''
			GROUP BY message_id, content_hash
		  )
	`)
	return err
}

func (s *Store) ensureAttachmentOccurrenceUniqueIndexes(ctx context.Context) error {
	return s.runOnceMigration(
		ctx,
		migrationAttachmentOccurrenceUnique,
		1, false,
		func(ctx context.Context) error {
			return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
				if _, err := tx.ExecContext(ctx,
					`DROP INDEX IF EXISTS idx_attachments_msg_content_hash`); err != nil {
					return fmt.Errorf("drop legacy attachment hash identity index: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					CREATE UNIQUE INDEX IF NOT EXISTS idx_attachments_msg_source_part
					    ON attachments(message_id, source_part_key)
					    WHERE source_part_key IS NOT NULL
				`); err != nil {
					return fmt.Errorf("create attachment source-part identity index: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					CREATE UNIQUE INDEX IF NOT EXISTS idx_attachments_msg_content_hash
					    ON attachments(message_id, content_hash)
					    WHERE source_part_key IS NULL
					      AND content_hash IS NOT NULL
					      AND content_hash != ''
				`); err != nil {
					return fmt.Errorf("create legacy attachment hash identity index: %w", err)
				}
				return nil
			})
		},
	)
}

// NeedsFTSBackfill reports whether the FTS index needs to be populated.
//
// This runs an anti-join that scans every message when the index is already
// complete (the healthy steady state), so it is expensive on a large archive.
// Callers on hot request paths must not invoke it per request — see the
// server-level memoization in handleCLISearch.
func (s *Store) NeedsFTSBackfill() bool {
	if !s.FTS5Available() {
		return false
	}
	return s.dialect.FTSNeedsBackfill(s.db.DB)
}
func (s *Store) NeedsFTSBackfillContext(ctx context.Context) (bool, error) {
	if !s.FTS5Available() {
		return false, nil
	}
	return s.dialect.FTSNeedsBackfillContext(ctx, s.db.DB)
}

// NeedsFTSBackfillQuick is the cheap, hot-path-safe form of NeedsFTSBackfill:
// true means a backfill is certainly needed; false may miss interior index
// holes (SQLite) that only the full probe finds.
func (s *Store) NeedsFTSBackfillQuick() bool {
	return s.NeedsFTSBackfillQuickContext(context.Background())
}

// NeedsFTSBackfillQuickContext is the request-aware form of
// NeedsFTSBackfillQuick.
func (s *Store) NeedsFTSBackfillQuickContext(ctx context.Context) bool {
	if !s.FTS5Available() {
		return false
	}
	return s.dialect.FTSNeedsBackfillQuick(ctx, s.db.DB)
}

// Stats holds database statistics.
//
// MessageCount counts messages not deleted from the archive or source
// (deleted_at IS NULL AND deleted_from_source_at IS NULL).
// SourceDeletedCount is the count of archived messages that were deleted from
// the source account but are retained in the archive (deleted_at IS NULL AND
// deleted_from_source_at IS NOT NULL). The archive is the system of record,
// so the canonical total is MessageCount + SourceDeletedCount; callers that
// display a total must label the two populations rather than pick one
// silently. Dedup-hidden rows (deleted_at IS NOT NULL) are excluded from
// both counts.
type Stats struct {
	MessageCount       int64
	SourceDeletedCount int64
	ThreadCount        int64
	AttachmentCount    int64
	LabelCount         int64
	SourceCount        int64
	DatabaseSize       int64
}

// GetStats returns statistics about the database.
// Delegates to GetStatsForScope with no scope filter (global counts).
func (s *Store) GetStats() (*Stats, error) {
	return s.GetStatsForScope(nil)
}

// GetStatsContext is the context-aware form of GetStats. Request paths pass
// the request context so the count queries carry the request_id for SQL
// logging and are cancelled with the request.
func (s *Store) GetStatsContext(ctx context.Context) (*Stats, error) {
	return s.GetStatsForScopeContext(ctx, nil)
}

// GetStatsForScope returns statistics scoped to the given source IDs.
// A nil slice returns global counts; an empty non-nil slice matches no source.
// All message-derived counts (threads, attachments, labels) exclude
// dedup-hidden and source-deleted messages via LiveMessagesWhere.
// DatabaseSize is global and omitted within a read snapshot.
func (s *Store) GetStatsForScope(sourceIDs []int64) (*Stats, error) {
	return s.GetStatsForScopeContext(context.Background(), sourceIDs)
}

// GetStatsForScopeContext is the context-aware form of GetStatsForScope.
func (s *Store) GetStatsForScopeContext(ctx context.Context, sourceIDs []int64) (*Stats, error) {
	stats := &Stats{}
	if sourceIDs != nil && len(sourceIDs) == 0 {
		return stats, nil
	}

	labelCount := "COUNT(DISTINCT " + s.dialect.UnicodeLowerExpression("l.name") + ")"
	var queries []struct {
		query string
		args  []any
		dest  *int64
	}

	if sourceIDs == nil {
		// Unscoped: global catalog counts, matching pre-slice-3 semantics.
		// All message-linked counts apply LiveMessagesWhere so dedup-hidden
		// and source-deleted rows aren't reported as live rows.
		queries = []struct {
			query string
			args  []any
			dest  *int64
		}{
			{
				"SELECT COUNT(*) FROM messages WHERE " + LiveMessagesWhere("", true),
				nil,
				&stats.MessageCount,
			},
			{
				"SELECT COUNT(*) FROM messages WHERE " + SourceDeletedMessagesWhere(""),
				nil,
				&stats.SourceDeletedCount,
			},
			{
				"SELECT COUNT(*) FROM conversations WHERE EXISTS (" +
					"SELECT 1 FROM messages m WHERE m.conversation_id = conversations.id AND " + LiveMessagesWhere("m", true) +
					")",
				nil,
				&stats.ThreadCount,
			},
			{
				"SELECT COUNT(*) FROM attachments a WHERE EXISTS (" +
					"SELECT 1 FROM messages m WHERE m.id = a.message_id AND " + LiveMessagesWhere("m", true) +
					")",
				nil,
				&stats.AttachmentCount,
			},
			{
				"SELECT " + labelCount + " FROM labels l WHERE EXISTS (" +
					"SELECT 1 FROM message_labels ml JOIN messages m ON m.id = ml.message_id WHERE ml.label_id = l.id AND " + LiveMessagesWhere("m", true) +
					")",
				nil,
				&stats.LabelCount,
			},
			{
				"SELECT COUNT(*) FROM sources",
				nil,
				&stats.SourceCount,
			},
		}
	} else {
		// Build the IN (?, ?, ...) placeholder list. TrimSuffix is panic-safe
		// for any len(sourceIDs); the early return already handles empty
		// slices, but this avoids a negative slice index if that guard is
		// ever refactored.
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(sourceIDs)), ",")

		inClause := "source_id IN (" + placeholders + ")"
		args := make([]any, len(sourceIDs))
		for i, id := range sourceIDs {
			args[i] = id
		}
		cloneArgs := func() []any {
			out := make([]any, len(args))
			copy(out, args)
			return out
		}

		plainScope, plainArgs := s.incomingScopeClause(ctx, "messages.id", "messages.source_id")
		messageScope, messageArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
		withScope := func(scopeArgs []any) []any { return append(cloneArgs(), scopeArgs...) }

		queries = []struct {
			query string
			args  []any
			dest  *int64
		}{
			{
				"SELECT COUNT(*) FROM messages WHERE " + LiveMessagesWhere("", true) + " AND " + inClause + plainScope,
				withScope(plainArgs),
				&stats.MessageCount,
			},
			{
				"SELECT COUNT(*) FROM messages WHERE " + SourceDeletedMessagesWhere("") + " AND " + inClause + plainScope,
				withScope(plainArgs),
				&stats.SourceDeletedCount,
			},
			{
				"SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE " + LiveMessagesWhere("", true) + " AND " + inClause + plainScope,
				withScope(plainArgs),
				&stats.ThreadCount,
			},
			{
				"SELECT COUNT(*) FROM attachments a WHERE EXISTS (" +
					"SELECT 1 FROM messages m WHERE m.id = a.message_id AND " + LiveMessagesWhere("m", true) +
					" AND m." + inClause + messageScope + ")",
				withScope(messageArgs),
				&stats.AttachmentCount,
			},
			{
				"SELECT " + labelCount + " FROM message_labels ml " +
					"JOIN labels l ON l.id = ml.label_id " +
					"JOIN messages m ON m.id = ml.message_id WHERE " + LiveMessagesWhere("m", true) +
					" AND m." + inClause + messageScope,
				withScope(messageArgs),
				&stats.LabelCount,
			},
		}
		// SourceCount reflects the scope: how many distinct accounts are
		// represented. Dedupe defensively in case a caller passes a
		// slice with repeats.
		seen := make(map[int64]struct{}, len(sourceIDs))
		for _, id := range sourceIDs {
			seen[id] = struct{}{}
		}
		stats.SourceCount = int64(len(seen))
	}

	reads := make([]func(context.Context) error, len(queries))
	for i, q := range queries {
		reads[i] = func(ctx context.Context) error {
			var row *sql.Row
			if len(q.args) > 0 {
				row = s.db.QueryRowContext(ctx, q.query, q.args...)
			} else {
				row = s.db.QueryRowContext(ctx, q.query)
			}
			if err := row.Scan(q.dest); err != nil && !s.dialect.IsNoSuchTableError(err) {
				return fmt.Errorf("get stats %q: %w", q.query, err)
			}
			return nil
		}
	}
	if err := RunIndependentReads(ctx, s.db.DB, reads...); err != nil {
		return nil, err
	}

	// Scoped snapshots omit global size without acquiring a second connection.
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); !ok || snapshot.db != s.db.DB {
		if size, err := s.dialect.DatabaseSize(ctx, s.db.DB, s.dbPath); err == nil {
			stats.DatabaseSize = size
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}

	return stats, nil
}
