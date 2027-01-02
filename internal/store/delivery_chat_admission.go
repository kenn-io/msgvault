package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// WithChatDeliveryAdmissionContext admits one send to an archived provider
// chat. Only an archive-verified direct route to one person may use
// the person default or inherit the account rule.
func (s *Store) WithChatDeliveryAdmissionContext(ctx context.Context, sourceID int64, chatID string, attempt func(context.Context) error) ([]DeliveryPolicyState, error) {
	return s.admitDelivery(ctx, sourceID, attempt, func(tx *loggedTx, cache *deliveryHolderCache) ([]DeliveryPolicyState, *DeliveryAdmissionError, error) {
		uid, conversationID, peerIDs, reason, err := s.chatDeliveryPersonTx(ctx, tx, sourceID, chatID)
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
		otherUIDs, err := s.chatAddressOtherPeopleTx(ctx, tx, state.PersonID, conversationID, peerIDs)
		if err != nil {
			return nil, nil, err
		}
		if len(otherUIDs) > 0 {
			var stricter *DeliveryPolicyState
			for _, otherUID := range otherUIDs {
				otherState, _, err := s.deliveryStateTx(ctx, tx, DeliveryPolicyQuery{PersonUID: otherUID}, false, false, cache)
				if err != nil {
					return nil, nil, err
				}
				states = append(states, *otherState)
				if otherState.EffectivePolicy != DeliverySendAllowed && stricter == nil {
					stricter = otherState
				}
			}
			denyReason := "chat_address_conflict"
			if stricter != nil {
				denyReason = stricter.Reason
			}
			states[0].EffectivePolicy, states[0].Reason = DeliveryDraftOnly, denyReason
			return states, deliveryBlocked(ctx, denyReason, nil, nil), nil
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

// chatDeliveryPersonTx returns the one person for whom the chat is an
// archive-verified direct route, its conversation and non-self participants,
// or a denial reason.
func (s *Store) chatDeliveryPersonTx(ctx context.Context, tx *loggedTx, sourceID int64, chatID string) (uid string, conversationID int64, peerIDs []int64, reason string, err error) {
	routes, err := readContactLookupRows(ctx, tx, s.messagingRouteSelectSQL()+`
 WHERE c.source_id=? AND c.source_conversation_id=? AND `+messagingRouteTypesSQL,
		scanArchivedMessagingRoute, sourceID, chatID)
	if err != nil {
		return "", 0, nil, "", fmt.Errorf("read chat route: %w", err)
	}
	if len(routes) != 1 {
		return "", 0, nil, "chat_not_archived", nil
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
		return "", 0, nil, "", fmt.Errorf("read chat route people: %w", err)
	}
	now := time.Now().UTC()
	verified := ""
	var verifiedPeers []int64
	for _, person := range people {
		item := routes[0]
		if err := evaluateMessagingRoute(ctx, tx, person.id, now, &item); err != nil {
			return "", 0, nil, "", err
		}
		if item.route.Status != "archive_verified" {
			continue
		}
		if verified != "" {
			return "", 0, nil, "chat_route_unverified", nil
		}
		verified = person.uid
		verifiedPeers = item.route.BoundParticipantIDs
	}
	if verified == "" {
		return "", 0, nil, "chat_route_unverified", nil
	}
	return verified, routes[0].route.ConversationID, verifiedPeers, "", nil
}

// nonSecondaryBeeperObservationWhere excludes unverified secondary Beeper
// profile claims so another person claiming a chat owner's primary or curated
// address cannot block sending to the real owner's chat.
func nonSecondaryBeeperObservationWhere() string {
	return savedObservationWhere() + `
 AND NOT EXISTS (
 SELECT 1 FROM sources src JOIN participants member ON member.id=o.participant_id
 WHERE src.id=o.source_id AND src.source_type='beeper'
   AND ((o.address_kind='email' AND COALESCE(LOWER(member.email_address),'')<>o.normalized_value)
     OR (o.address_kind='phone' AND COALESCE(member.phone_number,'')<>o.normalized_value))
 )`
}

func (s *Store) chatPeerContactsTx(ctx context.Context, tx *loggedTx, conversationID int64, peerIDs []int64) ([]personCreateContactPoint, error) {
	placeholders, args := sortedIDPlaceholders(peerIDs)
	if placeholders == "" {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT 'email', LOWER(p.email_address), CAST(NULL AS TEXT)
		FROM participants p
		WHERE p.id IN (`+placeholders+`) AND p.email_address IS NOT NULL
		UNION ALL
		SELECT 'phone', p.phone_number, CAST(NULL AS TEXT)
		FROM participants p
		WHERE p.id IN (`+placeholders+`) AND p.phone_number IS NOT NULL
		UNION ALL
		SELECT CASE WHEN i.identifier_value LIKE '+%' AND i.identifier_value NOT LIKE '%@%' THEN 'phone' ELSE 'email' END,
			LOWER(i.identifier_value), CAST(NULL AS TEXT)
		FROM participant_identifiers i
		WHERE i.participant_id IN (`+placeholders+`)
		UNION ALL
		SELECT 'phone', '', `+s.cardDAVIMessageCloudUserSQL()+`
		FROM participant_identifiers pi
		WHERE pi.participant_id IN (`+placeholders+`) AND pi.identifier_type = 'beeper'
		  AND pi.scope_kind IS NULL AND pi.scope_value IS NULL
		UNION ALL
		SELECT o.address_kind, o.normalized_value, CAST(NULL AS TEXT)
		FROM participant_contact_observations o
		WHERE o.participant_id IN (`+placeholders+`)
		  AND o.address_kind IN ('email', 'phone')
		  AND o.active_until IS NULL AND o.superseded_at IS NULL
		  AND (`+savedObservationWhere()+` OR (
			EXISTS (
				SELECT 1 FROM participant_contact_observation_conversations oc
				WHERE oc.observation_id = o.id AND oc.conversation_id = ?
			)
			AND NOT (o.address_kind='email' AND o.source_ref IS NULL AND EXISTS (
				SELECT 1 FROM sources src JOIN participants member ON member.id=o.participant_id
				WHERE src.id=o.source_id AND src.source_type='teams' AND COALESCE(LOWER(member.email_address),'')<>o.normalized_value
			))
		  ))`, slices.Concat(args, args, args, args, args, []any{conversationID})...)
	if err != nil {
		return nil, fmt.Errorf("read chat peer contacts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var points []personCreateContactPoint
	seen := make(map[string]bool)
	for rows.Next() {
		var point personCreateContactPoint
		var user *string
		if err := rows.Scan(&point.kind, &point.value, &user); err != nil {
			return nil, fmt.Errorf("scan chat peer contact: %w", err)
		}
		if user != nil {
			point.value = cardDAVIMessageCloudPhone(*user)
		}
		point.normalized, err = NormalizeServiceValue(nil, point.kind, point.value)
		if errors.Is(err, ErrNormalizationRejected) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("normalize chat peer contact: %w", err)
		}
		if key := serviceFormattedContactKey(point.kind, point.normalized); !seen[key] {
			seen[key] = true
			points = append(points, point)
		}
	}
	return points, rows.Err()
}

func (s *Store) personHoldsPrimaryOrCuratedTx(ctx context.Context, tx *loggedTx, personID int64, point personCreateContactPoint) (bool, error) {
	var held bool
	if point.kind == ContactAddressEmail {
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_contact_points c
			WHERE c.person_id = ? AND c.address_kind = 'email' AND LOWER(c.normalized_value) = ?
			  AND c.active_until IS NULL AND c.superseded_at IS NULL
		) OR EXISTS (
			SELECT 1 FROM person_participants pp
			JOIN participants p ON p.id = pp.participant_id
			WHERE pp.person_id = ? AND LOWER(p.email_address) = ?
		)`, personID, point.normalized, personID, point.normalized).Scan(&held)
		return held, err
	}
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_contact_points c
		WHERE c.person_id = ? AND c.address_kind = 'phone'
		  AND (c.normalized_value = ? OR `+StrippedPhoneSQL("c.normalized_value")+` = ?)
		  AND c.active_until IS NULL AND c.superseded_at IS NULL
	) OR EXISTS (
		SELECT 1 FROM person_participants pp
		JOIN participants p ON p.id = pp.participant_id
		WHERE pp.person_id = ? AND p.phone_number IS NOT NULL
		  AND (p.phone_number = ? OR `+StrippedPhoneSQL("p.phone_number")+` = ?)
	)`, personID, point.normalized, point.normalized, personID, point.normalized, point.normalized).Scan(&held)
	return held, err
}

// chatAddressOtherPeopleTx returns the vCard UIDs (ordered by person ID) of
// any other people who currently own an active email or phone address present
// on the chat's non-self participants.
func (s *Store) chatAddressOtherPeopleTx(ctx context.Context, tx *loggedTx, personID, conversationID int64, peerIDs []int64) ([]string, error) {
	points, err := s.chatPeerContactsTx(ctx, tx, conversationID, peerIDs)
	if err != nil || len(points) == 0 {
		return nil, err
	}
	var formatted serviceFormattedContactOwners
	if err := s.loadSaved(ctx, tx, &formatted, points); err != nil {
		return nil, fmt.Errorf("load formatted chat address owners: %w", err)
	}
	otherIDs := map[int64]bool{}
	resolved := map[int64][]int64{}
	addParticipantOwners := func(participantID int64) error {
		people, ok := resolved[participantID]
		if !ok {
			members, err := s.linkedMembersTx(ctx, tx, participantID)
			if err != nil {
				return err
			}
			people, err = personIDsForParticipantsTx(ctx, tx, members)
			if err != nil {
				return err
			}
			for _, member := range members {
				resolved[member] = people
			}
		}
		for _, id := range people {
			if id != personID {
				otherIDs[id] = true
			}
		}
		return nil
	}
	for _, point := range points {
		ownStrong, err := s.personHoldsPrimaryOrCuratedTx(ctx, tx, personID, point)
		if err != nil {
			return nil, fmt.Errorf("check chat owner primary contact: %w", err)
		}
		key := serviceFormattedContactKey(point.kind, point.normalized)
		for _, owner := range formatted.persons[key] {
			if owner.id != personID {
				otherIDs[owner.id] = true
			}
		}
		obsWhere := savedObservationWhere()
		if ownStrong {
			obsWhere = nonSecondaryBeeperObservationWhere()
		} else {
			for _, owner := range formatted.participants[key] {
				if err := addParticipantOwners(owner.id); err != nil {
					return nil, err
				}
			}
		}
		curatedSQL, curatedArgs := personCreateCuratedMatch(point.kind, point.normalized)
		valueMatch := `kind = ? AND value = ?`
		matchArgs := []any{point.kind, point.normalized}
		if point.kind == ContactAddressPhone {
			valueMatch = `kind = 'phone' AND (value = ? OR ` + StrippedPhoneSQL("value") + ` = ?)`
			matchArgs = []any{point.normalized, point.normalized}
		}
		// Match curated contact points, primary participant addresses/identifiers,
		// and eligible active observations (excluding secondary Beeper profile
		// claims when personID holds this address as primary or curated).
		ownerObservedSQL := `SELECT p.id AS participant_id, 'email' AS kind, LOWER(p.email_address) AS value
			FROM participants p WHERE p.email_address IS NOT NULL
			UNION ALL
			SELECT p.id, 'phone', p.phone_number
			FROM participants p WHERE p.phone_number IS NOT NULL
			UNION ALL
			SELECT i.participant_id,
				CASE WHEN i.identifier_value LIKE '+%' AND i.identifier_value NOT LIKE '%@%' THEN 'phone' ELSE 'email' END,
				LOWER(i.identifier_value)
			FROM participant_identifiers i
			UNION ALL
			SELECT o.participant_id, o.address_kind, o.normalized_value
			FROM participant_contact_observations o
			WHERE o.address_kind IN ('email', 'phone')
			  AND o.active_until IS NULL AND o.superseded_at IS NULL
			  AND ` + obsWhere
		rows, err := tx.QueryContext(ctx, `
			SELECT c.person_id, 0 FROM person_contact_points c
			WHERE c.person_id <> ? AND `+curatedSQL+`
			UNION
			SELECT 0, participant_id FROM (`+ownerObservedSQL+`) observed
			WHERE `+valueMatch+`
			ORDER BY 1, 2`, slices.Concat([]any{personID}, curatedArgs, matchArgs)...)
		if err != nil {
			return nil, fmt.Errorf("check conflicting chat address owners: %w", err)
		}
		var matchedParticipants []int64
		for rows.Next() {
			var ownerPersonID, participantID int64
			if err := rows.Scan(&ownerPersonID, &participantID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan conflicting chat address owner: %w", err)
			}
			if ownerPersonID > 0 && ownerPersonID != personID {
				otherIDs[ownerPersonID] = true
			}
			if participantID > 0 {
				matchedParticipants = append(matchedParticipants, participantID)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("read conflicting chat address owners: %w", err)
		}
		for _, participantID := range matchedParticipants {
			if err := addParticipantOwners(participantID); err != nil {
				return nil, err
			}
		}
	}
	if len(otherIDs) == 0 {
		return nil, nil
	}
	placeholders, args := sortedIDPlaceholders(slices.Sorted(maps.Keys(otherIDs)))
	rows, err := tx.QueryContext(ctx, `SELECT vcard_uid FROM persons WHERE id IN (`+placeholders+`) ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("load conflicting chat address owner UIDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var uids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("scan conflicting chat address owner UID: %w", err)
		}
		uids = append(uids, uid)
	}
	return uids, rows.Err()
}
