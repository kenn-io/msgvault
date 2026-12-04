package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	conversationPolicyActivityDirtyPrefix = "conversation_policy_activity_dirty:"
	maxInlineSelfParticipantIDs           = 200
)

// ConversationLastActivityContext attributes activity from envelope/provider
// metadata, including cold history. The signal's time, not its parent's time,
// must be no later than now. Bodies and display names are never inputs.
func (s *Store) ConversationLastActivityContext(ctx context.Context, id int64, now time.Time) (time.Time, error) {
	if s.IsPostgreSQL() {
		var latest time.Time
		err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
			var innerErr error
			latest, innerErr = s.conversationLastActivityWith(ctx, tx, id, now)
			return innerErr
		})
		return latest, err
	}
	return s.conversationLastActivityWith(ctx, s.db, id, now)
}

// conversationPolicyWithoutJIT disables PostgreSQL LLVM JIT compilation for
// the current transaction while evaluating activity queries. On custom plans
// with multiple CTEs, JIT compile time can exceed query execution time by an
// order of magnitude.
func (s *Store) conversationPolicyWithoutJIT(ctx context.Context, tx *loggedTx) (func() error, error) {
	if !s.IsPostgreSQL() || tx == nil {
		return func() error { return nil }, nil
	}
	var previous, ignored string
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('jit')`).Scan(&previous); err != nil {
		return nil, err
	}
	if previous == "off" {
		return func() error { return nil }, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT set_config('jit', 'off', true)`).Scan(&ignored); err != nil {
		return nil, err
	}
	return func() error {
		return tx.QueryRowContext(ctx, `SELECT set_config('jit', ?, true)`, previous).Scan(&ignored)
	}, nil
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
	lastActivity     nullableTimestamp
}

type conversationPolicySourceSelf struct {
	identities   []conversationPolicySelfIdentity
	hasConfirmed bool
	selfIDs      []int64
}

func (s *Store) conversationLastActivityWith(ctx context.Context, q accountIdentityQuerier, id int64, now time.Time) (time.Time, error) {
	latest, _, err := s.conversationLastActivityAndFutureWith(ctx, q, id, now)
	return latest, err
}

func (s *Store) conversationLastActivityAndFutureWith(ctx context.Context, q accountIdentityQuerier, id int64, now time.Time) (time.Time, time.Time, error) {
	if now.IsZero() {
		return time.Time{}, time.Time{}, errors.New("policy time must be set")
	}
	var room conversationPolicyActivityRoom
	room.id = id
	err := q.QueryRowContext(ctx, `SELECT c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(srf.failure,'')
 FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id WHERE c.id=?`, id).Scan(&room.sourceID, &room.sourceType, &room.identifier, &room.providerID, &room.conversationType, &room.metadata, &room.failure)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	sourceSelf, err := resolveConversationPolicySourceSelfWith(ctx, q, room.sourceID, room.sourceType, room.identifier)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if tx, ok := q.(*loggedTx); ok {
		restoreJIT, jitErr := s.conversationPolicyWithoutJIT(ctx, tx)
		if jitErr != nil {
			return time.Time{}, time.Time{}, jitErr
		}
		defer func() { _ = restoreJIT() }()
	}
	selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
	latest, earliestFuture, err := s.conversationsLastActivityWith(ctx, q, room.sourceID, []int64{id}, sourceSelf.hasConfirmed, selfIDs, now, 0)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("attribute conversation %d activity: %w", id, err)
	}
	return latest[id], earliestFuture[id], nil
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
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
	sinceID int64,
) (map[int64]time.Time, map[int64]time.Time, error) {
	latest := make(map[int64]time.Time)
	earliestFuture := make(map[int64]time.Time)
	if len(conversationIDs) == 0 {
		return latest, earliestFuture, nil
	}
	chunkSize := conversationPolicyRoomBatchSize
	if !s.IsPostgreSQL() {
		fixedArgs := 10
		if len(selfIDs) > maxInlineSelfParticipantIDs {
			fixedArgs += len(selfIDs)
		} else {
			fixedArgs += 2 * len(selfIDs)
		}
		// Keep bound parameters safely within SQLite limits.
		chunkSize = min(conversationPolicyRoomBatchSize, max(1, 800-fixedArgs))
	}
	for start := 0; start < len(conversationIDs); start += chunkSize {
		chunk := conversationIDs[start:min(start+chunkSize, len(conversationIDs))]
		if err := s.conversationsLastActivityChunkWith(ctx, q, sourceID, chunk, hasConfirmed, selfIDs, now, sinceID, latest, earliestFuture); err != nil {
			return nil, nil, err
		}
	}
	return latest, earliestFuture, nil
}

func (s *Store) conversationsLastActivityQuery(
	sourceID int64,
	conversationIDs []int64,
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
	sinceID int64,
) (string, []any) {
	pg := s.IsPostgreSQL()
	hasSelf := len(selfIDs) > 0
	// On PostgreSQL, bind multi-element selfIDs natively as bigint[] so even
	// large self-ID sets avoid per-probe VALUES CTE rescans and bind limits.
	inlineSelf := hasSelf && (pg || len(selfIDs) <= maxInlineSelfParticipantIDs)
	selfPred := func(col string) string {
		if !inlineSelf {
			return col + ` IN (SELECT id FROM self_participants)`
		}
		if len(selfIDs) == 1 {
			return col + `=?`
		}
		if pg {
			return col + `=ANY(?::bigint[])`
		}
		return col + ` IN (` + sqlPlaceholders(len(selfIDs)) + `)`
	}
	appendSelfArgs := func(args []any) []any {
		if !inlineSelf {
			return args
		}
		if len(selfIDs) == 1 {
			return append(args, selfIDs[0])
		}
		if pg {
			return append(args, selfIDs)
		}
		for _, id := range selfIDs {
			args = append(args, id)
		}
		return args
	}

	var args []any
	var query strings.Builder
	// Materialize the target conversations' messages once so downstream joins
	// stay scoped to those rooms and never probe messages_pkey for unrelated
	// conversations. Every message_recipients read is pinned to target message
	// IDs (LATERAL OFFSET 0 / LIMIT 1 on PostgreSQL, CROSS JOIN on SQLite) so
	// neither PostgreSQL's generic plan cache nor SQLite's planner can flip to
	// archive-wide participant, email, or sequential scans of message_recipients.
	// On PostgreSQL, (m.source_id+0)=? prevents generic plans from intersecting
	// a source-wide idx_messages_deleted Bitmap Index Scan on multi-room chunks.
	if sinceID > 0 && len(conversationIDs) == 1 {
		sourceFilter := `m.source_id=?`
		parentSourceFilter := `p.source_id=?`
		if pg {
			sourceFilter = `(m.source_id+0)=?`
			parentSourceFilter = `(p.source_id+0)=?`
		}
		query.WriteString("WITH delta_messages AS MATERIALIZED (SELECT m.id,m.conversation_id,m.sender_id,m.reply_to_message_id,COALESCE(m.source_is_from_me,FALSE) AS is_from_me,COALESCE(m.sent_at,m.received_at,m.internal_date) AS signal_time FROM messages m WHERE m.conversation_id=? AND m.id>=? AND ")
		query.WriteString(sourceFilter)
		query.WriteString("), room_messages AS MATERIALIZED (SELECT id,conversation_id,sender_id,reply_to_message_id,is_from_me,signal_time FROM delta_messages UNION SELECT p.id,p.conversation_id,p.sender_id,p.reply_to_message_id,COALESCE(p.source_is_from_me,FALSE) AS is_from_me,COALESCE(p.sent_at,p.received_at,p.internal_date) AS signal_time FROM messages p WHERE p.id IN (SELECT DISTINCT dm.reply_to_message_id FROM delta_messages dm WHERE dm.reply_to_message_id IS NOT NULL) AND p.conversation_id=? AND ")
		query.WriteString(parentSourceFilter)
		query.WriteString(")")
		args = append(args, conversationIDs[0], sinceID, sourceID, conversationIDs[0], sourceID)
	} else {
		query.WriteString("WITH room_messages AS MATERIALIZED (SELECT m.id,m.conversation_id,m.sender_id,m.reply_to_message_id,COALESCE(m.source_is_from_me,FALSE) AS is_from_me,COALESCE(m.sent_at,m.received_at,m.internal_date) AS signal_time FROM messages m WHERE ")
		if len(conversationIDs) == 1 {
			if pg {
				query.WriteString("m.conversation_id=? AND (m.source_id+0)=?")
			} else {
				query.WriteString("m.conversation_id=? AND m.source_id=?")
			}
			args = append(args, conversationIDs[0], sourceID)
		} else if pg {
			query.WriteString("m.conversation_id=ANY(?::bigint[]) AND (m.source_id+0)=?")
			args = append(args, conversationIDs, sourceID)
		} else {
			query.WriteString("m.conversation_id IN (" + sqlPlaceholders(len(conversationIDs)) + ") AND m.source_id=?")
			for _, id := range conversationIDs {
				args = append(args, id)
			}
			args = append(args, sourceID)
		}
		query.WriteString(")")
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

	hasIdentity := hasConfirmed || hasSelf
	pruneByCeiling := pg && hasIdentity && sinceID == 0

	// On PostgreSQL full-room scans, timestamps are exact TIMESTAMPTZ instants.
	// Compute the source_is_from_me ceiling per room first so non-is_from_me
	// messages that can neither beat that ceiling directly nor serve as parents
	// of newer replies skip message_recipients probes altogether. Join against
	// deduplicated active_reply_parents instead of a correlated EXISTS inside OR
	// so tight work_mem stays Hash/Merge-joinable rather than quadratic.
	candidateCTE := "room_messages"
	candidateFilter := "NOT rm.is_from_me AND "
	if pruneByCeiling {
		query.WriteString(", base_max AS MATERIALIZED (SELECT conversation_id,MAX(signal_time) AS max_time FROM room_messages WHERE is_from_me AND signal_time<=? GROUP BY conversation_id)")
		args = append(args, now)
		query.WriteString(", active_reply_parents AS MATERIALIZED (SELECT DISTINCT rm.conversation_id,rm.reply_to_message_id AS id FROM room_messages rm LEFT JOIN base_max bm ON bm.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL AND rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time))")
		args = append(args, now)
		query.WriteString(", check_messages AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.sender_id,rm.signal_time,(rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time)) AS direct_candidate FROM room_messages rm LEFT JOIN base_max bm ON bm.conversation_id=rm.conversation_id LEFT JOIN active_reply_parents arp ON arp.id=rm.id AND arp.conversation_id=rm.conversation_id WHERE NOT rm.is_from_me AND ((rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time)) OR arp.id IS NOT NULL))")
		args = append(args, now, now)
		candidateCTE = "check_messages"
		candidateFilter = ""
	}

	if hasSelf {
		// Pin recipient probes to target room message IDs so neither
		// PostgreSQL's generic plan cache nor SQLite's planner flips to an
		// archive-wide idx_message_recipients_participant scan.
		if pg {
			if pruneByCeiling {
				query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,rm.direct_candidate,mr.recipient_type FROM ")
			} else {
				query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,mr.recipient_type FROM ")
			}
			query.WriteString(candidateCTE)
			query.WriteString(" rm CROSS JOIN LATERAL (SELECT mr.recipient_type FROM message_recipients mr WHERE mr.message_id=rm.id AND ")
			query.WriteString(selfPred("mr.participant_id"))
			query.WriteString(" AND mr.recipient_type IN ('from','mention') OFFSET 0) mr")
			if !pruneByCeiling {
				query.WriteString(" WHERE NOT rm.is_from_me")
			}
			query.WriteString(")")
		} else {
			query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,mr.recipient_type FROM room_messages rm CROSS JOIN message_recipients mr WHERE NOT rm.is_from_me AND mr.message_id=rm.id AND ")
			query.WriteString(selfPred("mr.participant_id"))
			query.WriteString(" AND mr.recipient_type IN ('from','mention'))")
		}
		args = appendSelfArgs(args)
	}

	if hasIdentity {
		// Deduplicate fallback ownership candidates before checking for a
		// usable from-envelope so each candidate probes message_recipients once.
		query.WriteString(", own_fallback_candidates AS (")
		needUnion := false
		if hasConfirmed {
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time FROM ")
			query.WriteString(candidateCTE)
			query.WriteString(" rm WHERE ")
			query.WriteString(candidateFilter)
			query.WriteString("rm.sender_id IN (SELECT id FROM owner_senders)")
			needUnion = true
		}
		if hasSelf {
			if needUnion {
				query.WriteString(" UNION ")
			}
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time FROM ")
			query.WriteString(candidateCTE)
			query.WriteString(" rm WHERE ")
			query.WriteString(candidateFilter)
			query.WriteString(selfPred("rm.sender_id"))
			args = appendSelfArgs(args)
			query.WriteString(" UNION SELECT sm.id,sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='from'")
		}
		query.WriteString(")")
	}

	// Materialize own messages once so replies join against them in memory.
	// When base_max carries direct source_is_from_me timestamps, only
	// source_is_from_me rows referenced by active_reply_parents enter here.
	if pruneByCeiling {
		query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm JOIN active_reply_parents arp ON arp.id=rm.id AND arp.conversation_id=rm.conversation_id WHERE rm.is_from_me")
	} else {
		query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE rm.is_from_me")
	}
	if hasConfirmed {
		if pg {
			query.WriteString(" UNION SELECT rm.id,rm.conversation_id,rm.signal_time FROM ")
			query.WriteString(candidateCTE)
			query.WriteString(" rm CROSS JOIN LATERAL (SELECT 1 FROM message_recipients mr JOIN account_identities ai ON ai.source_id=? AND ")
			query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
			query.WriteString(" WHERE mr.message_id=rm.id AND mr.recipient_type='from' LIMIT 1) matched_env")
			if !pruneByCeiling {
				query.WriteString(" WHERE NOT rm.is_from_me")
			}
		} else {
			query.WriteString(" UNION SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE NOT rm.is_from_me AND EXISTS (SELECT 1 FROM message_recipients mr CROSS JOIN account_identities ai WHERE mr.message_id=rm.id AND mr.recipient_type='from' AND ai.source_id=? AND ")
			query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
			query.WriteString(")")
		}
		args = append(args, sourceID)
	}
	if hasIdentity {
		if pg {
			// LEFT JOIN LATERAL LIMIT 1 prevents PostgreSQL from flattening NOT
			// EXISTS into a Hash Anti Join with a full Seq Scan on message_recipients.
			query.WriteString(" UNION SELECT c.id,c.conversation_id,c.signal_time FROM own_fallback_candidates c LEFT JOIN LATERAL (SELECT 1 AS has_env FROM message_recipients mr WHERE mr.message_id=c.id AND ")
			query.WriteString(usableFromEnvelope)
			query.WriteString(" LIMIT 1) env ON TRUE WHERE env.has_env IS NULL")
		} else {
			query.WriteString(" UNION SELECT c.id,c.conversation_id,c.signal_time FROM own_fallback_candidates c WHERE NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=c.id AND ")
			query.WriteString(usableFromEnvelope)
			query.WriteString(")")
		}
	}

	query.WriteString("), signals AS (")
	if pruneByCeiling {
		query.WriteString("SELECT conversation_id,max_time AS signal_time FROM base_max UNION ALL ")
	}
	query.WriteString("SELECT conversation_id,signal_time FROM own_messages UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL")
	if hasSelf {
		query.WriteString(" UNION ALL SELECT sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='mention'")
		if pruneByCeiling {
			query.WriteString(" AND sm.direct_candidate")
		}
	}
	query.WriteString(") ")

	if pg {
		query.WriteString("SELECT conversation_id,MAX(signal_time) FILTER (WHERE NOT is_future AND signal_time<=?),MIN(signal_time) FILTER (WHERE is_future) FROM (SELECT conversation_id,signal_time,FALSE AS is_future FROM signals WHERE signal_time<=? UNION ALL SELECT conversation_id,MIN(signal_time),TRUE AS is_future FROM room_messages WHERE signal_time>? GROUP BY conversation_id) combined GROUP BY conversation_id")
		args = append(args, now, now, now)
	} else {
		query.WriteString("SELECT conversation_id,signal_time,0 FROM signals UNION ALL SELECT conversation_id,signal_time,1 FROM room_messages WHERE signal_time IS NOT NULL")
	}
	return query.String(), args
}

func (s *Store) conversationsLastActivityChunkWith(
	ctx context.Context,
	q accountIdentityQuerier,
	sourceID int64,
	conversationIDs []int64,
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
	sinceID int64,
	latest map[int64]time.Time,
	earliestFuture map[int64]time.Time,
) error {
	query, args := s.conversationsLastActivityQuery(sourceID, conversationIDs, hasConfirmed, selfIDs, now, sinceID)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if s.IsPostgreSQL() {
		for rows.Next() {
			var convID int64
			var activity, future nullableTimestamp
			if err = rows.Scan(&convID, &activity, &future); err != nil {
				return err
			}
			if activity.Valid {
				latest[convID] = activity.Time.UTC()
			}
			if future.Valid && (earliestFuture[convID].IsZero() || future.Time.Before(earliestFuture[convID])) {
				earliestFuture[convID] = future.Time.UTC()
			}
		}
		return rows.Err()
	}

	// SQLite stores offset-bearing text. Parse only qualifying metadata and
	// compare exact instants, avoiding lexical order and date-function rounding.
	for rows.Next() {
		var convID int64
		var activity nullableTimestamp
		var isRoomRow int
		if err = rows.Scan(&convID, &activity, &isRoomRow); err != nil {
			return err
		}
		if !activity.Valid {
			continue
		}
		if isRoomRow == 0 {
			if !activity.Time.After(now) && activity.Time.After(latest[convID]) {
				latest[convID] = activity.Time.UTC()
			}
			continue
		}
		if activity.Time.After(now) && (earliestFuture[convID].IsZero() || activity.Time.Before(earliestFuture[convID])) {
			earliestFuture[convID] = activity.Time.UTC()
		}
	}
	return rows.Err()
}

// Claim keys before scanning, never after it. On PostgreSQL, a writer that
// re-dirties a claimed key waits until commit and its new key survives. SQLite
// already serializes these writes. Cancellation rolls claims and scans back.
func (s *Store) drainConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx) (map[int64]activityDirtyState, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' RETURNING key, value`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	states := make(map[int64]activityDirtyState)
	for rows.Next() {
		var key, value string
		if err = rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid activity dirty key: %w", err)
		}
		states[id] = states[id].merge(parseConversationPolicyActivityDirtyValue(value))
	}
	return states, rows.Err()
}

func (s *Store) claimConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx, ids []int64) (map[int64]activityDirtyState, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityDirtyPrefix + strconv.FormatInt(id, 10)
	}
	states := make(map[int64]activityDirtyState)
	err := queryInChunksContext(ctx, tx, keys, nil, `DELETE FROM archive_metadata WHERE key IN (%s) RETURNING key, value`, func(rows *loggedRows) error {
		var key, value string
		if scanErr := rows.Scan(&key, &value); scanErr != nil {
			return scanErr
		}
		id, parseErr := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if parseErr != nil {
			return fmt.Errorf("invalid activity dirty key: %w", parseErr)
		}
		states[id] = states[id].merge(parseConversationPolicyActivityDirtyValue(value))
		return nil
	})
	return states, err
}

func sortedActivityDirtyIDs(states map[int64]activityDirtyState) []int64 {
	if len(states) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(states))
	for id := range states {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (s *Store) refreshConversationActivityTx(ctx context.Context, tx *loggedTx, ids []int64, dirtyStates map[int64]activityDirtyState, now time.Time) error {
	if now.IsZero() {
		return errors.New("policy time must be set")
	}
	if ids != nil {
		if len(ids) == 0 {
			return nil
		}
		// When dirtyStates is provided, skip rooms that are tier-only or have
		// no activity hint at all.
		if dirtyStates != nil {
			filtered := make([]int64, 0, len(ids))
			for _, id := range ids {
				if st := dirtyStates[id]; st.kind == activityDirtyFull || st.kind == activityDirtySince {
					filtered = append(filtered, id)
				}
			}
			if len(filtered) == 0 {
				return nil
			}
			ids = filtered
		}
	}
	const roomColumns = `SELECT c.id,c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(srf.failure,''),policy.last_activity_at` +
		` FROM conversations c JOIN sources src ON src.id=c.source_id JOIN conversation_policy policy ON policy.conversation_id=c.id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id`
	var rooms []conversationPolicyActivityRoom
	scanRoom := func(rows *loggedRows) error {
		var room conversationPolicyActivityRoom
		if err := rows.Scan(&room.id, &room.sourceID, &room.sourceType, &room.identifier, &room.providerID, &room.conversationType, &room.metadata, &room.failure, &room.lastActivity); err != nil {
			return err
		}
		rooms = append(rooms, room)
		return nil
	}
	if ids == nil {
		rows, err := tx.QueryContext(ctx, roomColumns+` WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = scanRoom(rows); err != nil {
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
	} else {
		roomIDs := slices.Clone(ids)
		slices.Sort(roomIDs)
		roomIDs = slices.Compact(roomIDs)
		if err := queryInChunksContext(ctx, tx, roomIDs, nil, roomColumns+` WHERE c.id IN (%s) AND src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id`, scanRoom); err != nil {
			return err
		}
	}
	if len(rooms) == 0 {
		return nil
	}

	restoreJIT, err := s.conversationPolicyWithoutJIT(ctx, tx)
	if err != nil {
		return err
	}
	defer func() { _ = restoreJIT() }()

	sourceSelfCache := make(map[int64]conversationPolicySourceSelf)
	type activityGroup struct {
		sourceID     int64
		hasConfirmed bool
		selfIDs      []int64
		rooms        []conversationPolicyActivityRoom
	}
	type deltaRoom struct {
		room         conversationPolicyActivityRoom
		hasConfirmed bool
		selfIDs      []int64
		sinceID      int64
	}
	groupIndex := make(map[string]int)
	var groups []activityGroup
	var deltas []deltaRoom
	for _, room := range rooms {
		sourceSelf, ok := sourceSelfCache[room.sourceID]
		if !ok {
			var resolveErr error
			sourceSelf, resolveErr = resolveConversationPolicySourceSelfWith(ctx, tx, room.sourceID, room.sourceType, room.identifier)
			if resolveErr != nil {
				return resolveErr
			}
			sourceSelfCache[room.sourceID] = sourceSelf
		}
		selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
		if dirtyStates != nil {
			if st := dirtyStates[room.id]; st.kind == activityDirtySince && st.sinceID > 0 {
				deltas = append(deltas, deltaRoom{
					room:         room,
					hasConfirmed: sourceSelf.hasConfirmed,
					selfIDs:      selfIDs,
					sinceID:      st.sinceID,
				})
				continue
			}
		}
		key := activityGroupKey(room.sourceID, sourceSelf.hasConfirmed, selfIDs)
		idx, exists := groupIndex[key]
		if !exists {
			idx = len(groups)
			groupIndex[key] = idx
			groups = append(groups, activityGroup{
				sourceID:     room.sourceID,
				hasConfirmed: sourceSelf.hasConfirmed,
				selfIDs:      selfIDs,
			})
		}
		groups[idx].rooms = append(groups[idx].rooms, room)
	}

	var clearFutureKeys []string
	upsertFuture := func(roomID int64, future time.Time, delta bool) error {
		key := conversationPolicyFutureActivityPrefix + strconv.FormatInt(roomID, 10)
		val := future.UTC().Format(time.RFC3339Nano)
		if delta {
			var existing string
			err := tx.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), key).Scan(&existing)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if prev, parseErr := parseConversationPolicyFutureActivityTime(existing); parseErr == nil && prev.Before(future) {
					return nil
				}
			}
		}
		return s.setConversationPolicyMetadataTx(ctx, tx, key, val)
	}

	for _, group := range groups {
		roomIDs := make([]int64, len(group.rooms))
		for i, room := range group.rooms {
			roomIDs[i] = room.id
		}
		latest, earliestFuture, err := s.conversationsLastActivityWith(ctx, tx, group.sourceID, roomIDs, group.hasConfirmed, group.selfIDs, now, 0)
		if err != nil {
			return fmt.Errorf("attribute source %d conversation activity: %w", group.sourceID, err)
		}
		for _, room := range group.rooms {
			activity := latest[room.id]
			if !conversationActivityUnchanged(room.lastActivity, activity) {
				var value any
				if !activity.IsZero() {
					value = activity
				}
				if _, err := tx.ExecContext(ctx, `UPDATE conversation_policy SET last_activity_at=? WHERE conversation_id=?`, value, room.id); err != nil {
					return err
				}
			}
			if future := earliestFuture[room.id]; !future.IsZero() {
				if err := upsertFuture(room.id, future, false); err != nil {
					return err
				}
			} else {
				clearFutureKeys = append(clearFutureKeys, conversationPolicyFutureActivityPrefix+strconv.FormatInt(room.id, 10))
			}
		}
	}

	for _, d := range deltas {
		latest, earliestFuture, err := s.conversationsLastActivityWith(ctx, tx, d.room.sourceID, []int64{d.room.id}, d.hasConfirmed, d.selfIDs, now, d.sinceID)
		if err != nil {
			return fmt.Errorf("attribute source %d conversation %d delta activity: %w", d.room.sourceID, d.room.id, err)
		}
		activity := latest[d.room.id]
		if !activity.IsZero() && (!d.room.lastActivity.Valid || activity.After(d.room.lastActivity.Time.UTC())) {
			if _, err := tx.ExecContext(ctx, `UPDATE conversation_policy SET last_activity_at=? WHERE conversation_id=?`, activity, d.room.id); err != nil {
				return err
			}
		}
		if future := earliestFuture[d.room.id]; !future.IsZero() {
			if err := upsertFuture(d.room.id, future, true); err != nil {
				return err
			}
		}
	}

	if len(clearFutureKeys) > 0 {
		if err := execInChunksContext(ctx, tx, clearFutureKeys, nil, `DELETE FROM archive_metadata WHERE key IN (%s)`); err != nil {
			return err
		}
	}
	return nil
}

func activityGroupKey(sourceID int64, hasConfirmed bool, selfIDs []int64) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(sourceID, 10))
	if hasConfirmed {
		b.WriteString(":1:")
	} else {
		b.WriteString(":0:")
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

func (s *Store) conversationPolicyActivityExpiryStartTx(
	ctx context.Context, tx *loggedTx, now time.Time, window time.Duration,
) (time.Time, error) {
	var raw string
	err := tx.QueryRowContext(ctx, s.Rebind("SELECT value FROM archive_metadata WHERE key=?"), conversationPolicyActivityExpiryKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return now.Add(-window).UTC(), nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read conversation activity expiry checkpoint: %w", err)
	}
	checkpoint, err := parseConversationPolicyActivityExpiryCheckpoint(raw)
	if err != nil {
		return time.Time{}, err
	}
	if checkpoint.After(now) {
		return now.Add(-window).UTC(), nil
	}
	return checkpoint, nil
}

// conversationPolicyActivityIDsInIntervalTx finds existing chat-policy rooms
// with message timestamps that crossed during an expiry interval. A missing
// checkpoint starts at the activity window boundary; later passes scan only
// timestamps since the previous full expiry. The activity scanner applies the
// exact own-message, mention, and reply rules before policy state changes.
func (s *Store) conversationPolicyActivityIDsInIntervalTx(
	ctx context.Context, tx *loggedTx, since, now time.Time,
) ([]int64, error) {
	since = since.UTC()
	now = now.UTC()
	const timestamp = "COALESCE(m.sent_at,m.received_at,m.internal_date)"
	const conversations = "SELECT c.id FROM conversations c" +
		" JOIN sources src ON src.id=c.source_id" +
		" JOIN conversation_policy policy ON policy.conversation_id=c.id"
	const supported = "src.source_type IN ('beeper','slack','slackdump','discord','teams')"
	var ids []int64
	readIDs := func(query string, args ...any) error {
		rows, err := tx.QueryContext(ctx, s.Rebind(query), args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}
	if s.IsPostgreSQL() {
		// PostgreSQL timestamps have microsecond precision. Round the interval
		// inward so sub-microsecond bounds cannot admit an event outside it.
		start := since.Truncate(time.Microsecond)
		if start.Before(since) {
			start = start.Add(time.Microsecond)
		}
		end := now.Truncate(time.Microsecond)
		if start.After(end) {
			return nil, nil
		}
		query := conversations + " WHERE " + supported +
			" AND EXISTS(SELECT 1 FROM messages m WHERE m.conversation_id=c.id AND m.source_id=c.source_id AND " + timestamp + " >= ? AND " + timestamp + " <= ?)" +
			" ORDER BY c.id"
		if err := readIDs(query, start, end); err != nil {
			return nil, fmt.Errorf("find conversation activity in expiry interval: %w", err)
		}
		return ids, nil
	}

	// SQLite's julianday has millisecond precision. Find rooms in the safe
	// interior with EXISTS, then parse only timestamps near either boundary so
	// the precision cushion cannot admit activity just outside the interval.
	interior := conversations + " WHERE " + supported +
		" AND EXISTS(SELECT 1 FROM messages m WHERE m.conversation_id=c.id AND m.source_id=c.source_id AND julianday(" + timestamp + ") >= julianday(?) + (1.0 / 86400.0) AND julianday(" + timestamp + ") <= julianday(?) - (1.0 / 86400.0))" +
		" ORDER BY c.id"
	if err := readIDs(interior, since, now); err != nil {
		return nil, fmt.Errorf("find interior conversation activity in expiry interval: %w", err)
	}
	edgeQuery := "SELECT c.id," + timestamp + " FROM conversations c" +
		" JOIN sources src ON src.id=c.source_id" +
		" JOIN conversation_policy policy ON policy.conversation_id=c.id" +
		" JOIN messages m ON m.conversation_id=c.id AND m.source_id=c.source_id" +
		" WHERE " + supported + " AND ((julianday(" + timestamp + ") >= julianday(?) - (1.0 / 86400.0) AND julianday(" + timestamp + ") <= julianday(?) + (1.0 / 86400.0)) OR (julianday(" + timestamp + ") >= julianday(?) - (1.0 / 86400.0) AND julianday(" + timestamp + ") <= julianday(?) + (1.0 / 86400.0)))" +
		" ORDER BY c.id"
	rows, err := tx.QueryContext(ctx, s.Rebind(edgeQuery), since, since, now, now)
	if err != nil {
		return nil, fmt.Errorf("find boundary conversation activity in expiry interval: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var activity nullableTimestamp
		if err := rows.Scan(&id, &activity); err != nil {
			return nil, err
		}
		if activity.Valid && !activity.Time.Before(since) && !activity.Time.After(now) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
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

var emptyConversationPolicySelfFingerprint = func() string {
	var empty []conversationPolicySelfIdentity
	encoded, err := json.Marshal(empty)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}()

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
