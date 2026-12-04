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

func (a activityDirtyState) merge(b activityDirtyState) activityDirtyState {
	if a.kind == activityDirtyFull || b.kind == activityDirtyFull {
		return activityDirtyState{kind: activityDirtyFull}
	}
	if a.kind == activityDirtySince && b.kind == activityDirtySince {
		return activityDirtyState{kind: activityDirtySince, sinceID: min(a.sinceID, b.sinceID)}
	}
	if a.kind == activityDirtySince {
		return a
	}
	if b.kind == activityDirtySince {
		return b
	}
	if a.kind == activityDirtyTier || b.kind == activityDirtyTier {
		return activityDirtyState{kind: activityDirtyTier}
	}
	return activityDirtyState{}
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
   WHEN archive_metadata.value LIKE 'since:%'
    AND CAST(SUBSTR(archive_metadata.value, 7) AS BIGINT) <= ?
   THEN archive_metadata.value
   WHEN archive_metadata.value LIKE 'since:%'
   THEN excluded.value
   ELSE ?
 END`, conversationPolicyActivityDirtyPrefix, sinceVal, conversationID, conversationPolicyActivityDirtyTier, messageID, conversationPolicyActivityDirtyFull)
	return err
}

// markConversationPolicyMessageMutationDirtyWith records an additive recipient
// or initial reply link on messageID. If the room already has an active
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
   WHEN archive_metadata.value LIKE 'since:%'
    AND CAST(SUBSTR(archive_metadata.value, 7) AS BIGINT) <= ?
   THEN archive_metadata.value
   ELSE excluded.value
 END`, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyFull, conversationID, messageID)
	return err
}

func markMessageConversationPolicyMutationDirtyWith(q querier, messageID int64) error {
	var room sql.NullInt64
	err := q.QueryRow(`SELECT conversation_id FROM messages WHERE id=?`, messageID).Scan(&room)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return markConversationPolicyMessageMutationDirtyWith(q, room.Int64, messageID)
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
	if e == nil {
		return false
	}
	for _, id := range e.SelfParticipantIDs {
		if id > 0 {
			return true
		}
	}
	return false
}

func normalizedRouteSelfIDs(ids []int64) []int64 {
	var out []int64
	for _, id := range ids {
		if id > 0 {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// conversationMetadataPolicyChanged classifies whether a conversation metadata
// write changed roster/tier inputs, Beeper activity self-proof inputs, or
// neither (for example, advancing ObservedAt on an unchanged valid proof).
func conversationMetadataPolicyChanged(oldRaw, newRaw string) (tierChanged, proofChanged bool) {
	tierChanged = decodeMembershipRecord(oldRaw) != decodeMembershipRecord(newRaw)
	oldRoute := decodeRouteActivityProof(oldRaw)
	newRoute := decodeRouteActivityProof(newRaw)
	oldSelf := routeHasSelfProof(oldRoute)
	newSelf := routeHasSelfProof(newRoute)
	if !oldSelf && !newSelf {
		return tierChanged, false
	}
	if oldRoute == nil || newRoute == nil {
		return tierChanged, true
	}
	if oldRoute.AccountID != newRoute.AccountID ||
		oldRoute.ChatID != newRoute.ChatID ||
		oldRoute.Network != newRoute.Network ||
		oldRoute.Failure != newRoute.Failure ||
		oldRoute.Merged != newRoute.Merged ||
		oldRoute.SelfParticipantIDsComplete != newRoute.SelfParticipantIDsComplete ||
		oldRoute.Truncated != newRoute.Truncated ||
		!slices.Equal(normalizedRouteSelfIDs(oldRoute.SelfParticipantIDs), normalizedRouteSelfIDs(newRoute.SelfParticipantIDs)) {
		return tierChanged, true
	}
	if oldRoute.ObservedAt.IsZero() != newRoute.ObservedAt.IsZero() {
		return tierChanged, true
	}
	if oldRoute.ObservedAt.IsZero() {
		return tierChanged, false
	}
	if newRoute.ObservedAt.Before(oldRoute.ObservedAt) || newRoute.ObservedAt.After(time.Now().Add(time.Minute)) {
		return tierChanged, true
	}
	return tierChanged, false
}

func markConversationPolicyMetadataDirtyWith(q querier, conversationID int64, oldRaw, newRaw string) error {
	tierChanged, proofChanged := conversationMetadataPolicyChanged(oldRaw, newRaw)
	if proofChanged {
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	}
	if tierChanged {
		return markConversationPolicyTierDirtyWith(q, conversationID)
	}
	return nil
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
