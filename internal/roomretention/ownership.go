// Package roomretention reads what importers need to apply the stub and skip
// tiers: a room's tier and which of its archived messages are the user's own.
package roomretention

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

// Tier returns the tier saved for a room. A room without one is included.
func Tier(ctx context.Context, st *store.Store, conversationID int64) (conversationpolicy.Tier, error) {
	var tier conversationpolicy.Tier
	err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT effective_tier FROM conversation_policy WHERE conversation_id=?`), conversationID).Scan(&tier)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationpolicy.Full, nil
	}
	return tier, err
}

// OwnerIDs includes confirmed source identities and the provider identifiers
// attached to participants those identities resolve to.
func OwnerIDs(ctx context.Context, st *store.Store, sourceID int64, provider string) (map[string]bool, error) {
	identities, err := st.ListAccountIdentitiesContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]bool)
	addresses := make([]string, 0, len(identities))
	for _, identity := range identities {
		addresses = append(addresses, identity.Address)
		owners[identity.Address] = true
	}
	participants, err := st.ParticipantIDsForAddressesContext(ctx, addresses)
	if err != nil {
		return nil, err
	}
	err = queryInChunks(ctx, st, participants, []any{provider},
		`SELECT identifier_value FROM participant_identifiers WHERE identifier_type=? AND participant_id IN (%s)`,
		func(scan func(...any) error) error {
			var id string
			if err := scan(&id); err != nil {
				return err
			}
			owners[id] = true
			return nil
		})
	return owners, err
}

// StoredOwnership maps stored provider IDs to ownership. Scope even legacy,
// unqualified Teams IDs to the room that supplied them.
func StoredOwnership(ctx context.Context, st *store.Store, sourceID, room int64, ids []string, provider string, mine func(string) bool) (map[string]bool, error) {
	result := make(map[string]bool)
	err := queryInChunks(ctx, st, ids, []any{provider, sourceID, room},
		`SELECT m.source_message_id, COALESCE(m.is_from_me,FALSE), COALESCE(pi.identifier_value,'')
 FROM messages m LEFT JOIN participant_identifiers pi ON pi.participant_id=m.sender_id AND pi.identifier_type=?
 WHERE m.source_id=? AND m.conversation_id=? AND m.source_message_id IN (%s)`,
		func(scan func(...any) error) error {
			var id, sender string
			var own bool
			if err := scan(&id, &own, &sender); err != nil {
				return err
			}
			result[id] = result[id] || own || (sender != "" && mine(sender))
			return nil
		})
	return result, err
}

// queryInChunks keeps each IN list within the database's parameter limit.
func queryInChunks[T any](ctx context.Context, st *store.Store, ids []T, prefix []any, query string, fn func(scan func(...any) error) error) error {
	for chunk := range slices.Chunk(ids, 500) {
		args := slices.Clone(prefix)
		for _, id := range chunk {
			args = append(args, id)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if err := eachRow(ctx, st, st.Rebind(strings.Replace(query, "%s", placeholders, 1)), args, fn); err != nil {
			return err
		}
	}
	return nil
}

func eachRow(ctx context.Context, st *store.Store, query string, args []any, fn func(scan func(...any) error) error) error {
	rows, err := st.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}
