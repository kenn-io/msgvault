package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxInlineSelfParticipantIDs = 200

type conversationPolicyActivityResult struct {
	latest       time.Time
	nextEligible time.Time
}

func mergeActivityResult(base, delta conversationPolicyActivityResult) conversationPolicyActivityResult {
	out := base
	if delta.latest.After(out.latest) {
		out.latest = delta.latest
	}
	if !delta.nextEligible.IsZero() && (out.nextEligible.IsZero() || delta.nextEligible.Before(out.nextEligible)) {
		out.nextEligible = delta.nextEligible
	}
	return out
}

// ConversationLastActivityContext attributes activity from envelope/provider
// metadata, including cold history. The signal's time, not its parent's time,
// must be no later than now. Bodies and display names are never inputs.
func (s *Store) ConversationLastActivityContext(ctx context.Context, id int64, now time.Time) (time.Time, error) {
	return s.conversationLastActivityWith(ctx, s.db, id, now)
}

type conversationPolicyActivityRoom struct {
	id               int64
	sourceID         int64
	sourceType       string
	identifier       string
	providerID       string
	conversationType string
	metadata         string
	failure          string
	messageIDs       []int64 // non-empty selects incremental PK-scoped evaluation
}

type conversationPolicySourceSelf struct {
	identities   []conversationPolicySelfIdentity
	hasConfirmed bool
	selfIDs      []int64
}

func (s *Store) conversationLastActivityWith(ctx context.Context, q accountIdentityQuerier, id int64, now time.Time) (time.Time, error) {
	if now.IsZero() {
		return time.Time{}, errors.New("policy time must be set")
	}
	var room conversationPolicyActivityRoom
	room.id = id
	err := q.QueryRowContext(ctx, `SELECT c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(srf.failure,'')
 FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id WHERE c.id=?`, id).Scan(&room.sourceID, &room.sourceType, &room.identifier, &room.providerID, &room.conversationType, &room.metadata, &room.failure)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	sourceSelf, err := resolveConversationPolicySourceSelfWith(ctx, q, room.sourceID, room.sourceType, room.identifier)
	if err != nil {
		return time.Time{}, err
	}
	selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
	results, err := s.conversationsLastActivityWith(ctx, q, room.sourceID, []int64{id}, nil, sourceSelf.hasConfirmed, selfIDs, now)
	if err != nil {
		return time.Time{}, fmt.Errorf("attribute conversation %d activity: %w", id, err)
	}
	return results[id].latest, nil
}

// roomSelfParticipantIDs combines source-level self participants with any
// room-scoped Beeper self proof. Provider-captured self proof has exact
// account/chat/network bindings. Roster completeness describes size; it does
// not withdraw an independently attributed self participant when the provider
// cannot count all members.
func roomSelfParticipantIDs(room conversationPolicyActivityRoom, sourceSelfIDs []int64, now time.Time) []int64 {
	if room.sourceType != sourceTypeBeeper || room.failure != "" {
		return sourceSelfIDs
	}
	var m routeMetadata
	if json.Unmarshal([]byte(room.metadata), &m) != nil || m.Route == nil {
		return sourceSelfIDs
	}
	e := m.Route
	route := MessagingRoute{AccountID: room.identifier, ProviderChatID: room.providerID, ConversationType: room.conversationType}
	checkRouteBindings(&route, e)
	// These room/roster failures preserve already attributed self IDs.
	// Account, chat, network and unknown proof failures never do.
	selfProofIntact := e.Failure == "" || e.Failure == "membership_fetch_failed" || e.Failure == "source_messages_deleted"
	selfProofBounded := len(e.SelfParticipantIDs) <= maxRouteEvidenceIDs &&
		(e.SelfParticipantIDsComplete || !e.Truncated || len(e.SelfParticipantIDs) < maxRouteEvidenceIDs)
	if len(route.Reasons) != 0 || !selfProofIntact || !selfProofBounded || e.Merged || e.ObservedAt.IsZero() || e.ObservedAt.After(now.Add(time.Minute)) ||
		ValidatePersonMessagingRouteQuery(PersonMessagingRouteQuery{PersonUID: "activity", Network: e.Network}) != nil || e.Network == "" {
		return sourceSelfIDs
	}
	var extra []int64
	for _, self := range e.SelfParticipantIDs {
		if self > 0 {
			extra = append(extra, self)
		}
	}
	if len(extra) == 0 {
		return sourceSelfIDs
	}
	combined := make([]int64, 0, len(sourceSelfIDs)+len(extra))
	combined = append(combined, sourceSelfIDs...)
	combined = append(combined, extra...)
	slices.Sort(combined)
	return slices.Compact(combined)
}

func (s *Store) conversationsLastActivityWith(
	ctx context.Context,
	q accountIdentityQuerier,
	sourceID int64,
	conversationIDs []int64,
	messageIDs []int64,
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
) (map[int64]conversationPolicyActivityResult, error) {
	results := make(map[int64]conversationPolicyActivityResult)
	if len(conversationIDs) == 0 {
		return results, nil
	}
	fixedArgs := 8
	if len(selfIDs) > maxInlineSelfParticipantIDs {
		fixedArgs += len(selfIDs)
	} else {
		fixedArgs += 2 * len(selfIDs)
	}
	// Keep bound parameters safely within SQLite and PostgreSQL limits.
	budget := max(1, 800-fixedArgs)
	if len(messageIDs) == 0 {
		chunkSize := min(conversationPolicyRoomBatchSize, budget)
		for start := 0; start < len(conversationIDs); start += chunkSize {
			chunk := conversationIDs[start:min(start+chunkSize, len(conversationIDs))]
			if err := s.conversationsLastActivityChunkWith(ctx, q, sourceID, chunk, nil, hasConfirmed, selfIDs, now, results); err != nil {
				return nil, err
			}
		}
		return results, nil
	}
	// Incremental mode binds both conversationIDs and messageIDs.
	msgBudget := max(1, budget-len(conversationIDs))
	if len(conversationIDs) > budget/2 {
		// Fall back to chunking rooms individually if many rooms are present.
		roomChunkSize := max(1, budget/2)
		msgBudget = max(1, budget-roomChunkSize)
		for rStart := 0; rStart < len(conversationIDs); rStart += roomChunkSize {
			rChunk := conversationIDs[rStart:min(rStart+roomChunkSize, len(conversationIDs))]
			for mStart := 0; mStart < len(messageIDs); mStart += msgBudget {
				mChunk := messageIDs[mStart:min(mStart+msgBudget, len(messageIDs))]
				if err := s.conversationsLastActivityChunkWith(ctx, q, sourceID, rChunk, mChunk, hasConfirmed, selfIDs, now, results); err != nil {
					return nil, err
				}
			}
		}
		return results, nil
	}
	for mStart := 0; mStart < len(messageIDs); mStart += msgBudget {
		mChunk := messageIDs[mStart:min(mStart+msgBudget, len(messageIDs))]
		if err := s.conversationsLastActivityChunkWith(ctx, q, sourceID, conversationIDs, mChunk, hasConfirmed, selfIDs, now, results); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Store) conversationsLastActivityChunkWith(
	ctx context.Context,
	q accountIdentityQuerier,
	sourceID int64,
	conversationIDs []int64,
	messageIDs []int64,
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
	results map[int64]conversationPolicyActivityResult,
) error {
	hasSelf := len(selfIDs) > 0
	inlineSelf := hasSelf && len(selfIDs) <= maxInlineSelfParticipantIDs
	roomPred := `m.source_id=? AND m.conversation_id IN (` + sqlPlaceholders(len(conversationIDs)) + `)`
	if len(conversationIDs) == 1 {
		roomPred = `m.conversation_id=? AND m.source_id=?`
	}
	appendRoomArgs := func(args []any) []any {
		if len(conversationIDs) == 1 {
			return append(args, conversationIDs[0], sourceID)
		}
		args = append(args, sourceID)
		for _, id := range conversationIDs {
			args = append(args, id)
		}
		return args
	}
	selfPred := func(col string) string {
		if !inlineSelf {
			return col + ` IN (SELECT id FROM self_participants)`
		}
		if len(selfIDs) == 1 {
			return col + `=?`
		}
		return col + ` IN (` + sqlPlaceholders(len(selfIDs)) + `)`
	}
	appendSelfArgs := func(args []any) []any {
		if !inlineSelf {
			return args
		}
		for _, id := range selfIDs {
			args = append(args, id)
		}
		return args
	}

	// SQLite lacks row-count statistics on materialized CTEs and can otherwise
	// choose message_recipients(participant_id) as the outer loop, scanning
	// every owner row across unrelated rooms. CROSS JOIN fixes the loop order
	// to drive from room_messages on SQLite while leaving PostgreSQL's planner
	// free to pick hash vs nested-loop joins.
	recipientJoin := "JOIN"
	if !s.IsPostgreSQL() {
		recipientJoin = "CROSS JOIN"
	}

	var args []any
	var query strings.Builder
	if len(messageIDs) > 0 {
		// Incremental mode: fetch only the newly written message IDs by primary
		// key plus their direct same-source parents so replies to old own
		// messages resolve without scanning historical room rows.
		msgPred := `m.id=?`
		if len(messageIDs) > 1 {
			msgPred = `m.id IN (` + sqlPlaceholders(len(messageIDs)) + `)`
		}
		query.WriteString("WITH target_messages AS MATERIALIZED (SELECT m.id,m.conversation_id,m.sender_id,m.reply_to_message_id,COALESCE(m.source_is_from_me,FALSE) AS is_from_me,COALESCE(m.sent_at,m.received_at,m.internal_date) AS signal_time FROM messages m WHERE ")
		query.WriteString(msgPred)
		query.WriteString(" AND ")
		query.WriteString(roomPred)
		query.WriteString(")")
		for _, id := range messageIDs {
			args = append(args, id)
		}
		args = appendRoomArgs(args)
		query.WriteString(", room_messages AS MATERIALIZED (SELECT id,conversation_id,sender_id,reply_to_message_id,is_from_me,signal_time,TRUE AS emit_signal FROM target_messages UNION ALL SELECT p.id,p.conversation_id,p.sender_id,p.reply_to_message_id,COALESCE(p.source_is_from_me,FALSE) AS is_from_me,COALESCE(p.sent_at,p.received_at,p.internal_date) AS signal_time,FALSE AS emit_signal FROM (SELECT DISTINCT tm.reply_to_message_id AS id FROM target_messages tm WHERE tm.reply_to_message_id IS NOT NULL) rp ")
		query.WriteString(recipientJoin)
		query.WriteString(" messages p ON p.id=rp.id WHERE p.source_id=? AND NOT EXISTS (SELECT 1 FROM target_messages tm2 WHERE tm2.id=p.id))")
		args = append(args, sourceID)
	} else {
		// Materialize the target conversations' messages once so downstream
		// message_recipients joins never probe messages_pkey for the archive
		// owner's messages in unrelated conversations. Inline small selfID sets so
		// PostgreSQL can use MCV statistics instead of estimating uniform
		// participant selectivity through a VALUES CTE.
		query.WriteString("WITH room_messages AS MATERIALIZED (SELECT m.id,m.conversation_id,m.sender_id,m.reply_to_message_id,COALESCE(m.source_is_from_me,FALSE) AS is_from_me,COALESCE(m.sent_at,m.received_at,m.internal_date) AS signal_time,TRUE AS emit_signal FROM messages m WHERE ")
		query.WriteString(roomPred)
		query.WriteString(")")
		args = appendRoomArgs(args)
	}

	if hasSelf && !inlineSelf {
		values := make([]string, len(selfIDs))
		for i, id := range selfIDs {
			values[i] = "(CAST(? AS BIGINT))"
			args = append(args, id)
		}
		query.WriteString(", self_participants(id) AS (VALUES ")
		query.WriteString(strings.Join(values, ","))
		query.WriteString(")")
	}
	if hasConfirmed {
		// Resolve confirmed account-identity senders once per batch instead of
		// repeating correlated participant lookups for every message row.
		query.WriteString(", owner_senders(id) AS (SELECT p.id FROM account_identities ai JOIN participants p ON ")
		query.WriteString(ownerEmailMatch("p.email_address", "ai.address"))
		query.WriteString(" WHERE ai.source_id=? UNION SELECT pi.participant_id FROM account_identities ai JOIN participant_identifiers pi ON ")
		query.WriteString(ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail))
		query.WriteString(" WHERE ai.source_id=?)")
		args = append(args, sourceID, sourceID)
	}
	if hasSelf {
		// Join message_recipients once for both from-attribution and mentions
		// against the materialized room rows; skip from rows already attributed
		// by source_is_from_me.
		query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,rm.emit_signal,mr.recipient_type FROM room_messages rm ")
		query.WriteString(recipientJoin)
		query.WriteString(" message_recipients mr ON mr.message_id=rm.id WHERE ")
		query.WriteString(selfPred("mr.participant_id"))
		query.WriteString(" AND mr.recipient_type IN ('from','mention') AND (mr.recipient_type='mention' OR NOT rm.is_from_me))")
		args = appendSelfArgs(args)
	}

	if hasConfirmed || hasSelf {
		// Deduplicate fallback ownership candidates before checking for a
		// usable from-envelope so each candidate probes message_recipients once.
		query.WriteString(", own_fallback_candidates AS (")
		needUnion := false
		if hasConfirmed {
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time,rm.emit_signal FROM room_messages rm WHERE NOT rm.is_from_me AND rm.sender_id IN (SELECT id FROM owner_senders)")
			needUnion = true
		}
		if hasSelf {
			if needUnion {
				query.WriteString(" UNION ")
			}
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time,rm.emit_signal FROM room_messages rm WHERE NOT rm.is_from_me AND ")
			query.WriteString(selfPred("rm.sender_id"))
			args = appendSelfArgs(args)
			query.WriteString(" UNION SELECT sm.id,sm.conversation_id,sm.signal_time,sm.emit_signal FROM self_mr sm WHERE sm.recipient_type='from'")
		}
		query.WriteString(")")
	}

	// Materialize own messages once so replies join against them in memory
	// instead of re-evaluating ownership subqueries per parent.
	query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time,rm.emit_signal FROM room_messages rm WHERE rm.is_from_me")
	if hasConfirmed {
		query.WriteString(" UNION SELECT rm.id,rm.conversation_id,rm.signal_time,rm.emit_signal FROM room_messages rm ")
		query.WriteString(recipientJoin)
		query.WriteString(" message_recipients mr ON mr.message_id=rm.id AND mr.recipient_type='from' JOIN account_identities ai ON ai.source_id=? AND ")
		query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
		query.WriteString(" WHERE NOT rm.is_from_me")
		args = append(args, sourceID)
	}
	if hasConfirmed || hasSelf {
		query.WriteString(" UNION SELECT c.id,c.conversation_id,c.signal_time,c.emit_signal FROM own_fallback_candidates c WHERE NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=c.id AND ")
		query.WriteString(usableFromEnvelope)
		query.WriteString(")")
	}
	query.WriteString("), signals AS (SELECT conversation_id,signal_time FROM own_messages WHERE emit_signal UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.emit_signal")
	if hasSelf {
		query.WriteString(" UNION ALL SELECT sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='mention' AND sm.emit_signal")
	}
	query.WriteString(") ")

	if s.IsPostgreSQL() {
		query.WriteString("SELECT conversation_id,MAX(signal_time) FILTER (WHERE signal_time<=?),MIN(signal_time) FILTER (WHERE signal_time>?) FROM signals WHERE signal_time IS NOT NULL GROUP BY conversation_id")
		rows, err := q.QueryContext(ctx, query.String(), append(args, now, now)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var convID int64
			var latest, nextEligible nullableTimestamp
			if err = rows.Scan(&convID, &latest, &nextEligible); err != nil {
				return err
			}
			var delta conversationPolicyActivityResult
			if latest.Valid {
				delta.latest = latest.Time.UTC()
			}
			if nextEligible.Valid {
				delta.nextEligible = nextEligible.Time.UTC()
			}
			results[convID] = mergeActivityResult(results[convID], delta)
		}
		return rows.Err()
	}

	// SQLite stores offset-bearing text. Parse only qualifying metadata and
	// compare exact instants, avoiding lexical order and date-function rounding.
	query.WriteString("SELECT conversation_id,signal_time FROM signals WHERE signal_time IS NOT NULL")
	rows, err := q.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var convID int64
		var activity nullableTimestamp
		if err = rows.Scan(&convID, &activity); err != nil {
			return err
		}
		if !activity.Valid {
			continue
		}
		ts := activity.Time.UTC()
		var delta conversationPolicyActivityResult
		if !ts.After(now) {
			delta.latest = ts
		} else {
			delta.nextEligible = ts
		}
		results[convID] = mergeActivityResult(results[convID], delta)
	}
	return rows.Err()
}

func (s *Store) loadConversationPolicyDirtyHintsWith(
	ctx context.Context, q accountIdentityQuerier, ids []int64,
) (map[int64]conversationPolicyDirtyHint, error) {
	hints := make(map[int64]conversationPolicyDirtyHint)
	scanRow := func(rows *loggedRows) error {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid activity dirty key: %w", err)
		}
		hints[id] = parseConversationPolicyDirtyHint(value)
		return nil
	}
	if ids == nil {
		rows, err := q.QueryContext(ctx, `SELECT key, value FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scanRow(rows); err != nil {
				return nil, err
			}
		}
		return hints, rows.Err()
	}
	if len(ids) == 0 {
		return hints, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityDirtyPrefix + strconv.FormatInt(id, 10)
	}
	if err := queryInChunksContext(ctx, q, keys, nil, `SELECT key, value FROM archive_metadata WHERE key IN (%s)`, scanRow); err != nil {
		return nil, err
	}
	return hints, nil
}

func (s *Store) loadConversationPolicyActivityNextWith(
	ctx context.Context, q accountIdentityQuerier, ids []int64,
) (map[int64]time.Time, error) {
	nextMap := make(map[int64]time.Time)
	scanRow := func(rows *loggedRows) error {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityNextPrefix), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid activity next key: %w", err)
		}
		ts, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return fmt.Errorf("parse activity next timestamp for room %d: %w", id, err)
		}
		nextMap[id] = ts.UTC()
		return nil
	}
	if ids == nil {
		rows, err := q.QueryContext(ctx, `SELECT key, value FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_next:%'`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scanRow(rows); err != nil {
				return nil, err
			}
		}
		return nextMap, rows.Err()
	}
	if len(ids) == 0 {
		return nextMap, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityNextPrefix + strconv.FormatInt(id, 10)
	}
	if err := queryInChunksContext(ctx, q, keys, nil, `SELECT key, value FROM archive_metadata WHERE key IN (%s)`, scanRow); err != nil {
		return nil, err
	}
	return nextMap, nil
}

func (s *Store) loadConversationPolicyActivityDeferredWith(
	ctx context.Context, q accountIdentityQuerier, ids []int64,
) (map[int64]bool, error) {
	deferred := make(map[int64]bool)
	scanRow := func(rows *loggedRows) error {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDeferredPrefix), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid activity deferred key: %w", err)
		}
		deferred[id] = true
		return nil
	}
	if ids == nil {
		rows, err := q.QueryContext(ctx, `SELECT key FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_deferred:%'`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scanRow(rows); err != nil {
				return nil, err
			}
		}
		return deferred, rows.Err()
	}
	if len(ids) == 0 {
		return deferred, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityDeferredPrefix + strconv.FormatInt(id, 10)
	}
	if err := queryInChunksContext(ctx, q, keys, nil, `SELECT key FROM archive_metadata WHERE key IN (%s)`, scanRow); err != nil {
		return nil, err
	}
	return deferred, nil
}

// claimConversationPolicyDirtyTokensTx conditionally deletes only dirty keys
// whose stored token still matches expected[id]. A concurrent writer that
// rotated the token survives untouched and is excluded from the returned map.
func (s *Store) claimConversationPolicyDirtyTokensTx(
	ctx context.Context, tx *loggedTx, expected map[int64]string,
) (map[int64]bool, error) {
	claimed := make(map[int64]bool, len(expected))
	if len(expected) == 0 {
		return claimed, nil
	}
	ids := make([]int64, 0, len(expected))
	for id := range expected {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	// Batch conditional deletes in chunks of 200 pairs (400 bind params).
	const chunkSize = 200
	for start := 0; start < len(ids); start += chunkSize {
		chunk := ids[start:min(start+chunkSize, len(ids))]
		var query strings.Builder
		query.WriteString(`DELETE FROM archive_metadata WHERE `)
		args := make([]any, 0, len(chunk)*2)
		for i, id := range chunk {
			if i > 0 {
				query.WriteString(` OR `)
			}
			query.WriteString(`(key=? AND value=?)`)
			args = append(args, conversationPolicyActivityDirtyPrefix+strconv.FormatInt(id, 10), expected[id])
		}
		query.WriteString(` RETURNING key`)
		rows, err := tx.QueryContext(ctx, query.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			if err = rows.Scan(&key); err != nil {
				break
			}
			id, parseErr := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
			if parseErr != nil {
				err = fmt.Errorf("invalid claimed dirty key: %w", parseErr)
				break
			}
			claimed[id] = true
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return claimed, nil
}

// claimConversationPolicyActivityDirtyTx unconditionally drains pending dirty
// keys inside an exclusive transaction (used by single-tx callers).
func (s *Store) claimConversationPolicyActivityDirtyTx(
	ctx context.Context, tx *loggedTx, ids []int64,
) (map[int64]conversationPolicyDirtyHint, error) {
	claimed := make(map[int64]conversationPolicyDirtyHint)
	scanRow := func(rows *loggedRows) error {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid activity dirty key: %w", err)
		}
		claimed[id] = parseConversationPolicyDirtyHint(value)
		return nil
	}
	if ids == nil {
		rows, err := tx.QueryContext(ctx, `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' RETURNING key, value`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err = scanRow(rows); err != nil {
				return nil, err
			}
		}
		return claimed, rows.Err()
	}
	if len(ids) == 0 {
		return claimed, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityDirtyPrefix + strconv.FormatInt(id, 10)
	}
	if err := queryInChunksContext(ctx, tx, keys, nil, `DELETE FROM archive_metadata WHERE key IN (%s) RETURNING key, value`, scanRow); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *Store) setConversationPolicyActivityNextTx(ctx context.Context, tx *loggedTx, roomID int64, next time.Time) error {
	key := conversationPolicyActivityNextPrefix + strconv.FormatInt(roomID, 10)
	if next.IsZero() {
		_, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, key)
		return err
	}
	return s.setConversationPolicyMetadataTx(ctx, tx, key, next.UTC().Format(time.RFC3339Nano))
}

func (s *Store) setConversationPolicyActivityDeferredTx(ctx context.Context, tx *loggedTx, roomID int64, deferred bool) error {
	key := conversationPolicyActivityDeferredPrefix + strconv.FormatInt(roomID, 10)
	if !deferred {
		_, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, key)
		return err
	}
	return s.setConversationPolicyMetadataTx(ctx, tx, key, "1")
}

func (s *Store) computeConversationActivitiesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	rooms []conversationPolicyActivityRoom,
	now time.Time,
) (map[int64]conversationPolicyActivityResult, error) {
	results := make(map[int64]conversationPolicyActivityResult, len(rooms))
	if len(rooms) == 0 {
		return results, nil
	}

	sourceSelfCache := make(map[int64]conversationPolicySourceSelf)
	type activityGroup struct {
		sourceID     int64
		hasConfirmed bool
		selfIDs      []int64
		incremental  bool
		rooms        []conversationPolicyActivityRoom
	}
	groupIndex := make(map[string]int)
	var groups []activityGroup
	for _, room := range rooms {
		sourceSelf, ok := sourceSelfCache[room.sourceID]
		if !ok {
			var err error
			sourceSelf, err = resolveConversationPolicySourceSelfWith(ctx, q, room.sourceID, room.sourceType, room.identifier)
			if err != nil {
				return nil, err
			}
			sourceSelfCache[room.sourceID] = sourceSelf
		}
		selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
		incremental := len(room.messageIDs) > 0
		key := activityGroupKey(room.sourceID, sourceSelf.hasConfirmed, incremental, selfIDs)
		idx, exists := groupIndex[key]
		if !exists {
			idx = len(groups)
			groupIndex[key] = idx
			groups = append(groups, activityGroup{
				sourceID:     room.sourceID,
				hasConfirmed: sourceSelf.hasConfirmed,
				selfIDs:      selfIDs,
				incremental:  incremental,
			})
		}
		groups[idx].rooms = append(groups[idx].rooms, room)
	}

	for _, group := range groups {
		roomIDs := make([]int64, len(group.rooms))
		var messageIDs []int64
		for i, room := range group.rooms {
			roomIDs[i] = room.id
			if group.incremental {
				messageIDs = append(messageIDs, room.messageIDs...)
			}
		}
		if len(messageIDs) > 0 {
			slices.Sort(messageIDs)
			messageIDs = slices.Compact(messageIDs)
		}
		groupResults, err := s.conversationsLastActivityWith(ctx, q, group.sourceID, roomIDs, messageIDs, group.hasConfirmed, group.selfIDs, now)
		if err != nil {
			return nil, fmt.Errorf("attribute source %d conversation activity: %w", group.sourceID, err)
		}
		maps.Copy(results, groupResults)
	}
	return results, nil
}

func activityGroupKey(sourceID int64, hasConfirmed, incremental bool, selfIDs []int64) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(sourceID, 10))
	if hasConfirmed {
		b.WriteString(":1:")
	} else {
		b.WriteString(":0:")
	}
	if incremental {
		b.WriteString("i:")
	} else {
		b.WriteString("f:")
	}
	for i, id := range selfIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String()
}

func conversationActivityUnchanged(existing nullableTimestamp, next time.Time) bool {
	if !existing.Valid {
		return next.IsZero()
	}
	return !next.IsZero() && existing.Time.UTC().Equal(next.UTC())
}

func parseConversationPolicyActivityExpiryCheckpoint(raw string) (time.Time, error) {
	checkpoint, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse conversation activity expiry checkpoint: %w", err)
	}
	return checkpoint.UTC(), nil
}

type conversationPolicySelfIdentity struct {
	SourceID       int64
	Address        string
	ParticipantIDs []int64
}

// conversationPolicySelfIdentitiesWith resolves existing self authority on the
// caller's transaction. Slack's persisted workspace/account owner is the same
// authority used for source_is_from_me; it needs no rich profile admission.
func conversationPolicySelfIdentitiesWith(ctx context.Context, q accountIdentityQuerier, sourceID int64) ([]conversationPolicySelfIdentity, error) {
	var sourceType, owner string
	if err := q.QueryRowContext(ctx, `SELECT source_type,identifier FROM sources WHERE id=?`, sourceID).Scan(&sourceType, &owner); err != nil {
		return nil, err
	}
	resolved, err := resolveConversationPolicySourceSelfWith(ctx, q, sourceID, sourceType, owner)
	if err != nil {
		return nil, err
	}
	return resolved.identities, nil
}

func resolveConversationPolicySourceSelfWith(
	ctx context.Context,
	q accountIdentityQuerier,
	sourceID int64,
	sourceType, owner string,
) (conversationPolicySourceSelf, error) {
	confirmed, err := listAccountIdentitiesWith(ctx, q, sourceID)
	if err != nil {
		return conversationPolicySourceSelf{}, err
	}
	out := conversationPolicySourceSelf{
		hasConfirmed: len(confirmed) > 0,
	}
	for _, identity := range confirmed {
		resolved, err := resolveAccountIdentityWith(ctx, q, sourceID, identity.Address)
		if err != nil {
			return conversationPolicySourceSelf{}, err
		}
		out.identities = append(out.identities, conversationPolicySelfIdentity{SourceID: sourceID, Address: NormalizeIdentifierForCompare(resolved.Identifier), ParticipantIDs: resolved.ParticipantIDs})
		out.selfIDs = append(out.selfIDs, resolved.ParticipantIDs...)
	}
	if sourceType == "slack" || sourceType == "slackdump" {
		workspace, account, valid := strings.Cut(owner, ":")
		if valid && workspace != "" && account != "" && !strings.Contains(account, ":") {
			identity := conversationPolicySelfIdentity{SourceID: sourceID, Address: "slack:" + owner}
			var pid int64
			err := q.QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type='slack' AND identifier_value=?`, owner).Scan(&pid)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return conversationPolicySourceSelf{}, err
			}
			if err == nil {
				identity.ParticipantIDs = []int64{pid}
				out.selfIDs = append(out.selfIDs, pid)
			}
			out.identities = append(out.identities, identity)
		}
	}
	slices.Sort(out.selfIDs)
	out.selfIDs = slices.Compact(out.selfIDs)
	return out, nil
}

// conversationPolicySelfFingerprintWith is derived from the existing confirmed
// account identities and provider owner mappings, never a second self registry.
// Global identity revisions can change for unrelated people/link operations.
func (s *Store) conversationPolicySelfFingerprintWith(ctx context.Context, q accountIdentityQuerier) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM sources WHERE source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY id`)
	if err != nil {
		return "", err
	}
	var sourceIDs []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		sourceIDs = append(sourceIDs, id)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return "", err
	}
	var identities []conversationPolicySelfIdentity
	for _, sourceID := range sourceIDs {
		resolved, err := conversationPolicySelfIdentitiesWith(ctx, q, sourceID)
		if err != nil {
			return "", err
		}
		identities = append(identities, resolved...)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func (s *Store) conversationPolicySelfFingerprintTx(ctx context.Context, tx *loggedTx) (string, error) {
	return s.conversationPolicySelfFingerprintWith(ctx, tx)
}
