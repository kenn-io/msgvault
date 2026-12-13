package store

import (
	"context"
	"fmt"
	"time"
)

// WithChatDeliveryAdmissionContext admits one send to an archived provider
// chat, then invokes attempt once with no lock held. Chats have no
// address-level policy, so the chat must be an archive-verified direct route
// to exactly one person and that person's person-wide default must be
// send_allowed (approved for person_all_routes). A missing chat, group chat,
// unbound or self-only roster, stale route evidence, or draft_only person is
// refused with draft_required; denial never calls attempt.
func (s *Store) WithChatDeliveryAdmissionContext(ctx context.Context, sourceID int64, chatID string, attempt func(context.Context) error) error {
	return s.admitDelivery(ctx, attempt, func(tx *loggedTx) ([]DeliveryPolicyState, *DeliveryAdmissionError, error) {
		uid, reason, err := s.chatDeliveryPersonTx(ctx, tx, sourceID, chatID)
		if err != nil || reason != "" {
			return nil, deliveryBlocked(ctx, reason, nil, nil), err
		}
		state, _, err := s.deliveryStateTx(ctx, tx, DeliveryPolicyQuery{PersonUID: uid}, false, false, nil)
		if err != nil {
			return nil, nil, err
		}
		states := []DeliveryPolicyState{*state}
		if state.EffectivePolicy != DeliverySendAllowed {
			return states, deliveryBlocked(ctx, state.Reason, nil, nil), nil
		}
		return states, nil, nil
	})
}

// chatDeliveryPersonTx returns the one person for whom the chat is an
// archive-verified direct route, or a denial reason.
func (s *Store) chatDeliveryPersonTx(ctx context.Context, tx *loggedTx, sourceID int64, chatID string) (string, string, error) {
	routes, err := readContactLookupRows(ctx, tx, s.messagingRouteSelectSQL()+`
 WHERE c.source_id=? AND c.source_conversation_id=? AND `+messagingRouteTypesSQL,
		scanArchivedMessagingRoute, sourceID, chatID)
	if err != nil {
		return "", "", fmt.Errorf("read chat route: %w", err)
	}
	if len(routes) != 1 {
		return "", "chat_not_archived", nil
	}
	type candidate struct {
		id  int64
		uid string
	}
	people, err := readContactLookupRows(ctx, tx, `SELECT p.id,p.vcard_uid FROM persons p
 WHERE EXISTS(SELECT 1 FROM conversation_participants cp JOIN person_participants pp ON pp.participant_id=cp.participant_id
  WHERE cp.conversation_id=? AND cp.left_at IS NULL AND pp.person_id=p.id)
 ORDER BY p.id LIMIT ?`, func(row scanner) (*candidate, error) {
		c := &candidate{}
		return c, row.Scan(&c.id, &c.uid)
	}, routes[0].route.ConversationID, maxRouteEvidenceIDs+1)
	if err != nil {
		return "", "", fmt.Errorf("read chat route people: %w", err)
	}
	now := time.Now().UTC()
	verified := ""
	for _, person := range people {
		item := routes[0]
		if err := evaluateMessagingRoute(ctx, tx, person.id, now, &item); err != nil {
			return "", "", err
		}
		if item.route.Status != "archive_verified" {
			continue
		}
		if verified != "" {
			return "", "chat_route_unverified", nil
		}
		verified = person.uid
	}
	if verified == "" {
		return "", "chat_route_unverified", nil
	}
	return verified, "", nil
}
