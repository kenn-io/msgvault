package store

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

// conversationOverridesTx returns the tier that the user chose for each room, in
// the archive or in the configuration. Rooms without a choice are left out.
func (s *Store) conversationOverridesTx(ctx context.Context, tx *loggedTx, rooms []int64) (map[int64]conversationpolicy.Tier, error) {
	overrides := make(map[int64]conversationpolicy.Tier)
	if len(rooms) == 0 {
		return overrides, nil
	}
	settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, rooms)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		if tier := candidate.explicitOverride(settings); tier != "" {
			overrides[candidate.row.ConversationID] = tier
		}
	}
	return overrides, nil
}

// exclusionRank orders tiers by how little of a room they archive.
var exclusionRank = map[conversationpolicy.Tier]int{conversationpolicy.Cold: 1, conversationpolicy.Stub: 2, conversationpolicy.Skip: 3}

// carryConversationOverrideTx keeps the user's choice when the messages of one
// room move into another, or when a room gets a new provider ID. The result is as
// excluded as the more excluded room. The caller refreshes the policy.
func (s *Store) carryConversationOverrideTx(
	ctx context.Context, tx *loggedTx, overrides map[int64]conversationpolicy.Tier, from, into int64,
) error {
	tier := overrides[from]
	if tier == "" || from != into && exclusionRank[tier] <= exclusionRank[overrides[into]] {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id, override_tier) VALUES (?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET override_tier = excluded.override_tier`, into, string(tier)); err != nil {
		return fmt.Errorf("keep conversation override: %w", err)
	}
	overrides[into] = tier
	return nil
}
