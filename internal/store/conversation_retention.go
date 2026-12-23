package store

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

func (s *Store) ConversationTier(ctx context.Context, id int64) (conversationpolicy.Tier, error) {
	var tier conversationpolicy.Tier
	err := s.db.QueryRowContext(ctx, `SELECT effective_tier FROM conversation_policy WHERE conversation_id=?`, id).Scan(&tier)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationpolicy.Full, nil
	}
	return tier, err
}

// StoredMessageOwnership maps stored provider IDs to ownership. Scope even
// legacy, unqualified Teams IDs to the room that supplied them.
func (s *Store) StoredMessageOwnership(ctx context.Context, sourceID, room int64, ids []string, teamsOwner string) (map[string]bool, error) {
	result := make(map[string]bool)
	err := queryInChunksContext(ctx, s.db, ids, []any{teamsOwner, teamsOwner, sourceID, room},
		`SELECT source_message_id, COALESCE(source_is_from_me,FALSE) OR (?<>'' AND EXISTS (
 SELECT 1 FROM participant_identifiers pi WHERE pi.participant_id=m.sender_id AND pi.identifier_type='teams' AND pi.identifier_value=?))
 FROM messages m WHERE source_id=? AND conversation_id=? AND source_message_id IN (%s)`,
		func(rows *loggedRows) error {
			var id string
			var own bool
			if err := rows.Scan(&id, &own); err != nil {
				return err
			}
			result[id] = own
			return nil
		})
	return result, err
}
