package activityrecord

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

// MarkContactsDirty assumes its caller already holds the identity
// mutation lock, preserving identity-before-contact lock ordering.
func MarkContactsDirty(
	ctx context.Context,
	tx dbcore.BoundTx,
	personIDs ...int64,
) error {
	unique := make(map[int64]struct{}, len(personIDs))
	for _, personID := range personIDs {
		if personID <= 0 {
			return fmt.Errorf("%w: contact person id must be positive",
				ErrInvalid)
		}
		unique[personID] = struct{}{}
	}
	sorted := slices.Sorted(maps.Keys(unique))
	if len(sorted) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(sorted)), ",")
	args := make([]any, len(sorted))
	for index, personID := range sorted {
		args[index] = personID
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE person_contact_state
		SET dirty_at = COALESCE(dirty_at, %s)
		WHERE person_id IN (%s)
	`, tx.Now(), placeholders), args...); err != nil {
		return fmt.Errorf("mark contact state dirty: %w", err)
	}
	return nil
}

// ContactLockChunk keeps one lock query within backend bound-variable limits. A
// maximum projection batch can carry tens of thousands of distinct people.
const ContactLockChunk = 500

// LockContactPersons serializes recompute against cascade deletion
// of any other direct event for the same people. Evidence rows are locked in
// their primary-key order before contact rows are locked in person order. A
// deleting transaction that reached the evidence row first must commit before
// this returns, so subsequent evidence reads see the deletion. If this
// transaction gets the evidence row first, the delete trigger runs only after
// contact state commits and therefore leaves the row dirty.
//
// Missing contact-state rows need no placeholder: every existing direct
// evidence row is already locked. A concurrent delete cannot pass that lock
// and miss a later contact-state insert.
//
// Person IDs are locked chunkSize at a time. Chunking preserves the protocol:
// every evidence lock is still acquired before any contact lock, chunks ascend
// over the sorted person set, and protocol followers are already serialized by
// the identity mutation lock, so no two of them interleave chunk acquisition.
func LockContactPersons(
	ctx context.Context,
	tx dbcore.BoundTx,
	chunkSize int,
	personIDs []int64,
) error {
	if len(personIDs) == 0 {
		return nil
	}
	sorted := slices.Clone(personIDs)
	slices.Sort(sorted)

	for start := 0; start < len(sorted); start += chunkSize {
		chunk := sorted[start:min(start+chunkSize, len(sorted))]
		if err := dbcore.LockRows(ctx, tx, `
			SELECT message_id, person_id
			FROM activity_event_persons
			WHERE evidence = 'direct'
			  AND person_id IN (`+dbcore.Placeholders(len(chunk))+`)
			ORDER BY message_id, person_id`,
			"activity contact evidence", 2, chunk); err != nil {
			return err
		}
	}
	for start := 0; start < len(sorted); start += chunkSize {
		chunk := sorted[start:min(start+chunkSize, len(sorted))]
		if err := dbcore.LockRows(ctx, tx, `
			SELECT person_id
			FROM person_contact_state
			WHERE person_id IN (`+dbcore.Placeholders(len(chunk))+`)
			ORDER BY person_id`,
			"activity contact state", 1, chunk); err != nil {
			return err
		}
	}
	return nil
}

type contactEvidenceRow struct {
	occurredAt time.Time
	messageID  int64
	channel    Channel
	direction  Direction
	sourceID   *int64
	owner      string
}

func RecomputeContact(
	ctx context.Context,
	tx dbcore.BoundTx,
	rules Rules,
	personID int64,
	revisions Revisions,
	clearDirty bool,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT ae.occurred_at, ae.message_id, ae.channel, ae.direction,
		       ae.owner_source_id, ae.owner_address
		FROM activity_event_persons aep
		JOIN activity_events ae ON ae.message_id = aep.message_id
		JOIN messages m ON m.id = ae.message_id
		WHERE aep.person_id = ? AND aep.evidence = 'direct' AND `+rules.MessageEligible+`
		ORDER BY ae.occurred_at, ae.message_id
	`, personID)
	if err != nil {
		return fmt.Errorf("load contact evidence for person %d: %w", personID, err)
	}
	var evidence []contactEvidenceRow
	for rows.Next() {
		var row contactEvidenceRow
		var channel, direction string
		var sourceID sql.NullInt64
		if err := rows.Scan(
			&row.occurredAt, &row.messageID, &channel, &direction,
			&sourceID, &row.owner,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan contact evidence for person %d: %w",
				personID, err)
		}
		row.channel = Channel(channel)
		row.direction = Direction(direction)
		row.sourceID = dbcore.NullInt64(sourceID)
		evidence = append(evidence, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate contact evidence for person %d: %w",
			personID, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close contact evidence for person %d: %w",
			personID, err)
	}

	var first, last, inbound, outbound *contactEvidenceRow
	if len(evidence) > 0 {
		first = &evidence[0]
		last = &evidence[len(evidence)-1]
		for index := range evidence {
			switch evidence[index].direction {
			case DirectionInbound:
				inbound = &evidence[index]
			case DirectionOutbound:
				outbound = &evidence[index]
			case DirectionObserved:
			}
		}
	}
	return writeContact(
		ctx, tx, personID, revisions, clearDirty,
		first, last, inbound, outbound, int64(len(evidence)))
}

func writeContact(
	ctx context.Context,
	tx dbcore.BoundTx,
	personID int64,
	revisions Revisions,
	clearDirty bool,
	first, last, inbound, outbound *contactEvidenceRow,
	count int64,
) error {
	var (
		firstAt, lastAt, inboundAt, outboundAt *time.Time
		firstID, lastID, inboundID, outboundID *int64
		lastChannel                            *string
		lastSource                             *int64
		lastOwner                              *string
	)
	if first != nil {
		firstAt, firstID = &first.occurredAt, &first.messageID
	}
	if last != nil {
		lastAt, lastID = &last.occurredAt, &last.messageID
		channel := string(last.channel)
		lastChannel = &channel
		lastSource = last.sourceID
		lastOwner = &last.owner
	}
	if inbound != nil {
		inboundAt, inboundID = &inbound.occurredAt, &inbound.messageID
	}
	if outbound != nil {
		outboundAt, outboundID = &outbound.occurredAt, &outbound.messageID
	}
	now := time.Now().UTC()
	insertIdentity, insertAccount := int64(0), int64(0)
	var dirtyAt *time.Time
	var updateEpoch string
	if clearDirty {
		insertIdentity = revisions.IdentityRevision
		insertAccount = revisions.AccountIdentityRevision
		updateEpoch = `
			identity_revision = excluded.identity_revision,
			account_identity_revision = excluded.account_identity_revision,
			dirty_at = NULL,`
	} else {
		dirtyAt = &now
		updateEpoch = `
			dirty_at = COALESCE(person_contact_state.dirty_at, excluded.dirty_at),`
	}
	statement := `
		INSERT INTO person_contact_state (
			person_id,
			first_contact_at, first_contact_message_id,
			last_contact_at, last_contact_message_id, last_contact_channel,
			last_contact_source_id, last_contact_owner,
			last_inbound_at, last_inbound_message_id,
			last_outbound_at, last_outbound_message_id,
			interaction_count, identity_revision, account_identity_revision,
			dirty_at, computed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(person_id) DO UPDATE SET
			first_contact_at = excluded.first_contact_at,
			first_contact_message_id = excluded.first_contact_message_id,
			last_contact_at = excluded.last_contact_at,
			last_contact_message_id = excluded.last_contact_message_id,
			last_contact_channel = excluded.last_contact_channel,
			last_contact_source_id = excluded.last_contact_source_id,
			last_contact_owner = excluded.last_contact_owner,
			last_inbound_at = excluded.last_inbound_at,
			last_inbound_message_id = excluded.last_inbound_message_id,
			last_outbound_at = excluded.last_outbound_at,
			last_outbound_message_id = excluded.last_outbound_message_id,
			interaction_count = excluded.interaction_count,` +
		updateEpoch + `
			computed_at = excluded.computed_at`
	if _, err := tx.ExecContext(ctx, statement,
		personID,
		firstAt, firstID,
		lastAt, lastID, lastChannel, lastSource, lastOwner,
		inboundAt, inboundID,
		outboundAt, outboundID,
		count, insertIdentity, insertAccount, dirtyAt, now,
	); err != nil {
		return fmt.Errorf("write contact state for person %d: %w", personID, err)
	}
	return nil
}

func ApplyContactAddition(
	ctx context.Context,
	tx dbcore.BoundTx,
	personID int64,
	event Event,
	revisions Revisions,
	reconciled bool,
) error {
	var inboundAt, outboundAt *time.Time
	var inboundID, outboundID *int64
	occurredAt := event.OccurredAt.UTC()
	messageID := event.MessageID
	switch event.Direction {
	case DirectionInbound:
		inboundAt, inboundID = &occurredAt, &messageID
	case DirectionOutbound:
		outboundAt, outboundID = &occurredAt, &messageID
	case DirectionObserved:
	}
	var sourceID *int64
	if event.OwnerSourceID != nil {
		value := *event.OwnerSourceID
		sourceID = &value
	}
	insertIdentity, insertAccount := int64(0), int64(0)
	var dirtyAt *time.Time
	if reconciled {
		insertIdentity = revisions.IdentityRevision
		insertAccount = revisions.AccountIdentityRevision
	} else {
		now := time.Now().UTC()
		dirtyAt = &now
	}
	statement := `
		INSERT INTO person_contact_state (
			person_id,
			first_contact_at, first_contact_message_id,
			last_contact_at, last_contact_message_id, last_contact_channel,
			last_contact_source_id, last_contact_owner,
			last_inbound_at, last_inbound_message_id,
			last_outbound_at, last_outbound_message_id,
			interaction_count, identity_revision, account_identity_revision,
			dirty_at, computed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
		ON CONFLICT(person_id) DO UPDATE SET
			first_contact_at = CASE WHEN
				person_contact_state.first_contact_at IS NULL
				OR excluded.first_contact_at < person_contact_state.first_contact_at
				OR (excluded.first_contact_at = person_contact_state.first_contact_at
				    AND excluded.first_contact_message_id <
				        person_contact_state.first_contact_message_id)
				THEN excluded.first_contact_at
				ELSE person_contact_state.first_contact_at END,
			first_contact_message_id = CASE WHEN
				person_contact_state.first_contact_at IS NULL
				OR excluded.first_contact_at < person_contact_state.first_contact_at
				OR (excluded.first_contact_at = person_contact_state.first_contact_at
				    AND excluded.first_contact_message_id <
				        person_contact_state.first_contact_message_id)
				THEN excluded.first_contact_message_id
				ELSE person_contact_state.first_contact_message_id END,
			last_contact_at = CASE WHEN
				person_contact_state.last_contact_at IS NULL
				OR excluded.last_contact_at > person_contact_state.last_contact_at
				OR (excluded.last_contact_at = person_contact_state.last_contact_at
				    AND excluded.last_contact_message_id >
				        person_contact_state.last_contact_message_id)
				THEN excluded.last_contact_at
				ELSE person_contact_state.last_contact_at END,
			last_contact_message_id = CASE WHEN
				person_contact_state.last_contact_at IS NULL
				OR excluded.last_contact_at > person_contact_state.last_contact_at
				OR (excluded.last_contact_at = person_contact_state.last_contact_at
				    AND excluded.last_contact_message_id >
				        person_contact_state.last_contact_message_id)
				THEN excluded.last_contact_message_id
				ELSE person_contact_state.last_contact_message_id END,
			last_contact_channel = CASE WHEN
				person_contact_state.last_contact_at IS NULL
				OR excluded.last_contact_at > person_contact_state.last_contact_at
				OR (excluded.last_contact_at = person_contact_state.last_contact_at
				    AND excluded.last_contact_message_id >
				        person_contact_state.last_contact_message_id)
				THEN excluded.last_contact_channel
				ELSE person_contact_state.last_contact_channel END,
			last_contact_source_id = CASE WHEN
				person_contact_state.last_contact_at IS NULL
				OR excluded.last_contact_at > person_contact_state.last_contact_at
				OR (excluded.last_contact_at = person_contact_state.last_contact_at
				    AND excluded.last_contact_message_id >
				        person_contact_state.last_contact_message_id)
				THEN excluded.last_contact_source_id
				ELSE person_contact_state.last_contact_source_id END,
			last_contact_owner = CASE WHEN
				person_contact_state.last_contact_at IS NULL
				OR excluded.last_contact_at > person_contact_state.last_contact_at
				OR (excluded.last_contact_at = person_contact_state.last_contact_at
				    AND excluded.last_contact_message_id >
				        person_contact_state.last_contact_message_id)
				THEN excluded.last_contact_owner
				ELSE person_contact_state.last_contact_owner END,
			last_inbound_at = CASE WHEN excluded.last_inbound_at IS NOT NULL
				AND (person_contact_state.last_inbound_at IS NULL
				     OR excluded.last_inbound_at > person_contact_state.last_inbound_at
				     OR (excluded.last_inbound_at =
				         person_contact_state.last_inbound_at
				         AND excluded.last_inbound_message_id >
				         person_contact_state.last_inbound_message_id))
				THEN excluded.last_inbound_at
				ELSE person_contact_state.last_inbound_at END,
			last_inbound_message_id = CASE WHEN excluded.last_inbound_at IS NOT NULL
				AND (person_contact_state.last_inbound_at IS NULL
				     OR excluded.last_inbound_at > person_contact_state.last_inbound_at
				     OR (excluded.last_inbound_at =
				         person_contact_state.last_inbound_at
				         AND excluded.last_inbound_message_id >
				         person_contact_state.last_inbound_message_id))
				THEN excluded.last_inbound_message_id
				ELSE person_contact_state.last_inbound_message_id END,
			last_outbound_at = CASE WHEN excluded.last_outbound_at IS NOT NULL
				AND (person_contact_state.last_outbound_at IS NULL
				     OR excluded.last_outbound_at > person_contact_state.last_outbound_at
				     OR (excluded.last_outbound_at =
				         person_contact_state.last_outbound_at
				         AND excluded.last_outbound_message_id >
				         person_contact_state.last_outbound_message_id))
				THEN excluded.last_outbound_at
				ELSE person_contact_state.last_outbound_at END,
			last_outbound_message_id = CASE WHEN excluded.last_outbound_at IS NOT NULL
				AND (person_contact_state.last_outbound_at IS NULL
				     OR excluded.last_outbound_at > person_contact_state.last_outbound_at
				     OR (excluded.last_outbound_at =
				         person_contact_state.last_outbound_at
				         AND excluded.last_outbound_message_id >
				         person_contact_state.last_outbound_message_id))
				THEN excluded.last_outbound_message_id
				ELSE person_contact_state.last_outbound_message_id END,
			interaction_count = person_contact_state.interaction_count + 1,
			dirty_at = COALESCE(person_contact_state.dirty_at, excluded.dirty_at),
			computed_at = excluded.computed_at
	`
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, statement,
		personID,
		occurredAt, event.MessageID,
		occurredAt, event.MessageID, string(event.Channel),
		sourceID, event.OwnerAddress,
		inboundAt, inboundID,
		outboundAt, outboundID,
		insertIdentity, insertAccount, dirtyAt, now,
	); err != nil {
		return fmt.Errorf("apply contact addition for person %d: %w", personID, err)
	}
	return nil
}
