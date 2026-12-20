package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	conversationPolicyActivityDirtyFull        = "full"
	conversationPolicyActivityDirtyTier        = "tier"
	conversationPolicyActivityDirtySincePrefix = "since:"
	conversationPolicyFutureActivityPrefix     = "conversation_policy_future_activity:"
	// conversationPolicyFutureActivityBackfillKey records that every
	// classified room's future-dated activity has a future-activity key.
	// Archives classified before those keys existed scan for such rooms once.
	conversationPolicyFutureActivityBackfillKey = "conversation_policy_future_activity_backfilled"
	// dirtyTokenLen is the length of the token that every hint carries:
	// "tier:<token>", "full:<token>", and "since:<token>:<id>".
	dirtyTokenLen = 36
)

type activityDirtyKind uint8

const (
	activityDirtyNone activityDirtyKind = iota
	activityDirtyTier
	activityDirtySince
	activityDirtyFull
)

// activityDirtyState is a room's activity hint. raw is the stored value. Every
// hint carries a token that every write replaces, so a refresh claims a hint
// only if no write changed it after the refresh read the room.
type activityDirtyState struct {
	kind    activityDirtyKind
	sinceID int64
	raw     string
}

func parseConversationPolicyActivityDirtyValue(raw string) activityDirtyState {
	switch {
	case raw == "":
		return activityDirtyState{}
	case raw == conversationPolicyActivityDirtyTier,
		strings.HasPrefix(raw, conversationPolicyActivityDirtyTier+":"):
		return activityDirtyState{kind: activityDirtyTier, raw: raw}
	case strings.HasPrefix(raw, conversationPolicyActivityDirtySincePrefix):
		rest := strings.TrimPrefix(raw, conversationPolicyActivityDirtySincePrefix)
		if len(rest) > dirtyTokenLen+1 && rest[dirtyTokenLen] == ':' {
			rest = rest[dirtyTokenLen+1:]
		}
		id, err := strconv.ParseInt(rest, 10, 64)
		if err == nil && id > 0 {
			return activityDirtyState{kind: activityDirtySince, sinceID: id, raw: raw}
		}
		return activityDirtyState{kind: activityDirtyFull, raw: raw}
	default:
		// Legacy "1", "full", or any unrecognized value forces a full recompute.
		return activityDirtyState{kind: activityDirtyFull, raw: raw}
	}
}

func newConversationPolicyDirtyToken() string {
	return uuid.NewString()
}

func conversationPolicyFullDirtyValue() string {
	return conversationPolicyActivityDirtyFull + ":" + newConversationPolicyDirtyToken()
}

// merge keeps the stronger hint. Kinds are ordered None < Tier < Since <
// Full, and two incremental hints keep the lower starting message ID.
func (a activityDirtyState) merge(b activityDirtyState) activityDirtyState {
	if a.kind == activityDirtySince && b.kind == activityDirtySince {
		a.sinceID = min(a.sinceID, b.sinceID)
		return a
	}
	if b.kind > a.kind {
		return b
	}
	return a
}

// markConversationPolicyActivityDirtyWith runs in the metadata mutation's
// transaction. An unconditional conflict update is deliberate: it waits for a
// concurrent refresh's key deletion, then leaves a new hint after that commits.
func markConversationPolicyActivityDirtyWith(q querier, conversationID int64) error {
	if conversationID <= 0 {
		return nil
	}
	return markConversationPolicyActivitiesDirtyWith(q, []int64{conversationID})
}

func markConversationPolicyActivitiesDirtyWith(q querier, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	value := conversationPolicyFullDirtyValue()
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := []any{conversationPolicyActivityDirtyPrefix, value}
		for _, id := range chunk {
			args = append(args, id)
		}
		_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id IN (`+sqlPlaceholders(len(chunk))+`) AND src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}

// markConversationPolicyTierDirtyWith records a roster/tier metadata change
// without requesting a historical message scan. A pending hint keeps its kind
// and starting message ID but gets a new token, so a refresh that loaded the
// room before this write cannot claim it: the refresh's tier came from the
// old roster.
func markConversationPolicyTierDirtyWith(q querier, conversationID int64) error {
	if conversationID <= 0 {
		return nil
	}
	token := newConversationPolicyDirtyToken()
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN `+dirtyIsTierSQL+` THEN excluded.value
   WHEN `+dirtyIsSinceSQL+` THEN 'since:' || CAST(? AS TEXT) || ':' || CAST(`+dirtySinceIDSQL+` AS TEXT)
   ELSE 'full:' || CAST(? AS TEXT)
 END`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyTier+":"+token, conversationID, token, token)
	return err
}

// dirtySinceIDSQL extracts the starting message ID of an incremental hint,
// with or without a token. Evaluate it only where dirtyIsSinceSQL holds: a
// CASE guards it, because PostgreSQL may evaluate either side of an AND first.
// dirtyIsTierSQL matches a tier hint with or without a token.
const (
	dirtySinceIDSQL = `CAST(CASE WHEN SUBSTR(archive_metadata.value, 43, 1) = ':' THEN SUBSTR(archive_metadata.value, 44) ELSE SUBSTR(archive_metadata.value, 7) END AS BIGINT)`
	dirtyIsSinceSQL = `archive_metadata.value LIKE 'since:%'`
	dirtyIsTierSQL  = `(archive_metadata.value = 'tier' OR archive_metadata.value LIKE 'tier:%')`
)

// markConversationPolicyActivitySinceWith records an additive-only new message
// insert. Concurrent or earlier full-recompute hints are preserved; earlier
// incremental hints keep the lowest message ID. Every write replaces the token.
func markConversationPolicyActivitySinceWith(q querier, conversationID, messageID int64) error {
	if conversationID <= 0 {
		return nil
	}
	if messageID <= 0 {
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	}
	token := newConversationPolicyDirtyToken()
	sinceVal := conversationPolicyActivityDirtySincePrefix + token + ":" + strconv.FormatInt(messageID, 10)
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=`+bigintParam+` AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN `+dirtyIsTierSQL+` THEN excluded.value
   WHEN `+dirtyIsSinceSQL+` THEN CASE
     WHEN `+dirtySinceIDSQL+` <= ? THEN 'since:' || CAST(? AS TEXT) || ':' || CAST(`+dirtySinceIDSQL+` AS TEXT)
     ELSE excluded.value
   END
   ELSE 'full:' || CAST(? AS TEXT)
 END`, conversationPolicyActivityDirtyPrefix, sinceVal, conversationID, messageID, token, token)
	return err
}

// markConversationPolicyMessageMutationDirtyWith records a change on
// messageID that can only add activity, such as a first reply link or a new
// sender or mention. If the room already has an active
// 'since:K' hint with K <= messageID, the delta scan covers messageID;
// otherwise the room is marked for a full recompute.
func markConversationPolicyMessageMutationDirtyWith(q querier, conversationID, messageID int64) error {
	if conversationID <= 0 {
		return nil
	}
	if messageID <= 0 {
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	}
	token := newConversationPolicyDirtyToken()
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN `+dirtyIsSinceSQL+` THEN CASE
     WHEN `+dirtySinceIDSQL+` <= ? THEN 'since:' || CAST(? AS TEXT) || ':' || CAST(`+dirtySinceIDSQL+` AS TEXT)
     ELSE excluded.value
   END
   ELSE excluded.value
 END`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyFull+":"+token, conversationID, messageID, token)
	return err
}

// markMessageConversationPolicyActivityDirtyWith requests a full rescan of
// messageID's room, for changes that can lower its last activity.
func markMessageConversationPolicyActivityDirtyWith(q querier, messageID int64) error {
	var room sql.NullInt64
	err := q.QueryRow(`SELECT conversation_id FROM messages WHERE id=?`, messageID).Scan(&room)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return markConversationPolicyActivityDirtyWith(q, room.Int64)
}

func decodeRouteActivityProof(raw string) *MessagingRouteEvidence {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m routeMetadata
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	return m.Route
}

func routeHasSelfProof(e *MessagingRouteEvidence) bool {
	return e != nil && slices.ContainsFunc(e.SelfParticipantIDs, func(id int64) bool { return id > 0 })
}

// markConversationPolicyMetadataDirtyWith leaves a hint only when a metadata
// write changes a policy input. A roster size change needs a tier check. A
// Beeper self proof feeds activity attribution, so the room's attributed self
// IDs are derived from the old and new metadata with the same rules the
// activity scan uses; any difference needs a full rescan.
func markConversationPolicyMetadataDirtyWith(q querier, conversationID int64, oldRaw, newRaw string) error {
	oldRoute := decodeRouteActivityProof(oldRaw)
	newRoute := decodeRouteActivityProof(newRaw)
	var proofChanged bool
	var eligible time.Time
	if routeHasSelfProof(oldRoute) || routeHasSelfProof(newRoute) {
		room := conversationPolicyActivityRoom{id: conversationID}
		err := q.QueryRow(`SELECT c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(srf.failure,'')
 FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id WHERE c.id=?`,
			conversationID).Scan(&room.sourceID, &room.sourceType, &room.identifier, &room.providerID, &room.conversationType, &room.failure)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := time.Now()
		oldRoom, newRoom := room, room
		oldRoom.metadata, newRoom.metadata = oldRaw, newRaw
		proofChanged = !slices.Equal(roomSelfProofIDs(oldRoom, now), roomSelfProofIDs(newRoom, now))
		// A proof observed ahead of the clock is rejected until the clock
		// reaches it. Revisit the room then, even if no later write arrives.
		eligible = roomSelfProofEligibleAt(newRoom, now)
	}
	// Write the hint before the revisit time. A refresh locks hints first and
	// revisit times later, so the opposite order can deadlock on PostgreSQL.
	var err error
	switch {
	case proofChanged:
		err = markConversationPolicyActivityDirtyWith(q, conversationID)
	case decodeMembershipRecord(oldRaw) != decodeMembershipRecord(newRaw) ||
		decodeParentConversationID(oldRaw) != decodeParentConversationID(newRaw):
		err = markConversationPolicyTierDirtyWith(q, conversationID)
	}
	if err != nil || eligible.IsZero() {
		return err
	}
	return recordConversationPolicyFutureActivityWith(q, conversationID, eligible)
}

// recordConversationPolicyFutureActivityWith keeps the earliest time at which a
// room's activity inputs become eligible.
func recordConversationPolicyFutureActivityWith(q querier, conversationID int64, at time.Time) error {
	key := conversationPolicyFutureActivityPrefix + strconv.FormatInt(conversationID, 10)
	var existing string
	err := q.QueryRow(`SELECT value FROM archive_metadata WHERE key=?`, key).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if prev, parseErr := parseConversationPolicyFutureActivityTime(existing); parseErr == nil && !prev.After(at) {
			return nil
		}
	}
	_, err = q.Exec(`INSERT INTO archive_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, at.UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) markSourceConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx, sourceID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.source_id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationPolicyActivityDirtyPrefix, conversationPolicyFullDirtyValue(), sourceID)
	return err
}

func parseConversationPolicyFutureActivityTime(raw string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse conversation future activity timestamp: %w", err)
	}
	return ts.UTC(), nil
}

// scanConversationPolicyKeysWith reads the per-room archive_metadata keys with
// prefix, for every room when ids is nil or for the given rooms otherwise, and
// passes each room ID and value to fn. With deleteKeys it also deletes the
// keys it returns.
func scanConversationPolicyKeysWith(
	ctx context.Context, q accountIdentityQuerier, prefix string, ids []int64, deleteKeys bool,
	fn func(id int64, value string) error,
) error {
	scanRow := func(rows *loggedRows) error {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, prefix), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid conversation policy key %q: %w", key, err)
		}
		return fn(id, value)
	}
	statement, returning := `SELECT key, value FROM archive_metadata WHERE `, ``
	if deleteKeys {
		statement, returning = `DELETE FROM archive_metadata WHERE `, ` RETURNING key, value`
	}
	if ids == nil {
		rows, err := q.QueryContext(ctx, statement+`key LIKE ?`+returning, prefix+"%")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scanRow(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = prefix + strconv.FormatInt(id, 10)
	}
	return queryInChunksContext(ctx, q, keys, nil, statement+`key IN (%s)`+returning, scanRow)
}

// loadConversationPolicyDirtyHintsWith reads the activity hints of ids, or of
// every room when ids is nil.
func loadConversationPolicyDirtyHintsWith(
	ctx context.Context, q accountIdentityQuerier, ids []int64,
) (map[int64]activityDirtyState, error) {
	hints := make(map[int64]activityDirtyState)
	err := scanConversationPolicyKeysWith(ctx, q, conversationPolicyActivityDirtyPrefix, ids, false, func(id int64, value string) error {
		hints[id] = parseConversationPolicyActivityDirtyValue(value)
		return nil
	})
	return hints, err
}

// claimConversationPolicyActivityDirtyTx deletes and returns the activity
// hints of ids, or of every room when ids is nil. Only a caller that holds the
// exclusive policy lock and needs no history read may claim hints this way.
func claimConversationPolicyActivityDirtyTx(
	ctx context.Context, tx *loggedTx, ids []int64,
) (map[int64]activityDirtyState, error) {
	claimed := make(map[int64]activityDirtyState)
	err := scanConversationPolicyKeysWith(ctx, tx, conversationPolicyActivityDirtyPrefix, ids, true, func(id int64, value string) error {
		claimed[id] = parseConversationPolicyActivityDirtyValue(value)
		return nil
	})
	return claimed, err
}

// claimConversationPolicyDirtyValuesTx deletes each room's hint only if it
// still holds expected[id], and reports the rooms it claimed. A writer that
// replaced a hint since it was read keeps its newer hint.
func claimConversationPolicyDirtyValuesTx(
	ctx context.Context, tx *loggedTx, expected map[int64]string,
) (map[int64]bool, error) {
	claimed := make(map[int64]bool, len(expected))
	ids := slices.Sorted(maps.Keys(expected))
	// 200 pairs keep each statement at 400 bind parameters.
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
				err = fmt.Errorf("invalid claimed activity dirty key: %w", parseErr)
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

// loadConversationPolicyFutureActivityWith reads the future-activity times of
// ids, or of every room when ids is nil. An unreadable time reads as already
// due, so the next refresh recomputes the room and rewrites it.
func loadConversationPolicyFutureActivityWith(
	ctx context.Context, q accountIdentityQuerier, ids []int64,
) (map[int64]time.Time, error) {
	future := make(map[int64]time.Time)
	err := scanConversationPolicyKeysWith(ctx, q, conversationPolicyFutureActivityPrefix, ids, false, func(id int64, value string) error {
		ts, err := parseConversationPolicyFutureActivityTime(value)
		if err != nil {
			ts = time.Unix(0, 0).UTC()
		}
		future[id] = ts
		return nil
	})
	return future, err
}

// setConversationPolicyFutureActivityTx stores a room's future-activity time,
// or removes it when at is zero.
func (s *Store) setConversationPolicyFutureActivityTx(ctx context.Context, tx *loggedTx, roomID int64, at time.Time) error {
	key := conversationPolicyFutureActivityPrefix + strconv.FormatInt(roomID, 10)
	if at.IsZero() {
		_, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, key)
		return err
	}
	return s.setConversationPolicyMetadataTx(ctx, tx, key, at.UTC().Format(time.RFC3339Nano))
}

// ChatContextBlockMessages is the global-ID block size used by Beeper
// contextual chat embedding scopes.
const ChatContextBlockMessages = 32

func firstValidNullTime(times ...sql.NullTime) (time.Time, bool) {
	for _, ts := range times {
		if ts.Valid {
			return ts.Time, true
		}
	}
	return time.Time{}, false
}

func sameChatContextDay(a, b time.Time, aValid, bValid bool) bool {
	if aValid != bValid {
		return false
	}
	if !aValid {
		return true
	}
	ay, am, ad := a.UTC().Date()
	by, bm, bd := b.UTC().Date()
	return ay == by && am == bm && ad == bd
}

// scheduleConversationPolicyMoveCleanupWith revokes contextual vectors in a
// live body-bearing Beeper message's former context group whenever the message
// leaves that group (room move, UTC day change, or type change), and starts
// derived-data cleanup when any message leaves a full room for one that is not
// full. Neither room's tier changes on a move, so no transition schedules
// cleanup; revoking on every group-membership change ensures that a timestamp
// correction followed by a move before rebuild cannot leave pre-move vectors
// carrying Cold text while keeping unrelated historical groups searchable.
func scheduleConversationPolicyMoveCleanupWith(
	q querier, d Dialect, id int64, prior bodylessMessageJournalState, msg *Message,
) error {
	if !prior.found || !prior.conversationID.Valid {
		return nil
	}
	from := prior.conversationID.Int64
	to := msg.ConversationID
	movedConversation := from != to
	priorTime, hasPriorTime := firstValidNullTime(prior.sentAt, prior.receivedAt, prior.internalDate)
	newTime, hasNewTime := firstValidNullTime(msg.SentAt, msg.ReceivedAt, msg.InternalDate)
	leftChatGroup := movedConversation ||
		!sameChatContextDay(priorTime, newTime, hasPriorTime, hasNewTime) ||
		msg.MessageType != sourceTypeBeeper
	// Contextual vectors of the old group's messages can carry the changed
	// message's text only when the prior row was a live Beeper message with a
	// body in that global-ID block and UTC day (or undated) scope. When the
	// message leaves its day within the same room, also revoke the message's
	// own row because its pre-correction vector carried its former day's
	// siblings, which could move to a Cold room before rebuilding.
	var invalidated int64
	if leftChatGroup && prior.messageType.Valid && prior.messageType.String == sourceTypeBeeper && prior.hasBody && !prior.deleted {
		blockStart := int64(1)
		if id > 0 {
			blockStart = ((id - 1) / ChatContextBlockMessages * ChatContextBlockMessages) + 1
		}
		blockEnd := blockStart + ChatContextBlockMessages
		groupWhere := `conversation_id=? AND message_type='beeper' AND id>=? AND id<?`
		args := []any{from, blockStart, blockEnd}
		rawCanonicalTime := `COALESCE(sent_at, received_at, internal_date)`
		if hasPriorTime {
			day := priorTime.UTC()
			dayStart := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
			dayEnd := dayStart.Add(24 * time.Hour)
			if d.DriverName() == postgresDriverName {
				groupWhere += ` AND ` + rawCanonicalTime + ` >= ? AND ` + rawCanonicalTime + ` < ?`
				args = append(args, dayStart, dayEnd)
			} else {
				groupWhere += ` AND julianday(` + rawCanonicalTime + `) >= julianday(?) AND julianday(` + rawCanonicalTime + `) < julianday(?)`
				args = append(args, dayStart.Format("2006-01-02 15:04:05.999999999"), dayEnd.Format("2006-01-02 15:04:05.999999999"))
			}
		} else {
			groupWhere += ` AND ` + rawCanonicalTime + ` IS NULL`
		}
		where := `(` + groupWhere + `)`
		if !movedConversation && msg.MessageType == sourceTypeBeeper {
			where = `(` + groupWhere + ` OR (id=? AND message_type='beeper'))`
			args = append(args, id)
		}
		where += ` AND ` + FullMessageWhere("messages")
		res, err := q.Exec(`UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1 WHERE `+where, args...)
		if err != nil {
			return fmt.Errorf("invalidate moved message context: %w", err)
		}
		invalidated, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("count invalidated moved message context: %w", err)
		}
	}
	var leftFull, enteredFull bool
	if movedConversation {
		full := `EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND ` + FullConversationWhere("c") + `)`
		if err := q.QueryRow(`SELECT `+full+` AND NOT `+full+`, NOT `+full+` AND `+full, from, to, from, to).Scan(&leftFull, &enteredFull); err != nil {
			return fmt.Errorf("check moved message eligibility: %w", err)
		}
	}
	// A queued message that moves again wakes the cleanup consumer, which may
	// have read its room before the move.
	var queuedMessage bool
	if movedConversation {
		if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_policy_people_refresh_messages WHERE message_id=?)`, id).Scan(&queuedMessage); err != nil {
			return fmt.Errorf("check queued moved message: %w", err)
		}
	}
	if queuedMessage && !leftFull && !enteredFull && invalidated == 0 {
		_, err := q.Exec(advanceConversationPolicyCleanupSQL)
		return err
	}
	if !leftFull && !enteredFull && invalidated == 0 {
		return nil
	}
	// Advance the policy revision too. Cleanup resets discovery watermarks and
	// cursors so scan-and-fill workers rediscover sub-watermark rows cleared
	// above on the next pass; without a new revision, an in-flight worker could
	// overwrite that reset with progress from before the change and skip the
	// revoked rows until the daily backstop.
	if _, err := q.Exec(`INSERT INTO archive_metadata(key,value) VALUES (?,'1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(archive_metadata.value AS BIGINT)+1 AS TEXT)`, conversationPolicyRevisionKey); err != nil {
		return fmt.Errorf("advance policy revision for moved message: %w", err)
	}
	// A move between rooms of the same tier changes no one's eligibility, so
	// only a tier crossing refreshes people and fences enrichment.
	if leftFull || enteredFull {
		if _, err := q.Exec(`INSERT INTO conversation_policy_people_refresh_messages(message_id, policy_revision)
			SELECT ?, CAST(value AS BIGINT) FROM archive_metadata WHERE key=?
			ON CONFLICT(message_id) DO UPDATE SET policy_revision=excluded.policy_revision`, id, conversationPolicyRevisionKey); err != nil {
			return fmt.Errorf("queue moved message people refresh: %w", err)
		}
		// Fence in-flight enrichment lookups built from the message's old room,
		// as a tier change does: they check the person's revision at dispatch
		// and at result commit.
		if _, err := q.Exec(`UPDATE persons SET revision = revision + 1, updated_at = `+d.Now()+`
			WHERE id IN (SELECT person_id FROM person_fact_evidence WHERE cited_message_id = ?)
			AND `+personEnrichmentAuthorizedSQL("persons.id"), id); err != nil {
			return fmt.Errorf("fence person enrichment for moved message: %w", err)
		}
	}
	if _, err := q.Exec(advanceConversationPolicyCleanupSQL); err != nil {
		return fmt.Errorf("schedule cleanup for moved message: %w", err)
	}
	return nil
}
