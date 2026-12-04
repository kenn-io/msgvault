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

// conversationPolicyFullDirtyHint returns a new full-recompute hint value.
// Each write gets a fresh token so a refresh that read an older hint cannot
// delete this one.
func conversationPolicyFullDirtyHint() string {
	return "a:" + uuid.New().String()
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
	value := conversationPolicyFullDirtyHint()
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
	value := conversationPolicyFullDirtyHint()
	_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value)
 SELECT ? || CAST(c.id AS TEXT),? FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE c.source_id=? AND src.source_type IN ('beeper','slack','slackdump','discord','teams') ORDER BY c.id
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationPolicyActivityDirtyPrefix, value, sourceID)
	return err
}

// conversationPolicySelfFingerprintCurrentTx reports whether the stored
// self-attribution fingerprint matches the archive's current self
// attribution. Writers that change that attribution check it before the
// write: a stored fingerprint that already differs records earlier changes
// whose rooms the next configure still has to recompute, so advancing it past
// this write would acknowledge them unapplied.
func (s *Store) conversationPolicySelfFingerprintCurrentTx(ctx context.Context, tx *loggedTx) (bool, error) {
	var stored string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='conversation_policy_self_attribution_fingerprint'`).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	current, err := s.conversationPolicySelfFingerprintWith(ctx, tx)
	if err != nil {
		return false, err
	}
	return stored == current, nil
}

// advanceConversationPolicySelfFingerprintTx records the self attribution after
// a write whose affected rooms already carry full dirty hints, so a later
// configure does not rescan unrelated sources. wasCurrent is
// conversationPolicySelfFingerprintCurrentTx from before the write.
func (s *Store) advanceConversationPolicySelfFingerprintTx(ctx context.Context, tx *loggedTx, wasCurrent bool) error {
	if !wasCurrent {
		return nil
	}
	fingerprint, err := s.conversationPolicySelfFingerprintWith(ctx, tx)
	if err != nil {
		return err
	}
	return s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint)
}

// conversationPolicyOwnerChange is what a write to owner attribution (a
// participant identifier or a participant merge) must invalidate, captured
// before the write.
type conversationPolicyOwnerChange struct {
	sourceIDs []int64
	// roomIDs are rooms whose own room-scoped self proof names an affected
	// participant; they need a full recompute even when their source does not.
	roomIDs []int64
	// slack reports that a Slack owner mapping changed, which lets the write
	// advance the stored self-attribution fingerprint when it was current.
	slack              bool
	fingerprintCurrent bool
}

// beginConversationPolicyIdentifierChangeTx finds the chat sources whose self
// attribution depends on (identifierType, value) for each value. None of those
// matches read participant_identifiers, so the identifier write cannot change
// them. A Slack owner mapping also decides whether the write may advance the
// stored self-attribution fingerprint.
func (s *Store) beginConversationPolicyIdentifierChangeTx(
	ctx context.Context, tx *loggedTx, identifierType string, values ...string,
) (conversationPolicyOwnerChange, error) {
	var change conversationPolicyOwnerChange
	for _, value := range values {
		rows, err := tx.QueryContext(ctx, `
			SELECT src.id FROM sources src
			WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
			  AND (
			    EXISTS (
			      SELECT 1 FROM account_identities ai
			      WHERE ai.source_id = src.id
			        AND `+ownerIdentifierMatch("?", "?", "ai.address", "")+`
			    )
			    OR (src.source_type IN ('slack','slackdump') AND ? = 'slack' AND src.identifier = ?)
			  )`,
			identifierType, value, identifierType, value,
			identifierType, value,
		)
		if err != nil {
			return change, err
		}
		for rows.Next() {
			var sourceID int64
			if err = rows.Scan(&sourceID); err != nil {
				break
			}
			change.sourceIDs = append(change.sourceIDs, sourceID)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return change, err
		}
	}
	change.slack = identifierType == sourceTypeSlack && len(change.sourceIDs) > 0
	if change.slack {
		current, err := s.conversationPolicySelfFingerprintCurrentTx(ctx, tx)
		if err != nil {
			return change, err
		}
		change.fingerprintCurrent = current
	}
	return change, nil
}

// finishConversationPolicyOwnerChangeTx marks the captured sources for full
// recompute after the write.
func (s *Store) finishConversationPolicyOwnerChangeTx(
	ctx context.Context, tx *loggedTx, change conversationPolicyOwnerChange,
) error {
	slices.Sort(change.sourceIDs)
	change.sourceIDs = slices.Compact(change.sourceIDs)
	for _, sourceID := range change.sourceIDs {
		if err := s.markSourceConversationPolicyActivityDirtyTx(ctx, tx, sourceID); err != nil {
			return err
		}
	}
	if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, change.roomIDs); err != nil {
		return err
	}
	return s.advanceConversationPolicySelfFingerprintTx(ctx, tx, change.slack && change.fingerprintCurrent)
}

// conversationPolicyParticipantOwnerSourcesTx adds to change the chat sources
// whose owner attribution references participantID (via confirmed account
// identities or Slack source identifier bindings).
func (s *Store) conversationPolicyParticipantOwnerSourcesTx(
	ctx context.Context, tx *loggedTx, participantID int64, change *conversationPolicyOwnerChange,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT src.id, src.source_type FROM sources src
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
		`, participantID, participantID, participantID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sourceID int64
		var sourceType string
		if err = rows.Scan(&sourceID, &sourceType); err != nil {
			break
		}
		change.sourceIDs = append(change.sourceIDs, sourceID)
		if sourceType == sourceTypeSlack || sourceType == sourceTypeSlackdump {
			change.slack = true
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	return err
}

// beginConversationPolicyParticipantMergeTx captures, before a merge, the
// sources whose owner attribution references either participant. The merge
// can drop the absorbed participant's references (an email that becomes an
// alias of a survivor with another primary email stops matching), so the
// survivor's sources after the merge are not enough.
func (s *Store) beginConversationPolicyParticipantMergeTx(
	ctx context.Context, tx *loggedTx, oldID, newID int64,
) (conversationPolicyOwnerChange, error) {
	var change conversationPolicyOwnerChange
	for _, participantID := range []int64{oldID, newID} {
		if err := s.conversationPolicyParticipantOwnerSourcesTx(ctx, tx, participantID, &change); err != nil {
			return change, err
		}
	}
	rooms, err := s.beeperSelfProofRoomsTx(ctx, tx, oldID, newID)
	if err != nil {
		return change, err
	}
	change.roomIDs = rooms
	current, err := s.conversationPolicySelfFingerprintCurrentTx(ctx, tx)
	if err != nil {
		return change, err
	}
	change.fingerprintCurrent = current
	return change, nil
}

// beeperSelfProofRoomsTx returns the Beeper rooms whose route evidence names
// either participant as the archive owner. A merge moves mentions between
// those IDs, which changes the room's own activity without touching its
// source's owner attribution.
func (s *Store) beeperSelfProofRoomsTx(ctx context.Context, tx *loggedTx, a, b int64) ([]int64, error) {
	names := `EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(c.metadata) THEN c.metadata ELSE '{}' END, '$.messaging_route.self_participant_ids') self WHERE self.value IN (?, ?))`
	if s.IsPostgreSQL() {
		names = `(c.metadata->'messaging_route'->'self_participant_ids' @> jsonb_build_array(CAST(? AS BIGINT))
		  OR c.metadata->'messaging_route'->'self_participant_ids' @> jsonb_build_array(CAST(? AS BIGINT)))`
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id FROM conversations c JOIN sources src ON src.id = c.source_id
		WHERE src.source_type = 'beeper' AND `+names, a, b)
	if err != nil {
		return nil, fmt.Errorf("find beeper rooms with self proof for merged participants: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// finishConversationPolicyParticipantMergeTx adds the survivor's sources after
// the merge and marks every captured source for full recompute.
func (s *Store) finishConversationPolicyParticipantMergeTx(
	ctx context.Context, tx *loggedTx, newID int64, change conversationPolicyOwnerChange,
) error {
	if err := s.conversationPolicyParticipantOwnerSourcesTx(ctx, tx, newID, &change); err != nil {
		return err
	}
	return s.finishConversationPolicyOwnerChangeTx(ctx, tx, change)
}

// dropDeletedConversationPolicyKeysTx removes the dirty and next keys of rooms
// that no longer exist. A leaked next key would keep refreshes due forever,
// and SQLite can reuse a deleted room's ID for a new room.
func (s *Store) dropDeletedConversationPolicyKeysTx(ctx context.Context, tx *loggedTx, rooms []int64) error {
	existing := make(map[int64]bool, len(rooms))
	if err := queryInChunksContext(ctx, tx, rooms, nil, `SELECT id FROM conversations WHERE id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		existing[id] = true
		return nil
	}); err != nil {
		return err
	}
	var keys []string
	for _, id := range rooms {
		if existing[id] {
			continue
		}
		suffix := strconv.FormatInt(id, 10)
		keys = append(keys, conversationPolicyActivityDirtyPrefix+suffix, conversationPolicyActivityNextPrefix+suffix)
	}
	return execInChunksContext(ctx, tx, keys, nil, `DELETE FROM archive_metadata WHERE key IN (%s)`)
}
