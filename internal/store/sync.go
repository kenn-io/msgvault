package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/store/syncstatus"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	SyncStatusRunning                      = "running"
	SyncStatusCompleted                    = "completed"
	SyncStatusFailed                       = "failed"
	SyncStatusCancelled                    = "cancelled"
	SyncStatusPaused                       = "paused"
	GmailHistoryRecoveryRequestFingerprint = "gmail-history-recovery:v1"

	// SyncTypeNotStarted marks a failed run recorded for an attempt that
	// stopped before its importer started a run, so it wrote nothing.
	SyncTypeNotStarted = "not_started"

	// SyncTypeWebhook marks a run that applied pushed changes between polling
	// syncs. It does not cover the source, so it says nothing about whether
	// polling works.
	SyncTypeWebhook = syncstatus.SyncTypeWebhook

	SyncRunItemStatusError    = "error"
	SyncRunItemStatusSkipped  = "skipped"
	SyncRunItemStatusResolved = "resolved"
	// SyncRunItemErrorDisplayLimit bounds the errors shown for a run.
	SyncRunItemErrorDisplayLimit = 10
	// SyncRunItemFilesPendingMessage identifies a synthetic retry obligation,
	// rather than a failure encountered while saving a message's files.
	SyncRunItemFilesPendingMessage = "Message files still need saving"

	manualTransactionCleanupTimeout = 5 * time.Second
	syncWorkerExitedMessage         = "sync worker exited before recording completion"
	syncRunRestartedError           = "daemon_restarted"
)

// ErrSyncRunNotFound is returned by the sync-run getters (GetActiveSync,
// GetLatestCheckpointedSync, GetLastSuccessfulSync) when no matching run
// exists. Wrapped via fmt.Errorf so callers can use errors.Is to tell
// absence apart from real DB errors.
var ErrSyncRunNotFound = errors.New("sync run not found")

// ErrSyncAlreadyActive is returned when a source already has a running sync.
// Callers must wait for that worker to exit before starting another one.
var ErrSyncAlreadyActive = errors.New("sync already active")

// ErrSyncRunSuperseded is returned when a terminal write belongs to a sync
// generation that is no longer running or current for its source.
var ErrSyncRunSuperseded = errors.New("sync run superseded")

type syncGeneration struct {
	sourceID int64
	runID    int64
}

// ScopedToSync returns a Store view whose mutating transactions are fenced to
// one exact running source generation. The view shares the database pool and
// immutable configuration with s; callers must not Close it. A
// superseded or failed generation rejects later writes with
// ErrSyncRunSuperseded before the archive mutation starts.
func (s *Store) ScopedToSync(sourceID, syncRunID int64) *Store {
	base := s.withoutSyncScope()
	return &Store{
		db:                   base.db,
		dbPath:               base.dbPath,
		sqliteFilesystemPath: base.sqliteFilesystemPath,
		dialect:              base.dialect,
		readOnly:             base.readOnly,

		syncGeneration:     &syncGeneration{sourceID: sourceID, runID: syncRunID},
		syncBase:           base,
		syncExecutionLocks: base.syncExecutionLocks,

		initSchemaWindowHook:                  base.initSchemaWindowHook,
		attributeSeedReadHook:                 base.attributeSeedReadHook,
		organizationProfileRootReadHook:       base.organizationProfileRootReadHook,
		contentChangedBackfillBatchHook:       base.contentChangedBackfillBatchHook,
		backfillFTSBatchErrHook:               base.backfillFTSBatchErrHook,
		attachmentRoleRepairPreparedHook:      base.attachmentRoleRepairPreparedHook,
		cardDAVConflictResolveSnapshotHook:    base.cardDAVConflictResolveSnapshotHook,
		identityMatchAcceptBeforeDecisionHook: base.identityMatchAcceptBeforeDecisionHook,
		identityMatchReviewAfterDecisionHook:  base.identityMatchReviewAfterDecisionHook,
		personOperationBeforeIdentityLockHook: base.personOperationBeforeIdentityLockHook,
		sourceMergeBeforeIdentityLockHook:     base.sourceMergeBeforeIdentityLockHook,
		sourceMergeAfterJournalCheckHook:      base.sourceMergeAfterJournalCheckHook,
		personMergeAfterSnapshotHook:          base.personMergeAfterSnapshotHook,
		attributionAfterLockHook:              base.attributionAfterLockHook,

		contentChangedBackfillBatchSizeOverride: base.contentChangedBackfillBatchSizeOverride,
	}
}

func (s *Store) withoutSyncScope() *Store {
	if s.syncGeneration == nil {
		return s
	}
	return s.syncBase
}

func (s *Store) fenceSyncGenerationTx(
	ctx context.Context, tx *loggedTx,
) error {
	if s.syncGeneration == nil {
		return nil
	}
	var runID int64
	err := tx.QueryRowContext(ctx, `
		UPDATE sync_runs
		SET messages_processed = messages_processed
		WHERE id = ? AND source_id = ? AND status = 'running'
		RETURNING id`, s.syncGeneration.runID, s.syncGeneration.sourceID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("fence sync run %d for source %d: %w",
			s.syncGeneration.runID, s.syncGeneration.sourceID,
			ErrSyncRunSuperseded)
	}
	if err != nil {
		return fmt.Errorf("fence sync run %d for source %d: %w",
			s.syncGeneration.runID, s.syncGeneration.sourceID, err)
	}
	tx.syncGenerationFenced = true
	return nil
}

func (s *Store) requireSyncSource(sourceID int64) error {
	if s.syncGeneration == nil || s.syncGeneration.sourceID == sourceID {
		return nil
	}
	return fmt.Errorf("sync run %d is scoped to source %d, not source %d",
		s.syncGeneration.runID, s.syncGeneration.sourceID, sourceID)
}

func (s *Store) requireSyncMessageSourceTx(
	tx querier, messageID int64,
) error {
	if s.syncGeneration == nil {
		return nil
	}
	var sourceID int64
	if err := tx.QueryRow(`SELECT source_id FROM messages WHERE id = ?`,
		messageID).Scan(&sourceID); err != nil {
		return fmt.Errorf("read message %d sync source: %w", messageID, err)
	}
	return s.requireSyncSource(sourceID)
}

func (s *Store) requireSyncConversationSourceTx(
	tx querier, conversationID int64,
) error {
	if s.syncGeneration == nil {
		return nil
	}
	var sourceID int64
	if err := tx.QueryRow(`SELECT source_id FROM conversations WHERE id = ?`,
		conversationID).Scan(&sourceID); err != nil {
		return fmt.Errorf("read conversation %d sync source: %w", conversationID, err)
	}
	return s.requireSyncSource(sourceID)
}

func (s *Store) withSyncMessageWriteContext(
	ctx context.Context,
	messageID int64,
	write func(querier) error,
) error {
	if s.syncGeneration == nil && s.dialect.DriverName() != postgresDriverName {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	// Unscoped attachment updates can invalidate visual publications, whose
	// foreign-key checks still need messages. Drain them before maintenance
	// locks those parents, just as scoped sync writes drain on sync_runs.
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		return write(q)
	})
}

func (s *Store) withSyncSourceWriteContext(
	ctx context.Context,
	sourceID int64,
	write func(querier) error,
) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	if s.syncGeneration == nil {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	base := s.withoutSyncScope()
	return base.withTxContext(ctx, func(tx *loggedTx) error {
		// A joined page transaction already holds the source row and passed
		// the fence, and keeps both until it commits.
		if !tx.attribution.holds(sourceID) {
			if err := s.lockSyncSourceTx(ctx, tx, sourceID); err != nil {
				return err
			}
		}
		if !tx.syncGenerationFenced {
			if err := s.fenceSyncGenerationTx(ctx, tx); err != nil {
				return err
			}
		}
		return write(boundQuerier{ctx: ctx, q: tx})
	})
}

// WithSourceWriteTxContext runs fn in one transaction for an importer's
// writes to sourceID. Store methods called with the context fn receives join
// that transaction instead of opening their own, so their writes commit or
// roll back together and pass the sync-generation fence once.
//
// The transaction holds the shared conversation policy fence, the shared
// identity lock, the sync maintenance gate, the source row, and the sync fence
// until fn returns, so fn must not wait on the network. A write that needs the
// exclusive identity lock, such as creating a participant, fails inside it;
// make those writes first.
func (s *Store) WithSourceWriteTxContext(ctx context.Context, sourceID int64, fn func(context.Context) error) error {
	err := s.withSourceWriteTxContext(ctx, sourceID, ConversationPolicyShared, fn)
	if !errors.Is(err, errMoveExcludedConversation) || writableSnapshot(ctx, s.db.DB) != nil {
		return err
	}
	return s.withSourceWriteTxContext(ctx, sourceID, ConversationPolicyExclusive, fn)
}

func (s *Store) withSourceWriteTxContext(
	ctx context.Context, sourceID int64, policyMode ConversationPolicyLockMode, fn func(context.Context) error,
) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	if !s.IsPostgreSQL() && writableSnapshot(ctx, s.db.DB) == nil {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, policyMode)
		if err != nil {
			return err
		}
		defer release()
	}
	if s.IsPostgreSQL() {
		ctx = withPGManualTxContext(ctx)
	}
	return s.withTxLockedContext(ctx, nil, func(tx *loggedTx) error {
		// Take the policy fence first, as a policy refresh does, then the
		// identity row, as BeginExclusive and attribution writes do, then the
		// gate, the source row, and the sync fence. A reply or activity write
		// inside the page reuses the policy fence; taking it there, after these
		// locks, deadlocks with a refresh waiting on the identity row. Taking
		// the gate before the identity row deadlocks with a source removal
		// that holds the identity row and waits to lock sync_runs.
		if policyMode == ConversationPolicyExclusive {
			if s.IsPostgreSQL() && !tx.conversationPolicyExclusive {
				if err := s.LockPostgresConversationPolicyTx(ctx, tx.callerTransaction(), ConversationPolicyExclusive); err != nil {
					return err
				}
			}
			tx.conversationPolicyExclusive = true
			if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
				return err
			}
		} else {
			if s.IsPostgreSQL() && !tx.conversationPolicyShared {
				if err := s.LockPostgresConversationPolicyTx(ctx, tx.callerTransaction(), ConversationPolicyShared); err != nil {
					return err
				}
			}
			if err := s.shareIdentityLockTxContext(ctx, tx); err != nil {
				return err
			}
		}
		// The exclusive fence covers the shared one for nested writes.
		tx.conversationPolicyShared = true
		if err := s.lockSyncSourceTx(ctx, tx, sourceID); err != nil {
			return err
		}
		if s.IsPostgreSQL() {
			// Boundaries that lock attachments, then messages, IN SHARE MODE
			// would deadlock with a transaction that writes a message before
			// its attachments. Take both writer locks in their order first.
			if _, err := tx.ExecContext(ctx, `LOCK TABLE attachments, messages IN ROW EXCLUSIVE MODE`); err != nil {
				return fmt.Errorf("lock source %d message writers: %w", sourceID, err)
			}
		}
		if tx.attribution == nil {
			tx.attribution = &attributionLockState{sources: make(map[int64]struct{}, 1)}
		}
		if policyMode == ConversationPolicyExclusive {
			tx.attribution.exclusive = true
		}
		tx.attribution.sources[sourceID] = struct{}{}
		return nil
	}, func(tx *loggedTx) error {
		if err := fn(withWritableSnapshot(ctx, s.db.DB, tx)); err != nil {
			return err
		}
		return s.applyAttributionFlipsTx(tx)
	})
}

// withSyncSourceMaintenanceWriteContext serializes source-wide settings with
// other maintenance writes before taking the per-source lock. Keep the source
// lock ahead of the sync-generation fence, matching sync start and ordinary
// scoped source writes.
func (s *Store) withSyncSourceMaintenanceWriteContext(
	ctx context.Context,
	sourceID int64,
	write func(querier) error,
) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	base := s.withoutSyncScope()
	return base.withTxContext(ctx, func(tx *loggedTx) error {
		if err := lockSourceMaintenance(ctx, tx); err != nil {
			return err
		}
		if err := s.lockSyncSourceTx(ctx, tx, sourceID); err != nil {
			return err
		}
		if err := s.fenceSyncGenerationTx(ctx, tx); err != nil {
			return err
		}
		return write(boundQuerier{ctx: ctx, q: tx})
	})
}

// ErrSourceImportItemNotFound is returned by GetSourceImportItem when no
// import-item row matches. Wrapped via fmt.Errorf for errors.Is checks.
var ErrSourceImportItemNotFound = errors.New("source import item not found")

// dbTimeLayouts lists formats used by SQLite/go-sqlite3 for timestamp storage.
// This matches the full set from SQLiteTimestampFormats in mattn/go-sqlite3,
// plus RFC3339/RFC3339Nano as fallbacks for maximum compatibility.
// The order matters: more specific formats (with fractional seconds/timezones) come first.
var dbTimeLayouts = []string{
	// Formats from mattn/go-sqlite3 SQLiteTimestampFormats
	"2006-01-02 15:04:05.999999999-07:00", // space-separated with fractional seconds and TZ
	"2006-01-02T15:04:05.999999999-07:00", // T-separated with fractional seconds and TZ
	"2006-01-02 15:04:05.999999999",       // space-separated with fractional seconds
	"2006-01-02T15:04:05.999999999",       // T-separated with fractional seconds
	"2006-01-02 15:04:05",                 // SQLite datetime('now') format
	"2006-01-02T15:04:05",                 // T-separated basic
	"2006-01-02 15:04",                    // space-separated without seconds
	"2006-01-02T15:04",                    // T-separated without seconds
	"2006-01-02",                          // date only
	// Additional fallback formats
	time.RFC3339,     // go-sqlite3 DATETIME column format (e.g., "2006-01-02T15:04:05Z")
	time.RFC3339Nano, // RFC3339 with nanoseconds (e.g., "2006-01-02T15:04:05.999999999Z07:00")
}

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// parseDBTime attempts to parse a timestamp string using known SQLite/go-sqlite3 formats.
func parseDBTime(s string) (time.Time, error) {
	for _, layout := range dbTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp format %q", s)
}

// requireNullTime extracts a non-NULL time.Time from a sql.NullTime, with
// a clear error mentioning the field name. Required timestamps
// (created_at, updated_at, started_at) violate a schema invariant if NULL,
// so this surfaces the violation rather than silently zero-valuing.
func requireNullTime(nt sql.NullTime, field string) (time.Time, error) {
	if !nt.Valid {
		return time.Time{}, fmt.Errorf("%s: required timestamp is NULL", field)
	}
	return nt.Time, nil
}

func scanSource(sc scanner) (*Source, error) {
	// Scan timestamps into sql.NullTime / time.Time. The pgx/v5 stdlib
	// driver decodes TIMESTAMP/TIMESTAMPTZ as time.Time at the driver
	// level and refuses to convert that to *string; go-sqlite3 also
	// accepts time.Time destinations and parses its stored formats
	// internally, so a single typed scan path works for both backends.
	// Required fields are scanned through sql.NullTime so a NULL value
	// (a schema invariant violation) is reported with field context
	// rather than the driver's opaque "unsupported Scan" error.
	var source Source
	var createdAt, updatedAt sql.NullTime
	err := sc.Scan(
		&source.ID, &source.SourceType, &source.Identifier, &source.DisplayName,
		&source.GoogleUserID, &source.LastSyncAt, &source.SyncCursor, &source.SyncConfig,
		&source.OAuthApp, &createdAt, &updatedAt,
		&source.Alias, &source.HistoryOnly, &source.MergedIntoSourceID, &source.ReanchorRequired,
	)
	if err != nil {
		return nil, err
	}
	source.CreatedAt, err = requireNullTime(createdAt, "created_at")
	if err != nil {
		return nil, fmt.Errorf("source %d: %w", source.ID, err)
	}
	source.UpdatedAt, err = requireNullTime(updatedAt, "updated_at")
	if err != nil {
		return nil, fmt.Errorf("source %d: %w", source.ID, err)
	}
	return &source, nil
}

func scanSyncRun(sc scanner) (*SyncRun, error) {
	// Scan timestamps into typed columns — see scanSource for the
	// dialect-portability rationale.
	var run SyncRun
	var startedAt sql.NullTime
	err := sc.Scan(
		&run.ID, &run.SourceID, &startedAt, &run.CompletedAt, &run.Status,
		&run.MessagesProcessed, &run.MessagesAdded, &run.MessagesUpdated, &run.ErrorsCount,
		&run.ErrorMessage, &run.CursorBefore, &run.CursorAfter, &run.RequestFingerprint,
	)
	if err != nil {
		return nil, err
	}
	run.StartedAt, err = requireNullTime(startedAt, "started_at")
	if err != nil {
		return nil, fmt.Errorf("sync_run %d: %w", run.ID, err)
	}
	return &run, nil
}

// SyncRun represents a sync operation in progress or completed.
type SyncRun struct {
	SyncType           string
	ID                 int64
	SourceID           int64
	StartedAt          time.Time
	CompletedAt        sql.NullTime
	Status             string // SyncStatusRunning, SyncStatusCompleted, SyncStatusFailed, SyncStatusCancelled, SyncStatusPaused
	MessagesProcessed  int64
	MessagesAdded      int64
	MessagesUpdated    int64
	ErrorsCount        int64
	ErrorMessage       sql.NullString
	CursorBefore       sql.NullString // Page token for resumption
	CursorAfter        sql.NullString // Final history ID
	RequestFingerprint sql.NullString // Full-sync request identity for safe resumption
}

// WasAbandoned reports whether a worker or daemon exited before finishing the run.
func (r *SyncRun) WasAbandoned() bool {
	return r.Status == SyncStatusFailed &&
		(r.ErrorMessage.String == syncWorkerExitedMessage || r.ErrorMessage.String == syncRunRestartedError)
}

// RecoverSyncRunsContext terminalizes source runs whose owning daemon ended.
// Native checkpoints and counters remain untouched so a later invocation can
// resume through the source-specific recovery path.
func (s *Store) RecoverSyncRunsContext(ctx context.Context, recoveredAt time.Time) (int64, error) {
	if recoveredAt.IsZero() {
		return 0, errors.New("sync run recovery time is required")
	}
	result, err := s.db.ExecContext(ctx, s.Rebind(`UPDATE sync_runs
		SET status = 'failed', completed_at = ?, error_message = ?
		WHERE status = 'running'`), s.dialect.TimestampParam(recoveredAt.UTC()), syncRunRestartedError)
	if err != nil {
		return 0, fmt.Errorf("recover source sync runs: %w", err)
	}
	recovered, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count recovered source sync runs: %w", err)
	}
	return recovered, nil
}

// Checkpoint represents sync progress for resumption.
type Checkpoint struct {
	PageToken string
	// HandoffCursor, when set, is saved atomically with the checkpoint. Gmail
	// full sync keeps its starting History boundary across retries; recovery
	// keeps it until catch-up publishes the final source cursor.
	HandoffCursor string
	// InheritFromSyncID carries the predecessor's people-sweep lower sequence
	// into this run so final publication covers mutations from earlier recovery
	// phases. It is applied atomically with the inherited checkpoint.
	InheritFromSyncID int64
	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	ErrorsCount       int64
}

// SyncRunItem records an individual item outcome within a sync run.
// Error items are actionable and count toward SyncRun.ErrorsCount; skipped
// items record expected churn or work deferred pending new input.
// Resolved items settle earlier acquisition failures once a message is archived.
type SyncRunItem struct {
	ID              int64
	SyncRunID       int64
	SourceMessageID string
	Phase           string
	Status          string
	ErrorKind       string
	ErrorMessage    string
	CreatedAt       time.Time
}

type SourceImportItem struct {
	ID              int64
	SourceID        int64
	Provider        string
	ProviderID      string
	Name            string
	Checksum        string
	Size            int64
	ModifiedAt      sql.NullTime
	ImportedAt      sql.NullTime
	Status          string
	RecordsImported int
	ErrorMessage    sql.NullString
}

// DeleteBeeperRosterReceiptsContext removes the specified room receipts.
func (s *Store) DeleteBeeperRosterReceiptsContext(ctx context.Context, sourceID int64, provider string, identifiers []string) error {
	if len(identifiers) == 0 {
		return nil
	}
	args := []any{sourceID, provider}
	for _, id := range identifiers {
		args = append(args, id)
	}
	return s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		_, err := q.Exec(`DELETE FROM source_import_items WHERE source_id = ? AND provider = ? AND provider_id IN (`+placeholders(len(identifiers))+`)`, args...)
		return err
	})
}

// BeeperRosterReceiptsContext reads the active member receipts for one room.
func (s *Store) BeeperRosterReceiptsContext(ctx context.Context, sourceID int64, provider string) (map[string]SourceImportItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT provider_id, COALESCE(name, ''), COALESCE(checksum, ''), status FROM source_import_items WHERE source_id = ? AND provider = ?`, sourceID, provider)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make(map[string]SourceImportItem)
	for rows.Next() {
		item := SourceImportItem{SourceID: sourceID, Provider: provider}
		if err := rows.Scan(&item.ProviderID, &item.Name, &item.Checksum, &item.Status); err != nil {
			return nil, err
		}
		items[item.ProviderID] = item
	}
	return items, rows.Err()
}

// StartSync creates a new sync run record and returns its ID. It first takes a
// non-blocking execution lock for the source and holds that lock until the run
// completes or fails. SQLite uses an OS file lock; PostgreSQL uses a session
// advisory lock on a dedicated connection. Both release automatically when
// the worker process exits. Once the execution lock is held, any running row
// for that source has no live owner and is failed before the new row is added.
// The stale-row transition and INSERT share a writer-locked transaction.
func (s *Store) StartSync(sourceID int64, syncType string) (int64, error) {
	return s.StartSyncContext(context.Background(), sourceID, syncType)
}

// StartSyncContext is the request-aware form of StartSync.
func (s *Store) StartSyncContext(ctx context.Context, sourceID int64, syncType string) (int64, error) {
	return s.startSyncContext(ctx, sourceID, syncType, "")
}

// StartSyncOperation creates a sync run attributed to an operation previously
// persisted with CreateSyncOperation. Every phase in a multi-run sync uses the
// same operation ID.
func (s *Store) StartSyncOperation(ctx context.Context, sourceID int64, operationID string) (int64, error) {
	return s.startSyncContext(ctx, sourceID, "", operationID)
}

func (s *Store) startSyncContext(
	ctx context.Context, sourceID int64, syncType, operationID string,
) (int64, error) {
	return s.startSyncContextWithLock(ctx, sourceID, syncType, operationID, "", nil)
}

func (s *Store) startSyncContextWithLock(
	ctx context.Context,
	sourceID int64,
	syncType, operationID, requestFingerprint string,
	heldLock syncExecutionLock,
) (int64, error) {
	const maxAttempts = 5
	for range maxAttempts {
		id, err := s.startSyncOnce(
			ctx, sourceID, syncType, operationID, requestFingerprint, heldLock,
		)
		if err == nil {
			return id, nil
		}
		if !s.dialect.IsBusyError(err) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("start sync: gave up after %d retries on busy", maxAttempts)
}

func (s *Store) startSyncOnce(
	ctx context.Context,
	sourceID int64,
	syncType, operationID, requestFingerprint string,
	heldLock syncExecutionLock,
) (retID int64, retErr error) {
	executionLock := heldLock
	releaseWhenDone := executionLock == nil
	if releaseWhenDone {
		var err error
		executionLock, err = s.acquireSyncExecutionLock(ctx, sourceID)
		if err != nil {
			return 0, fmt.Errorf("acquire source %d sync execution lock: %w", sourceID, err)
		}
		defer func() {
			if retID == 0 {
				retErr = errors.Join(retErr, s.abandonSyncExecutionLock(sourceID, executionLock))
			}
		}()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, s.dialect.BeginWriteSQL()); err != nil {
		return 0, fmt.Errorf("begin write tx: %w", err)
	}
	committed := false
	defer rollbackManualUnlessDone(ctx, conn, &committed)

	rebind := s.dialect.Rebind
	now := s.dialect.Now()

	// Serialize against concurrent StartSync for the same source.
	// SQLite already serializes writers under BEGIN IMMEDIATE; PG
	// needs an explicit row lock on the source so the read snapshot
	// for the check below cannot miss a concurrently committed
	// running run.
	if releaseWhenDone {
		if err := s.recoverAbandonedSyncSourceQueries(ctx, conn, sourceID, now); err != nil {
			return 0, err
		}
	} else {
		if err := s.lockSyncMaintenanceGate(ctx, conn); err != nil {
			return 0, err
		}
		var lockedID int64
		if err := conn.QueryRowContext(ctx,
			rebind(`SELECT id FROM sources WHERE id = ?`+s.dialect.SelectForUpdate()),
			sourceID,
		).Scan(&lockedID); err != nil {
			return 0, fmt.Errorf("lock source row: %w", err)
		}
	}
	if err := s.rejectConflictingSyncOperation(ctx, conn, sourceID, operationID); err != nil {
		return 0, err
	}
	if operationID != "" {
		result, err := conn.ExecContext(ctx, rebind(fmt.Sprintf(`
			UPDATE sync_operations
			SET status = 'running', started_at = COALESCE(started_at, %s)
			WHERE id = ? AND source_id = ? AND status IN ('pending', 'running')
		`, now)), operationID, sourceID)
		if err != nil {
			return 0, fmt.Errorf("start sync operation %q: %w", operationID, err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("start sync operation %q: rows affected: %w", operationID, err)
		}
		if updated != 1 {
			return 0, fmt.Errorf("start sync operation %q: %w", operationID, ErrSyncRunNotFound)
		}
	}
	var syncRunID int64
	var personSweepLowerBound int64
	if err := conn.QueryRowContext(ctx, `
		SELECT sequence FROM person_sweep_change_clock WHERE singleton = TRUE`,
	).Scan(&personSweepLowerBound); err != nil {
		return 0, fmt.Errorf("capture sync person sweep lower bound: %w", err)
	}
	if err := conn.QueryRowContext(ctx,
		rebind(fmt.Sprintf(`
				INSERT INTO sync_runs (
					source_id, sync_type, started_at, status, messages_processed,
					messages_added, messages_updated, errors_count,
					request_fingerprint, operation_id
				)
				VALUES (?, ?, %s, 'running', 0, 0, 0, 0, NULLIF(?, ''), NULLIF(?, ''))
				RETURNING id
			`, now)),
		sourceID, syncType, requestFingerprint, operationID,
	).Scan(&syncRunID); err != nil {
		return 0, fmt.Errorf("insert sync_run: %w", err)
	}
	if _, err := conn.ExecContext(ctx, rebind(`
		INSERT INTO person_sweep_sync_publications
			(sync_run_id, source_id, lower_sequence)
		VALUES (?, ?, ?)`), syncRunID, sourceID, personSweepLowerBound); err != nil {
		return 0, fmt.Errorf("record sync person sweep lower bound: %w", err)
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	committed = true
	s.registerSyncExecutionLock(ctx, sourceID, syncRunID, executionLock, releaseWhenDone)
	return syncRunID, nil
}

func (s *Store) recoverAbandonedSyncSource(ctx context.Context, sourceID int64) error {
	return s.withoutSyncScope().withTxContext(ctx, func(tx *loggedTx) error {
		// Reserve SQLite's writer lock before recoverAbandonedSyncSourceQueries
		// reads sources; otherwise a concurrent writer turns its later UPDATEs
		// into an immediate SQLITE_BUSY error without waiting on _busy_timeout.
		if lockSQL := s.dialect.RowWriterLockSQL("sources", "updated_at"); lockSQL != "" {
			if _, err := tx.ExecContext(ctx, lockSQL, sourceID); err != nil {
				return fmt.Errorf("lock source row: %w", err)
			}
		}
		return s.recoverAbandonedSyncSourceQueries(ctx, tx, sourceID, s.dialect.Now())
	})
}

func (s *Store) recoverAbandonedSyncSourceQueries(
	ctx context.Context, q contextStatementQuerier, sourceID int64, now string,
) error {
	if err := s.lockSyncMaintenanceGate(ctx, q); err != nil {
		return err
	}
	var lockedID int64
	if err := q.QueryRowContext(ctx,
		s.Rebind(`SELECT id FROM sources WHERE id = ?`+s.dialect.SelectForUpdate()),
		sourceID,
	).Scan(&lockedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSourceNotFound
		}
		return fmt.Errorf("lock source row: %w", err)
	}
	if _, err := q.ExecContext(ctx, s.Rebind(fmt.Sprintf(`
		UPDATE sync_operations
		SET status = 'failed', finished_at = %s
		WHERE source_id = ? AND status = 'running'
		  AND EXISTS (
			SELECT 1 FROM sync_runs
			WHERE operation_id = sync_operations.id AND status = 'running'
		  )`, now)), sourceID); err != nil {
		return fmt.Errorf("fail abandoned sync operation: %w", err)
	}
	if _, err := q.ExecContext(ctx, s.Rebind(fmt.Sprintf(`
		UPDATE sync_runs
		SET status = 'failed', completed_at = %s,
			error_message = ?
		WHERE source_id = ? AND status = 'running'`, now)), syncWorkerExitedMessage, sourceID); err != nil {
		return fmt.Errorf("fail abandoned sync: %w", err)
	}
	return nil
}

// SyncOperation is the durable status of one higher-level sync invocation.
// A Gmail history recovery can contribute more than one SyncRun.
type SyncOperation struct {
	ID         string
	SourceID   int64
	Status     string
	CreatedAt  time.Time
	StartedAt  sql.NullTime
	FinishedAt sql.NullTime
	Runs       []*SyncRun
}

func (s *Store) rejectConflictingSyncOperation(
	ctx context.Context, q contextStatementQuerier, sourceID int64, operationID string,
) error {
	var conflictingID string
	err := q.QueryRowContext(ctx, s.Rebind(`
		SELECT id
		FROM sync_operations
		WHERE source_id = ?
		  AND status IN ('pending', 'running')
		  AND id != ?
		LIMIT 1
	`), sourceID, operationID).Scan(&conflictingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check source %d sync operation: %w", sourceID, err)
	}
	return fmt.Errorf("source %d sync operation %q: %w", sourceID, conflictingID, ErrSyncAlreadyActive)
}

// CreateSyncOperation reserves a source for a pending higher-level sync
// invocation before its worker starts.
func (s *Store) CreateSyncOperation(
	sourceID int64, operationID string,
) (operation *SyncOperation, retErr error) {
	if operationID == "" {
		return nil, errors.New("create sync operation: empty operation ID")
	}
	execution, err := s.AcquireSyncExecutionContext(context.Background(), sourceID)
	if err != nil {
		return nil, fmt.Errorf("reserve source %d for sync operation: %w", sourceID, err)
	}
	defer func() {
		if err := execution.Release(); err != nil {
			operation = nil
			retErr = errors.Join(retErr, fmt.Errorf("release source %d sync operation reservation: %w", sourceID, err))
		}
	}()

	var createdAt sql.NullTime
	err = s.withTx(func(tx *loggedTx) error {
		if err := s.lockSyncSourceTx(context.Background(), tx, sourceID); err != nil {
			return err
		}
		if err := s.rejectConflictingSyncOperation(
			context.Background(), tx, sourceID, operationID,
		); err != nil {
			return err
		}
		return tx.QueryRow(fmt.Sprintf(`
			INSERT INTO sync_operations (id, source_id, status, created_at)
			VALUES (?, ?, 'pending', %s)
			RETURNING created_at
		`, s.dialect.Now()), operationID, sourceID).Scan(&createdAt)
	})
	if err != nil {
		return nil, fmt.Errorf("create sync operation %q: %w", operationID, err)
	}
	created, err := requireNullTime(createdAt, "created_at")
	if err != nil {
		return nil, fmt.Errorf("create sync operation %q: %w", operationID, err)
	}
	return &SyncOperation{
		ID: operationID, SourceID: sourceID, Status: "pending", CreatedAt: created,
	}, nil
}

// FailUnfinishedSyncOperationsContext marks operations owned by an earlier
// daemon process. Callers must hold exclusive daemon ownership so no live
// worker can still be running or preparing an operation.
func (s *Store) FailUnfinishedSyncOperationsContext(ctx context.Context) (int64, error) {
	base := s.withoutSyncScope()
	var failed int64
	err := base.withTxContext(ctx, func(tx *loggedTx) error {
		now := base.dialect.Now()
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_runs
			SET status = 'failed', completed_at = %s,
				error_message = ?
			WHERE status = 'running'
			  AND operation_id IN (
				SELECT id FROM sync_operations
				WHERE status IN ('pending', 'running', 'failed')
			  )
		`, now), syncWorkerExitedMessage); err != nil {
			return fmt.Errorf("fail unfinished sync operation runs: %w", err)
		}
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_operations
			SET status = 'failed', finished_at = %s
			WHERE status IN ('pending', 'running')
		`, now))
		if err != nil {
			return fmt.Errorf("fail unfinished sync operations: %w", err)
		}
		failed, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("fail unfinished sync operations: rows affected: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return failed, nil
}

// GetSyncOperation returns every sync run attributed to operationID.
func (s *Store) GetSyncOperation(operationID string) (*SyncOperation, error) {
	return s.getSyncOperation(operationID)
}

func (s *Store) getSyncOperation(operationID string) (*SyncOperation, error) {
	op := &SyncOperation{ID: operationID}
	var createdAt sql.NullTime
	err := s.db.QueryRow(`
		SELECT source_id, status, created_at, started_at, finished_at
		FROM sync_operations
		WHERE id = ?
	`, operationID).Scan(
		&op.SourceID, &op.Status, &createdAt, &op.StartedAt, &op.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("sync operation %q: %w", operationID, ErrSyncRunNotFound)
	}
	if err != nil {
		return nil, err
	}
	op.CreatedAt, err = requireNullTime(createdAt, "created_at")
	if err != nil {
		return nil, fmt.Errorf("sync operation %q: %w", operationID, err)
	}
	rows, err := s.db.Query(`
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, COALESCE(sync_type, '')
		FROM sync_runs
		WHERE operation_id = ?
		ORDER BY id
	`, operationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var run SyncRun
		var startedAt sql.NullTime
		if err := rows.Scan(
			&run.ID, &run.SourceID, &startedAt, &run.CompletedAt, &run.Status,
			&run.MessagesProcessed, &run.MessagesAdded, &run.MessagesUpdated, &run.ErrorsCount,
			&run.ErrorMessage, &run.CursorBefore, &run.CursorAfter, &run.SyncType,
		); err != nil {
			return nil, err
		}
		run.StartedAt, err = requireNullTime(startedAt, "started_at")
		if err != nil {
			return nil, fmt.Errorf("sync_run %d: %w", run.ID, err)
		}
		op.Runs = append(op.Runs, &run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return op, nil
}

func (s *Store) recoverSyncSourceIfUnowned(ctx context.Context, sourceID int64) (bool, error) {
	execution, err := s.AcquireSyncExecutionContext(ctx, sourceID)
	if errors.Is(err, ErrSyncAlreadyActive) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, execution.Release()
}

// SyncOperationPause distinguishes a daemon yield from a history recovery pause.
const SyncOperationPause = "paused for a waiting change"

func (r *SyncRun) PausedForChange() bool {
	return r.Status == SyncStatusPaused && r.ErrorMessage.Valid && r.ErrorMessage.String == SyncOperationPause
}

// PauseSyncOperationRuns closes runs left open by a stopped child without
// losing their checkpoints or releasing the operation's source reservation.
func (s *Store) PauseSyncOperationRuns(ctx context.Context, operationID string) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE sync_runs SET status = 'paused', completed_at = %s, error_message = ?
		WHERE operation_id = ? AND status IN ('running', 'failed', 'paused')
	`, s.dialect.Now()), SyncOperationPause, operationID)
	return err
}

// FinishSyncOperation records the first terminal result for an operation.
// Repeated finalization is idempotent and cannot replace that result.
func (s *Store) FinishSyncOperation(ctx context.Context, operationID, status string) error {
	if status != "done" && status != "failed" {
		return fmt.Errorf("invalid sync operation status %q", status)
	}
	base := s.withoutSyncScope()
	return base.withTxContext(ctx, func(tx *loggedTx) error {
		if err := base.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		now := base.dialect.Now()
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_operations
			SET status = ?, finished_at = %s
			WHERE id = ? AND status IN ('pending', 'running')
		`, now), status, operationID)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("finish sync operation %q: rows affected: %w", operationID, err)
		}
		currentStatus := status
		if updated != 1 {
			if err := tx.QueryRowContext(ctx, `SELECT status FROM sync_operations WHERE id = ?`, operationID).Scan(&currentStatus); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("finish sync operation %q: %w", operationID, ErrSyncRunNotFound)
				}
				return fmt.Errorf("read finished sync operation %q: %w", operationID, err)
			}
		}
		if currentStatus != "done" && currentStatus != SyncStatusFailed {
			return fmt.Errorf("finish sync operation %q: unexpected status %q", operationID, currentStatus)
		}
		if currentStatus != SyncStatusFailed {
			return nil
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_runs
			SET status = 'failed', completed_at = %s, error_message = ?
			WHERE operation_id = ? AND status = 'running'
		`, now), syncWorkerExitedMessage, operationID); err != nil {
			return fmt.Errorf("fail running sync runs for operation %q: %w", operationID, err)
		}
		return nil
	})
}

// UpdateSyncCheckpoint saves progress for resumption.
func (s *Store) UpdateSyncCheckpoint(syncID int64, cp *Checkpoint) error {
	return s.UpdateSyncCheckpointContext(context.Background(), syncID, cp)
}

// UpdateSyncCheckpointContext is the request-aware form of
// UpdateSyncCheckpoint.
func (s *Store) UpdateSyncCheckpointContext(ctx context.Context, syncID int64, cp *Checkpoint) error {
	if (cp.HandoffCursor != "" || cp.InheritFromSyncID != 0) && s.syncGeneration == nil {
		return errors.New("checkpoint handoff cursor: sync-scoped store required")
	}
	write := func(q querier) error {
		if cp.InheritFromSyncID != 0 {
			if _, err := q.Exec(`
				UPDATE person_sweep_sync_publications
				SET lower_sequence = COALESCE((
					SELECT prior.lower_sequence FROM person_sweep_sync_publications prior
					WHERE prior.sync_run_id = ?
					  AND prior.source_id = person_sweep_sync_publications.source_id
				), lower_sequence)
				WHERE sync_run_id = ?`, cp.InheritFromSyncID, syncID); err != nil {
				return fmt.Errorf("inherit sync publication range: %w", err)
			}
		}
		_, err := q.Exec(`
		UPDATE sync_runs
		SET cursor_before = ?,
		    cursor_after = COALESCE(NULLIF(?, ''), cursor_after),
		    messages_processed = ?,
		    messages_added = ?,
		    messages_updated = ?,
		    errors_count = ?
		WHERE id = ?
		`, cp.PageToken, cp.HandoffCursor, cp.MessagesProcessed, cp.MessagesAdded, cp.MessagesUpdated, cp.ErrorsCount, syncID)
		return err
	}
	if s.syncGeneration != nil {
		if syncID != s.syncGeneration.runID {
			return fmt.Errorf("checkpoint sync run %d through scoped run %d: %w",
				syncID, s.syncGeneration.runID, ErrSyncRunSuperseded)
		}
		return s.withTxContext(ctx, func(tx *loggedTx) error {
			return write(boundQuerier{ctx: ctx, q: tx})
		})
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

// UpdateSyncMessagesAdded records a run's added count without advancing the
// rest of its checkpoint.
func (s *Store) UpdateSyncMessagesAdded(syncID, added int64) error {
	const query = `UPDATE sync_runs SET messages_added = ? WHERE id = ?`
	if s.syncGeneration == nil {
		_, err := s.db.Exec(query, added, syncID)
		return err
	}
	if syncID != s.syncGeneration.runID {
		return fmt.Errorf("count sync run %d through scoped run %d: %w",
			syncID, s.syncGeneration.runID, ErrSyncRunSuperseded)
	}
	return s.withTx(func(tx *loggedTx) error {
		_, err := tx.Exec(query, added, syncID)
		return err
	})
}

// PinSyncHandoffCursorContext records the history cursor a resumable recovery
// must catch up from after its full enumeration. Completion replaces cursor_after
// with the final published cursor, which can be newer than this baseline.
func (s *Store) PinSyncHandoffCursorContext(ctx context.Context, syncID int64, cursor string) error {
	if cursor == "" {
		return errors.New("pin sync handoff cursor: empty cursor")
	}
	if s.syncGeneration == nil {
		return errors.New("pin sync handoff cursor: sync-scoped store required")
	}
	if syncID != s.syncGeneration.runID {
		return fmt.Errorf("pin handoff cursor for sync run %d through scoped run %d: %w",
			syncID, s.syncGeneration.runID, ErrSyncRunSuperseded)
	}
	write := func(q querier) error {
		_, err := q.Exec(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`, cursor, syncID)
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		return write(boundQuerier{ctx: ctx, q: tx})
	})
}

// ImportError identifies an item left out of a local import.
type ImportError struct {
	Name string
	Err  error
}

func (f ImportError) Error() string {
	message := f.Err.Error()
	if e, ok := errors.AsType[*os.PathError](f.Err); ok {
		message = strings.Replace(message, e.Error(), e.Err.Error(), 1)
	} else if e, ok := errors.AsType[*os.LinkError](f.Err); ok {
		message = strings.Replace(message, e.Error(), e.Err.Error(), 1)
	}
	if f.Name == "" {
		return message
	}
	return f.Name + ": " + message
}

// RecordImportFailuresContext saves display-only failures outside mail retry phases.
func (s *Store) RecordImportFailuresContext(ctx context.Context, syncID int64, failures []ImportError) error {
	for _, failure := range failures {
		if err := s.RecordSyncRunItemContext(ctx, SyncRunItem{
			SyncRunID: syncID, SourceMessageID: uuid.NewString(), Phase: "import",
			Status: SyncRunItemStatusError, ErrorKind: "import_error", ErrorMessage: textutil.SanitizeTerminal(failure.Error()),
		}); err != nil {
			return err
		}
	}
	return nil
}

// RecordSyncRunItem records a per-item outcome. Gmail also uses acquisition
// errors as retry debt, so callers must not advance past an acquisition whose
// error could not be recorded.
func (s *Store) RecordSyncRunItem(item SyncRunItem) error {
	return s.RecordSyncRunItemContext(context.Background(), item)
}

// RecordSyncRunItemContext honors cancellation during RecordSyncRunItem.
func (s *Store) RecordSyncRunItemContext(ctx context.Context, item SyncRunItem) error {
	if s.syncGeneration != nil {
		if item.SyncRunID != s.syncGeneration.runID {
			return fmt.Errorf("record item for a different sync generation: %w", ErrSyncRunSuperseded)
		}
		return s.withTxContext(ctx, func(tx *loggedTx) error { return s.recordSyncRunItemWith(ctx, tx, item) })
	}
	return s.recordSyncRunItemWith(ctx, s.db, item)
}

func (s *Store) recordSyncRunItemWith(ctx context.Context, q contextQuerier, item SyncRunItem) error {
	_, err := q.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO sync_run_items (
			sync_run_id, source_message_id, phase, status,
			error_kind, error_message, created_at
		) VALUES (?, ?, ?, ?, ?, ?, %s)
	`, s.dialect.Now()),
		item.SyncRunID, item.SourceMessageID, item.Phase, item.Status,
		item.ErrorKind, item.ErrorMessage,
	)
	if err != nil {
		return fmt.Errorf("insert sync_run_item: %w", err)
	}
	return nil
}

// CountSyncRunItems returns the number of recorded per-item sync outcomes for
// a run. If status is non-empty, only items with that status are counted.
func (s *Store) CountSyncRunItems(syncRunID int64, status string) (int64, error) {
	return s.CountSyncRunItemsContext(context.Background(), syncRunID, status)
}

// CountSyncRunItemsContext counts sync items while honoring request cancellation.
func (s *Store) CountSyncRunItemsContext(ctx context.Context, syncRunID int64, status string) (int64, error) {
	query := `SELECT COUNT(*) FROM sync_run_items WHERE sync_run_id = ?`
	args := []any{syncRunID}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	var count int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count sync_run_items: %w", err)
	}
	return count, nil
}

// ListSyncRunItems returns the newest recorded per-item sync outcomes for a
// run. If status is non-empty, only items with that status are returned.
func (s *Store) ListSyncRunItems(syncRunID int64, status string, limit int) ([]SyncRunItem, error) {
	return s.ListSyncRunItemsContext(context.Background(), syncRunID, status, limit)
}

// ListSyncRunItemsContext lists sync items while honoring request cancellation.
// Error projection omits settled synthetic file obligations before applying
// the limit. An empty status still returns the unfiltered durable ledger.
func (s *Store) ListSyncRunItemsContext(ctx context.Context, syncRunID int64, status string, limit int) ([]SyncRunItem, error) {
	if limit <= 0 {
		return nil, nil
	}

	query := `
		SELECT id, sync_run_id, source_message_id, phase, status,
		       error_kind, error_message, created_at
		FROM sync_run_items
		WHERE sync_run_id = ?
	`
	args := []any{syncRunID}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	if status == SyncRunItemStatusError {
		// Hide settled synthetic markers and PST "#saving" entries, not genuine
		// failures, even if repaired. A saved SyncTech message with a file left
		// out isn't a failure either; Sources lists it as unresolved.
		query += ` AND COALESCE(error_kind, '') NOT IN ('` + SynctechAttachmentsTooLarge + `', '` + SynctechAttachmentsDamaged + `') AND NOT (
			(COALESCE(error_kind, '') IN ('attachment_error', 'remote_image_error', 'attachment_remote_image_error')
			  AND COALESCE(error_message, '') = ?
			  OR source_message_id LIKE '%#saving')
			AND EXISTS (
				SELECT 1 FROM sync_run_items settled
				JOIN sync_runs settled_run ON settled_run.id = settled.sync_run_id
				WHERE settled.source_message_id = sync_run_items.source_message_id
				  AND settled.id > sync_run_items.id
				  AND settled.phase IN ('fetch', 'ingest') AND settled.status = 'resolved'
				  AND settled_run.source_id = (
					SELECT source_id FROM sync_runs WHERE id = sync_run_items.sync_run_id
				  )
			)
		)`
		args = append(args, SyncRunItemFilesPendingMessage)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sync_run_items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanSyncRunItems(rows)
}

// ListUnresolvedSyncItemErrors returns the latest fetch or ingest outcome for
// each source message since the latest completed incremental run, keeping only
// errors. That run supersedes older debt by recording anything still failing.
func (s *Store) ListUnresolvedSyncItemErrors(ctx context.Context, sourceID int64) ([]SyncRunItem, error) {
	var lowerBound int64
	last, err := s.getLastSuccessfulSyncContext(ctx, sourceID, "=", "incremental")
	if err != nil && !errors.Is(err, ErrSyncRunNotFound) {
		return nil, fmt.Errorf("find latest completed incremental: %w", err)
	}
	if last != nil {
		lowerBound = last.ID
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sync_run_id, source_message_id, phase, status,
		       error_kind, error_message, created_at
		FROM sync_run_items
		WHERE id IN (`+latestSyncItemIDsQuery(false)+`) AND status = ?
		ORDER BY id
	`, sourceID, lowerBound, SyncRunItemStatusError)
	if err != nil {
		return nil, fmt.Errorf("list unresolved sync item errors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanSyncRunItems(rows)
}

// ListRemoteImageErrorsContext returns the failed outcomes of a message that had
// remote images to save, oldest first, since the message was last complete. The
// failure can also be about its other files.
func (s *Store) ListRemoteImageErrorsContext(ctx context.Context, sourceID int64, sourceMessageID string) ([]SyncRunItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.sync_run_id, i.source_message_id, i.phase, i.status,
		       i.error_kind, i.error_message, i.created_at
		FROM sync_run_items i JOIN sync_runs r ON r.id = i.sync_run_id
		WHERE i.phase = 'ingest' AND i.source_message_id = ? AND r.source_id = ? AND i.status = ?
		  AND i.error_kind IN ('remote_image_error', 'attachment_remote_image_error')
		  AND NOT EXISTS (
			SELECT 1 FROM sync_run_items settled JOIN sync_runs settled_run ON settled_run.id = settled.sync_run_id
			WHERE settled.source_message_id = i.source_message_id AND settled.id > i.id
			  AND settled.phase IN ('fetch', 'ingest') AND settled.status = 'resolved'
			  AND settled_run.source_id = r.source_id
		  )
		ORDER BY i.id
	`, sourceMessageID, sourceID, SyncRunItemStatusError)
	if err != nil {
		return nil, fmt.Errorf("list remote image errors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanSyncRunItems(rows)
}

const SyncRunItemPhaseAttachmentRepair = "attachment_repair"

// DeferredAttachmentRepair identifies retained MIME whose last repair could not
// determine the complete attachment set.
type DeferredAttachmentRepair struct {
	MessageID       int64
	SourceMessageID string
	Detail          string
}

// Match both the current identity and the original identity retained by a source merge.
const attachmentRepairIdentityMatch = `(
	(r.source_id = m.source_id AND i.source_message_id = m.source_message_id)
	OR EXISTS (SELECT 1 FROM source_merge_messages sm WHERE sm.message_id = m.id
		AND sm.original_source_id = r.source_id AND sm.original_message_id = i.source_message_id)
)`

const latestMessageAttachmentRepairQuery = `SELECT MAX(i.id) FROM sync_run_items i
	JOIN sync_runs r ON r.id = i.sync_run_id
	WHERE i.phase = 'attachment_repair'
	AND i.source_message_id IN (m.source_message_id, COALESCE(
		(SELECT sm.original_message_id FROM source_merge_messages sm WHERE sm.message_id = m.id), m.source_message_id))
	AND ` + attachmentRepairIdentityMatch

// deferredAttachmentRepairsQuery binds (sourceID, sourceID, status). It selects
// by the same identities and latest outcome as latestMessageAttachmentRepairQuery.
//
// Every Gmail sync runs this, so its cost follows the few recorded repairs, not
// the source's messages. CROSS JOIN keeps SQLite from starting at messages.
// PostgreSQL treats CROSS JOIN plus WHERE as an ordinary inner join.
const deferredAttachmentRepairsQuery = `
	WITH item AS (
		SELECT i.id, i.source_message_id, r.source_id
		FROM sync_run_items i CROSS JOIN sync_runs r
		WHERE i.phase = 'attachment_repair' AND r.id = i.sync_run_id
	), outcome AS (
		SELECT m.id AS message_id, item.id AS item_id
		FROM item CROSS JOIN messages m
		WHERE item.source_id = ? AND m.source_id = item.source_id
		  AND m.source_message_id = item.source_message_id
		UNION ALL
		SELECT sm.message_id, item.id
		FROM item CROSS JOIN source_merge_messages sm
		WHERE sm.original_source_id = item.source_id
		  AND sm.original_message_id = item.source_message_id
	), latest AS (
		SELECT message_id, MAX(item_id) AS item_id FROM outcome GROUP BY message_id
	)
	SELECT m.id, m.source_message_id, i.error_message
	FROM latest CROSS JOIN sync_run_items i CROSS JOIN messages m
	WHERE i.id = latest.item_id AND m.id = latest.message_id
	  AND m.source_id = ? AND m.deleted_at IS NULL AND i.status = ?
	ORDER BY i.id, m.id`

// ListDeferredAttachmentRepairsContext reads the latest attachment repair
// outcome per archived identity. These outcomes outlive the acquisition replay
// boundary and are independent of fetch, ingest and remote image outcomes.
func (s *Store) ListDeferredAttachmentRepairsContext(ctx context.Context, sourceID int64) ([]DeferredAttachmentRepair, error) {
	rows, err := s.db.QueryContext(ctx, deferredAttachmentRepairsQuery,
		sourceID, sourceID, SyncRunItemStatusSkipped)
	if err != nil {
		return nil, fmt.Errorf("list deferred attachment repairs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var repairs []DeferredAttachmentRepair
	for rows.Next() {
		var repair DeferredAttachmentRepair
		if err := rows.Scan(&repair.MessageID, &repair.SourceMessageID, &repair.Detail); err != nil {
			return nil, fmt.Errorf("scan deferred attachment repair: %w", err)
		}
		repairs = append(repairs, repair)
	}
	return repairs, rows.Err()
}

// ListAcquisitionOutcomesContext returns every retained fetch or ingest
// outcome for a source, newest first.
func (s *Store) ListAcquisitionOutcomesContext(ctx context.Context, sourceID int64) ([]SyncRunItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.sync_run_id, i.source_message_id, i.phase, i.status,
		       i.error_kind, i.error_message, i.created_at
		FROM sync_run_items i
		JOIN sync_runs r ON r.id = i.sync_run_id
		WHERE r.source_id = ? AND i.phase IN ('fetch', 'ingest')
		ORDER BY i.id DESC
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list acquisition outcomes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanSyncRunItems(rows)
}

func scanSyncRunItems(rows *sqltrace.Rows) ([]SyncRunItem, error) {
	items := make([]SyncRunItem, 0)
	for rows.Next() {
		var item SyncRunItem
		var createdAt sql.NullTime
		if err := rows.Scan(
			&item.ID, &item.SyncRunID, &item.SourceMessageID, &item.Phase,
			&item.Status, &item.ErrorKind, &item.ErrorMessage, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan sync_run_item: %w", err)
		}
		var err error
		item.CreatedAt, err = requireNullTime(createdAt, "created_at")
		if err != nil {
			return nil, fmt.Errorf("sync_run_item %d: %w", item.ID, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sync_run_items: %w", err)
	}
	return items, nil
}

// CompleteSync marks a sync as successfully completed.
func (s *Store) CompleteSync(syncID int64, finalHistoryID string) error {
	return s.CompleteSyncContext(context.Background(), syncID, finalHistoryID)
}

// CompleteSyncContext is the request-aware form of CompleteSync.
func (s *Store) CompleteSyncContext(ctx context.Context, syncID int64, finalHistoryID string) error {
	return s.CompleteSyncResolvingContext(ctx, syncID, finalHistoryID, nil)
}

// CompleteSyncResolvingContext completes a sync and, in the same transaction,
// records the given items as resolved by it.
func (s *Store) CompleteSyncResolvingContext(ctx context.Context, syncID int64, finalHistoryID string, resolved []string) error {
	// Terminal writes already fence status/current-generation inside their
	// callback. Avoid the scoped mutation pre-fence here: cursor publication
	// takes the source row before the run row, matching StartSync's lock order.
	completionStore := s.withoutSyncScope()
	err := completionStore.withTxContext(ctx, func(tx *loggedTx) error {
		var sourceID int64
		err := tx.QueryRowContext(ctx, s.Rebind(fmt.Sprintf(`
			UPDATE sync_runs
			SET status = 'completed', completed_at = %s, cursor_after = ?
			WHERE id = ? AND status = 'running'
			RETURNING source_id`, s.dialect.Now())), finalHistoryID, syncID).Scan(&sourceID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("complete sync %d: %w", syncID, ErrSyncRunSuperseded)
		}
		if err != nil {
			return fmt.Errorf("complete sync %d: %w", syncID, err)
		}
		if err := completionStore.coalescePersonSweepChangesTx(ctx, tx, syncID, sourceID); err != nil {
			return fmt.Errorf("complete sync %d: %w", syncID, err)
		}
		for _, id := range resolved {
			item := SyncRunItem{SyncRunID: syncID, SourceMessageID: id, Phase: "ingest", Status: SyncRunItemStatusResolved}
			if err := completionStore.recordSyncRunItemWith(ctx, tx, item); err != nil {
				return fmt.Errorf("complete sync %d: %w", syncID, err)
			}
		}
		return nil
	})
	if err == nil {
		completionStore.clearCompletedSyncCursors(ctx, syncID)
		completionStore.optimizeAfterSync(ctx)
		completionStore.truncateOversizedWALAfterSync(ctx)
	}
	result := completionStore.finalizeSyncExecution(syncID, err)
	if err == nil {
		completionStore.AttachSavedContacts(ctx)
	}
	return result
}

// CompleteSyncAndUpdateSourceCursor atomically publishes a source cursor and
// completes its still-current sync generation.
func (s *Store) CompleteSyncAndUpdateSourceCursor(
	syncID int64, sourceID int64, finalHistoryID string,
) error {
	return s.CompleteSyncAndUpdateSourceCursorContext(
		context.Background(), syncID, sourceID, finalHistoryID,
	)
}

// CompleteSyncAndUpdateSourceCursorContext is the request-aware form of
// CompleteSyncAndUpdateSourceCursor. It shares the source lock used by
// StartSync, so a newer generation cannot start between cursor publication and
// run completion.
func (s *Store) CompleteSyncAndUpdateSourceCursorContext(
	ctx context.Context, syncID int64, sourceID int64, finalHistoryID string,
) error {
	return s.completeSyncAndUpdateSourceContext(
		ctx, syncID, sourceID, finalHistoryID, true,
	)
}

// CompleteSyncAndPreserveSourceCursorContext completes a bounded full sync
// without treating its partial mailbox view as an incremental-sync baseline.
// The source still records when the successful run finished.
func (s *Store) CompleteSyncAndPreserveSourceCursorContext(
	ctx context.Context, syncID int64, sourceID int64, finalHistoryID string,
) error {
	return s.completeSyncAndUpdateSourceContext(
		ctx, syncID, sourceID, finalHistoryID, false,
	)
}

func (s *Store) completeSyncAndUpdateSourceContext(
	ctx context.Context,
	syncID int64,
	sourceID int64,
	finalHistoryID string,
	updateCursor bool,
) error {
	completionStore := s.withoutSyncScope()
	err := completionStore.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.validateCurrentSyncGeneration(
			ctx, tx, sourceID, syncID, SyncStatusRunning,
		); err != nil {
			return fmt.Errorf("complete sync %d: %w", syncID, err)
		}

		now := s.dialect.Now()
		updateSourceSQL := fmt.Sprintf(`
			UPDATE sources
			SET last_sync_at = %s, updated_at = %s
			WHERE id = ?
		`, now, now)
		args := []any{sourceID}
		if updateCursor {
			updateSourceSQL = fmt.Sprintf(`
				UPDATE sources
				SET sync_cursor = ?, last_sync_at = %s, updated_at = %s
				WHERE id = ?
			`, now, now)
			args = []any{finalHistoryID, sourceID}
		}
		result, err := tx.ExecContext(ctx, updateSourceSQL, args...)
		if err != nil {
			return fmt.Errorf("complete sync %d: update source cursor: %w", syncID, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("complete sync %d: inspect source cursor update: %w", syncID, err)
		}
		if rows != 1 {
			return fmt.Errorf("complete sync %d: source %d not found", syncID, sourceID)
		}

		result, err = tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_runs
			SET status = 'completed',
			    completed_at = %s,
			    cursor_after = ?
			WHERE id = ? AND source_id = ? AND status = 'running'
		`, now), finalHistoryID, syncID, sourceID)
		if err != nil {
			return fmt.Errorf("complete sync %d: %w", syncID, err)
		}
		rows, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("complete sync %d: inspect update: %w", syncID, err)
		}
		if rows != 1 {
			return fmt.Errorf("complete sync %d: %w", syncID, ErrSyncRunSuperseded)
		}
		if err := completionStore.coalescePersonSweepChangesTx(ctx, tx, syncID, sourceID); err != nil {
			return fmt.Errorf("complete sync %d: %w", syncID, err)
		}
		return nil
	})
	if err == nil {
		completionStore.clearCompletedSyncCursors(ctx, syncID)
		completionStore.optimizeAfterSync(ctx)
		completionStore.truncateOversizedWALAfterSync(ctx)
	}
	result := completionStore.finalizeSyncExecution(syncID, err)
	if err == nil {
		completionStore.AttachSavedContacts(ctx)
	}
	return result
}

// clearCompletedSyncCursors drops the checkpoints that a completed run replaces.
// OwnImport does it once its importer has returned, because a run completed
// while the importer panics replaces nothing.
func (s *Store) clearCompletedSyncCursors(ctx context.Context, syncID int64) {
	if state := s.syncExecutionLocks; state != nil {
		state.mu.Lock()
		owner := state.byRun[syncID].owner
		wait := owner != nil && owner.oneImport
		if wait {
			owner.completed = append(owner.completed, syncID)
		}
		state.mu.Unlock()
		if wait {
			return
		}
	}
	s.clearSupersededSyncCursors(ctx, syncID, false)
}

// clearSupersededSyncCursors performs best-effort maintenance after the terminal record is durable.
func (s *Store) clearSupersededSyncCursors(ctx context.Context, syncID int64, requireCheckpoint bool) {
	var sourceID int64
	var syncType string
	var checkpoint sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT source_id, sync_type, cursor_before FROM sync_runs WHERE id = ?`, syncID).Scan(&sourceID, &syncType, &checkpoint)
	if err == nil && requireCheckpoint && checkpoint.String == "" {
		return
	}
	if err == nil {
		typeFilter := "sync_type = ?"
		selection := lastSuccessfulSyncSelection("=")
		args := []any{sourceID, syncID, syncType, sourceID, syncType, sourceID}
		if syncType == "slack" || syncType == "slack_media" {
			typeFilter = "sync_type IN ('', 'slack', 'slack_media')"
			selection = lastSuccessfulSyncSelection("")
			args = []any{sourceID, syncID, sourceID, sourceID}
		}
		_, err = s.db.ExecContext(ctx, `
			UPDATE sync_runs SET cursor_before = NULL, cursor_after = NULL
			WHERE source_id = ? AND id < ? AND `+typeFilter+`
			AND (cursor_before IS NOT NULL OR cursor_after IS NOT NULL)
			AND id <> COALESCE((SELECT id `+selection+`), 0)
			AND id <> COALESCE((SELECT id FROM sync_runs WHERE source_id = ? ORDER BY started_at DESC, id DESC LIMIT 1), 0)`, args...)
	}
	if err != nil {
		slog.Warn("clear superseded sync cursors failed", "sync_id", syncID, "error", err)
	}
}

// finalizeSyncExecution releases source ownership after a terminal write
// attempt. Once a worker attempts its terminal transition, it must not retain
// execution ownership even when the database rejects that transition; the next
// owner can then recover the still-running row.
func (s *Store) finalizeSyncExecution(syncID int64, writeErr error) error {
	releaseErr := s.withoutSyncScope().releaseSyncExecutionLock(syncID)
	if writeErr == nil {
		return releaseErr
	}
	if releaseErr == nil {
		return writeErr
	}
	return errors.Join(writeErr, releaseErr)
}

func (s *Store) validateCurrentSyncGeneration(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	syncRunID int64,
	expectedStatus string,
) error {
	if err := s.lockSyncSourceTx(ctx, tx, sourceID); err != nil {
		return err
	}

	var latestID int64
	var latestStatus string
	err := tx.QueryRowContext(ctx, `
		SELECT id, status FROM sync_runs
		WHERE source_id = ?
		ORDER BY id DESC
		LIMIT 1
	`, sourceID).Scan(&latestID, &latestStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSyncRunSuperseded
	}
	if err != nil {
		return fmt.Errorf("query current sync generation for source %d: %w", sourceID, err)
	}
	if latestID != syncRunID || latestStatus != expectedStatus {
		return fmt.Errorf(
			"latest sync %d is %s, want sync %d in %s: %w",
			latestID, latestStatus, syncRunID, expectedStatus, ErrSyncRunSuperseded,
		)
	}
	return nil
}

// lockSyncMaintenanceGate must precede source/operation locks in transactions
// that later write sync_runs. Scoped writes already take this table lock in
// their generation fence. ROW EXCLUSIVE lets syncs proceed together but makes
// BeginExclusive wait before it holds any of their table locks. Attribution
// transactions instead gate maintenance on the identity row before their fence.
// Cascade-child writers use the same gate through
// withSourceMaintenanceGateContext, before child writes and parent FK checks.
func (s *Store) lockSyncMaintenanceGate(ctx context.Context, q contextStatementQuerier) error {
	if !s.IsPostgreSQL() {
		return nil
	}
	if _, err := q.ExecContext(ctx, "LOCK TABLE sync_runs IN ROW EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock sync maintenance gate: %w", err)
	}
	return nil
}

func (s *Store) lockSyncSourceTx(ctx context.Context, tx *loggedTx, sourceID int64) error {
	if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
		return err
	}
	result, err := tx.ExecContext(
		ctx, `UPDATE sources SET updated_at = updated_at WHERE id = ?`, sourceID,
	)
	if err != nil {
		return fmt.Errorf("lock source %d for sync generation: %w", sourceID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("lock source %d for sync generation: inspect update: %w", sourceID, err)
	}
	if rows != 1 {
		return fmt.Errorf("lock source %d for sync generation: %w", sourceID, ErrSourceNotFound)
	}
	return nil
}

// FailSync marks a sync as failed with an error message.
func (s *Store) FailSync(syncID int64, errMsg string) error {
	return s.FailSyncContext(context.Background(), syncID, errMsg)
}

// ErrSyncPanicked is recorded on a run whose importer panicked.
var ErrSyncPanicked = errors.New("unexpected internal failure")

// FailSyncOnPanic marks the run failed when its importer panics, which releases
// the source for the next sync, and then panics again. Defer it directly.
func (s *Store) FailSyncOnPanic(ctx context.Context, syncID int64) {
	if recovered := recover(); recovered != nil {
		_ = s.FailSyncContext(context.WithoutCancel(ctx), syncID, ErrSyncPanicked.Error())
		panic(recovered)
	}
}

// RecordNotStartedSync records a failed run for an attempt that stopped
// before its importer started one, so source status shows that failure
// instead of the previous run's result.
func (s *Store) RecordNotStartedSync(ctx context.Context, sourceID int64, errMsg string) error {
	syncID, err := s.StartSyncContext(ctx, sourceID, SyncTypeNotStarted)
	if err != nil {
		return fmt.Errorf("record not-started sync: %w", err)
	}
	return s.FailSyncContext(ctx, syncID, errMsg)
}

// FailSyncContext marks a sync as failed using ctx for the terminal write.
func (s *Store) FailSyncContext(ctx context.Context, syncID int64, errMsg string) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE sync_runs
		SET status = 'failed',
		    completed_at = %s,
		    error_message = ?
		WHERE id = ?
	`, s.dialect.Now()), errMsg, syncID)
	if err == nil {
		s.withoutSyncScope().clearSupersededSyncCursors(ctx, syncID, true)
	}
	return s.finalizeSyncExecution(syncID, err)
}

// FailSyncAndClearSourceCursorContext atomically rejects one expired cursor
// and fails the still-current sync generation that observed it.
func (s *Store) FailSyncAndClearSourceCursorContext(
	ctx context.Context, syncID, sourceID int64, errMsg string,
) error {
	transitionStore := s.withoutSyncScope()
	err := transitionStore.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.validateCurrentSyncGeneration(
			ctx, tx, sourceID, syncID, SyncStatusRunning,
		); err != nil {
			return fmt.Errorf("fail sync %d and clear source cursor: %w", syncID, err)
		}

		now := s.dialect.Now()
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sources
			SET sync_cursor = '', last_sync_at = %s, updated_at = %s
			WHERE id = ?
		`, now, now), sourceID)
		if err != nil {
			return fmt.Errorf("fail sync %d and clear source cursor: %w", syncID, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("fail sync %d and clear source cursor: inspect source update: %w", syncID, err)
		}
		if rows != 1 {
			return fmt.Errorf("fail sync %d and clear source cursor: source %d not found", syncID, sourceID)
		}

		result, err = tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sync_runs
			SET status = 'failed', completed_at = %s, error_message = ?
			WHERE id = ? AND source_id = ? AND status = 'running'
		`, now), errMsg, syncID, sourceID)
		if err != nil {
			return fmt.Errorf("fail sync %d and clear source cursor: %w", syncID, err)
		}
		rows, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("fail sync %d and clear source cursor: inspect sync update: %w", syncID, err)
		}
		if rows != 1 {
			return fmt.Errorf("fail sync %d and clear source cursor: %w", syncID, ErrSyncRunSuperseded)
		}
		return nil
	})
	return transitionStore.finalizeSyncExecution(syncID, err)
}

// FailSyncWithCheckpoint marks a sync failed while preserving its last
// in-memory progress counters in the same statement. Importers use this when a
// prior checkpoint UPDATE itself failed, so the terminal row still records how
// much work and how many item errors occurred when failure finalization remains
// reachable.
func (s *Store) FailSyncWithCheckpoint(syncID int64, errMsg string, cp *Checkpoint) error {
	return s.FailSyncWithCheckpointContext(context.Background(), syncID, errMsg, cp)
}

// FailSyncWithCheckpointContext honors cancellation during FailSyncWithCheckpoint.
func (s *Store) FailSyncWithCheckpointContext(ctx context.Context, syncID int64, errMsg string, cp *Checkpoint) error {
	return s.finishSyncWithCheckpoint(ctx, syncID, SyncStatusFailed, errMsg, cp, false)
}

// InterruptSyncWithCheckpoint preserves progress when an importer exits early.
// A scheduler handoff is cancelled rather than failed only when there are no
// independent callback or item errors. Finalization must outlive the cancelled
// worker context so the next attempt can resume its last in-memory progress.
func (s *Store) InterruptSyncWithCheckpoint(ctx context.Context, syncID int64, syncErr error, cp *Checkpoint) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if jobctx.YieldedToWaiter(ctx) && jobctx.ErrorAfterYield(ctx, syncErr) == nil && cp != nil && cp.ErrorsCount == 0 {
		return s.finishSyncWithCheckpoint(cleanupCtx, syncID, SyncStatusCancelled, "", cp, false)
	}
	return s.FailSyncWithCheckpointContext(cleanupCtx, syncID, syncErr.Error(), cp)
}

// PauseSyncWithCheckpoint finishes a resumable pass without recording a failure.
func (s *Store) PauseSyncWithCheckpoint(ctx context.Context, syncID int64, cp *Checkpoint) error {
	return s.finishSyncWithCheckpoint(ctx, syncID, SyncStatusPaused, "", cp, false)
}

// CancelSyncWithCheckpoint finishes a run while keeping it resumable.
func (s *Store) CancelSyncWithCheckpoint(ctx context.Context, syncID int64, cp *Checkpoint) error {
	return s.finishSyncWithCheckpoint(ctx, syncID, SyncStatusCancelled, "", cp, true)
}

func (s *Store) finishSyncWithCheckpoint(ctx context.Context, syncID int64, status, errMsg string, cp *Checkpoint, requireRunning bool) error {
	if cp == nil {
		return s.FailSyncContext(ctx, syncID, errMsg)
	}
	where := "id = ?"
	if requireRunning {
		where += " AND status = 'running'"
	}
	result, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE sync_runs
		SET status = ?,
		    completed_at = %s,
		    error_message = ?,
		    cursor_before = ?,
		    messages_processed = ?,
		    messages_added = ?,
		    messages_updated = ?,
		    errors_count = ?
		WHERE %s
	`, s.dialect.Now(), where), status, errMsg, cp.PageToken, cp.MessagesProcessed,
		cp.MessagesAdded, cp.MessagesUpdated, cp.ErrorsCount, syncID)
	if err == nil && requireRunning {
		var rows int64
		rows, err = result.RowsAffected()
		if err == nil && rows == 0 {
			err = ErrSyncRunSuperseded
		}
	}
	if err == nil && cp.PageToken != "" {
		s.withoutSyncScope().clearSupersededSyncCursors(ctx, syncID, true)
	}
	return s.finalizeSyncExecution(syncID, err)
}

// GetActiveSync returns the most recent running sync for a source, if any.
func (s *Store) GetActiveSync(sourceID int64) (*SyncRun, error) {
	return s.GetActiveSyncContext(context.Background(), sourceID)
}

func (s *Store) GetActiveSyncContext(ctx context.Context, sourceID int64) (*SyncRun, error) {
	run, err := s.getActiveSyncContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if s.readOnly {
		return run, nil
	}
	recovered, err := s.recoverSyncSourceIfUnowned(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("recover active sync for source %d: %w", sourceID, err)
	}
	if !recovered {
		return run, nil
	}
	return s.getActiveSyncContext(ctx, sourceID)
}

// GetActiveSyncReadOnly returns a running sync without recovering abandoned runs.
// Status GETs use this path so they never acquire the sync lock or write.
func (s *Store) GetActiveSyncReadOnly(ctx context.Context, sourceID int64) (*SyncRun, error) {
	return s.getActiveSyncContext(ctx, sourceID)
}

func (s *Store) getActiveSyncContext(ctx context.Context, sourceID int64) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs
		WHERE source_id = ? AND status = 'running'
		ORDER BY started_at DESC, id DESC
		LIMIT 1
	`, sourceID)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("active sync for source %d: %w", sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// GetLatestSync returns the most recent sync run for a source, if any.
func (s *Store) GetLatestSync(sourceID int64) (*SyncRun, error) {
	return s.GetLatestSyncContext(context.Background(), sourceID, 0)
}

// GetLatestSyncContext is the request-aware form of GetLatestSync. A nonzero
// excludeID leaves that run out, so a running sync can find the one before it.
func (s *Store) GetLatestSyncContext(ctx context.Context, sourceID, excludeID int64) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs
		WHERE source_id = ? AND id <> ?
		ORDER BY started_at DESC, id DESC
		LIMIT 1
	`, sourceID, excludeID)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("latest sync for source %d: %w", sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// GetLatestSyncExcludingTypeContext returns the most recent sync run for a
// source whose sync_type is not syncType.
func (s *Store) GetLatestSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs
		WHERE source_id = ? AND sync_type <> ?
		ORDER BY started_at DESC, id DESC
		LIMIT 1
	`, sourceID, syncType)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("latest non-%s sync for source %d: %w", syncType, sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// GetLatestStartedSyncContext is GetLatestSyncContext without not-started
// attempts. Those wrote nothing, so they cannot invalidate an importer's
// incremental state.
func (s *Store) GetLatestStartedSyncContext(ctx context.Context, sourceID, excludeID int64) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs
		WHERE source_id = ? AND id <> ? AND sync_type <> ?
		ORDER BY started_at DESC, id DESC
		LIMIT 1
	`, sourceID, excludeID, SyncTypeNotStarted)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("latest started sync for source %d: %w", sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// GetLatestCheckpointedSync returns the newest running, paused, failed or
// cancelled checkpoint since the source's last completed run. A newer
// uncheckpointed interruption does not hide recoverable state, while completion
// remains authoritative and makes every preceding checkpoint stale.
func (s *Store) GetLatestCheckpointedSync(sourceID int64) (*SyncRun, error) {
	return s.GetLatestCheckpointedSyncContext(context.Background(), sourceID)
}

// GetLatestCheckpointedSyncContext honors cancellation during GetLatestCheckpointedSync.
func (s *Store) GetLatestCheckpointedSyncContext(ctx context.Context, sourceID int64) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs sr
		WHERE sr.source_id = ?
		  AND status IN ('running', 'failed', 'cancelled', 'paused')
		  AND cursor_before IS NOT NULL AND cursor_before != ''
		  AND id > COALESCE((
		    SELECT MAX(completed.id)
		    FROM sync_runs completed
		    WHERE completed.source_id = ? AND completed.status = 'completed'
		  ), 0)
		ORDER BY id DESC
		LIMIT 1
	`, sourceID, sourceID)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("latest checkpointed sync for source %d: %w", sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// GetLatestCheckpointedSyncByType returns the newest recoverable checkpoint
// for one sync type since that type's last completion. Checkpoints created by
// another importer for the same source are never considered resumable state.
func (s *Store) GetLatestCheckpointedSyncByType(ctx context.Context, sourceID int64, syncType string) (*SyncRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs sr
		WHERE sr.source_id = ?
		  AND sr.sync_type = ?
		  AND status IN ('running', 'failed', 'cancelled', 'paused')
		  AND cursor_before IS NOT NULL AND cursor_before != ''
		  AND id > COALESCE((
		    SELECT MAX(completed.id)
		    FROM sync_runs completed
		    WHERE completed.source_id = ?
		      AND completed.sync_type = ?
		      AND completed.status = 'completed'
		  ), 0)
		ORDER BY id DESC
		LIMIT 1
	`, sourceID, syncType, sourceID, syncType)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf(
			"latest checkpointed %s sync for source %d: %w",
			syncType, sourceID, ErrSyncRunNotFound,
		)
	}
	return run, err
}

func (s *Store) UpsertSourceImportItem(ctx context.Context, item SourceImportItem) error {
	err := s.withSyncSourceWriteContext(ctx, item.SourceID, func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`
		INSERT INTO source_import_items (
			source_id, provider, provider_id, name, checksum, size, modified_at,
			imported_at, status, records_imported, error_message, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, %s, %s)
		ON CONFLICT(source_id, provider, provider_id) DO UPDATE SET
			name = excluded.name,
			checksum = excluded.checksum,
			size = excluded.size,
			modified_at = excluded.modified_at,
			imported_at = excluded.imported_at,
			status = excluded.status,
			records_imported = excluded.records_imported,
			error_message = excluded.error_message,
			updated_at = %s
		`, s.dialect.Now(), s.dialect.Now(), s.dialect.Now()),
			item.SourceID, item.Provider, item.ProviderID, item.Name, item.Checksum,
			item.Size, item.ModifiedAt, item.ImportedAt, item.Status,
			item.RecordsImported, item.ErrorMessage)
		return err
	})
	if err != nil {
		return fmt.Errorf("upsert source import item: %w", err)
	}
	return nil
}

func (s *Store) GetSourceImportItem(sourceID int64, provider, providerID string) (*SourceImportItem, error) {
	var item SourceImportItem
	var checksum sql.NullString
	err := s.db.QueryRow(`
		SELECT id, source_id, provider, provider_id, name, checksum, size,
		       modified_at, imported_at, status, records_imported, error_message
		FROM source_import_items
		WHERE source_id = ? AND provider = ? AND provider_id = ?
	`, sourceID, provider, providerID).Scan(
		&item.ID, &item.SourceID, &item.Provider, &item.ProviderID, &item.Name,
		&checksum, &item.Size, &item.ModifiedAt, &item.ImportedAt,
		&item.Status, &item.RecordsImported, &item.ErrorMessage,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("source import item %s/%s for source %d: %w", provider, providerID, sourceID, ErrSourceImportItemNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get source import item: %w", err)
	}
	item.Checksum = checksum.String
	return &item, nil
}

func (s *Store) ListImportedSourceItemChecksums(ctx context.Context, sourceID int64, provider string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT provider_id, checksum
		FROM source_import_items
		WHERE source_id = ? AND provider = ? AND status = 'imported'
	`, sourceID, provider)
	if err != nil {
		return nil, fmt.Errorf("list imported source import items: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var providerID string
		var checksum sql.NullString
		if err := rows.Scan(&providerID, &checksum); err != nil {
			return nil, fmt.Errorf("scan source import item checksum: %w", err)
		}
		out[providerID] = checksum.String
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source import item checksums: %w", err)
	}
	return out, nil
}

// HasAnyActiveSync returns true if any source currently has a running sync.
// Use this as a safety gate before performing destructive file operations that
// could race with concurrent attachment ingestion.
func (s *Store) HasAnyActiveSync(ctx context.Context) (bool, error) {
	var count int
	err := s.db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sync_runs WHERE status = 'running'`,
	).Scan(&count)
	if err != nil {
		return true, err // fail safe
	}
	return count > 0, nil
}

// GetLastSuccessfulSync returns the most recent successful sync for a source.
func (s *Store) GetLastSuccessfulSync(sourceID int64) (*SyncRun, error) {
	return s.GetLastSuccessfulSyncContext(context.Background(), sourceID)
}

// GetLastSuccessfulSyncContext is the request-aware form of GetLastSuccessfulSync.
func (s *Store) GetLastSuccessfulSyncContext(ctx context.Context, sourceID int64) (*SyncRun, error) {
	return s.getLastSuccessfulSyncContext(ctx, sourceID, "", "")
}

// GetLastSuccessfulSyncByType returns the most recent successful sync whose
// sync_type exactly equals syncType, the legacy empty value included; only
// GetLastSuccessfulSync queries without a type filter.
func (s *Store) GetLastSuccessfulSyncByType(ctx context.Context, sourceID int64, syncType string) (*SyncRun, error) {
	return s.getLastSuccessfulSyncContext(ctx, sourceID, "=", syncType)
}

// GetLastSuccessfulSyncExcludingTypeContext returns the most recent successful
// sync whose sync_type is not syncType.
func (s *Store) GetLastSuccessfulSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*SyncRun, error) {
	return s.getLastSuccessfulSyncContext(ctx, sourceID, "<>", syncType)
}

// GetLastErrorFreeSyncExcludingTypeContext finds the last completed run without errors.
func (s *Store) GetLastErrorFreeSyncExcludingTypeContext(ctx context.Context, sourceID int64, syncType string) (*SyncRun, error) {
	query := `SELECT id, source_id, started_at, completed_at, status,
		messages_processed, messages_added, messages_updated, errors_count,
		error_message, cursor_before, cursor_after, request_fingerprint
		FROM sync_runs WHERE source_id = ? AND status = 'completed' AND errors_count = 0 AND sync_type <> ?
		ORDER BY id DESC LIMIT 1`
	run, err := scanSyncRun(s.db.QueryRowContext(ctx, query, sourceID, syncType))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSyncRunNotFound
	}
	return run, err
}

// lastSuccessfulSyncQuery reads the newest completed run for a source.
// idx_sync_runs_completed_order matches its filter and order, so the lookup
// stops at the first row instead of sorting every completed run. typeOp is ""
// for any sync_type, or "=" or "<>" to compare sync_type with a bound type.
func lastSuccessfulSyncQuery(typeOp string) string {
	return `
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after, request_fingerprint
		` + lastSuccessfulSyncSelection(typeOp)
}

// lastSuccessfulSyncSelection shares the completed-run filter and ordering by
// run ID, independent of completion time, with the attachment statistics lookup.
func lastSuccessfulSyncSelection(typeOp string) string {
	whereType := ""
	if typeOp != "" {
		whereType = " AND sync_type " + typeOp + " ?"
	}
	return `
		FROM sync_runs
		WHERE source_id = ? AND status = 'completed'` + whereType + `
		ORDER BY id DESC
		LIMIT 1
	`
}

func (s *Store) getLastSuccessfulSyncContext(ctx context.Context, sourceID int64, typeOp, syncType string) (*SyncRun, error) {
	args := []any{sourceID}
	if typeOp != "" {
		args = append(args, syncType)
	}
	row := s.db.QueryRowContext(ctx, lastSuccessfulSyncQuery(typeOp), args...)

	run, err := scanSyncRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		switch typeOp {
		case "=":
			return nil, fmt.Errorf("last successful %s sync for source %d: %w", syncType, sourceID, ErrSyncRunNotFound)
		case "<>":
			return nil, fmt.Errorf("last successful non-%s sync for source %d: %w", syncType, sourceID, ErrSyncRunNotFound)
		}
		return nil, fmt.Errorf("last successful sync for source %d: %w", sourceID, ErrSyncRunNotFound)
	}
	return run, err
}

// Source represents a Gmail account or other message source.
type Source struct {
	ID                 int64
	SourceType         string // "gmail" or "imap"
	Identifier         string // email address or IMAP identifier URL
	DisplayName        sql.NullString
	GoogleUserID       sql.NullString
	LastSyncAt         sql.NullTime
	SyncCursor         sql.NullString // historyId for Gmail
	SyncConfig         sql.NullString // JSON config for IMAP sources
	OAuthApp           sql.NullString // named OAuth app binding (NULL = default)
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Alias              string
	HistoryOnly        bool
	MergedIntoSourceID int64
	ReanchorRequired   bool
}

// GetOrCreateSource gets or creates a source by type and identifier.
// Concurrent first-inserts converge via INSERT ... ON CONFLICT DO UPDATE
// RETURNING: the no-op SET fires RETURNING on both the insert and
// conflict path so the second caller receives the existing row's
// fields instead of a unique-violation error.
func (s *Store) GetOrCreateSource(sourceType, identifier string) (*Source, error) {
	return s.GetOrCreateSourceContext(context.Background(), sourceType, identifier)
}

// GetOrCreateSourceContext carries cancellation through source creation and
// default collection membership. A retry reuses an already committed source.
func (s *Store) GetOrCreateSourceContext(ctx context.Context, sourceType, identifier string) (*Source, error) {
	// Existing sources need no catalog mutation. Provider writes still check
	// retirement under their execution lock, including a merge after this read.
	source, err := scanSource(s.db.QueryRowContext(ctx, `SELECT `+sourceCatalogColumns+`
 FROM sources WHERE source_type = ? AND identifier = ?`, sourceType, identifier))
	if err == nil {
		if source.MergedIntoSourceID != 0 {
			return nil, fmt.Errorf("source %d: %w", source.ID, ErrSourceRetired)
		}
		return source, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get source: %w", err)
	}
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		var err error
		source, err = s.getOrCreateSourceTx(ctx, tx, sourceType, identifier)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Add to the default "All" collection if it exists.
	//
	// This runs as a separate Exec rather than inside a transaction
	// with the source insert. If this Exec fails, the source row is
	// committed but the All membership is missing — and the next
	// EnsureDefaultCollectionContext call during writer or daemon startup
	// re-adds every source not yet linked. Self-heals
	// on next CLI invocation; until then collection-scoped reads of
	// All would miss this source. Acceptable for a single-user tool;
	// a future refactor can fold this into a withTx.
	if err := s.addToDefaultCollection(ctx, s.db, source.ID); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.Warn("failed to add source to default collection (self-heals on next InitSchema)",
			dbschema.SourceIDColumnName, source.ID,
			"identifier", identifier,
			"error", err,
		)
	}

	return source, nil
}

func (s *Store) getOrCreateSourceTx(ctx context.Context, tx *loggedTx, sourceType, identifier string) (*Source, error) {
	if err := lockSourceMaintenance(ctx, tx); err != nil {
		return nil, err
	}
	var shadowed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM source_settings ss WHERE ss.alias_key = ?
   AND NOT EXISTS (SELECT 1 FROM sources existing WHERE existing.id = ss.source_id AND existing.source_type = ? AND existing.identifier = ?))`, strings.ToLower(identifier), sourceType, identifier).Scan(&shadowed); err != nil {
		return nil, err
	}
	if shadowed {
		return nil, fmt.Errorf("%w: provider identifier conflicts with an archive alias", ErrSourceSettingsInvalid)
	}
	now := s.dialect.Now()
	row := tx.QueryRowContext(ctx, fmt.Sprintf(`INSERT INTO sources (source_type, identifier, created_at, updated_at)
   VALUES (?, ?, %s, %s) ON CONFLICT (source_type, identifier) DO UPDATE SET identifier = sources.identifier
   RETURNING `+sourceCatalogColumns, now, now), sourceType, identifier)
	source, err := scanSource(row)
	if err != nil {
		return nil, fmt.Errorf("upsert source: %w", err)
	}
	if err := requireSourceWritableWith(boundQuerier{ctx: ctx, q: tx}, source.ID); err != nil {
		return nil, err
	}
	return source, nil
}

// UpdateSourceSyncCursor updates the sync cursor (historyId) for a source.
func (s *Store) UpdateSourceSyncCursor(sourceID int64, cursor string) error {
	now := s.dialect.Now()
	_, err := s.db.Exec(fmt.Sprintf(`
		UPDATE sources
		SET sync_cursor = ?, last_sync_at = %s, updated_at = %s
		WHERE id = ?
	`, now, now), cursor, sourceID)
	return err
}

// UpdateSourceSyncState replaces adapter progress without marking a successful
// sync. Unlike a run checkpoint, this retains only the source's current state.
func (s *Store) UpdateSourceSyncState(ctx context.Context, sourceID int64, state string) error {
	return s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`
			UPDATE sources
			SET sync_cursor = ?, updated_at = %s
			WHERE id = ?
		`, s.dialect.Now()), state, sourceID)
		return err
	})
}

// TouchSourceLastSyncAt records that a source-level sync completed even when
// the adapter does not maintain a cursor.
func (s *Store) TouchSourceLastSyncAt(ctx context.Context, sourceID int64) error {
	now := s.dialect.Now()
	return s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`
			UPDATE sources
			SET last_sync_at = %s, updated_at = %s
			WHERE id = ?
		`, now, now), sourceID)
		return err
	})
}

// ListSources returns all sources, optionally filtered by source type.
// Pass an empty string to return all sources.
func (s *Store) ListSources(sourceType string) ([]*Source, error) {
	return s.ListSourcesContext(context.Background(), sourceType)
}

// HasSeveralAccounts reports whether more than one account of a source type
// syncs. They share the settings of that type, so a chat filter meant for one
// can match nothing in another.
func (s *Store) HasSeveralAccounts(ctx context.Context, sourceType string) (bool, error) {
	sources, err := s.ListSourcesContext(ctx, sourceType)
	if err != nil {
		return false, err
	}
	accounts := 0
	for _, source := range sources {
		if !source.HistoryOnly && source.MergedIntoSourceID == 0 {
			accounts++
		}
	}
	return accounts > 1, nil
}

// ListSourcesContext is the request-aware form of ListSources.
func (s *Store) ListSourcesContext(ctx context.Context, sourceType string) ([]*Source, error) {
	scope, scopeArgs := sourceScopeClause(ctx, "id")
	var rows *sqltrace.Rows
	var err error

	if sourceType != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT `+sourceCatalogColumns+`
			FROM sources
			WHERE source_type = ?`+scope+`
			ORDER BY identifier
		`, append([]any{sourceType}, scopeArgs...)...)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT `+sourceCatalogColumns+`
			FROM sources
			WHERE 1=1`+scope+`
			ORDER BY identifier
		`, scopeArgs...)
	}
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var sources []*Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan source: %w", err)
		}
		sources = append(sources, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sources: %w", err)
	}

	return sources, nil
}

// UpdateSourceDisplayName updates the display name for a source.
func (s *Store) UpdateSourceDisplayName(sourceID int64, displayName string) error {
	return s.UpdateSourceDisplayNameContext(context.Background(), sourceID, displayName)
}

// UpdateSourceDisplayNameContext is the request-aware form of
// UpdateSourceDisplayName.
func (s *Store) UpdateSourceDisplayNameContext(
	ctx context.Context,
	sourceID int64,
	displayName string,
) error {
	return s.withSyncSourceMaintenanceWriteContext(ctx, sourceID, func(q querier) error {
		if err := checkSourceDisplayNameSelectorConflict(q, sourceID, displayName); err != nil {
			return err
		}
		_, err := q.Exec(fmt.Sprintf(`
			UPDATE sources
			SET display_name = ?, updated_at = %s
			WHERE id = ?
		`, s.dialect.Now()), displayName, sourceID)
		return err
	})
}

// UpdateSourceSyncConfig updates the JSON sync configuration for an IMAP source.
// The sync_config column is JSONB on PG; the dialect supplies the
// appropriate placeholder cast (?::JSONB on PG, bare ? on SQLite).
//
// A calendar source's config names the mailbox its events belong to, so a
// change to that mailbox re-derives the source's events in the same
// transaction.
func (s *Store) UpdateSourceSyncConfig(ctx context.Context, sourceID int64, configJSON string) error {
	newConfig := sql.NullString{String: configJSON, Valid: true}
	// The source lock orders this write against every derivation of the
	// source's events, so the comparison below sees the config they used.
	return s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		var current sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT sync_config FROM sources WHERE id = ?`, sourceID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read source %d sync config: %w", sourceID, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE sources
			SET sync_config = %s, updated_at = %s
			WHERE id = ?
		`, s.dialect.JSONBindExpr(), s.dialect.Now()), configJSON, sourceID); err != nil {
			return err
		}
		if calendarConfigZone(current) != calendarConfigZone(newConfig) {
			if err := s.refreshSourceCalendarEventsTx(ctx, tx, sourceID); err != nil {
				return err
			}
		}
		if calendarMailbox(current) == calendarMailbox(newConfig) {
			return nil
		}
		return s.refreshCalendarAccountAttributionTx(ctx, tx, sourceID)
	})
}

// UpdateSourceIdentifier updates the identifier column for an existing source.
// Used by add-o365 to fix up the IMAP host when re-authorizing an account
// whose host classification changed (e.g. personal vs org scope correction).
//
// A changed mailbox changes which rows fall back to the source default, so
// those rows return to pending in the same transaction and re-derive after it.
func (s *Store) UpdateSourceIdentifier(ctx context.Context, sourceID int64, identifier string) error {
	var pending []int64
	var renamed bool
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		pending = nil
		renamed = false
		// Config overrides match rooms by identifier, so a rename re-evaluates
		// the source's rooms after commit.
		var oldIdentifier string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(identifier, '') FROM sources WHERE id = ?`, sourceID).Scan(&oldIdentifier); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read source %d identifier: %w", sourceID, err)
		}
		if err := s.updateSourceIdentifierTx(ctx, tx, sourceID, identifier, &pending); err != nil {
			return err
		}
		renamed = oldIdentifier != identifier
		return nil
	})
	if err != nil {
		return err
	}
	s.deriveAccountAttributionAfterCommit(ctx, sourceID, pending)
	if renamed {
		return s.refreshSourceConversationPolicies(ctx, sourceID)
	}
	return nil
}

// MigrateSourceOwnerAddressContext atomically renames a source identifier,
// moves the source's archived owner participant references from oldEmail to
// newAddr across all conversations of that source, and replaces any confirmed
// account identity for oldEmail with newAddr.Email in one transaction.
func (s *Store) MigrateSourceOwnerAddressContext(
	ctx context.Context,
	sourceID int64,
	newIdentifier, oldEmail string,
	newAddr mime.Address,
	signal string,
) error {
	var pending []int64
	var renamed bool
	oldMatch := newIdentifierMatch(oldEmail)
	newMatch := newIdentifierMatch(newAddr.Email)
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		pending = nil
		renamed = false
		var oldIdentifier string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(identifier, '') FROM sources WHERE id = ?`, sourceID).Scan(&oldIdentifier); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read source %d identifier: %w", sourceID, err)
		}
		if err := s.updateSourceIdentifierTx(ctx, tx, sourceID, newIdentifier, &pending); err != nil {
			return err
		}
		renamed = oldIdentifier != newIdentifier

		rows, err := tx.QueryContext(ctx, `SELECT id FROM conversations WHERE source_id = ? ORDER BY id`, sourceID)
		if err != nil {
			return fmt.Errorf("list conversations for source %d: %w", sourceID, err)
		}
		convIDs, err := scanInt64Rows(rows)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("list conversations for source %d: %w", sourceID, err)
		}
		for _, convID := range convIDs {
			if err := s.splitConversationParticipantTx(ctx, tx, convID, oldEmail, newAddr); err != nil {
				return err
			}
		}

		identRows, err := tx.QueryContext(ctx,
			`SELECT address, source_signal, confirmed_at FROM account_identities WHERE source_id = ? AND `+oldMatch.WhereClause("address"),
			sourceID, oldMatch.BindValue(),
		)
		if err != nil {
			return fmt.Errorf("read legacy account identity: %w", err)
		}
		type legacyIdentity struct {
			address, signals string
			confirmed        time.Time
		}
		var legacyIdents []legacyIdentity
		for identRows.Next() {
			var li legacyIdentity
			if err := identRows.Scan(&li.address, &li.signals, &li.confirmed); err != nil {
				_ = identRows.Close()
				return fmt.Errorf("scan legacy account identity: %w", err)
			}
			legacyIdents = append(legacyIdents, li)
		}
		if err := errors.Join(identRows.Err(), identRows.Close()); err != nil {
			return fmt.Errorf("read legacy account identity: %w", err)
		}
		if len(legacyIdents) > 0 {
			signals := []string{signal}
			var earliest time.Time
			removedAddresses := make([]string, 0, len(legacyIdents))
			for _, li := range legacyIdents {
				removedAddresses = append(removedAddresses, li.address)
				for sig := range strings.SplitSeq(li.signals, ",") {
					if sig = strings.TrimSpace(sig); sig != "" {
						signals = append(signals, sig)
					}
				}
				if !li.confirmed.IsZero() && (earliest.IsZero() || li.confirmed.Before(earliest)) {
					earliest = li.confirmed
				}
			}
			if _, err := s.mergeAccountIdentitySignalsTx(ctx, tx, sourceID, newAddr.Email, signals, newMatch); err != nil {
				return err
			}
			if !earliest.IsZero() {
				confirmed := s.dialect.TimestampParam(earliest)
				if _, err := tx.ExecContext(ctx,
					`UPDATE account_identities SET confirmed_at = ? WHERE source_id = ? AND address_key = ? AND confirmed_at > ?`,
					confirmed, sourceID, NormalizeIdentifierForCompare(newAddr.Email), confirmed,
				); err != nil {
					return fmt.Errorf("preserve account identity confirmed_at: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM account_identities WHERE source_id = ? AND `+oldMatch.WhereClause("address"),
				sourceID, oldMatch.BindValue(),
			); err != nil {
				return fmt.Errorf("remove legacy account identity: %w", err)
			}
			if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
				return err
			}
			if err := s.bumpAccountIdentityRevisionContext(ctx, tx); err != nil {
				return err
			}
			changed := make([]string, 0, len(removedAddresses)+1)
			changed = append(changed, newAddr.Email)
			changed = append(changed, removedAddresses...)
			if err := refreshIdentityMessageAttributionContext(ctx, tx, sourceID, changed, ""); err != nil {
				return err
			}
			identPending, err := s.markAccountAttributionPendingForAddressesTx(ctx, tx, sourceID, changed)
			if err != nil {
				return err
			}
			pending = append(pending, identPending...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.deriveAccountAttributionAfterCommit(ctx, sourceID, pending)
	if renamed {
		return s.refreshSourceConversationPolicies(ctx, sourceID)
	}
	return nil
}

// refreshSourceConversationPolicies re-evaluates a source's managed rooms
// after its identifier changes. Config overrides match by identifier, so a
// room may gain or lose an override. The refresh takes the policy fence in its
// own transaction; the periodic check repairs a refresh that never ran.
func (s *Store) refreshSourceConversationPolicies(ctx context.Context, sourceID int64) error {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT c.id FROM conversations c
		JOIN conversation_policy p ON p.conversation_id = c.id
		WHERE c.source_id = ? ORDER BY c.id`), sourceID)
	if err != nil {
		return fmt.Errorf("list managed conversations for renamed source: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("list managed conversations for renamed source: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := s.RefreshConversationPolicy(ctx, ids, time.Now()); err != nil {
		return fmt.Errorf("refresh conversation policy after source rename: %w", err)
	}
	return nil
}

func (s *Store) updateSourceIdentifierTx(ctx context.Context, tx *loggedTx, sourceID int64, identifier string, pending *[]int64) error {
	if reset := s.dialect.MaintenanceTimeoutResetSQL(); reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return fmt.Errorf("disable maintenance statement timeout: %w", err)
		}
	}
	if err := lockSourceMaintenance(ctx, tx); err != nil {
		return err
	}
	if err := requireSourceWritableWith(boundQuerier{ctx: ctx, q: tx}, sourceID); err != nil {
		return err
	}
	var shadowed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM source_settings WHERE alias_key = ? AND source_id <> ?)`, strings.ToLower(identifier), sourceID).Scan(&shadowed); err != nil {
		return fmt.Errorf("check identifier alias conflict: %w", err)
	}
	if shadowed {
		return fmt.Errorf("%w: provider identifier conflicts with an archive alias", ErrSourceSettingsInvalid)
	}
	var sourceType, oldIdentifier string
	err := tx.QueryRowContext(ctx,
		`SELECT source_type, COALESCE(identifier, '') FROM sources WHERE id = ?`, sourceID,
	).Scan(&sourceType, &oldIdentifier)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read source %d identifier: %w", sourceID, err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE sources
		SET identifier = ?, updated_at = %s
		WHERE id = ?
	`, s.dialect.Now()), identifier, sourceID); err != nil {
		return err
	}
	oldSink, newSink := accountSink(sourceType, oldIdentifier), accountSink(sourceType, identifier)
	if oldSink == newSink {
		return nil
	}
	*pending, err = s.markAccountAttributionPendingForAddressesTx(ctx, tx, sourceID, []string{oldSink, newSink})
	if err != nil {
		return err
	}
	return s.bumpAccountIdentityRevisionContext(ctx, tx)
}

// GetSourceByIdentifier returns a source by its identifier (email address).
func (s *Store) GetSourceByIdentifier(ctx context.Context, identifier string) (*Source, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE identifier = ?
	`, identifier)

	source, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("source %q: %w", identifier, ErrSourceNotFound)
	}
	if err != nil {
		return nil, err
	}

	return source, nil
}
