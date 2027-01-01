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
		covered, err := s.deliveryApprovalCoversChatTx(ctx, tx, state.PersonID, conversationID)
		if err != nil {
			return nil, nil, err
		}
		if !covered {
			states[0].EffectivePolicy, states[0].Reason = DeliveryDraftOnly, "approval_predates_chat"
			return states, deliveryBlocked(ctx, states[0].Reason, nil, nil), nil
		}
		return states, nil, nil
	})
}

const deliveryDirectChatForPersonSQL = `c.conversation_type = 'direct_chat' AND EXISTS (
	SELECT 1 FROM conversation_participants cp
	JOIN person_participants pp ON pp.participant_id = cp.participant_id
	WHERE cp.conversation_id = c.id AND cp.left_at IS NULL AND pp.person_id = ?
)`

// deliveryApprovalCoversChatTx reports whether conversationID was explicitly
// snapshotted under personID's current person-wide send_allowed approval.
func (s *Store) deliveryApprovalCoversChatTx(ctx context.Context, tx *loggedTx, personID, conversationID int64) (bool, error) {
	var covered bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM delivery_policy_approved_chats
		WHERE person_id=? AND conversation_id=?
	)`, personID, conversationID).Scan(&covered)
	if err != nil {
		return false, fmt.Errorf("check approved chat delivery policy: %w", err)
	}
	return covered, nil
}

func (s *Store) hasUncoveredDeliveryChatsTx(ctx context.Context, tx *loggedTx, personID int64) (bool, error) {
	var uncovered bool
	// CROSS JOIN keeps SQLite starting from the person's bound participants
	// without ANALYZE statistics; PostgreSQL plans it as an ordinary inner join.
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_participants pp
		CROSS JOIN conversation_participants cp
		CROSS JOIN conversations c
		WHERE pp.person_id=? AND cp.participant_id = pp.participant_id
		  AND cp.left_at IS NULL AND c.id = cp.conversation_id
		  AND c.conversation_type = 'direct_chat'
		  AND NOT EXISTS (
			SELECT 1 FROM delivery_policy_approved_chats dpac
			WHERE dpac.person_id=? AND dpac.conversation_id=c.id
		  )
	)`, personID, personID).Scan(&uncovered)
	if err != nil {
		return false, fmt.Errorf("check uncovered direct chats for delivery approval: %w", err)
	}
	return uncovered, nil
}

func (s *Store) replaceDeliveryApprovedChatsTx(ctx context.Context, tx *loggedTx, personID int64, snapshotCurrent bool) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM delivery_policy_approved_chats WHERE person_id=?`, personID); err != nil {
		return fmt.Errorf("clear approved chats for delivery policy: %w", err)
	}
	if !snapshotCurrent {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO delivery_policy_approved_chats (person_id, conversation_id)
		SELECT ?, c.id FROM person_participants pp
		CROSS JOIN conversation_participants cp
		CROSS JOIN conversations c
		WHERE pp.person_id=? AND cp.participant_id = pp.participant_id
		  AND cp.left_at IS NULL AND c.id = cp.conversation_id
		  AND c.conversation_type = 'direct_chat'
		GROUP BY c.id`, personID, personID)
	if err != nil {
		return fmt.Errorf("snapshot approved chats for delivery policy: %w", err)
	}
	return nil
}

func (s *Store) pruneDeliveryApprovedChatsTx(ctx context.Context, tx *loggedTx, personID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM delivery_policy_approved_chats
		WHERE person_id=? AND NOT EXISTS (
			SELECT 1 FROM conversations c
			WHERE c.id = delivery_policy_approved_chats.conversation_id
			  AND `+deliveryDirectChatForPersonSQL+`
		)`, personID, personID)
	if err != nil {
		return fmt.Errorf("prune approved chats for delivery policy: %w", err)
	}
	return nil
}

func (s *Store) backfillDeliveryPolicyApprovedChats(ctx context.Context) error {
	later := "c.created_at > a.created_at"
	if !s.IsPostgreSQL() {
		later = "unixepoch(c.created_at) >= unixepoch(a.created_at)"
	}
	_, err := s.db.ExecContext(ctx, `WITH candidate_chats AS (
		SELECT dp.person_id, cp.conversation_id
		FROM delivery_policies dp
		CROSS JOIN person_participants pp
		CROSS JOIN conversation_participants cp
		WHERE dp.mailbox = ''
		  AND dp.policy = ?
		  AND pp.person_id = dp.person_id
		  AND cp.participant_id = pp.participant_id
		  AND cp.left_at IS NULL
		GROUP BY dp.person_id, cp.conversation_id
	)
	INSERT INTO delivery_policy_approved_chats (person_id, conversation_id)
	SELECT cc.person_id, c.id
	FROM candidate_chats cc
	JOIN persons p ON p.id = cc.person_id
	JOIN conversations c ON c.id = cc.conversation_id
	WHERE c.conversation_type = 'direct_chat'
	  AND NOT EXISTS (
		SELECT 1 FROM delivery_policy_audit a
		WHERE a.id = (
			SELECT a2.id FROM delivery_policy_audit a2
			WHERE a2.person_uid = p.vcard_uid AND a2.scope = ?
			ORDER BY a2.revision DESC, a2.id DESC LIMIT 1
		)
		AND `+later+`
	  )
	ON CONFLICT (person_id, conversation_id) DO NOTHING`, DeliverySendAllowed, DeliveryPersonAllRoutes)
	return err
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
