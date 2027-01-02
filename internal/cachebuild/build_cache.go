package cachebuild

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
	_ "github.com/mattn/go-sqlite3" // SQLite driver (database/sql)
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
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

// BuildMu serializes concurrent buildCache calls. The scheduler may
// trigger syncs for multiple accounts in parallel, each of which calls
// Build on completion. Without this lock, concurrent writes to shared
// files (_last_sync.json, parquet directories) can corrupt the cache.
var BuildMu = newContextMutex()

// CacheBuildFileLock returns the reader-coordination lock (see
// cachepub.CacheBuildLockPath): DuckDB readers hold it shared per query, and
// cache writers hold it exclusively only while they actually mutate live
// cache paths — the brief rename+marker publication step, and destructive
// maintenance (lockCacheAndInvalidateSyncState) while invalidating the marker.
// Staging and index construction run under cacheBuilderFileLock instead, so
// a multi-minute rebuild no longer blocks queries against the committed
// generation. The lock file lives NEXT TO the analytics directory, not
// inside it: stateless replacement and account removal can replace live
// dataset directories, while this stable lock inode must continue excluding
// other writers. The OS releases the lock if the holder dies.
func CacheBuildFileLock(analyticsDir string) (*flock.Flock, error) {
	lockPath := cachepub.CacheBuildLockPath(analyticsDir)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, fmt.Errorf("create analytics parent dir: %w", err)
	}
	return flock.New(lockPath), nil
}

// CacheBuilderFileLock returns the inter-process lock that serializes cache
// BUILDERS across processes without excluding readers. buildCacheMu only
// covers one process, but cache writers span several: the daemon's own build
// subprocesses and daemon-owned CLI children whose ingest commands rebuild
// the cache in-process via rebuildCacheAfterWrite (e.g. the daemon's
// background startup build racing the very sync that auto-started it).
// Lock ordering: the builder lock is always acquired BEFORE the reader
// coordination lock (cacheBuildFileLock); readers never take the builder
// lock, so no cycle exists.
func CacheBuilderFileLock(analyticsDir string) (*flock.Flock, error) {
	lockPath := CacheBuilderLockPath(analyticsDir)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, fmt.Errorf("create analytics parent dir: %w", err)
	}
	return flock.New(lockPath), nil
}

func CacheBuilderLockPath(analyticsDir string) string {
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

// LockCacheAndInvalidateSyncState serializes builders until release. It briefly
// takes policy R then cache W to drain readers and invalidate the marker, then
// releases both. Callers keep the builder lock through their database mutation
// and rebuild; no policy or cache lock spans a Store mutation, which may itself
// require the exclusive policy fence. A destructive mutation must not proceed
// when invalidation or unlocking fails.
func LockCacheAndInvalidateSyncState(ctx context.Context, s *store.Store, analyticsDir string, out io.Writer) (release func() error, retErr error) {
	builderLock, err := acquireCacheBuildLock(ctx, analyticsDir, out)
	if err != nil {
		return nil, fmt.Errorf("serialize against cache builders: %w", err)
	}
	unlock := func() error { return WrapError(builderLock.Unlock(), "unlock cache builder lock") }
	// The daemon can recover a panic before the caller owns the lock.
	defer func() {
		if release == nil {
			retErr = errors.Join(retErr, unlock())
		}
	}()
	releasePolicy, err := s.AcquireSQLiteConversationPolicyFence(ctx, store.ConversationPolicyShared)
	if err != nil {
		return nil, err
	}
	err = func() error {
		defer releasePolicy()
		return InvalidateCacheWithPublicationLock(ctx, analyticsDir, func(*flock.Flock) error {
			return invalidateSyncStateFile(cachepub.CacheStatePath(analyticsDir))
		})
	}()
	if err != nil {
		return nil, err
	}
	return unlock, nil
}

// InvalidateCacheWithPublicationLock drains readers before invalidating the
// commit marker. The caller holds the builder lock and any policy fence.
func InvalidateCacheWithPublicationLock(ctx context.Context, analyticsDir string, invalidate func(*flock.Flock) error) (retErr error) {
	lock, err := CacheBuildFileLock(analyticsDir)
	if err != nil {
		return err
	}
	if _, err := lock.TryLockContext(ctx, BuilderLockPollInterval); err != nil {
		return fmt.Errorf("acquire cache publication lock: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, WrapError(lock.Unlock(), "unlock analytics cache"))
	}()
	return WrapError(invalidate(lock), "invalidate analytics cache before mutation")
}

func WrapError(err error, message string) error {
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

// BuildCacheBeforeMessagesExportHook is a deterministic test seam for staged
// export failures before the messages COPY begins.
var BuildCacheBeforeMessagesExportHook func() error

// CacheExportNow supplies the cache watermark. Relationship temperatures decay
// by whole UTC days from it, so tests that compare two builds pin it.
var CacheExportNow = time.Now

// cacheSnapshotGOOS selects the platform branch in openCacheSourceSnapshot.
// Tests override it to exercise platform-specific snapshot behavior.
var cacheSnapshotGOOS = runtime.GOOS

const (
	cacheExportParticipants           = "cache_export_participants"
	cacheExportParticipantIdentifiers = "cache_export_participant_identifiers"
)

// BuildCacheWriteStateFile atomically publishes the cache sync state marker;
// a test seam for simulating state persistence failures.
var BuildCacheWriteStateFile = WriteCacheStateFile

func WriteCacheStateFile(path string, data []byte, perm os.FileMode) error {
	if err := atomicfile.WriteFile(path, data, atomicfile.WithPerm(perm)); err != nil {
		return fmt.Errorf("write cache state: %w", err)
	}
	return nil
}

// cacheSchemaVersion tracks the Parquet schema layout. Bump this whenever
// columns are added/removed/renamed in the COPY queries below so that
// incremental builds automatically trigger a full rebuild instead of
// producing Parquet files with mismatched schemas.
const cacheSchemaVersion = cachepub.CacheSchemaVersion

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

func AnalyticsBuilderOverrides(analytics config.AnalyticsConfig) duckdbutil.BuilderOverrides {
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

func ResolveCacheSQLitePath(dsn string) (string, error) {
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

func BuildDerivedOnly(
	ctx context.Context,
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	var err error
	dbPath, err = ResolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	BuildMu.Lock()
	defer BuildMu.Unlock()

	buildLock, err := AcquireCacheBuildLock(ctx, analyticsDir)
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

type Result struct {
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
	return strings.NewReplacer("FROM conversations ", "FROM sqlite_db.conversations ", "FROM conversation_policy ", "FROM sqlite_db.conversation_policy ", "FROM sources ", "FROM sqlite_db.sources ").Replace(store.FullMessageWhere(alias))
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

// Build honors an explicit full rebuild unconditionally. Default builds
// recheck staleness under the inter-process lock so retries cannot skip cache
// repairs for deletions or other mutations that leave the ID boundary intact.
func Build(
	ctx context.Context,
	dbPath, analyticsDir string,
	fullRebuild bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	return buildCacheImpl(ctx, dbPath, analyticsDir, fullRebuild, !fullRebuild, builderOverrides...)
}

// BuildFullKeepingMailRecords forces a full Parquet rebuild of message
// and conversation datasets while still reusing committed message_records for
// unchanged email bodies.
func BuildFullKeepingMailRecords(
	ctx context.Context,
	dbPath, analyticsDir, reason string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	return buildCacheWithOptions(ctx, dbPath, analyticsDir, cacheBuildOptions{
		fullRebuild:         true,
		recheckStaleness:    false,
		explicitFullRebuild: false,
		reason:              reason,
	}, builderOverrides...)
}

// RefreshAfterWrite publishes committed changes to a stale local analytics cache.
func RefreshAfterWrite(
	ctx context.Context, dbPath string, cfg *config.Config, logger *slog.Logger,
	build func(context.Context, string, string, ...duckdbutil.BuilderOverrides) (*Result, error),
) error {
	// Callers refresh after interrupted writes too. Rows the write already
	// committed must reach the cache even when its context was cancelled.
	ctx = context.WithoutCancel(ctx)
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	analyticsDir := cfg.AnalyticsDir()
	staleness := NeedsBuildContext(ctx, dbPath, analyticsDir)
	if !staleness.NeedsBuild {
		return nil
	}
	result, err := build(ctx, dbPath, analyticsDir, AnalyticsBuilderOverrides(cfg.Analytics))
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

// BuildAuto builds the cache for automatic (staleness-derived) callers.
// Their fullRebuild decision predates the inter-process build lock, so it is
// re-evaluated once the lock is held: a build another process finished while
// we waited can make the work unnecessary or downgrade a full rebuild to an
// incremental one, instead of erasing a cache that was just completed.
func BuildAuto(
	ctx context.Context,
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	return buildCacheImpl(ctx, dbPath, analyticsDir, false, true, builderOverrides...)
}

// BuildScheduled rechecks both staleness and the configured minimum
// interval while holding the cross-process builder lock. A post-sync request
// may have waited for another publication after its daemon-side decision, so
// the lock-held check is the authoritative throttle boundary.
func BuildScheduled(
	ctx context.Context,
	dbPath, analyticsDir string,
	minRebuildInterval time.Duration,
	now func() time.Time,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	var err error
	dbPath, err = ResolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	BuildMu.Lock()
	defer BuildMu.Unlock()

	buildLock, err := AcquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()

	staleness := cacheNeedsBuildLocked(ctx, dbPath, analyticsDir)
	if !staleness.NeedsBuild {
		return &Result{Skipped: true, OutputDir: analyticsDir}, nil
	}
	if _, throttle := ScheduledCacheBuildDelay(staleness, minRebuildInterval, now()); throttle {
		return &Result{Skipped: true, OutputDir: analyticsDir}, nil
	}
	return withFullBuildFallback(ctx, func() (*Result, error) {
		if DerivedDriftOnly(staleness) {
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
) (*Result, error) {
	BuildMu.Lock()
	defer BuildMu.Unlock()

	buildLock, err := AcquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()
	return BuildLocked(ctx, dbPath, analyticsDir, fullRebuild, recheckStaleness, builderOverrides...)
}

func buildCacheWithOptions(
	ctx context.Context,
	dbPath, analyticsDir string,
	opts cacheBuildOptions,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
	BuildMu.Lock()
	defer BuildMu.Unlock()

	buildLock, err := AcquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buildLock.Unlock() }()
	return buildCacheLockedWithOptions(ctx, dbPath, analyticsDir, opts, builderOverrides...)
}

// AcquireCacheBuildLock takes the exclusive builder lock that serializes
// staging and index construction across processes. Readers are NOT excluded
// by this lock — they keep querying the committed generation until the
// publication step briefly takes the reader-coordination lock.
func AcquireCacheBuildLock(ctx context.Context, analyticsDir string) (*flock.Flock, error) {
	return acquireCacheBuildLock(ctx, analyticsDir, os.Stdout)
}
func acquireCacheBuildLock(ctx context.Context, analyticsDir string, out io.Writer) (*flock.Flock, error) {
	buildLock, err := CacheBuilderFileLock(analyticsDir)
	if err != nil {
		return nil, err
	}
	if locked, err := buildLock.TryLock(); err != nil {
		return nil, fmt.Errorf("acquire cache build lock: %w", err)
	} else if !locked {
		if _, err := fmt.Fprintln(out, "Waiting for another msgvault process to finish a cache build..."); err != nil {
			return nil, fmt.Errorf("report cache lock wait: %w", err)
		}
		if _, err := buildLock.TryLockContext(ctx, BuilderLockPollInterval); err != nil {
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
			COALESCE(%s, '') as source_conversation_id,
			COALESCE(%s, '') as title,
			COALESCE(%s, 'email') as conversation_type
		FROM sqlite_db.conversations c
		WHERE EXISTS (
			SELECT 1 FROM sqlite_db.messages m
			WHERE m.conversation_id = c.id
			  AND %s
			  AND TRY_CAST(m.id AS BIGINT) <= %d
		)`, s.identityExportSQL("source_conversation_id"), s.textSQL("title"), s.textSQL("conversation_type"), exportableMessageWhere("m"), lastMessageID)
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

// DerivedDriftOnly reports whether participant-link, conversation-membership,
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
func DerivedDriftOnly(staleness Staleness) bool {
	return !staleness.FullRebuild && (staleness.HasIdentityDrift || staleness.HasConversationParticipantDrift ||
		staleness.HasConversationTypeDrift || staleness.HasUnsentDrift || staleness.HasParticipantIdentifierDrift ||
		staleness.HasParticipantDisplayNameDrift || staleness.HasPersonDisplayNameDrift) &&
		!staleness.HasNew && !staleness.HasDeleted &&
		!staleness.HasUpdated && !staleness.HasAccountIdentityDrift &&
		!staleness.HasDerivedDataDrift && !staleness.HasRelatedRowDrift
}

func relatedDriftOnly(staleness Staleness) bool {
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
) (*Result, error) {
	return refreshDerivedDatasetsOnly(
		ctx,
		dbPath,
		analyticsDir,
		false,
		builderOverrides...,
	)
}

// BuildLocked exports and publishes a cache while the caller holds the
// exclusive cross-process cache builder lock. Publication takes policy R then
// cache W after staging finishes to replace datasets and write the marker.
func BuildLocked(
	ctx context.Context,
	dbPath, analyticsDir string,
	fullRebuild, recheckStaleness bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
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
) (*Result, error) {
	return withFullBuildFallback(ctx, func() (*Result, error) {
		return buildCacheLockedAttempt(ctx, dbPath, analyticsDir, opts, builderOverrides...)
	}, dbPath, analyticsDir, builderOverrides...)
}

// withFullBuildFallback runs build and finishes with a full build when a
// derived refresh inside it finds changes it cannot repair. A sync can commit
// after the staleness check selects that refresh. The caller holds the builder
// lock, and build's own resources are released before the full build starts.
func withFullBuildFallback(
	ctx context.Context,
	build func() (*Result, error),
	dbPath, analyticsDir string,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (*Result, error) {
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
) (result *Result, buildErr error) {
	fullRebuild := opts.fullRebuild
	recheckStaleness := opts.recheckStaleness
	rebuildReason := opts.reason

	// Callers pass the configured DSN, which may be a file: URI; everything
	// below (read-only sqlite opens, the DuckDB attach, filepath.Dir for the
	// staging dir) needs a plain filesystem path.
	var err error
	dbPath, err = ResolveCacheSQLitePath(dbPath)
	if err != nil {
		return nil, err
	}
	if err := cleanupStaleCacheStaging(analyticsDir); err != nil {
		return nil, err
	}
	if recheckStaleness {
		staleness := cacheNeedsBuildLocked(ctx, dbPath, analyticsDir)
		if !staleness.NeedsBuild {
			return &Result{Skipped: true, OutputDir: analyticsDir}, nil
		}
		if DerivedDriftOnly(staleness) {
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
	var previousState cachepub.CacheSyncState
	var hasPreviousState bool
	var reuseRoot string
	var committedRecordsState cachepub.CacheSyncState
	var hasCommittedRecordsState bool
	var fullRecordsReason string
	readiness, err := cachepub.InspectCacheReadiness(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("inspect analytics cache before build: %w", err)
	}
	switch {
	case opts.retryFromSource:
		fullRecordsReason = opts.reason
	case opts.explicitFullRebuild:
		fullRecordsReason = "explicit full rebuild"
	case readiness != cachepub.CacheReady:
		fullRecordsReason = fmt.Sprintf("cache %s", readiness)
	default:
		state, err := cachepub.ReadCacheSyncState(analyticsDir)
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
	sourceSnapshot, err := openCacheSourceSnapshot(ctx, db, dbPath, staging.root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sourceSnapshot.Close() }()

	// Record the freshness boundary immediately before the first source read.
	// A sync or deletion that finishes after this instant may not be represented
	// by the snapshot and must invalidate the cache on the next check.
	exportStarted := CacheExportNow()
	cacheWatermark := exportStarted.UTC().Truncate(time.Second)

	conversationPolicyRevision, snapshotDerivedDataRevision, snapshotPolicyDerivedCount, err := readSnapshotPolicyMetadata(ctx, sourceSnapshot)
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
		return &Result{Skipped: true, OutputDir: analyticsDir}, nil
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
	for _, dataset := range []string{"mailbox_state", "message_recipients", "message_labels", TableAttachments, TableLabels} {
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
		coveredFingerprint, err := identityindex.FingerprintDuckDB(ctx, exportDB, identityindex.FingerprintMessageIDs, `SELECT message_id FROM tmp_unsent_messages
			WHERE message_id <= ? ORDER BY message_id`, previousState.LastMessageID)
		if err != nil {
			return nil, fmt.Errorf("fingerprint covered unsent messages: %w", err)
		}
		repairActivity = repairActivity || coveredFingerprint != previousState.UnsentFingerprint
	}

	// Every COPY targets a same-filesystem sibling staging directory. Live
	// Parquet and its commit marker remain untouched until verification passes.
	for _, subdir := range cachepub.RequiredParquetDirs {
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
	if err := runExport(TableParticipants, copyDataset(TableParticipants, sourceSnapshot.participantsExportSelectSQL())); err != nil {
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
			COALESCE(%s, 'gmail') as source_type,
			COALESCE(%s, '') as display_name
		FROM sqlite_db.sources`,
		sourceSnapshot.identityExportSQL("identifier"),
		sourceSnapshot.textSQL("source_type"),
		sourceSnapshot.textSQL("display_name")))); err != nil {
		return nil, fmt.Errorf("export sources: %w", err)
	}

	// 7. Export conversations (for Gmail thread IDs)
	if err := runExport(TableConversations, copyDataset(TableConversations, sourceSnapshot.conversationsExportSelectSQL(maxID))); err != nil {
		return nil, fmt.Errorf("export conversations: %w", err)
	}

	if BuildCacheBeforeMessagesExportHook != nil {
		if err := BuildCacheBeforeMessagesExportHook(); err != nil {
			return nil, err
		}
	}

	// 8. Export messages (partitioned by year) into staging.
	messagesDir := filepath.Join(staging.root, TableMessages)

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
	if err := runExport(TableMessages, func() error {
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
	state := cachepub.CacheSyncState{
		ConversationPolicyRevision:          conversationPolicyRevision,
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

	return &Result{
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
	files, err := duckdbutil.ListParquetFiles(messagesDir, true)
	if err != nil {
		return 0, fmt.Errorf("list staged message shards: %w", err)
	}
	if len(files) == 0 {
		if requireShard {
			return 0, errors.New("staged messages contain no Parquet shards")
		}
		return 0, nil
	}
	escaped := strings.ReplaceAll(duckdbutil.ParquetGlob(messagesDir, "**", "*.parquet"), "'", "''")
	var count int64
	if err := db.QueryRow(fmt.Sprintf(
		"SELECT COUNT(*) FROM read_parquet('%s', hive_partitioning=false)", escaped,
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
		if dataset == TableMessages || !plan.Replace[dataset] {
			continue
		}
		pattern := duckdbutil.ParquetGlob(stagingDir, dataset, "**", "*.parquet")
		escaped := strings.ReplaceAll(pattern, "'", "''")
		var ignored int64
		if err := db.QueryRow(fmt.Sprintf(
			"SELECT COUNT(*) FROM read_parquet('%s', hive_partitioning=false)", escaped,
		)).Scan(&ignored); err != nil {
			return fmt.Errorf("validate staged cache dataset %s: %w", dataset, err)
		}
	}
	return nil
}

// cacheSourceSnapshot keeps every source read in one SQLite transaction. On
// platforms with sqlite_scanner, the DuckDB transaction owns that SQLite
// transaction directly. The fallback exports every table from one go-sqlite3
// transaction before DuckDB reads the resulting static CSV files.
type cacheSourceSnapshot struct {
	duckDB                      *sql.DB
	duckTx                      *duckdbutil.Tx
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

func openCacheSourceSnapshot(ctx context.Context, duckDB *sql.DB, dbPath, tmpParent string) (*cacheSourceSnapshot, error) {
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
				duckTx, err := duckdbutil.BeginTx(ctx, duckDB)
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

	// Keep the export in staging so the next build removes it if this builder is killed.
	tmpDir, err := config.MkTempDir(".cache-tmp-*", tmpParent)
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
	return duckdbutil.DB{DB: s.duckDB}
}

// messageSliceRelation lets SQLite use its message indexes before DuckDB
// reads an incremental slice, and always reads messages through sqlite_query so
// sent_at arrives as raw text rather than a scanner TIMESTAMP that drops UTC
// offsets. Cast back to the attached schema because sqlite_query transports
// columns as VARCHAR.
func (s *cacheSourceSnapshot) messageSliceRelation(ctx context.Context, table, idColumn string, after, through int64) (string, error) {
	relation := "sqlite_db." + table
	if s.csvSnapshot || (after == 0 && table != TableMessages) {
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
		if table == TableMessages && typ.Name() == "sent_at" {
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
		{TableMessages, "SELECT " + messageColumns + " FROM messages", messageTypes, identityColumns("source_message_id", "rfc822_message_id", "list_id")},
		{"conversation_policy", "SELECT conversation_id,effective_tier FROM conversation_policy", "types={'conversation_id':'BIGINT','effective_tier':'VARCHAR'}", nil},
		{"source_merge_archive_only_messages", "SELECT message_id FROM source_merge_archive_only_messages", "types={'message_id': 'BIGINT'}", nil},
		{"message_recipients", "SELECT message_id, participant_id, recipient_type, display_name, " + recipientEnvelopeColumn + ", " + recipientEnvelopePresence + ", is_relayed FROM message_recipients" + childFilter("message_recipients"),
			"types={'message_id': 'BIGINT', 'participant_id': 'BIGINT', 'recipient_type': 'VARCHAR', 'display_name': 'VARCHAR', 'email_address': 'VARCHAR', 'envelope_present': 'BOOLEAN', 'is_relayed': 'BOOLEAN'}",
			identityColumns("recipient_type", "email_address")},
		{"message_labels", "SELECT message_id, label_id FROM message_labels" + childFilter("message_labels"),
			"types={'message_id': 'BIGINT', 'label_id': 'BIGINT'}", nil},
		{"mailbox_state", s.mailboxStateSelectSQL("", afterMessageIDs["mailbox_state"]),
			"types={'message_id': 'BIGINT', 'inbox_state': 'VARCHAR', 'read_state': 'VARCHAR'}", nil},
		{TableAttachments, attachmentQuery + childFilter(TableAttachments),
			"types={'id': 'BIGINT', 'message_id': 'BIGINT', 'size': 'BIGINT', 'filename': 'VARCHAR', 'mime_type': 'VARCHAR', 'attachment_metadata': 'VARCHAR'}", nil},
		{"persons", "SELECT id, display_name FROM persons", "types={'id': 'BIGINT', 'display_name': 'VARCHAR'}", nil},
		{"person_participants", "SELECT person_id, participant_id FROM person_participants", "types={'person_id': 'BIGINT', 'participant_id': 'BIGINT'}", nil},
		{"person_contact_points", "SELECT person_id,address_kind,normalized_value,source,active_until,superseded_at FROM person_contact_points", "types={'person_id':'BIGINT','address_kind':'VARCHAR','normalized_value':'VARCHAR','source':'VARCHAR','active_until':'TIMESTAMP','superseded_at':'TIMESTAMP'}", identityColumns("normalized_value")},
		{"participant_contact_observations", "SELECT id,participant_id,source_id,address_kind,normalized_value,source,active_until,superseded_at FROM participant_contact_observations", "types={'id':'BIGINT','participant_id':'BIGINT','source_id':'BIGINT','address_kind':'VARCHAR','normalized_value':'VARCHAR','source':'VARCHAR','active_until':'TIMESTAMP','superseded_at':'TIMESTAMP'}", identityColumns("normalized_value")},
		{"participant_contact_observation_conversations", "SELECT observation_id,conversation_id FROM participant_contact_observation_conversations", "types={'observation_id':'BIGINT','conversation_id':'BIGINT'}", nil},
		{"communication_services", "SELECT id,slug FROM communication_services", "types={'id':'BIGINT','slug':'VARCHAR'}", identityColumns("slug")},
		{TableParticipants, "SELECT id, email_address, domain, display_name, phone_number, " + emailPresence + " AS primary_email_present FROM participants",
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
		{TableLabels, "SELECT id, name FROM labels",
			"types={'id': 'BIGINT', 'name': 'VARCHAR'}", nil},
		{"sources", "SELECT id, identifier, source_type, display_name FROM sources",
			"types={'id': 'BIGINT', 'identifier': 'VARCHAR', 'source_type': 'VARCHAR', 'display_name': 'VARCHAR'}", identityColumns("identifier")},
		{TableConversations, "SELECT id, source_id, source_conversation_id, title, COALESCE(CAST(conversation_type AS TEXT), 'email_thread') AS conversation_type FROM conversations",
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
	return store.ParticipantExportQuerySQLite(hexEncodeText)
}

func participantIdentifierExportQuery(hexEncodeText bool) string {
	return store.ParticipantIdentifierExportQuerySQLite(hexEncodeText)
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
		// Escape glob metacharacters before SQL quoting so read_csv_auto treats
		// special characters (e.g. '[', '?', '*') in temporary directory paths
		// literally instead of attempting glob expansion.
		escaped := strings.ReplaceAll(duckdbutil.EscapeGlobPrefix(csvPath), "'", "''")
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
		csvOpts += fmt.Sprintf(", max_line_size=%d, buffer_size=%d, hive_partitioning=false", maxLineSize, 16*maxLineSize)
		if t.typeOverrides != "" {
			csvOpts += ", " + strings.TrimSuffix(t.typeOverrides, "}") + ", '__invalid_utf8': 'VARCHAR'}"
		}
		selectClause := "*"
		if t.name == TableMessages {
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

func ScheduledCacheBuildDelay(
	staleness Staleness,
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

// accountColumnsSQL selects the message account projection, or typed NULLs
// when the archive predates it.
func (s *cacheSourceSnapshot) accountColumnsSQL(alias string) string {
	if !s.hasAccountAttribution {
		return "CAST(NULL AS VARCHAR) AS account_address, CAST(NULL AS VARCHAR) AS account_path"
	}
	return alias + ".account_address, " + alias + ".account_path"
}
