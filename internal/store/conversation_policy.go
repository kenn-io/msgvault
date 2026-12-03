package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

const conversationPolicyRevisionKey = "conversation_policy_revision"

// ConversationPolicy is a source-qualified archived room and its live policy.
// EffectiveTier is the current authoritative eligibility tier.
type ConversationPolicy struct {
	ConversationID   int64                   `json:"conversation_id"`
	SourceID         int64                   `json:"source_id"`
	SourceType       string                  `json:"source_type"`
	SourceIdentifier string                  `json:"source_identifier"`
	ProviderID       string                  `json:"provider_id"`
	Participants     int                     `json:"participants"`
	KnownSize        bool                    `json:"known_size"`
	EffectiveTier    conversationpolicy.Tier `json:"effective_tier"`
	Override         conversationpolicy.Tier `json:"override,omitempty"`
	LastActivity     time.Time               `json:"last_activity,omitzero"`
}

// ListConversationPolicies uses the same roster decoder and participant-count
// resolution as media policy, including Discord's observed lower bound.
func (s *Store) ListConversationPolicies(ctx context.Context) ([]ConversationPolicy, error) {
	scope, args := sourceScopeClause(ctx, "c.source_id")
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT c.id,c.source_id,src.source_type,src.identifier,
 COALESCE(c.source_conversation_id,''),COALESCE(c.participant_count,0),
 (SELECT COUNT(DISTINCT cp.participant_id) FROM conversation_participants cp WHERE cp.conversation_id=c.id),
 COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(p.effective_tier,CASE WHEN src.source_type IN ('beeper','slack','slackdump','discord','teams') THEN 'cold' ELSE 'full' END),COALESCE(p.override_tier,''),p.last_activity_at
 FROM conversations c JOIN sources src ON src.id=c.source_id
 LEFT JOIN conversation_policy p ON p.conversation_id=c.id WHERE 1=1`+scope+` ORDER BY c.id`), args...)
	if err != nil {
		return nil, fmt.Errorf("list conversation policies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []ConversationPolicy{}
	for rows.Next() {
		var row ConversationPolicy
		var observed int
		var metadata string
		var activity nullableTimestamp
		if err := rows.Scan(&row.ConversationID, &row.SourceID, &row.SourceType, &row.SourceIdentifier, &row.ProviderID, &row.Participants, &observed, &metadata, &row.EffectiveTier, &row.Override, &activity); err != nil {
			return nil, fmt.Errorf("scan conversation policy: %w", err)
		}
		record := decodeMembershipRecord(metadata)
		row.KnownSize = record.counted && !record.unknown && !record.repairPending && record.memberCount >= 0
		row.Participants = attachmentPolicyParticipantCount(row.SourceType, max(row.Participants, observed), metadata)
		// Corrupt negative metadata is unresolved, never a small-room admission.
		row.Participants = max(0, row.Participants)
		if activity.Valid {
			row.LastActivity = activity.Time
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// ConversationPolicyRevision changes atomically with saved policy settings.
func (s *Store) ConversationPolicyRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key=?`), conversationPolicyRevisionKey).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return revision, err
}

// conversationPolicyRevisionWith reads the policy revision on q, or 0 before
// the first bump.
func conversationPolicyRevisionWith(ctx context.Context, q contextStatementQuerier) (int64, error) {
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&revision)
	return revision, err
}

// InvalidateConversationPolicyWorkTx advances the policy revision inside the
// caller's transaction. Cleanup calls it in the transaction that resets
// discovery progress: a worker that captured work before then would
// otherwise pass the revision check and write its older progress over the
// reset, skipping newly eligible messages until a backstop.
func (s *Store) InvalidateConversationPolicyWorkTx(ctx context.Context, tx ConversationPolicyTx) error {
	return s.bumpConversationPolicyRevision(ctx, tx)
}
func (s *Store) bumpConversationPolicyRevision(ctx context.Context, tx contextStatementQuerier) error {
	_, err := tx.ExecContext(ctx, s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES (?,'1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(archive_metadata.value AS BIGINT)+1 AS TEXT)`), conversationPolicyRevisionKey)
	return err
}

// SetConversationPolicyOverride saves full/cold or resets with the empty tier.
// Stub/skip are rejected until explicit retention and purge support is present.
// Effective state, invalidations and cleanup intent commit with the override.
func (s *Store) SetConversationPolicyOverride(ctx context.Context, sourceID int64, providerID string, tier conversationpolicy.Tier) error {
	if tier != "" {
		if _, err := conversationpolicy.ParseTier(string(tier)); err != nil {
			return err
		}
		if tier == conversationpolicy.Stub || tier == conversationpolicy.Skip {
			return fmt.Errorf("tier %s requires retention/purge support, which is not enabled", tier)
		}
	}
	now := time.Now()
	if tier == "" && writableSnapshot(ctx, s.db.DB) == nil {
		return s.clearConversationPolicyOverrideTwoPhase(ctx, sourceID, providerID, now)
	}
	return s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		id, sourceType, changed, err := s.saveConversationPolicyOverrideTx(ctx, tx, sourceID, providerID, tier)
		if err != nil || !changed {
			return err
		}
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		childIDs, err := s.conversationPolicyChildIDsTx(ctx, tx, sourceID, providerID)
		if err != nil {
			return err
		}
		ids := append([]int64{id}, childIDs...)
		// An override decides the tier without activity, so setting one never
		// reads history; pending hints stay for the next refresh.
		plan := conversationPolicyRefreshPlan{ids: ids, settingsChanged: true, tierOnly: tier != ""}
		if tier == "" && conversationpolicy.Supported(sourceType) {
			// A caller-owned transaction cannot read a snapshot outside this
			// lock, so it applies pending activity here.
			if plan.dirtyHints, err = claimConversationPolicyActivityDirtyTx(ctx, tx, ids); err != nil {
				return err
			}
		}
		_, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, plan)
		return err
	})
}

// saveConversationPolicyOverrideTx stores tier as the room's override and
// reports whether it changed. A chat room without a row is excluded; it is
// recorded with that prior tier, so the refresh sees an inclusion and replays
// activity. Such a room has no saved activity yet, so it is marked for a full
// recompute that a later refresh runs outside the policy lock.
func (s *Store) saveConversationPolicyOverrideTx(
	ctx context.Context, tx *loggedTx, sourceID int64, providerID string, tier conversationpolicy.Tier,
) (int64, string, bool, error) {
	id, sourceType, current, hadRow, err := s.conversationPolicyOverrideRoomTx(ctx, tx, sourceID, providerID)
	if err != nil {
		return 0, "", false, err
	}
	if current == string(tier) {
		return id, sourceType, false, nil
	}
	var value any
	if tier != "" {
		value = string(tier)
	}
	previous := conversationpolicy.Full
	if conversationpolicy.Supported(sourceType) {
		previous = conversationpolicy.Cold
	}
	_, err = tx.ExecContext(ctx, s.Rebind(`INSERT INTO conversation_policy(conversation_id,override_tier,effective_tier) VALUES(?,?,?)
   ON CONFLICT(conversation_id) DO UPDATE SET override_tier=excluded.override_tier`), id, value, string(previous))
	if err != nil {
		return 0, "", false, fmt.Errorf("save conversation override: %w", err)
	}
	if !hadRow {
		if err := markConversationPolicyActivityDirtyWith(boundQuerier{ctx: ctx, q: tx}, id); err != nil {
			return 0, "", false, err
		}
	}
	return id, sourceType, true, nil
}

// conversationPolicyOverrideRoomTx finds the room an override names, its
// source type and current override, and whether it has a policy row.
func (s *Store) conversationPolicyOverrideRoomTx(
	ctx context.Context, tx *loggedTx, sourceID int64, providerID string,
) (id int64, sourceType, override string, hasRow bool, err error) {
	scope, scopeArgs := sourceScopeClause(ctx, "c.source_id")
	err = tx.QueryRowContext(ctx, s.Rebind(`SELECT c.id, src.source_type FROM conversations c JOIN sources src ON src.id=c.source_id WHERE c.source_id=? AND c.source_conversation_id=?`+scope), append([]any{sourceID, providerID}, scopeArgs...)...).Scan(&id, &sourceType)
	if err != nil {
		return 0, "", "", false, fmt.Errorf("find policy conversation: %w", err)
	}
	var current sql.NullString
	err = tx.QueryRowContext(ctx, s.Rebind(`SELECT override_tier FROM conversation_policy WHERE conversation_id=?`), id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return id, sourceType, "", false, nil
	}
	if err != nil {
		return 0, "", "", false, err
	}
	return id, sourceType, current.String, true, nil
}

// clearConversationPolicyOverrideTwoPhase applies the room's pending activity
// from a read snapshot, then clears the override under the exclusive lock.
func (s *Store) clearConversationPolicyOverrideTwoPhase(ctx context.Context, sourceID int64, providerID string, now time.Time) error {
	var targetID int64
	var targetChildIDs []int64
	var snap policyRefreshSnapshot
	var noop bool
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var current string
		var err error
		targetID, _, current, _, err = s.conversationPolicyOverrideRoomTx(ctx, tx, sourceID, providerID)
		if err != nil {
			return err
		}
		if current == "" {
			noop = true
			return nil
		}
		targetChildIDs, err = s.conversationPolicyChildIDsTx(ctx, tx, sourceID, providerID)
		if err != nil {
			return err
		}
		targetIDs := append([]int64{targetID}, targetChildIDs...)
		snap.settings, snap.settingsRaw, err = s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		snap.attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, tx)
		if err != nil {
			return err
		}
		snap.dirtyHints, err = loadConversationPolicyDirtyHintsWith(ctx, tx, targetIDs)
		if err != nil {
			return err
		}
		return s.preparePolicySnapshotWith(ctx, tx, targetIDs, snap.settings, now, true, false, &snap)
	})
	if err != nil || noop {
		return err
	}

	var skipped []int64
	err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		id, _, changed, err := s.saveConversationPolicyOverrideTx(ctx, tx, sourceID, providerID, "")
		if err != nil || !changed {
			return err
		}
		childIDs, err := s.conversationPolicyChildIDsTx(ctx, tx, sourceID, providerID)
		if err != nil {
			return err
		}
		commitIDs := append([]int64{id}, childIDs...)
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		attribution, _, _, err := s.readPolicyAttributionMetaWith(ctx, tx)
		if err != nil {
			return err
		}
		_, skipped, err = s.commitPolicySnapshotTx(ctx, tx, commitIDs, settings, now, true, false, &snap, id != targetID || !slices.Equal(childIDs, targetChildIDs) || attribution != snap.attribution, false)
		return err
	})
	if err != nil || len(skipped) == 0 {
		return err
	}
	_, err = s.refreshConversationPolicy(ctx, skipped, now)
	return err
}

func (s *Store) conversationPolicyChildIDsTx(
	ctx context.Context, tx *loggedTx, sourceID int64, parentProviderID string,
) ([]int64, error) {
	parentExpr := `c.metadata ->> 'parent_conversation_id'`
	if !s.IsPostgreSQL() {
		parentExpr = `CASE WHEN json_valid(c.metadata) THEN c.metadata ->> 'parent_conversation_id' END`
	}
	rows, err := tx.QueryContext(ctx, s.Rebind(
		`SELECT c.id FROM conversations c WHERE c.source_id = ? AND c.metadata IS NOT NULL AND `+parentExpr+` = ? ORDER BY c.id`,
	), sourceID, parentProviderID)
	if err != nil {
		return nil, fmt.Errorf("find child policy conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan child policy conversation: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
