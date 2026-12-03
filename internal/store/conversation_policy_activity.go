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
	lastActivity     nullableTimestamp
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
	latest, err := s.conversationsLastActivityWith(ctx, q, room.sourceID, []int64{id}, sourceSelf.hasConfirmed, selfIDs, now)
	if err != nil {
		return time.Time{}, fmt.Errorf("attribute conversation %d activity: %w", id, err)
	}
	return latest[id], nil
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
) (map[int64]time.Time, error) {
	latest := make(map[int64]time.Time)
	if len(conversationIDs) == 0 {
		return latest, nil
	}
	fixedArgs := 10
	if len(selfIDs) > maxInlineSelfParticipantIDs {
		fixedArgs += len(selfIDs)
	} else {
		fixedArgs += 2 * len(selfIDs)
	}
	// Keep bound parameters safely within SQLite and PostgreSQL limits.
	chunkSize := min(conversationPolicyRoomBatchSize, max(1, 800-fixedArgs))
	for start := 0; start < len(conversationIDs); start += chunkSize {
		chunk := conversationIDs[start:min(start+chunkSize, len(conversationIDs))]
		if err := s.conversationsLastActivityChunkWith(ctx, q, sourceID, chunk, hasConfirmed, selfIDs, now, latest); err != nil {
			return nil, err
		}
	}
	return latest, nil
}

func (s *Store) conversationsLastActivityQuery(
	sourceID int64,
	conversationIDs []int64,
	hasConfirmed bool,
	selfIDs []int64,
	now time.Time,
) (string, []any) {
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

	var args []any
	var query strings.Builder
	// Materialize the target conversations' messages once so downstream joins
	// stay scoped to those rooms and never probe messages_pkey for unrelated
	// conversations. Every message_recipients read is pinned to target message
	// IDs (LATERAL OFFSET 0 / LIMIT 1 on PostgreSQL, CROSS JOIN on SQLite) so
	// neither PostgreSQL's generic plan cache nor SQLite's planner can flip to
	// archive-wide participant, email, or sequential scans of message_recipients.
	query.WriteString("WITH room_messages AS MATERIALIZED (SELECT m.id,m.conversation_id,m.sender_id,m.reply_to_message_id,COALESCE(m.source_is_from_me,FALSE) AS is_from_me,COALESCE(m.sent_at,m.received_at,m.internal_date) AS signal_time FROM messages m WHERE ")
	query.WriteString(roomPred)
	query.WriteString(")")
	args = appendRoomArgs(args)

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

	if s.IsPostgreSQL() {
		if !hasConfirmed && !hasSelf {
			query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE rm.is_from_me)")
			query.WriteString(", signals AS (SELECT conversation_id,signal_time FROM own_messages UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL) ")
			query.WriteString("SELECT conversation_id,MAX(signal_time) FROM signals WHERE signal_time<=? GROUP BY conversation_id")
			args = append(args, now)
			return query.String(), args
		}

		// On PostgreSQL timestamps are exact TIMESTAMPTZ instants. Compute the
		// source_is_from_me ceiling per room first so non-is_from_me messages
		// that can neither beat that ceiling directly nor serve as the parent
		// of a newer reply skip message_recipients probes altogether.
		query.WriteString(", base_max AS MATERIALIZED (SELECT conversation_id,MAX(signal_time) AS max_time FROM room_messages WHERE is_from_me AND signal_time<=? GROUP BY conversation_id)")
		args = append(args, now)

		query.WriteString(", active_reply_parents AS MATERIALIZED (SELECT DISTINCT rm.conversation_id,rm.reply_to_message_id AS id FROM room_messages rm LEFT JOIN base_max bm ON bm.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL AND rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time))")
		args = append(args, now)

		query.WriteString(", check_messages AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.sender_id,rm.signal_time,(rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time)) AS direct_candidate FROM room_messages rm LEFT JOIN base_max bm ON bm.conversation_id=rm.conversation_id WHERE NOT rm.is_from_me AND ((rm.signal_time<=? AND (bm.max_time IS NULL OR rm.signal_time>bm.max_time)) OR EXISTS (SELECT 1 FROM active_reply_parents arp WHERE arp.id=rm.id AND arp.conversation_id=rm.conversation_id)))")
		args = append(args, now, now)

		if hasSelf {
			// LATERAL OFFSET 0 prevents PostgreSQL from flipping to an
			// archive-wide idx_message_recipients_participant scan under a
			// cached generic plan or when the owner is outside MCV stats.
			query.WriteString(", self_mr AS MATERIALIZED (SELECT cm.id,cm.conversation_id,cm.signal_time,cm.direct_candidate,mr.recipient_type FROM check_messages cm CROSS JOIN LATERAL (SELECT mr.recipient_type FROM message_recipients mr WHERE mr.message_id=cm.id AND ")
			query.WriteString(selfPred("mr.participant_id"))
			query.WriteString(" AND mr.recipient_type IN ('from','mention') OFFSET 0) mr)")
			args = appendSelfArgs(args)
		}

		// Deduplicate fallback ownership candidates before checking for a
		// usable from-envelope so each candidate probes message_recipients once.
		query.WriteString(", own_fallback_candidates AS (")
		needUnion := false
		if hasConfirmed {
			query.WriteString("SELECT cm.id,cm.conversation_id,cm.signal_time FROM check_messages cm WHERE cm.sender_id IN (SELECT id FROM owner_senders)")
			needUnion = true
		}
		if hasSelf {
			if needUnion {
				query.WriteString(" UNION ")
			}
			query.WriteString("SELECT cm.id,cm.conversation_id,cm.signal_time FROM check_messages cm WHERE ")
			query.WriteString(selfPred("cm.sender_id"))
			args = appendSelfArgs(args)
			query.WriteString(" UNION SELECT sm.id,sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='from'")
		}
		query.WriteString(")")

		// Only source_is_from_me rows referenced by active_reply_parents need to
		// enter own_messages; base_max already carries their direct signal max.
		query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE rm.is_from_me AND EXISTS (SELECT 1 FROM active_reply_parents arp WHERE arp.id=rm.id AND arp.conversation_id=rm.conversation_id)")
		if hasConfirmed {
			// LATERAL LIMIT 1 keeps confirmed-email attribution scoped to
			// check_messages instead of scanning all archive-wide email 'from' rows.
			query.WriteString(" UNION SELECT cm.id,cm.conversation_id,cm.signal_time FROM check_messages cm CROSS JOIN LATERAL (SELECT 1 FROM message_recipients mr JOIN account_identities ai ON ai.source_id=? AND ")
			query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
			query.WriteString(" WHERE mr.message_id=cm.id AND mr.recipient_type='from' LIMIT 1) matched_env")
			args = append(args, sourceID)
		}
		// LEFT JOIN LATERAL LIMIT 1 prevents PostgreSQL from flattening NOT
		// EXISTS into a Hash Anti Join with a full Seq Scan on message_recipients.
		query.WriteString(" UNION SELECT c.id,c.conversation_id,c.signal_time FROM own_fallback_candidates c LEFT JOIN LATERAL (SELECT 1 AS has_env FROM message_recipients mr WHERE mr.message_id=c.id AND ")
		query.WriteString(usableFromEnvelope)
		query.WriteString(" LIMIT 1) env ON TRUE WHERE env.has_env IS NULL)")

		query.WriteString(", signals AS (SELECT conversation_id,max_time AS signal_time FROM base_max UNION ALL SELECT conversation_id,signal_time FROM own_messages UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL")
		if hasSelf {
			query.WriteString(" UNION ALL SELECT sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='mention' AND sm.direct_candidate")
		}
		query.WriteString(") SELECT conversation_id,MAX(signal_time) FROM signals WHERE signal_time<=? GROUP BY conversation_id")
		args = append(args, now)
		return query.String(), args
	}

	// SQLite path: offset-bearing timestamps are compared in Go after the query
	// returns qualifying signals. CROSS JOIN pins room_messages in the outer loop
	// so SQLite probes message_recipients by message_id instead of scanning
	// idx_message_recipients_participant or idx_message_recipients_email_from.
	if hasSelf {
		query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,mr.recipient_type FROM room_messages rm CROSS JOIN message_recipients mr WHERE NOT rm.is_from_me AND mr.message_id=rm.id AND ")
		query.WriteString(selfPred("mr.participant_id"))
		query.WriteString(" AND mr.recipient_type IN ('from','mention'))")
		args = appendSelfArgs(args)
	}

	if hasConfirmed || hasSelf {
		// Deduplicate fallback ownership candidates before checking for a
		// usable from-envelope so each candidate probes message_recipients once.
		query.WriteString(", own_fallback_candidates AS (")
		needUnion := false
		if hasConfirmed {
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE NOT rm.is_from_me AND rm.sender_id IN (SELECT id FROM owner_senders)")
			needUnion = true
		}
		if hasSelf {
			if needUnion {
				query.WriteString(" UNION ")
			}
			query.WriteString("SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE NOT rm.is_from_me AND ")
			query.WriteString(selfPred("rm.sender_id"))
			args = appendSelfArgs(args)
			query.WriteString(" UNION SELECT sm.id,sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='from'")
		}
		query.WriteString(")")
	}

	// Materialize own messages once so replies join against them in memory
	// instead of re-evaluating ownership subqueries per parent.
	query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE rm.is_from_me")
	if hasConfirmed {
		query.WriteString(" UNION SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE NOT rm.is_from_me AND EXISTS (SELECT 1 FROM message_recipients mr CROSS JOIN account_identities ai WHERE mr.message_id=rm.id AND mr.recipient_type='from' AND ai.source_id=? AND ")
		query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
		query.WriteString(")")
		args = append(args, sourceID)
	}
	if hasConfirmed || hasSelf {
		query.WriteString(" UNION SELECT c.id,c.conversation_id,c.signal_time FROM own_fallback_candidates c WHERE NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=c.id AND ")
		query.WriteString(usableFromEnvelope)
		query.WriteString(")")
	}
	query.WriteString("), signals AS (SELECT conversation_id,signal_time FROM own_messages UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL")
	if hasSelf {
		query.WriteString(" UNION ALL SELECT sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='mention'")
	}
	query.WriteString(") SELECT conversation_id,signal_time FROM signals")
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
	latest map[int64]time.Time,
) error {
	query, args := s.conversationsLastActivityQuery(sourceID, conversationIDs, hasConfirmed, selfIDs, now)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if s.IsPostgreSQL() {
		for rows.Next() {
			var convID int64
			var activity nullableTimestamp
			if err = rows.Scan(&convID, &activity); err != nil {
				return err
			}
			if activity.Valid {
				latest[convID] = activity.Time.UTC()
			}
		}
		return rows.Err()
	}

	// SQLite stores offset-bearing text. Parse only qualifying metadata and
	// compare exact instants, avoiding lexical order and date-function rounding.
	for rows.Next() {
		var convID int64
		var activity nullableTimestamp
		if err = rows.Scan(&convID, &activity); err != nil {
			return err
		}
		if activity.Valid && !activity.Time.After(now) && activity.Time.After(latest[convID]) {
			latest[convID] = activity.Time.UTC()
		}
	}
	return rows.Err()
}

// Claim keys before scanning, never after it. On PostgreSQL, a writer that
// re-dirties a claimed key waits until commit and its new key survives. SQLite
// already serializes these writes. Cancellation rolls claims and scans back.
func (s *Store) drainConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' RETURNING key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid activity dirty key: %w", err)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, rows.Err()
}
func (s *Store) clearConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx, ids []int64) error {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = conversationPolicyActivityDirtyPrefix + strconv.FormatInt(id, 10)
	}
	return execInChunksContext(ctx, tx, keys, nil, `DELETE FROM archive_metadata WHERE key IN (%s)`)
}
func (s *Store) refreshConversationActivityTx(ctx context.Context, tx *loggedTx, ids []int64, now time.Time) error {
	if now.IsZero() {
		return errors.New("policy time must be set")
	}
	if ids != nil && len(ids) == 0 {
		return nil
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

	sourceSelfCache := make(map[int64]conversationPolicySourceSelf)
	type activityGroup struct {
		sourceID     int64
		hasConfirmed bool
		selfIDs      []int64
		rooms        []conversationPolicyActivityRoom
	}
	groupIndex := make(map[string]int)
	var groups []activityGroup
	for _, room := range rooms {
		sourceSelf, ok := sourceSelfCache[room.sourceID]
		if !ok {
			var err error
			sourceSelf, err = resolveConversationPolicySourceSelfWith(ctx, tx, room.sourceID, room.sourceType, room.identifier)
			if err != nil {
				return err
			}
			sourceSelfCache[room.sourceID] = sourceSelf
		}
		selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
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

	for _, group := range groups {
		roomIDs := make([]int64, len(group.rooms))
		for i, room := range group.rooms {
			roomIDs[i] = room.id
		}
		latest, err := s.conversationsLastActivityWith(ctx, tx, group.sourceID, roomIDs, group.hasConfirmed, group.selfIDs, now)
		if err != nil {
			return fmt.Errorf("attribute source %d conversation activity: %w", group.sourceID, err)
		}
		for _, room := range group.rooms {
			activity := latest[room.id]
			if conversationActivityUnchanged(room.lastActivity, activity) {
				continue
			}
			var value any
			if !activity.IsZero() {
				value = activity
			}
			if _, err := tx.ExecContext(ctx, `UPDATE conversation_policy SET last_activity_at=? WHERE conversation_id=?`, value, room.id); err != nil {
				return err
			}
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

// conversationPolicySelfFingerprintTx is derived from the existing confirmed
// account identities and provider owner mappings, never a second self registry.
// Global identity revisions can change for unrelated people/link operations.
func (s *Store) conversationPolicySelfFingerprintTx(ctx context.Context, tx *loggedTx) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sources WHERE source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY id`)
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
		resolved, err := conversationPolicySelfIdentitiesWith(ctx, tx, sourceID)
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
