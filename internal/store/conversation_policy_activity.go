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

type conversationPolicyActivityRoom struct {
	id               int64
	sourceID         int64
	sourceType       string
	identifier       string
	providerID       string
	conversationType string
	metadata         string
	failure          string
	// sinceID, when positive, limits the scan to messages from that ID on
	// and the messages they reply to.
	sinceID int64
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
	extra := roomSelfProofIDs(room, now)
	if len(extra) == 0 {
		return sourceSelfIDs
	}
	combined := make([]int64, 0, len(sourceSelfIDs)+len(extra))
	combined = append(combined, sourceSelfIDs...)
	combined = append(combined, extra...)
	slices.Sort(combined)
	return slices.Compact(combined)
}

// roomSelfProofIDs returns the sorted self participant IDs that a valid
// room-scoped Beeper self proof adds, or nil when the room has none.
func roomSelfProofIDs(room conversationPolicyActivityRoom, now time.Time) []int64 {
	if room.sourceType != sourceTypeBeeper || room.failure != "" {
		return nil
	}
	var m routeMetadata
	if json.Unmarshal([]byte(room.metadata), &m) != nil || m.Route == nil {
		return nil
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
		return nil
	}
	var extra []int64
	for _, self := range e.SelfParticipantIDs {
		if self > 0 {
			extra = append(extra, self)
		}
	}
	slices.Sort(extra)
	return slices.Compact(extra)
}

// roomSelfProofEligibleAt returns when a Beeper self proof observed ahead of
// the clock becomes eligible, or zero when the room has no such proof.
func roomSelfProofEligibleAt(room conversationPolicyActivityRoom, now time.Time) time.Time {
	proof := decodeRouteActivityProof(room.metadata)
	if room.sourceType != sourceTypeBeeper || !routeHasSelfProof(proof) || !proof.ObservedAt.After(now.Add(time.Minute)) {
		return time.Time{}
	}
	return proof.ObservedAt.Add(-time.Minute)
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

	if hasSelf {
		// Pin recipient probes to target room message IDs so neither
		// PostgreSQL's generic plan cache nor SQLite's planner flips to an
		// archive-wide idx_message_recipients_participant scan.
		if pg {
			query.WriteString(", self_mr AS MATERIALIZED (SELECT rm.id,rm.conversation_id,rm.signal_time,mr.recipient_type FROM room_messages rm CROSS JOIN LATERAL (SELECT mr.recipient_type FROM message_recipients mr WHERE mr.message_id=rm.id AND ")
			query.WriteString(selfPred("mr.participant_id"))
			query.WriteString(" AND mr.recipient_type IN ('from','mention') OFFSET 0) mr WHERE NOT rm.is_from_me)")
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

	// Materialize own messages once so replies join against them in memory.
	query.WriteString(", own_messages AS (SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm WHERE rm.is_from_me")
	if hasConfirmed {
		if pg {
			query.WriteString(" UNION SELECT rm.id,rm.conversation_id,rm.signal_time FROM room_messages rm CROSS JOIN LATERAL (SELECT 1 FROM message_recipients mr JOIN account_identities ai ON ai.source_id=? AND ")
			query.WriteString(ownerEmailMatch("mr.email_address", "ai.address"))
			query.WriteString(" WHERE mr.message_id=rm.id AND mr.recipient_type='from' LIMIT 1) matched_env WHERE NOT rm.is_from_me")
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
	query.WriteString("SELECT conversation_id,signal_time FROM own_messages UNION ALL SELECT rm.conversation_id,rm.signal_time FROM room_messages rm JOIN own_messages parent ON parent.id=rm.reply_to_message_id AND parent.conversation_id=rm.conversation_id WHERE rm.reply_to_message_id IS NOT NULL")
	if hasSelf {
		query.WriteString(" UNION ALL SELECT sm.conversation_id,sm.signal_time FROM self_mr sm WHERE sm.recipient_type='mention'")
	}
	query.WriteString(") ")

	if pg {
		query.WriteString("SELECT conversation_id,MAX(signal_time) FILTER (WHERE NOT is_future AND signal_time<=?),MIN(signal_time) FILTER (WHERE is_future) FROM (SELECT conversation_id,signal_time,FALSE AS is_future FROM signals WHERE signal_time<=? UNION ALL SELECT conversation_id,MIN(signal_time),TRUE AS is_future FROM room_messages WHERE signal_time>? GROUP BY conversation_id) combined GROUP BY conversation_id")
		args = append(args, now, now, now)
	} else {
		// julianday has millisecond precision, so the SQL filter keeps a
		// one-second margin and Go compares the exact instants.
		query.WriteString("SELECT conversation_id,signal_time,0 FROM signals UNION ALL SELECT conversation_id,signal_time,1 FROM room_messages WHERE julianday(signal_time) >= julianday(?) - (1.0 / 86400.0)")
		args = append(args, now)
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

// conversationPolicyActivityResult is a room's computed activity: its latest
// eligible signal and the earliest signal still ahead of the clock.
type conversationPolicyActivityResult struct {
	latest time.Time
	future time.Time
}

// mergeActivityResult adds an incremental scan's result to a room's saved
// activity: the later latest signal and the earlier future signal win.
func mergeActivityResult(base, delta conversationPolicyActivityResult) conversationPolicyActivityResult {
	out := base
	if delta.latest.After(out.latest) {
		out.latest = delta.latest
	}
	if !delta.future.IsZero() && (out.future.IsZero() || delta.future.Before(out.future)) {
		out.future = delta.future
	}
	return out
}

// computeConversationActivitiesWith computes rooms' activity on q. A room with
// a sinceID reads only messages from that ID on, so its result holds only
// what those messages add. A full result's future time also covers a self
// proof that is not yet eligible.
func (s *Store) computeConversationActivitiesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	rooms []conversationPolicyActivityRoom,
	now time.Time,
) (map[int64]conversationPolicyActivityResult, error) {
	results := make(map[int64]conversationPolicyActivityResult, len(rooms))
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
			sourceSelf, err = resolveConversationPolicySourceSelfWith(ctx, q, room.sourceID, room.sourceType, room.identifier)
			if err != nil {
				return nil, err
			}
			sourceSelfCache[room.sourceID] = sourceSelf
		}
		selfIDs := roomSelfParticipantIDs(room, sourceSelf.selfIDs, now)
		if room.sinceID > 0 {
			latest, future, err := s.conversationsLastActivityWith(ctx, q, room.sourceID, []int64{room.id}, sourceSelf.hasConfirmed, selfIDs, now, room.sinceID)
			if err != nil {
				return nil, fmt.Errorf("attribute source %d conversation %d delta activity: %w", room.sourceID, room.id, err)
			}
			results[room.id] = conversationPolicyActivityResult{latest: latest[room.id], future: future[room.id]}
			continue
		}
		key := activityGroupKey(room.sourceID, sourceSelf.hasConfirmed, selfIDs)
		idx, exists := groupIndex[key]
		if !exists {
			idx = len(groups)
			groupIndex[key] = idx
			groups = append(groups, activityGroup{sourceID: room.sourceID, hasConfirmed: sourceSelf.hasConfirmed, selfIDs: selfIDs})
		}
		groups[idx].rooms = append(groups[idx].rooms, room)
	}
	for _, group := range groups {
		roomIDs := make([]int64, len(group.rooms))
		for i, room := range group.rooms {
			roomIDs[i] = room.id
		}
		latest, future, err := s.conversationsLastActivityWith(ctx, q, group.sourceID, roomIDs, group.hasConfirmed, group.selfIDs, now, 0)
		if err != nil {
			return nil, fmt.Errorf("attribute source %d conversation activity: %w", group.sourceID, err)
		}
		for _, room := range group.rooms {
			res := conversationPolicyActivityResult{latest: latest[room.id], future: future[room.id]}
			// A full rescan replaces the room's revisit time, so keep a pending
			// self proof's eligibility alongside future-dated messages.
			if eligible := roomSelfProofEligibleAt(room, now); !eligible.IsZero() && (res.future.IsZero() || eligible.Before(res.future)) {
				res.future = eligible
			}
			results[room.id] = res
		}
	}
	return results, nil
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
