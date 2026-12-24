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

// ConversationOwnerIDs includes confirmed source identities and the provider
// identifiers attached to participants those identities resolve to.
func (s *Store) ConversationOwnerIDs(ctx context.Context, sourceID int64, provider string) (map[string]bool, error) {
	identities, err := s.ListAccountIdentitiesContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]bool)
	addresses := make([]string, 0, len(identities))
	for _, identity := range identities {
		addresses = append(addresses, identity.Address)
		owners[identity.Address] = true
	}
	participants, err := participantIDsForAddressesContext(ctx, s.db, addresses)
	if err != nil {
		return nil, err
	}
	err = queryInChunksContext(ctx, s.db, participants, []any{provider},
		`SELECT identifier_value FROM participant_identifiers WHERE identifier_type=? AND participant_id IN (%s)`,
		func(rows *loggedRows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			owners[id] = true
			return nil
		})
	return owners, err
}

// StoredMessageOwnership maps stored provider IDs to ownership. Scope even
// legacy, unqualified Teams IDs to the room that supplied them.
func (s *Store) StoredMessageOwnership(ctx context.Context, sourceID, room int64, ids []string, provider string, mine func(string) bool) (map[string]bool, error) {
	result := make(map[string]bool)
	err := queryInChunksContext(ctx, s.db, ids, []any{provider, sourceID, room},
		`SELECT m.source_message_id, COALESCE(m.is_from_me,FALSE), COALESCE(pi.identifier_value,'')
 FROM messages m LEFT JOIN participant_identifiers pi ON pi.participant_id=m.sender_id AND pi.identifier_type=?
 WHERE m.source_id=? AND m.conversation_id=? AND m.source_message_id IN (%s)`,
		func(rows *loggedRows) error {
			var id, sender string
			var own bool
			if err := rows.Scan(&id, &own, &sender); err != nil {
				return err
			}
			result[id] = result[id] || own || (sender != "" && mine(sender))
			return nil
		})
	return result, err
}
