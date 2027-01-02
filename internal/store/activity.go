package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/store/activityrecord"
)

// ActivityProjectionPendingContext reports queued or unscanned messages that
// the projector has not consumed yet.
func (s *Store) ActivityProjectionPendingContext(ctx context.Context) (bool, error) {
	watermark, err := activityrecord.Watermark(ctx, s.db)
	if err != nil {
		return false, err
	}
	var pending bool
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	incoming, incomingArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	filter := scope + incoming
	args := append(append([]any{}, scopeArgs...), incomingArgs...)
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	args = append(args, watermark)
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	if err := s.db.QueryRowContext(ctx, s.dialect.Rebind(`
		SELECT EXISTS (SELECT 1 FROM activity_projection_queue q JOIN messages m ON m.id = q.message_id WHERE q.revision > q.processed_revision`+filter+`)
		    OR EXISTS (SELECT 1 FROM activity_projection_conversation_queue q JOIN messages m ON m.conversation_id = q.conversation_id WHERE m.id > q.after_message_id`+filter+`)
		    OR EXISTS (SELECT 1 FROM messages m WHERE m.id > ?`+filter+`)
	`), args...).Scan(&pending); err != nil {
		return false, fmt.Errorf("check pending activity projection: %w", err)
	}
	return pending, nil
}

const CadenceUnknown = "unknown"

// ContactState is the stored contact projection. Task 8 augments the cadence
// and inferred-channel fields at read time.
type ContactState struct {
	PersonID            int64                  `json:"person_id"`
	FirstContactAt      *time.Time             `json:"first_contact_at,omitempty"`
	FirstContactRef     string                 `json:"first_contact_ref,omitempty"`
	LastContactAt       *time.Time             `json:"last_contact_at,omitempty"`
	LastContactRef      string                 `json:"last_contact_ref,omitempty"`
	LastContactChannel  activityrecord.Channel `json:"last_contact_channel,omitempty"`
	LastContactSourceID *int64                 `json:"last_contact_source_id,omitzero" nullable:"false"`
	LastContactOwner    string                 `json:"last_contact_owner,omitempty"`
	LastInboundAt       *time.Time             `json:"last_inbound_at,omitempty"`
	LastInboundRef      string                 `json:"last_inbound_ref,omitempty"`
	LastOutboundAt      *time.Time             `json:"last_outbound_at,omitempty"`
	LastOutboundRef     string                 `json:"last_outbound_ref,omitempty"`
	InteractionCount    int64                  `json:"interaction_count"`
	InferredChannel     activityrecord.Channel `json:"inferred_channel,omitempty"`
	CadenceDueAt        *time.Time             `json:"cadence_due_at,omitempty"`
	CadenceStatus       string                 `json:"cadence_status"`
	Stale               bool                   `json:"stale"`
	ComputedAt          time.Time              `json:"computed_at"`

	FirstSeenAt      *time.Time                             `json:"first_seen_at,omitempty"`
	FirstSeenRef     string                                 `json:"first_seen_ref,omitempty"`
	FirstContactKind activityrecord.FirstContactKind        `json:"first_contact_kind,omitempty"`
	Introducer       *activityrecord.FirstContactIntroducer `json:"introducer,omitzero" nullable:"false"`
}

func sortedInt64Set(values map[int64]struct{}) []int64 {
	result := make([]int64, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.Sort(result)
	return result
}

func (s *Store) reconcilePersonActivityStateTx(
	ctx context.Context,
	tx *loggedTx,
	survivorID, absorbedID int64,
	revisions activityrecord.Revisions,
) error {
	contactIDs, err := s.reclassifyPersonActivityTx(
		ctx, tx, []int64{survivorID, absorbedID}, revisions,
	)
	if err != nil {
		return err
	}
	var absorbedContactExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_contact_state WHERE person_id = ?
	)`, absorbedID).Scan(&absorbedContactExists); err != nil {
		return fmt.Errorf("inspect absorbed contact state: %w", err)
	}
	if absorbedContactExists {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM person_contact_state WHERE person_id = ?`, absorbedID,
		); err != nil {
			return fmt.Errorf("delete absorbed contact state: %w", err)
		}
	}
	for _, personID := range contactIDs {
		if personID == absorbedID {
			continue
		}
		if err := activityrecord.RecomputeContact(
			ctx, s.coreTx(tx), s.ActivityRules(), personID, revisions, true,
		); err != nil {
			return err
		}
	}
	return nil
}

// reclassifyPersonActivityTx starts from the affected people and indexed
// participant/message edges and non-member event links. Membership-only events
// stay outside the identity transaction, even when their old evidence is direct.
// The bounded projector backstop repairs them from their stale identity epoch,
// including audience-limit and owner changes affecting other room members.
func (s *Store) reclassifyPersonActivityTx(
	ctx context.Context, tx *loggedTx, personIDs []int64, revisions activityrecord.Revisions,
) ([]int64, error) {
	if len(personIDs) == 0 {
		return nil, nil
	}
	bound := s.coreTx(tx)
	marks := placeholders(len(personIDs))
	personArgs := appendInt64Args(nil, personIDs)
	args := make([]any, 0, len(personIDs)*3)
	for range 3 {
		args = append(args, personArgs...)
	}
	messageIDs, err := personMergeRowIDsTx(ctx, tx, `WITH affected_messages AS (
		SELECT message.id AS message_id
		FROM person_participants binding
		JOIN messages message ON message.sender_id = binding.participant_id
		WHERE binding.person_id IN (`+marks+`)
		UNION
		SELECT recipient.message_id
		FROM person_participants binding
		JOIN message_recipients recipient ON recipient.participant_id = binding.participant_id
		WHERE binding.person_id IN (`+marks+`)
		UNION
		SELECT link.message_id
		FROM activity_event_persons link
		WHERE link.person_id IN (`+marks+`)
		  AND link.role <> 'member'
	)
	SELECT event.message_id
	FROM affected_messages affected
	JOIN activity_events event ON event.message_id = affected.message_id
	GROUP BY event.message_id
	ORDER BY event.message_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("load person-affected activity messages: %w", err)
	}
	if err := activityrecord.LockMessages(ctx, bound, "person activity messages", messageIDs); err != nil {
		return nil, err
	}
	candidates, err := activityrecord.LoadCandidates(ctx, tx, s.ActivityRules(), messageIDs)
	if err != nil {
		return nil, fmt.Errorf("load person activity candidates: %w", err)
	}
	type activityRewrite struct {
		old  *activityrecord.Event
		next *activityrecord.Event
	}
	rewrites := make([]activityRewrite, 0, len(candidates))
	contactPeople := make(map[int64]struct{}, len(personIDs))
	for _, personID := range personIDs {
		contactPeople[personID] = struct{}{}
	}
	for _, candidate := range candidates {
		old, err := activityrecord.LoadEvent(ctx, bound, candidate.MessageID)
		if err != nil {
			return nil, err
		}
		if old == nil {
			continue
		}
		for _, personID := range activityrecord.DirectPersons(old) {
			contactPeople[personID] = struct{}{}
		}
		if !candidate.Eligible {
			rewrites = append(rewrites, activityRewrite{old: old})
			continue
		}
		classification := activityrecord.Classify(
			candidate, candidate.DirectLimitTransition.Target)
		next := *old
		next.RefKind = classification.RefKind
		next.Channel = classification.Channel
		next.Direction = classification.Direction
		next.OwnerSourceID = classification.OwnerSourceID
		next.OwnerAddress = classification.OwnerAddress
		next.ProjectedIdentityRevision = revisions.IdentityRevision
		next.ProjectedAccountIdentityRevision = revisions.AccountIdentityRevision
		next.Persons = classification.Persons
		for _, personID := range activityrecord.DirectPersons(&next) {
			contactPeople[personID] = struct{}{}
		}
		if activityrecord.EventClassificationEqual(old, &next) {
			continue
		}
		rewrites = append(rewrites, activityRewrite{old: old, next: &next})
	}
	contactIDs := sortedInt64Set(contactPeople)
	if err := activityrecord.LockContactPersons(ctx, bound, activityrecord.ContactLockChunk, contactIDs); err != nil {
		return nil, err
	}
	for _, rewrite := range rewrites {
		if rewrite.next == nil {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM activity_events WHERE message_id = ?`, rewrite.old.MessageID,
			); err != nil {
				return nil, fmt.Errorf("retract person activity event: %w", err)
			}
			continue
		}
		if err := activityrecord.ReplaceEvent(ctx, bound, *rewrite.next); err != nil {
			return nil, err
		}
	}
	return contactIDs, nil
}

// syncPersonActivityLimit caps how many existing activity_events a single
// person create/promote/delete transaction reclassifies inline before
// overflowing remaining messages or large rooms to the projection queues.
const syncPersonActivityLimit = 1000

// reconcileScopedPersonActivityTx repairs only the existing activity events
// and contact states that a single-person binding or multi-participant delete
// can change, leaving unrelated people and events untouched.
func (s *Store) reconcileScopedPersonActivityTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	participantIDs []int64,
	revisions activityrecord.Revisions,
	includeExistingContact bool,
	personWasDirty bool,
	multiParticipantDelete bool,
) error {
	if len(participantIDs) == 0 {
		return nil
	}
	bound := s.coreTx(tx)

	directSet := make(map[int64]struct{})
	addQueryIDs := func(query string, args ...any) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var messageID int64
			if err := rows.Scan(&messageID); err != nil {
				return err
			}
			directSet[messageID] = struct{}{}
		}
		return rows.Err()
	}

	probeLimit := syncPersonActivityLimit + 1
	for start := 0; start < len(participantIDs) && len(directSet) <= syncPersonActivityLimit; start += activityrecord.CandidateIDChunk {
		chunk := participantIDs[start:min(start+activityrecord.CandidateIDChunk, len(participantIDs))]
		marks := placeholders(len(chunk))
		chunkArgs := appendInt64Args(nil, chunk)
		if err := addQueryIDs(`
			SELECT ae.message_id
			FROM messages m
			JOIN activity_events ae ON ae.message_id = m.id
			WHERE m.sender_id IN (`+marks+`)
			LIMIT ?
		`, append(append([]any{}, chunkArgs...), probeLimit)...); err != nil {
			return fmt.Errorf("load sender activity events for scoped person repair: %w", err)
		}
		if len(directSet) > syncPersonActivityLimit {
			break
		}
		if err := addQueryIDs(`
			SELECT ae.message_id
			FROM message_recipients mr
			JOIN activity_events ae ON ae.message_id = mr.message_id
			WHERE mr.participant_id IN (`+marks+`)
			LIMIT ?
		`, append(append([]any{}, chunkArgs...), probeLimit)...); err != nil {
			return fmt.Errorf("load recipient activity events for scoped person repair: %w", err)
		}
	}
	if personID > 0 && len(directSet) <= syncPersonActivityLimit {
		if err := addQueryIDs(`
			SELECT aep.message_id
			FROM activity_event_persons aep
			WHERE aep.person_id = ? AND aep.role <> 'member'
			LIMIT ?
		`, personID, probeLimit); err != nil {
			return fmt.Errorf("load existing activity links for scoped person repair: %w", err)
		}
	}

	conversationIDs, err := s.scopedPersonConversationIDsTx(ctx, tx, participantIDs, multiParticipantDelete)
	if err != nil {
		return err
	}

	enqueueConversation := func(conversationID int64) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO activity_projection_conversation_queue (conversation_id, after_message_id)
			VALUES (?, 0)
			ON CONFLICT(conversation_id) DO UPDATE SET after_message_id = 0
		`, conversationID)
		if err != nil {
			return fmt.Errorf("queue conversation %d for scoped activity repair: %w", conversationID, err)
		}
		return nil
	}

	if len(directSet) > syncPersonActivityLimit {
		for start := 0; start < len(participantIDs); start += activityrecord.CandidateIDChunk {
			chunk := participantIDs[start:min(start+activityrecord.CandidateIDChunk, len(participantIDs))]
			marks := placeholders(len(chunk))
			chunkArgs := appendInt64Args(nil, chunk)
			if _, err := tx.ExecContext(ctx, activityrecord.RequeueSQL(`
				SELECT ae.message_id, 1, CURRENT_TIMESTAMP
				FROM messages m
				JOIN activity_events ae ON ae.message_id = m.id
				WHERE m.sender_id IN (`+marks+`)
			`), chunkArgs...); err != nil {
				return fmt.Errorf("queue sender activity events for scoped person repair: %w", err)
			}
			if _, err := tx.ExecContext(ctx, activityrecord.RequeueSQL(`
				SELECT ae.message_id, 1, CURRENT_TIMESTAMP
				FROM message_recipients mr
				JOIN activity_events ae ON ae.message_id = mr.message_id
				WHERE mr.participant_id IN (`+marks+`)
			`), chunkArgs...); err != nil {
				return fmt.Errorf("queue recipient activity events for scoped person repair: %w", err)
			}
		}
		if personID > 0 {
			if _, err := tx.ExecContext(ctx, activityrecord.RequeueSQL(`
				SELECT aep.message_id, 1, CURRENT_TIMESTAMP
				FROM activity_event_persons aep
				WHERE aep.person_id = ? AND aep.role <> 'member'
			`), personID); err != nil {
				return fmt.Errorf("queue existing activity links for scoped person repair: %w", err)
			}
		}
		for _, conversationID := range conversationIDs {
			if err := enqueueConversation(conversationID); err != nil {
				return err
			}
		}
		if personID > 0 {
			return activityrecord.MarkContactsDirty(ctx, bound, personID)
		}
		return nil
	}

	messageSet := directSet
	overflow := false
	for _, conversationID := range conversationIDs {
		remaining := syncPersonActivityLimit - len(messageSet)
		rows, err := tx.QueryContext(ctx, `
			SELECT ae.message_id
			FROM messages m
			JOIN activity_events ae ON ae.message_id = m.id
			WHERE m.conversation_id = ?
			  AND NOT EXISTS (
				SELECT 1 FROM message_recipients mr
				WHERE mr.message_id = m.id AND mr.recipient_type IN ('to', 'cc', 'bcc')
			  )
			LIMIT ?
		`, conversationID, remaining+1)
		if err != nil {
			return fmt.Errorf("load conversation %d activity events for scoped person repair: %w", conversationID, err)
		}
		var roomIDs []int64
		for rows.Next() {
			var messageID int64
			if err := rows.Scan(&messageID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan conversation %d activity event: %w", conversationID, err)
			}
			roomIDs = append(roomIDs, messageID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate conversation %d activity events: %w", conversationID, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close conversation %d activity events: %w", conversationID, err)
		}
		if len(roomIDs) > remaining {
			overflow = true
			if err := enqueueConversation(conversationID); err != nil {
				return err
			}
			continue
		}
		for _, messageID := range roomIDs {
			messageSet[messageID] = struct{}{}
		}
	}

	type activityRewrite struct {
		old  *activityrecord.Event
		next *activityrecord.Event
	}
	var rewrites []activityRewrite
	contactPeople := make(map[int64]struct{})
	if personID > 0 && includeExistingContact {
		contactPeople[personID] = struct{}{}
	}

	messageIDs := sortedInt64Set(messageSet)
	if len(messageIDs) > 0 {
		if err := activityrecord.LockMessages(ctx, bound, "scoped person activity messages", messageIDs); err != nil {
			return err
		}
		candidates, err := activityrecord.LoadCandidates(ctx, tx, s.ActivityRules(), messageIDs)
		if err != nil {
			return fmt.Errorf("load scoped person activity candidates: %w", err)
		}
		for _, candidate := range candidates {
			old, err := activityrecord.LoadEvent(ctx, bound, candidate.MessageID)
			if err != nil {
				return err
			}
			if old == nil {
				continue
			}
			if !candidate.Eligible {
				for _, pid := range activityrecord.DirectPersons(old) {
					contactPeople[pid] = struct{}{}
				}
				rewrites = append(rewrites, activityRewrite{old: old})
				continue
			}
			classification := activityrecord.Classify(
				candidate, candidate.DirectLimitTransition.Target)
			next := *old
			next.RefKind = classification.RefKind
			next.Channel = classification.Channel
			next.Direction = classification.Direction
			next.OwnerSourceID = classification.OwnerSourceID
			next.OwnerAddress = classification.OwnerAddress
			next.ProjectedIdentityRevision = revisions.IdentityRevision
			next.ProjectedAccountIdentityRevision = revisions.AccountIdentityRevision
			next.Persons = classification.Persons
			if activityrecord.EventClassificationEqual(old, &next) {
				continue
			}
			for _, pid := range activityrecord.DirectPersons(old) {
				contactPeople[pid] = struct{}{}
			}
			for _, pid := range activityrecord.DirectPersons(&next) {
				contactPeople[pid] = struct{}{}
			}
			rewrites = append(rewrites, activityRewrite{old: old, next: &next})
		}
	}

	if len(rewrites) == 0 && len(contactPeople) == 0 {
		if overflow && personID > 0 {
			return activityrecord.MarkContactsDirty(ctx, bound, personID)
		}
		return nil
	}

	contactIDs := sortedInt64Set(contactPeople)
	if err := activityrecord.LockContactPersons(ctx, bound, activityrecord.ContactLockChunk, contactIDs); err != nil {
		return err
	}
	preexistingDirty := make(map[int64]bool, len(contactIDs))
	for _, cid := range contactIDs {
		if cid == personID && personID > 0 {
			preexistingDirty[cid] = personWasDirty
			continue
		}
		var dirty sql.NullTime
		err := tx.QueryRowContext(ctx,
			`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`,
			cid).Scan(&dirty)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read contact dirtiness for person %d: %w", cid, err)
		}
		preexistingDirty[cid] = dirty.Valid
	}

	for _, rewrite := range rewrites {
		if rewrite.next == nil {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM activity_events WHERE message_id = ?`, rewrite.old.MessageID,
			); err != nil {
				return fmt.Errorf("retract scoped person activity event: %w", err)
			}
			continue
		}
		if err := activityrecord.ReplaceEvent(ctx, bound, *rewrite.next); err != nil {
			return err
		}
	}

	archiveFresh := false
	if !overflow {
		reconciled, err := activityrecord.EpochReconciled(ctx, bound, revisions)
		if err != nil {
			return err
		}
		if reconciled {
			var pending int
			if err := tx.QueryRowContext(ctx, `
				SELECT CASE WHEN `+activityrecord.ProjectionPendingSQL+` OR EXISTS (
					SELECT 1 FROM archive_metadata WHERE key IN (?, ?)
				) THEN 1 ELSE 0 END
			`, activityrecord.TimezoneActiveKey, activityrecord.DirectLimitActiveKey).Scan(&pending); err != nil {
				return fmt.Errorf("check pending activity projections: %w", err)
			}
			archiveFresh = pending == 0
		}
	}

	for _, cid := range contactIDs {
		clearDirty := archiveFresh && !preexistingDirty[cid]
		if err := activityrecord.RecomputeContact(
			ctx, bound, s.ActivityRules(), cid, revisions, clearDirty,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) scopedPersonConversationIDsTx(
	ctx context.Context,
	tx *loggedTx,
	participantIDs []int64,
	requireAtLeastTwo bool,
) ([]int64, error) {
	if requireAtLeastTwo {
		counts := make(map[int64]map[int64]struct{})
		for start := 0; start < len(participantIDs); start += activityrecord.CandidateIDChunk {
			chunk := participantIDs[start:min(start+activityrecord.CandidateIDChunk, len(participantIDs))]
			marks := placeholders(len(chunk))
			rows, err := tx.QueryContext(ctx, `
				SELECT conversation_id, participant_id
				FROM conversation_participants
				WHERE participant_id IN (`+marks+`)
			`, appendInt64Args(nil, chunk)...)
			if err != nil {
				return nil, fmt.Errorf("load multi-participant conversations for scoped activity repair: %w", err)
			}
			for rows.Next() {
				var convID, participantID int64
				if err := rows.Scan(&convID, &participantID); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan multi-participant conversation: %w", err)
				}
				if counts[convID] == nil {
					counts[convID] = make(map[int64]struct{})
				}
				counts[convID][participantID] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("iterate multi-participant conversations: %w", err)
			}
			if err := rows.Close(); err != nil {
				return nil, fmt.Errorf("close multi-participant conversations: %w", err)
			}
		}
		var result []int64
		for convID, members := range counts {
			if len(members) >= 2 {
				result = append(result, convID)
			}
		}
		slices.Sort(result)
		return result, nil
	}

	convSet := make(map[int64]struct{})
	for start := 0; start < len(participantIDs); start += activityrecord.CandidateIDChunk {
		chunk := participantIDs[start:min(start+activityrecord.CandidateIDChunk, len(participantIDs))]
		marks := placeholders(len(chunk))
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT conversation_id
			FROM conversation_participants
			WHERE participant_id IN (`+marks+`)
		`, appendInt64Args(nil, chunk)...)
		if err != nil {
			return nil, fmt.Errorf("load conversations for scoped activity repair: %w", err)
		}
		for rows.Next() {
			var convID int64
			if err := rows.Scan(&convID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan conversation for scoped activity repair: %w", err)
			}
			convSet[convID] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate conversations for scoped activity repair: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close conversations for scoped activity repair: %w", err)
		}
	}
	return sortedInt64Set(convSet), nil
}

// ContactStateContext reads the stored state and reports identity, queue,
// reconciliation, and dirty staleness. The now argument is consumed by Task 8
// cadence evaluation.
func (s *Store) ContactStateContext(
	ctx context.Context,
	personID int64,
	now time.Time,
) (ContactState, error) {
	if personID <= 0 {
		return ContactState{}, ErrInvalidActivityRequest
	}
	var state ContactState
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		state, err = s.contactStateTxContext(ctx, tx, personID, now)
		if err != nil {
			return err
		}
		return s.populateFirstContactTx(ctx, tx, &state)
	})
	if err != nil {
		return ContactState{}, err
	}
	return state, nil
}

func activityStoredRef(kind sql.NullString, value sql.NullInt64) string {
	if !value.Valid {
		return ""
	}
	refKind := string(activityrecord.RefKindMessage)
	if kind.Valid && activityrecord.RefKind(kind.String).Valid() {
		refKind = kind.String
	}
	return refKind + ":" + strconv.FormatInt(value.Int64, 10)
}

// ActivityRules returns this archive's predicates for activity projection.
func (s *Store) ActivityRules() activityrecord.Rules {
	return activityrecord.Rules{
		Unsent:                s.activityUnsentSQL(),
		MessageEligible:       FullMessageWhere("m"),
		EventEligible:         FullActivityEventWhere("aep"),
		OwnerEnvelope:         ownerEmailMatch("raw.envelope_address", "ai.address"),
		OwnerParticipantEmail: ownerEmailMatch("raw.participant_email", "ai.address"),
		OwnerIdentifier: ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address",
			" AND (raw.participant_email IS NULL OR TRIM(raw.participant_email) = '')"),
	}
}
