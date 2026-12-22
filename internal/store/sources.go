package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// ErrSourceNotFound is returned by GetSourceByID and GetSourceByIdentifier
// when no source row matches. Wrapped via fmt.Errorf("...: %w", ...) so
// callers can use errors.Is to distinguish absence from real DB
// errors.
var ErrSourceNotFound = errors.New("source not found")

// GetSourceByID returns the source with the given ID, or
// ErrSourceNotFound (wrapped) if no row matches.
func (s *Store) GetSourceByID(id int64) (*Source, error) {
	return s.GetSourceByIDContext(context.Background(), id)
}

// GetSourceByIDContext is the request-aware form of GetSourceByID.
func (s *Store) GetSourceByIDContext(ctx context.Context, id int64) (*Source, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE id = ?
	`, id)

	source, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("source %d: %w", id, ErrSourceNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get source by id: %w", err)
	}
	return source, nil
}

// GetSourceByTypeAndIdentifier resolves a source by its portable stable tuple.
func (s *Store) GetSourceByTypeAndIdentifier(ctx context.Context, sourceType, identifier string) (*Source, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE source_type = ? AND identifier = ?
	`, sourceType, identifier)
	source, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("source %s/%s: %w", sourceType, identifier, ErrSourceNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get source by type and identifier: %w", err)
	}
	return source, nil
}

// GetSourcesByIdentifier returns all sources matching an identifier,
// regardless of source_type. Use this when the identifier may be
// shared across source types (e.g., gmail + mbox import).
func (s *Store) GetSourcesByIdentifier(
	identifier string,
) ([]*Source, error) {
	rows, err := s.db.Query(`
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE identifier = ?
		ORDER BY source_type
	`, identifier)
	if err != nil {
		return nil, fmt.Errorf("query sources: %w", err)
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
	return sources, rows.Err()
}

// GetSourcesByIdentifierOrDisplayName returns all sources whose identifier or
// display_name matches the given value. This is the preferred single-query
// lookup when resolving a user-supplied email or identifier string.
func (s *Store) GetSourcesByIdentifierOrDisplayName(query string) ([]*Source, error) {
	return s.GetSourcesByIdentifierOrDisplayNameContext(context.Background(), query)
}

// GetSourcesByIdentifierOrDisplayNameContext is the request-aware form of
// GetSourcesByIdentifierOrDisplayName.
func (s *Store) GetSourcesByIdentifierOrDisplayNameContext(
	ctx context.Context,
	query string,
) ([]*Source, error) {
	authorized, sourceArgs := sourceScopeClause(ctx, "id")
	args := append([]any{query, query, strings.ToLower(query)}, sourceArgs...)
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE (LOWER(identifier) = LOWER(?) OR LOWER(display_name) = LOWER(?)
 OR EXISTS (SELECT 1 FROM source_settings WHERE source_id = sources.id AND alias_key = ?))`+authorized+`
		ORDER BY source_type
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("query sources: %w", err)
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
	return sources, rows.Err()
}

// GetSourcesByDisplayName returns all sources with the given display name.
// Use this as a fallback when looking up IMAP sources by their human-readable
// email address rather than the full imaps:// identifier.
// Note: display_name is not constrained to be unique — callers receive all
// matching rows if more than one source shares the same name.
func (s *Store) GetSourcesByDisplayName(displayName string) ([]*Source, error) {
	rows, err := s.db.Query(`
		SELECT `+sourceCatalogColumns+`
		FROM sources
		WHERE display_name = ?
		ORDER BY source_type
	`, displayName)
	if err != nil {
		return nil, fmt.Errorf("query sources by display name: %w", err)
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
	return sources, rows.Err()
}

// GetSourcesByTypeAndAccount returns every source of the given source_type
// whose sync_config JSON carries the given account_email.
//
// Config-driven sources (calendar, and any future per-account fan-out) decouple
// their per-source identifier — a natural key like a calendarId — from the
// OAuth account/token key, which lives in sync_config.account_email. A single
// account may own many sources (e.g. several calendars), all sharing one token
// file. Filtering happens in Go after a typed list query so it stays
// dialect-portable (no SQLite json_extract vs PG ->> divergence); the set of one
// account's sources is small, so this is not a hot path. A source whose
// sync_config is NULL or unparseable is skipped rather than aborting the scan.
func (s *Store) GetSourcesByTypeAndAccount(sourceType, accountEmail string) ([]*Source, error) {
	return s.GetSourcesByTypeAndAccountContext(context.Background(), sourceType, accountEmail)
}

// GetSourcesByTypeAndAccountContext is the request-aware form of
// GetSourcesByTypeAndAccount.
func (s *Store) GetSourcesByTypeAndAccountContext(
	ctx context.Context,
	sourceType, accountEmail string,
) ([]*Source, error) {
	all, err := s.ListSourcesContext(ctx, sourceType)
	if err != nil {
		return nil, fmt.Errorf("list sources by type %q: %w", sourceType, err)
	}
	accountEmail = strings.TrimSpace(accountEmail)
	var matched []*Source
	for _, src := range all {
		if !src.SyncConfig.Valid {
			continue
		}
		var cfg struct {
			AccountEmail string `json:"account_email"`
		}
		if err := json.Unmarshal([]byte(src.SyncConfig.String), &cfg); err != nil {
			continue
		}
		if accountEmail != "" && strings.EqualFold(strings.TrimSpace(cfg.AccountEmail), accountEmail) {
			matched = append(matched, src)
		}
	}
	return matched, nil
}

// ErrSourceMergeParticipant protects source retirement and merge provenance.
var ErrSourceMergeParticipant = errors.New("source has preserved merge history")

// CheckSourceRemovalAllowedContext provides a read-only removal preflight.
// Removal still checks under its identity lock before changing archive state.
func (s *Store) CheckSourceRemovalAllowedContext(ctx context.Context, sourceID int64) error {
	return s.requireSourceRemovalAllowed(ctx, s.db, sourceID)
}

func (s *Store) requireSourceRemovalAllowed(ctx context.Context, q accountIdentityQuerier, sourceID int64) error {
	var merged bool
	if err := q.QueryRowContext(ctx, s.dialect.Rebind(`SELECT EXISTS (
 SELECT 1 FROM source_merges WHERE from_source_id = ? OR into_source_id = ?
)`), sourceID, sourceID).Scan(&merged); err != nil {
		return fmt.Errorf("check source merge history: %w", err)
	}
	if merged {
		return fmt.Errorf("source %d cannot be removed: %w", sourceID, ErrSourceMergeParticipant)
	}

	// A third account may still have a visible copy. Use the same Message-ID
	// normalization and visibility rules as duplicate discovery.
	canonical := s.dialect.RFC822CanonicalIDExpr
	query := `SELECT DISTINCT h.delete_batch_id FROM messages h
		WHERE h.source_id <> ? AND h.deleted_at IS NOT NULL AND h.delete_batch_id IS NOT NULL
		  AND ` + canonical("h.rfc822_message_id") + ` != ''
		  AND EXISTS (
		    SELECT 1 FROM messages m WHERE m.source_id = ? AND ` + LiveMessagesWhere("m", true) + `
		      AND ` + canonical("m.rfc822_message_id") + ` = ` + canonical("h.rfc822_message_id") + `
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM messages m WHERE m.source_id <> ? AND ` + LiveMessagesWhere("m", true) + `
		      AND ` + canonical("m.rfc822_message_id") + ` = ` + canonical("h.rfc822_message_id") + `
		  )`
	rows, err := q.QueryContext(ctx, s.Rebind(query), sourceID, sourceID, sourceID)
	if err != nil {
		return fmt.Errorf("check hidden duplicates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var batches []string
	for rows.Next() {
		var batch string
		if err := rows.Scan(&batch); err != nil {
			return fmt.Errorf("scan hidden duplicate batch: %w", err)
		}
		batches = append(batches, batch)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check hidden duplicates: %w", err)
	}
	// Free the pinned connection before the content check queries it.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close hidden duplicates: %w", err)
	}
	contentBatches, err := s.hiddenContentBatches(ctx, q, sourceID)
	if err != nil {
		return fmt.Errorf("check hidden duplicates by content: %w", err)
	}
	batches = append(batches, contentBatches...)
	if len(batches) == 0 {
		return nil
	}
	// Name every batch so one undo clears the way for the removal.
	slices.Sort(batches)
	batches = slices.Compact(batches)
	return fmt.Errorf(
		"removing this account would delete the only visible copy of some messages, "+
			"because deduplicate hid the copies in your other accounts\n"+
			"To make those copies visible again, run:\n"+
			"  msgvault deduplicate --undo %s\n"+
			"Then remove this account again",
		strings.Join(batches, " --undo "),
	)
}

// AcquireSourceRemovalLockContext fences source merges while the caller checks
// removal eligibility, cleans up provider credentials, and removes the source.
// It must remain held through RemoveSourceSerialized, which rechecks eligibility
// transactionally. Unlike sync execution acquisition, it leaves running rows
// untouched so forced removal still observes them when deciding file cleanup.
func (s *Store) AcquireSourceRemovalLockContext(ctx context.Context, sourceID int64) (func() error, error) {
	lock, err := s.acquireSyncExecutionLock(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	execution := &SyncExecution{store: s.withoutSyncScope(), sourceID: sourceID, lock: lock}
	if err := s.requireSourceRemovalAllowed(ctx, s.db, sourceID); err != nil {
		return nil, errors.Join(err, execution.Release())
	}
	return execution.Release, nil
}

// RemoveSource deletes a source and all its associated data.
// FTS5 rows are cleaned up explicitly (no FK cascade for virtual tables).
// CASCADE handles conversations, messages, labels, attachments, sync state.
// Orphaned participants are left for a future `gc` command.
//
// Runs under runMaintenance: the cascade DELETE removes millions of rows
// across messages/recipients/labels/bodies/raw on a large archive and the
// FTSDelete rewrites every matching tsvector, so the maintenance hatch
// disables the pool-wide 30s statement_timeout for this tx (finding S1).
// No-op timeout reset on SQLite.
func (s *Store) RemoveSource(sourceID int64) error {
	var evidence []int64
	err := s.runConversationPolicyMaintenance(context.Background(), func(ctx context.Context, tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		// Same order as BeginExclusive: policy, identity row, then sync_runs.
		if err := s.fenceMessageDeleteTx(ctx, tx); err != nil {
			return err
		}
		state, err := s.captureSourceConversationPolicyTx(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if err = s.removeSourceExec(ctx, tx, sourceID, &evidence); err != nil {
			return err
		}
		return s.finishConversationPolicyLifecycleTx(ctx, tx, state)
	})
	if err == nil {
		s.refreshRemovedSourceEvidence(context.Background(), evidence)
	}
	return err
}

// refreshRemovedSourceEvidence runs after the removal commits. Refresh is best
// effort: failures are logged, and a later resolution or people sweep can
// repair stale projections.
func (s *Store) refreshRemovedSourceEvidence(ctx context.Context, evidence []int64) {
	people := make(map[int64][]int64)
	for chunk := range slices.Chunk(evidence, personFactEvidenceEraseChunk) {
		rows, err := s.db.QueryContext(ctx, `SELECT id, person_id FROM person_fact_evidence WHERE id IN (`+placeholders(len(chunk))+`)`, int64sToAny(chunk)...)
		if err != nil {
			slog.Error("list deleted source evidence", "error", err)
			return
		}
		for rows.Next() {
			var id, person int64
			if err := rows.Scan(&id, &person); err != nil {
				_ = rows.Close()
				slog.Error("read deleted source evidence", "error", err)
				return
			}
			people[person] = append(people[person], id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			slog.Error("read deleted source evidence", "error", err)
			return
		}
	}
	for person, ids := range people {
		slices.Sort(ids)
		cursor := fmt.Sprintf("source-removal@%x", sha256.Sum256([]byte(fmt.Sprint(ids))))
		if err := s.refreshPersonFactsForEvidenceContext(ctx, person, ids, cursor); err != nil {
			slog.Error("refresh deleted source evidence", "person_id", person, "error", err)
		}
	}
}

// RemoveSourceSerialized deletes a source while holding an exclusive write
// lock, and reports whether any sync was running at the moment the lock was
// acquired. Callers use hadActiveSync to gate follow-up operations (such as
// attachment file deletion) that must not race with a sync worker.
//
// Running the active-sync check and the cascade in the same transaction
// closes the race where a sync starts between a pre-check and RemoveSource:
// StartSync blocks on our exclusive lock, so either (a) it committed before
// us and we observe the running row, or (b) it has not yet started and will
// fail after we commit because the source is gone. Packed hashes that will
// lose their last attachment reference are collected under the same lock so
// their logical mappings can be deleted atomically with the source cascade.
// A pending or running sync operation blocks removal so its durable status
// remains available to the worker and API client.
func (s *Store) RemoveSourceSerialized(
	ctx context.Context, sourceID int64,
) (hadActiveSync bool, packedMappingsRemoved int64, err error) {
	var evidence []int64
	hadActiveSync, packedMappingsRemoved, err = s.removeSourceSerialized(ctx, sourceID, &evidence)
	if err == nil {
		// The committed deletion needs its refresh even if the request ends.
		s.refreshRemovedSourceEvidence(context.WithoutCancel(ctx), evidence)
	}
	return
}

func (s *Store) removeSourceSerialized(
	ctx context.Context, sourceID int64, evidence *[]int64,
) (hadActiveSync bool, packedMappingsRemoved int64, err error) {
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyExclusive)
		if err != nil {
			return false, 0, err
		}
		defer release()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, 0, fmt.Errorf("acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	var beginErr error
	if pg, ok := s.dialect.(*PostgreSQLDialect); ok {
		beginErr = pg.beginExclusive(ctx, conn, func() error { return s.LockPostgresConversationPolicyTx(ctx, conn, ConversationPolicyExclusive) })
	} else {
		beginErr = s.dialect.BeginExclusive(ctx, conn)
	}
	if beginErr != nil {
		return false, 0, fmt.Errorf("begin exclusive: %w", beginErr)
	}

	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()

	tx := &loggedTx{manualConn: conn, rebind: s.Rebind, attribution: &attributionLockState{exclusive: true}}
	policyState, err := s.captureSourceConversationPolicyTx(ctx, tx, sourceID)
	if err != nil {
		return false, 0, err
	}

	if err := s.requireSourceRemovalAllowed(ctx, tx, sourceID); err != nil {
		return false, 0, err
	}

	var count int
	if err := conn.QueryRowContext(ctx,
		s.dialect.Rebind(`SELECT COUNT(*) FROM sync_runs WHERE status = 'running'`),
	).Scan(&count); err != nil {
		return false, 0, fmt.Errorf("check active syncs: %w", err)
	}
	hadActiveSync = count > 0
	if err := s.rejectConflictingSyncOperation(ctx, conn, sourceID, ""); err != nil {
		if errors.Is(err, ErrSyncAlreadyActive) {
			return true, 0, err
		}
		return hadActiveSync, 0, err
	}

	uniquePackedHashes, err := func() ([]string, error) {
		rows, err := conn.QueryContext(ctx,
			s.dialect.Rebind(packedBlobHashesUniqueToSourceSQL),
			sourceID, sourceID, sourceID,
		)
		if err != nil {
			return nil, fmt.Errorf("list unique packed blobs: %w", err)
		}
		defer rows.Close() //nolint:errcheck // read-only cursor
		var hashes []string
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				return nil, fmt.Errorf("scan unique packed blob: %w", err)
			}
			hashes = append(hashes, hash)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate unique packed blobs: %w", err)
		}
		return hashes, nil
	}()
	if err != nil {
		return hadActiveSync, 0, err
	}

	if s.FTS5Available() {
		if _, err := conn.ExecContext(
			ctx, s.dialect.FTSDeleteSQL(), sourceID,
		); err != nil {
			return hadActiveSync, 0, fmt.Errorf("delete FTS rows: %w", err)
		}
	}
	if err := s.deleteSourceObservationIdentityCandidatesContext(
		ctx, conn, sourceID,
	); err != nil {
		return hadActiveSync, 0, err
	}
	if err := s.deleteSourceRepairMigrationsContext(ctx, conn.ExecContext, sourceID); err != nil {
		return hadActiveSync, 0, err
	}

	ctx = context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: s.db.DB, reader: conn})
	if err := s.preservePurgedMeetingDecisionsWith(ctx, conn, `source_id = ?`, sourceID); err != nil {
		return hadActiveSync, 0, fmt.Errorf("preserve meeting decisions: %w", err)
	}
	res, err := conn.ExecContext(
		ctx, s.dialect.Rebind(`DELETE FROM sources WHERE id = ?`), sourceID,
	)
	if err != nil {
		return hadActiveSync, 0, fmt.Errorf("delete source: %w", err)
	}
	deletedSources, err := res.RowsAffected()
	if err != nil {
		return hadActiveSync, 0, fmt.Errorf("check rows affected: %w", err)
	}
	if deletedSources == 0 {
		return hadActiveSync, 0, fmt.Errorf("source %d: %w", sourceID, ErrSourceNotFound)
	}
	if err := s.invalidateEmailPushBinding(ctx, conn, sourceID); err != nil {
		return hadActiveSync, 0, err
	}
	*evidence, err = s.eraseAndFindDeletedMessageEvidence(ctx, conn, sourceID)
	if err != nil {
		return hadActiveSync, 0, err
	}
	if err := s.deleteUnsupportedObservationIdentityConflictsContext(ctx, conn); err != nil {
		return hadActiveSync, 0, err
	}
	if err := s.recomputeUnsupportedGeneratedIdentityMatchesConnContext(ctx, conn); err != nil {
		return hadActiveSync, 0, err
	}
	// Analytics caches cannot unpublish exported rows incrementally.
	if err := s.bumpDerivedDataRevisionContext(ctx, conn); err != nil {
		return hadActiveSync, 0, err
	}

	const deleteChunkSize = 500
	for start := 0; start < len(uniquePackedHashes); start += deleteChunkSize {
		end := min(start+deleteChunkSize, len(uniquePackedHashes))
		chunk := uniquePackedHashes[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, hash := range chunk {
			args[i] = hash
		}
		res, err := conn.ExecContext(ctx, s.dialect.Rebind(
			`DELETE FROM attachment_pack_index WHERE blob_hash IN (`+placeholders+`)`), args...)
		if err != nil {
			return hadActiveSync, 0, fmt.Errorf("delete unique packed blob mappings: %w", err)
		}
		removed, err := res.RowsAffected()
		if err != nil {
			return hadActiveSync, 0, fmt.Errorf("count deleted packed blob mappings: %w", err)
		}
		packedMappingsRemoved += removed
	}

	if err := s.finishConversationPolicyLifecycleTx(ctx, tx, policyState); err != nil {
		return hadActiveSync, 0, err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return hadActiveSync, 0, fmt.Errorf("commit: %w", err)
	}
	committed = true
	return hadActiveSync, packedMappingsRemoved, nil
}

const packedBlobHashesUniqueToSourceSQL = `
	WITH source_blobs(blob_hash) AS (
	    SELECT LOWER(a.content_hash) FROM attachments a
	    WHERE a.content_hash IS NOT NULL AND a.content_hash != ''
	      AND EXISTS (SELECT 1 FROM messages m
	                  WHERE m.id = a.message_id AND m.source_id = ?)
	    UNION
	    SELECT LOWER(a.thumbnail_hash) FROM attachments a
	    WHERE a.thumbnail_hash IS NOT NULL AND a.thumbnail_hash != ''
	      AND EXISTS (SELECT 1 FROM messages m
	                  WHERE m.id = a.message_id AND m.source_id = ?)
	)
	SELECT sb.blob_hash
	FROM source_blobs sb
	WHERE EXISTS (SELECT 1 FROM attachment_pack_index p
	              WHERE p.blob_hash = sb.blob_hash)
	  AND NOT EXISTS (
	      SELECT 1 FROM attachments a2
	      WHERE (LOWER(a2.content_hash) = sb.blob_hash OR LOWER(a2.thumbnail_hash) = sb.blob_hash)
	        AND EXISTS (SELECT 1 FROM messages m2
	                    WHERE m2.id = a2.message_id AND m2.source_id != ?)
	  )
	ORDER BY sb.blob_hash`

// removeSourceExec performs the identity cleanup, FTS cleanup, and source
// deletion in one maintenance transaction.
func (s *Store) removeSourceExec(
	ctx context.Context, tx *loggedTx, sourceID int64, evidence *[]int64,
) error {
	// Identity candidate writes take this lock before validating and writing
	// their polymorphic endpoints. Taking the same lock before source cleanup
	// prevents a candidate from being inserted after cleanup but before the
	// source cascade removes its observation endpoint.
	if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
		return err
	}
	// A merge holds the same lock through retirement and journal commit.
	// Check eligibility only after any earlier merge has finished.
	if err := s.requireSourceRemovalAllowed(ctx, tx, sourceID); err != nil {
		return err
	}
	if err := s.lockProfileIdentityKeyTxContext(
		ctx, tx, "source-contact-observation", sourceID,
	); err != nil {
		return err
	}
	if s.FTS5Available() {
		if _, err := tx.ExecContext(ctx, s.dialect.FTSDeleteSQL(), sourceID); err != nil {
			return fmt.Errorf("delete FTS rows: %w", err)
		}
	}
	if err := s.deleteSourceObservationIdentityCandidatesContext(
		ctx, tx, sourceID,
	); err != nil {
		return err
	}
	if err := s.deleteSourceRepairMigrationsContext(ctx, tx.ExecContext, sourceID); err != nil {
		return err
	}
	if err := s.preservePurgedMeetingDecisions(ctx, tx, `source_id = ?`, sourceID); err != nil {
		return fmt.Errorf("preserve meeting decisions: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sources WHERE id = ?`, sourceID)
	if err != nil {
		return fmt.Errorf("delete source: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("source %d: %w", sourceID, ErrSourceNotFound)
	}
	if err := s.invalidateEmailPushBinding(ctx, tx, sourceID); err != nil {
		return err
	}
	*evidence, err = s.eraseAndFindDeletedMessageEvidence(ctx, tx.callerTransaction(), sourceID)
	if err != nil {
		return err
	}
	if err := s.deleteUnsupportedObservationIdentityConflictsContext(ctx, tx); err != nil {
		return err
	}
	if err := s.recomputeUnsupportedGeneratedIdentityMatchesTxContext(ctx, tx); err != nil {
		return err
	}
	return s.bumpDerivedDataRevisionContext(ctx, tx)
}

// sourceIdentityQuery returns the common rowsScanner shape used by *loggedTx and
// *sql.Conn. RemoveSourceSerialized owns the latter directly on a pinned
// connection.
type sourceIdentityQuery func(context.Context, string, ...any) (rowsScanner, error)
type sourceIdentityExec func(context.Context, string, ...any) (sql.Result, error)

// Source IDs can be reused after removal. Clear repair completion and progress
// in the removal transaction so a recreated source cannot inherit either.
func (s *Store) deleteSourceRepairMigrationsContext(ctx context.Context, exec sourceIdentityExec, sourceID int64) error {
	_, err := exec(ctx, s.Rebind(`DELETE FROM applied_migrations WHERE EXISTS (
		SELECT 1 FROM (
			SELECT 'rederive:' || source_type || ':' || identifier || ':' AS prefix
			FROM sources WHERE id = ?
		) repair_source
		WHERE SUBSTR(name, 1, LENGTH(prefix)) = prefix
		  AND SUBSTR(name, LENGTH(prefix) + 1) NOT LIKE '%:%'
	)`), sourceID)
	if err != nil {
		return fmt.Errorf("delete source repair progress: %w", err)
	}
	return nil
}

// observationHasNoConflictingProviderBindingSQL keeps a stable provider ID
// from supporting a current match when the same participant has a different
// Full binding for the same source-scoped address.
func observationHasNoConflictingProviderBindingSQL(observationAlias string) string {
	return `NOT EXISTS (
		SELECT 1 FROM participant_contact_observations contradictory
		WHERE contradictory.participant_id = ` + observationAlias + `.participant_id
		  AND contradictory.source_id = ` + observationAlias + `.source_id
		  AND contradictory.address_kind = ` + observationAlias + `.address_kind
		  AND (contradictory.service_id = ` + observationAlias + `.service_id OR
			(contradictory.service_id IS NULL AND ` + observationAlias + `.service_id IS NULL))
		  AND (contradictory.scope_kind = ` + observationAlias + `.scope_kind OR
			(contradictory.scope_kind IS NULL AND ` + observationAlias + `.scope_kind IS NULL))
		  AND (contradictory.scope_value = ` + observationAlias + `.scope_value OR
			(contradictory.scope_value IS NULL AND ` + observationAlias + `.scope_value IS NULL))
		  AND contradictory.normalized_value = ` + observationAlias + `.normalized_value
		  AND (contradictory.source_ref = ` + observationAlias + `.source_ref OR
			(contradictory.source_ref IS NULL AND ` + observationAlias + `.source_ref IS NULL))
		  AND contradictory.provider_user_id IS NOT NULL
		  AND contradictory.provider_user_id != c.normalized_value
		  AND contradictory.active_until IS NULL
		  AND contradictory.superseded_at IS NULL
		  AND ` + FullObservationWhere("contradictory") + `
	)`
}

// currentCandidateObservationPairSQL verifies the conjunctive observation
// behind Beeper's generated participant matches. It deliberately derives the
// pair from current observations instead of persisted source associations, so
// legacy rows, alternate observations, and participant-merge rewrites all use
// the same truth at cleanup time. The correlated candidate alias is `c`.
var currentCandidateObservationPairSQL = `EXISTS (
	SELECT 1
	FROM participant_contact_observations observation_left
	JOIN participant_contact_observations observation_right ON TRUE
	WHERE observation_left.participant_id = c.left_id
	  AND observation_right.participant_id = c.right_id
	  AND observation_left.active_until IS NULL
	  AND observation_left.superseded_at IS NULL
	  AND observation_right.active_until IS NULL
	  AND observation_right.superseded_at IS NULL AND ` + FullObservationWhere("observation_left") + ` AND ` + FullObservationWhere("observation_right") + `
	  AND (
        (c.basis IN ('email','phone')
         AND observation_left.address_kind=c.basis AND observation_right.address_kind=c.basis
         AND observation_left.normalized_value=c.normalized_value AND observation_right.normalized_value=c.normalized_value)
        OR
		(c.basis = 'stable_provider_id'
		 AND observation_left.provider_user_id = c.normalized_value
		 AND observation_right.provider_user_id = c.normalized_value
		 AND ` + observationHasNoConflictingProviderBindingSQL("observation_left") + `
		 AND ` + observationHasNoConflictingProviderBindingSQL("observation_right") + `)
		OR
		(c.basis = 'service_scope_username'
		 AND c.observation_conflict_origin IS NULL
		 AND observation_left.address_kind = 'username'
		 AND observation_right.address_kind = 'username'
		 AND observation_left.service_id = c.service_id
		 AND observation_right.service_id = c.service_id
		 AND observation_left.normalized_value = c.normalized_value
		 AND observation_right.normalized_value = c.normalized_value
		 AND NOT (
			((observation_left.scope_kind IS NULL AND observation_right.scope_kind IS NULL) OR
			 (observation_left.scope_kind IS NOT NULL AND observation_right.scope_kind IS NOT NULL AND
			  observation_left.scope_kind = observation_right.scope_kind))
			AND
			((observation_left.scope_value IS NULL AND observation_right.scope_value IS NULL) OR
			 (observation_left.scope_value IS NOT NULL AND observation_right.scope_value IS NOT NULL AND
			  observation_left.scope_value = observation_right.scope_value))
		 ))
	  )
)`

func (s *Store) recomputeUnsupportedGeneratedIdentityMatchesTxContext(
	ctx context.Context, tx *loggedTx,
) error {
	return s.recomputeUnsupportedGeneratedIdentityMatchesContext(
		ctx,
		func(ctx context.Context, query string, args ...any) (rowsScanner, error) {
			return tx.QueryContext(ctx, query, args...)
		},
		func(ctx context.Context, query string, args ...any) (sql.Result, error) {
			return tx.ExecContext(ctx, query, args...)
		},
		true, 0,
	)
}

func (s *Store) recomputeUnsupportedCurrentObservationIdentityMatchesTxContext(
	ctx context.Context, tx *loggedTx, participantID int64,
) error {
	return s.recomputeUnsupportedGeneratedIdentityMatchesContext(
		ctx,
		func(ctx context.Context, query string, args ...any) (rowsScanner, error) {
			return tx.QueryContext(ctx, query, args...)
		},
		func(ctx context.Context, query string, args ...any) (sql.Result, error) {
			return tx.ExecContext(ctx, query, args...)
		},
		false, participantID,
	)
}

func (s *Store) recomputeUnsupportedGeneratedIdentityMatchesConnContext(
	ctx context.Context, conn *sql.Conn,
) error {
	return s.recomputeUnsupportedGeneratedIdentityMatchesContext(
		ctx,
		func(ctx context.Context, query string, args ...any) (rowsScanner, error) {
			//nolint:rowserrcheck // Ownership transfers to the shared iterator, which checks Err after iteration.
			return conn.QueryContext(ctx, s.dialect.Rebind(query), args...)
		},
		func(ctx context.Context, query string, args ...any) (sql.Result, error) {
			return conn.ExecContext(ctx, s.dialect.Rebind(query), args...)
		},
		true, 0,
	)
}

// recomputeUnsupportedGeneratedIdentityMatches removes generated identity
// suggestions and evidence whose source or current-observation support
// disappeared. A system decision is withdrawn with its owned direct edge
// before the candidate is removed; an explicit user decision remains durable
// even when all of its archive support is gone. Generated Beeper matches
// verify both current endpoint observations because a flat source union cannot
// express that conjunction. Email/phone suggestions from independent producers
// (such as historical Contacts review) need no observation pair; only chat-backed
// email/phone suggestions enter pair cleanup. Source removal still withdraws
// generated suggestions when their last source support disappears.
func (s *Store) recomputeUnsupportedGeneratedIdentityMatchesContext(
	ctx context.Context, query sourceIdentityQuery, exec sourceIdentityExec,
	removeRowsWithoutSourceSupport bool, participantID int64,
) error {
	var evidenceScope, candidateScope string
	var scopeArgs []any
	if participantID != 0 {
		touching := `SELECT id FROM identity_match_candidates WHERE left_kind = 'participant' AND left_id = ?
			UNION ALL SELECT id FROM identity_match_candidates WHERE right_kind = 'participant' AND right_id = ?`
		evidenceScope = ` AND identity_match_evidence.candidate_id IN (` + touching + `)`
		candidateScope = ` AND c.id IN (` + touching + `)`
		scopeArgs = []any{participantID, participantID}
	}
	if err := pruneIndependentMatchCorroboration(ctx, exec, candidateScope, scopeArgs); err != nil {
		return err
	}
	var evidenceSourceUnsupportedSQL, candidateSourceUnsupportedSQL string
	if removeRowsWithoutSourceSupport {
		evidenceSourceUnsupportedSQL = `NOT EXISTS (
				SELECT 1 FROM identity_match_evidence_sources es
				WHERE es.evidence_id = identity_match_evidence.id
			) OR `
		candidateSourceUnsupportedSQL = `NOT EXISTS (
				SELECT 1 FROM identity_match_candidate_sources cs
				WHERE cs.candidate_id = c.id
			) OR `
	} else {
		// Observation mutations must not turn into a global legacy cleanup.
		// Limit reconciliation to generated rows that carry archive support;
		// source removal separately handles rows that lose that support.
		evidenceSourceUnsupportedSQL = `EXISTS (
				SELECT 1 FROM identity_match_evidence_sources es
				WHERE es.evidence_id = identity_match_evidence.id
			) AND `
		candidateSourceUnsupportedSQL = `EXISTS (
				SELECT 1 FROM identity_match_candidate_sources cs
				WHERE cs.candidate_id = c.id
			) AND `
	}
	// Generated evidence is stale when its observation pair disappears. Source
	// removal also drops evidence without any remaining source support. Preserve
	// an explicit candidate decision, not its stale archive explanation rows.
	if _, err := exec(ctx, `DELETE FROM identity_match_evidence
		WHERE source IN ('archive_observation', 'extraction', 'enrichment')`+evidenceScope+`
		  AND (
			`+evidenceSourceUnsupportedSQL+`EXISTS (
				SELECT 1 FROM identity_match_candidates c
				WHERE c.id = identity_match_evidence.candidate_id
				  AND c.left_kind = 'participant' AND c.right_kind = 'participant'
				  AND (
                    (identity_match_evidence.evidence_kind = 'conversation_membership'
                     AND EXISTS (SELECT 1 FROM identity_match_evidence_sources es JOIN sources src ON src.id=es.source_id WHERE es.evidence_id=identity_match_evidence.id AND src.source_type IN ('beeper','slack','slackdump','discord','teams'))
                     AND NOT EXISTS (SELECT 1 FROM conversations evidence_room
                      WHERE identity_match_evidence.evidence_ref='conversation:' || CAST(evidence_room.id AS TEXT)
                      AND `+FullConversationWhere("evidence_room")+`))
                    OR
					(identity_match_evidence.evidence_kind = 'stable_provider_id'
					 AND c.basis = 'stable_provider_id'
					 AND NOT EXISTS (
						SELECT 1
						FROM participant_contact_observations observation_left
						JOIN participant_contact_observations observation_right ON TRUE
						WHERE observation_left.participant_id = c.left_id
						  AND observation_right.participant_id = c.right_id
						  AND observation_left.active_until IS NULL
						  AND observation_left.superseded_at IS NULL
						  AND observation_right.active_until IS NULL
						  AND observation_right.superseded_at IS NULL AND `+FullObservationWhere("observation_left")+` AND `+FullObservationWhere("observation_right")+`
						  AND observation_left.provider_user_id = c.normalized_value
						  AND observation_right.provider_user_id = c.normalized_value
						  AND `+observationHasNoConflictingProviderBindingSQL("observation_left")+`
						  AND `+observationHasNoConflictingProviderBindingSQL("observation_right")+`
						  AND identity_match_evidence.detail = c.normalized_value
					 ))
					OR
					(identity_match_evidence.evidence_kind = 'service_scope_username'
					 AND c.basis = 'service_scope_username'
					 AND NOT EXISTS (
						SELECT 1
						FROM participant_contact_observations observation_left
						JOIN participant_contact_observations observation_right ON TRUE
						JOIN communication_services service ON service.id = c.service_id
						WHERE observation_left.participant_id = c.left_id
						  AND observation_right.participant_id = c.right_id
						  AND observation_left.active_until IS NULL
						  AND observation_left.superseded_at IS NULL
						  AND observation_right.active_until IS NULL
						  AND observation_right.superseded_at IS NULL AND `+FullObservationWhere("observation_left")+` AND `+FullObservationWhere("observation_right")+`
						  AND observation_left.address_kind = 'username'
						  AND observation_right.address_kind = 'username'
						  AND observation_left.service_id = c.service_id
						  AND observation_right.service_id = c.service_id
						  AND observation_left.normalized_value = c.normalized_value
						  AND observation_right.normalized_value = c.normalized_value
						  AND NOT (
							((observation_left.scope_kind IS NULL AND observation_right.scope_kind IS NULL) OR
							 (observation_left.scope_kind IS NOT NULL AND observation_right.scope_kind IS NOT NULL AND
							  observation_left.scope_kind = observation_right.scope_kind))
							AND
							((observation_left.scope_value IS NULL AND observation_right.scope_value IS NULL) OR
							 (observation_left.scope_value IS NOT NULL AND observation_right.scope_value IS NOT NULL AND
							  observation_left.scope_value = observation_right.scope_value))
						  )
						  AND identity_match_evidence.detail IN (
							service.slug || '/' || c.normalized_value || ' across ' ||
								COALESCE(observation_left.scope_value, '') || ' and ' ||
								COALESCE(observation_right.scope_value, ''),
							service.slug || '/' || c.normalized_value || ' across ' ||
								COALESCE(observation_right.scope_value, '') || ' and ' ||
								COALESCE(observation_left.scope_value, '')
						  )
					 ))
					OR
					(identity_match_evidence.evidence_kind IN ('phone', 'email')
                     AND NOT `+independentEmailEvidenceSupportSQL()+`
					 AND (COALESCE(identity_match_evidence.evidence_ref,'') LIKE '`+observationPairRefPrefix+`%' OR c.basis IN ('stable_provider_id', 'service_scope_username') OR EXISTS (SELECT 1 FROM identity_match_evidence_sources es JOIN sources src ON src.id=es.source_id WHERE es.evidence_id=identity_match_evidence.id AND src.source_type IN ('beeper','slack','slackdump','discord','teams')))
					 AND NOT EXISTS (
						SELECT 1
						FROM participant_contact_observations observation_left
						JOIN participant_contact_observations observation_right ON TRUE
						WHERE observation_left.participant_id = c.left_id
						  AND observation_right.participant_id = c.right_id
						  AND observation_left.active_until IS NULL
						  AND observation_left.superseded_at IS NULL
						  AND observation_right.active_until IS NULL
						  AND observation_right.superseded_at IS NULL AND `+FullObservationWhere("observation_left")+` AND `+FullObservationWhere("observation_right")+`
						  AND observation_left.address_kind = identity_match_evidence.evidence_kind
						  AND observation_right.address_kind = identity_match_evidence.evidence_kind
						  AND observation_left.normalized_value = identity_match_evidence.detail
						  AND observation_right.normalized_value = identity_match_evidence.detail
					 ))
				  )
			)
		  )`, scopeArgs...); err != nil {
		return fmt.Errorf("delete unsupported identity match evidence: %w", err)
	}
	if err := retractUnsupportedGeneratedNameEvidenceContext(ctx, query, exec, candidateScope, scopeArgs); err != nil {
		return err
	}

	rows, err := query(ctx, `SELECT c.id, c.left_kind, c.left_id,
		c.right_kind, c.right_id
		FROM identity_match_candidates c
		WHERE c.source IN ('archive_observation', 'extraction', 'enrichment')`+candidateScope+`
		  AND (c.decided_by IS NULL OR c.decided_by <> ?)
		  AND c.observation_conflict_origin IS NULL
		  AND (
			`+candidateSourceUnsupportedSQL+`(
				c.left_kind = 'participant' AND c.right_kind = 'participant'
				AND (c.basis IN ('stable_provider_id', 'service_scope_username')
                     OR (c.basis IN ('email', 'phone') AND NOT `+independentContactMatchSupportSQL("")+` AND (COALESCE(c.source_ref,'') LIKE '`+observationPairRefPrefix+`%' OR EXISTS (
                         SELECT 1 FROM identity_match_candidate_sources cs
                         JOIN sources src ON src.id = cs.source_id
                         WHERE cs.candidate_id = c.id
                           AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
                     ))))
				AND NOT `+currentCandidateObservationPairSQL+`
			)
		  )
		ORDER BY c.id`, append(scopeArgs, string(ProvenanceUser))...)
	if err != nil {
		return fmt.Errorf("list unsupported identity matches: %w", err)
	}
	type unsupportedCandidate struct {
		id                  int64
		leftKind, rightKind IdentityMatchEndpointKind
		leftID, rightID     int64
	}
	unsupported := make([]unsupportedCandidate, 0)
	for rows.Next() {
		var candidate unsupportedCandidate
		if err := rows.Scan(
			&candidate.id, &candidate.leftKind, &candidate.leftID,
			&candidate.rightKind, &candidate.rightID,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan unsupported identity match: %w", err)
		}
		unsupported = append(unsupported, candidate)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate unsupported identity matches: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close unsupported identity matches: %w", err)
	}
	unsupportedIDs := make(map[int64]struct{}, len(unsupported))
	for _, candidate := range unsupported {
		unsupportedIDs[candidate.id] = struct{}{}
	}
	var originalEdges []linkEdge
	if participantID != 0 {
		originalEdges, err = s.loadComponentEdgesContext(ctx, query, participantID, participantID)
	} else {
		var originalRows rowsScanner
		originalRows, err = query(ctx, `SELECT participant_a, participant_b FROM participant_links`)
		if err == nil {
			originalEdges, err = scanLinkEdges(originalRows)
		}
	}
	if err != nil {
		return fmt.Errorf("list participant links before source cleanup: %w", err)
	}
	var acceptedScope string
	var acceptedScopeArgs []any
	var linkScope string
	if participantID != 0 {
		// Use the component before withdrawing edges so accepted matches can
		// reconnect participants on either side of a resulting split.
		members := map[int64]struct{}{participantID: {}}
		for _, edge := range originalEdges {
			members[edge.a] = struct{}{}
			members[edge.b] = struct{}{}
		}
		ids := make([]int64, 0, len(members))
		for id := range members {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		linkScope, acceptedScopeArgs = clusterEdgeFilter(ids)
		marks := placeholders(len(ids))
		acceptedScope = ` AND id IN (
			SELECT id FROM identity_match_candidates WHERE left_kind = 'participant' AND left_id IN (` + marks + `)
			UNION SELECT id FROM identity_match_candidates WHERE right_kind = 'participant' AND right_id IN (` + marks + `)
		)`
	}

	type replacementOwner struct {
		candidateID int64
		manual      bool
	}
	replacements := make(map[linkEdge]replacementOwner)
	rows, err = query(ctx, `SELECT id, left_id, right_id, decided_by
		FROM identity_match_candidates
		WHERE left_kind = ? AND right_kind = ? AND state = ?`+acceptedScope+`
		ORDER BY id`, append([]any{IdentityMatchParticipant, IdentityMatchParticipant,
		IdentityMatchStateAccepted}, acceptedScopeArgs...)...)
	if err != nil {
		return fmt.Errorf("list supported accepted identity matches: %w", err)
	}
	for rows.Next() {
		var id, leftID, rightID int64
		var decidedBy sql.NullString
		if err := rows.Scan(&id, &leftID, &rightID, &decidedBy); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan supported accepted identity match: %w", err)
		}
		if _, unsupported := unsupportedIDs[id]; unsupported {
			continue
		}
		lo, hi := normalizeEdge(leftID, rightID)
		pair := linkEdge{a: lo, b: hi}
		current, exists := replacements[pair]
		if decidedBy.String == string(ProvenanceUser) {
			replacements[pair] = replacementOwner{manual: true}
		} else if !exists || (!current.manual && id < current.candidateID) {
			replacements[pair] = replacementOwner{candidateID: id}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate supported accepted identity matches: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close supported accepted identity matches: %w", err)
	}

	identityChanged := false
	for _, candidate := range unsupported {
		if candidate.leftKind == IdentityMatchParticipant &&
			candidate.rightKind == IdentityMatchParticipant {
			lo, hi := normalizeEdge(candidate.leftID, candidate.rightID)
			pair := linkEdge{a: lo, b: hi}
			var result sql.Result
			if replacement, supported := replacements[pair]; supported && replacement.manual {
				result, err = exec(ctx, `UPDATE participant_links
					SET identity_match_candidate_id = NULL
					WHERE participant_a = ? AND participant_b = ?
					  AND identity_match_candidate_id = ?`, lo, hi, candidate.id)
			} else if supported {
				result, err = exec(ctx, `UPDATE participant_links
					SET identity_match_candidate_id = ?
					WHERE participant_a = ? AND participant_b = ?
					  AND identity_match_candidate_id = ?`,
					replacement.candidateID, lo, hi, candidate.id)
			} else {
				result, err = exec(ctx, `DELETE FROM participant_links
					WHERE participant_a = ? AND participant_b = ?
					  AND identity_match_candidate_id = ?`, lo, hi, candidate.id)
			}
			if err != nil {
				return fmt.Errorf("withdraw unsupported identity match link %d: %w", candidate.id, err)
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("count withdrawn identity match link %d: %w", candidate.id, err)
			}
			identityChanged = identityChanged || changed > 0
		}
		if _, err := exec(ctx,
			`DELETE FROM identity_match_candidates WHERE id = ?`, candidate.id,
		); err != nil {
			return fmt.Errorf("delete unsupported identity match %d: %w", candidate.id, err)
		}
	}
	currentQuery := `SELECT participant_a, participant_b FROM participant_links`
	if participantID != 0 {
		currentQuery += ` WHERE ` + linkScope
	}
	currentRows, err := query(ctx, currentQuery, acceptedScopeArgs...)
	if err != nil {
		return fmt.Errorf("list participant links after source cleanup: %w", err)
	}
	currentEdges, err := scanLinkEdges(currentRows)
	if err != nil {
		return fmt.Errorf("scan participant links after source cleanup: %w", err)
	}
	reapplied, err := reapplyAcceptedIdentityMatchesAfterSourceCleanupContext(
		ctx, query, exec, originalEdges, currentEdges, acceptedScope, acceptedScopeArgs,
	)
	if err != nil {
		return err
	}
	identityChanged = identityChanged || reapplied
	if !identityChanged {
		return nil
	}
	if _, err := exec(ctx, s.dialect.InsertOrIgnore(
		`INSERT OR IGNORE INTO archive_metadata (key, value) VALUES (?, '0')`,
	), identityRevisionKey); err != nil {
		return fmt.Errorf("seed identity revision after source cleanup: %w", err)
	}
	if _, err := exec(ctx, `UPDATE archive_metadata
		SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)
		WHERE key = ?`, identityRevisionKey); err != nil {
		return fmt.Errorf("bump identity revision after source cleanup: %w", err)
	}
	return nil
}

// Keep the exact raw-name authority and the matcher's Unicode EqualFold rule.
// Source associations alone cannot attest to a name, and a later supported raw
// name must not launder an older generated explanation. Both operations use the
// caller's transaction or pinned connection, including one-connection pools.
// candidateScope, when set, limits the check to candidates (alias c) touching
// one participant whose names changed.
func retractUnsupportedGeneratedNameEvidenceContext(
	ctx context.Context, query sourceIdentityQuery, exec sourceIdentityExec,
	candidateScope string, scopeArgs []any,
) error {
	rows, err := query(ctx, `SELECT e.id, COALESCE(e.detail,''),
        COALESCE(name_left.display_name,''), COALESCE(name_right.display_name,''),
        (`+FullParticipantNameWhere("c.left_id", "name_left.display_name")+` AND `+FullParticipantNameWhere("c.right_id", "name_right.display_name")+`)
        FROM identity_match_evidence e
        JOIN identity_match_candidates c ON c.id=e.candidate_id
        LEFT JOIN participants name_left ON name_left.id=c.left_id
        LEFT JOIN participants name_right ON name_right.id=c.right_id
        WHERE e.source IN ('archive_observation','extraction','enrichment')
        AND e.evidence_kind='display_name'
        AND c.left_kind='participant' AND c.right_kind='participant'
        AND EXISTS (SELECT 1 FROM identity_match_evidence_sources es
          JOIN sources src ON src.id=es.source_id WHERE es.evidence_id=e.id
          AND src.source_type IN ('beeper','slack','slackdump','discord','teams'))`+candidateScope, scopeArgs...)
	if err != nil {
		return fmt.Errorf("list generated name evidence: %w", err)
	}
	var unsupported []int64
	for rows.Next() {
		var id int64
		var detail, leftName, rightName string
		var eligible bool
		if err := rows.Scan(&id, &detail, &leftName, &rightName, &eligible); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan generated name evidence: %w", err)
		}
		if !eligible || leftName == "" || !strings.EqualFold(leftName, rightName) || !strings.EqualFold(leftName, detail) {
			unsupported = append(unsupported, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate generated name evidence: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close generated name evidence: %w", err)
	}
	// Below both SQLite's and PostgreSQL's parameter limits. Close the read
	// before any delete so the caller can own a single database connection.
	const deleteChunkSize = 500
	for start := 0; start < len(unsupported); start += deleteChunkSize {
		chunk := unsupported[start:min(start+deleteChunkSize, len(unsupported))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := exec(ctx, `DELETE FROM identity_match_evidence WHERE id IN (`+sqlPlaceholders(len(args))+`)`, args...); err != nil {
			return fmt.Errorf("delete unsupported generated name evidence: %w", err)
		}
	}
	return nil
}

// reapplyAcceptedIdentityMatchesAfterSourceCleanupContext restores accepted
// assertions that were previously redundant through an owned edge removed by
// cleanup. Only pairs connected before cleanup are eligible, so this does not
// act as a general recovery pass or create a new durable-person union.
func reapplyAcceptedIdentityMatchesAfterSourceCleanupContext(
	ctx context.Context,
	query sourceIdentityQuery,
	exec sourceIdentityExec,
	originalEdges, currentEdges []linkEdge,
	acceptedScope string, acceptedScopeArgs []any,
) (bool, error) {
	rows, err := query(ctx, `SELECT id, left_id, right_id
		FROM identity_match_candidates
		WHERE state = ? AND left_kind = ? AND right_kind = ?`+acceptedScope+`
		ORDER BY id`, append([]any{IdentityMatchStateAccepted,
		IdentityMatchParticipant, IdentityMatchParticipant}, acceptedScopeArgs...)...)
	if err != nil {
		return false, fmt.Errorf("list accepted identity matches after source cleanup: %w", err)
	}
	type acceptedPair struct{ id, left, right int64 }
	accepted := make([]acceptedPair, 0)
	for rows.Next() {
		var candidate acceptedPair
		if err := rows.Scan(&candidate.id, &candidate.left, &candidate.right); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan accepted identity match after source cleanup: %w", err)
		}
		accepted = append(accepted, candidate)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate accepted identity matches after source cleanup: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close accepted identity matches after source cleanup: %w", err)
	}

	changed := false
	for _, candidate := range accepted {
		if _, wasConnected := componentOf(candidate.left, originalEdges)[candidate.right]; !wasConnected {
			continue
		}
		if _, connected := componentOf(candidate.left, currentEdges)[candidate.right]; connected {
			continue
		}
		lo, hi := normalizeEdge(candidate.left, candidate.right)
		if _, err := exec(ctx, `INSERT INTO participant_links
			(participant_a, participant_b, identity_match_candidate_id)
			VALUES (?, ?, ?)`, lo, hi, candidate.id); err != nil {
			return false, fmt.Errorf("reapply accepted identity match %d after source cleanup: %w",
				candidate.id, err)
		}
		currentEdges = append(currentEdges, linkEdge{a: lo, b: hi})
		changed = true
	}
	return changed, nil
}

// deleteSourceObservationIdentityCandidatesContext removes generated
// participant conflicts and candidates with observation endpoints before the
// source cascade removes those observations. Evidence for deleted candidates
// follows its candidate foreign-key cascade. After the source deletion, the
// shared cleanup demotes promoted participant candidates whose support is gone.
func (s *Store) deleteSourceObservationIdentityCandidatesContext(
	ctx context.Context, execer contextQuerier, sourceID int64,
) error {
	// Automatically generated conflicts use participant endpoints so they can
	// be reviewed as person-link candidates. Recompute their backing contact
	// observations while the source rows still exist: remove a conflict only
	// when the deleted source participates in it and no genuinely conflicting
	// current observation pair remains outside that source.
	if _, err := execer.ExecContext(ctx, s.dialect.Rebind(`
		WITH stale_conflicts AS (
			SELECT c.id
			FROM identity_match_candidates c
			WHERE c.left_kind = 'participant'
			  AND c.right_kind = 'participant'
			  AND c.state = 'conflict'
			  AND c.observation_conflict_origin = 'generated'
			  AND c.normalized_value IS NOT NULL
			  AND c.basis IN ('email', 'phone', 'service_scope_username')
			  AND EXISTS (
				SELECT 1 FROM participant_contact_observations removed
				WHERE removed.source_id = ?
				  AND removed.participant_id IN (c.left_id, c.right_id)
				  AND `+identityCandidateObservationMatchSQL("removed")+`
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM participant_contact_observations kept_left
				WHERE kept_left.participant_id = c.left_id
				  AND (kept_left.source_id IS NULL OR kept_left.source_id != ?)
				  AND `+identityCandidateObservationMatchSQL("kept_left")+`
				  AND EXISTS (
					SELECT 1 FROM participant_contact_observations kept_right
					WHERE kept_right.participant_id = c.right_id
					  AND (kept_right.source_id IS NULL OR kept_right.source_id != ?)
					  AND `+identityCandidateObservationMatchSQL("kept_right")+`
					  AND `+identityCandidateObservationPairSQL(
		"kept_left", "kept_right",
	)+`
				  )
			  )
		)
		DELETE FROM identity_match_candidates
		WHERE id IN (SELECT id FROM stale_conflicts)`),
		sourceID, sourceID, sourceID); err != nil {
		return fmt.Errorf("delete stale source observation conflicts: %w", err)
	}
	if _, err := execer.ExecContext(ctx, s.dialect.Rebind(`
		DELETE FROM identity_match_candidates
		WHERE (left_kind = 'observation' AND left_id IN (
			SELECT id FROM participant_contact_observations WHERE source_id = ?
		)) OR (right_kind = 'observation' AND right_id IN (
			SELECT id FROM participant_contact_observations WHERE source_id = ?
		))`), sourceID, sourceID); err != nil {
		return fmt.Errorf("delete source observation identity candidates: %w", err)
	}
	return nil
}

func identityCandidateObservationMatchSQL(observationAlias string) string {
	return `(c.basis = 'email' AND ` + observationAlias + `.address_kind = 'email'
		OR c.basis = 'phone' AND ` + observationAlias + `.address_kind = 'phone'
		OR c.basis = 'service_scope_username' AND ` + observationAlias + `.address_kind NOT IN ('email', 'phone'))
		AND (` + observationAlias + `.service_id = c.service_id OR
			(` + observationAlias + `.service_id IS NULL AND c.service_id IS NULL))
		AND (` + observationAlias + `.scope_kind = c.scope_kind OR
			(` + observationAlias + `.scope_kind IS NULL AND c.scope_kind IS NULL))
		AND (` + observationAlias + `.scope_value = c.scope_value OR
			(` + observationAlias + `.scope_value IS NULL AND c.scope_value IS NULL))
		AND ` + observationAlias + `.normalized_value = c.normalized_value
		AND ` + observationAlias + `.active_until IS NULL
		AND ` + observationAlias + `.superseded_at IS NULL AND ` + FullObservationWhere(observationAlias)
}
