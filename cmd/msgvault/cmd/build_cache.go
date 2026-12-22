package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
	_ "github.com/mattn/go-sqlite3" // SQLite driver (database/sql)
	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

var fullRebuild bool
var buildCacheAutoFlag bool
var buildCacheDerivedOnlyFlag bool
var buildCacheScheduledAutoFlag bool
var scheduledCacheBuildNow = time.Now

const buildCacheDaemonSubprocessEnv = "MSGVAULT_DAEMON_BUILD_CACHE_PARENT_PID"

type buildCacheMode uint8

const (
	buildCacheModeDefault buildCacheMode = iota
	buildCacheModeFull
	buildCacheModeAuto
	buildCacheModeDerived
	buildCacheModeScheduledAuto
)

// contextMutex serializes cache work while letting callers stop waiting when
// their context is canceled. Lock preserves the context-free behavior for
// synchronous CLI paths; daemon paths use LockContext.
type contextMutex struct {
	locked chan struct{}
}

func newContextMutex() *contextMutex {
	return &contextMutex{locked: make(chan struct{}, 1)}
}

func (m *contextMutex) Lock() {
	_ = m.LockContext(context.Background())
}

func (m *contextMutex) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case m.locked <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-m.locked
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *contextMutex) Unlock() {
	<-m.locked
}

// buildCacheMu serializes concurrent buildCache calls. The scheduler may
// trigger syncs for multiple accounts in parallel, each of which calls
// buildCache on completion. Without this lock, concurrent writes to shared
// files (_last_sync.json, parquet directories) can corrupt the cache.
var buildCacheMu = newContextMutex()

// cacheBuildFileLock returns the reader-coordination lock (see
// query.CacheBuildLockPath): DuckDB readers hold it shared per query, and
// cache writers hold it exclusively only while they actually mutate live
// cache paths — the brief rename+marker publication step, and destructive
// maintenance (lockCacheAndInvalidateSyncState) while invalidating the marker.
// Staging and index construction run under cacheBuilderFileLock instead, so
// a multi-minute rebuild no longer blocks queries against the committed
// generation. The lock file lives NEXT TO the analytics directory, not
// inside it: stateless replacement and account removal can replace live
// dataset directories, while this stable lock inode must continue excluding
// other writers. The OS releases the lock if the holder dies.
func cacheBuildFileLock(analyticsDir string) (*flock.Flock, error) {
	lockPath := query.CacheBuildLockPath(analyticsDir)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, fmt.Errorf("create analytics parent dir: %w", err)
	}
	return flock.New(lockPath), nil
}

// cacheBuilderFileLock returns the inter-process lock that serializes cache
// BUILDERS across processes without excluding readers. buildCacheMu only
// covers one process, but cache writers span several: the daemon's own build
// subprocesses and daemon-owned CLI children whose ingest commands rebuild
// the cache in-process via rebuildCacheAfterWrite (e.g. the daemon's
// background startup build racing the very sync that auto-started it).
// Lock ordering: the builder lock is always acquired BEFORE the reader
// coordination lock (cacheBuildFileLock); readers never take the builder
// lock, so no cycle exists.
func cacheBuilderFileLock(analyticsDir string) (*flock.Flock, error) {
	lockPath := cacheBuilderLockPath(analyticsDir)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, fmt.Errorf("create analytics parent dir: %w", err)
	}
	return flock.New(lockPath), nil
}

func cacheBuilderLockPath(analyticsDir string) string {
	return filepath.Clean(analyticsDir) + ".builder.lock"
}

// invalidateSyncStateFile makes the cache's _last_sync.json unusable so
// every later staleness probe demands a full rebuild: removal first, and if
// the file cannot be unlinked (e.g. no directory write permission),
// overwriting it with content that fails to parse. Only when neither works
// does it return an error.
func invalidateSyncStateFile(stateFile string) error {
	removeErr := os.Remove(stateFile)
	if removeErr == nil || os.IsNotExist(removeErr) {
		return nil
	}
	if writeErr := os.WriteFile(stateFile, []byte("invalidated"), 0600); writeErr != nil {
		return fmt.Errorf("invalidate cache sync state: remove: %w; overwrite: %w",
			removeErr, writeErr)
	}
	return nil
}

// lockCacheAndInvalidateSyncState serializes builders until release. It briefly
// takes policy R then cache W to drain readers and invalidate the marker, then
// releases both. Callers keep the builder lock through their database mutation
// and rebuild; no policy or cache lock spans a Store mutation, which may itself
// require the exclusive policy fence. A destructive mutation must not proceed
// when invalidation or unlocking fails.
func lockCacheAndInvalidateSyncState(s *store.Store, analyticsDir string) (func() error, error) {
	builderLock, err := acquireCacheBuildLock(context.Background(), analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("serialize against cache builders: %w", err)
	}
	releasePolicy, err := s.AcquireSQLiteConversationPolicyFence(context.Background(), store.ConversationPolicyShared)
	if err != nil {
		_ = builderLock.Unlock()
		return nil, err
	}
	defer releasePolicy()
	if err := invalidateCacheWithPublicationLock(context.Background(), analyticsDir, func(*flock.Flock) error {
		return invalidateSyncStateFile(query.CacheStatePath(analyticsDir))
	}); err != nil {
		return nil, errors.Join(err, wrapError(builderLock.Unlock(), "unlock cache builder lock"))
	}

	release := func() error { return wrapError(builderLock.Unlock(), "unlock cache builder lock") }

	return release, nil
}

// invalidateCacheWithPublicationLock drains readers before invalidating the
// commit marker. The caller holds the builder lock and any policy fence.
func invalidateCacheWithPublicationLock(ctx context.Context, analyticsDir string, invalidate func(*flock.Flock) error) error {
	lock, err := cacheBuildFileLock(analyticsDir)
	if err != nil {
		return err
	}
	if _, err := lock.TryLockContext(ctx, cacheBuilderLockPollInterval); err != nil {
		return fmt.Errorf("acquire cache publication lock: %w", err)
	}
	return errors.Join(wrapError(invalidate(lock), "invalidate analytics cache before mutation"),
		wrapError(lock.Unlock(), "unlock analytics cache"))
}

func wrapError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", message, err)
}

// buildCacheBeforeSnapshotHook is a deterministic test seam for writes that
// commit after identityStore reads revisions but before the export snapshot is
// pinned.
var buildCacheBeforeSnapshotHook func()

// buildCacheAfterSnapshotHook is a deterministic test seam for writes that
// race with cache construction after its source watermark is captured.
var buildCacheAfterSnapshotHook func()

// buildCacheBeforeStateWriteHook is a deterministic test seam for source
// mutations that finish after table COPY operations but before cache state is
// persisted.
var buildCacheBeforeStateWriteHook func()

// buildCacheBeforeMessagesExportHook is a deterministic test seam for staged
// export failures before the messages COPY begins.
var buildCacheBeforeMessagesExportHook func() error

// cacheExportNow supplies the cache watermark. Relationship temperatures decay
// by whole UTC days from it, so tests that compare two builds pin it.
var cacheExportNow = time.Now

// cacheSnapshotGOOS selects the platform branch in openCacheSourceSnapshot.
// Tests override it to exercise platform-specific snapshot behavior.
var cacheSnapshotGOOS = runtime.GOOS

const (
	cacheExportParticipants           = "cache_export_participants"
	cacheExportParticipantIdentifiers = "cache_export_participant_identifiers"
)

// buildCacheWriteStateFile atomically publishes the cache sync state marker;
// a test seam for simulating state persistence failures.
var buildCacheWriteStateFile = writeCacheStateFile

func writeCacheStateFile(path string, data []byte, perm os.FileMode) error {
	if err := atomicfile.WriteFile(path, data, atomicfile.WithPerm(perm)); err != nil {
		return fmt.Errorf("write cache state: %w", err)
	}
	return nil
}

// cacheSchemaVersion tracks the Parquet schema layout. Bump this whenever
// columns are added/removed/renamed in the COPY queries below so that
// incremental builds automatically trigger a full rebuild instead of
// producing Parquet files with mismatched schemas.
const cacheSchemaVersion = query.CacheSchemaVersion

// sentCacheExportMessageWhere identifies every timestamped durable row eligible
// for the modality-neutral analytical cache. Modality scoping belongs in query
// code, never in publication.
func sentCacheExportMessageWhere(alias string) string {
	qualifier := ""
	if alias != "" {
		qualifier = alias + "."
	}
	return qualifier + "sent_at IS NOT NULL"
}

// unsentMessagesSQL shares the candidate set with builds and full drift checks.
func unsentMessagesSQL(through int64) string {
	return fmt.Sprintf(`SELECT m.id AS message_id FROM messages m
		JOIN sources src ON src.id = m.source_id
		WHERE m.id IN (%s) AND m.id <= %d AND %s AND %s ORDER BY m.id`,
		store.UnsentCandidateMessageIDsSQL(), through, exportableMessageWhere("m"), store.UnsentMessageSQL())
}

func exportableMessageWhere(alias string) string {
	qualifier := ""
	if alias != "" {
		qualifier = alias + "."
	}
	return sentCacheExportMessageWhere(alias) + " AND " + qualifier + "deleted_at IS NULL"
}

func cacheLiveMessageWhere(alias string) string {
	qualifier := ""
	if alias != "" {
		qualifier = alias + "."
	}
	return exportableMessageWhere(alias) + " AND " + qualifier + "deleted_from_source_at IS NULL"
}

// syncState tracks the message and sync-run watermarks covered by the cache.
type syncState = query.CacheSyncState

type cacheSyncCounters struct {
	additions int64
	updates   int64
}

type sqlRowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

type sqlRunner interface {
	sqlRowQuerier
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readCacheSyncCounters(db sqlRowQuerier) (cacheSyncCounters, error) {
	return readCacheSyncCountersWithRow(db.QueryRow)
}

type contextSQLRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readCacheSyncCountersContext(ctx context.Context, db contextSQLRowQuerier) (cacheSyncCounters, error) {
	return readCacheSyncCountersWithRow(func(query string, args ...any) *sql.Row {
		return db.QueryRowContext(ctx, query, args...)
	})
}

// Not-started runs wrote nothing, so they do not count. The sync type is
// inlined because callers may pass a raw PostgreSQL *sql.DB, which rejects '?'.
func readCacheSyncCountersWithRow(queryRow func(string, ...any) *sql.Row) (cacheSyncCounters, error) {
	var counters cacheSyncCounters
	err := queryRow(`
		SELECT
			COALESCE(SUM(COALESCE(sr.messages_added, 0)), 0),
			COALESCE(SUM(CASE WHEN sr.status = 'completed' THEN COALESCE(sr.messages_updated, 0) ELSE 0 END), 0)
		FROM sync_runs sr
		JOIN sources src ON src.id = sr.source_id
		WHERE sr.status IN ('completed', 'failed', 'cancelled', 'paused')
		  AND sr.completed_at IS NOT NULL
		  AND sr.sync_type <> '`+store.SyncTypeNotStarted+`'
	`).Scan(
		&counters.additions,
		&counters.updates,
	)
	return counters, err
}

var buildCacheCmd = &cobra.Command{
	Use:     "build-cache",
	Aliases: []string{"build-parquet"}, // Backward compatibility
	Short:   "Build analytics cache for fast TUI queries",
	Long: `Build analytics cache from the SQLite database.

This command exports normalized tables to Parquet files for fast aggregate queries.
DuckDB joins the Parquet files at query time, which is much faster than joining
during export (especially for incremental updates).

Large group chats use less temporary disk while keeping every member searchable.
Relationship build and resource details: https://msgvault.io/docs/configuration/#analytics

The cache files are stored in ~/.msgvault/analytics/:
  - messages/year=*/     Core message data, partitioned by year
  - participants/        Email addresses and domains
  - participant_identifiers/  Explicit participant identity evidence
  - message_recipients/  Links messages to participants (from/to/cc/bcc)
  - labels/              Label definitions
  - message_labels/      Links messages to labels
  - attachments/         Attachment metadata

By default, this performs an incremental update (only adding new messages).
  Use --full-rebuild to recreate all cache files from scratch.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		mode, err := requestedBuildCacheMode(
			fullRebuild,
			buildCacheAutoFlag,
			buildCacheDerivedOnlyFlag,
			buildCacheScheduledAutoFlag,
		)
		if err != nil {
			return err
		}
		if isDaemonBuildCacheChild() {
			return runBuildCacheLocalMode(cmd.Context(), mode, state)
		}
		if mode == buildCacheModeDerived || mode == buildCacheModeAuto || mode == buildCacheModeScheduledAuto {
			return errors.New("--auto, --scheduled-auto, and --derived-only are internal daemon-child modes")
		}
		return runBuildCacheHTTP(cmd, fullRebuild)
	},
}

func requestedBuildCacheMode(full, auto, derived, scheduledAuto bool) (buildCacheMode, error) {
	selected := 0
	for _, enabled := range []bool{full, auto, derived, scheduledAuto} {
		if enabled {
			selected++
		}
	}
	if selected > 1 {
		return 0, errors.New("--full-rebuild, --auto, --scheduled-auto, and --derived-only are mutually exclusive")
	}
	switch {
	case full:
		return buildCacheModeFull, nil
	case auto:
		return buildCacheModeAuto, nil
	case derived:
		return buildCacheModeDerived, nil
	case scheduledAuto:
		return buildCacheModeScheduledAuto, nil
	default:
		return buildCacheModeDefault, nil
	}
}

func runBuildCacheHTTP(cmd *cobra.Command, fullRebuild bool) error {
	intent := startupCacheBuildIntentDefault
	if fullRebuild {
		intent = startupCacheBuildIntentFull
	}
	st, info, err := openHTTPStoreWithStartupCacheIntent(cmd.Context(), intent)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if info.StartedLocalDaemon {
		switch info.StartupCacheBuildOutcome {
		case startupCacheBuildOutcomeFulfilled:
			_, writeErr := fmt.Fprintln(cmd.OutOrStdout(),
				"Cache build complete. The daemon is running and using the analytics cache.")
			if writeErr != nil {
				return fmt.Errorf("write build-cache completion: %w", writeErr)
			}
			return nil
		case startupCacheBuildOutcomeFailed:
			return fmt.Errorf(
				"analytics cache build failed during daemon startup; "+
					"the daemon is running with live SQL\nLogs: %s",
				info.DaemonLogPath,
			)
		case startupCacheBuildOutcomeFatal:
			return fmt.Errorf(
				"analytics cache build failed during required DuckDB initialization; "+
					"the daemon is shutting down\nLogs: %s",
				info.DaemonLogPath,
			)
		case startupCacheBuildOutcomeNone, startupCacheBuildOutcomeUnconsumed:
		}
	}

	return st.BuildCLICache(cmd.Context(), fullRebuild, func(stream, data string) error {
		switch stream {
		case cliStreamStdout:
			_, err := fmt.Fprint(cmd.OutOrStdout(), data)
			if err != nil {
				return fmt.Errorf("write build-cache stdout: %w", err)
			}
		case cliStreamStderr:
			_, err := fmt.Fprint(cmd.ErrOrStderr(), data)
			if err != nil {
				return fmt.Errorf("write build-cache stderr: %w", err)
			}
		}
		return nil
	})
}

func runBuildCacheLocal(ctx context.Context, fullRebuild, auto bool, state *invocation) error {
	mode, err := requestedBuildCacheMode(fullRebuild, auto, false, false)
	if err != nil {
		return err
	}
	return runBuildCacheLocalMode(ctx, mode, state)
}

func runBuildCacheLocalMode(ctx context.Context, mode buildCacheMode, state *invocation) error {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	dbDSN := cfg.DatabaseDSN()
	analyticsDir := cfg.AnalyticsDir()
	builderOverrides := analyticsBuilderOverrides(cfg.Analytics)

	// The Parquet cache is a SQLite -> DuckDB ETL; feeding a postgres:// DSN to
	// the SQLite driver inside buildCache fails immediately with a confusing
	// driver error.
	if store.IsPostgresURL(dbDSN) {
		return errors.New("build-cache is SQLite-only; PostgreSQL backends do not use the Parquet analytics cache")
	}
	dbPath, err := resolveCacheSQLitePath(dbDSN)
	if err != nil {
		return err
	}

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return fmt.Errorf("database not found: %s\nRun 'msgvault init-db' first", dbPath)
	}

	release, err := acquireBuildCacheWriteLock(ctx, cfg, state)
	if err != nil {
		return err
	}
	defer release()

	// No schema init or startup migrations here: this path only runs as a
	// daemon-owned child (isDaemonBuildCacheChild), and the parent daemon
	// already ran InitSchema at startup. Running runStartupMigrations in the
	// child would apply the deliberately deferred legacy identity migration
	// concurrently with an ingest command, populating account_identities
	// before that ingest's ConfirmDefaultIdentity and suppressing the
	// source's own address — the exact race the daemon defers it to avoid.

	var result *buildResult
	switch mode {
	case buildCacheModeAuto:
		result, err = buildCacheAuto(ctx, dbPath, analyticsDir, builderOverrides)
	case buildCacheModeDerived:
		result, err = buildCacheDerivedOnly(ctx, dbPath, analyticsDir, builderOverrides)
	case buildCacheModeScheduledAuto:
		result, err = buildCacheScheduled(
			ctx,
			dbPath,
			analyticsDir,
			cfg.Analytics.MinRebuildInterval,
			scheduledCacheBuildNow,
			builderOverrides,
		)
	case buildCacheModeFull:
		result, err = buildCache(ctx, dbPath, analyticsDir, true, builderOverrides)
	case buildCacheModeDefault:
		result, err = buildCache(ctx, dbPath, analyticsDir, false, builderOverrides)
	default:
		return fmt.Errorf("unknown build-cache mode %d", mode)
	}
	if err != nil {
		return err
	}

	switch {
	case result.Skipped && result.IdentityOnly:
		fmt.Println("Identity datasets already current; nothing republished.")
	case result.Skipped:
		fmt.Println("No new messages to export.")
	case result.IdentityOnly:
		fmt.Println("Refreshed identity datasets (no message changes).")
	default:
		fmt.Printf("Exported %d messages to %s\n", result.ExportedCount, result.OutputDir)
	}
	fmt.Println("\nCache build complete! The TUI will now use fast cached queries.")
	return nil
}

func analyticsBuilderOverrides(analytics config.AnalyticsConfig) duckdbutil.BuilderOverrides {
	return duckdbutil.BuilderOverrides{
		MemoryLimit:          analytics.BuilderMemoryLimit,
		Threads:              analytics.BuilderThreads,
		MaxTempDirectorySize: analytics.BuilderTempLimit,
	}
}

func firstBuilderOverrides(overrides []duckdbutil.BuilderOverrides) duckdbutil.BuilderOverrides {
	if len(overrides) == 0 {
		return duckdbutil.BuilderOverrides{}
	}
	return overrides[0]
}

func resolveCacheSQLitePath(dsn string) (string, error) {
	_, path, err := sqliteutil.ResolveDSN(dsn)
	if err != nil {
		return "", fmt.Errorf("resolve SQLite database path for cache build: %w", err)
	}
	return path, nil
}

// openCacheSourceReadOnly opens the archive at the plain filesystem path for
// cache export reads. go-sqlite3 applies SQLite URI options such as mode=ro
// only to file: DSNs; a plain path with ?mode=ro opens read-write.
func openCacheSourceReadOnly(dbPath string) (*sql.DB, error) {
	dsn, err := sqliteutil.DatabaseDSN(dbPath, "mode=ro&_query_only=1")
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite3", dsn)
}

func buildCacheDerivedOnly(
	ctx context.Context,
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	var err error
	dbPath, err = resolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	buildCacheMu.Lock()
	defer buildCacheMu.Unlock()

	buildLock, err := acquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()
	return refreshDerivedDatasetsOnly(
		ctx,
		dbPath,
		analyticsDir,
		false,
		builderOverrides...,
	)
}

func acquireBuildCacheWriteLock(ctx context.Context, cfg *config.Config, state *invocation) (func(), error) {
	if isDaemonBuildCacheChild() {
		return func() {}, nil
	}
	return acquireDirectSQLiteWriteLock(ctx, cfg, state)
}

func isDaemonBuildCacheChild() bool {
	return os.Getenv(buildCacheDaemonSubprocessEnv) == strconv.Itoa(os.Getppid())
}

type buildResult struct {
	ExportedCount int64
	StagedCount   int64
	MaxMessageID  int64
	OutputDir     string
	Skipped       bool
	IdentityOnly  bool // true when only derived cache datasets were refreshed
}

// ownerParticipantsSelectSQL is the SELECT body shared by the full and
// derived owner_participants exporters. It mirrors the participant surface
// of store.messageIdentityAttributionMatch: a confirmed address resolves a
// participant through its non-blank primary email (case-insensitively),
// through an email-typed identifier ONLY when the participant carries no
// primary email of its own, or verbatim through any non-email identifier.
// Without the primary-email guard a message could be cached as inbound while
// its sender is globally marked the owner, and relationship/explore
// materialization would drop the actual correspondent.
func ownerParticipantsSelectSQL(primaryEmailPresence string) string {
	// Identity keys must be collision-free: DuckDB's SQLite scanner can pass
	// stored invalid bytes through unchecked, so cacheIdentityTextSQL turns
	// them into NULL before TRIM, lower, or equality sees the stored bytes.
	// NULL never matches, so distinct invalid sequences cannot collapse onto
	// one U+FFFD key and mis-attribute messages.
	accountIdentities := "(SELECT source_id, " + cacheIdentityTextSQL("address") + " AS address FROM sqlite_db.account_identities) ai"
	participants := "(SELECT id, " + cacheIdentityTextSQL("email_address") + " AS email_address, " +
		primaryEmailPresence + " AS primary_email_present FROM sqlite_db.participants)"
	identifiers := "(SELECT participant_id, " + cacheIdentityTextSQL("identifier_type") + " AS identifier_type, " +
		cacheIdentityTextSQL("identifier_value") + " AS identifier_value FROM sqlite_db.participant_identifiers) pi"
	return fmt.Sprintf(`
		SELECT DISTINCT ai.source_id, p.id AS participant_id
		FROM %s
		JOIN %s p
		  ON p.email_address IS NOT NULL
		 AND TRIM(p.email_address) <> ''
		 AND lower(p.email_address) = lower(ai.address)
		UNION
		SELECT DISTINCT ai.source_id, pi.participant_id
		FROM %s
		JOIN %s
		  ON (pi.identifier_type = 'email'
		      AND lower(pi.identifier_value) = lower(ai.address)
		      AND NOT EXISTS (
		          SELECT 1 FROM %s guard
		          WHERE guard.id = pi.participant_id
		            AND guard.primary_email_present
		      ))
		  OR (pi.identifier_type != 'email' AND pi.identifier_value = ai.address)`,
		accountIdentities, participants, accountIdentities, identifiers, participants)
}

// cacheFullMessageWhere reuses Store eligibility against the pinned source tables.
func cacheFullMessageWhere(alias string) string {
	return query.ScannerPolicySQL(store.FullMessageWhere(alias))
}

// cacheConversationTierSQL computes the conversation_tier column against the
// pinned source tables. Shared between the full message export and in-staging
// policy reconciliation so both produce identical tier values.
func cacheConversationTierSQL(alias string) string {
	return "CASE WHEN " + cacheFullMessageWhere(alias) +
		" THEN 'full' ELSE (SELECT effective_tier FROM sqlite_db.conversation_policy exported_policy WHERE exported_policy.conversation_id=" + alias + ".conversation_id) END"
}

// messageExportColumns is the messages Parquet column list through is_from_me.
func messageExportColumns(source *cacheSourceSnapshot, ownerParticipant, attribution string) string {
	return fmt.Sprintf(`
			m.id,
			m.source_id,
			`+source.accountColumnsSQL("m")+`,
			COALESCE(%s, '') AS source_message_id,
			%s AS rfc822_message_id,
			m.conversation_id,
 `+cacheConversationTierSQL("m")+` AS conversation_tier,
			CASE WHEN m.subject IS NULL THEN NULL ELSE COALESCE(%s, '') END as subject,
			CASE WHEN m.snippet IS NULL THEN NULL ELSE COALESCE(%s, '') END as snippet,
			m.sent_at,
			m.size_estimate,
			m.has_attachments,
			m.hidden_text_present,
			COALESCE(TRY_CAST(m.attachment_count AS INTEGER), 0) as attachment_count,
			m.deleted_from_source_at,
			EXISTS (SELECT 1 FROM sqlite_db.source_merge_archive_only_messages marker
				WHERE marker.message_id = m.id) AS archive_only,
			m.sender_id,
			%s AS owner_participant_id,
			COALESCE(%s, '') as message_type,
			%s AS list_id,
			%s AS is_from_me`, source.identityExportSQL("m.source_message_id"), source.identityExportSQL("m.rfc822_message_id"),
		source.textSQL("m.subject"), source.textSQL("m.snippet"), ownerParticipant,
		source.textSQL("m.message_type"), source.identityExportSQL("m.list_id"), attribution)
}

// messageCacheAttributionSQL is the cache-facing form of
// store.messageIdentityAttributionMatch. Source-native provenance is always
// authoritative. A non-empty From envelope is then the only identity surface
// for that message: presence is byte-level over the raw column, exactly like
// the store's guard that the raw email_address is non-NULL and non-blank
// after TRIM, so a present-but-invalid envelope never matches an identity
// and still suppresses the participant fallback that would reclassify mail
// after a participant merge. Legacy and non-email rows without an envelope
// use the participant's primary email and identifier rows with the same
// per-type case rules as the store. The companion owner value is an
// attribution candidate: consumers gate it on is_from_me, so it can be
// resolved independently without duplicating this predicate in the export.
func messageCacheAttributionSQL(
	sourceAttribution, recipientsRelation string,
	hasSourceAttribution, hasEnvelope bool,
	envelopePresence, primaryEmailPresence string,
) (string, string) {
	// Use the same valid-or-NULL keys as owner_participants so both derived
	// datasets agree even when the SQLite snapshot contains invalid bytes:
	// invalid identity text never matches on either path.
	accountIdentities := "(SELECT source_id, " + cacheIdentityTextSQL("address") + " AS address FROM sqlite_db.account_identities) ai"
	participants := "(SELECT id, " + cacheIdentityTextSQL("email_address") + " AS email_address, " +
		primaryEmailPresence + " AS primary_email_present FROM sqlite_db.participants) sp"
	identifiers := "(SELECT participant_id, " + cacheIdentityTextSQL("identifier_type") + " AS identifier_type, " +
		cacheIdentityTextSQL("identifier_value") + " AS identifier_value FROM sqlite_db.participant_identifiers) spi"
	recipients := "(SELECT message_id, participant_id, " + cacheIdentityTextSQL("recipient_type") + " AS recipient_type"
	if hasEnvelope {
		// envelopePresence decides byte-level presence (scanner: computed
		// over the raw column; CSV: the snapshot's envelope_present view
		// column), because the valid-or-NULL identity key cannot distinguish
		// a damaged envelope from a missing one.
		recipients += ", " + cacheIdentityTextSQL("email_address") + " AS email_address"
		recipients += ", " + envelopePresence + " AS envelope_present"
	}
	recipients += " FROM " + recipientsRelation + ") smr"
	participantFallback := fmt.Sprintf(`(
			EXISTS (
				SELECT 1 FROM %s
				JOIN %s ON sp.id = m.sender_id
				WHERE ai.source_id = m.source_id
				  AND sp.email_address IS NOT NULL
				  AND TRIM(sp.email_address) <> ''
				  AND lower(sp.email_address) = lower(ai.address)
			)
			OR EXISTS (
				SELECT 1 FROM %s
				JOIN %s ON spi.participant_id = m.sender_id
				WHERE ai.source_id = m.source_id
				  AND spi.identifier_type != 'email'
				  AND spi.identifier_value = ai.address
			)
			OR (
				NOT EXISTS (
					SELECT 1 FROM %s
					WHERE sp.id = m.sender_id
					  AND sp.primary_email_present
				)
				AND EXISTS (
					SELECT 1 FROM %s
					JOIN %s ON spi.participant_id = m.sender_id
					WHERE ai.source_id = m.source_id
					  AND spi.identifier_type = 'email'
					  AND lower(spi.identifier_value) = lower(ai.address)
				)
			)
		)`, accountIdentities, participants, accountIdentities, identifiers,
		participants, accountIdentities, identifiers)
	singleFromParticipant := fmt.Sprintf(`(SELECT CASE
			WHEN COUNT(DISTINCT smr.participant_id) = 1 THEN MIN(smr.participant_id)
			ELSE NULL
		END
		FROM %s
		WHERE smr.message_id = m.id
		  AND smr.recipient_type = 'from')`, recipients)
	if !hasEnvelope {
		attribution := "(" + sourceAttribution + " OR " + participantFallback + ")"
		ownerParticipant := "COALESCE(m.sender_id, " + singleFromParticipant + ")"
		return attribution, ownerParticipant
	}
	envelopePresent := fmt.Sprintf(`EXISTS (
			SELECT 1 FROM %s
			WHERE smr.message_id = m.id
			  AND smr.recipient_type = 'from'
			  AND smr.envelope_present
		)`, recipients)
	envelopeMatch := fmt.Sprintf(`EXISTS (
			SELECT 1 FROM %s
			JOIN %s ON smr.message_id = m.id
			WHERE ai.source_id = m.source_id
			  AND smr.recipient_type = 'from'
			  AND smr.email_address IS NOT NULL
			  AND TRIM(smr.email_address) <> ''
			  AND lower(smr.email_address) = lower(ai.address)
		)`, accountIdentities, recipients)
	envelopeOwnerParticipant := fmt.Sprintf(`(SELECT MIN(smr.participant_id)
			FROM %s
			JOIN %s ON smr.message_id = m.id
			WHERE ai.source_id = m.source_id
			  AND smr.recipient_type = 'from'
			  AND smr.email_address IS NOT NULL
			  AND TRIM(smr.email_address) <> ''
			  AND lower(smr.email_address) = lower(ai.address))`, accountIdentities, recipients)
	attribution := "(" + sourceAttribution + " OR (" + envelopeMatch + " OR (NOT " +
		envelopePresent + " AND " + participantFallback + ")))"
	sourceNativeAttribution := "FALSE"
	if hasSourceAttribution {
		sourceNativeAttribution = sourceAttribution
	}
	ownerParticipant := "CASE WHEN " + sourceNativeAttribution +
		" THEN COALESCE(m.sender_id, " + envelopeOwnerParticipant + ", " +
		singleFromParticipant + ") ELSE COALESCE(" + envelopeOwnerParticipant +
		", m.sender_id, " + singleFromParticipant + ") END"
	return attribution, ownerParticipant
}

type cacheBuildOptions struct {
	fullRebuild         bool
	recheckStaleness    bool
	explicitFullRebuild bool
	reusePartitions     bool
	retryFromSource     bool
	reason              string
}

// buildCache honors an explicit full rebuild unconditionally. Default builds
// recheck staleness under the inter-process lock so retries cannot skip cache
// repairs for deletions or other mutations that leave the ID boundary intact.
func buildCache(
	ctx context.Context,
	dbPath, analyticsDir string,
	fullRebuild bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return buildCacheImpl(ctx, dbPath, analyticsDir, fullRebuild, !fullRebuild, builderOverrides...)
}

// buildCacheFullKeepingMailRecords forces a full Parquet rebuild of message
// and conversation datasets while still reusing committed message_records for
// unchanged email bodies.
func buildCacheFullKeepingMailRecords(
	ctx context.Context,
	dbPath, analyticsDir, reason string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return buildCacheWithOptions(ctx, dbPath, analyticsDir, cacheBuildOptions{
		fullRebuild:         true,
		recheckStaleness:    false,
		explicitFullRebuild: false,
		reason:              reason,
	}, builderOverrides...)
}

// buildCacheAuto builds the cache for automatic (staleness-derived) callers.
// Their fullRebuild decision predates the inter-process build lock, so it is
// re-evaluated once the lock is held: a build another process finished while
// we waited can make the work unnecessary or downgrade a full rebuild to an
// incremental one, instead of erasing a cache that was just completed.
func buildCacheAuto(
	ctx context.Context,
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return buildCacheImpl(ctx, dbPath, analyticsDir, false, true, builderOverrides...)
}

// buildCacheScheduled rechecks both staleness and the configured minimum
// interval while holding the cross-process builder lock. A post-sync request
// may have waited for another publication after its daemon-side decision, so
// the lock-held check is the authoritative throttle boundary.
func buildCacheScheduled(
	ctx context.Context,
	dbPath, analyticsDir string,
	minRebuildInterval time.Duration,
	now func() time.Time,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	var err error
	dbPath, err = resolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	buildCacheMu.Lock()
	defer buildCacheMu.Unlock()

	buildLock, err := acquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()

	staleness := cacheNeedsBuildLocked(ctx, dbPath, analyticsDir)
	if !staleness.NeedsBuild {
		return &buildResult{Skipped: true, OutputDir: analyticsDir}, nil
	}
	if _, throttle := scheduledCacheBuildDelay(staleness, minRebuildInterval, now()); throttle {
		return &buildResult{Skipped: true, OutputDir: analyticsDir}, nil
	}
	return withFullBuildFallback(ctx, func() (*buildResult, error) {
		if derivedDriftOnly(staleness) {
			return refreshIdentityDatasetsOnly(ctx, dbPath, analyticsDir,
				builderOverrides...)
		}
		if relatedDriftOnly(staleness) {
			return refreshDerivedDatasetsOnly(ctx, dbPath, analyticsDir,
				true, builderOverrides...)
		}
		return buildCacheLockedAttempt(ctx, dbPath, analyticsDir, cacheBuildOptions{
			fullRebuild:         staleness.FullRebuild,
			recheckStaleness:    false,
			explicitFullRebuild: false,
			reason:              staleness.Reason,
			reusePartitions:     staleness.HasUsablePublication,
		}, builderOverrides...)
	}, dbPath, analyticsDir, builderOverrides...)
}

func buildCacheImpl(
	ctx context.Context,
	dbPath, analyticsDir string,
	fullRebuild, recheckStaleness bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	buildCacheMu.Lock()
	defer buildCacheMu.Unlock()

	buildLock, err := acquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()
	return buildCacheLocked(ctx, dbPath, analyticsDir, fullRebuild, recheckStaleness, builderOverrides...)
}

func buildCacheWithOptions(
	ctx context.Context,
	dbPath, analyticsDir string,
	opts cacheBuildOptions,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	buildCacheMu.Lock()
	defer buildCacheMu.Unlock()

	buildLock, err := acquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()
	return buildCacheLockedWithOptions(ctx, dbPath, analyticsDir, opts, builderOverrides...)
}

// acquireCacheBuildLock takes the exclusive builder lock that serializes
// staging and index construction across processes. Readers are NOT excluded
// by this lock — they keep querying the committed generation until the
// publication step briefly takes the reader-coordination lock.
func acquireCacheBuildLock(ctx context.Context, analyticsDir string) (*flock.Flock, error) {
	buildLock, err := cacheBuilderFileLock(analyticsDir)
	if err != nil {
		return nil, err
	}
	if locked, err := buildLock.TryLock(); err != nil {
		return nil, fmt.Errorf("acquire cache build lock: %w", err)
	} else if !locked {
		fmt.Println("Waiting for another msgvault process to finish a cache build...")
		if _, err := buildLock.TryLockContext(ctx, cacheBuilderLockPollInterval); err != nil {
			return nil, fmt.Errorf("acquire cache build lock: %w", err)
		}
	}
	return buildLock, nil
}

// conversationsExportSelectSQL renders the conversations dataset export
// query: every conversation with an exportable message inside the watermark,
// with NULL-normalized string columns. Shared by the full/incremental export
// and the derived-refresh re-staging in refreshDerivedDatasetsOnly so the two
// can never bake different rows for the same watermark.
func (s *cacheSourceSnapshot) conversationsExportSelectSQL(lastMessageID int64) string {
	return fmt.Sprintf(`SELECT
			id,
			`+query.ScannerPolicySQL(store.ConversationGroupSQL("c.id"))+` AS group_id,
			`+query.ScannerPolicySQL(store.GroupRoomVisibleSQL("c"))+` AS group_visible,
			COALESCE(%s, '') as source_conversation_id,
			COALESCE(%s, '') as title,
			COALESCE(%s, 'email') as conversation_type
		FROM sqlite_db.conversations c
		WHERE EXISTS (
			SELECT 1 FROM sqlite_db.messages m
			WHERE m.conversation_id = c.id
			  AND %s
			  AND TRY_CAST(m.id AS BIGINT) <= %d
		) OR EXISTS (SELECT 1 FROM sqlite_db.conversation_replacements cr WHERE cr.terminal_id=c.id OR cr.conversation_id=c.id)`, s.identityExportSQL("source_conversation_id"), s.textSQL("title"), s.textSQL("conversation_type"), exportableMessageWhere("m"), lastMessageID)
}

// participantIdentifiersExportSelectSQL renders the participant_identifiers
// dataset export query. Shared by the full/incremental export and the
// derived-refresh re-staging in refreshDerivedDatasetsOnly so the two
// can never bake different rows. Identifier keys with invalid UTF-8 export as
// the empty string (unknown) because repairing them could collide two
// distinct keys.
func (s *cacheSourceSnapshot) participantIdentifiersExportSelectSQL() string {
	return fmt.Sprintf(`SELECT participant_id,
			COALESCE(%s, '') AS identifier_type,
			COALESCE(%s, '') AS identifier_value,
			COALESCE(%s, '') AS display_value,
			COALESCE(TRY_CAST(is_primary AS BOOLEAN), false) AS is_primary
		FROM %s pi`, s.participantIdentityExportSQL("pi.identifier_type"), s.participantIdentityExportSQL("pi.identifier_value"), s.participantTextSQL("pi.display_value"), s.snapshotTable(cacheExportParticipantIdentifiers))
}

// participantsExportSelectSQL renders the participants dataset export. The
// full and derived-only builders share this query so participant rows and
// display names cannot drift between cache publication paths. The email
// address is an identity key: invalid bytes export as the empty string
// (unknown), not as a repaired value that could collide with another address.
func (s *cacheSourceSnapshot) participantsExportSelectSQL() string {
	return fmt.Sprintf(`SELECT
			p.id,
			COALESCE(%s, '') AS email_address,
			COALESCE(%s, '') AS domain,
			COALESCE(%s, '') AS display_name,
			COALESCE(%s, '') AS phone_number
		FROM %s p`, s.participantIdentityExportSQL("p.email_address"), s.participantTextSQL("p.domain"), s.participantTextSQL("p.display_name"), s.participantTextSQL("p.phone_number"), s.snapshotTable(cacheExportParticipants))
}

// personDisplayNamesExportSelectSQL keeps full and derived-only exports identical.
func (s *cacheSourceSnapshot) personDisplayNamesExportSelectSQL() string {
	return fmt.Sprintf(`SELECT pp.participant_id, pp.person_id,
		COALESCE(%s, '') AS display_name
		FROM sqlite_db.person_participants pp
		JOIN sqlite_db.persons p ON p.id = pp.person_id`, s.textSQL("p.display_name"))
}

// derivedDriftOnly reports whether participant-link, conversation-membership,
// conversation-type, participant-identifier, participant or person display-name drift
// is the only staleness signal. The index-only refresh rebuilds the four
// relationship datasets from committed base Parquet while re-staging any
// drifted replaceable base dataset.
//
// HasAccountIdentityDrift is excluded even though it also bumps
// identity_revision (and therefore HasIdentityDrift): confirming or
// removing an account identity changes the is_from_me flag baked into
// message Parquet shards, which the lightweight identity-only refresh does
// not re-derive. Account-identity drift must always take the full-rebuild
// path.
func derivedDriftOnly(staleness cacheStaleness) bool {
	return !staleness.FullRebuild && (staleness.HasIdentityDrift || staleness.HasConversationParticipantDrift ||
		staleness.HasConversationTypeDrift || staleness.HasUnsentDrift || staleness.HasParticipantIdentifierDrift ||
		staleness.HasParticipantDisplayNameDrift || staleness.HasPersonDisplayNameDrift) &&
		!staleness.HasNew && !staleness.HasDeleted &&
		!staleness.HasUpdated && !staleness.HasAccountIdentityDrift &&
		!staleness.HasDerivedDataDrift && !staleness.HasRelatedRowDrift
}

func relatedDriftOnly(staleness cacheStaleness) bool {
	return staleness.HasUsablePublication && staleness.HasRelatedRowDrift &&
		!staleness.FullRebuild && !staleness.HasNew && !staleness.HasDeleted &&
		!staleness.HasUpdated && !staleness.HasDerivedDataDrift &&
		!staleness.HasIdentityDrift && !staleness.HasAccountIdentityDrift &&
		!staleness.HasConversationParticipantDrift && !staleness.HasConversationTypeDrift && !staleness.HasUnsentDrift &&
		!staleness.HasParticipantIdentifierDrift && !staleness.HasParticipantDisplayNameDrift &&
		!staleness.HasPersonDisplayNameDrift
}

// refreshIdentityDatasetsOnly rebuilds every identity-derived dataset while
// leaving immutable message facts untouched. The caller already holds the
// exclusive cross-process cache builder lock.
func refreshIdentityDatasetsOnly(
	ctx context.Context,
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return refreshDerivedDatasetsOnly(
		ctx,
		dbPath,
		analyticsDir,
		false,
		builderOverrides...,
	)
}

// buildCacheLocked exports and publishes a cache while the caller holds the
// exclusive cross-process cache builder lock. Publication takes policy R then
// cache W after staging finishes to replace datasets and write the marker.
func buildCacheLocked(
	ctx context.Context,
	dbPath, analyticsDir string,
	fullRebuild, recheckStaleness bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return buildCacheLockedWithOptions(ctx, dbPath, analyticsDir, cacheBuildOptions{
		fullRebuild:         fullRebuild,
		recheckStaleness:    recheckStaleness,
		explicitFullRebuild: fullRebuild && !recheckStaleness,
	}, builderOverrides...)
}

func buildCacheLockedWithOptions(
	ctx context.Context,
	dbPath, analyticsDir string,
	opts cacheBuildOptions,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	return withFullBuildFallback(ctx, func() (*buildResult, error) {
		return buildCacheLockedAttempt(ctx, dbPath, analyticsDir, opts, builderOverrides...)
	}, dbPath, analyticsDir, builderOverrides...)
}

// withFullBuildFallback runs build and finishes with a full build when a
// derived refresh inside it finds changes it cannot repair. A sync can commit
// after the staleness check selects that refresh. The caller holds the builder
// lock, and build's own resources are released before the full build starts.
func withFullBuildFallback(
	ctx context.Context,
	build func() (*buildResult, error),
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*buildResult, error) {
	result, err := build()
	if ctx.Err() != nil {
		return result, err
	}
	// A derived refresh can escalate while keeping committed mail records.
	// A failed file comparison must retry without reading the suspect files.
	opts := cacheBuildOptions{fullRebuild: true}
	switch {
	case errors.Is(err, errCacheReuse):
		opts.retryFromSource = true
		opts.reason = errCacheReuse.Error()
	case errors.Is(err, ErrDerivedRefreshRequiresFullBuild):
		opts.reason = err.Error()
	default:
		return result, err
	}
	fmt.Printf("%s. Forcing full rebuild...\n", opts.reason)
	return buildCacheLockedAttempt(ctx, dbPath, analyticsDir, opts, builderOverrides...)
}

func buildCacheLockedAttempt(
	ctx context.Context,
	dbPath, analyticsDir string,
	opts cacheBuildOptions,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (result *buildResult, buildErr error) {
	fullRebuild := opts.fullRebuild
	recheckStaleness := opts.recheckStaleness
	rebuildReason := opts.reason

	// Callers pass the configured DSN, which may be a file: URI; everything
	// below (read-only sqlite opens, the DuckDB attach, filepath.Dir for the
	// staging dir) needs a plain filesystem path.
	var err error
	dbPath, err = resolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	if err := cleanupStaleCacheStaging(analyticsDir); err != nil {
		return nil, err
	}
	if recheckStaleness {
		staleness := cacheNeedsBuildLocked(ctx, dbPath, analyticsDir)
		if !staleness.NeedsBuild {
			return &buildResult{Skipped: true, OutputDir: analyticsDir}, nil
		}
		if derivedDriftOnly(staleness) {
			return refreshIdentityDatasetsOnly(ctx, dbPath, analyticsDir, builderOverrides...)
		}
		if relatedDriftOnly(staleness) {
			return refreshDerivedDatasetsOnly(ctx, dbPath, analyticsDir,
				true, builderOverrides...)
		}
		fullRebuild = staleness.FullRebuild
		opts.reusePartitions = staleness.HasUsablePublication
		rebuildReason = staleness.Reason
	}

	// Load sync state for incremental updates and for retaining committed
	// message_records across automatic full rebuilds.
	var lastMessageID int64
	var previousState syncState
	var hasPreviousState bool
	var reuseRoot string
	var committedRecordsState syncState
	var hasCommittedRecordsState bool
	var fullRecordsReason string
	readiness, err := query.InspectCacheReadiness(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("inspect analytics cache before build: %w", err)
	}
	switch {
	case opts.retryFromSource:
		fullRecordsReason = opts.reason
	case opts.explicitFullRebuild:
		fullRecordsReason = "explicit full rebuild"
	case readiness != query.CacheReady:
		fullRecordsReason = fmt.Sprintf("cache %s", readiness)
	default:
		state, err := query.ReadCacheSyncState(analyticsDir)
		if err != nil {
			return nil, fmt.Errorf("read analytics cache state before build: %w", err)
		}
		if state.SchemaVersion != cacheSchemaVersion {
			if !fullRebuild {
				fmt.Printf("Cache schema version mismatch (have v%d, need v%d). Forcing full rebuild.\n",
					state.SchemaVersion, cacheSchemaVersion)
			}
			fullRebuild = true
			rebuildReason = fmt.Sprintf("cache schema v%d != v%d", state.SchemaVersion, cacheSchemaVersion)
			fullRecordsReason = rebuildReason
		} else if state.FullRebuildRequired {
			if !fullRebuild {
				fmt.Println("Previous build published a partial snapshot. Forcing full rebuild...")
			}
			fullRebuild = true
			rebuildReason = "previous build published a partial snapshot"
			fullRecordsReason = rebuildReason
		} else {
			committedRecordsState = state
			hasCommittedRecordsState = true
			if fullRebuild && opts.reusePartitions {
				reuseRoot = analyticsDir
			} else if !fullRebuild {
				previousState = state
				hasPreviousState = true
				lastMessageID = state.LastMessageID
			}
		}
	}

	// Read the identity revision and computed participant clusters through
	// their own short-lived connection, before the SQLite snapshot below pins
	// a read transaction. ParticipantClusters does its own graph traversal in
	// Go (internal/store), so it cannot be expressed as a COPY query the way
	// owner_participants can.
	//
	// Invariant: the identity revision is read before (or atomically with) the
	// cluster snapshot and before the message-export snapshot is pinned. A
	// concurrent identity mutation therefore makes the stamped revision LAG
	// the store, which HasIdentityDrift detects on the next staleness check —
	// the cache self-heals. Never move this read after the export. The same
	// invariant applies to the derived-data, account-identity,
	// participant-identifier, and participant display-name revisions read
	// alongside it: this full build exports those facts from the current store
	// state, so stamping a lagging revision here is likewise self-healing — the
	// matching staleness check catches it on the next pass.
	identityStore, err := store.OpenContext(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("open store for identity export: %w", err)
	}
	identityRevision, err := identityStore.IdentityRevision()
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read identity revision: %w", err)
	}
	derivedDataRevision, policyDerivedRevisionCount, err := readStoreDerivedPolicyMetadata(ctx, identityStore)
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read derived-data revision: %w", err)
	}
	accountIdentityRevision, err := identityStore.AccountIdentityRevision()
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read account identity revision: %w", err)
	}
	if hasPreviousState && !fullRebuild &&
		accountIdentityRevision != previousState.AccountIdentityRevision {
		// Canonical links can reuse message facts; account attribution cannot.
		fmt.Println("Account identities changed. Forcing full rebuild...")
		fullRebuild = true
		rebuildReason = "account identities changed"
		lastMessageID = 0
	}
	participantIdentifierRevision, err := identityStore.ParticipantIdentifierRevisionContext(ctx)
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read participant identifier revision: %w", err)
	}
	participantDisplayNameRevision, err := identityStore.ParticipantDisplayNameRevision()
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read participant display-name revision: %w", err)
	}
	personDisplayNameRevision, err := identityStore.PersonDisplayNameRevision()
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read person display-name revision: %w", err)
	}
	participantClusters, err := identityStore.ParticipantClusters(ctx)
	if err != nil {
		_ = identityStore.Close()
		return nil, fmt.Errorf("read participant clusters: %w", err)
	}
	if err := identityStore.Close(); err != nil {
		return nil, fmt.Errorf("close store after identity export: %w", err)
	}

	// Keep metadata reads and every source-table export on one SQLite snapshot.
	// On platforms with sqlite_scanner, sqlite_query preserves native SQLite
	// indexes while the surrounding DuckDB transaction pins the same snapshot
	// for the COPY statements. The CSV fallback reads through one SQLite
	// transaction before exposing the static files to DuckDB.
	staging, err := newCacheStaging(analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = staging.cleanup() }()
	staging.policyDBPath = dbPath

	policy := duckdbutil.BuilderPolicyWithOverrides(
		filepath.Join(staging.root, "duckdb-tmp"),
		firstBuilderOverrides(builderOverrides),
	)
	defer func() { buildErr = duckdbutil.BuilderError(buildErr, policy) }()
	db, err := duckdbutil.Open(ctx, policy)
	if err != nil {
		return nil, err
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	textRepairs := &cacheTextRepairs{}
	if err := registerCacheTextFunctions(ctx, db, textRepairs); err != nil {
		return nil, err
	}
	if buildCacheBeforeSnapshotHook != nil {
		buildCacheBeforeSnapshotHook()
	}
	sourceSnapshot, err := openCacheSourceSnapshot(ctx, db, dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sourceSnapshot.Close() }()

	// Record the freshness boundary immediately before the first source read.
	// A sync or deletion that finishes after this instant may not be represented
	// by the snapshot and must invalidate the cache on the next check.
	exportStarted := cacheExportNow()
	cacheWatermark := exportStarted.UTC().Truncate(time.Second)

	conversationPolicyRevision, snapshotDerivedDataRevision, snapshotPolicyDerivedCount, err := readSnapshotPolicyMetadata(ctx, sourceSnapshot)
	if err != nil {
		return nil, err
	}
	groupingRevision, err := store.ConversationGroupingRevision(ctx, sourceSnapshot)
	if err != nil {
		return nil, err
	}
	// If only pure conversation policy transitions occurred between reading
	// identityStore and pinning sourceSnapshot, advance our baseline pair to
	// match sourceSnapshot so the build already accounts for those transitions.
	if snapshotDerivedDataRevision >= derivedDataRevision &&
		snapshotPolicyDerivedCount >= policyDerivedRevisionCount &&
		(snapshotDerivedDataRevision-snapshotPolicyDerivedCount) == (derivedDataRevision-policyDerivedRevisionCount) {
		derivedDataRevision = snapshotDerivedDataRevision
		policyDerivedRevisionCount = snapshotPolicyDerivedCount
	}
	if hasPreviousState && conversationPolicyRevision != previousState.ConversationPolicyRevision {
		fullRebuild = true
		rebuildReason = "conversation policy changed"
		lastMessageID = 0
	}
	var maxMessageID sql.NullInt64
	var lastCompletedSyncRunID int64
	var relatedChangeSeq int64
	var syncCounters cacheSyncCounters
	// Use indexed query: id is PRIMARY KEY, sent_at has an index
	maxIDQuery := `SELECT MAX(id) FROM messages WHERE sent_at IS NOT NULL`
	if err := sourceSnapshot.QueryRowContext(ctx, maxIDQuery).Scan(&maxMessageID); err != nil {
		return nil, fmt.Errorf("get max message id: %w", err)
	}
	maxID := int64(0)
	if maxMessageID.Valid {
		maxID = maxMessageID.Int64
	}
	var hasSyncRunsTable int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'sync_runs'
	`).Scan(&hasSyncRunsTable); err != nil {
		return nil, fmt.Errorf("check sync_runs table: %w", err)
	}
	if hasSyncRunsTable > 0 {
		if err := sourceSnapshot.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(id), 0) FROM sync_runs
			WHERE status = 'completed' AND completed_at IS NOT NULL
		`).Scan(&lastCompletedSyncRunID); err != nil {
			return nil, fmt.Errorf("get last completed sync run id: %w", err)
		}
		if syncCounters, err = readCacheSyncCountersContext(ctx, sourceSnapshot); err != nil {
			return nil, fmt.Errorf("get cache sync counters: %w", err)
		}
	}
	var hasRelatedChangeJournal int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'cache_related_change_journal'
	`).Scan(&hasRelatedChangeJournal); err != nil {
		return nil, fmt.Errorf("check cache related-change journal: %w", err)
	}
	if hasRelatedChangeJournal > 0 {
		if err := sourceSnapshot.QueryRowContext(ctx, `
			SELECT COALESCE((SELECT seq FROM sqlite_sequence
				WHERE name = 'cache_related_change_journal'), 0)
		`).Scan(&relatedChangeSeq); err != nil {
			return nil, fmt.Errorf("read cache related-change sequence: %w", err)
		}
	}
	// Messages at or below the committed boundary, counted once and reused
	// for the expected total of an incremental build.
	var coveredCount int64
	coveredCounted := false
	if !fullRebuild && hasPreviousState && hasSyncRunsTable > 0 {
		updatesChanged := syncCounters.updates != previousState.LastCacheUpdateCount
		additionsRegressed := hasRelatedChangeJournal == 0 && syncCounters.additions < previousState.LastCacheAdditionCount
		populationChanged := false
		if hasRelatedChangeJournal == 0 && syncCounters.additions != previousState.LastCacheAdditionCount {
			if err := sourceSnapshot.QueryRowContext(ctx, coveredCacheMessageCountSQL(), previousState.LastMessageID).
				Scan(&coveredCount); err != nil {
				return nil, fmt.Errorf("check cached message population: %w", err)
			}
			coveredCounted = true
			populationChanged = coveredCount != previousState.ArchivedMessageCount
		}
		if updatesChanged || additionsRegressed || populationChanged {
			fmt.Println("Existing cached messages changed. Forcing full rebuild...")
			fullRebuild = true
			rebuildReason = "existing cached messages changed"
			lastMessageID = 0
		}
	}

	var relatedKinds relatedChangeKinds
	if hasPreviousState && !fullRebuild && relatedChangeSeq > previousState.LastRelatedChangeSeq {
		relatedKinds, err = inspectRelatedChangeKinds(ctx, sourceSnapshot,
			previousState.LastRelatedChangeSeq, relatedChangeSeq, previousState.LastMessageID)
		if err != nil {
			return nil, err
		}
		if relatedKinds.other {
			fullRebuild = true
			rebuildReason = "cached message facts changed"
			lastMessageID = 0
			relatedKinds = relatedChangeKinds{}
		}
	}
	if hasPreviousState && !fullRebuild && maxID > lastMessageID &&
		identityRevision != previousState.IdentityRevision {
		// Rebuilding canonical edges reads recipients for old messages too.
		// Export their complete population alongside the new message shards.
		relatedKinds.recipients = true
	}
	repairRelated := relatedKinds.recipients || relatedKinds.labels || relatedKinds.attachments || relatedKinds.mailboxState || relatedKinds.records
	if hasPreviousState && !fullRebuild && hasSyncRunsTable > 0 && hasRelatedChangeJournal == 0 &&
		syncCounters.additions != previousState.LastCacheAdditionCount &&
		maxID <= previousState.LastMessageID && !repairRelated {
		// Without journaled child changes there is no bounded repair for an
		// addition already inside the committed message boundary.
		fullRebuild = true
		rebuildReason = "untracked addition within cached message boundary"
		lastMessageID = 0
	}
	if hasPreviousState && maxID <= lastMessageID && !fullRebuild && repairRelated {
		if err := sourceSnapshot.Close(); err != nil {
			return nil, fmt.Errorf("close SQLite snapshot before related repair: %w", err)
		}
		return refreshDerivedDatasetsOnly(ctx, dbPath, analyticsDir,
			true, builderOverrides...)
	}
	if hasPreviousState && maxID <= lastMessageID && !fullRebuild {
		if err := sourceSnapshot.Close(); err != nil {
			return nil, fmt.Errorf("close SQLite snapshot after metadata check: %w", err)
		}
		if identityRevision != previousState.IdentityRevision {
			return refreshDerivedDatasetsOnly(ctx, dbPath, analyticsDir, false, builderOverrides...)
		}
		return &buildResult{Skipped: true, OutputDir: analyticsDir}, nil
	}

	replaceAll := fullRebuild || !hasPreviousState
	if replaceAll {
		lastMessageID = 0
	}
	var expectedBatchCount, expectedTotalCount int64
	expectedCountQuery := "SELECT COUNT(*) FROM messages WHERE " +
		exportableMessageWhere("") + " AND id <= ? AND id > ?"
	if err := sourceSnapshot.QueryRowContext(ctx, expectedCountQuery, maxID, lastMessageID).Scan(&expectedBatchCount); err != nil {
		return nil, fmt.Errorf("count expected staged messages: %w", err)
	}
	if coveredCounted && !replaceAll {
		expectedTotalCount = coveredCount + expectedBatchCount
	} else {
		expectedTotalQuery := "SELECT COUNT(*) FROM messages WHERE " +
			exportableMessageWhere("") + " AND id <= ?"
		if err := sourceSnapshot.QueryRowContext(ctx, expectedTotalQuery, maxID).Scan(&expectedTotalCount); err != nil {
			return nil, fmt.Errorf("count expected cached messages: %w", err)
		}
	}
	if buildCacheAfterSnapshotHook != nil {
		buildCacheAfterSnapshotHook()
	}
	var attachmentMIMEColumnCount int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('attachments') WHERE name = 'mime_type'
	`).Scan(&attachmentMIMEColumnCount); err != nil {
		return nil, fmt.Errorf("inspect attachment MIME schema: %w", err)
	}
	sourceSnapshot.hasAttachmentMIME = attachmentMIMEColumnCount > 0
	var attachmentMetadataColumnCount int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('attachments') WHERE name = 'attachment_metadata'
	`).Scan(&attachmentMetadataColumnCount); err != nil {
		return nil, fmt.Errorf("inspect attachment metadata schema: %w", err)
	}
	sourceSnapshot.hasAttachmentMetadata = attachmentMetadataColumnCount > 0
	var messageSourceAttributionColumnCount int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('messages')
		WHERE name = 'source_is_from_me'
	`).Scan(&messageSourceAttributionColumnCount); err != nil {
		return nil, fmt.Errorf("inspect message attribution schema: %w", err)
	}
	messageSourceAttribution := "COALESCE(m.is_from_me, FALSE)"
	if messageSourceAttributionColumnCount > 0 {
		messageSourceAttribution = "COALESCE(m.source_is_from_me, FALSE)"
	}
	sourceSnapshot.hasMessageSourceAttribution = messageSourceAttributionColumnCount > 0
	var accountAttributionColumnCount int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('messages')
		WHERE name IN ('account_address', 'account_path')
	`).Scan(&accountAttributionColumnCount); err != nil {
		return nil, fmt.Errorf("inspect message account attribution schema: %w", err)
	}
	sourceSnapshot.hasAccountAttribution = accountAttributionColumnCount == 2
	var recipientEnvelopeColumnCount int
	if err := sourceSnapshot.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('message_recipients')
		WHERE name = 'email_address'
	`).Scan(&recipientEnvelopeColumnCount); err != nil {
		return nil, fmt.Errorf("inspect recipient envelope schema: %w", err)
	}
	sourceSnapshot.hasRecipientEnvelope = recipientEnvelopeColumnCount > 0
	if err := inspectRelatedSnapshotColumns(ctx, sourceSnapshot); err != nil {
		return nil, err
	}
	publicationPlan := cachePublishPlanForMode(replaceAll)
	for dataset, changed := range relatedKinds.datasets() {
		if changed {
			delete(publicationPlan.Append, dataset)
			publicationPlan.Replace[dataset] = true
		}
	}
	afterMessageIDs := make(map[string]int64)
	for _, dataset := range []string{"mailbox_state", "message_recipients", "message_labels", tableAttachments, tableLabels} {
		if publicationPlan.Append[dataset] {
			afterMessageIDs[dataset] = lastMessageID
		} else {
			afterMessageIDs[dataset] = 0
		}
	}
	if replaceAll {
		if rebuildReason != "" {
			slog.InfoContext(ctx, "starting full analytics cache rebuild", "reason", rebuildReason)
			fmt.Printf("Building analytics cache (%s)...\n", rebuildReason)
		} else {
			fmt.Println("Building analytics cache...")
		}
	} else {
		fmt.Println("Updating analytics cache...")
	}
	buildStart := time.Now()

	if err := stageMeetingGroups(ctx, sourceSnapshot, maxID); err != nil {
		return nil, err
	}
	// Bodies are read before Prepare, which closes the CSV fallback's SQLite
	// snapshot. Keep committed records for unchanged messages whenever a ready,
	// schema-matching publication exists and the build is not an explicit
	// --full-rebuild; per-message journal entries cover body and attachment
	// edits while last_modified covers message edits.
	recordsRefresh := mailRecordsRefresh{
		Reason:       fullRecordsReason,
		ShowProgress: true,
	}
	if hasCommittedRecordsState {
		switch {
		case committedRecordsState.LastMessageID <= 0:
			recordsRefresh.Reason = "no previously cached messages"
		case hasRelatedChangeJournal > 0 && relatedChangeSeq < committedRecordsState.LastRelatedChangeSeq:
			recordsRefresh.Reason = "related-change journal reset"
		case replaceAll && hasRelatedChangeJournal == 0:
			recordsRefresh.Reason = "related-change journal unavailable"
		case !replaceAll && relatedKinds.attachments && hasRelatedChangeJournal == 0:
			recordsRefresh.Reason = "related-change journal unavailable"
		default:
			recordsRefresh.KeepThrough = min(committedRecordsState.LastMessageID, maxID)
			recordsRefresh.Since = committedRecordsState.LastSyncAt
			recordsRefresh.JournalAfter = committedRecordsState.LastRelatedChangeSeq
			recordsRefresh.Reason = ""
		}
	}
	export := cacheExport{root: staging.root, committed: reuseRoot}
	if _, err := stageMailRecords(ctx, sourceSnapshot, analyticsDir, recordsRefresh, maxID); err != nil {
		return nil, export.retryWithoutReuse(ctx, err)
	}
	publicationPlan.Replace[tableMessageRecords] = true
	if err := sourceSnapshot.Prepare(ctx, maxID, afterMessageIDs); err != nil {
		return nil, err
	}

	exportDB := sourceSnapshot.DuckDB()
	unsentFingerprint, err := stageUnsentMessages(ctx, sourceSnapshot, maxID)
	if err != nil {
		return nil, err
	}
	repairActivity := relatedKinds.recipients
	if !replaceAll {
		// The staleness decision precedes the pinned snapshot. Recheck the
		// committed IDs before acknowledging its new unsent fingerprint.
		coveredFingerprint, err := messageIDsFingerprint(ctx, exportDB, `SELECT message_id FROM tmp_unsent_messages
			WHERE message_id <= ? ORDER BY message_id`, previousState.LastMessageID)
		if err != nil {
			return nil, fmt.Errorf("fingerprint covered unsent messages: %w", err)
		}
		// A link committed since append planning changes the grouping key
		// baked into retained activity shards, even with an empty roster.
		repairActivity = repairActivity || coveredFingerprint != previousState.UnsentFingerprint ||
			groupingRevision != previousState.ConversationGroupingRevision
	}

	// Every COPY targets a same-filesystem sibling staging directory. Live
	// Parquet and its commit marker remain untouched until verification passes.
	for _, subdir := range query.RequiredParquetDirs {
		if err := os.MkdirAll(filepath.Join(staging.root, subdir), 0755); err != nil {
			return nil, fmt.Errorf("create %s dir: %w", subdir, err)
		}
	}

	// Build WHERE clause for incremental exports
	idFilter := fmt.Sprintf(" AND TRY_CAST(m.id AS BIGINT) <= %d", maxID)
	if !replaceAll && lastMessageID > 0 {
		idFilter += fmt.Sprintf(" AND TRY_CAST(m.id AS BIGINT) > %d", lastMessageID)
	}

	// runExport runs one dataset export and prints timing info.
	runExport := func(label string, export func() error) error {
		start := time.Now()
		fmt.Printf("  %-25s", label+"...")
		if err := export(); err != nil {
			fmt.Println()
			return query.HintRepairEncoding(err)
		}
		fmt.Printf(" done (%s)\n", time.Since(start).Round(time.Millisecond))
		return nil
	}

	// Export each table separately - this is MUCH faster than joining during export
	// because DuckDB can use SQLite indexes efficiently for simple queries

	if err := exportRelatedDatasets(ctx, exportDB, sourceSnapshot,
		maxID, export, afterMessageIDs); err != nil {
		return nil, err
	}
	if err := runExport(tableMessageRecords, func() error {
		return exportMailRecords(ctx, sourceSnapshot, export)
	}); err != nil {
		return nil, fmt.Errorf("export message records: %w", err)
	}

	// 4. Export participants
	copyDataset := func(table, selectSQL string) func() error {
		return func() error {
			return export.dataset(ctx, exportDB, table, table+".parquet", selectSQL)
		}
	}
	if err := runExport(tableParticipants, copyDataset(tableParticipants, sourceSnapshot.participantsExportSelectSQL())); err != nil {
		return nil, fmt.Errorf("export participants: %w", err)
	}
	if err := runExport(tableParticipantIdentifiers, copyDataset(tableParticipantIdentifiers, sourceSnapshot.participantIdentifiersExportSelectSQL())); err != nil {
		return nil, fmt.Errorf("export participant identifiers: %w", err)
	}
	if err := runExport(tablePersonDisplayNames, copyDataset(tablePersonDisplayNames, sourceSnapshot.personDisplayNamesExportSelectSQL())); err != nil {
		return nil, fmt.Errorf("export person names: %w", err)
	}

	// Owner participants: every participant row that a confirmed
	// account_identities address resolves to for its source (see
	// ownerParticipantsSelectSQL for the resolution rules). Always fully
	// replaced (not filtered by lastMessageID) since identities are cheap to
	// recompute and independent of the message ID watermark.
	primaryEmailPresence := sourceSnapshot.identityPresenceSQL("email_address", "primary_email_present")
	if err := runExport(tableOwnerParticipants, copyDataset(tableOwnerParticipants, ownerParticipantsSelectSQL(primaryEmailPresence))); err != nil {
		return nil, fmt.Errorf("export owner participants: %w", err)
	}

	// Participant clusters: participant_id -> canonical (smallest member)
	// cluster ID, computed in Go (ParticipantClusters does graph traversal
	// that SQL cannot express directly) and staged through a DuckDB temp
	// table so it can be COPYed to Parquet like every other dataset. Always
	// written, even when there are no linked participants, so the dataset
	// directory required by RequiredParquetDirs always exists.
	if err := stageParticipantClusters(ctx, exportDB, participantClusters); err != nil {
		return nil, err
	}
	if err := runExport(tableParticipantClusters, copyDataset(tableParticipantClusters, participantClustersSelectSQL)); err != nil {
		return nil, fmt.Errorf("export participant clusters: %w", err)
	}
	if _, err := exportDB.Exec(`DROP TABLE tmp_participant_clusters`); err != nil {
		return nil, fmt.Errorf("drop participant clusters temp table: %w", err)
	}

	if err := runExport(tableConversationParticipants, copyDataset(tableConversationParticipants, conversationParticipantsSelectSQL(maxID))); err != nil {
		return nil, fmt.Errorf("export conversation participants: %w", err)
	}

	// 6. Export sources
	if err := runExport("sources", copyDataset("sources", fmt.Sprintf(`SELECT
			id,
			COALESCE(%s, '') as account_email,
			COALESCE(%s, 'gmail') as source_type
		FROM sqlite_db.sources`, sourceSnapshot.identityExportSQL("identifier"), sourceSnapshot.textSQL("source_type")))); err != nil {
		return nil, fmt.Errorf("export sources: %w", err)
	}

	// 7. Export conversations (for Gmail thread IDs)
	if err := runExport(tableConversations, copyDataset(tableConversations, sourceSnapshot.conversationsExportSelectSQL(maxID))); err != nil {
		return nil, fmt.Errorf("export conversations: %w", err)
	}

	if buildCacheBeforeMessagesExportHook != nil {
		if err := buildCacheBeforeMessagesExportHook(); err != nil {
			return nil, err
		}
	}

	// 8. Export messages (partitioned by year) into staging.
	messagesDir := filepath.Join(staging.root, tableMessages)

	messagesRelation, err := sourceSnapshot.messageSliceRelation(ctx, "messages", "id", lastMessageID, maxID)
	if err != nil {
		return nil, err
	}
	recipientsRelation, err := sourceSnapshot.messageSliceRelation(ctx, "message_recipients", "message_id", lastMessageID, maxID)
	if err != nil {
		return nil, err
	}
	messageAttribution, messageOwnerParticipant := messageCacheAttributionSQL(
		messageSourceAttribution, recipientsRelation,
		sourceSnapshot.hasMessageSourceAttribution,
		sourceSnapshot.hasRecipientEnvelope,
		sourceSnapshot.identityPresenceSQL("email_address", "envelope_present"),
		primaryEmailPresence,
	)

	columns := messageExportColumns(sourceSnapshot, messageOwnerParticipant, messageAttribution)
	if err := runExport(tableMessages, func() error {
		filter := exportableMessageWhere("m") + idFilter
		prefix, from, fields := "", messagesRelation+" m", columns
		if reuseRoot != "" {
			// Resolve the same ownership predicates on narrow rows. Carrying
			// every snippet and header through the correlated identity joins
			// can spill many times the size of the finished cache.
			prefix = fmt.Sprintf(`WITH attribution AS MATERIALIZED (
				SELECT m.id, %s AS owner_participant_id, %s AS is_from_me
				FROM %s m WHERE %s
			) `, messageOwnerParticipant, messageAttribution, messagesRelation, filter)
			fields = messageExportColumns(sourceSnapshot, "a.owner_participant_id", "a.is_from_me")
			from += " JOIN attribution a ON a.id = m.id"
		}
		projection := prefix + fmt.Sprintf(`SELECT %s,
			CAST(EXTRACT(YEAR FROM m.sent_at) AS INTEGER) AS year,
			CAST(EXTRACT(MONTH FROM m.sent_at) AS INTEGER) AS month
			FROM %s WHERE %s`, fields, from, filter)
		return export.messages(ctx, exportDB, projection)
	}); err != nil {
		return nil, fmt.Errorf("export messages: %w", err)
	}

	// An archive with no exportable messages produces no partitioned Parquet
	// at all (COPY ... PARTITION_BY writes nothing for zero rows), which
	// would make every read_parquet over the messages glob error on a
	// running daemon — e.g. right after removing the last account. Write one
	// empty, schema-compatible shard so queries return zero rows instead.
	// Only the cleared-directory builds need this; an incremental no-op
	// leaves the previous shards in place.
	if expectedTotalCount == 0 && replaceAll {
		// Same column list as the partitioned export minus the year
		// partition column, which hive_partitioning derives from the path.
		if err := copyParquet(ctx, exportDB, filepath.Join(messagesDir, "year=0"), "empty.parquet", `SELECT `+columns+`,
				CAST(EXTRACT(MONTH FROM m.sent_at) AS INTEGER) as month
			FROM sqlite_db.messages m
			WHERE 1 = 0`); err != nil {
			return nil, fmt.Errorf("export empty messages shard: %w", err)
		}
	}

	buildMode := identityindex.ModeIncremental
	if replaceAll {
		buildMode = identityindex.ModeFull
	}
	if repairActivity && !replaceAll {
		buildMode = identityindex.ModeAppendRepair
		delete(publicationPlan.Append, identityindex.DatasetActivity)
		publicationPlan.Replace[identityindex.DatasetActivity] = true
	}
	derived, err := identityindex.Build(ctx, exportDB, identityindex.BuildOptions{
		UnsentMessages:       "tmp_unsent_messages",
		MeetingGroups:        "tmp_meeting_groups",
		Mode:                 buildMode,
		ReuseUnchanged:       reuseRoot != "",
		CommittedRoot:        analyticsDir,
		StagedBaseRoot:       staging.root,
		ReplacedBaseDatasets: publicationPlan.Replace,
		OutputRoot:           staging.root,
		EffectiveAt:          cacheWatermark,
		Progress:             reportIdentityBuildProgress,
	})
	if err != nil {
		return nil, export.retryWithoutReuse(ctx, fmt.Errorf("build identity index: %w", err))
	}
	reportRelationshipActivityStats(derived.Activity)

	fmt.Printf("  %-25s %s\n", "Total:", time.Since(buildStart).Round(time.Millisecond))

	stagedCount, err := countStagedMessages(exportDB, messagesDir, replaceAll)
	if err != nil {
		return nil, err
	}
	if stagedCount != expectedBatchCount {
		return nil, fmt.Errorf("staged message row count %d does not match SQLite snapshot count %d; retry",
			stagedCount, expectedBatchCount)
	}
	if err := validateStagedReplacementDatasets(exportDB, staging.root, publicationPlan); err != nil {
		return nil, err
	}
	// Stamped with the same snapshot and watermark the export used, so the
	// committed marker describes exactly the types baked into the staged
	// activity rows and conversations dataset.
	typesFingerprint, err := fingerprintConversationTypesFromSnapshot(
		ctx,
		exportDB,
		maxID,
	)
	if err != nil {
		return nil, err
	}
	if err := sourceSnapshot.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite cache snapshot: %w", err)
	}
	// Release the build DuckDB instance before publication (and before any
	// policy reconciliation opens its own bounded DuckDB instance).
	if err := db.Close(); err != nil {
		return nil, fmt.Errorf("close DuckDB cache builder: %w", err)
	}
	db = nil
	if buildCacheBeforeStateWriteHook != nil {
		buildCacheBeforeStateWriteHook()
	}
	partialSnapshot := false
	if hasSyncRunsTable > 0 {
		checkDB, openErr := openCacheSourceReadOnly(dbPath)
		if openErr != nil {
			return nil, fmt.Errorf("reopen sqlite for cache consistency check: %w", openErr)
		}
		currentCounters, counterErr := readCacheSyncCounters(checkDB)
		closeErr := checkDB.Close()
		if counterErr != nil {
			return nil, fmt.Errorf("recheck cache sync counters: %w", counterErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close sqlite after cache consistency check: %w", closeErr)
		}
		if currentCounters != syncCounters {
			// The journal tracks children committed after their parent was
			// exported. Keep the snapshot watermarks so the next build can
			// append new messages or repair those children. Legacy archives
			// without a journal still need a conservative full repair.
			partialSnapshot = hasRelatedChangeJournal == 0
			level := slog.LevelInfo
			if partialSnapshot {
				level = slog.LevelWarn
			}
			slog.Log(ctx, level,
				"sync counters changed during cache export; published read snapshot",
				"full_rebuild_required", partialSnapshot,
				"additions", fmt.Sprintf("%d→%d", syncCounters.additions, currentCounters.additions),
				"updates", fmt.Sprintf("%d→%d", syncCounters.updates, currentCounters.updates),
				"elapsed", time.Since(exportStarted).Round(time.Second))
		}
	}

	// Save sync state using the pre-export watermark so any deletion
	// that occurs during or after the build is detected as stale.
	state := syncState{
		ConversationPolicyRevision:          conversationPolicyRevision,
		ConversationGroupingRevision:        groupingRevision,
		ArchivedMessageCount:                expectedTotalCount,
		LastMessageID:                       maxID,
		LastSyncAt:                          cacheWatermark,
		SchemaVersion:                       cacheSchemaVersion,
		LastCompletedSyncRunID:              lastCompletedSyncRunID,
		LastCacheAdditionCount:              syncCounters.additions,
		LastCacheUpdateCount:                syncCounters.updates,
		LastRelatedChangeSeq:                relatedChangeSeq,
		IdentityRevision:                    identityRevision,
		DerivedDataRevision:                 derivedDataRevision,
		AccountIdentityRevision:             accountIdentityRevision,
		ParticipantIdentifierRevision:       participantIdentifierRevision,
		ParticipantDisplayNameRevision:      participantDisplayNameRevision,
		PersonDisplayNameRevision:           personDisplayNameRevision,
		ConversationParticipantsFingerprint: derived.ConversationParticipantsFingerprint,
		ConversationTypesFingerprint:        typesFingerprint,
		UnsentFingerprint:                   unsentFingerprint,
		Stats:                               derived.Stats,
		FullRebuildRequired:                 partialSnapshot,
	}
	stateData, err := json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal sync state: %w", err)
	}
	publishErr := publishCache(ctx, staging, analyticsDir, publicationPlan, stateData)
	if publishErr != nil && replaceAll && errors.Is(publishErr, store.ErrConversationPolicyStale) {
		reconcileState := fullBuildPolicyReconcileState{
			baseDerivedRevision:     derivedDataRevision,
			basePolicyDerivedCount:  policyDerivedRevisionCount,
			hasRelatedChangeJournal: hasRelatedChangeJournal > 0,
			expectedBatchCount:      expectedBatchCount,
			builderOverrides:        builderOverrides,
			textRepairs:             textRepairs,
		}
		for attempt := 1; attempt <= maxFullBuildPolicyReconcileAttempts; attempt++ {
			if mismatch, ok := errors.AsType[*cachePolicyRevisionMismatchError](publishErr); ok {
				slog.InfoContext(ctx,
					"conversation policy revision changed during full cache rebuild; reconciling policy-dependent datasets",
					"attempt", attempt,
					"max_attempts", maxFullBuildPolicyReconcileAttempts,
					"expected_revision", mismatch.staged,
					"live_revision", mismatch.live,
				)
			}
			reconciled, skipReason, reconcileErr := reconcileFullBuildConversationPolicy(
				ctx, dbPath, staging, analyticsDir, publicationPlan, &state, &reconcileState,
			)
			if reconcileErr != nil {
				return nil, reconcileErr
			}
			if !reconciled {
				slog.WarnContext(ctx,
					"skipping in-staging policy reconciliation after full cache rebuild",
					"reason", skipReason,
					"error", publishErr,
				)
				break
			}
			stateData, err = json.Marshal(state, json.Deterministic(true))
			if err != nil {
				return nil, fmt.Errorf("marshal reconciled sync state: %w", err)
			}
			publishErr = publishCache(ctx, staging, analyticsDir, publicationPlan, stateData)
			if publishErr == nil || !errors.Is(publishErr, store.ErrConversationPolicyStale) {
				break
			}
		}
	}
	if publishErr != nil {
		if mismatch, ok := errors.AsType[*cachePolicyRevisionMismatchError](publishErr); ok {
			slog.WarnContext(ctx,
				"analytics cache publication rejected: conversation policy revision changed",
				"expected_revision", mismatch.staged,
				"live_revision", mismatch.live,
			)
		}
		return nil, publishErr
	}
	reportCacheTextRepairs(os.Stderr, textRepairs)
	if hasRelatedChangeJournal > 0 {
		warnRelatedChangePrune(ctx, dbPath, relatedChangeSeq, state.DerivedDataRevision)
	}

	return &buildResult{
		ExportedCount: expectedTotalCount,
		StagedCount:   stagedCount,
		MaxMessageID:  maxID,
		OutputDir:     analyticsDir,
	}, nil
}

func reportIdentityBuildProgress(dataset string, elapsed time.Duration) {
	fmt.Printf("  %-25s done (%s)\n",
		dataset+"...", elapsed.Round(time.Millisecond))
}

func reportRelationshipActivityStats(stats identityindex.ActivityStats) {
	fmt.Printf(
		"  %-25s direct=%d conversation=%d final=%d expansion=%.2fx\n",
		"Relationship build rows:",
		stats.DirectRows,
		stats.ConversationExpandedRows,
		stats.FinalRows,
		stats.ExpansionRatio,
	)
}

func countStagedMessages(db sqlRowQuerier, messagesDir string, requireShard bool) (int64, error) {
	files, err := filepath.Glob(filepath.Join(messagesDir, "*", "*.parquet"))
	if err != nil {
		return 0, fmt.Errorf("list staged message shards: %w", err)
	}
	if len(files) == 0 {
		if requireShard {
			return 0, errors.New("staged messages contain no Parquet shards")
		}
		return 0, nil
	}
	escaped := strings.ReplaceAll(filepath.Join(messagesDir, "**", "*.parquet"), "'", "''")
	var count int64
	if err := db.QueryRow(fmt.Sprintf(
		"SELECT COUNT(*) FROM read_parquet('%s', hive_partitioning=true)", escaped,
	)).Scan(&count); err != nil {
		return 0, fmt.Errorf("read staged message shards: %w", err)
	}
	return count, nil
}

func validateStagedReplacementDatasets(
	db sqlRowQuerier,
	stagingDir string,
	plan cachePublishPlan,
) error {
	for _, dataset := range plan.datasets() {
		// countStagedMessages already verifies and reads every message shard.
		if dataset == tableMessages || !plan.Replace[dataset] {
			continue
		}
		pattern := filepath.Join(stagingDir, dataset, "**", "*.parquet")
		escaped := strings.ReplaceAll(pattern, "'", "''")
		var ignored int64
		if err := db.QueryRow(fmt.Sprintf(
			"SELECT COUNT(*) FROM read_parquet('%s')", escaped,
		)).Scan(&ignored); err != nil {
			return fmt.Errorf("validate staged cache dataset %s: %w", dataset, err)
		}
	}
	return nil
}

var cacheStatsCmd = &cobra.Command{
	Use:     "cache-stats",
	Aliases: []string{"parquet-stats"}, // Backward compatibility
	Short:   "Show statistics about the analytics cache",
	Long: `Display statistics about the analytics cache, including row counts and file sizes.

Total messages counts the analytics-cache population: it includes messages
deleted from their source account (the archive retains them) but excludes
dedup-hidden rows and messages without a timestamp. This differs from the
'stats' command, which reports active messages from the SQLite system of
record.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		st, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()

		stats, err := st.GetCLICacheStats(cmd.Context())
		if err != nil {
			return fmt.Errorf("cache stats: %w", err)
		}
		return printCacheStats(cmd.OutOrStdout(), cmd.ErrOrStderr(), stats)
	},
}

func printCacheStats(out io.Writer, errOut io.Writer, stats *cacheops.CacheStats) error {
	if stats == nil {
		stats = &cacheops.CacheStats{Status: cacheops.StatusNoCacheFiles}
	}
	for _, warning := range stats.Warnings {
		if err := writeCacheStatsLine(errOut, "Warning: %s\n", warning); err != nil {
			return err
		}
	}

	switch stats.Status {
	case cacheops.StatusNoCacheFiles:
		if err := writeCacheStatsLine(out, "No cache files found.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to create them.\n"); err != nil {
			return err
		}
	case cacheops.StatusNoCacheData:
		if err := writeCacheStatsLine(out, "No cache data found (directory exists but contains no data).\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to populate it.\n"); err != nil {
			return err
		}
	case cacheops.StatusInterrupted:
		if err := writeCacheStatsLine(out, "Analytics cache publication was interrupted.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to repair it.\n"); err != nil {
			return err
		}
	case cacheops.StatusStaleSchema:
		if err := writeCacheStatsLine(out, "Analytics cache schema is stale.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache --full-rebuild' to upgrade it.\n"); err != nil {
			return err
		}
	case cacheops.StatusDrifted:
		if err := writeCacheStatsLine(out, "Analytics cache files do not match the committed publication.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache --full-rebuild' to repair them.\n"); err != nil {
			return err
		}
	case cacheops.StatusReady:
		if err := writeCacheStatsLine(out, "Cache Statistics:\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Total messages:    %d (includes messages deleted from source)\n", stats.TotalMessages); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Accounts:          %d\n", stats.Sources); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Unique senders:    %d\n", stats.UniqueSenders); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Unique domains:    %d\n", stats.UniqueDomains); err != nil {
			return err
		}
		if stats.MinYear != nil && stats.MaxYear != nil {
			if err := writeCacheStatsLine(out, "  Year range:        %d-%d\n", *stats.MinYear, *stats.MaxYear); err != nil {
				return err
			}
		}
		if err := writeCacheStatsLine(out, "  Total size:        %.1f MB\n", float64(stats.TotalSizeBytes)/1024/1024); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Attachment size:   %.1f MB\n", float64(stats.AttachmentSizeBytes)/1024/1024); err != nil {
			return err
		}
		if stats.LastSyncAt != nil {
			if err := writeCacheStatsLine(out, "  Last sync:         %s\n", stats.LastSyncAt.Format("2006-01-02 15:04:05")); err != nil {
				return err
			}
		}
		if stats.LastMessageID != nil {
			if err := writeCacheStatsLine(out, "  Last message ID:   %d\n", *stats.LastMessageID); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown cache stats status %q", stats.Status)
	}

	return nil
}

func writeCacheStatsLine(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format, args...)
	if err != nil {
		return fmt.Errorf("write cache stats: %w", err)
	}
	return nil
}

// cacheSourceSnapshot keeps every source read in one SQLite transaction. On
// platforms with sqlite_scanner, the DuckDB transaction owns that SQLite
// transaction directly. The fallback exports every table from one go-sqlite3
// transaction before DuckDB reads the resulting static CSV files.
type cacheSourceSnapshot struct {
	duckDB                      *sql.DB
	duckTx                      *sql.Tx
	sqliteDB                    *sql.DB
	sqliteTx                    *sql.Tx
	tmpDir                      string
	hasAttachmentMIME           bool
	hasAttachmentMetadata       bool
	hasMessageSourceAttribution bool
	hasAccountAttribution       bool
	hasRecipientEnvelope        bool
	hasMailboxObservations      bool
	// csvSnapshot records that the sqlite_db tables are CSV views exported
	// from SQLite, not the attached database itself. It is set once at
	// construction: prepareTables closes the SQLite transaction before the
	// Parquet exports run, so sqliteTx cannot identify the path at that
	// point. Address presence uses the snapshot's boolean columns instead
	// of the raw email_address bytes.
	csvSnapshot bool
}

type cacheSnapshotTable struct {
	name          string
	query         string
	typeOverrides string
	// identityCols lists query columns that attribution comparisons key on.
	// The CSV fallback writes invalid UTF-8 in these columns as NULL instead
	// of repairing it, matching cacheIdentityTextSQL on the sqlite_scanner
	// path: two distinct invalid byte sequences must never collapse onto one
	// repaired key and mis-attribute messages.
	identityCols map[string]bool
}

// identityColumns builds the identityCols set for a cacheSnapshotTable.
func identityColumns(columns ...string) map[string]bool {
	set := make(map[string]bool, len(columns))
	for _, column := range columns {
		set[column] = true
	}
	return set
}

func openCacheSourceSnapshot(ctx context.Context, duckDB *sql.DB, dbPath string) (*cacheSourceSnapshot, error) {
	// MSGVAULT_FORCE_CSV_SNAPSHOT lets tests exercise the CSV fallback that
	// Windows and macOS always use, so drift between the COPY queries and the
	// CSV views fails on every platform instead of only on Windows CI.
	if cacheSnapshotGOOS != "windows" && cacheSnapshotGOOS != "darwin" &&
		os.Getenv("MSGVAULT_FORCE_CSV_SNAPSHOT") == "" &&
		duckdbutil.DownloadedExtensionsSupported() {
		// Try sqlite_scanner; fall back to CSV when the extension is unavailable
		// (for example in an air-gapped installation or on a CPU that cannot
		// run it). Keep every scan on the attached read transaction.
		// sqlite_query converts unprotected SQLite
		// values to text, so separate DuckDB pipelines must also run serially.
		if _, err := duckDB.ExecContext(ctx, "INSTALL sqlite; LOAD sqlite;"); err != nil {
			fmt.Fprintf(os.Stderr, "  sqlite_scanner unavailable, using CSV fallback: %v\n", err)
		} else if _, err := duckDB.ExecContext(ctx, "SET sqlite_disable_multithreaded_scans = true; SET threads = 1"); err != nil {
			fmt.Fprintf(os.Stderr, "  sqlite snapshot scans unavailable, using CSV fallback: %v\n", err)
		} else {
			escapedPath := strings.ReplaceAll(dbPath, "'", "''")
			if _, err := duckDB.ExecContext(ctx, fmt.Sprintf("ATTACH '%s' AS sqlite_db (TYPE sqlite, READ_ONLY)", escapedPath)); err != nil {
				fmt.Fprintf(os.Stderr, "  sqlite attach failed, using CSV fallback: %v\n", err)
			} else {
				duckTx, err := duckDB.BeginTx(ctx, nil)
				if err != nil {
					return nil, fmt.Errorf("begin DuckDB cache snapshot: %w", err)
				}
				if _, err := duckTx.ExecContext(ctx, "SET TimeZone = 'UTC'"); err != nil {
					_ = duckTx.Rollback()
					return nil, fmt.Errorf("set DuckDB cache snapshot timezone: %w", err)
				}
				return &cacheSourceSnapshot{duckDB: duckDB, duckTx: duckTx}, nil
			}
		}
	}

	// Prefer the database's parent directory for temporary CSV files, then
	// fall back through the configured temporary locations.
	tmpDir, err := config.MkTempDir(".cache-tmp-*", filepath.Dir(dbPath))
	if err != nil {
		return nil, err
	}

	sqliteDB, err := openCacheSourceReadOnly(dbPath)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("open sqlite for CSV export: %w", err)
	}
	sqliteTx, err := sqliteDB.BeginTx(ctx, nil)
	if err != nil {
		_ = sqliteDB.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("begin SQLite cache snapshot: %w", err)
	}
	return &cacheSourceSnapshot{
		duckDB: duckDB, sqliteDB: sqliteDB, sqliteTx: sqliteTx, tmpDir: tmpDir,
		csvSnapshot: true,
	}, nil
}

// QueryRowContext executes source metadata SQL inside the same snapshot used by the
// table exports. sqlite_query preserves native SQLite query planning and
// indexes when sqlite_scanner is active.
func (s *cacheSourceSnapshot) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if s.sqliteTx != nil {
		return s.sqliteTx.QueryRowContext(ctx, query, args...)
	}
	args = sqliteQueryArgs(args)
	escapedQuery := strings.ReplaceAll(query, "'", "''")
	duckQuery := fmt.Sprintf("SELECT * FROM sqlite_query('sqlite_db', '%s'", escapedQuery)
	if len(args) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		duckQuery += ", params=row(" + placeholders + ")"
	}
	duckQuery += ")"
	return s.duckTx.QueryRowContext(ctx, duckQuery, args...)
}

func (s *cacheSourceSnapshot) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s.sqliteTx != nil {
		return s.sqliteTx.QueryContext(ctx, query, args...)
	}
	args = sqliteQueryArgs(args)
	duckQuery := fmt.Sprintf("SELECT * FROM sqlite_query('sqlite_db', '%s'", strings.ReplaceAll(query, "'", "''"))
	if len(args) > 0 {
		duckQuery += ", params=row(" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	}
	return s.duckTx.QueryContext(ctx, duckQuery+")", args...)
}

func sqliteQueryArgs(args []any) []any {
	result := append([]any(nil), args...)
	for i, arg := range result {
		if at, ok := arg.(time.Time); ok {
			result[i] = at.UTC().Format("2006-01-02 15:04:05.999999999-07:00")
		}
	}
	return result
}

var resolveCacheMeetingGroups = store.MeetingTranscriptGroupsSQLiteSnapshotContext

func stageMeetingGroups(ctx context.Context, snapshot *cacheSourceSnapshot, through int64) error {
	groups, err := resolveCacheMeetingGroups(ctx, snapshot, through)
	if err != nil {
		return fmt.Errorf("resolve meeting groups: %w", err)
	}
	db := snapshot.DuckDB()
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_meeting_groups (message_id BIGINT, group_id BIGINT)"); err != nil {
		return fmt.Errorf("create meeting groups: %w", err)
	}
	var values []string
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		_, err := db.ExecContext(ctx, "INSERT INTO tmp_meeting_groups VALUES "+strings.Join(values, ","))
		values = values[:0]
		return err
	}
	for id, group := range groups {
		values = append(values, fmt.Sprintf("(%d,%d)", id, group))
		if len(values) == 1000 {
			if err := flush(); err != nil {
				return fmt.Errorf("stage meeting groups: %w", err)
			}
		}
	}
	if err := flush(); err != nil {
		return fmt.Errorf("stage meeting groups: %w", err)
	}
	return nil
}

func (s *cacheSourceSnapshot) DuckDB() sqlRunner {
	if s.duckTx != nil {
		return s.duckTx
	}
	return s.duckDB
}

// messageSliceRelation lets SQLite use its message indexes before DuckDB
// reads an incremental slice, and always reads messages through sqlite_query so
// sent_at arrives as raw text rather than a scanner TIMESTAMP that drops UTC
// offsets. Cast back to the attached schema because sqlite_query transports
// columns as VARCHAR.
func (s *cacheSourceSnapshot) messageSliceRelation(ctx context.Context, table, idColumn string, after, through int64) (string, error) {
	relation := "sqlite_db." + table
	if s.csvSnapshot || (after == 0 && table != tableMessages) {
		return relation, nil
	}
	rows, err := s.DuckDB().QueryContext(ctx, "SELECT * FROM "+relation+" LIMIT 0")
	if err != nil {
		return "", fmt.Errorf("describe message slice %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	types, err := rows.ColumnTypes()
	if err != nil {
		return "", fmt.Errorf("read message slice schema %s: %w", table, err)
	}
	var columns, casts []string
	for _, typ := range types {
		column := `"` + typ.Name() + `"`
		columns = append(columns, column)
		if table == tableMessages && typ.Name() == "sent_at" {
			// Legacy SQLite archives can store sent_at with an explicit UTC
			// offset (for example "2026-03-10 09:00:00+01:00"). Casting
			// directly to TIMESTAMP drops the offset; parsing as TIMESTAMPTZ
			// applies it (with TimeZone='UTC' preserving offset-free UTC
			// values) before converting back to a naive UTC TIMESTAMP.
			casts = append(casts, fmt.Sprintf("timezone('UTC', CAST(%s AS TIMESTAMPTZ)) AS %s", column, column))
			continue
		}
		casts = append(casts, fmt.Sprintf("CAST(%s AS %s) AS %s", column, typ.DatabaseTypeName(), column))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read message slice schema %s: %w", table, err)
	}
	var sqliteSQL string
	if after > 0 {
		sqliteSQL = fmt.Sprintf("SELECT %s FROM %s WHERE %s > %d AND %s <= %d", strings.Join(columns, ", "), table, idColumn, after, idColumn, through)
	} else {
		sqliteSQL = fmt.Sprintf("SELECT %s FROM %s WHERE %s <= %d", strings.Join(columns, ", "), table, idColumn, through)
	}
	return "(SELECT " + strings.Join(casts, ", ") + " FROM sqlite_query('sqlite_db', '" + strings.ReplaceAll(sqliteSQL, "'", "''") + "'))", nil
}

func (s *cacheSourceSnapshot) snapshotTable(name string) string {
	if s.csvSnapshot {
		return "sqlite_db." + name
	}
	return name
}

// identityPresenceSQL preserves raw address presence independently of UTF-8
// validity. CSV snapshots carry a boolean computed by SQLite before invalid
// identity bytes become NULL; scanner snapshots still have the raw bytes.
func (s *cacheSourceSnapshot) identityPresenceSQL(emailRef, presenceRef string) string {
	if s.csvSnapshot {
		return "COALESCE(" + presenceRef + ", FALSE)"
	}
	return cacheIdentityPresenceSQL(emailRef)
}

// Prepare materializes the CSV fallback after metadata has pinned the SQLite
// read transaction. Child tables carry only rows the build reads. The
// sqlite_scanner path reads the attached database directly and prepares only
// the participant export projections through sqlite_query in that snapshot.
func (s *cacheSourceSnapshot) Prepare(ctx context.Context, through int64, afterMessageIDs map[string]int64) error {
	if s.csvSnapshot {
		return s.prepareTables(ctx, s.tables(through, afterMessageIDs))
	}
	return s.prepareParticipantExportTables(ctx, through)
}

// PrepareDatasets materializes only the named SQLite tables on the CSV
// fallback path. sqlite_scanner reads them directly and materializes only the
// participant export projections. Derived refreshes use this to avoid
// exporting unrelated multi-million-row junction tables.
func (s *cacheSourceSnapshot) PrepareDatasets(ctx context.Context, through int64, names ...string) error {
	if !s.csvSnapshot {
		return s.prepareParticipantExportTables(ctx, through)
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	var selected []cacheSnapshotTable
	for _, table := range s.tables(through, nil) {
		if wanted[table.name] {
			selected = append(selected, table)
			delete(wanted, table.name)
		}
	}
	if len(wanted) > 0 {
		missing := make([]string, 0, len(wanted))
		for name := range wanted {
			missing = append(missing, name)
		}
		return fmt.Errorf("prepare SQLite cache snapshot: unknown datasets %s",
			strings.Join(missing, ", "))
	}
	return s.prepareTables(ctx, selected)
}

// prepareParticipantExportTables evaluates value-level policy in SQLite,
// where the store's eligibility predicates have native query planning. The
// DuckDB projection then reads only the resulting safe participant values.
func (s *cacheSourceSnapshot) prepareParticipantExportTables(ctx context.Context, through int64) error {
	if s.duckTx == nil {
		return errors.New("prepare participant exports: missing DuckDB snapshot transaction")
	}
	for _, table := range s.tables(through, nil) {
		if table.name != cacheExportParticipants && table.name != cacheExportParticipantIdentifiers {
			continue
		}
		var querySQL string
		if table.name == cacheExportParticipants {
			querySQL = participantExportQuery(true)
		} else {
			querySQL = participantIdentifierExportQuery(true)
		}
		query := strings.ReplaceAll(querySQL, "'", "''")
		statement := fmt.Sprintf(`CREATE TEMP TABLE "%s" AS SELECT * FROM sqlite_query('sqlite_db', '%s')`, table.name, query)
		if _, err := s.duckTx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("prepare %s snapshot: %w", table.name, err)
		}
	}
	return nil
}

func (s *cacheSourceSnapshot) tables(through int64, afterMessageIDs map[string]int64) []cacheSnapshotTable {
	childFilter := func(dataset string) string {
		if afterMessageIDs[dataset] <= 0 {
			return ""
		}
		return fmt.Sprintf(" WHERE message_id IN (SELECT m.id FROM messages m WHERE %s AND m.id > %d AND m.id <= %d)",
			exportableMessageWhere("m"), afterMessageIDs[dataset], through)
	}
	attachmentMIMEColumn := "'' AS mime_type"
	if s.hasAttachmentMIME {
		attachmentMIMEColumn = "mime_type"
	}
	attachmentMetadataColumn := "NULL AS attachment_metadata"
	if s.hasAttachmentMetadata {
		attachmentMetadataColumn = "attachment_metadata"
	}
	attachmentQuery := "SELECT id, message_id, size, filename, " + attachmentMIMEColumn +
		", " + attachmentMetadataColumn + " FROM attachments"
	// This is the store's raw envelope column, which the export reads as
	// mr.email_address to derive both cache columns. NULL travels through
	// the CSV fallback as the \N sentinel, so a row with no recorded header
	// address stays distinguishable from one carrying an empty value.
	// envelope_present records byte-level presence computed by SQLite over
	// the raw bytes: invalid UTF-8 is already NULL in this CSV, so the
	// identity key alone cannot distinguish a damaged envelope from a
	// missing one.
	recipientEnvelopeColumn := "NULL AS email_address"
	recipientEnvelopePresence := "FALSE AS envelope_present"
	const emailPresence = "CASE WHEN email_address IS NOT NULL AND TRIM(email_address) <> '' THEN TRUE ELSE FALSE END"
	if s.hasRecipientEnvelope {
		recipientEnvelopeColumn = "email_address"
		recipientEnvelopePresence = emailPresence + " AS envelope_present"
	}
	messageColumns := "id, source_id, source_message_id, rfc822_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, hidden_text_present, attachment_count, deleted_from_source_at, deleted_at, sender_id, message_type, list_id, is_from_me"
	messageTypes := "types={'id': 'BIGINT', 'source_id': 'BIGINT', 'source_message_id': 'VARCHAR', 'rfc822_message_id': 'VARCHAR', 'conversation_id': 'BIGINT', 'subject': 'VARCHAR', 'snippet': 'VARCHAR', 'sent_at': 'TIMESTAMPTZ', 'size_estimate': 'BIGINT', 'has_attachments': 'BOOLEAN', 'hidden_text_present': 'BOOLEAN', 'attachment_count': 'INTEGER', 'deleted_from_source_at': 'TIMESTAMP', 'deleted_at': 'TIMESTAMP', 'sender_id': 'BIGINT', 'message_type': 'VARCHAR', 'list_id': 'VARCHAR', 'is_from_me': 'BOOLEAN'"
	if s.hasMessageSourceAttribution {
		messageColumns += ", source_is_from_me"
		messageTypes += ", 'source_is_from_me': 'BOOLEAN'"
	}
	if s.hasAccountAttribution {
		messageColumns += ", account_address, account_path"
		messageTypes += ", 'account_address': 'VARCHAR', 'account_path': 'VARCHAR'"
	}
	messageTypes += "}"
	participantExportQuery := participantExportQuery(false)
	participantIdentifierExportQuery := participantIdentifierExportQuery(false)

	// Every column carries an explicit type so the schema DuckDB sees never
	// depends on the data: read_csv_auto sniffs empty or all-NULL columns as
	// VARCHAR, which breaks downstream SQL that binds these columns against
	// typed Parquet (e.g. COALESCE(BIGINT, VARCHAR) is a binder error).
	return []cacheSnapshotTable{
		{"cache_unsent_messages", unsentMessagesSQL(through), "types={'message_id': 'BIGINT'}", nil},
		// deleted_at is exported so the main COPY query can apply the
		// `deleted_at IS NULL` filter on this path the same way it does
		// on the sqlite_scanner path; otherwise DuckDB binds against a
		// CSV view that lacks the column and the export fails on Windows.
		{tableMessages, "SELECT " + messageColumns + " FROM messages", messageTypes, identityColumns("source_message_id", "rfc822_message_id", "list_id")},
		{"conversation_replacements", "SELECT conversation_id, terminal_id FROM conversation_replacements", "types={'conversation_id':'BIGINT','terminal_id':'BIGINT'}", nil},
		{"conversation_policy", "SELECT conversation_id,effective_tier FROM conversation_policy", "types={'conversation_id':'BIGINT','effective_tier':'VARCHAR'}", nil},
		{"source_merge_archive_only_messages", "SELECT message_id FROM source_merge_archive_only_messages", "types={'message_id': 'BIGINT'}", nil},
		{"message_recipients", "SELECT message_id, participant_id, recipient_type, display_name, " + recipientEnvelopeColumn + ", " + recipientEnvelopePresence + ", is_relayed FROM message_recipients" + childFilter("message_recipients"),
			"types={'message_id': 'BIGINT', 'participant_id': 'BIGINT', 'recipient_type': 'VARCHAR', 'display_name': 'VARCHAR', 'email_address': 'VARCHAR', 'envelope_present': 'BOOLEAN', 'is_relayed': 'BOOLEAN'}",
			identityColumns("recipient_type", "email_address")},
		{"message_labels", "SELECT message_id, label_id FROM message_labels" + childFilter("message_labels"),
			"types={'message_id': 'BIGINT', 'label_id': 'BIGINT'}", nil},
		{"mailbox_state", s.mailboxStateSelectSQL("", afterMessageIDs["mailbox_state"]),
			"types={'message_id': 'BIGINT', 'inbox_state': 'VARCHAR', 'read_state': 'VARCHAR'}", nil},
		{tableAttachments, attachmentQuery + childFilter(tableAttachments),
			"types={'id': 'BIGINT', 'message_id': 'BIGINT', 'size': 'BIGINT', 'filename': 'VARCHAR', 'mime_type': 'VARCHAR', 'attachment_metadata': 'VARCHAR'}", nil},
		{"persons", "SELECT id, display_name FROM persons", "types={'id': 'BIGINT', 'display_name': 'VARCHAR'}", nil},
		{"person_participants", "SELECT person_id, participant_id FROM person_participants", "types={'person_id': 'BIGINT', 'participant_id': 'BIGINT'}", nil},
		{"person_contact_points", "SELECT person_id,address_kind,normalized_value,source,active_until,superseded_at FROM person_contact_points", "types={'person_id':'BIGINT','address_kind':'VARCHAR','normalized_value':'VARCHAR','source':'VARCHAR','active_until':'TIMESTAMP','superseded_at':'TIMESTAMP'}", identityColumns("normalized_value")},
		{"participant_contact_observations", "SELECT id,participant_id,source_id,address_kind,normalized_value,source,active_until,superseded_at FROM participant_contact_observations", "types={'id':'BIGINT','participant_id':'BIGINT','source_id':'BIGINT','address_kind':'VARCHAR','normalized_value':'VARCHAR','source':'VARCHAR','active_until':'TIMESTAMP','superseded_at':'TIMESTAMP'}", identityColumns("normalized_value")},
		{"participant_contact_observation_conversations", "SELECT observation_id,conversation_id FROM participant_contact_observation_conversations", "types={'observation_id':'BIGINT','conversation_id':'BIGINT'}", nil},
		{"communication_services", "SELECT id,slug FROM communication_services", "types={'id':'BIGINT','slug':'VARCHAR'}", identityColumns("slug")},
		{tableParticipants, "SELECT id, email_address, domain, display_name, phone_number, " + emailPresence + " AS primary_email_present FROM participants",
			"types={'id': 'BIGINT', 'email_address': 'VARCHAR', 'domain': 'VARCHAR', 'display_name': 'VARCHAR', 'phone_number': 'VARCHAR', 'primary_email_present': 'BOOLEAN'}",
			identityColumns("email_address")},
		{"account_identities", "SELECT source_id, address FROM account_identities",
			"types={'source_id': 'BIGINT', 'address': 'VARCHAR'}",
			identityColumns("address")},
		{tableParticipantIdentifiers, "SELECT id, participant_id, identifier_type, identifier_value, display_value, is_primary, service_id, scope_kind, scope_value FROM participant_identifiers",
			"types={'id':'BIGINT','participant_id': 'BIGINT', 'identifier_type': 'VARCHAR', 'identifier_value': 'VARCHAR', 'display_value': 'VARCHAR', 'is_primary': 'BOOLEAN','service_id':'BIGINT','scope_kind':'VARCHAR','scope_value':'VARCHAR'}",
			identityColumns("identifier_type", "identifier_value")},
		{cacheExportParticipants, participantExportQuery,
			"types={'id':'BIGINT','email_address':'VARCHAR','domain':'VARCHAR','display_name':'VARCHAR','phone_number':'VARCHAR'}",
			identityColumns("email_address")},
		{cacheExportParticipantIdentifiers, participantIdentifierExportQuery,
			"types={'participant_id':'BIGINT','identifier_type':'VARCHAR','identifier_value':'VARCHAR','display_value':'VARCHAR','is_primary':'BOOLEAN'}",
			identityColumns("identifier_type", "identifier_value")},
		{tableLabels, "SELECT id, name FROM labels",
			"types={'id': 'BIGINT', 'name': 'VARCHAR'}", nil},
		{"sources", "SELECT id, identifier, source_type FROM sources",
			"types={'id': 'BIGINT', 'identifier': 'VARCHAR', 'source_type': 'VARCHAR'}", identityColumns("identifier")},
		{tableConversations, "SELECT id, source_id, source_conversation_id, title, COALESCE(CAST(conversation_type AS TEXT), 'email_thread') AS conversation_type FROM conversations",
			"types={'id': 'BIGINT', 'source_id': 'BIGINT', 'source_conversation_id': 'VARCHAR', 'title': 'VARCHAR', 'conversation_type': 'VARCHAR'}", identityColumns("source_conversation_id")},
		{tableConversationParticipants, "SELECT conversation_id, participant_id FROM conversation_participants",
			"types={'conversation_id': 'BIGINT', 'participant_id': 'BIGINT'}", nil},
	}
}

// cacheCSVSampleSize overrides DuckDB's default read_csv_auto sample_size in tests when > 0.
var cacheCSVSampleSize int

// participantExportQuery applies the value-level chat policy in SQLite. The
// scanner path hex-encodes text so DuckDB never materializes malformed UTF-8
// while creating the temporary table; the final cache projection decodes and
// repairs display text or rejects invalid identity keys.
func participantExportQuery(hexEncodeText bool) string {
	value := func(eligible, column string) string {
		expression := "CASE WHEN " + eligible + " THEN " + column + " END"
		if hexEncodeText {
			return "HEX(CAST(" + expression + " AS BLOB))"
		}
		return expression
	}
	return fmt.Sprintf(`SELECT p.id,
		%s AS email_address,
		%s AS domain,
		%s AS display_name,
		%s AS phone_number
		FROM participants p`,
		value(store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"), "p.email_address"),
		value(store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"), "p.domain"),
		value(store.FullParticipantNameWhere("p.id", "p.display_name"), "p.display_name"),
		value(store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number"), "p.phone_number"),
	)
}

func participantIdentifierExportQuery(hexEncodeText bool) string {
	identifierType, identifierValue, displayValue := "pi.identifier_type", "pi.identifier_value", "pi.display_value"
	if hexEncodeText {
		identifierType = "HEX(CAST(" + identifierType + " AS BLOB))"
		identifierValue = "HEX(CAST(" + identifierValue + " AS BLOB))"
		displayValue = "HEX(CAST(" + displayValue + " AS BLOB))"
	}
	return `SELECT pi.participant_id, ` + identifierType + ` AS identifier_type, ` + identifierValue + ` AS identifier_value, ` + displayValue + ` AS display_value, pi.is_primary
		FROM participant_identifiers pi WHERE ` + store.FullParticipantIdentifierWhereSQLite("pi")
}

func (s *cacheSourceSnapshot) prepareTables(ctx context.Context, tables []cacheSnapshotTable) error {
	if s.sqliteTx == nil {
		return nil
	}
	for _, t := range tables {
		csvPath := filepath.Join(s.tmpDir, t.name+".csv")
		if err := exportToCSV(s.sqliteTx, t.query, csvPath, t.identityCols); err != nil {
			return fmt.Errorf("export %s to CSV: %w", t.name, err)
		}
	}
	if err := s.closeSQLite(); err != nil {
		return fmt.Errorf("close SQLite cache snapshot after CSV export: %w", err)
	}

	// Pin DuckDB's session timezone to UTC before creating CSV views so
	// TIMESTAMPTZ parsing interprets offset-free timestamps as UTC while still
	// applying explicit UTC offsets from legacy archives.
	if _, err := s.duckDB.ExecContext(ctx, "SET TimeZone = 'UTC'"); err != nil {
		return fmt.Errorf("set DuckDB cache snapshot timezone: %w", err)
	}

	// Create sqlite_db schema with views pointing to CSV files.
	// This lets the existing COPY queries reference sqlite_db.tablename unchanged.
	if _, err := s.duckDB.ExecContext(ctx, "CREATE SCHEMA sqlite_db"); err != nil {
		return fmt.Errorf("create sqlite_db schema: %w", err)
	}
	for _, t := range tables {
		csvPath := filepath.Join(s.tmpDir, t.name+".csv")
		info, err := os.Stat(csvPath)
		if err != nil {
			return fmt.Errorf("stat CSV snapshot %s: %w", t.name, err)
		}
		// DuckDB handles both forward and backslash paths, but normalize to forward.
		escaped := strings.ReplaceAll(csvPath, "\\", "/")
		escaped = strings.ReplaceAll(escaped, "'", "''")
		// Pin quoting to what encoding/csv writes. It only quotes fields that
		// need it, so the sniffer's 20,480-row sample may see none and settle
		// on quote=(empty), splitting a later quoted field into extra columns.
		csvOpts := "header=true, quote='\"', escape='\"', nullstr='\\N'"
		if cacheCSVSampleSize > 0 {
			csvOpts += fmt.Sprintf(", sample_size=%d", cacheCSVSampleSize)
		}
		// A row cannot exceed its snapshot file. Keep DuckDB's default 2 MB
		// line limit and 16x buffer ratio, but shrink both for small tables:
		// attribution queries scan these views repeatedly, and a default
		// 32 MB buffer per scan can exhaust the builder's memory budget.
		maxLineSize := min(info.Size(), int64(2_000_000))
		csvOpts += fmt.Sprintf(", max_line_size=%d, buffer_size=%d", maxLineSize, 16*maxLineSize)
		if t.typeOverrides != "" {
			csvOpts += ", " + strings.TrimSuffix(t.typeOverrides, "}") + ", '__invalid_utf8': 'VARCHAR'}"
		}
		selectClause := "*"
		if t.name == tableMessages {
			// read_csv_auto parses sent_at as TIMESTAMPTZ so explicit UTC
			// offsets are applied; convert back to a naive UTC TIMESTAMP to
			// match the Parquet schema.
			selectClause = "* REPLACE (timezone('UTC', sent_at) AS sent_at)"
		}
		viewSQL := fmt.Sprintf(
			`CREATE VIEW sqlite_db."%s" AS SELECT %s FROM read_csv_auto('%s', %s)`,
			t.name, selectClause, escaped, csvOpts,
		)
		if _, err := s.duckDB.ExecContext(ctx, viewSQL); err != nil {
			return query.HintRepairEncoding(
				fmt.Errorf("create view sqlite_db.%s: %w", t.name, err),
			)
		}
	}

	return nil
}

func (s *cacheSourceSnapshot) closeSQLite() error {
	var result error
	if s.sqliteTx != nil {
		if err := s.sqliteTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			result = errors.Join(result, fmt.Errorf("rollback SQLite snapshot: %w", err))
		}
		s.sqliteTx = nil
	}
	if s.sqliteDB != nil {
		if err := s.sqliteDB.Close(); err != nil {
			result = errors.Join(result, fmt.Errorf("close SQLite snapshot database: %w", err))
		}
		s.sqliteDB = nil
	}
	return result
}

func (s *cacheSourceSnapshot) Close() error {
	var result error
	if s.duckTx != nil {
		if err := s.duckTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			result = errors.Join(result, fmt.Errorf("rollback DuckDB cache snapshot: %w", err))
		}
		s.duckTx = nil
	}
	result = errors.Join(result, s.closeSQLite())
	if s.tmpDir != "" {
		_ = os.RemoveAll(s.tmpDir)
		s.tmpDir = ""
	}
	return result
}

// csvNullStr is written for NULL values in CSV exports so DuckDB can
// distinguish NULL from empty string via the nullstr option.
const csvNullStr = `\N`

// exportToCSV exports the results of a SQL query to a CSV file.
// NULL values are written as \N (PostgreSQL convention). Invalid UTF-8 in
// identity columns is also written as NULL so attribution keys cannot
// collide after repair; every other invalid value is repaired to U+FFFD and
// marked for counting only when its output column is exported.
func exportToCSV(db sqlRunner, query string, dest string, identityCols map[string]bool) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	w := csv.NewWriter(f)

	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	if err := w.Write(append(cols, "__invalid_utf8")); err != nil {
		return err
	}

	values := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}

	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		record := make([]string, len(cols)+1)
		for i, v := range values {
			if v.Valid && !utf8.ValidString(v.String) {
				// Avoid CSV quotes even when the first damage is beyond the
				// reader's sample window. Column names are fixed by tables().
				record[len(cols)] += "|" + cols[i] + "|"
			}
			switch {
			case !v.Valid:
				record[i] = csvNullStr
			case identityCols[cols[i]] && !utf8.ValidString(v.String):
				record[i] = csvNullStr
			default:
				record[i] = textutil.SanitizeUTF8(v.String)
			}
		}
		if err := w.Write(record); err != nil {
			return err
		}
	}

	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return rows.Err()
}

// rebuildCacheAfterWrite refreshes the SQLite-backed analytics cache after a
// write operation. Cache maintenance is part of the operation result: SQLite
// remains authoritative, but callers must surface any refresh failure.
func rebuildCacheAfterWrite(ctx context.Context, dbPath string, state *invocation) error {
	// Callers refresh after interrupted writes too. Rows the write already
	// committed must reach the cache even when its context was cancelled.
	ctx = context.WithoutCancel(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := repairLogger(state.logger)
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	analyticsDir := cfg.AnalyticsDir()
	staleness := cacheNeedsBuildContext(ctx, dbPath, analyticsDir)
	if !staleness.NeedsBuild {
		return nil
	}
	result, err := buildCacheAuto(ctx, dbPath, analyticsDir, analyticsBuilderOverrides(cfg.Analytics))
	if err != nil {
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	switch {
	case result.Skipped:
	case result.IdentityOnly:
		logger.Info("identity datasets refreshed")
	default:
		logger.Info("cache rebuilt", "exported", result.ExportedCount)
	}
	return nil
}

// rebuildCacheAfterManualSync applies the same minimum interval as scheduled
// syncs. A usable committed cache stays available after a small import; an
// absent or incompatible cache still recovers immediately.
func rebuildCacheAfterManualSync(dbPath string, state *invocation) error {
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := repairLogger(state.logger)
	if isDaemonCLISubprocess() {
		// The parent daemon inspects the durable result and owns any detached
		// refresh. A CLI child must not keep its HTTP caller waiting on a build.
		return nil
	}
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	if !cfg.Analytics.AutoBuildCache {
		return nil
	}
	staleness, err := cacheNeedsBuildForQuery(context.Background(), dbPath, cfg.AnalyticsDir())
	if err != nil {
		return fmt.Errorf("inspect analytics cache after manual sync: %w", err)
	}
	if !staleness.NeedsBuild {
		return nil
	}
	if remaining, deferBuild := scheduledCacheBuildDelay(
		staleness, cfg.Analytics.MinRebuildInterval, time.Now(),
	); deferBuild {
		logger.Info("skipping cache rebuild after manual sync: minimum interval not elapsed",
			"remaining", remaining.String(), "published_at", staleness.PublishedAt)
		return nil
	}
	// Manual syncs rebuild the cache even after the sync was interrupted, so
	// the rebuild does not inherit the sync's cancellation.
	return rebuildCacheAfterWrite(context.Background(), dbPath, state)
}

// buildCacheSubprocess runs `msgvault build-cache` as a child process
// instead of calling buildCache in-process.
//
// The daemon (`serve`) holds a long-lived go-sqlite3 connection to the
// SQLite database for its entire lifetime. buildCache, in turn, uses
// DuckDB's sqlite_scanner extension, which statically links its OWN copy
// of the SQLite library and ATTACHes the same database file. Two
// independent SQLite library instances in one process do not share the
// unix VFS's in-process POSIX advisory-lock and WAL-index bookkeeping, so
// when DuckDB's copy opens/closes the WAL it can drop the daemon's
// advisory locks and leave the on-disk -wal/-shm inconsistent with the
// daemon's in-memory WAL-index. After that, every newly-opened go-sqlite3
// connection in the process fails with "disk I/O error: no such file or
// directory" until the daemon restarts (see issue #379).
//
// Running build-cache in a fresh process keeps DuckDB's SQLite copy out of
// the daemon's address space entirely, so the daemon's own connections are
// never affected.
//
// Global flags that affect config resolution (--config, --home, --local)
// are forwarded so the child loads identical configuration. --no-log-file
// keeps the child from writing to the daemon's log file; its output is
// captured and surfaced on failure instead.
func buildCacheSubprocess(ctx context.Context, fullRebuild, auto bool) error {
	mode := buildCacheModeDefault
	switch {
	case auto:
		mode = buildCacheModeAuto
	case fullRebuild:
		mode = buildCacheModeFull
	}
	return buildCacheSubprocessMode(ctx, mode)
}

func buildCacheSubprocessMode(ctx context.Context, mode buildCacheMode) error {
	// Serialize with each other so parallel per-account syncs in the
	// daemon don't spawn concurrent cache builds racing on shared files.
	if err := buildCacheMu.LockContext(ctx); err != nil {
		return err
	}
	defer buildCacheMu.Unlock()

	cmd, err := newBuildCacheSubprocessCommand(ctx, mode)
	if err != nil {
		return err
	}
	return runBuildCacheSubprocessCommand(cmd, os.Stderr)
}

func runBuildCacheSubprocessCommand(cmd *exec.Cmd, stderrWriter io.Writer) error {
	if stderrWriter == nil {
		stderrWriter = io.Discard
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(stderrWriter, &stderr)
	if err := cmd.Run(); err != nil {
		output := strings.TrimSpace(strings.Join([]string{stdout.String(), stderr.String()}, "\n"))
		if output != "" {
			return fmt.Errorf("build-cache subprocess: %w; output: %s", err, output)
		}
		return fmt.Errorf("build-cache subprocess: %w", err)
	}
	return nil
}

var runScheduledBuildCacheSubprocess = func(ctx context.Context) error {
	return buildCacheSubprocessMode(ctx, buildCacheModeScheduledAuto)
}

func buildCacheSubprocessStream(
	ctx context.Context,
	fullRebuild, auto bool,
	emit func(api.CLICacheBuildEvent) error,
) error {
	if err := buildCacheMu.LockContext(ctx); err != nil {
		return err
	}
	defer buildCacheMu.Unlock()

	mode := buildCacheModeDefault
	switch {
	case auto:
		mode = buildCacheModeAuto
	case fullRebuild:
		mode = buildCacheModeFull
	}
	cmd, err := newBuildCacheSubprocessCommand(ctx, mode)
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open build-cache subprocess stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open build-cache subprocess stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start build-cache subprocess: %w", err)
	}

	var emitMu sync.Mutex
	emitLocked := func(event api.CLICacheBuildEvent) error {
		if emit == nil {
			return nil
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		return emit(event)
	}

	streamErrCh := make(chan error, 2)
	go func() {
		streamErrCh <- streamBuildCachePipe(stdout, cliStreamStdout, emitLocked)
	}()
	go func() {
		streamErrCh <- streamBuildCachePipe(stderr, cliStreamStderr, emitLocked)
	}()

	firstStreamErr := <-streamErrCh
	secondStreamErr := <-streamErrCh
	waitErr := cmd.Wait()
	if firstStreamErr != nil {
		return firstStreamErr
	}
	if secondStreamErr != nil {
		return secondStreamErr
	}
	if waitErr != nil {
		return fmt.Errorf("build-cache subprocess: %w", waitErr)
	}
	return nil
}

func newBuildCacheSubprocessCommand(ctx context.Context, mode buildCacheMode) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate msgvault executable: %w", err)
	}

	args := globalConfigFlagArgs(optionsFromContext(ctx))
	args = append(args, "--no-log-file", "build-cache")
	switch mode {
	case buildCacheModeDefault:
	case buildCacheModeFull:
		args = append(args, "--full-rebuild")
	case buildCacheModeAuto:
		args = append(args, "--auto")
	case buildCacheModeDerived:
		args = append(args, "--derived-only")
	case buildCacheModeScheduledAuto:
		args = append(args, "--scheduled-auto")
	default:
		return nil, fmt.Errorf("construct build-cache subprocess: unknown mode %d", mode)
	}

	// exe is this binary (os.Executable) and args are our own fixed subcommand
	// plus operator-controlled config flags, not untrusted input.
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is os.Executable; args are internally constructed
	cmd.Env = daemonRuntimeChildEnv(ctx, buildCacheDaemonChildEnv(os.Environ(), os.Getpid()))
	consolewindow.Hide(cmd)
	return cmd, nil
}

func streamBuildCachePipe(
	r io.Reader,
	eventType string,
	emit func(api.CLICacheBuildEvent) error,
) error {
	buf := make([]byte, 32*1024)
	var firstErr error
	for {
		n, err := r.Read(buf)
		if n > 0 && firstErr == nil {
			if emitErr := emit(api.CLICacheBuildEvent{
				Type: eventType,
				Data: string(buf[:n]),
			}); emitErr != nil {
				firstErr = emitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return firstErr
		}
		if err != nil {
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf("read build-cache subprocess %s: %w", eventType, err)
		}
	}
}

func buildCacheDaemonChildEnv(base []string, parentPID int) []string {
	out := make([]string, 0, len(base)+1)
	prefix := buildCacheDaemonSubprocessEnv + "="
	value := prefix + strconv.Itoa(parentPID)
	replaced := false
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, value)
	}
	return out
}

// globalConfigFlagArgs reconstructs the persistent flags that affect
// configuration resolution so a child process loads the same config as
// the running one.
func globalConfigFlagArgs(options ...invocationOptions) []string {
	if len(options) == 0 {
		return nil
	}
	o := options[0]
	var args []string
	if o.cfgFile != "" {
		args = append(args, "--config", o.cfgFile)
	}
	if o.homeDir != "" {
		args = append(args, "--home", o.homeDir)
	}
	if o.useLocal {
		args = append(args, "--local")
	}
	if o.remoteName != "" {
		args = append(args, "--"+remoteFlag, o.remoteName)
	}
	// Forward the logging flags so an explicit level survives into subprocesses.
	// The daemon CLI subprocess otherwise quiets to WARN, defeating a user's
	// explicit --log-level/--verbose/--log-sql request.
	if o.logLevel != "" {
		args = append(args, "--log-level", o.logLevel)
	}
	if o.verbose {
		args = append(args, "--verbose")
	}
	if o.logSQL {
		args = append(args, "--log-sql")
	}
	if o.logSQLSlow != 0 {
		args = append(args, "--log-sql-slow-ms", strconv.FormatInt(o.logSQLSlow, 10))
	}
	return args
}

// rebuildCacheAfterScheduledSync rebuilds the Parquet cache if it is stale
// after a scheduled sync. The cache is SQLite-only, so it is skipped on
// PostgreSQL DSNs. The build runs in a subprocess (see buildCacheSubprocess)
// to keep DuckDB's bundled SQLite library out of a long-lived daemon's
// address space (issue #379).
//
// Readiness and throttle checks run in the background refresher, away from
// the scheduler's operation gate. The caller returns as soon as the request
// is queued; the refresher validates the committed shard fingerprint before
// deciding whether a recent publication can be throttled.
func rebuildCacheAfterScheduledSync(ctx context.Context, identifier string) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if !cfg.Analytics.AutoBuildCache {
		// AutoBuildCache opts out of automatic daemon rebuilds, even when startup
		// selected a usable DuckDB cache; engine = "sql" is the live-data choice.
		return nil
	}
	dbPath := cfg.DatabaseDSN()
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	if refresher := daemonCacheRefresher; refresher != nil {
		refresher.Request(identifier)
		return nil
	}
	return rebuildCacheNow(ctx, identifier, nil)
}

// cacheBuildFailureRetryDelay spaces automatic retries after a failed
// post-sync cache build.
const cacheBuildFailureRetryDelay = 15 * time.Minute

// rebuildCacheNow runs the locked staleness check and, when a build is due
// and not throttled, the build subprocess. scheduleRetry, when set, receives a
// follow-up request for a throttled or failed build.
func rebuildCacheNow(
	ctx context.Context,
	identifier string,
	scheduleRetry func(time.Duration, string),
) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := repairLogger(state.logger)
	if !cfg.Analytics.AutoBuildCache {
		return nil
	}
	dbPath := cfg.DatabaseDSN()
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	analyticsDir := cfg.AnalyticsDir()
	staleness := cacheNeedsBuildForScheduledRefresh(ctx, dbPath, analyticsDir)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !staleness.NeedsBuild {
		return nil
	}
	if remaining, throttle := scheduledCacheBuildDelay(
		staleness,
		cfg.Analytics.MinRebuildInterval,
		scheduledCacheBuildNow(),
	); throttle {
		logger.Info("skipping cache rebuild after sync: minimum interval not elapsed",
			"identifier", identifier,
			"min_rebuild_interval", cfg.Analytics.MinRebuildInterval.String(),
			"published_at", staleness.PublishedAt,
			"remaining", remaining.String())
		if scheduleRetry != nil {
			// Readiness was checked authoritatively off the operation gate. Keep
			// one retry for the first point at which the publication can rebuild.
			scheduleRetry(remaining, identifier)
		}
		return nil
	}
	logger.Info("rebuilding cache after sync",
		"identifier", identifier, "reason", staleness.Reason,
		"full_rebuild", staleness.FullRebuild)
	if err := runScheduledBuildCacheSubprocess(ctx); err != nil {
		if ctx.Err() != nil {
			// Shutdown or a backup freeze stopped the build; the caller decides
			// whether it runs again.
			return ctx.Err()
		}
		logger.Error("cache build failed", "error", err)
		if scheduleRetry != nil {
			// Later syncs that write nothing request no build, so a failed
			// build would otherwise leave the cache stale until the next write.
			scheduleRetry(cacheBuildFailureRetryDelay, identifier)
		}
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	staleness = cacheNeedsBuildContext(ctx, dbPath, analyticsDir)
	if err := ctx.Err(); err != nil {
		return err
	}
	if staleness.NeedsBuild {
		if remaining, throttle := scheduledCacheBuildDelay(
			staleness,
			cfg.Analytics.MinRebuildInterval,
			scheduledCacheBuildNow(),
		); throttle {
			if scheduleRetry != nil {
				logger.Info("cache rebuild was superseded by a newer publication; retrying after minimum interval",
					"identifier", identifier,
					"published_at", staleness.PublishedAt,
					"remaining", remaining.String())
				scheduleRetry(remaining, identifier)
			} else {
				logger.Warn("cache remains stale under minimum rebuild interval; no retry scheduler is available",
					"identifier", identifier,
					"published_at", staleness.PublishedAt,
					"remaining", remaining.String())
			}
			return nil
		}
		logger.Warn("cache remains stale after scheduled rebuild", "reason", staleness.Reason)
		return nil
	}
	logger.Info("cache build completed")
	return nil
}

func scheduledCacheBuildDelay(
	staleness cacheStaleness,
	interval time.Duration,
	now time.Time,
) (time.Duration, bool) {
	if interval <= 0 || !staleness.HasUsablePublication || staleness.PublishedAt.IsZero() {
		return 0, false
	}
	if staleness.PublishedAt.After(now.Add(interval)) {
		return 0, false
	}
	eligibleAt := staleness.PublishedAt.Add(interval)
	if !eligibleAt.After(now) {
		return 0, false
	}
	return eligibleAt.Sub(now), true
}

func init() {
	rootCmd.AddCommand(buildCacheCmd)
	rootCmd.AddCommand(cacheStatsCmd)
	buildCacheCmd.Flags().BoolVar(&fullRebuild, "full-rebuild", false, "Rebuild all cache files from scratch")
	// --auto marks a daemon-spawned, staleness-derived build whose rebuild
	// decision is re-evaluated under the build lock; explicit user builds
	// stay unconditional. Internal, so hidden.
	buildCacheCmd.Flags().BoolVar(&buildCacheAutoFlag, "auto", false, "Internal: staleness-derived build; re-evaluated under the build lock")
	_ = buildCacheCmd.Flags().MarkHidden("auto")
	buildCacheCmd.Flags().BoolVar(
		&buildCacheDerivedOnlyFlag,
		"derived-only",
		false,
		"Internal: refresh version-15 derived identity datasets",
	)
	_ = buildCacheCmd.Flags().MarkHidden("derived-only")
	buildCacheCmd.Flags().BoolVar(
		&buildCacheScheduledAutoFlag,
		"scheduled-auto",
		false,
		"Internal: scheduled staleness-derived build with lock-held interval recheck",
	)
	_ = buildCacheCmd.Flags().MarkHidden("scheduled-auto")
}

// accountColumnsSQL selects the message account projection, or typed NULLs
// when the archive predates it.
func (s *cacheSourceSnapshot) accountColumnsSQL(alias string) string {
	if !s.hasAccountAttribution {
		return "CAST(NULL AS VARCHAR) AS account_address, CAST(NULL AS VARCHAR) AS account_path"
	}
	return alias + ".account_address, " + alias + ".account_path"
}
