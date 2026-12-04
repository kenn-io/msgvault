package store

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	conversationPolicyActivityDirtyPrefix = "conversation_policy_activity_dirty:"
	conversationPolicyActivityNextPrefix  = "conversation_policy_activity_next:"
	// conversationPolicyActivityNextBackfillKey records that every classified
	// room's future-dated activity has been captured in a next key. Archives
	// classified before next keys existed scan once for such rooms.
	conversationPolicyActivityNextBackfillKey = "conversation_policy_activity_next_backfilled"
	// maxDirtyIncrementalValueLen caps serialized incremental hints
	// ("i:<36-char-uuid>:<comma-separated-ids>") before promoting to a full scan.
	maxDirtyIncrementalValueLen = 512
)

type conversationPolicyDirtyKind uint8

const (
	conversationPolicyDirtyNone conversationPolicyDirtyKind = iota
	conversationPolicyDirtyTier
	conversationPolicyDirtyIncremental
	conversationPolicyDirtyFull
)

type conversationPolicyDirtyHint struct {
	raw        string
	kind       conversationPolicyDirtyKind
	messageIDs []int64
}

func parseConversationPolicyDirtyHint(raw string) conversationPolicyDirtyHint {
	if raw == "" {
		return conversationPolicyDirtyHint{}
	}
	if strings.HasPrefix(raw, "t:") {
		return conversationPolicyDirtyHint{raw: raw, kind: conversationPolicyDirtyTier}
	}
	if strings.HasPrefix(raw, "i:") && len(raw) >= 40 && raw[38] == ':' {
		var ids []int64
		valid := true
		for part := range strings.SplitSeq(raw[39:], ",") {
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				valid = false
				break
			}
			ids = append(ids, id)
		}
		if valid && len(ids) > 0 {
			slices.Sort(ids)
			ids = slices.Compact(ids)
			return conversationPolicyDirtyHint{
				raw:        raw,
				kind:       conversationPolicyDirtyIncremental,
				messageIDs: ids,
			}
		}
	}
	return conversationPolicyDirtyHint{raw: raw, kind: conversationPolicyDirtyFull}
}

func conversationPolicyDirtyHintValue(kind conversationPolicyDirtyKind, messageID int64) string {
	token := uuid.New().String()
	switch kind {
	case conversationPolicyDirtyTier:
		return "t:" + token
	case conversationPolicyDirtyIncremental:
		return "i:" + token + ":" + strconv.FormatInt(messageID, 10)
	default:
		return "a:" + token
	}
}

// markConversationPolicyActivityDirtyWith runs in the metadata mutation's
// transaction. An unconditional conflict update is deliberate: it waits for a
// concurrent refresh's key deletion, then leaves a fresh token after commit.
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
	value := conversationPolicyDirtyHintValue(conversationPolicyDirtyFull, 0)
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

// markConversationPolicyTierDirtyWith records a roster/membership change that
// can affect effective_tier without changing last_activity_at. It never
// downgrades a pending incremental or full activity hint, but it always
// rotates the token: a refresh that loaded the room's roster before this
// write commits must fail its token-matched claim and leave the hint pending.
func markConversationPolicyTierDirtyWith(q querier, conversationID int64) error {
	if conversationID <= 0 {
		return nil
	}
	token := uuid.New().String()
	_, err := q.Exec(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value = CASE
  WHEN archive_metadata.value LIKE 't:%' THEN excluded.value
  WHEN archive_metadata.value LIKE 'i:%'
    AND LENGTH(archive_metadata.value) >= 40
    AND SUBSTR(archive_metadata.value, 39, 1) = ':'
    THEN 'i:' || ? || SUBSTR(archive_metadata.value, 39)
  ELSE 'a:' || ?
 END`, conversationPolicyActivityDirtyPrefix, "t:"+token, conversationID, token, token)
	return err
}

// markConversationPolicyActivityIncrementalWith records a strictly additive
// message signal for one room. Concurrent writers append atomically inside
// SQL and automatically promote to a full room scan once the bounded ID list
// fills or if a full-scan hint is already pending.
func markConversationPolicyActivityIncrementalWith(q querier, conversationID, messageID int64) error {
	if conversationID <= 0 || messageID <= 0 {
		return nil
	}
	token := uuid.New().String()
	idStr := strconv.FormatInt(messageID, 10)
	initial := "i:" + token + ":" + idStr
	_, err := q.Exec(fmt.Sprintf(`INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams')
 ON CONFLICT(key) DO UPDATE SET value = CASE
  WHEN archive_metadata.value LIKE 't:%%' THEN excluded.value
  WHEN archive_metadata.value LIKE 'i:%%'
    AND LENGTH(archive_metadata.value) >= 40
    AND SUBSTR(archive_metadata.value, 39, 1) = ':'
    AND LENGTH(archive_metadata.value) < %d
    THEN 'i:' || ? || ':' || SUBSTR(archive_metadata.value, 40) || ',' || ?
  ELSE 'a:' || ?
 END`, maxDirtyIncrementalValueLen),
		conversationPolicyActivityDirtyPrefix, initial, conversationID,
		token, idStr, token)
	return err
}

func markConversationPolicyDirtyForKindWith(q querier, conversationID int64, kind conversationPolicyDirtyKind) error {
	switch kind {
	case conversationPolicyDirtyNone:
		return nil
	case conversationPolicyDirtyTier:
		return markConversationPolicyTierDirtyWith(q, conversationID)
	default:
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	}
}

func conversationMetadataDirtyKind(oldRaw, nextRaw string, now time.Time) conversationPolicyDirtyKind {
	if oldRaw == nextRaw {
		return conversationPolicyDirtyNone
	}
	if routeSelfProofChanged(oldRaw, nextRaw, now) {
		return conversationPolicyDirtyFull
	}
	if decodeMembershipRecord(oldRaw) != decodeMembershipRecord(nextRaw) {
		return conversationPolicyDirtyTier
	}
	return conversationPolicyDirtyNone
}

func routeSelfProofChanged(oldRaw, nextRaw string, now time.Time) bool {
	if !strings.Contains(oldRaw, "messaging_route") && !strings.Contains(nextRaw, "messaging_route") {
		return false
	}
	var oldMeta, nextMeta routeMetadata
	oldErr := json.Unmarshal([]byte(oldRaw), &oldMeta)
	nextErr := json.Unmarshal([]byte(nextRaw), &nextMeta)
	if oldErr != nil || nextErr != nil {
		return oldErr != nil || nextErr != nil
	}
	if (oldMeta.Route == nil) != (nextMeta.Route == nil) {
		return true
	}
	if oldMeta.Route == nil {
		return false
	}
	o, n := oldMeta.Route, nextMeta.Route
	if o.AccountID != n.AccountID ||
		o.ChatID != n.ChatID ||
		o.ProviderType != n.ProviderType ||
		o.Network != n.Network ||
		o.Failure != n.Failure ||
		o.Merged != n.Merged ||
		o.MergedIntoChatID != n.MergedIntoChatID ||
		o.SelfParticipantIDsComplete != n.SelfParticipantIDsComplete ||
		o.Truncated != n.Truncated ||
		!slices.Equal(o.SelfParticipantIDs, n.SelfParticipantIDs) {
		return true
	}
	// Routine Beeper visits refresh ObservedAt monotonically within the valid
	// window. Only a zero/non-zero flip, backward shift, or future-dated
	// timestamp can change roomSelfParticipantIDs's validity decision.
	if o.ObservedAt.IsZero() != n.ObservedAt.IsZero() {
		return true
	}
	if n.ObservedAt.Before(o.ObservedAt) {
		return true
	}
	limit := now.Add(time.Minute)
	return o.ObservedAt.After(limit) != n.ObservedAt.After(limit)
}

func (s *Store) markSourceConversationPolicyActivityDirtyTx(ctx context.Context, tx *loggedTx, sourceID int64) error {
	value := conversationPolicyDirtyHintValue(conversationPolicyDirtyFull, 0)
	_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.source_id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationPolicyActivityDirtyPrefix, value, sourceID)
	return err
}

func (s *Store) refreshConversationPolicySelfFingerprintIfPresentTx(ctx context.Context, tx *loggedTx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key='conversation_policy_self_attribution_fingerprint')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	fingerprint, err := s.conversationPolicySelfFingerprintTx(ctx, tx)
	if err != nil {
		return err
	}
	return s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint)
}

// markConversationPolicyDirtyForParticipantIdentifierTx marks chat sources
// whose self attribution depends on (identifierType, identifierValue).
func (s *Store) markConversationPolicyDirtyForParticipantIdentifierTx(
	ctx context.Context, tx *loggedTx, identifierType, identifierValue string,
) error {
	var sourceIDs []int64
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT src.id FROM sources src
		WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
		  AND (
		    EXISTS (
		      SELECT 1 FROM account_identities ai
		      WHERE ai.source_id = src.id
		        AND `+ownerIdentifierMatch("?", "?", "ai.address", "")+`
		    )
		    OR (src.source_type IN ('slack','slackdump') AND ? = 'slack' AND src.identifier = ?)
		  )
		ORDER BY src.id`,
		identifierType, identifierValue, identifierType, identifierValue,
		identifierType, identifierValue,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sourceID int64
		if err = rows.Scan(&sourceID); err != nil {
			break
		}
		sourceIDs = append(sourceIDs, sourceID)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, sourceID := range sourceIDs {
		if err := s.markSourceConversationPolicyActivityDirtyTx(ctx, tx, sourceID); err != nil {
			return err
		}
	}
	if identifierType == sourceTypeSlack && len(sourceIDs) > 0 {
		// Keep the stored self-attribution fingerprint current for Slack
		// owner-mapping writes so a later ConfigureConversationPolicy does not
		// falsely rescan unrelated sources while the dirty hints above ensure
		// this Slack source's rooms are recomputed.
		if err := s.refreshConversationPolicySelfFingerprintIfPresentTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// markConversationPolicyDirtyForParticipantTx marks chat sources whose owner
// attribution references participantID (via confirmed account identities or
// Slack source identifier bindings) after a participant merge.
func (s *Store) markConversationPolicyDirtyForParticipantTx(ctx context.Context, tx *loggedTx, participantID int64) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT src.id, src.source_type FROM sources src
		WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
		  AND (
		    EXISTS (
		      SELECT 1 FROM account_identities ai
		      JOIN participants p ON p.id = ?
		      WHERE ai.source_id = src.id AND `+ownerEmailMatch("p.email_address", "ai.address")+`
		    )
		    OR EXISTS (
		      SELECT 1 FROM account_identities ai
		      JOIN participant_identifiers pi ON pi.participant_id = ?
		      WHERE ai.source_id = src.id
		        AND `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail)+`
		    )
		    OR (
		      src.source_type IN ('slack','slackdump')
		      AND EXISTS (
		        SELECT 1 FROM participant_identifiers pi
		        WHERE pi.participant_id = ? AND pi.identifier_type = 'slack' AND pi.identifier_value = src.identifier
		      )
		    )
		  )
		ORDER BY src.id`, participantID, participantID, participantID)
	if err != nil {
		return err
	}
	var sourceIDs []int64
	hasSlack := false
	for rows.Next() {
		var sourceID int64
		var sourceType string
		if err = rows.Scan(&sourceID, &sourceType); err != nil {
			break
		}
		sourceIDs = append(sourceIDs, sourceID)
		if sourceType == sourceTypeSlack || sourceType == sourceTypeSlackdump {
			hasSlack = true
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, sourceID := range sourceIDs {
		if err := s.markSourceConversationPolicyActivityDirtyTx(ctx, tx, sourceID); err != nil {
			return err
		}
	}
	if hasSlack {
		if err := s.refreshConversationPolicySelfFingerprintIfPresentTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// dropDeletedConversationPolicyKeysTx removes the dirty and next keys of rooms
// that no longer exist. A leaked next key would keep refreshes due forever,
// and SQLite can reuse a deleted room's ID for a new room.
func (s *Store) dropDeletedConversationPolicyKeysTx(ctx context.Context, tx *loggedTx, rooms []int64) error {
	rooms = slices.Clone(rooms)
	slices.Sort(rooms)
	rooms = slices.Compact(rooms)
	for start := 0; start < len(rooms); start += 250 {
		chunk := rooms[start:min(start+250, len(rooms))]
		existing := make(map[int64]bool, len(chunk))
		marks, args := sortedIDPlaceholders(chunk)
		if len(args) == 0 {
			continue
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM conversations WHERE id IN (`+marks+`)`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				break
			}
			existing[id] = true
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		var keys []any
		for _, id := range chunk {
			if existing[id] {
				continue
			}
			suffix := strconv.FormatInt(id, 10)
			keys = append(keys, conversationPolicyActivityDirtyPrefix+suffix, conversationPolicyActivityNextPrefix+suffix)
		}
		if len(keys) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key IN (`+sqlPlaceholders(len(keys))+`)`, keys...); err != nil {
			return err
		}
	}
	return nil
}
