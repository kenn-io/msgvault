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
