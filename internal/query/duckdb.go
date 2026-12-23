package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

// duckDBQueryConcurrency caps how many heavy analytic queries execute
// concurrently against the DuckDB engine. A single DuckDB query already
// parallelizes across every core (SET threads = GOMAXPROCS), so a handful of
// concurrent heavy queries starve the box — the F2 runaway-query incident
// pegged the daemon at ~1600% CPU. Waiters block on a context-aware weighted
// semaphore, so a cancelled or timed-out request releases its place in line
// instead of piling up.
const duckDBQueryConcurrency = 1

func duckDBDateParam(value time.Time) string {
	return queryTimeUTC(value).Format(queryTimestampLayout)
}

// DuckDBEngine implements Engine using DuckDB for fast Parquet queries.
// It uses a hybrid approach:
//   - DuckDB with Parquet for fast aggregate queries
//   - DuckDB's sqlite_scan for list queries (ListMessages, ListAccounts) — non-Windows only
//   - Direct SQLite for FTS search and message body retrieval (sqlite_scan can't use FTS5)
//
// On Windows, the sqlite_scanner extension is not available (DuckDB's extension
// repository does not publish MinGW builds). All SQLite queries route through
// sqliteEngine instead.
//
// Deletion handling: The Python ETL excludes deleted messages (deleted_from_source_at IS NOT NULL)
// when building Parquet files. However, messages deleted AFTER the Parquet build will still
// appear in aggregates until the next `build-parquet --full-rebuild`. For the full deletion
// index solution, see beads issue msgvault-ozj.
type DuckDBEngine struct {
	db               *sql.DB
	analyticsDir     string
	sqlitePath       string        // Path to SQLite database for sqlite_scan queries
	sqliteDB         *sql.DB       // Direct SQLite connection for FTS and body retrieval
	sqliteEngine     *SQLiteEngine // Reusable engine for FTS cache, created once if sqliteDB is set
	hasSQLiteScanner bool          // true if DuckDB's sqlite extension is loaded
	tempDirectory    string
	ownTempDirectory bool
	tempTableSeq     atomic.Uint64 // Unique suffix for temp tables to avoid concurrent collisions

	liveSQLWhenCacheUnavailable bool

	policyStore                *store.Store
	conversationPolicyRevision func(context.Context) (int64, error)
	cacheReadLock              func(context.Context, string) (func(), error) // test seam for lock-order coverage

	// querySem bounds concurrent heavy query execution (see
	// duckDBQueryConcurrency). Acquired at the top of each expensive public
	// method via acquireQuerySlot; cheap PK/detail lookups are not gated so
	// they are never starved behind a slow aggregate.
	querySem *semaphore.Weighted
	// Archive-only engines execute raw SQL without analytics contact lookups.
	archiveOnly bool

	// optionalCols tracks which columns exist in each Parquet table's schema.
	// Used to gracefully handle stale cache files that lack newer columns
	// (e.g. phone_number, attachment_count, sender_id, message_type added in PR #160).
	// Map: table_name -> column_name -> exists_in_parquet
	//
	// Guarded by optColsMu because a long-running server (e.g. mcp-http) may
	// have the analytics cache rebuilt underneath it by build-cache/sync. When
	// that happens the column set can change, so optionalCols is re-probed on
	// demand (see ensureFreshOptionalCols) rather than only at construction.
	cacheRefreshMu   sync.Mutex // Serializes refreshes without blocking optional-column readers.
	optColsMu        sync.RWMutex
	optionalCols     map[string]map[string]bool
	cacheFP          string // fingerprint of the Parquet cache at last probe
	unsentRefreshErr error  // contact reads fail until the exclusion set can reload

	// Memoized readiness validation for the per-query path (see
	// validateCommittedCache): the raw commit-marker bytes and the shard stat
	// signature observed at the last successful full readiness inspection.
	// While both are unchanged, queries skip the full fingerprint walk that
	// InspectCacheReadiness performs.
	cacheValidMu     sync.RWMutex
	validatedMarker  []byte
	validatedStatSig string

	// Search result cache: keeps the materialized temp table alive across
	// pagination calls for the same search query, avoiding repeated Parquet scans.
	searchCacheMu    sync.Mutex  // protects cache fields from concurrent goroutines
	searchCacheKey   string      // deterministic key from conditions+args
	searchCacheTable string      // temp table name (e.g. "_search_matches_42")
	searchCacheCount int64       // cached COUNT(*) from materialization
	searchCacheStats *TotalStats // cached stats from Phase 4

	// exploreFastPathDisabled forces Explore and SearchFiles onto the
	// single-pass legacy listing queries. Test hook only: the fast-path
	// equivalence tests compare both shapes on the same engine.
	exploreFastPathDisabled bool
	// disableLegacyAnalyticalViews proves the unfiltered identity-index
	// read paths serve entirely from the relationship rollup datasets.
	// Production leaves this false: filtered identity searches route
	// through the explore logical-entry machinery, which — like
	// timelines, Explore, and files — reads the analytical views.
	disableLegacyAnalyticalViews bool
	// sourceRollupFastPathDisabled is a test-only equivalence hook.
	sourceRollupFastPathDisabled bool
	// identityCandidateFastPathDisabled is a test-only equivalence hook.
	identityCandidateFastPathDisabled bool
	// maxExploreCandidateMessageIDs overrides MaxExploreCandidateMessageIDs in tests when > 0.
	maxExploreCandidateMessageIDs int
}

// DuckDBOptions configures optional DuckDB engine behavior.
type DuckDBOptions struct {
	// LiveSQLWhenCacheUnavailable serves message analytics from live SQL when
	// the cache is unusable and a SQLite engine is available.
	LiveSQLWhenCacheUnavailable bool
	// PolicyStore supplies the shared SQLite policy fence for live archive reads.
	PolicyStore *store.Store
	// ConversationPolicyRevision reads live authority on every analytical query.
	ConversationPolicyRevision func(context.Context) (int64, error)
	// DisableSQLiteScanner prevents loading the sqlite_scanner extension even
	// on platforms where it would normally be available. This forces all SQLite
	// queries to route through sqliteEngine, matching the Windows code path.
	// Useful for testing the non-scanner code path on Linux/macOS.
	DisableSQLiteScanner bool
	// TempDirectory is the absolute path DuckDB may use for bounded spill.
	// When empty, the engine creates and owns a process-temp directory.
	TempDirectory string
	// OwnTempDirectory removes TempDirectory after DuckDB closes.
	OwnTempDirectory bool
	// MemoryLimit, Threads and MaxTempDirectorySize override the interactive
	// DuckDB policy. Empty and zero values keep its defaults. The memory
	// default scales with available memory; the temp limit is sized for a
	// laptop, and a large archive must raise it or heavy queries fail with a
	// DuckDB out-of-memory error once they spill past the cap.
	MemoryLimit          string
	Threads              int
	MaxTempDirectorySize string
	// DisableLegacyAnalyticalViews skips registration of the Parquet-backed
	// SQL views. It is a test-only isolation option proving the unfiltered
	// people/domain/relationship read paths need only the relationship
	// rollup datasets; filtered predicates route through the explore
	// logical-entry machinery and require the views.
	DisableLegacyAnalyticalViews bool
}

// NewArchiveDuckDBEngine creates a separate SQL engine restricted to the
// analytics directory. It never attaches SQLite or loads its scanner. Views,
// resource limits, and publication locking work as on the owner query engine.
func NewArchiveDuckDBEngine(ctx context.Context, analyticsDir string, opts ...DuckDBOptions) (*DuckDBEngine, error) {
	if analyticsDir == "" {
		return nil, errors.New("archive SQL requires an analytics directory")
	}
	analyticsDir, err := filepath.Abs(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("resolve analytics directory: %w", err)
	}
	engine, err := newDuckDBEngine(ctx, analyticsDir, "", nil, true, opts...)
	if err != nil {
		return nil, err
	}
	// The constructor registered trusted Parquet views. Lock this independent
	// instance before any caller SQL runs; the owner engine stays unrestricted.
	escapedDir := strings.ReplaceAll(filepath.ToSlash(analyticsDir), "'", "''")
	_, err = engine.db.ExecContext(ctx, "SET allowed_directories = ['"+escapedDir+"']; "+
		"SET autoinstall_known_extensions = false; "+
		"SET autoload_known_extensions = false; "+
		"SET allow_community_extensions = false; "+
		"SET enable_external_access = false; "+
		"SET lock_configuration = true")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("restrict archive SQL access: %w", err), engine.Close())
	}
	return engine, nil
}

// NewDuckDBEngine creates a new DuckDB-backed query engine.
// analyticsDir should point to ~/.msgvault/analytics/
// sqlitePath should point to ~/.msgvault/msgvault.db
// sqliteDB is a direct SQLite connection for FTS search and body retrieval
//
// The engine uses a hybrid approach:
//   - DuckDB's sqlite_scan for list queries (ListMessages, ListAccounts, etc.)
//   - Direct SQLite (sqliteDB) for FTS search and message body retrieval
//
// If sqlitePath is empty, only aggregate queries and GetTotalStats will work.
// If sqliteDB is nil, Search will fall back to LIKE queries and body extraction
// from raw MIME may be slower.
func NewDuckDBEngine(ctx context.Context, analyticsDir string, sqlitePath string, sqliteDB *sql.DB, opts ...DuckDBOptions) (*DuckDBEngine, error) {
	return newDuckDBEngine(ctx, analyticsDir, sqlitePath, sqliteDB, false, opts...)
}

func newDuckDBEngine(ctx context.Context, analyticsDir string, sqlitePath string, sqliteDB *sql.DB, archiveOnly bool, opts ...DuckDBOptions) (*DuckDBEngine, error) {
	var opt DuckDBOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.PolicyStore != nil {
		if opt.PolicyStore.IsPostgreSQL() {
			return nil, errors.New("DuckDB policy authority requires a SQLite archive")
		}
		if opt.ConversationPolicyRevision == nil {
			opt.ConversationPolicyRevision = opt.PolicyStore.ConversationPolicyRevision
		}
	}
	if opt.ConversationPolicyRevision != nil && opt.PolicyStore == nil {
		return nil, errors.New("live DuckDB policy authority requires a policy fence")
	}
	tempDirectory := opt.TempDirectory
	ownTempDirectory := opt.OwnTempDirectory
	if tempDirectory == "" {
		createdTempDirectory, createErr := os.MkdirTemp("", "msgvault-duckdb-query-")
		if createErr != nil {
			return nil, fmt.Errorf("create duckdb temp directory: %w", createErr)
		}
		tempDirectory = createdTempDirectory
		ownTempDirectory = true
	}

	db, err := duckdbutil.Open(ctx, duckdbutil.InteractivePolicyWithOverrides(
		tempDirectory,
		duckdbutil.InteractiveOverrides{
			MemoryLimit:          opt.MemoryLimit,
			Threads:              opt.Threads,
			MaxTempDirectorySize: opt.MaxTempDirectorySize,
		},
	))
	if err != nil {
		if ownTempDirectory {
			_ = os.RemoveAll(tempDirectory)
		}
		return nil, err
	}

	// Install and load SQLite extension if we have a SQLite path.
	// On Windows, the sqlite_scanner extension is not available for MinGW
	// builds — all detail queries route through sqliteEngine instead.
	// DisableSQLiteScanner forces the same fallback on any platform (for testing).
	// CPUs that cannot run the downloaded extension use the fallback too.
	// On other platforms, try to load but fall back gracefully (e.g. no internet).
	var hasSQLiteScanner bool
	if sqlitePath != "" && runtime.GOOS != "windows" && !opt.DisableSQLiteScanner &&
		duckdbutil.DownloadedExtensionsSupported() {
		if _, err := db.ExecContext(ctx, "INSTALL sqlite; LOAD sqlite;"); err != nil {
			log.Printf("[warn] sqlite_scanner extension unavailable, falling back to direct SQLite: %v", err)
		} else {
			// Attach SQLite database as read-only
			escapedPath := strings.ReplaceAll(sqlitePath, "'", "''")
			attachSQL := fmt.Sprintf("ATTACH '%s' AS sqlite_db (TYPE sqlite, READ_ONLY)", escapedPath)
			if _, err := db.ExecContext(ctx, attachSQL); err != nil {
				log.Printf("[warn] failed to attach SQLite via sqlite_scanner, falling back to direct SQLite: %v", err)
			} else {
				hasSQLiteScanner = true
			}
		}
	}

	// Create reusable SQLiteEngine if we have a direct connection
	// This preserves FTS cache across calls
	var sqliteEngine *SQLiteEngine
	if sqliteDB != nil {
		sqliteEngine = NewSQLiteEngine(sqliteDB)
		if opt.PolicyStore != nil {
			sqliteEngine.SetFTSSearchReady(opt.PolicyStore.FTSSearchReady)
		}
	}

	engine := &DuckDBEngine{
		policyStore:                  opt.PolicyStore,
		conversationPolicyRevision:   opt.ConversationPolicyRevision,
		db:                           db,
		analyticsDir:                 analyticsDir,
		sqlitePath:                   sqlitePath,
		sqliteDB:                     sqliteDB,
		sqliteEngine:                 sqliteEngine,
		liveSQLWhenCacheUnavailable:  opt.LiveSQLWhenCacheUnavailable,
		hasSQLiteScanner:             hasSQLiteScanner,
		tempDirectory:                tempDirectory,
		ownTempDirectory:             ownTempDirectory,
		querySem:                     semaphore.NewWeighted(duckDBQueryConcurrency),
		archiveOnly:                  archiveOnly,
		disableLegacyAnalyticalViews: opt.DisableLegacyAnalyticalViews,
	}
	var releaseInitialCacheRead func()
	if analyticsDir != "" {
		releaseInitialCacheRead, err = engine.acquirePolicyCacheRead(ctx)
		if err != nil {
			_ = engine.Close()
			return nil, err
		}
		defer releaseInitialCacheRead()
		// First full readiness inspection; seeds the memo so subsequent
		// queries validate against the marker + stat signature instead of
		// re-walking every shard (see validateCommittedCache).
		if err := engine.validateCommittedCache(engine.cacheFingerprint()); err != nil {
			_ = engine.Close()
			return nil, err
		}
	}

	if err := engine.validateLiveConversationPolicy(ctx); err != nil {
		return nil, errors.Join(err, engine.Close())
	}

	// Probe Parquet schemas for optional columns added in PR #160 (WhatsApp import).
	// Old cache files may lack these columns; we'll supply defaults in parquetCTEs().
	engine.optionalCols, engine.cacheFP, err = stableOptionalColumns(ctx, engine.cacheFingerprint, func() (map[string]map[string]bool, error) {
		return probeAllOptionalColumns(ctx, db, analyticsDir)
	})
	if err != nil {
		return nil, errors.Join(err, engine.Close())
	}
	var missing []string
	for _, col := range []struct{ table, col string }{
		{datasetParticipants, "phone_number"},
		{datasetMessages, "attachment_count"},
		{datasetMessages, "sender_id"},
		{datasetMessages, "owner_participant_id"},
		{datasetMessages, messageTypeDimension},
		{datasetMessages, "list_id"},
		{datasetMessages, "account_address"},
		{datasetMessages, "account_path"},
		{datasetConversations, "title"},
		{datasetConversations, "conversation_type"},
		{"sources", "source_type"},
	} {
		if !engine.optionalCols[col.table][col.col] {
			missing = append(missing, col.table+"."+col.col)
		}
	}
	if len(missing) > 0 {
		log.Printf("[warn] Parquet cache missing columns %v — run 'msgvault build-cache --full-rebuild' to update", missing)
	}
	if !engine.archiveOnly {
		if err := refreshRelationshipQuerySets(ctx, db, analyticsDir); err != nil {
			return nil, errors.Join(err, engine.Close())
		}
	}
	// Register SQL views over Parquet files for raw SQL access.
	// Pass the already-probed optionalCols to avoid a redundant schema probe.
	if !engine.disableLegacyAnalyticalViews {
		if err := RegisterViewsWithColumns(ctx, db, analyticsDir, engine.optionalCols); err != nil {
			if ctx.Err() != nil {
				return nil, errors.Join(ctx.Err(), engine.Close())
			}
			log.Printf("[warn] failed to register SQL views: %v", err)
			// Non-fatal: existing CTE-based queries still work.
		}
	} else if err := createRelationshipActivityView(ctx, db, analyticsDir); err != nil {
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), engine.Close())
		}
		log.Printf("[warn] failed to register relationship activity view: %v", err)
	}

	return engine, nil
}

// Close releases DuckDB resources, including any cached search temp table.
func (e *DuckDBEngine) Close() error {
	e.searchCacheMu.Lock()
	e.dropSearchCache()
	e.searchCacheMu.Unlock()
	closeErr := e.db.Close()
	var cleanupErr error
	if e.ownTempDirectory && e.tempDirectory != "" {
		cleanupErr = os.RemoveAll(e.tempDirectory)
	}
	return errors.Join(closeErr, cleanupErr)
}

// QuerySQL executes an arbitrary SQL query against the DuckDB engine
// and returns the results in a columnar format. Views registered by
// RegisterViews (base + convenience) are available.
func (e *DuckDBEngine) QuerySQL(
	ctx context.Context, sqlStr string,
) (*QueryResult, error) {
	if err := EnsureReadOnly(sqlStr); err != nil {
		return nil, err
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var cache *CacheFreshness
	if e.analyticsDir != "" {
		state, err := ReadCacheSyncState(e.analyticsDir)
		if err != nil {
			return nil, fmt.Errorf("read analytics publication for query: %w", err)
		}
		cache = &CacheFreshness{
			Generation:  state.DatasetFingerprint,
			PublishedAt: state.PublishedAt,
		}
	}

	// codeql[go/sql-injection] -- This is an explicit SQL interface. MCP uses
	// NewArchiveDuckDBEngine's native access restrictions; owner SQL is privileged.
	rows, err := e.db.QueryContext(ctx, sqlStr)
	if err != nil {
		return nil, fmt.Errorf("execute query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("get columns: %w", err)
	}

	result := &QueryResult{Columns: cols, Cache: cache}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		result.Rows = append(result.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rows: %w", err)
	}
	result.RowCount = len(result.Rows)
	return result, nil
}

// acquireQuerySlot blocks until a DuckDB query slot is free or ctx is done,
// bounding concurrent heavy queries (see duckDBQueryConcurrency), then takes
// the shared cache lock for the query's duration and refreshes the registered
// views if the cache was republished (see acquireCacheRead). The
// returned release function frees both and must be deferred by the caller.
// Callers must not nest acquisitions — every gated method is a top-level
// entry point that does not call another gated method, so the slots cannot
// deadlock (the shared cache lock itself nests freely).
func (e *DuckDBEngine) acquireQuerySlot(ctx context.Context) (func(), error) {
	if e.querySem == nil {
		return e.acquireCacheRead(ctx)
	}
	if err := e.querySem.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("acquire query slot: %w", err)
	}
	releaseRead, err := e.acquireCacheRead(ctx)
	if err != nil {
		e.querySem.Release(1)
		return nil, err
	}
	return func() {
		releaseRead()
		e.querySem.Release(1)
	}, nil
}

func (e *DuckDBEngine) useLiveSQL(err error) bool {
	return e.liveSQLWhenCacheUnavailable && e.sqliteEngine != nil && errors.Is(err, ErrCacheUnavailable)
}

// acquireCacheRead holds the policy fence and shared cache lock for one query
// so a concurrent cache publication (which holds it exclusively) cannot
// delete or replace Parquet files mid-read. Shared holders never conflict
// with each other; a reader blocks only during the brief rename+marker
// publication step or maintenance invalidation. Build staging runs under a
// separate builder lock and leaves the committed generation readable.
// Engines opened without an analytics directory have no cache to guard.
//
// After the lock is held, the cache is validated as a committed publication
// (see validateCommittedCache — memoized, so an unchanged cache costs one
// marker read plus one shard stat pass, not a full fingerprint walk), and the
// probed optional-column set and registered SQL views are refreshed if the
// cache was republished since the last query (see ensureFreshOptionalCols).
// Because the lock is held until release, the schema cannot change again for
// the query's duration, so every reader — legacy view-based endpoints
// (Explore and timelines) and direct-Parquet identity endpoints alike — sees
// one coherent committed cache.
func (e *DuckDBEngine) acquireCacheRead(ctx context.Context) (func(), error) {
	if e.analyticsDir == "" {
		return func() {}, nil
	}
	release, err := e.acquirePolicyCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	statSig := e.cacheFingerprint()
	if err := e.validateCommittedCache(statSig); err != nil {
		release()
		return nil, err
	}
	if err := e.validateLiveConversationPolicy(ctx); err != nil {
		release()
		return nil, err
	}
	if err := e.ensureFreshOptionalCols(ctx, statSig); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// acquirePolicyCacheRead keeps policy authority stable before taking the cache
// lock. Transitions never acquire cache locks, and release runs in reverse order.
func (e *DuckDBEngine) acquirePolicyCacheRead(ctx context.Context) (func(), error) {
	releasePolicy := func() {}
	if e.policyStore != nil {
		var err error
		releasePolicy, err = e.policyStore.AcquireSQLiteConversationPolicyFence(ctx, store.ConversationPolicyShared)
		if err != nil {
			return nil, err
		}
	}
	cacheReadLock := e.cacheReadLock
	if cacheReadLock == nil {
		cacheReadLock = AcquireCacheReadLock
	}
	releaseCache, err := cacheReadLock(ctx, e.analyticsDir)
	if err != nil {
		releasePolicy()
		return nil, err
	}
	return func() { releaseCache(); releasePolicy() }, nil
}

// A marker/stat memo hit cannot establish live policy freshness. The caller
// holds both fences while reading authority and while using the cache.
func (e *DuckDBEngine) validateLiveConversationPolicy(ctx context.Context) error {
	if e.conversationPolicyRevision == nil || e.analyticsDir == "" {
		return nil
	}
	live, err := e.conversationPolicyRevision(ctx)
	if err != nil {
		return fmt.Errorf("read live conversation policy: %w", err)
	}
	state, err := ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return err
	}
	if state.ConversationPolicyRevision != live {
		return &CacheUnavailableError{Readiness: CacheDrifted}
	}
	return nil
}

// validateCommittedCache confirms the analytics cache is a fully committed
// publication before a query touches any Parquet path. Callers must hold the
// shared cache lock and pass the stat signature they just computed via
// cacheFingerprint.
//
// The full readiness inspection (InspectCacheReadiness: directory walk,
// per-file stat, sort, and hash against the marker's DatasetFingerprint) runs
// only when the commit marker bytes or the shard stat signature changed since
// the last successful validation. Every publication rewrites the marker, so a
// committed swap always triggers revalidation; out-of-band mutation of any
// shard the stat globs cover (the layouts the cache builder writes) changes
// the stat signature and is likewise caught on the next query. The only
// narrowing versus inspecting on every query: a Parquet file planted at a
// depth the publisher never uses is invisible to the stat globs and is
// detected at the next publication, engine startup, or explicit
// InspectCacheReadiness call instead of the next query.
func (e *DuckDBEngine) validateCommittedCache(statSig string) error {
	marker, markerErr := os.ReadFile(CacheStatePath(e.analyticsDir))
	if markerErr == nil {
		e.cacheValidMu.RLock()
		hit := e.cacheValidationHitLocked(marker, statSig)
		e.cacheValidMu.RUnlock()
		if hit {
			return nil
		}
	}

	e.cacheValidMu.Lock()
	defer e.cacheValidMu.Unlock()
	if markerErr == nil && e.cacheValidationHitLocked(marker, statSig) {
		return nil
	}
	e.validatedMarker = nil
	readiness, err := InspectCacheReadiness(e.analyticsDir)
	if err != nil {
		return err
	}
	if readiness != CacheReady {
		return &CacheUnavailableError{Readiness: readiness}
	}
	if markerErr == nil {
		e.validatedMarker = marker
		e.validatedStatSig = statSig
	}
	return nil
}

// cacheValidationHitLocked reports whether the observed marker bytes and stat
// signature match the last successful validation. Callers hold cacheValidMu.
func (e *DuckDBEngine) cacheValidationHitLocked(marker []byte, statSig string) bool {
	return e.validatedMarker != nil &&
		bytes.Equal(marker, e.validatedMarker) &&
		statSig == e.validatedStatSig
}

// hasSQLite returns true if DuckDB's sqlite_scanner extension is loaded,
// allowing sqlite_db.* queries. On Windows this is always false.
func (e *DuckDBEngine) hasSQLite() bool {
	return e.hasSQLiteScanner
}

// parquetGlob returns the glob pattern for reading message Parquet files.
func (e *DuckDBEngine) parquetGlob() string {
	return filepath.Join(e.analyticsDir, datasetMessages, "**", "*.parquet")
}

// parquetPath returns the path pattern for a specific Parquet table.
func (e *DuckDBEngine) parquetPath(table string) string {
	if table == identityindex.DatasetActivity {
		return filepath.Join(e.analyticsDir, table, "**", "*.parquet")
	}
	return filepath.Join(e.analyticsDir, table, "*.parquet")
}

// filenameCondition matches msg rows with an attachment name ILIKE the bound pattern.
// It reads the cached Parquet because the daemon never attaches sqlite_db.
func (e *DuckDBEngine) filenameCondition() string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM read_parquet('%s') fa WHERE CAST(fa.message_id AS BIGINT) = msg.id AND CAST(fa.filename AS VARCHAR) ILIKE ? ESCAPE '\')`, e.parquetPath("attachments"))
}

// hasCol returns true if the named column exists in the Parquet schema for the given table.
func (e *DuckDBEngine) hasCol(table, col string) bool {
	e.optColsMu.RLock()
	defer e.optColsMu.RUnlock()
	if e.optionalCols == nil {
		return true // no probe data — assume present (backwards compatible)
	}
	tbl, ok := e.optionalCols[table]
	if !ok {
		return true // table not probed — assume present
	}
	return tbl[col]
}

// cacheFingerprint computes a cheap signature of the analytics Parquet cache.
// It combines, per required table, the file count and each file's size and
// modification time. When build-cache or sync rewrites the cache underneath a
// long-running process the fingerprint changes, letting the engine detect that
// its probed column set and materialized search cache are stale. Pure
// filesystem stats — no DuckDB access.
func (e *DuckDBEngine) cacheFingerprint() string {
	var b strings.Builder
	for _, g := range e.cacheFingerprintGlobs() {
		matches, _ := filepath.Glob(g)
		fmt.Fprintf(&b, "%s#%d|", g, len(matches))
		for _, m := range matches {
			if fi, err := os.Stat(m); err == nil {
				fmt.Fprintf(&b, "%s=%d,%d;", m, fi.Size(), fi.ModTime().UnixNano())
			}
		}
	}
	return b.String()
}

func (e *DuckDBEngine) cacheFingerprintGlobs() []string {
	globs := make([]string, 0, len(RequiredParquetDirs)+len(OptionalParquetDirs)+2)
	for _, dir := range OptionalParquetDirs {
		globs = append(globs, filepath.Join(e.analyticsDir, dir, "*.parquet"))
	}
	for _, dir := range RequiredParquetDirs {
		if dir == datasetMessages {
			globs = append(globs, filepath.Join(e.analyticsDir, dir, "*", "*.parquet"))
			continue
		}
		globs = append(globs, e.parquetPath(dir))
		if dir == identityindex.DatasetActivity {
			// Empty partitioned datasets carry one schema-only root shard.
			// Go's filepath.Glob does not give ** DuckDB's zero-directory
			// semantics, so include that root shape explicitly.
			globs = append(globs, filepath.Join(e.analyticsDir, dir, "*.parquet"))
		}
	}
	return globs
}

func stableOptionalColumns(
	ctx context.Context,
	cacheFingerprint func() string,
	probe func() (map[string]map[string]bool, error),
) (map[string]map[string]bool, string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		before := cacheFingerprint()
		cols, err := probe()
		if err != nil {
			return nil, "", err
		}
		after := cacheFingerprint()
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if before == after {
			return cols, after, nil
		}
		log.Printf("[info] analytics cache changed during Parquet schema probe — retrying")
	}
}

// ensureFreshOptionalCols re-probes the Parquet schema (and re-registers the
// SQL views) when the analytics cache has changed since the last probe. This
// guards long-running engines (e.g. the daemon) against a binder error when
// build-cache republishes the cache with a different column set: without it,
// a stale "column present" verdict puts a now-absent column into a SELECT *
// REPLACE list, which DuckDB rejects with
// "Column ... in REPLACE list not found in FROM clause". Cheap on the common
// no-change path (one string comparison — the caller passes the stat
// signature it already computed for validateCommittedCache).
//
// Runs centrally from acquireCacheRead, so every query path — slot-gated and
// detail lookups alike — refreshes before touching Parquet or the views.
func (e *DuckDBEngine) ensureFreshOptionalCols(ctx context.Context, fp string) error {
	e.optColsMu.RLock()
	unchanged := fp == e.cacheFP
	e.optColsMu.RUnlock()
	if unchanged {
		return ctx.Err()
	}

	e.cacheRefreshMu.Lock()
	defer e.cacheRefreshMu.Unlock()
	e.optColsMu.RLock()
	unchanged = fp == e.cacheFP
	e.optColsMu.RUnlock()
	if unchanged { // another goroutine refreshed while we waited
		return ctx.Err()
	}

	newCols, fp, err := stableOptionalColumns(ctx, e.cacheFingerprint, func() (map[string]map[string]bool, error) {
		return probeAllOptionalColumns(ctx, e.db, e.analyticsDir)
	})
	if err != nil {
		return err
	}
	if !e.archiveOnly {
		err = refreshRelationshipQuerySets(ctx, e.db, e.analyticsDir)
	}
	e.optColsMu.Lock()
	e.unsentRefreshErr = err
	e.optionalCols = newCols
	e.optColsMu.Unlock()
	if err != nil {
		log.Printf("[warn] refresh contact exclusions after analytics cache change: %v", err)
		return ctx.Err()
	}
	if !e.disableLegacyAnalyticalViews {
		if err := RegisterViewsWithColumns(ctx, e.db, e.analyticsDir, newCols); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[warn] re-register views after analytics cache change: %v", err)
		}
	} else if err := createRelationshipActivityView(ctx, e.db, e.analyticsDir); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("[warn] re-register relationship activity view after analytics cache change: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.optColsMu.Lock()
	e.cacheFP = fp
	e.optColsMu.Unlock()
	log.Printf("[info] analytics cache changed — re-probed Parquet optional columns")
	return nil
}

func (e *DuckDBEngine) currentCacheFingerprint() string {
	e.optColsMu.RLock()
	defer e.optColsMu.RUnlock()
	return e.cacheFP
}

// parquetCTEs returns common CTEs for reading all Parquet tables.
// This is used by aggregate queries that need to join across tables.
// parquetCTEs returns the WITH clause body that defines CTEs for all Parquet
// tables. Columns are explicitly cast to their expected types using DuckDB's
// REPLACE syntax, because Parquet schema inference from SQLite can store
// integer/boolean columns as VARCHAR, causing type mismatch errors in JOINs
// and COALESCE expressions.
//
// Optional columns (phone_number, attachment_count, sender_id,
// owner_participant_id, message_type, list_id)
// are handled gracefully: if the Parquet file predates their addition, they
// are synthesised with sensible defaults instead of causing a binder error.
// Every caller holds the shared cache read lock (via acquireQuerySlot or
// acquireCacheRead), whose acquisition already re-probed the schema, so the
// REPLACE list below never references a column the current Parquet lacks.
func (e *DuckDBEngine) parquetCTEs() string {
	return e.parquetCTEsWithCold(false)
}

// Lexical discovery admits only Full, or persisted Full and Cold when requested.
func (e *DuckDBEngine) parquetCTEsWithCold(includeCold bool) string {
	if includeCold {
		return e.parquetCTEsWithTierFilter("conversation_tier IN ('full','cold')")
	}
	return e.parquetCTEsWithTierFilter("conversation_tier='full'")
}

// Explicit archival details/IDs retain every physical row, including excluded tiers.
func (e *DuckDBEngine) archivalParquetCTEs() string {
	return e.parquetCTEsWithTierFilter("")
}

func (e *DuckDBEngine) parquetCTEsWithTierFilter(tierFilter string) string {
	// --- messages CTE ---
	msgReplace := []string{
		"CAST(id AS BIGINT) AS id",
		"CAST(source_id AS BIGINT) AS source_id",
		"CAST(source_message_id AS VARCHAR) AS source_message_id",
		"CAST(conversation_id AS BIGINT) AS conversation_id",
		"CAST(subject AS VARCHAR) AS subject",
		"CAST(snippet AS VARCHAR) AS snippet",
		"CAST(size_estimate AS BIGINT) AS size_estimate",
		"COALESCE(TRY_CAST(has_attachments AS BOOLEAN), false) AS has_attachments",
		"CAST(archive_only AS BOOLEAN) AS archive_only",
	}
	var msgExtra []string
	if e.hasCol(datasetMessages, "attachment_count") {
		msgReplace = append(msgReplace, "COALESCE(TRY_CAST(attachment_count AS INTEGER), 0) AS attachment_count")
	} else {
		msgExtra = append(msgExtra, "0 AS attachment_count")
	}
	if e.hasCol(datasetMessages, "sender_id") {
		msgReplace = append(msgReplace, "TRY_CAST(sender_id AS BIGINT) AS sender_id")
	} else {
		msgExtra = append(msgExtra, "NULL::BIGINT AS sender_id")
	}
	if e.hasCol(datasetMessages, "owner_participant_id") {
		msgReplace = append(msgReplace, "TRY_CAST(owner_participant_id AS BIGINT) AS owner_participant_id")
	} else {
		msgExtra = append(msgExtra, "NULL::BIGINT AS owner_participant_id")
	}
	if e.hasCol(datasetMessages, messageTypeDimension) {
		msgReplace = append(msgReplace, "COALESCE(CAST(message_type AS VARCHAR), '') AS message_type")
	} else {
		msgExtra = append(msgExtra, "'' AS message_type")
	}
	if e.hasCol(datasetMessages, "list_id") {
		msgReplace = append(msgReplace, "CAST(list_id AS VARCHAR) AS list_id")
	} else {
		msgExtra = append(msgExtra, "NULL::VARCHAR AS list_id")
	}
	for _, col := range []string{"account_address", "account_path"} {
		if e.hasCol(datasetMessages, col) {
			msgReplace = append(msgReplace, "CAST("+col+" AS VARCHAR) AS "+col)
		} else {
			msgExtra = append(msgExtra, "NULL::VARCHAR AS "+col)
		}
	}
	if e.hasCol(datasetMessages, "deleted_at") {
		msgReplace = append(msgReplace, "TRY_CAST(deleted_at AS TIMESTAMP) AS deleted_at")
	} else {
		msgExtra = append(msgExtra, "NULL::TIMESTAMP AS deleted_at")
	}
	for _, col := range []string{"is_from_me", "hidden_text_present"} {
		if e.hasCol(datasetMessages, col) {
			msgReplace = append(msgReplace, "COALESCE(TRY_CAST("+col+" AS BOOLEAN), false) AS "+col)
		} else {
			msgExtra = append(msgExtra, "false AS "+col)
		}
	}
	msgCTE := fmt.Sprintf("SELECT * REPLACE (\n\t\t\t\t%s\n\t\t\t)", strings.Join(msgReplace, ",\n\t\t\t\t"))
	if len(msgExtra) > 0 {
		msgCTE += ", " + strings.Join(msgExtra, ", ")
	}
	msgCTE += fmt.Sprintf(" FROM read_parquet('%s', hive_partitioning=true, union_by_name=true)", e.parquetGlob())
	if tierFilter != "" && e.hasCol(datasetMessages, "conversation_tier") {
		msgCTE += " WHERE " + tierFilter
	}

	// --- participants CTE ---
	pReplace := []string{
		"CAST(id AS BIGINT) AS id",
		"CAST(email_address AS VARCHAR) AS email_address",
		"CAST(domain AS VARCHAR) AS domain",
		"CAST(display_name AS VARCHAR) AS display_name",
	}
	var pExtra []string
	if e.hasCol(datasetParticipants, "phone_number") {
		pReplace = append(pReplace, "COALESCE(CAST(phone_number AS VARCHAR), '') AS phone_number")
	} else {
		pExtra = append(pExtra, "'' AS phone_number")
	}
	pCTE := fmt.Sprintf("SELECT * REPLACE (\n\t\t\t\t%s\n\t\t\t)", strings.Join(pReplace, ",\n\t\t\t\t"))
	if len(pExtra) > 0 {
		pCTE += ", " + strings.Join(pExtra, ", ")
	}
	pCTE += fmt.Sprintf(" FROM read_parquet('%s')", e.parquetPath(datasetParticipants))

	// --- conversations CTE ---
	convReplace := []string{
		"CAST(id AS BIGINT) AS id",
		"CAST(source_conversation_id AS VARCHAR) AS source_conversation_id",
	}
	var convExtra []string
	if e.hasCol(datasetConversations, "title") {
		convReplace = append(convReplace, "COALESCE(CAST(title AS VARCHAR), '') AS title")
	} else {
		convExtra = append(convExtra, "'' AS title")
	}
	if e.hasCol(datasetConversations, "conversation_type") {
		convReplace = append(convReplace, "COALESCE(CAST(conversation_type AS VARCHAR), 'email') AS conversation_type")
	} else {
		convExtra = append(convExtra, "'email' AS conversation_type")
	}
	convCTE := fmt.Sprintf("SELECT * REPLACE (\n\t\t\t\t%s\n\t\t\t)", strings.Join(convReplace, ",\n\t\t\t\t"))
	if len(convExtra) > 0 {
		convCTE += ", " + strings.Join(convExtra, ", ")
	}
	convCTE += fmt.Sprintf(" FROM read_parquet('%s')", e.parquetPath(datasetConversations))

	// --- sources CTE ---
	srcReplace := []string{
		"CAST(id AS BIGINT) AS id",
	}
	var srcExtra []string
	if e.hasCol("sources", "source_type") {
		srcReplace = append(srcReplace, "COALESCE(CAST(source_type AS VARCHAR), 'gmail') AS source_type")
	} else {
		srcExtra = append(srcExtra, "'gmail' AS source_type")
	}
	srcCTE := fmt.Sprintf("SELECT * REPLACE (\n\t\t\t\t%s\n\t\t\t)", strings.Join(srcReplace, ",\n\t\t\t\t"))
	if len(srcExtra) > 0 {
		srcCTE += ", " + strings.Join(srcExtra, ", ")
	}
	srcCTE += fmt.Sprintf(" FROM read_parquet('%s')", e.parquetPath("sources"))

	return fmt.Sprintf(`
		msg AS (
			%s
		),
		mr AS (
			SELECT * REPLACE (
				CAST(message_id AS BIGINT) AS message_id,
				CAST(participant_id AS BIGINT) AS participant_id,
				CAST(recipient_type AS VARCHAR) AS recipient_type,
				CAST(display_name AS VARCHAR) AS display_name
			) FROM read_parquet('%s')
		),
		p AS (
			%s
		),
		lbl AS (
			SELECT * REPLACE (
				CAST(id AS BIGINT) AS id,
				CAST(name AS VARCHAR) AS name
			) FROM read_parquet('%s')
		),
		ml AS (
			SELECT * REPLACE (
				CAST(message_id AS BIGINT) AS message_id,
				CAST(label_id AS BIGINT) AS label_id
			) FROM read_parquet('%s')
		),
		att AS (
			SELECT CAST(message_id AS BIGINT) AS message_id,
				SUM(COALESCE(TRY_CAST(size AS BIGINT), 0)) as attachment_size,
				COUNT(*) as attachment_count
			FROM read_parquet('%s')
			GROUP BY 1
		),
		src AS (
			%s
		),
		conv AS (
			%s
		),
		cp AS (
			SELECT
				CAST(conversation_id AS BIGINT) AS conversation_id,
				CAST(participant_id AS BIGINT) AS participant_id
			FROM read_parquet('%s')
		)
		`, msgCTE,
		e.parquetPath("message_recipients"),
		pCTE,
		e.parquetPath("labels"),
		e.parquetPath("message_labels"),
		e.parquetPath("attachments"),
		srcCTE,
		convCTE,
		e.parquetPath(datasetConversationParticipants))
}

// duckDBMessageTypeCondition builds a message_type predicate for the parquet
// datasets. An "email" value also matches NULL/empty message_type: rows
// imported before message_type existed are email (see emailOnlyFilterMsg and
// store.IsEmailMessageType). An empty alias renders an unqualified column.
func duckDBMessageTypeCondition(alias string, messageTypes []string) (string, []any) {
	var conditions []string
	var args []any
	var exact []string
	includeEmail := false

	for _, typ := range messageTypes {
		typ = strings.TrimSpace(strings.ToLower(typ))
		if typ == "" {
			continue
		}
		if typ == messageTypeEmail {
			includeEmail = true
			continue
		}
		exact = append(exact, typ)
	}

	col := messageTypeDimension
	if alias != "" {
		col = alias + ".message_type"
	}
	if includeEmail {
		conditions = append(conditions,
			fmt.Sprintf("(%s = ? OR %s IS NULL OR %s = '')", col, col, col))
		args = append(args, messageTypeEmail)
	}
	if len(exact) > 0 {
		placeholders := make([]string, len(exact))
		for i, typ := range exact {
			placeholders[i] = "?"
			args = append(args, typ)
		}
		conditions = append(conditions,
			fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ",")))
	}
	if len(conditions) == 0 {
		return "", nil
	}
	return "(" + strings.Join(conditions, " OR ") + ")", args
}

// escapeILIKE escapes ILIKE wildcard characters (% and _) in user input.
func escapeILIKE(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\") // Escape backslash first
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}

func aggregateTextSearchParts(termPattern string) ([]string, []any) {
	return []string{
		`msg.subject ILIKE ? ESCAPE '\'`,
		`COALESCE(msg.snippet, '') ILIKE ? ESCAPE '\'`,
		`EXISTS (
			SELECT 1 FROM mr mr_search
			JOIN p p_search ON p_search.id = mr_search.participant_id
			WHERE mr_search.message_id = msg.id
			  AND mr_search.recipient_type = 'from'
			  AND (` + identityindex.SenderAddressExpr("mr_search", "p_search") + ` ILIKE ? ESCAPE '\' OR COALESCE(p_search.display_name, '') ILIKE ? ESCAPE '\')
		)`,
	}, []any{termPattern, termPattern, termPattern, termPattern}
}

// buildWhereClause builds WHERE conditions for Parquet queries.
// Column references use msg. prefix to be explicit since aggregate queries join multiple CTEs.
// buildAggregateSearchConditions builds SQL conditions for a search query in aggregate views.
// Returns conditions and args that can be appended to existing conditions.
// buildAggregateSearchConditions builds WHERE conditions for aggregate search.
// keyColumns are SQL expressions for the grouping dimension that text terms
// should filter on (e.g. "p.email_address", "p.display_name"). When nil,
// text terms search subject + sender (the default for Senders/Time views).
func (e *DuckDBEngine) buildAggregateSearchConditions(q *search.Query, keyColumns ...string) ([]string, []any) {
	if q.HasOR() {
		return store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			return e.buildAggregateSearchConditions(branch, keyColumns...)
		})
	}
	if q.IsEmpty() {
		return nil, nil
	}

	var conditions []string
	var args []any

	// Text terms: always search subject + sender, plus the view's grouping
	// key columns when provided (e.g., label name in Labels view).
	// Uses ILIKE for performance on Parquet scans.
	for _, term := range q.TextTerms {
		termPattern := "%" + escapeILIKE(term) + "%"
		parts, termArgs := aggregateTextSearchParts(termPattern)
		for _, col := range keyColumns {
			parts = append(parts, "COALESCE("+col+`, '') ILIKE ? ESCAPE '\'`)
			termArgs = append(termArgs, termPattern)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
		args = append(args, termArgs...)
	}
	for _, term := range q.Exclude.TextTerms {
		termPattern := "%" + escapeILIKE(term) + "%"
		parts, termArgs := aggregateTextSearchParts(termPattern)
		for _, col := range keyColumns {
			parts = append(parts, "COALESCE("+col+`, '') ILIKE ? ESCAPE '\'`)
			termArgs = append(termArgs, termPattern)
		}
		conditions = append(conditions, "NOT COALESCE("+strings.Join(parts, " OR ")+", FALSE)")
		args = append(args, termArgs...)
	}

	// Append non-text filters (from:, to:, subject:, label:, has:, dates, sizes).
	nonTextConds, nonTextArgs := e.buildNonTextSearchConditions(q, keyColumns...)
	conditions = append(conditions, nonTextConds...)
	args = append(args, nonTextArgs...)

	return conditions, args
}

// buildNonTextSearchConditions builds WHERE conditions for the non-text
// portion of a parsed search query (from:, to:, cc:, bcc:, subject:, label:, has:,
// date/size filters). Extracted from buildAggregateSearchConditions so
// callers that handle text terms themselves (e.g. buildStatsSearchConditions)
// can append non-text filters without having to compute how many args
// the text-term portion produced.
func (e *DuckDBEngine) buildNonTextSearchConditions(q *search.Query, keyColumns ...string) ([]string, []any) {
	var conditions []string
	var args []any

	if len(q.MessageTypes) > 0 {
		condition, conditionArgs := duckDBMessageTypeCondition("msg", q.MessageTypes)
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}
	conditions, args = appendConversationFilter(
		conditions, args, "msg.conversation_id", q.ConversationIDs,
	)

	conditions, args = e.appendDuckDBSenderConditions(conditions, args, q.FromAddrs)

	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.ToAddrs, "to")
	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.CcAddrs, "cc")
	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.BccAddrs, "bcc")

	// subject: filter
	for _, subj := range q.SubjectTerms {
		subjPattern := "%" + escapeILIKE(subj) + "%"
		conditions = append(conditions, "msg.subject ILIKE ? ESCAPE '\\'")
		args = append(args, subjPattern)
	}

	// List-Id filters use literal, case-insensitive substring matching.
	// Keep one predicate per term so repeated list: operators are ANDed.
	for _, listID := range q.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, `msg.list_id ILIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeILIKE(listID)+"%")
	}
	// account: and received: match the derived account projection.
	if accountConditions, accountArgs := search.AccountConditions(q, "msg"); len(accountConditions) > 0 {
		conditions = append(conditions, accountConditions...)
		args = append(args, accountArgs...)
	}
	conditions, args = appendAccountScopeConditions(conditions, args, q.AccountScopes, "msg")
	for _, filename := range q.Filenames {
		conditions = append(conditions, e.filenameCondition())
		args = append(args, "%"+escapeILIKE(filename)+"%")
	}

	// label: filter - case-insensitive substring match.
	// In the Labels aggregate view (keyColumns includes the label column),
	// filter the grouping column directly so only matching labels appear
	// in results — not all labels from matching messages.
	labelKeyCol := ""
	for _, col := range keyColumns {
		if strings.HasSuffix(col, ".name") &&
			strings.HasPrefix(col, "lbl") {
			labelKeyCol = col
			break
		}
	}
	if labelKeyCol != "" && len(q.Labels) > 0 {
		// Labels view: filter the grouped label column directly.
		// Use OR so label:arrow label:inbox shows both matching labels.
		var labelParts []string
		for _, label := range q.Labels {
			labelParts = append(labelParts, labelKeyCol+` ILIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeILIKE(label)+"%")
		}
		conditions = append(conditions, "("+strings.Join(labelParts, " OR ")+")")
	} else {
		// Non-label views: use EXISTS to filter messages by label.
		for _, label := range q.Labels {
			conditions = append(conditions, `EXISTS (
				SELECT 1 FROM ml ml_label
				JOIN lbl l_label ON l_label.id = ml_label.label_id
				WHERE ml_label.message_id = msg.id
				  AND l_label.name ILIKE ? ESCAPE '\'
			)`)
			args = append(args, "%"+escapeILIKE(label)+"%")
		}
	}

	// has:attachment filter
	if q.HasAttachment != nil && *q.HasAttachment {
		conditions = append(conditions, "msg.has_attachments = 1")
	}

	// Date filters from search query
	if q.AfterDate != nil {
		conditions = append(conditions, "msg.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.AfterDate))
	}
	if q.BeforeDate != nil {
		conditions = append(conditions, "msg.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.BeforeDate))
	}

	// Size filters
	if q.LargerThan != nil {
		conditions = append(conditions, "msg.size_estimate > ?")
		args = append(args, *q.LargerThan)
	}
	if q.SmallerThan != nil {
		conditions = append(conditions, "msg.size_estimate < ?")
		args = append(args, *q.SmallerThan)
	}
	if len(q.MessageTypes) > 0 {
		condition, conditionArgs := duckDBMessageTypeCondition("msg", q.MessageTypes)
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}

	conditions, args = e.appendDuckDBExclusionConditions(conditions, args, q)

	return conditions, args
}

func (e *DuckDBEngine) appendDuckDBExclusionConditions(conditions []string, args []any, q *search.Query) ([]string, []any) {
	excl := q.Exclude
	if excl.IsEmpty() {
		return conditions, args
	}

	if len(excl.MessageTypes) > 0 {
		condition, conditionArgs := duckDBMessageTypeCondition("msg", excl.MessageTypes)
		if condition != "" {
			conditions = append(conditions, "NOT COALESCE("+condition+", FALSE)")
			args = append(args, conditionArgs...)
		}
	}
	if len(excl.ConversationIDs) > 0 {
		placeholders := make([]string, len(excl.ConversationIDs))
		for i, id := range excl.ConversationIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conditions = append(conditions, "(msg.conversation_id IS NULL OR msg.conversation_id NOT IN ("+strings.Join(placeholders, ",")+"))")
	}

	conditions, args = e.appendDuckDBExcludeSenderConditions(conditions, args, excl.FromAddrs)
	conditions, args = e.appendDuckDBExcludeRecipientSearchCondition(conditions, args, excl.ToAddrs, "to")
	conditions, args = e.appendDuckDBExcludeRecipientSearchCondition(conditions, args, excl.CcAddrs, "cc")
	conditions, args = e.appendDuckDBExcludeRecipientSearchCondition(conditions, args, excl.BccAddrs, "bcc")

	for _, subj := range excl.SubjectTerms {
		conditions = append(conditions, `NOT (COALESCE(msg.subject, '') ILIKE ? ESCAPE '\')`)
		args = append(args, "%"+escapeILIKE(subj)+"%")
	}
	for _, listID := range excl.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, `NOT (COALESCE(msg.list_id, '') ILIKE ? ESCAPE '\')`)
		args = append(args, "%"+escapeILIKE(listID)+"%")
	}
	if exclAccountConds, exclAccountArgs := search.ExcludedAccountConditions(q, "msg"); len(exclAccountConds) > 0 {
		conditions = append(conditions, exclAccountConds...)
		args = append(args, exclAccountArgs...)
	}
	for _, filename := range excl.Filenames {
		conditions = append(conditions, "NOT ("+e.filenameCondition()+")")
		args = append(args, "%"+escapeILIKE(filename)+"%")
	}
	for _, label := range excl.Labels {
		conditions = append(conditions, `NOT EXISTS (
			SELECT 1 FROM ml ml_label
			JOIN lbl l_label ON l_label.id = ml_label.label_id
			WHERE ml_label.message_id = msg.id
			  AND l_label.name ILIKE ? ESCAPE '\'
		)`)
		args = append(args, "%"+escapeILIKE(label)+"%")
	}
	if excl.HasAttachment != nil && *excl.HasAttachment {
		conditions = append(conditions, "COALESCE(TRY_CAST(msg.has_attachments AS BOOLEAN), false) = false")
	}
	if excl.AfterDate != nil {
		conditions = append(conditions, "(msg.sent_at IS NULL OR msg.sent_at < CAST(? AS TIMESTAMP))")
		args = append(args, duckDBDateParam(*excl.AfterDate))
	}
	if excl.BeforeDate != nil {
		conditions = append(conditions, "(msg.sent_at IS NULL OR msg.sent_at >= CAST(? AS TIMESTAMP))")
		args = append(args, duckDBDateParam(*excl.BeforeDate))
	}
	if excl.LargerThan != nil {
		conditions = append(conditions, "(msg.size_estimate IS NULL OR msg.size_estimate <= ?)")
		args = append(args, *excl.LargerThan)
	}
	if excl.SmallerThan != nil {
		conditions = append(conditions, "(msg.size_estimate IS NULL OR msg.size_estimate >= ?)")
		args = append(args, *excl.SmallerThan)
	}

	return conditions, args
}

// buildWhereClause builds WHERE conditions for aggregate queries.
// buildStatsSearchConditions builds search conditions for GetTotalStats.
// For 1:N views (Recipients, RecipientNames, Labels), text terms also filter
// via EXISTS subqueries on the grouping dimension so stats match visible rows.
func (e *DuckDBEngine) buildStatsSearchConditions(q *search.Query, groupBy ViewType) ([]string, []any) {
	if q.HasOR() {
		return store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			return e.buildStatsSearchConditions(branch, groupBy)
		})
	}
	if q.IsEmpty() {
		return nil, nil
	}

	var conditions []string
	var args []any
	if groupBy == ViewLabels && (len(q.Labels) > 0 || len(q.TextTerms) > 0 || len(q.Exclude.TextTerms) > 0) {
		var labelRowConditions []string
		var labelRowArgs []any
		if len(q.Labels) > 0 {
			labelParts := make([]string, 0, len(q.Labels))
			for _, label := range q.Labels {
				labelParts = append(labelParts, `lbl_rs.name ILIKE ? ESCAPE '\'`)
				labelRowArgs = append(labelRowArgs, "%"+escapeILIKE(label)+"%")
			}
			labelRowConditions = append(labelRowConditions,
				"("+strings.Join(labelParts, " OR ")+")")
			q.Labels = nil
		}
		for _, term := range q.TextTerms {
			termPattern := "%" + escapeILIKE(term) + "%"
			parts, termArgs := aggregateTextSearchParts(termPattern)
			parts = append(parts, `COALESCE(lbl_rs.name, '') ILIKE ? ESCAPE '\'`)
			termArgs = append(termArgs, termPattern)
			labelRowConditions = append(labelRowConditions,
				"("+strings.Join(parts, " OR ")+")")
			labelRowArgs = append(labelRowArgs, termArgs...)
		}
		for _, term := range q.Exclude.TextTerms {
			termPattern := "%" + escapeILIKE(term) + "%"
			parts, termArgs := aggregateTextSearchParts(termPattern)
			parts = append(parts, `COALESCE(lbl_rs.name, '') ILIKE ? ESCAPE '\'`)
			termArgs = append(termArgs, termPattern)
			labelRowConditions = append(labelRowConditions,
				"NOT COALESCE("+strings.Join(parts, " OR ")+", FALSE)")
			labelRowArgs = append(labelRowArgs, termArgs...)
		}
		q.TextTerms = nil
		q.Exclude.TextTerms = nil
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM ml ml_rs
			JOIN lbl lbl_rs ON lbl_rs.id = ml_rs.label_id
			WHERE ml_rs.message_id = msg.id
			  AND lbl_rs.name IS NOT NULL
			  AND (`+strings.Join(labelRowConditions, " AND ")+`)
		)`)
		args = append(args, labelRowArgs...)
	}

	// For participant 1:N views (Recipients, RecipientNames, SenderNames),
	// evaluate all positive and excluded text terms together against a single
	// grouping row via EXISTS so GetTotalStats matches the rows Aggregate shows
	// (e.g. searching "-alice" on a message addressed to both Alice and Bob
	// keeps Bob's row and counts that message once).
	if (groupBy == ViewRecipients || groupBy == ViewRecipientNames || groupBy == ViewSenderNames) &&
		(len(q.TextTerms) > 0 || len(q.Exclude.TextTerms) > 0) {
		recipientTypeCondition := "mr_rs.recipient_type IN ('to', 'cc', 'bcc')"
		if groupBy == ViewSenderNames {
			recipientTypeCondition = "mr_rs.recipient_type = 'from'"
		}
		var nullGuard string
		var keyColumns []string
		if groupBy == ViewRecipients {
			nullGuard = "p_rs.email_address IS NOT NULL"
			keyColumns = []string{"p_rs.email_address", "p_rs.display_name"}
		} else {
			nullGuard = recipientNameExpr("mr_rs", "p_rs") + " != ''"
			keyColumns = aggregateNameKeyColumns("mr_rs", "p_rs")
		}
		var rowConditions []string
		var rowArgs []any
		appendRowTerms := func(terms []string, negate bool) {
			for _, term := range terms {
				termPattern := "%" + escapeILIKE(term) + "%"
				parts, termArgs := aggregateTextSearchParts(termPattern)
				for _, col := range keyColumns {
					parts = append(parts, "COALESCE("+col+`, '') ILIKE ? ESCAPE '\'`)
					termArgs = append(termArgs, termPattern)
				}
				cond := "(" + strings.Join(parts, " OR ") + ")"
				if negate {
					cond = "NOT COALESCE(" + cond + ", FALSE)"
				}
				rowConditions = append(rowConditions, cond)
				rowArgs = append(rowArgs, termArgs...)
			}
		}
		appendRowTerms(q.TextTerms, false)
		appendRowTerms(q.Exclude.TextTerms, true)
		q.TextTerms = nil
		q.Exclude.TextTerms = nil
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM mr mr_rs
			JOIN p p_rs ON p_rs.id = mr_rs.participant_id
			WHERE mr_rs.message_id = msg.id
			  AND %s
			  AND %s
			  AND (%s)
		)`, recipientTypeCondition, nullGuard, strings.Join(rowConditions, " AND ")))
		args = append(args, rowArgs...)
	}

	// Remaining views search subject, snippet, and sender on the message itself.
	appendStatsTextTerms := func(terms []string, negate bool) {
		for _, term := range terms {
			termPattern := "%" + escapeILIKE(term) + "%"
			parts, termArgs := aggregateTextSearchParts(termPattern)
			cond := "(" + strings.Join(parts, " OR ") + ")"
			if negate {
				cond = "NOT COALESCE(" + cond + ", FALSE)"
			}
			conditions = append(conditions, cond)
			args = append(args, termArgs...)
		}
	}
	appendStatsTextTerms(q.TextTerms, false)
	appendStatsTextTerms(q.Exclude.TextTerms, true)

	// Non-text filters (from:, to:, subject:, label:, etc.) are the same
	// regardless of view — delegate to the non-text helper directly so we
	// don't have to track how many args the text-term portion emits.
	nonTextConds, nonTextArgs := e.buildNonTextSearchConditions(q)
	conditions = append(conditions, nonTextConds...)
	args = append(args, nonTextArgs...)

	return conditions, args
}

// keyColumns are passed through to buildAggregateSearchConditions to control
// which columns text search terms filter on.
func (e *DuckDBEngine) buildWhereClause(opts AggregateOptions, keyColumns ...string) (string, []any) {
	var conditions []string
	var args []any

	if defaultsToEmail(search.ParseOR(opts.SearchQuery), nil, opts.AccountScopes) {
		conditions = append(conditions, emailOnlyFilterMsg)
	}
	conditions = append(conditions, store.LiveMessagesWhere("msg", opts.HideDeletedFromSource))
	conditions, args = appendSourceFilter(conditions, args, "msg.", opts.SourceID, opts.SourceIDs)
	conditions, args = appendAccountScopeConditions(conditions, args, opts.AccountScopes, "msg")

	if opts.After != nil {
		conditions = append(conditions, "msg.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*opts.After))
	}

	if opts.Before != nil {
		conditions = append(conditions, "msg.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*opts.Before))
	}

	if opts.WithAttachmentsOnly {
		conditions = append(conditions, "msg.has_attachments = 1")
	}

	// Text search filter for aggregates - filter on view's key columns
	searchConds, searchArgs := e.buildAggregateSearchConditions(parseAnalyticsSearch(opts.SearchQuery, defaultsToEmail(nil, nil, opts.AccountScopes)), keyColumns...)
	conditions = append(conditions, searchConds...)
	args = append(args, searchArgs...)

	if len(conditions) == 0 {
		return "1=1", args
	}
	return strings.Join(conditions, " AND "), args
}

// timeExpr returns the SQL expression for time grouping based on granularity.
func timeExpr(g TimeGranularity) string {
	switch g {
	case TimeYear:
		return "CAST(msg.year AS VARCHAR)"
	case TimeDay:
		return "strftime(msg.sent_at, '%Y-%m-%d')"
	default: // TimeMonth
		return "CAST(msg.year AS VARCHAR) || '-' || LPAD(CAST(msg.month AS VARCHAR), 2, '0')"
	}
}

// aggViewDef defines the varying parts of an aggregate query for each view type.
type aggViewDef struct {
	keyExpr    string // SQL expression returned as the grouping key (e.g. "p.email_address")
	groupExpr  string // SQL expression used to group key-equivalent rows
	joinClause string // JOIN clause specific to this view
	nullGuard  string // WHERE condition to exclude NULL keys
	// keyColumns for buildWhereClause search filtering (passed through to buildAggregateSearchConditions)
	keyColumns []string
}

func aggregateNameKeyColumns(mrAlias, pAlias string) []string {
	return []string{
		mrAlias + ".display_name",
		identityindex.SenderAddressExpr(mrAlias, pAlias),
		pAlias + ".display_name",
		pAlias + ".phone_number",
	}
}

// getViewDef returns the aggregate query definition for a given view type.
// The tablePrefix is used to alias tables in SubAggregate to avoid conflicts
// with CTE names used in filter conditions. Pass "" for top-level aggregates.
func getViewDef(view ViewType, granularity TimeGranularity, tablePrefix string) (aggViewDef, error) {
	// Use prefix for table aliases in SubAggregate (e.g. "mr_agg", "p_agg")
	// to avoid ambiguity with CTE names used in WHERE clause EXISTS subqueries.
	mrAlias := "mr"
	pAlias := "p"
	mlAlias := "ml"
	lblAlias := "lbl"
	if tablePrefix != "" {
		mrAlias = "mr_" + tablePrefix
		pAlias = "p_" + tablePrefix
		mlAlias = "ml_" + tablePrefix
		lblAlias = "lbl_" + tablePrefix
	}

	switch view {
	case ViewSenders:
		return aggViewDef{
			keyExpr:    identityindex.SenderAddressExpr(mrAlias, pAlias),
			joinClause: fmt.Sprintf("JOIN mr %s ON %s.message_id = msg.id AND %s.recipient_type = 'from'\n\t\t\t\tJOIN p %s ON %s.id = %s.participant_id", mrAlias, mrAlias, mrAlias, pAlias, pAlias, mrAlias),
			nullGuard:  identityindex.SenderAddressExpr(mrAlias, pAlias) + " IS NOT NULL",
		}, nil
	case ViewSenderNames:
		nameExpr := recipientNameExpr(mrAlias, pAlias)
		return aggViewDef{
			keyExpr:    nameExpr,
			joinClause: fmt.Sprintf("JOIN mr %s ON %s.message_id = msg.id AND %s.recipient_type = 'from'\n\t\t\t\tJOIN p %s ON %s.id = %s.participant_id", mrAlias, mrAlias, mrAlias, pAlias, pAlias, mrAlias),
			nullGuard:  nameExpr + " != ''",
			keyColumns: aggregateNameKeyColumns(mrAlias, pAlias),
		}, nil
	case ViewRecipients:
		// One participant can hold several To/Cc/Bcc rows on a message;
		// collapse them so the message counts once.
		return aggViewDef{
			keyExpr: pAlias + ".email_address",
			joinClause: fmt.Sprintf(`JOIN (
					SELECT message_id, participant_id FROM mr
					WHERE recipient_type IN ('to', 'cc', 'bcc')
					GROUP BY message_id, participant_id
				) %s ON %s.message_id = msg.id
				JOIN p %s ON %s.id = %s.participant_id`, mrAlias, mrAlias, pAlias, pAlias, mrAlias),
			nullGuard:  pAlias + ".email_address IS NOT NULL",
			keyColumns: []string{pAlias + ".email_address", pAlias + ".display_name"},
		}, nil
	case ViewRecipientNames:
		nameExpr := recipientNameExpr(mrAlias, pAlias)
		return aggViewDef{
			keyExpr:    nameExpr,
			joinClause: fmt.Sprintf("JOIN mr %s ON %s.message_id = msg.id AND %s.recipient_type IN ('to', 'cc', 'bcc')\n\t\t\t\tJOIN p %s ON %s.id = %s.participant_id", mrAlias, mrAlias, mrAlias, pAlias, pAlias, mrAlias),
			nullGuard:  nameExpr + " != ''",
			keyColumns: aggregateNameKeyColumns(mrAlias, pAlias),
		}, nil
	case ViewDomains:
		return aggViewDef{
			keyExpr:    identityindex.SenderDomainExpr(mrAlias, pAlias),
			joinClause: fmt.Sprintf("JOIN mr %s ON %s.message_id = msg.id AND %s.recipient_type = 'from'\n\t\t\t\tJOIN p %s ON %s.id = %s.participant_id", mrAlias, mrAlias, mrAlias, pAlias, pAlias, mrAlias),
			nullGuard:  identityindex.SenderDomainExpr(mrAlias, pAlias) + " != ''",
		}, nil
	case ViewLabels:
		return aggViewDef{
			keyExpr:    lblAlias + ".name",
			joinClause: fmt.Sprintf("JOIN ml %s ON %s.message_id = msg.id\n\t\t\t\tJOIN lbl %s ON %s.id = %s.label_id", mlAlias, mlAlias, lblAlias, lblAlias, mlAlias),
			nullGuard:  lblAlias + ".name IS NOT NULL",
			keyColumns: []string{lblAlias + ".name"},
		}, nil
	case ViewLists:
		return aggViewDef{
			// List-Id drills compare case-insensitively. Group by that same
			// equivalence relation, while MIN retains one unmodified stored
			// spelling as the stable representative key.
			keyExpr:   "MIN(msg.list_id)",
			groupExpr: "LOWER(msg.list_id)",
			nullGuard: "msg.list_id IS NOT NULL AND msg.list_id != ''",
		}, nil
	case ViewTime:
		return aggViewDef{
			keyExpr:   timeExpr(granularity),
			nullGuard: "msg.sent_at IS NOT NULL",
		}, nil
	default:
		return aggViewDef{}, fmt.Errorf("unsupported view type: %v", view)
	}
}

// runAggregation executes a generic aggregation query using the view definition.
func (e *DuckDBEngine) runAggregation(ctx context.Context, def aggViewDef, whereClause string, args []any, opts AggregateOptions) ([]AggregateRow, error) {
	limit := opts.Limit
	if limit == 0 {
		limit = 100
	}

	fullWhere := whereClause
	if def.nullGuard != "" {
		fullWhere += " AND " + def.nullGuard
	}
	groupExpr := def.keyExpr
	if def.groupExpr != "" {
		groupExpr = def.groupExpr
	}

	query := fmt.Sprintf(`
		WITH %s
		SELECT key, count, total_size, attachment_size, attachment_count, total_unique
		FROM (
			SELECT
				%s as key,
				COUNT(*) as count,
				COALESCE(SUM(CAST(msg.size_estimate AS BIGINT)), 0) as total_size,
				CAST(COALESCE(SUM(att.attachment_size), 0) AS BIGINT) as attachment_size,
				CAST(COALESCE(SUM(att.attachment_count), 0) AS BIGINT) as attachment_count,
				COUNT(*) OVER() as total_unique
			FROM msg
			%s
			LEFT JOIN att ON att.message_id = msg.id
			WHERE %s
			GROUP BY %s
		)
		%s
		LIMIT ?
	`, e.parquetCTEs(), def.keyExpr, def.joinClause, fullWhere, groupExpr, e.sortClause(opts))

	args = append(args, limit)
	return e.executeAggregateQuery(ctx, query, args)
}

// sortClause returns ORDER BY clause for aggregates.
func (e *DuckDBEngine) sortClause(opts AggregateOptions) string {
	field := sortFieldCount
	switch opts.SortField {
	case SortBySize:
		field = "total_size"
	case SortByAttachmentSize:
		field = "attachment_size"
	case SortByName:
		field = sortFieldKey
	default:
		// SortByCount (and any unset field) keeps the "count" default.
	}

	dir := "DESC"
	if opts.SortDirection == SortAsc {
		dir = "ASC"
	}

	return fmt.Sprintf("ORDER BY %s %s", field, dir)
}

// aggregateByView is the generic implementation for all AggregateBy* methods.
func (e *DuckDBEngine) aggregateByView(ctx context.Context, view ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	def, err := getViewDef(view, opts.TimeGranularity, "")
	if err != nil {
		return nil, err
	}
	where, args := e.buildWhereClause(opts, def.keyColumns...)
	return e.runAggregation(ctx, def, where, args, opts)
}

// Aggregate performs grouping based on the provided ViewType.
func (e *DuckDBEngine) Aggregate(ctx context.Context, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.Aggregate(ctx, groupBy, opts)
		}
		return nil, err
	}
	defer release()
	return e.aggregateByView(ctx, groupBy, opts)
}

// buildFilterConditions builds WHERE conditions from a MessageFilter.
// Uses EXISTS subqueries for join-based filters (sender, recipient, label),
// which become semi-joins and avoid duplicates without needing DISTINCT.
func (e *DuckDBEngine) buildFilterConditions(filter MessageFilter) (string, []any) {
	var conditions []string
	var args []any

	conditions = append(conditions, store.LiveMessagesWhere("msg", filter.HideDeletedFromSource))
	conditions, args = appendSourceFilter(conditions, args, "msg.", filter.SourceID, filter.SourceIDs)
	conditions, args = appendAccountScopeConditions(conditions, args, filter.AccountScopes, "msg")

	if filter.ConversationID != nil {
		conditions = append(conditions, "msg.conversation_id = ?")
		args = append(args, *filter.ConversationID)
	}

	if filter.After != nil {
		conditions = append(conditions, "msg.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*filter.After))
	}

	if filter.Before != nil {
		conditions = append(conditions, "msg.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*filter.Before))
	}

	if filter.WithAttachmentsOnly {
		conditions = append(conditions, "msg.has_attachments = true")
	}

	if filter.MessageType != "" {
		condition, conditionArgs := duckDBMessageTypeCondition("msg", []string{filter.MessageType})
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}

	if filter.ListID != "" {
		conditions = append(conditions, "LOWER(msg.list_id) = LOWER(?)")
		args = append(args, filter.ListID)
	}

	// Sender + sender-name filters - check both message_recipients (email)
	// and direct sender_id (WhatsApp/chat). Also checks phone_number for
	// phone-based lookups (e.g., from:+447...).
	//
	// When BOTH the email and the display name are filtered, they must
	// match the SAME from-row (or the SAME direct sender), not two
	// independent EXISTS that a multi-author message could satisfy via
	// different rows.
	if filter.Sender != "" {
		guard := identityindex.RelayAbsentExpr("msg.id", "mr")
		fromName, directName := "", ""
		senderArgs := []any{strings.ToLower(filter.Sender), filter.Sender, filter.Sender}
		directArgs := []any{filter.Sender, filter.Sender}
		if filter.SenderName != "" {
			fromName = " AND " + recipientNameExpr("mr", "p") + " = ?"
			directName = " AND " + participantNameExpr("p") + " = ?"
			senderArgs = append(senderArgs, filter.SenderName)
			directArgs = append(directArgs, filter.SenderName)
		}
		conditions = append(conditions, `(EXISTS (SELECT 1 FROM mr JOIN p ON p.id = mr.participant_id
            WHERE mr.message_id = msg.id AND mr.recipient_type = 'from'
            AND `+identityindex.SenderAddressMatchExpr("mr", "p")+fromName+`)
            OR EXISTS (SELECT 1 FROM p WHERE p.id = msg.sender_id AND (p.email_address = ? OR p.phone_number = ?) AND `+guard+``+directName+`))`)
		args = append(args, senderArgs...)
		args = append(args, directArgs...)
	} else if filter.MatchesEmpty(ViewSenders) {
		// A message has an "empty sender" only if it has no from-recipient AND no direct sender_id.
		conditions = append(conditions, `(NOT EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type = 'from'
			  AND (
			    (p.email_address IS NOT NULL AND p.email_address != '') OR
			    (p.phone_number IS NOT NULL AND p.phone_number != '')
			  )
		) AND msg.sender_id IS NULL)`)
	}

	// Sender name filter - check both message_recipients (email) and direct sender_id (WhatsApp/chat)
	if filter.SenderName != "" && filter.Sender == "" {
		conditions = append(conditions, fmt.Sprintf(`(EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type = 'from'
			  AND %s = ?
		) OR EXISTS (
			SELECT 1 FROM p
			WHERE p.id = msg.sender_id
			  AND %s = ?
		))`, recipientNameExpr("mr", "p"), participantNameExpr("p")))
		args = append(args, filter.SenderName, filter.SenderName)
	} else if filter.SenderName == "" && filter.MatchesEmpty(ViewSenderNames) {
		// A message has an "empty sender name" only if it has no from-recipient name AND no direct sender_id with a name.
		conditions = append(conditions, fmt.Sprintf(`(NOT EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type = 'from'
			  AND %s != ''
		) AND NOT EXISTS (
			SELECT 1 FROM p
			WHERE p.id = msg.sender_id
			  AND %s IS NOT NULL
		))`, recipientNameExpr("mr", "p"), participantNameExpr("p")))
	}

	// Recipient + recipient-name filters - use EXISTS subquery (becomes
	// semi-join).
	//
	// When BOTH the email and the display name are filtered, they must match
	// the SAME to/cc/bcc row, not two independent EXISTS that a
	// multi-recipient message could satisfy via different rows.
	if filter.Recipient != "" && filter.RecipientName != "" {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type IN ('to', 'cc', 'bcc')
			  AND (p.email_address = ? OR p.phone_number = ?)
			  AND %s = ?
		)`, recipientNameExpr("mr", "p")))
		args = append(args, filter.Recipient, filter.Recipient, filter.RecipientName)
	} else if filter.Recipient != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type IN ('to', 'cc', 'bcc')
			  AND (p.email_address = ? OR p.phone_number = ?)
		)`)
		args = append(args, filter.Recipient, filter.Recipient)
	} else if filter.MatchesEmpty(ViewRecipients) {
		conditions = append(conditions, "NOT EXISTS (SELECT 1 FROM mr WHERE mr.message_id = msg.id AND mr.recipient_type IN ('to', 'cc', 'bcc'))")
	}

	// Recipient name filter - use EXISTS subquery (becomes semi-join). When
	// the recipient email is also set, the combined predicate above already
	// constrains the name to the same to/cc/bcc row.
	if filter.RecipientName != "" && filter.Recipient == "" {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type IN ('to', 'cc', 'bcc')
			  AND %s = ?
		)`, recipientNameExpr("mr", "p")))
		args = append(args, filter.RecipientName)
	} else if filter.RecipientName == "" && filter.MatchesEmpty(ViewRecipientNames) {
		conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type IN ('to', 'cc', 'bcc')
			  AND %s != ''
		)`, recipientNameExpr("mr", "p")))
	}

	// Domain filter - use EXISTS subquery (becomes semi-join)
	if filter.Domain != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type = 'from'
			  AND LOWER(`+identityindex.SenderDomainExpr("mr", "p")+`) = ?
		)`)
		args = append(args, strings.ToLower(filter.Domain))
	} else if filter.MatchesEmpty(ViewDomains) {
		conditions = append(conditions, `NOT EXISTS (
			SELECT 1 FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.message_id = msg.id
			  AND mr.recipient_type = 'from'
			  AND `+identityindex.SenderDomainExpr("mr", "p")+` != ''
		)`)
	}

	// Label filter - case-insensitive EXISTS subquery (becomes semi-join)
	if filter.Label != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM ml
			JOIN lbl ON lbl.id = ml.label_id
			WHERE ml.message_id = msg.id
			  AND lbl.name ILIKE ? ESCAPE '\'
		)`)
		args = append(args, escapeILIKE(filter.Label))
	} else if filter.MatchesEmpty(ViewLabels) {
		conditions = append(conditions, "NOT EXISTS (SELECT 1 FROM ml WHERE ml.message_id = msg.id)")
	}

	// Time period filter
	if filter.TimeRange.Period != "" {
		granularity := inferTimeGranularity(filter.TimeRange.Granularity, filter.TimeRange.Period)
		conditions = append(conditions, timeExpr(granularity)+" = ?")
		args = append(args, filter.TimeRange.Period)
	}

	if len(conditions) == 0 {
		return "1=1", args
	}
	return strings.Join(conditions, " AND "), args
}

// inferTimeGranularity adjusts the granularity based on the time period string length.
func inferTimeGranularity(base TimeGranularity, period string) TimeGranularity {
	if base == TimeYear && len(period) > 4 {
		switch len(period) {
		case 7:
			return TimeMonth
		case 10:
			return TimeDay
		}
	}
	return base
}

// SubAggregate performs aggregation on a filtered subset of messages.
// This is used for sub-grouping after drill-down.
func (e *DuckDBEngine) SubAggregate(ctx context.Context, filter MessageFilter, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	// SQLite owns body-aware aggregate search. Keep rendering on the same
	// predicate used by aggregate deletion resolution so a body-only match
	// cannot be staged from a row that DuckDB omitted.
	if strings.TrimSpace(opts.SearchQuery) != "" && e.sqliteEngine != nil {
		return e.sqliteEngine.SubAggregate(ctx, filter, groupBy, opts)
	}
	if opts.SourceIDs != nil || opts.SourceID != nil {
		filter.SourceID = nil
		filter.SourceIDs = nil
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.SubAggregate(ctx, filter, groupBy, opts)
		}
		return nil, err
	}
	defer release()

	def, err := getViewDef(groupBy, opts.TimeGranularity, "agg")
	if err != nil {
		return nil, err
	}

	// Reconcile opts.HideDeletedFromSource into filter so the helper
	// inside buildFilterConditions sees the OR of both fields.
	if opts.HideDeletedFromSource {
		filter.HideDeletedFromSource = true
	}
	where, args := e.buildFilterConditions(filter)
	if defaultsToEmail(search.ParseOR(opts.SearchQuery), &filter, opts.AccountScopes) {
		where += " AND " + emailOnlyFilterMsg
	}

	// Add opts-based conditions (source IDs, date range, attachment filter).
	whereParts, args := appendSourceFilter(nil, args, "msg.", opts.SourceID, opts.SourceIDs)
	whereParts, args = appendAccountScopeConditions(whereParts, args, opts.AccountScopes, "msg")
	if len(whereParts) > 0 {
		where += " AND " + strings.Join(whereParts, " AND ")
	}
	if opts.After != nil {
		where += " AND msg.sent_at >= CAST(? AS TIMESTAMP)"
		args = append(args, duckDBDateParam(*opts.After))
	}
	if opts.Before != nil {
		where += " AND msg.sent_at < CAST(? AS TIMESTAMP)"
		args = append(args, duckDBDateParam(*opts.Before))
	}
	if opts.WithAttachmentsOnly {
		where += " AND msg.has_attachments = true"
	}

	// Add search query conditions using the view's key columns
	searchConds, searchArgs := e.buildAggregateSearchConditions(parseAnalyticsSearch(opts.SearchQuery, defaultsToEmail(nil, &filter, opts.AccountScopes)), def.keyColumns...)
	var whereSb1064 strings.Builder
	for _, cond := range searchConds {
		whereSb1064.WriteString(" AND " + cond)
	}
	where += whereSb1064.String()
	args = append(args, searchArgs...)

	return e.runAggregation(ctx, def, where, args, opts)
}

// executeAggregateQuery runs an aggregate query and returns the results.
// Expects 6 columns: key, count, total_size, attachment_size, attachment_count, total_unique.
func (e *DuckDBEngine) executeAggregateQuery(ctx context.Context, query string, args []any) ([]AggregateRow, error) {
	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []AggregateRow
	for rows.Next() {
		var row AggregateRow
		// SQL uses CAST(... AS BIGINT) so we can scan directly into int64
		var attachmentSize sql.NullInt64
		var attachmentCount sql.NullInt64
		if err := rows.Scan(&row.Key, &row.Count, &row.TotalSize, &attachmentSize, &attachmentCount, &row.TotalUnique); err != nil {
			return nil, fmt.Errorf("scan aggregate row: %w", err)
		}
		if attachmentSize.Valid {
			row.AttachmentSize = attachmentSize.Int64
		}
		if attachmentCount.Valid {
			row.AttachmentCount = attachmentCount.Int64
		}
		results = append(results, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate aggregate rows: %w", err)
	}

	return results, nil
}

// GetTotalStats returns overall statistics from the engine that owns the
// requested search semantics, falling back to Parquet analytics otherwise.
func (e *DuckDBEngine) GetTotalStats(ctx context.Context, opts StatsOptions) (*TotalStats, error) {
	// Deep Search delegates to the direct SQLite engine for body-aware FTS.
	// Search-scoped stats must use that same engine when available so a body-only
	// match cannot appear in results while disappearing from totals. Cache-only
	// engines retain the Parquet metadata fallback below.
	if opts.SearchScope && e.sqliteEngine != nil {
		return e.sqliteEngine.GetTotalStats(ctx, opts)
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.GetTotalStats(ctx, opts)
		}
		return nil, err
	}
	defer release()

	stats := &TotalStats{}

	var conditions []string
	var args []any
	if filter := effectiveStatsFilter(opts); filter != nil {
		filterCondition, filterArgs := e.buildFilterConditions(*filter)
		if filterCondition != "" {
			conditions = append(conditions, filterCondition)
			args = append(args, filterArgs...)
		}
		if filter.MessageType == "" && shouldDefaultStatsToEmail(opts) {
			conditions = append(conditions, emailOnlyFilterMsg)
		}
	} else {
		// Generic analytics default to email; search-result stats opt into the
		// broader search scope. NULL and '' are legacy email rows.
		if shouldDefaultStatsToEmail(opts) {
			conditions = append(conditions, emailOnlyFilterMsg)
		}
		conditions = append(conditions, store.LiveMessagesWhere("msg", opts.HideDeletedFromSource))
		conditions, args = appendSourceFilter(conditions, args, "msg.", opts.SourceID, opts.SourceIDs)

		if opts.WithAttachmentsOnly {
			conditions = append(conditions, "msg.has_attachments = 1")
		}
	}

	// Search filter — uses EXISTS subqueries so no row multiplication.
	// For 1:N views (Recipients, RecipientNames, Labels), filter on the
	// grouping key columns so stats match the visible aggregate rows.
	if opts.SearchQuery != "" {
		searchConds, searchArgs := e.buildStatsSearchConditions(parseAnalyticsSearch(opts.SearchQuery, !opts.SearchScope && defaultsToEmail(nil, opts.Filter, nil)), opts.GroupBy)
		conditions = append(conditions, searchConds...)
		args = append(args, searchArgs...)
	}

	whereClause := "1=1"
	if len(conditions) > 0 {
		whereClause = strings.Join(conditions, " AND ")
	}

	// Message stats - join with attachment aggregates
	msgQuery := fmt.Sprintf(`
		WITH %s
		SELECT
			COUNT(*) as message_count,
			COALESCE(SUM(CASE WHEN msg.deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0) as active_count,
			COALESCE(SUM(CASE WHEN msg.deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0) as source_deleted_count,
			COALESCE(SUM(CAST(msg.size_estimate AS BIGINT)), 0) as total_size,
			CAST(COALESCE(SUM(att.attachment_count), 0) AS BIGINT) as attachment_count,
			CAST(COALESCE(SUM(att.attachment_size), 0) AS BIGINT) as attachment_size,
			COUNT(DISTINCT msg.source_id) as account_count
		FROM msg
		LEFT JOIN att ON att.message_id = msg.id
		WHERE %s
	`, e.parquetCTEs(), whereClause)

	var attachmentSize sql.NullFloat64
	err = e.db.QueryRowContext(ctx, msgQuery, args...).Scan(
		&stats.MessageCount,
		&stats.ActiveMessageCount,
		&stats.SourceDeletedMessageCount,
		&stats.TotalSize,
		&stats.AttachmentCount,
		&attachmentSize,
		&stats.AccountCount,
	)
	if err != nil {
		return nil, fmt.Errorf("stats query: %w", err)
	}

	if attachmentSize.Valid {
		stats.AttachmentSize = int64(attachmentSize.Float64)
	}

	// Label count from joined tables
	labelQuery := fmt.Sprintf(`
		WITH %s
		SELECT COUNT(DISTINCT lbl.name)
		FROM msg
		JOIN ml ON ml.message_id = msg.id
		JOIN lbl ON lbl.id = ml.label_id
		WHERE %s
	`, e.parquetCTEs(), whereClause)

	if err := e.db.QueryRowContext(ctx, labelQuery, args...).Scan(&stats.LabelCount); err != nil {
		// Non-fatal: label count is informational, but log for debugging
		log.Printf("warning: label count query failed (using 0): %v", err)
		stats.LabelCount = 0
	}

	return stats, nil
}

// ListVirtualAccounts reads the virtual account catalog through the live
// SQLite engine, or returns none when only the Parquet cache is available.
func (e *DuckDBEngine) ListVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.ListVirtualAccounts(ctx)
	}
	return map[int64][]store.VirtualAccount{}, nil
}

// ListAccounts returns accounts from SQLite via DuckDB's sqlite_scan,
// or via direct SQLite connection on platforms without sqlite_scanner.
func (e *DuckDBEngine) ListAccounts(ctx context.Context) ([]AccountInfo, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.ListAccounts(ctx)
	}
	if !e.hasSQLite() {
		return nil, errors.New("ListAccounts requires SQLite: pass sqlitePath to NewDuckDBEngine")
	}

	rows, err := e.db.QueryContext(ctx, `
		SELECT id, source_type, identifier, COALESCE(display_name, ''), last_sync_at
		FROM sqlite_db.sources
		ORDER BY identifier
	`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var accounts []AccountInfo
	for rows.Next() {
		var acc AccountInfo
		var lastSyncAt sql.NullTime
		if err := rows.Scan(&acc.ID, &acc.SourceType, &acc.Identifier, &acc.DisplayName, &lastSyncAt); err != nil {
			return nil, fmt.Errorf("scan account: %w", err)
		}
		if lastSyncAt.Valid {
			syncedAt := lastSyncAt.Time.UTC()
			acc.LastSyncAt = &syncedAt
		}
		accounts = append(accounts, acc)
	}

	return accounts, rows.Err()
}

// ListMessages retrieves messages from Parquet files for fast filtered queries.
// Joins normalized Parquet tables to reconstruct denormalized view.
func (e *DuckDBEngine) ListMessages(ctx context.Context, filter MessageFilter) ([]MessageSummary, error) {
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.ListMessages(ctx, filter)
		}
		return nil, err
	}
	defer release()

	where, args := e.buildFilterConditions(filter)

	// Build ORDER BY
	var orderBy string
	switch filter.Sorting.Field {
	case MessageSortByDate:
		orderBy = "msg.sent_at"
	case MessageSortBySize:
		orderBy = "msg.size_estimate"
	case MessageSortBySubject:
		orderBy = "msg.subject"
	default:
		orderBy = "msg.sent_at"
	}
	if filter.Sorting.Direction == SortDesc {
		orderBy += " DESC"
	} else {
		orderBy += " ASC"
	}
	// Append the unique PK as a tiebreaker so messages sharing the primary
	// sort key (e.g. identical sent_at) get a total, stable order — otherwise
	// LIMIT/OFFSET pagination can drop or duplicate rows across pages. Applied
	// to both the pagination-determining CTE order and the outer in-page order
	// below (both consume this orderBy). [C3]
	orderBy += ", msg.id DESC"

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 500
	}

	// Optimized query structure:
	// 1. filtered_msgs: filter and paginate message IDs first (EXISTS becomes semi-join)
	// 2. msg_sender: only compute sender info for the filtered messages
	// 3. Final SELECT: join filtered messages with sender info
	query := fmt.Sprintf(`
		WITH %s,
		filtered_msgs AS (
			SELECT msg.id
			FROM msg
			WHERE %s
			ORDER BY %s
			LIMIT ? OFFSET ?
		),
		%s
		SELECT
			msg.id,
			CAST(msg.source_id AS BIGINT) as source_id,
			COALESCE(msg.source_message_id, '') as source_message_id,
			COALESCE(msg.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(msg.subject, '') as subject,
			COALESCE(msg.snippet, '') as snippet,
			COALESCE(ms.from_email, ds.from_email, '') as from_email,
			COALESCE(ms.from_name, ds.from_name, '') as from_name,
			COALESCE(ms.from_phone, ds.from_phone, '') as from_phone,
			msg.sent_at,
			COALESCE(msg.size_estimate, 0) as size_estimate,
			COALESCE(msg.has_attachments, false) as has_attachments,
			msg.hidden_text_present,
			COALESCE(msg.attachment_count, 0) as attachment_count,
			msg.deleted_from_source_at,
			COALESCE(msg.message_type, '') as message_type,
			COALESCE(c.title, '') as conv_title
		FROM msg
		JOIN filtered_msgs fm ON fm.id = msg.id
		LEFT JOIN msg_sender ms ON ms.message_id = msg.id
		LEFT JOIN direct_sender ds ON ds.message_id = msg.id
		LEFT JOIN conv c ON c.id = msg.conversation_id
		ORDER BY %s
	`, e.parquetCTEs(), where, orderBy, duckDBSenderCTEs("filtered_msgs"), orderBy)

	args = append(args, limit, filter.Pagination.Offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
			&msg.SourceMessageID,
			&msg.ConversationID,
			&msg.SourceConversationID,
			&msg.Subject,
			&msg.Snippet,
			&msg.FromEmail,
			&msg.FromName,
			&msg.FromPhone,
			&sentAt,
			&msg.SizeEstimate,
			&msg.HasAttachments,
			&msg.HiddenTextPresent,
			&msg.AttachmentCount,
			&deletedAt,
			&msg.MessageType,
			&msg.ConversationTitle,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		results = append(results, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	if len(results) > 0 {
		if err := e.fetchParticipantsForMessages(ctx, results); err != nil {
			return nil, fmt.Errorf("fetch participants: %w", err)
		}
		if err := e.fetchLabelsForMessages(ctx, results); err != nil {
			return nil, fmt.Errorf("fetch labels: %w", err)
		}
	}

	return results, nil
}

func (e *DuckDBEngine) fetchParticipantsForMessages(ctx context.Context, messages []MessageSummary) error {
	if len(messages) == 0 {
		return nil
	}
	if e.sqliteEngine != nil {
		return fetchParticipantsForMessageList(ctx, e.sqliteEngine.db, noopRebind, "", messages)
	}

	ids := make([]any, len(messages))
	placeholders := make([]string, len(messages))
	idToIndex := make(map[int64]int, len(messages))
	for i, msg := range messages {
		ids[i] = msg.ID
		placeholders[i] = "?"
		idToIndex[msg.ID] = i
	}

	rows, err := e.db.QueryContext(ctx, fmt.Sprintf(`
		WITH %s
		SELECT mr.message_id,
		       mr.recipient_type,
		       COALESCE(NULLIF(p.email_address, ''), NULLIF(p.phone_number, ''), '') AS address,
		       %s AS name
		FROM mr
		JOIN p ON p.id = mr.participant_id
		WHERE mr.message_id IN (%s)
		  AND mr.recipient_type IN ('to', 'cc', 'bcc')
		ORDER BY mr.message_id
	`, e.parquetCTEs(), recipientNameExpr("mr", "p"), strings.Join(placeholders, ",")), ids...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var messageID int64
		var recipType, email, name string
		if err := rows.Scan(&messageID, &recipType, &email, &name); err != nil {
			return err
		}
		idx, ok := idToIndex[messageID]
		if !ok {
			continue
		}
		appendSummaryRecipient(&messages[idx], recipType, Address{Email: email, Name: name})
	}

	return rows.Err()
}

// parseLabelsJSON parses JSON array format into string slice.
// We use to_json(labels) in the SQL query to get proper JSON encoding,
// which handles commas, quotes, and special characters in label names.
func parseLabelsJSON(s string) []string {
	if s == "" || s == "[]" || s == "null" {
		return nil
	}
	var labels []string
	if err := json.Unmarshal([]byte(s), &labels); err != nil {
		// Fallback: if JSON parsing fails, return empty
		return nil
	}
	return labels
}

// fetchLabelsForMessages adds labels to message summaries.
// Uses DuckDB's sqlite_scanner when available, otherwise direct SQLite.
func (e *DuckDBEngine) fetchLabelsForMessages(ctx context.Context, messages []MessageSummary) error {
	if len(messages) == 0 {
		return nil
	}

	// Prefer direct SQLite (works on all platforms including Windows)
	if e.sqliteEngine != nil {
		return e.sqliteEngine.fetchLabelsForMessages(ctx, messages)
	}

	if !e.hasSQLite() {
		log.Printf("[warn] fetchLabelsForMessages: no label source available (sqliteEngine=nil, hasSQLiteScanner=false); labels will be empty")
		return nil
	}

	return fetchLabelsForMessageList(ctx, e.db, noopRebind, "sqlite_db.", messages)
}

// GetMessageSummariesByIDs delegates to the SQLite engine — the
// summary lookup is a small handful of indexed queries that gain
// nothing from going through Parquet, and SQLite's plan keeps the
// caller-supplied id order intact.
func (e *DuckDBEngine) GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]MessageSummary, error) {
	if e.sqliteEngine == nil {
		return nil, errors.New("GetMessageSummariesByIDs requires SQLite: pass sqlitePath to NewDuckDBEngine")
	}
	return e.sqliteEngine.GetMessageSummariesByIDs(ctx, ids)
}

// GetMessage retrieves a full message from SQLite.
// Uses direct SQLite connection when available for better BLOB handling.
func (e *DuckDBEngine) GetMessage(ctx context.Context, id int64) (*MessageDetail, error) {
	// Prefer direct SQLite for body/BLOB retrieval
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetMessage(ctx, id)
	}

	// Fall back to sqlite_scan
	if !e.hasSQLite() {
		return nil, errors.New("GetMessage requires SQLite: pass sqlitePath to NewDuckDBEngine")
	}

	return e.getMessageByQuery(ctx, "m.id = ?", id)
}

// GetMessageBySourceID retrieves a message by source ID from SQLite.
// Uses direct SQLite connection when available for better BLOB handling.
func (e *DuckDBEngine) GetMessageBySourceID(ctx context.Context, sourceMessageID string, sourceIDs []int64) (*MessageDetail, error) {
	// Prefer direct SQLite for body/BLOB retrieval
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetMessageBySourceID(ctx, sourceMessageID, sourceIDs)
	}

	// Fall back to sqlite_scan
	if !e.hasSQLite() {
		return nil, errors.New("GetMessageBySourceID requires SQLite: pass sqlitePath to NewDuckDBEngine")
	}

	conditions, args := appendSourceFilter([]string{"m.source_message_id = ?"}, []any{sourceMessageID}, "m.", nil, sourceIDs)
	return e.getMessageByQuery(ctx, strings.Join(conditions, " AND "), args...)
}

// GetAttachment retrieves attachment metadata by ID.
// Attachments live in SQLite, so delegate to the SQLite engine.
func (e *DuckDBEngine) GetAttachment(ctx context.Context, id int64) (*AttachmentInfo, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetAttachment(ctx, id)
	}
	return nil, errors.New("GetAttachment requires SQLite: pass sqliteDB to NewDuckDBEngine")
}

// GetAttachmentsByHash retrieves attachment metadata by content hash.
// Attachments live in SQLite, so delegate to the SQLite engine.
func (e *DuckDBEngine) GetAttachmentsByHash(ctx context.Context, contentHash string) ([]AttachmentInfo, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetAttachmentsByHash(ctx, contentHash)
	}
	return nil, errors.New("GetAttachmentsByHash requires SQLite: pass sqliteDB to NewDuckDBEngine")
}

// GetMessageRaw returns the decompressed raw MIME data for a message.
func (e *DuckDBEngine) GetMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	if e.sqliteDB != nil {
		return getMessageRawShared(ctx, e.sqliteDB, noopRebind, "", id)
	}
	return nil, errors.New("GetMessageRaw requires SQLite: pass sqliteDB to NewDuckDBEngine")
}

func (e *DuckDBEngine) getMessageByQuery(ctx context.Context, whereClause string, args ...any) (*MessageDetail, error) {
	return getMessageByQueryShared(ctx, e.db, noopRebind, func(expr string) string { return "LOWER(" + expr + ")" }, "sqlite_db.", whereClause, args...)
}

// scannerPolicySQL qualifies the canonical archive predicates for DuckDB's
// SQLite attachment. Keep predicates direct: sqlite_scanner cannot reliably
// inline repeated policy CTEs when a source table is empty.
func scannerPolicySQL(expression string) string {
	tables := []string{
		"conversations", "conversation_policy", "sources", "conversation_participants", "account_identities", "participants",
		"participant_identifiers", "participant_contact_observations", "messages",
		"message_recipients", "person_participants", "person_contact_points",
		"participant_contact_observation_conversations", "communication_services",
	}
	replacements := make([]string, 0, len(tables)*4)
	for _, table := range tables {
		replacements = append(replacements, "FROM "+table+" ", "FROM sqlite_db."+table+" ",
			"JOIN "+table+" ", "JOIN sqlite_db."+table+" ")
	}
	return strings.NewReplacer(replacements...).Replace(expression)
}

// Search performs a Gmail-style search query.
// Uses direct SQLite connection for FTS5 support when available,
// falls back to LIKE queries via sqlite_scan otherwise.
func (e *DuckDBEngine) Search(ctx context.Context, q *search.Query, limit, offset int) ([]MessageSummary, error) {
	// Prefer direct SQLite for FTS5 support
	if e.sqliteEngine != nil {
		return e.sqliteEngine.Search(ctx, q, limit, offset)
	}

	if q.HasOR() {
		return nil, errors.New("pipe OR requires a direct SQLite engine")
	}

	// Fall back to sqlite_scan with LIKE queries (no FTS)
	if !e.hasSQLite() {
		return nil, errors.New("Search requires SQLite: pass sqlitePath to NewDuckDBEngine")
	}
	// This fallback fetches labels from Parquet for its results.
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	var conditions []string
	var args []any
	var joins []string

	policyWhere := scannerPolicySQL(store.LexicalMessageWhere("m", q.IncludeCold))
	conditions = append(conditions, searchMessageVisibilityWhere("m", q), policyWhere)

	// Live scanner reads apply the same value eligibility as the SQLite store.
	scannerOwners := func() string { return scannerPolicySQL(store.OwnerParticipantIDsSQL()) }
	scannerEligibility := func(participant, value, kind string) string {
		return scannerPolicySQL(store.SenderEligibility(participant, value, kind))
	}
	for _, address := range q.FromAddrs {
		condition, _, senderArgs := search.SenderLookup(address, func(column string) string { return "LOWER(" + column + ")" }, "sqlite_db.messages", "sqlite_db.message_recipients", "sqlite_db.participants", "m", scannerOwners, scannerEligibility)
		conditions = append(conditions, condition)
		args = append(args, senderArgs...)
	}

	// To filter
	if len(q.ToAddrs) > 0 {
		joins = append(joins, `
			JOIN sqlite_db.message_recipients mr_to ON mr_to.message_id = m.id AND mr_to.recipient_type = 'to'
			JOIN sqlite_db.participants p_to ON p_to.id = mr_to.participant_id
		`)
		placeholders := make([]string, len(q.ToAddrs))
		for i, addr := range q.ToAddrs {
			placeholders[i] = "?"
			args = append(args, addr)
		}
		conditions = append(conditions, fmt.Sprintf("LOWER(p_to.email_address) IN (%s)", strings.Join(placeholders, ",")),
			scannerPolicySQL(store.FullParticipantValueWhere("p_to.id", "'email'", "p_to.email_address")))
	}

	// Label filter
	if len(q.Labels) > 0 {
		joins = append(joins, `
			JOIN sqlite_db.message_labels ml ON ml.message_id = m.id
			JOIN sqlite_db.labels l ON l.id = ml.label_id
		`)
		placeholders := make([]string, len(q.Labels))
		for i, label := range q.Labels {
			placeholders[i] = "?"
			args = append(args, label)
		}
		conditions = append(conditions, fmt.Sprintf("l.name IN (%s)", strings.Join(placeholders, ",")))
	}
	for _, label := range q.ExactLabels {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM sqlite_db.message_labels ml_exact
			JOIN sqlite_db.labels l_exact ON l_exact.id = ml_exact.label_id
			WHERE ml_exact.message_id = m.id AND LOWER(l_exact.name) = LOWER(?)
		)`)
		args = append(args, label)
	}

	// Subject filter (case-insensitive with ILIKE)
	if len(q.SubjectTerms) > 0 {
		for _, term := range q.SubjectTerms {
			conditions = append(conditions, "m.subject ILIKE ?")
			args = append(args, "%"+term+"%")
		}
	}

	// List-Id filters use literal, case-insensitive substring matching.
	// Keep one predicate per term so repeated list: operators are ANDed.
	for _, listID := range q.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, "m.list_id ILIKE ? ESCAPE '\\'")
		args = append(args, "%"+escapeSQLiteLike(listID)+"%")
	}
	// account: and received: match the derived account projection.
	if accountConditions, accountArgs := search.AccountConditions(q, "m"); len(accountConditions) > 0 {
		conditions = append(conditions, accountConditions...)
		args = append(args, accountArgs...)
	}
	conditions, args = appendAccountScopeConditions(conditions, args, q.AccountScopes, "m")
	for _, filename := range q.Filenames {
		conditions = append(conditions, `EXISTS (SELECT 1 FROM sqlite_db.attachments fa WHERE fa.message_id = m.id AND fa.filename ILIKE ? ESCAPE '\')`)
		args = append(args, "%"+escapeILIKE(filename)+"%")
	}

	if len(q.MessageTypes) > 0 {
		condition, conditionArgs := duckDBMessageTypeCondition("m", q.MessageTypes)
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}

	// Has attachment filter
	if q.HasAttachment != nil && *q.HasAttachment {
		conditions = append(conditions, "m.has_attachments = 1")
	}

	// Date range filters
	if q.AfterDate != nil {
		conditions = append(conditions, "m.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.AfterDate))
	}
	if q.BeforeDate != nil {
		conditions = append(conditions, "m.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.BeforeDate))
	}

	// Size filters
	if q.LargerThan != nil {
		conditions = append(conditions, "m.size_estimate > ?")
		args = append(args, *q.LargerThan)
	}
	if q.SmallerThan != nil {
		conditions = append(conditions, "m.size_estimate < ?")
		args = append(args, *q.SmallerThan)
	}

	// Full-text search: use ILIKE fallback (FTS5 not available via sqlite_scan)
	// Only search subject/snippet; body is in separate table, use FTS for body search
	if len(q.TextTerms) > 0 {
		for _, term := range q.TextTerms {
			likeTerm := "%" + term + "%"
			conditions = append(conditions, "(m.subject ILIKE ? OR m.snippet ILIKE ?)")
			args = append(args, likeTerm, likeTerm)
		}
	}

	// Account filter
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, q.AccountIDs)
	conditions, args = appendConversationFilter(
		conditions, args, "m.conversation_id", q.ConversationIDs,
	)

	// Excluded criteria (-word, -op:value) for sqlite_scan fallback.
	if !q.Exclude.IsEmpty() {
		excl := q.Exclude
		for _, address := range excl.FromAddrs {
			condition, _, senderArgs := search.SenderLookup(address, func(column string) string { return "LOWER(" + column + ")" }, "sqlite_db.messages", "sqlite_db.message_recipients", "sqlite_db.participants", "m", scannerOwners, scannerEligibility)
			conditions = append(conditions, "NOT ("+condition+")")
			args = append(args, senderArgs...)
		}
		for _, group := range []struct {
			role  string
			addrs []string
		}{{"to", excl.ToAddrs}, {"cc", excl.CcAddrs}, {"bcc", excl.BccAddrs}} {
			for _, addr := range group.addrs {
				lower := strings.ToLower(addr)
				if strings.HasPrefix(lower, "@") {
					conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
						SELECT 1 FROM sqlite_db.message_recipients mr_ex
						JOIN sqlite_db.participants p_ex ON p_ex.id = mr_ex.participant_id
						WHERE mr_ex.message_id = m.id
						  AND mr_ex.recipient_type = '%s'
						  AND LOWER(p_ex.email_address) LIKE ? ESCAPE '\'
						  AND %s
					)`, group.role, scannerPolicySQL(store.FullParticipantValueWhere("p_ex.id", "'email'", "p_ex.email_address"))))
					args = append(args, "%"+escapeILIKE(lower))
				} else {
					conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
						SELECT 1 FROM sqlite_db.message_recipients mr_ex
						JOIN sqlite_db.participants p_ex ON p_ex.id = mr_ex.participant_id
						WHERE mr_ex.message_id = m.id
						  AND mr_ex.recipient_type = '%s'
						  AND ((LOWER(p_ex.email_address) = ? AND %s) OR (p_ex.phone_number = ? AND %s))
					)`, group.role, scannerPolicySQL(store.FullParticipantValueWhere("p_ex.id", "'email'", "p_ex.email_address")), scannerPolicySQL(store.FullParticipantValueWhere("p_ex.id", "'phone'", "p_ex.phone_number"))))
					args = append(args, lower, lower)
				}
			}
		}
		for _, label := range excl.Labels {
			conditions = append(conditions, `NOT EXISTS (
				SELECT 1 FROM sqlite_db.message_labels ml_ex
				JOIN sqlite_db.labels l_ex ON l_ex.id = ml_ex.label_id
				WHERE ml_ex.message_id = m.id AND l_ex.name ILIKE ? ESCAPE '\'
			)`)
			args = append(args, "%"+escapeILIKE(label)+"%")
		}
		for _, term := range excl.SubjectTerms {
			conditions = append(conditions, `NOT (COALESCE(m.subject, '') ILIKE ? ESCAPE '\')`)
			args = append(args, "%"+escapeILIKE(term)+"%")
		}
		for _, listID := range excl.ListIDs {
			if strings.TrimSpace(listID) == "" {
				continue
			}
			conditions = append(conditions, `NOT (COALESCE(m.list_id, '') ILIKE ? ESCAPE '\')`)
			args = append(args, "%"+escapeILIKE(listID)+"%")
		}
		if exclAccountConds, exclAccountArgs := search.ExcludedAccountConditions(q, "m"); len(exclAccountConds) > 0 {
			conditions = append(conditions, exclAccountConds...)
			args = append(args, exclAccountArgs...)
		}
		for _, filename := range excl.Filenames {
			conditions = append(conditions, `NOT EXISTS (SELECT 1 FROM sqlite_db.attachments fa WHERE fa.message_id = m.id AND fa.filename ILIKE ? ESCAPE '\')`)
			args = append(args, "%"+escapeILIKE(filename)+"%")
		}
		if len(excl.MessageTypes) > 0 {
			condition, conditionArgs := duckDBMessageTypeCondition("m", excl.MessageTypes)
			if condition != "" {
				conditions = append(conditions, "NOT COALESCE("+condition+", FALSE)")
				args = append(args, conditionArgs...)
			}
		}
		if excl.HasAttachment != nil && *excl.HasAttachment {
			conditions = append(conditions, "COALESCE(TRY_CAST(m.has_attachments AS BOOLEAN), false) = false")
		}
		if excl.AfterDate != nil {
			conditions = append(conditions, "(m.sent_at IS NULL OR m.sent_at < CAST(? AS TIMESTAMP))")
			args = append(args, duckDBDateParam(*excl.AfterDate))
		}
		if excl.BeforeDate != nil {
			conditions = append(conditions, "(m.sent_at IS NULL OR m.sent_at >= CAST(? AS TIMESTAMP))")
			args = append(args, duckDBDateParam(*excl.BeforeDate))
		}
		if excl.LargerThan != nil {
			conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate <= ?)")
			args = append(args, *excl.LargerThan)
		}
		if excl.SmallerThan != nil {
			conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate >= ?)")
			args = append(args, *excl.SmallerThan)
		}
		if len(excl.ConversationIDs) > 0 {
			placeholders := make([]string, len(excl.ConversationIDs))
			for i, id := range excl.ConversationIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			conditions = append(conditions, "(m.conversation_id IS NULL OR m.conversation_id NOT IN ("+strings.Join(placeholders, ",")+"))")
		}
		for _, term := range excl.TextTerms {
			likeTerm := "%" + escapeILIKE(term) + "%"
			conditions = append(conditions, `NOT (COALESCE(m.subject, '') ILIKE ? ESCAPE '\' OR COALESCE(m.snippet, '') ILIKE ? ESCAPE '\')`)
			args = append(args, likeTerm, likeTerm)
		}
	}

	if limit == 0 {
		limit = 100
	}

	query := fmt.Sprintf(`
		SELECT DISTINCT
			m.id,
			CAST(m.source_id AS BIGINT) as source_id,
			m.source_message_id,
			m.conversation_id,
			COALESCE(conv.source_conversation_id, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.snippet, ''),
			%s,
			%s,
			m.sent_at,
			COALESCE(m.size_estimate, 0),
			m.has_attachments,
			m.hidden_text_present,
			m.attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, '')
		FROM sqlite_db.messages m
		LEFT JOIN sqlite_db.message_recipients mr_sender ON mr_sender.message_id = m.id AND mr_sender.recipient_type = 'from'
		LEFT JOIN sqlite_db.participants p_sender ON p_sender.id = mr_sender.participant_id
		LEFT JOIN sqlite_db.conversations conv ON conv.id = m.conversation_id
		%s
		WHERE %s
		ORDER BY m.sent_at DESC
		LIMIT ? OFFSET ?
	`, "COALESCE(CASE WHEN mr_sender.is_relayed THEN NULLIF(mr_sender.email_address, '') END, NULLIF("+scannerPolicySQL(eligibleParticipantEmailExpr("p_sender"))+", ''), '')",
		scannerPolicySQL(eligibleRecipientNameExpr("mr_sender", "p_sender")),
		strings.Join(joins, "\n"), strings.Join(conditions, " AND "))

	args = append(args, limit, offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
			&msg.SourceMessageID,
			&msg.ConversationID,
			&msg.SourceConversationID,
			&msg.Subject,
			&msg.Snippet,
			&msg.FromEmail,
			&msg.FromName,
			&sentAt,
			&msg.SizeEstimate,
			&msg.HasAttachments,
			&msg.HiddenTextPresent,
			&msg.AttachmentCount,
			&deletedAt,
			&msg.MessageType,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		results = append(results, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	// Fetch labels for results
	if len(results) > 0 {
		if err := e.fetchLabelsForMessages(ctx, results); err != nil {
			return nil, fmt.Errorf("fetch labels: %w", err)
		}
	}

	return results, nil
}

// SearchDeep delegates complete filtered full-text search to the direct
// transactional engine. The Parquet cache does not contain message bodies.
func (e *DuckDBEngine) SearchDeep(
	ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int,
) ([]MessageSummary, error) {
	if e.sqliteEngine == nil {
		return nil, errors.New("SearchDeep requires a direct SQLite engine")
	}
	return e.sqliteEngine.SearchDeep(ctx, q, filter, limit, offset)
}

// SearchDeepWithStats delegates to SQLite because the Parquet cache does not
// contain message bodies.
func (e *DuckDBEngine) SearchDeepWithStats(
	ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int,
) (*SearchFastResult, error) {
	if e.sqliteEngine == nil {
		return nil, errors.New("SearchDeepWithStats requires a direct SQLite engine")
	}
	return e.sqliteEngine.SearchDeepWithStats(ctx, q, filter, limit, offset)
}

// SearchMessageBodies delegates to the direct SQLite engine so FTS5 can scope
// MATCH to the indexed body column. The sqlite_scanner fallback is
// intentionally unsupported: exact body search must never scan message_bodies.
func (e *DuckDBEngine) SearchMessageBodies(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	if e.sqliteEngine == nil {
		return nil, fmt.Errorf("%w: a direct SQLite engine is required; reopen the query engine with a SQLite connection", ErrMessageBodySearchUnavailable)
	}
	return e.sqliteEngine.SearchMessageBodies(ctx, q, limit, offset)
}

// SearchByDomains returns message summaries for the given sender domains.
// It delegates to SQLite because domain search needs JOINs across
// participants and message_recipients that the Parquet cache doesn't carry.
func (e *DuckDBEngine) SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (DomainSearchResult, error) {
	// Delegate to SQLite — domain search requires JOINs across participants
	// and message_recipients which are not available in the Parquet cache.
	if e.sqliteEngine != nil {
		return e.sqliteEngine.SearchByDomains(ctx, domains, after, before, limit, offset, sourceIDs)
	}
	return DomainSearchResult{}, errors.New("SearchByDomains requires SQLite engine (participant data not in Parquet cache)")
}

func (e *DuckDBEngine) GetDeletionTargetsByFilter(ctx context.Context, filter MessageFilter) ([]DeletionTarget, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetDeletionTargetsByFilter(ctx, filter)
	}

	// Fall back to Parquet if no SQLite engine available (shouldn't happen in practice)
	if e.analyticsDir == "" {
		return nil, errors.New("GetDeletionTargetsByFilter requires SQLite or Parquet data")
	}
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	// This surface feeds remote-deletion staging, so it always excludes
	// source-deleted messages. Reuse the complete Parquet filter rather than
	// maintaining a second, partial copy for the fallback path.
	filter.HideDeletedFromSource = true
	where, args := e.buildFilterConditions(filter)
	where += " AND NOT msg.archive_only"

	// Build query — JOIN src to scope to deletable sources authoritatively.
	query := fmt.Sprintf(`
		WITH %s
		SELECT msg.id, msg.source_id, COALESCE(src.source_type, 'gmail'), src.account_email, msg.source_message_id
		FROM msg
		JOIN src ON src.id = msg.source_id AND COALESCE(src.source_type, 'gmail') IN `+deletableSourceTypesSQL+`
		WHERE %s
		ORDER BY msg.sent_at DESC, msg.id DESC
	`, e.parquetCTEs(), where)

	// Only add LIMIT if explicitly set (0 means no limit)
	if filter.Pagination.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Pagination.Limit)
	}

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return collectDeletionTargets(rows)
}

func (e *DuckDBEngine) GetDeletionTargetsBySearch(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
) ([]DeletionTarget, error) {
	// Search deletion eligibility is authoritative transactional state. The
	// daemon opens DuckDB with this direct SQLite engine in normal operation.
	if e.sqliteEngine == nil {
		return nil, errors.New("GetDeletionTargetsBySearch requires a direct SQLite engine")
	}
	return e.sqliteEngine.GetDeletionTargetsBySearch(ctx, searchQuery, filter, mode)
}

// GetDeletionTargetsBySearchBounded uses DuckDB's metadata search so MCP
// staging matches the visible Parquet result set, then hydrates those IDs from
// authoritative SQLite deletion state. Deep searches already require SQLite.
func (e *DuckDBEngine) GetDeletionTargetsBySearchBounded(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
	maxResults int,
) ([]DeletionTarget, int, error) {
	if e.sqliteEngine == nil {
		return nil, 0, errors.New("bounded deletion search requires authoritative SQLite state")
	}
	return resolveBoundedDeletionTargets(
		ctx, searchQuery, filter, mode, maxResults,
		e.SearchFast, e.SearchDeep, e.sqliteEngine,
	)
}

// GetDeletionTargetsByAggregateSearch resolves the complete aggregate scope
// against authoritative SQLite state.
func (e *DuckDBEngine) GetDeletionTargetsByAggregateSearch(
	ctx context.Context,
	searchQuery string,
	filter MessageFilter,
	groupBy ViewType,
	key string,
) ([]DeletionTarget, error) {
	if e.sqliteEngine == nil {
		return nil, errors.New("GetDeletionTargetsByAggregateSearch requires a direct SQLite engine")
	}
	return e.sqliteEngine.GetDeletionTargetsByAggregateSearch(ctx, searchQuery, filter, groupBy, key)
}

func (e *DuckDBEngine) GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.GetDeletionTargetsByMessageIDs(ctx, ids)
	}
	if e.analyticsDir == "" {
		return nil, errors.New("GetDeletionTargetsByMessageIDs requires SQLite or Parquet data")
	}
	if len(ids) == 0 {
		return nil, nil
	}
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return deletionTargetsByMessageIDsChunked(ctx, ids, e.deletionTargetsForMessageIDChunk)
}

func (e *DuckDBEngine) deletionTargetsForMessageIDChunk(ctx context.Context, ids []int64) ([]deletionTargetRow, error) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf(`
		WITH %s
		SELECT msg.id, msg.source_id, COALESCE(src.source_type, 'gmail'), src.account_email,
		       msg.source_message_id, msg.sent_at
		FROM msg
		JOIN src ON src.id = msg.source_id AND COALESCE(src.source_type, 'gmail') IN `+deletableSourceTypesSQL+`
		       WHERE %s AND %s AND NOT msg.archive_only AND COALESCE(msg.source_message_id, '') <> '' AND msg.id IN (%s)
	`, e.archivalParquetCTEs(), store.LiveMessagesWhere("msg", true), emailOnlyFilterMsg, strings.Join(placeholders, ","))
	rows, err := e.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets by message ids: %w", err)
	}
	return collectDeletionTargetRows(rows)
}

// RequiredParquetDirs lists the analytics subdirectories that must each
// contain at least one .parquet file for the cache to be considered complete.
// Shared between the cache builder, TUI, and MCP startup paths.
var RequiredParquetDirs = []string{
	"mailbox_state",
	datasetMessages,
	"sources",
	datasetParticipants,
	datasetParticipantIdentifiers,
	"message_recipients",
	"labels",
	"message_labels",
	"attachments",
	datasetConversations,
	datasetConversationParticipants,
	datasetOwnerParticipants,
	datasetParticipantClusters,
	datasetPersonDisplayNames,
	identityindex.DatasetActivity,
	identityindex.DatasetPeople,
	identityindex.DatasetDomains,
	identityindex.DatasetExploreGroupTotals,
	identityindex.DatasetDomainMembers,
	identityindex.DatasetRelationshipDaily,
	identityindex.DatasetLogicalContributions,
	identityindex.DatasetTemperatureContributions,
	identityindex.DatasetMeetingGroups,
}

// OptionalParquetDirs are published by current builders but may be absent
// from older caches and fixtures; their views fall back to an empty schema.
var OptionalParquetDirs = []string{datasetMessageRecords}

// duckDBSenderCTEs reconstructs sender fields, optionally for a set of message IDs.
func duckDBSenderCTEs(scope string) string {
	recipientScope, directScope := "", ""
	if scope != "" {
		recipientScope = " AND mr.message_id IN (SELECT id FROM " + scope + ")"
		directScope = " AND msg.id IN (SELECT id FROM " + scope + ")"
	}
	return `msg_sender AS (
			SELECT mr.message_id,
				   FIRST(` + identityindex.SenderAddressExpr("mr", "p") + `) as from_email,
				   FIRST(` + recipientNameExpr("mr", "p") + `) as from_name,
				   FIRST(COALESCE(p.phone_number, '')) as from_phone
			FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'from'` + recipientScope + `
			GROUP BY mr.message_id
		),
		direct_sender AS (
			SELECT msg.id as message_id,
				   COALESCE(p.email_address, '') as from_email,
				   ` + directSenderNameExpr() + ` as from_name,
				   COALESCE(p.phone_number, '') as from_phone
			FROM msg
			JOIN p ON p.id = msg.sender_id
			WHERE msg.sender_id IS NOT NULL` + directScope + `
			  AND msg.id NOT IN (SELECT message_id FROM msg_sender)
		)`
}

// fastSearchPublication checks whether message visibility changed after publication.
func (e *DuckDBEngine) fastSearchPublication(ctx context.Context) (CacheSyncState, bool, error) {
	if e.analyticsDir == "" {
		return CacheSyncState{}, false, nil
	}
	state, err := ReadCacheSyncState(e.analyticsDir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errInvalidCacheState) {
		return state, false, &CacheUnavailableError{Readiness: CacheInterrupted}
	}
	if err != nil {
		return state, false, fmt.Errorf("read search cache revision: %w", err)
	}
	if e.policyStore == nil {
		return state, false, nil
	}
	invalid, err := e.policyStore.CachedMessageFactsInvalidated(ctx, state.LastRelatedChangeSeq)
	if err != nil {
		return state, false, err
	}
	if invalid && e.sqliteEngine == nil {
		return state, false, &CacheUnavailableError{Readiness: CacheDrifted}
	}
	return state, invalid, nil
}

// SearchFast searches message metadata in Parquet files (no body text).
// This is much faster than FTS search for large archives.
// Searches subject, snippet, and sender/recipient metadata (case-insensitive).
func (e *DuckDBEngine) SearchFast(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error) {
	// Explicit cold lexical access uses authoritative transactional rows, before cache admission.
	if q.IncludeCold && e.sqliteEngine != nil {
		return e.sqliteEngine.SearchFast(ctx, q, filter, limit, offset)
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	_, invalid, err := e.fastSearchPublication(ctx)
	if err != nil {
		release()
		return nil, err
	}
	if invalid {
		release()
		return e.sqliteEngine.SearchFast(ctx, q, filter, limit, offset)
	}
	defer release()

	conditions, args := e.buildSearchConditions(q, filter)

	if limit == 0 {
		limit = 100
	}

	// Query with JOINs to reconstruct denormalized view
	query := fmt.Sprintf(`
		WITH %s,
		msg_labels AS (
			SELECT ml.message_id, LIST(lbl.name ORDER BY lbl.name) as labels
			FROM ml
			JOIN lbl ON lbl.id = ml.label_id
			GROUP BY ml.message_id
		),
		msg_sender AS (
			SELECT mr.message_id,
				   FIRST(`+identityindex.SenderAddressExpr("mr", "p")+`) as from_email,
				   FIRST(`+recipientNameExpr("mr", "p")+`) as from_name,
				   FIRST(COALESCE(p.phone_number, '')) as from_phone
			FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'from'
			GROUP BY mr.message_id
		),
		direct_sender AS (
			SELECT msg.id as message_id,
				   COALESCE(p.email_address, '') as from_email,
				   `+directSenderNameExpr()+` as from_name,
				   COALESCE(p.phone_number, '') as from_phone
			FROM msg
			JOIN p ON p.id = msg.sender_id
			WHERE msg.sender_id IS NOT NULL
			  AND msg.id NOT IN (SELECT message_id FROM msg_sender)
		)
		SELECT
			COALESCE(msg.id, 0) as id,
			CAST(msg.source_id AS BIGINT) as source_id,
			COALESCE(msg.source_message_id, '') as source_message_id,
			COALESCE(msg.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(msg.subject, '') as subject,
			COALESCE(msg.snippet, '') as snippet,
			COALESCE(ms.from_email, ds.from_email, '') as from_email,
			COALESCE(ms.from_name, ds.from_name, '') as from_name,
			COALESCE(ms.from_phone, ds.from_phone, '') as from_phone,
			msg.sent_at,
			COALESCE(msg.size_estimate, 0) as size_estimate,
			COALESCE(msg.has_attachments, false) as has_attachments,
			msg.hidden_text_present,
			msg.attachment_count as attachment_count,
			CAST(COALESCE(to_json(mlbl.labels), '[]') AS VARCHAR) as labels,
			msg.deleted_from_source_at,
			COALESCE(msg.message_type, '') as message_type,
			COALESCE(c.title, '') as conv_title
		FROM msg
		LEFT JOIN msg_sender ms ON ms.message_id = msg.id
		LEFT JOIN direct_sender ds ON ds.message_id = msg.id
		LEFT JOIN msg_labels mlbl ON mlbl.message_id = msg.id
		LEFT JOIN conv c ON c.id = msg.conversation_id
		WHERE %s
		ORDER BY msg.sent_at DESC, msg.id DESC
		LIMIT ? OFFSET ?
	`, e.parquetCTEsWithCold(q.IncludeCold), strings.Join(conditions, " AND "))

	args = append(args, limit, offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search fast: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		var labelsJSON string
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
			&msg.SourceMessageID,
			&msg.ConversationID,
			&msg.SourceConversationID,
			&msg.Subject,
			&msg.Snippet,
			&msg.FromEmail,
			&msg.FromName,
			&msg.FromPhone,
			&sentAt,
			&msg.SizeEstimate,
			&msg.HasAttachments,
			&msg.HiddenTextPresent,
			&msg.AttachmentCount,
			&labelsJSON,
			&deletedAt,
			&msg.MessageType,
			&msg.ConversationTitle,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		// Parse labels from JSON array format
		msg.Labels = parseLabelsJSON(labelsJSON)
		results = append(results, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	return results, nil
}

// SearchFastCount returns the total count of messages matching a search query.
// This is used for pagination UI to show "N of M results".
func (e *DuckDBEngine) SearchFastCount(ctx context.Context, q *search.Query, filter MessageFilter) (int64, error) {
	// Explicit cold lexical access uses authoritative transactional rows, before cache admission.
	if q.IncludeCold && e.sqliteEngine != nil {
		return e.sqliteEngine.SearchFastCount(ctx, q, filter)
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return 0, err
	}
	_, invalid, err := e.fastSearchPublication(ctx)
	if err != nil {
		release()
		return 0, err
	}
	if invalid {
		release()
		return e.sqliteEngine.SearchFastCount(ctx, q, filter)
	}
	defer release()

	conditions, args := e.buildSearchConditions(q, filter)

	// Count with JOINs for filters that need them
	query := fmt.Sprintf(`
		WITH %s,
		msg_sender AS (
			SELECT mr.message_id,
				   FIRST(`+identityindex.SenderAddressExpr("mr", "p")+`) as from_email,
				   FIRST(`+recipientNameExpr("mr", "p")+`) as from_name,
				   FIRST(COALESCE(p.phone_number, '')) as from_phone
			FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'from'
			GROUP BY mr.message_id
		),
		direct_sender AS (
			SELECT msg.id as message_id,
				   COALESCE(p.email_address, '') as from_email,
				   `+directSenderNameExpr()+` as from_name,
				   COALESCE(p.phone_number, '') as from_phone
			FROM msg
			JOIN p ON p.id = msg.sender_id
			WHERE msg.sender_id IS NOT NULL
			  AND msg.id NOT IN (SELECT message_id FROM msg_sender)
		)
		SELECT COUNT(*) as cnt
		FROM msg
		LEFT JOIN msg_sender ms ON ms.message_id = msg.id
		LEFT JOIN direct_sender ds ON ds.message_id = msg.id
		WHERE %s
	`, e.parquetCTEsWithCold(q.IncludeCold), strings.Join(conditions, " AND "))

	var count int64
	if err := e.db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("search fast count: %w", err)
	}
	return count, nil
}

// searchCacheKeyFor builds a deterministic cache key from search conditions,
// args, and the Parquet cache fingerprint. Same query+filter over the same
// analytics cache always produces the same key. Uses JSON encoding to avoid
// ambiguity from delimiter collisions (e.g. args containing commas or pipes).
func searchCacheKeyFor(conditions []string, args []any, cacheFP string) string {
	// JSON marshaling is unambiguous: each element is quoted/escaped independently.
	// Errors are impossible for string/int/float/bool args, but fall back to fmt.
	key := struct {
		C  []string `json:"c"`
		A  []any    `json:"a"`
		FP string   `json:"fp"`
	}{conditions, args, cacheFP}
	b, err := json.Marshal(key, json.Deterministic(true))
	if err != nil {
		// Fallback: should never happen with the types buildSearchConditions produces.
		return fmt.Sprintf("%v#%v#%s", conditions, args, cacheFP)
	}
	return string(b)
}

// dropSearchCache drops the cached temp table and clears all cache fields.
// Uses context.Background() so cleanup succeeds even if the caller's context
// is canceled (avoiding leaked temp tables on the single DuckDB connection).
// Caller must hold e.searchCacheMu.
func (e *DuckDBEngine) dropSearchCache() {
	if e.searchCacheTable != "" {
		_, _ = e.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+e.searchCacheTable)
	}
	e.searchCacheKey = ""
	e.searchCacheTable = ""
	e.searchCacheCount = 0
	e.searchCacheStats = nil
}

// searchPageFromCache executes Phase 3 (paginated results) from the cached temp table.
// Returns a SearchFastResult with cached count and stats.
func (e *DuckDBEngine) searchPageFromCache(ctx context.Context, limit, offset int, includeStats, includeCold bool) (*SearchFastResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 {
		result := &SearchFastResult{TotalCount: e.searchCacheCount}
		if includeStats && e.searchCacheStats != nil {
			stats := *e.searchCacheStats
			result.Stats = &stats
		}
		return result, nil
	}
	pageQuery := fmt.Sprintf(`
		WITH %s,
		page AS (
			SELECT sm.id FROM %s sm
			ORDER BY sm.sent_at DESC, sm.id DESC
			LIMIT ? OFFSET ?
		),
		msg_labels AS (
			SELECT ml.message_id, LIST(lbl.name ORDER BY lbl.name) as labels
			FROM ml
			JOIN lbl ON lbl.id = ml.label_id
			WHERE ml.message_id IN (SELECT id FROM page)
			GROUP BY ml.message_id
		),
		%s
		SELECT
			sm.id,
			CAST(sm.source_id AS BIGINT) as source_id,
			sm.source_message_id,
			sm.conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			sm.subject,
			sm.snippet,
			COALESCE(ms.from_email, ds.from_email, ''),
			COALESCE(ms.from_name, ds.from_name, ''),
			COALESCE(ms.from_phone, ds.from_phone, ''),
			sm.sent_at,
			sm.size_estimate,
			sm.has_attachments,
			sm.hidden_text_present,
			sm.attachment_count,
			CAST(COALESCE(to_json(mlbl.labels), '[]') AS VARCHAR) as labels,
			sm.deleted_from_source_at,
			COALESCE(sm.message_type, '') as message_type,
			COALESCE(c.title, '') as conv_title
		FROM %s sm
		JOIN page p ON p.id = sm.id
		LEFT JOIN msg_sender ms ON ms.message_id = sm.id
		LEFT JOIN direct_sender ds ON ds.message_id = sm.id
		LEFT JOIN msg_labels mlbl ON mlbl.message_id = sm.id
		LEFT JOIN conv c ON c.id = sm.conversation_id
		ORDER BY sm.sent_at DESC, sm.id DESC
	`, e.parquetCTEsWithCold(includeCold), e.searchCacheTable, duckDBSenderCTEs("page"), e.searchCacheTable)

	rows, err := e.db.QueryContext(ctx, pageQuery, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("search fast page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// Return a copy of cached stats to prevent callers from mutating the cache
	var statsCopy *TotalStats
	if includeStats && e.searchCacheStats != nil {
		tmp := *e.searchCacheStats
		statsCopy = &tmp
	}

	result := &SearchFastResult{
		TotalCount: e.searchCacheCount,
		Stats:      statsCopy,
	}

	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		var labelsJSON string
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
			&msg.SourceMessageID,
			&msg.ConversationID,
			&msg.SourceConversationID,
			&msg.Subject,
			&msg.Snippet,
			&msg.FromEmail,
			&msg.FromName,
			&msg.FromPhone,
			&sentAt,
			&msg.SizeEstimate,
			&msg.HasAttachments,
			&msg.HiddenTextPresent,
			&msg.AttachmentCount,
			&labelsJSON,
			&deletedAt,
			&msg.MessageType,
			&msg.ConversationTitle,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		msg.Labels = parseLabelsJSON(labelsJSON)
		result.Messages = append(result.Messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	return result, nil
}

// computeSearchStats computes stats (Phase 4) from the cached temp table.
// Returns nil stats on failure (best-effort).
func (e *DuckDBEngine) computeSearchStats(ctx context.Context) *TotalStats {
	msgStatsQuery := fmt.Sprintf(`
		WITH %s
		SELECT
			COUNT(*) as message_count,
			COALESCE(SUM(CASE WHEN sm.deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0) as active_count,
			COALESCE(SUM(CASE WHEN sm.deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0) as source_deleted_count,
			COALESCE(SUM(sm.size_estimate), 0) as total_size,
			CAST(COALESCE(SUM(att.attachment_count), 0) AS BIGINT) as attachment_count,
			CAST(COALESCE(SUM(att.attachment_size), 0) AS BIGINT) as attachment_size,
			COUNT(DISTINCT sm.source_id) as account_count
		FROM %s sm
		LEFT JOIN att ON att.message_id = sm.id
	`, e.parquetCTEs(), e.searchCacheTable)

	stats := &TotalStats{}
	var attachmentSize sql.NullFloat64
	if err := e.db.QueryRowContext(ctx, msgStatsQuery).Scan(
		&stats.MessageCount,
		&stats.ActiveMessageCount,
		&stats.SourceDeletedMessageCount,
		&stats.TotalSize,
		&stats.AttachmentCount,
		&attachmentSize,
		&stats.AccountCount,
	); err != nil {
		log.Printf("warning: search stats query failed (stats will be nil): %v", err)
		return nil
	}
	if attachmentSize.Valid {
		stats.AttachmentSize = int64(attachmentSize.Float64)
	}

	// Label count — only ml/lbl Parquet tables needed.
	labelStatsQuery := fmt.Sprintf(`
		WITH %s
		SELECT COUNT(DISTINCT lbl.name)
		FROM %s sm
		JOIN ml ON ml.message_id = sm.id
		JOIN lbl ON lbl.id = ml.label_id
	`, e.parquetCTEs(), e.searchCacheTable)

	if err := e.db.QueryRowContext(ctx, labelStatsQuery).Scan(&stats.LabelCount); err != nil {
		log.Printf("warning: search label count query failed (using 0): %v", err)
		stats.LabelCount = 0
	}

	return stats
}

// SearchFastWithStats performs a single-scan fast search with temp table materialization.
// It denormalizes matching messages into a temp table using one
// Parquet scan, then reuses the in-memory temp table for count, pagination, and stats
// — avoiding repeated scans for matching messages. Labels and sender fields
// are loaded for the returned page.
//
// The temp table is cached internally: if the same search conditions+args are
// requested again (e.g. pagination), the Parquet scan is skipped and the page
// is served directly from the cached temp table. A new search invalidates the
// old cache.
func (e *DuckDBEngine) SearchFastWithStats(ctx context.Context, q *search.Query, queryStr string,
	filter MessageFilter, statsGroupBy ViewType, limit, offset int) (*SearchFastResult, error) {
	// Explicit cold lexical access uses authoritative transactional rows, before cache admission.
	if q.IncludeCold && e.sqliteEngine != nil {
		return e.sqliteEngine.SearchFastWithStats(ctx, q, queryStr, filter, statsGroupBy, limit, offset)
	}

	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.SearchFastWithStats(ctx, q, queryStr, filter, statsGroupBy, limit, offset)
		}
		return nil, err
	}
	state, invalid, err := e.fastSearchPublication(ctx)
	if err != nil {
		release()
		return nil, err
	}
	if invalid {
		release()
		return e.sqliteEngine.SearchFastWithStats(ctx, q, queryStr, filter, statsGroupBy, limit, offset)
	}
	defer release()

	conditions, args := e.buildSearchConditions(q, filter)

	includeStats := statsGroupBy != ViewNoStats

	e.searchCacheMu.Lock()
	defer e.searchCacheMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Check cache: same conditions+args+Parquet fingerprint means same search,
	// serve from cached table. The fingerprint was refreshed when the query
	// slot acquired the cache read lock, and the lock is held until release,
	// so it decides whether the already materialized temp table still
	// represents the current Parquet data.
	if e.analyticsDir == "" {
		return nil, &CacheUnavailableError{Readiness: CacheInterrupted}
	}
	cacheKey := searchCacheKeyFor(conditions, args, e.currentCacheFingerprint()+"|"+state.Revision())
	if cacheKey == e.searchCacheKey && e.searchCacheTable != "" {
		// Retry stats if a previous attempt failed (transient error).
		if includeStats && e.searchCacheStats == nil {
			stats := e.computeSearchStats(ctx)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			e.searchCacheStats = stats
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return e.searchPageFromCache(ctx, limit, offset, includeStats, q.IncludeCold)
	}

	// Cache miss — drop old cache and materialize fresh.
	e.dropSearchCache()

	// Unique temp table name to avoid concurrent collisions.
	seq := e.tempTableSeq.Add(1)
	tempTable := fmt.Sprintf("_search_matches_%d", seq)

	senderCTEs, senderJoins := "", ""
	if q.HasAnyTextTerms() {
		senderCTEs = "," + duckDBSenderCTEs("")
		senderJoins = "LEFT JOIN msg_sender ms ON ms.message_id = msg.id LEFT JOIN direct_sender ds ON ds.message_id = msg.id"
	}

	// Phase 1: Materialize matching messages into temp table (single Parquet scan).
	// Text searches join sender fields only to evaluate their conditions.
	materializeQuery := fmt.Sprintf(`
		CREATE TEMP TABLE %s AS
		WITH %s%s
		SELECT
			msg.id,
			COALESCE(msg.source_message_id, '') as source_message_id,
			COALESCE(msg.conversation_id, 0) as conversation_id,
			COALESCE(msg.subject, '') as subject,
			COALESCE(msg.snippet, '') as snippet,
			msg.sent_at,
			COALESCE(CAST(msg.size_estimate AS BIGINT), 0) as size_estimate,
			COALESCE(msg.has_attachments, false) as has_attachments,
			msg.hidden_text_present,
			msg.attachment_count as attachment_count,
			msg.deleted_from_source_at,
			CAST(msg.source_id AS BIGINT) as source_id,
			COALESCE(msg.message_type, '') as message_type
		FROM msg
		%s
		WHERE %s
	`, tempTable, e.parquetCTEsWithCold(q.IncludeCold), senderCTEs, senderJoins, strings.Join(conditions, " AND "))

	if _, err := e.db.ExecContext(ctx, materializeQuery, args...); err != nil {
		return nil, fmt.Errorf("materialize search matches: %w", err)
	}

	// Store temp table name so we can clean up on error.
	e.searchCacheTable = tempTable

	// Phase 2: Count (trivial — reads in-memory temp table only).
	// Best-effort: if count fails, use -1 (unknown total) and continue.
	var count int64
	if err := e.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tempTable).Scan(&count); err != nil {
		log.Printf("warning: search count query failed (using -1): %v", err)
		count = -1
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.searchCacheCount = count

	// Optional stats reuse the materialized matches; never cache canceled work.
	if includeStats {
		stats := e.computeSearchStats(ctx)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.searchCacheStats = stats
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Store cache key — cache is now valid.
	e.searchCacheKey = cacheKey

	// Phase 3: Paginated results from cached temp table.
	return e.searchPageFromCache(ctx, limit, offset, includeStats, q.IncludeCold)
}

// buildSearchConditions builds WHERE conditions for search queries.
// Shared by SearchFast and SearchFastCount.
// Note: These conditions reference msg and ms (msg_sender) CTEs.
func (e *DuckDBEngine) buildSearchConditions(q *search.Query, filter MessageFilter) ([]string, []any) {
	filterWhere, filterArgs := e.buildFilterConditions(filter)
	conditions, args := e.buildSearchCriteria(q)
	if e.hasCol(datasetMessages, "conversation_tier") {
		if q.IncludeCold {
			conditions = append(conditions, "msg.conversation_tier IN ('full','cold')")
		} else {
			conditions = append(conditions, "msg.conversation_tier='full'")
		}
	}
	return append([]string{filterWhere}, conditions...), append(filterArgs, args...)
}

func (e *DuckDBEngine) buildSearchCriteria(q *search.Query) ([]string, []any) {
	if q.HasOR() {
		return store.CombineOR(q, e.buildSearchCriteria)
	}
	var conditions []string
	var args []any

	// Text search terms - search subject, snippet, and every participant row
	// without consulting message bodies (fast path). The EXISTS branch includes
	// all from rows as well as recipients because msg_sender retains only one
	// display sender for result hydration.
	// Uses ILIKE for performance on Parquet scans.
	duckDBMetadataTextCond := func(term string) (string, []any) {
		termPattern := "%" + escapeILIKE(term) + "%"
		cond := `(
				msg.subject ILIKE ? ESCAPE '\' OR
				COALESCE(msg.snippet, '') ILIKE ? ESCAPE '\' OR
				COALESCE(ms.from_email, ds.from_email, '') ILIKE ? ESCAPE '\' OR
				COALESCE(ms.from_name, ds.from_name, '') ILIKE ? ESCAPE '\' OR
				COALESCE(ms.from_phone, ds.from_phone, '') ILIKE ? ESCAPE '\' OR
				EXISTS (
					SELECT 1
					FROM mr mr_meta
					JOIN p p_meta ON p_meta.id = mr_meta.participant_id
					WHERE mr_meta.message_id = msg.id
					  AND (
						COALESCE(p_meta.email_address, '') ILIKE ? ESCAPE '\' OR
						COALESCE(p_meta.display_name, '') ILIKE ? ESCAPE '\' OR
						COALESCE(p_meta.phone_number, '') ILIKE ? ESCAPE '\' OR
						COALESCE(mr_meta.display_name, '') ILIKE ? ESCAPE '\'
					  )
				)
			)`
		termArgs := make([]any, 9)
		for i := range termArgs {
			termArgs[i] = termPattern
		}
		return cond, termArgs
	}
	for _, term := range q.TextTerms {
		cond, termArgs := duckDBMetadataTextCond(term)
		conditions = append(conditions, cond)
		args = append(args, termArgs...)
	}
	for _, term := range q.Exclude.TextTerms {
		cond, termArgs := duckDBMetadataTextCond(term)
		conditions = append(conditions, "NOT COALESCE("+cond+", FALSE)")
		args = append(args, termArgs...)
	}

	conditions, args = e.appendDuckDBSenderConditions(conditions, args, q.FromAddrs)

	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.ToAddrs, "to")
	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.CcAddrs, "cc")
	conditions, args = e.appendDuckDBRecipientSearchCondition(conditions, args, q.BccAddrs, "bcc")

	// Subject filter
	if len(q.SubjectTerms) > 0 {
		for _, term := range q.SubjectTerms {
			conditions = append(conditions, "msg.subject ILIKE ? ESCAPE '\\'")
			args = append(args, "%"+escapeILIKE(term)+"%")
		}
	}

	// List-Id filters use literal, case-insensitive substring matching.
	// Keep one predicate per term so repeated list: operators are ANDed.
	for _, listID := range q.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, `msg.list_id ILIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeILIKE(listID)+"%")
	}
	// account: and received: match the derived account projection.
	if accountConditions, accountArgs := search.AccountConditions(q, "msg"); len(accountConditions) > 0 {
		conditions = append(conditions, accountConditions...)
		args = append(args, accountArgs...)
	}
	conditions, args = appendAccountScopeConditions(conditions, args, q.AccountScopes, "msg")
	for _, filename := range q.Filenames {
		conditions = append(conditions, e.filenameCondition())
		args = append(args, "%"+escapeILIKE(filename)+"%")
	}

	// Label filter - case-insensitive substring match
	if len(q.Labels) > 0 {
		for _, label := range q.Labels {
			conditions = append(conditions, `EXISTS (
				SELECT 1 FROM ml
				JOIN lbl ON lbl.id = ml.label_id
				WHERE ml.message_id = msg.id AND lbl.name ILIKE ? ESCAPE '\'
			)`)
			args = append(args, "%"+escapeILIKE(label)+"%")
		}
	}
	for _, label := range q.ExactLabels {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM ml
			JOIN lbl ON lbl.id = ml.label_id
			WHERE ml.message_id = msg.id AND lbl.name ILIKE ? ESCAPE '\'
		)`)
		args = append(args, escapeILIKE(label))
	}

	// Has attachment filter
	if q.HasAttachment != nil && *q.HasAttachment {
		conditions = append(conditions, "msg.has_attachments = 1")
	}

	// Date range filters
	if q.AfterDate != nil {
		conditions = append(conditions, "msg.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.AfterDate))
	}
	if q.BeforeDate != nil {
		conditions = append(conditions, "msg.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, duckDBDateParam(*q.BeforeDate))
	}

	// Size filters
	if q.LargerThan != nil {
		conditions = append(conditions, "msg.size_estimate > ?")
		args = append(args, *q.LargerThan)
	}
	if q.SmallerThan != nil {
		conditions = append(conditions, "msg.size_estimate < ?")
		args = append(args, *q.SmallerThan)
	}
	if len(q.MessageTypes) > 0 {
		condition, conditionArgs := duckDBMessageTypeCondition("msg", q.MessageTypes)
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}

	// Account filter
	conditions, args = appendSourceFilter(conditions, args, "msg.", nil, q.AccountIDs)
	conditions, args = appendConversationFilter(
		conditions, args, "msg.conversation_id", q.ConversationIDs,
	)

	conditions, args = e.appendDuckDBExclusionConditions(conditions, args, q)

	// Default conditions if none specified
	if len(conditions) == 0 {
		conditions = append(conditions, "1=1")
	}

	return conditions, args
}

func (e *DuckDBEngine) appendDuckDBRecipientSearchCondition(
	conditions []string,
	args []any,
	addresses []string,
	recipientType string,
) ([]string, []any) {
	if len(addresses) == 0 {
		return conditions, args
	}

	addressParts := make([]string, 0, len(addresses))
	recipientArgs := []any{recipientType}
	for _, address := range addresses {
		address = strings.ToLower(address)
		if recipientType == "to" && address == search.Me {
			addressParts = append(addressParts, "p_recipient.id IN ("+e.ownerParticipantIDsSQL()+")")
		} else if strings.HasPrefix(address, "@") {
			addressParts = append(addressParts, `LOWER(p_recipient.email_address) LIKE ? ESCAPE '\'`)
			recipientArgs = append(recipientArgs, "%"+escapeILIKE(address))
		} else {
			addressParts = append(addressParts,
				"(LOWER(p_recipient.email_address) = ? OR p_recipient.phone_number = ?)")
			recipientArgs = append(recipientArgs, address, address)
		}
	}
	conditions = append(conditions, fmt.Sprintf(`EXISTS (
		SELECT 1 FROM mr mr_recipient
		JOIN p p_recipient ON p_recipient.id = mr_recipient.participant_id
		WHERE mr_recipient.message_id = msg.id
		  AND mr_recipient.recipient_type = ?
		  AND (%s)
	)`, strings.Join(addressParts, " OR ")))
	args = append(args, recipientArgs...)
	return conditions, args
}

var errOriginalMessageNeedsSQLite = fmt.Errorf("original message export requires the SQLite archive: %w", ErrOriginalExportUnsupported)

// ReadOriginalMessage reads from SQLite; the Parquet cache holds no raw MIME.
func (e *DuckDBEngine) ReadOriginalMessage(ctx context.Context, ref MessageRef, maxBytes int64) (*OriginalMessage, error) {
	if e.sqliteEngine == nil {
		return nil, errOriginalMessageNeedsSQLite
	}
	return e.sqliteEngine.ReadOriginalMessage(ctx, ref, maxBytes)
}

// ResolveMessageID reads from SQLite because the Parquet cache can lag recent syncs.
func (e *DuckDBEngine) ResolveMessageID(ctx context.Context, ref string) (int64, string, error) {
	if e.sqliteEngine == nil {
		return 0, "", errOriginalMessageNeedsSQLite
	}
	return e.sqliteEngine.ResolveMessageID(ctx, ref)
}

// ListThread reads from SQLite because the Parquet cache can lag recent syncs.
func (e *DuckDBEngine) ListThread(ctx context.Context, q ThreadQuery) (*ThreadPage, error) {
	if e.sqliteEngine == nil {
		return nil, errOriginalMessageNeedsSQLite
	}
	return e.sqliteEngine.ListThread(ctx, q)
}

func (e *DuckDBEngine) appendDuckDBExcludeRecipientSearchCondition(
	conditions []string,
	args []any,
	addresses []string,
	recipientType string,
) ([]string, []any) {
	if len(addresses) == 0 {
		return conditions, args
	}

	addressParts := make([]string, 0, len(addresses))
	recipientArgs := []any{recipientType}
	for _, address := range addresses {
		address = strings.ToLower(address)
		if recipientType == "to" && address == search.Me {
			addressParts = append(addressParts, "p_recipient.id IN ("+e.ownerParticipantIDsSQL()+")")
		} else if strings.HasPrefix(address, "@") {
			addressParts = append(addressParts, `LOWER(p_recipient.email_address) LIKE ? ESCAPE '\'`)
			recipientArgs = append(recipientArgs, "%"+escapeILIKE(address))
		} else {
			addressParts = append(addressParts,
				"(LOWER(p_recipient.email_address) = ? OR p_recipient.phone_number = ?)")
			recipientArgs = append(recipientArgs, address, address)
		}
	}
	conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
		SELECT 1 FROM mr mr_recipient
		JOIN p p_recipient ON p_recipient.id = mr_recipient.participant_id
		WHERE mr_recipient.message_id = msg.id
		  AND mr_recipient.recipient_type = ?
		  AND (%s)
	)`, strings.Join(addressParts, " OR ")))
	args = append(args, recipientArgs...)
	return conditions, args
}

func (e *DuckDBEngine) ownerParticipantIDsSQL() string {
	return "SELECT participant_id FROM read_parquet('" + quoteIdentitySQLPath(e.parquetPath(datasetOwnerParticipants)) + "')"
}

func (e *DuckDBEngine) appendDuckDBSenderConditions(conditions []string, args []any, addresses []string) ([]string, []any) {
	for _, address := range addresses {
		condition, _, senderArgs := search.SenderLookup(address, func(column string) string { return "LOWER(" + column + ")" }, "msg", "mr", "p", "msg", e.ownerParticipantIDsSQL, nil)
		conditions = append(conditions, condition)
		args = append(args, senderArgs...)
	}
	return conditions, args
}

func (e *DuckDBEngine) appendDuckDBExcludeSenderConditions(conditions []string, args []any, addresses []string) ([]string, []any) {
	for _, address := range addresses {
		condition, _, senderArgs := search.SenderLookup(address, func(column string) string { return "LOWER(" + column + ")" }, "msg", "mr", "p", "msg", e.ownerParticipantIDsSQL, nil)
		conditions = append(conditions, "NOT ("+condition+")")
		args = append(args, senderArgs...)
	}
	return conditions, args
}
