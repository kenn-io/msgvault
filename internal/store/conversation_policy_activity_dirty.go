package store

import (
	"context"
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
	conversationPolicyActivityDirtyFull        = "full"
	conversationPolicyActivityDirtyTier        = "tier"
	conversationPolicyActivityDirtySincePrefix = "since:"
	conversationPolicyFutureActivityPrefix     = "conversation_policy_future_activity:"
)

type activityDirtyKind uint8

const (
	activityDirtyNone activityDirtyKind = iota
	activityDirtyTier
	activityDirtySince
	activityDirtyFull
)

type activityDirtyState struct {
	kind    activityDirtyKind
	sinceID int64
}

func parseConversationPolicyActivityDirtyValue(raw string) activityDirtyState {
	switch {
	case raw == conversationPolicyActivityDirtyTier:
		return activityDirtyState{kind: activityDirtyTier}
	case strings.HasPrefix(raw, conversationPolicyActivityDirtySincePrefix):
		id, err := strconv.ParseInt(strings.TrimPrefix(raw, conversationPolicyActivityDirtySincePrefix), 10, 64)
		if err == nil && id > 0 {
			return activityDirtyState{kind: activityDirtySince, sinceID: id}
		}
		return activityDirtyState{kind: activityDirtyFull}
	default:
		// Legacy "1", explicit "full", or any unrecognized value forces a full recompute.
		return activityDirtyState{kind: activityDirtyFull}
	}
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
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := []any{conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyFull}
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
// without requesting a historical message scan. Existing activity hints
// ('since:<id>' or 'full') are preserved.
func markConversationPolicyTierDirtyWith(q querier, conversationID int64) error {
	if conversationID <= 0 {
		return nil
	}
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN archive_metadata.value=? THEN excluded.value
   ELSE archive_metadata.value
 END`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyTier, conversationID, conversationPolicyActivityDirtyTier)
	return err
}

// markConversationPolicyActivitySinceWith records an additive-only new message
// insert. Concurrent or earlier full-recompute hints are preserved; earlier
// incremental hints keep the lowest message ID.
func markConversationPolicyActivitySinceWith(q querier, conversationID, messageID int64) error {
	if conversationID <= 0 {
		return nil
	}
	if messageID <= 0 {
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	}
	sinceVal := conversationPolicyActivityDirtySincePrefix + strconv.FormatInt(messageID, 10)
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN archive_metadata.value=? THEN excluded.value
   WHEN archive_metadata.value LIKE 'since:%' THEN CASE
     WHEN CAST(SUBSTR(archive_metadata.value, 7) AS BIGINT) <= ? THEN archive_metadata.value
     ELSE excluded.value
   END
   ELSE ?
 END`, conversationPolicyActivityDirtyPrefix, sinceVal, conversationID, conversationPolicyActivityDirtyTier, messageID, conversationPolicyActivityDirtyFull)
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
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value=CASE
   WHEN archive_metadata.value LIKE 'since:%' THEN CASE
     WHEN CAST(SUBSTR(archive_metadata.value, 7) AS BIGINT) <= ? THEN archive_metadata.value
     ELSE excluded.value
   END
   ELSE excluded.value
 END`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyFull, conversationID, messageID)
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
	case decodeMembershipRecord(oldRaw) != decodeMembershipRecord(newRaw):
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
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyFull, sourceID)
	return err
}

func parseConversationPolicyFutureActivityTime(raw string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse conversation future activity timestamp: %w", err)
	}
	return ts.UTC(), nil
}
