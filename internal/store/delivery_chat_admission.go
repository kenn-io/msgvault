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
		uid, conversationID, reason, err := s.chatDeliveryPersonTx(ctx, tx, sourceID, chatID)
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
		if state.InheritanceSource != "person_default" {
			return states, nil, nil
		}
		later, err := s.chatsAfterDeliveryApprovalTx(ctx, tx, uid, "c.id = ?", conversationID)
		if err != nil {
			return nil, nil, err
		}
		if later {
			states[0].EffectivePolicy, states[0].Reason = DeliveryDraftOnly, "approval_predates_chat"
			return states, deliveryBlocked(ctx, states[0].Reason, nil, nil), nil
		}
		return states, nil, nil
	})
}

// chatsAfterDeliveryApprovalTx reports whether a conversation that matches where
// was archived after the latest person-wide decision. The owner has not seen
// such a chat, and another person can bring it to the profile by using the
// address of someone who is approved.
func (s *Store) chatsAfterDeliveryApprovalTx(ctx context.Context, tx *loggedTx, personUID, where string, args ...any) (bool, error) {
	later := "c.created_at > approval.created_at"
	if !s.IsPostgreSQL() {
		// SQLite records the chat only to the second. A chat from the second of
		// the approval counts as later, because the order is not known.
		later = "unixepoch(c.created_at) >= unixepoch(approval.created_at)"
	}
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM conversations c,
		(SELECT created_at FROM delivery_policy_audit WHERE person_uid=? AND scope=? ORDER BY revision DESC LIMIT 1) approval
		WHERE `+where+` AND `+later+`)`, append([]any{personUID, DeliveryPersonAllRoutes}, args...)...).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("compare chat with delivery approval: %w", err)
	}
	return found, nil
}

// chatDeliveryPersonTx returns the one person for whom the chat is an
// archive-verified direct route, and its conversation, or a denial reason.
func (s *Store) chatDeliveryPersonTx(ctx context.Context, tx *loggedTx, sourceID int64, chatID string) (uid string, conversationID int64, reason string, err error) {
	routes, err := readContactLookupRows(ctx, tx, s.messagingRouteSelectSQL()+`
 WHERE c.source_id=? AND c.source_conversation_id=? AND `+messagingRouteTypesSQL,
		scanArchivedMessagingRoute, sourceID, chatID)
	if err != nil {
		return "", 0, "", fmt.Errorf("read chat route: %w", err)
	}
	if len(routes) != 1 {
		return "", 0, "chat_not_archived", nil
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
		return "", 0, "", fmt.Errorf("read chat route people: %w", err)
	}
	now := time.Now().UTC()
	verified := ""
	for _, person := range people {
		item := routes[0]
		if err := evaluateMessagingRoute(ctx, tx, person.id, now, &item); err != nil {
			return "", 0, "", err
		}
		if item.route.Status != "archive_verified" {
			continue
		}
		if verified != "" {
			return "", 0, "chat_route_unverified", nil
		}
		verified = person.uid
	}
	if verified == "" {
		return "", 0, "chat_route_unverified", nil
	}
	return verified, routes[0].route.ConversationID, "", nil
}
