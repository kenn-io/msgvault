package store

import (
	"context"
	"fmt"
	"time"
)

// WithChatDeliveryAdmissionContext admits one send to an archived provider
// chat. Only an archive-verified direct route to one person may use
// the person default or inherit the account rule.
func (s *Store) WithChatDeliveryAdmissionContext(ctx context.Context, sourceID int64, chatID string, attempt func(context.Context) error) ([]DeliveryPolicyState, error) {
	return s.admitDelivery(ctx, sourceID, attempt, func(tx *loggedTx, cache *deliveryHolderCache) ([]DeliveryPolicyState, *DeliveryAdmissionError, error) {
		uid, reason, err := s.chatDeliveryPersonTx(ctx, tx, sourceID, chatID)
		if err != nil {
			return nil, nil, err
		}
		if reason != "" {
			if cache.source.Reason == "source_off" {
				return []DeliveryPolicyState{*cache.source}, deliveryBlocked(ctx, cache.source.Reason, nil, nil), nil
			}
			return nil, deliveryBlocked(ctx, reason, nil, nil), nil
		}
		state, _, err := s.deliveryStateTx(ctx, tx, DeliveryPolicyQuery{PersonUID: uid}, false, false, cache)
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
