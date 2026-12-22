package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
)

// ErrPurgeUnsupported is returned before mutation when local message purge is
// requested against PostgreSQL.
var ErrPurgeUnsupported = errors.New("msgvault deletion purge is SQLite-only")

// ErrPurgePlanChanged is returned when the messages matching a purge filter
// change between planning and execution.
var ErrPurgePlanChanged = errors.New("purge plan changed after confirmation")

// ErrPurgeFilterInvalid is returned when a PurgeFilter is empty or inconsistent.
var ErrPurgeFilterInvalid = errors.New("invalid purge filter")

// PurgeFilter selects messages to permanently remove from the local archive.
// Callers must supply either Labels (optionally narrowed by SourceID) or
// MessageIDs. Bare SourceID without Labels is rejected so whole-source removal
// goes through account remove.
type PurgeFilter struct {
	SourceID   int64
	Labels     []string
	MessageIDs []int64
}

// PurgeSourceSummary reports how many purgeable messages matched in one source,
// split by local row state.
type PurgeSourceSummary struct {
	SourceID           int64  `json:"source_id"`
	SourceType         string `json:"source_type"`
	Identifier         string `json:"identifier"`
	HistoryOnly        bool   `json:"history_only,omitempty"`
	MergedIntoSourceID int64  `json:"merged_into_source_id,omitempty"`
	ActiveCount        int64  `json:"active_count"`
	SourceDeletedCount int64  `json:"source_deleted_count"`
	DedupHiddenCount   int64  `json:"dedup_hidden_count"`
	EstimatedBytes     int64  `json:"estimated_bytes"`
}

// Total returns the total purgeable messages for this source.
func (s PurgeSourceSummary) Total() int64 {
	return s.ActiveCount + s.SourceDeletedCount + s.DedupHiddenCount
}

// PurgePlan captures the purgeable message counts, per-source breakdown, and
// a SHA-256 digest of the matched message, source, and provider identities.
type PurgePlan struct {
	Labels         []string             `json:"labels,omitempty"`
	Total          int64                `json:"total"`
	EstimatedBytes int64                `json:"estimated_bytes"`
	MissingIDs     int64                `json:"missing_ids,omitempty"`
	Sources        []PurgeSourceSummary `json:"sources"`
	Digest         string               `json:"digest"`
}

// NormalizePurgeFilter validates and canonicalizes a PurgeFilter.
func NormalizePurgeFilter(filter PurgeFilter) (PurgeFilter, error) {
	if filter.SourceID < 0 {
		return PurgeFilter{}, fmt.Errorf("%w: source ID must be positive", ErrPurgeFilterInvalid)
	}
	hasLabels := len(filter.Labels) > 0
	hasIDs := len(filter.MessageIDs) > 0
	if hasIDs && (hasLabels || filter.SourceID > 0) {
		return PurgeFilter{}, fmt.Errorf("%w: message IDs cannot be combined with labels or source ID", ErrPurgeFilterInvalid)
	}
	if !hasLabels && !hasIDs {
		if filter.SourceID > 0 {
			return PurgeFilter{}, fmt.Errorf("%w: source ID requires at least one label selector", ErrPurgeFilterInvalid)
		}
		return PurgeFilter{}, fmt.Errorf("%w: at least one label or message ID is required", ErrPurgeFilterInvalid)
	}
	normalized := PurgeFilter{SourceID: filter.SourceID}
	if hasLabels {
		labels, err := NormalizeGCLabels(filter.Labels)
		if err != nil {
			return PurgeFilter{}, fmt.Errorf("%w: %w", ErrPurgeFilterInvalid, err)
		}
		normalized.Labels = labels
	}
	if hasIDs {
		ids := make([]int64, 0, len(filter.MessageIDs))
		seen := make(map[int64]struct{}, len(filter.MessageIDs))
		for _, id := range filter.MessageIDs {
			if id <= 0 {
				return PurgeFilter{}, fmt.Errorf("%w: message ID %d must be positive", ErrPurgeFilterInvalid, id)
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		slices.Sort(ids)
		normalized.MessageIDs = ids
	}
	return normalized, nil
}

func (s *Store) purgeRawPredicate(filter PurgeFilter) (rawSQL string, args []any, normalized PurgeFilter, err error) {
	normalized, err = NormalizePurgeFilter(filter)
	if err != nil {
		return "", nil, PurgeFilter{}, err
	}
	if len(normalized.MessageIDs) > 0 {
		clause, idArgs, err := s.meetingIDsMembership("messages.id", normalized.MessageIDs)
		if err != nil {
			return "", nil, PurgeFilter{}, err
		}
		return clause, idArgs, normalized, nil
	}
	labelSQL, labelArgs, _, err := gcLabelPredicate(s.dialect, normalized.Labels)
	if err != nil {
		return "", nil, PurgeFilter{}, err
	}
	if normalized.SourceID > 0 {
		combined := make([]any, 0, 1+len(labelArgs))
		combined = append(combined, normalized.SourceID)
		combined = append(combined, labelArgs...)
		return "messages.source_id = ? AND " + labelSQL, combined, normalized, nil
	}
	return labelSQL, labelArgs, normalized, nil
}

// PlanPurgeContext plans a local message purge against the authoritative SQLite
// archive without mutating any data.
func (s *Store) PlanPurgeContext(ctx context.Context, filter PurgeFilter) (PurgePlan, error) {
	if s.IsPostgreSQL() {
		return PurgePlan{}, ErrPurgeUnsupported
	}
	return s.planPurgeWith(ctx, s.db, filter)
}

func (s *Store) planPurgeWith(ctx context.Context, q identityMatchReviewQuerier, filter PurgeFilter) (PurgePlan, error) {
	rawSQL, rawArgs, normalized, err := s.purgeRawPredicate(filter)
	if err != nil {
		return PurgePlan{}, err
	}
	targetSQL := `(` + rawSQL + `) AND NOT (` + managedDraftRetainedMessageSQL + `)`

	plan := PurgePlan{
		Labels:  normalized.Labels,
		Sources: []PurgeSourceSummary{},
	}

	rows, err := q.QueryContext(ctx, `
		SELECT
			messages.id,
			messages.source_id,
			messages.source_message_id,
			sources.source_type,
			sources.identifier,
			COALESCE(ss.history_only, FALSE),
			COALESCE(ss.merged_into_source_id, 0),
			messages.deleted_at IS NOT NULL,
			messages.deleted_from_source_at IS NOT NULL,
			COALESCE(messages.size_estimate, 0)
		FROM messages
		JOIN sources ON sources.id = messages.source_id
		LEFT JOIN source_settings ss ON ss.source_id = sources.id
		WHERE `+targetSQL+`
		ORDER BY messages.id
	`, rawArgs...)
	if err != nil {
		return PurgePlan{}, fmt.Errorf("plan purge targets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	h := sha256.New()
	bySource := make(map[int64]*PurgeSourceSummary)
	for rows.Next() {
		var (
			msgID        int64
			sourceID     int64
			sourceMsgID  sql.NullString
			sourceType   string
			identifier   string
			historyOnly  bool
			mergedIntoID int64
			isDeleted    bool
			isSrcDeleted bool
			sizeEstimate int64
		)
		if err := rows.Scan(
			&msgID,
			&sourceID,
			&sourceMsgID,
			&sourceType,
			&identifier,
			&historyOnly,
			&mergedIntoID,
			&isDeleted,
			&isSrcDeleted,
			&sizeEstimate,
		); err != nil {
			return PurgePlan{}, fmt.Errorf("scan purge target: %w", err)
		}
		_, _ = fmt.Fprintf(
			h,
			"%d\x00%d\x00%d:%s\x00%d:%s\x00%t:%d:%s\n",
			msgID,
			sourceID,
			len(sourceType),
			sourceType,
			len(identifier),
			identifier,
			sourceMsgID.Valid,
			len(sourceMsgID.String),
			sourceMsgID.String,
		)
		entry := bySource[sourceID]
		if entry == nil {
			entry = &PurgeSourceSummary{
				SourceID:           sourceID,
				SourceType:         sourceType,
				Identifier:         identifier,
				HistoryOnly:        historyOnly,
				MergedIntoSourceID: mergedIntoID,
			}
			bySource[sourceID] = entry
		}
		switch {
		case isSrcDeleted:
			entry.SourceDeletedCount++
		case isDeleted:
			entry.DedupHiddenCount++
		default:
			entry.ActiveCount++
		}
		entry.EstimatedBytes += sizeEstimate
		plan.Total++
		plan.EstimatedBytes += sizeEstimate
	}
	if err := rows.Err(); err != nil {
		return PurgePlan{}, fmt.Errorf("iterate purge targets: %w", err)
	}

	plan.Sources = make([]PurgeSourceSummary, 0, len(bySource))
	for _, entry := range bySource {
		plan.Sources = append(plan.Sources, *entry)
	}
	slices.SortFunc(plan.Sources, func(a, b PurgeSourceSummary) int {
		return cmp.Compare(a.SourceID, b.SourceID)
	})
	plan.Digest = hex.EncodeToString(h.Sum(nil))

	if len(normalized.MessageIDs) > 0 && int64(len(normalized.MessageIDs)) > plan.Total {
		plan.MissingIDs = int64(len(normalized.MessageIDs)) - plan.Total
	}
	return plan, nil
}

// ExecutePurgeContext permanently deletes messages matching filter after
// verifying inside the write transaction that the matching count and identity
// digest still match expectedTotal and expectedDigest.
func (s *Store) ExecutePurgeContext(
	ctx context.Context,
	filter PurgeFilter,
	expectedTotal int64,
	expectedDigest string,
) (int64, error) {
	if s.IsPostgreSQL() {
		return 0, ErrPurgeUnsupported
	}
	rawSQL, rawArgs, normalized, err := s.purgeRawPredicate(filter)
	if err != nil {
		return 0, err
	}

	var deleted int64
	var evidence []int64
	err = s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		actual, err := s.planPurgeWith(ctx, tx, normalized)
		if err != nil {
			return err
		}
		if actual.Total != expectedTotal || actual.Digest != expectedDigest {
			return fmt.Errorf(
				"%w: expected %d message(s) (digest %s), found %d (digest %s)",
				ErrPurgePlanChanged,
				expectedTotal,
				expectedDigest,
				actual.Total,
				actual.Digest,
			)
		}
		if actual.Total == 0 {
			return nil
		}
		deleted, err = s.purgeMessagesTx(ctx, tx, rawSQL, rawArgs, actual.Total, &evidence)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.refreshRemovedSourceEvidence(context.WithoutCancel(ctx), evidence)
	return deleted, nil
}

// purgeMessagesTx permanently deletes every message matching rawTargetSQL that
// is not retained by a managed draft. Callers must already hold a SQLite
// maintenance transaction (runMaintenance) and have verified expectedCount
// against the same predicate inside tx.
func (s *Store) purgeMessagesTx(
	ctx context.Context,
	tx *loggedTx,
	rawTargetSQL string,
	targetArgs []any,
	expectedCount int64,
	evidence *[]int64,
) (int64, error) {
	targetSQL := `(` + rawTargetSQL + `) AND NOT (` + managedDraftRetainedMessageSQL + `)`
	q := boundQuerier{ctx: ctx, q: tx}

	convRows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT conversation_id
		FROM messages
		WHERE `+targetSQL+`
		  AND conversation_id IS NOT NULL
		ORDER BY conversation_id
	`, targetArgs...)
	if err != nil {
		return 0, fmt.Errorf("list conversations affected by message purge: %w", err)
	}
	affectedConversationIDs, err := scanInt64Rows(convRows)
	if closeErr := convRows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, fmt.Errorf("scan conversations affected by message purge: %w", err)
	}

	if s.FTS5Available() {
		if _, err := q.Exec(`
			DELETE FROM messages_fts
			WHERE rowid IN (
				SELECT id FROM messages
				WHERE `+targetSQL+`
			)
		`, targetArgs...); err != nil {
			return 0, fmt.Errorf("delete purged FTS rows: %w", err)
		}
	}

	if _, err := q.Exec(`
		UPDATE messages
		SET reply_to_message_id = NULL
		WHERE reply_to_message_id IN (
			SELECT id FROM messages
			WHERE `+targetSQL+`
		)
	`, targetArgs...); err != nil {
		return 0, fmt.Errorf("clear replies to purged messages: %w", err)
	}

	// Retire acquisition work only for the identities this transaction
	// permanently purges. Keep the original diagnostics, and include older
	// fetch/ingest errors so none can reappear as the latest retry outcome.
	// A failed purge rolls this change back with the message deletion.
	// A PST omission clears only on a complete import of its archive.
	if _, err := q.Exec(`
		UPDATE sync_run_items SET status = 'skipped'
		WHERE status = 'error' AND phase IN ('fetch', 'ingest')
		  AND (SELECT sync_type FROM sync_runs WHERE id = sync_run_items.sync_run_id) <> 'import-pst'
		  AND EXISTS (
			SELECT 1 FROM messages
			WHERE messages.source_message_id = sync_run_items.source_message_id
			  AND messages.source_id = (
				SELECT source_id FROM sync_runs WHERE id = sync_run_items.sync_run_id
			  )
			  AND `+targetSQL+`
		  )
	`, targetArgs...); err != nil {
		return 0, fmt.Errorf("clear retries for purged messages: %w", err)
	}

	if err := s.preservePurgedMeetingDecisions(ctx, tx, targetSQL, targetArgs...); err != nil {
		return 0, fmt.Errorf("preserve meeting decisions: %w", err)
	}

	result, err := q.Exec(`
		DELETE FROM messages
		WHERE `+targetSQL, targetArgs...)
	if err != nil {
		return 0, fmt.Errorf("delete purged messages: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count purged messages: %w", err)
	}
	if deleted != expectedCount {
		return 0, fmt.Errorf(
			"purge delete count changed: expected %d, deleted %d",
			expectedCount,
			deleted,
		)
	}
	erased, err := s.eraseAndFindDeletedMessageEvidence(ctx, tx.callerTransaction(), 0)
	if err != nil {
		return 0, err
	}
	if evidence != nil {
		*evidence = erased
	}
	for _, conversationID := range affectedConversationIDs {
		if err := s.recomputeConversationStatsWith(
			q, "id = ?", conversationID,
		); err != nil {
			return 0, fmt.Errorf(
				"refresh conversation %d after message purge: %w",
				conversationID, err,
			)
		}
		if err := s.invalidateEmptiedConversationRouteWith(q, conversationID); err != nil {
			return 0, fmt.Errorf(
				"invalidate route evidence for conversation %d after message purge: %w",
				conversationID, err,
			)
		}
	}
	// Purged messages may have contributed to room activity or reply links.
	// Leave a hint so the next policy refresh reclassifies rooms that lost
	// their last activity signal.
	if err := markConversationPolicyActivitiesDirtyWith(q, affectedConversationIDs); err != nil {
		return 0, fmt.Errorf("mark policy activity after message purge: %w", err)
	}
	if deleted > 0 {
		if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
			return 0, fmt.Errorf("invalidate caches after message purge: %w", err)
		}
	}
	return deleted, nil
}
