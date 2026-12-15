package store

import (
	"context"
	"fmt"
)

// CardDAVParticipantContact is a primary address for a newly published card.
// It remains attached to the participant, separate from saved contact points.
type CardDAVParticipantContact struct {
	ParticipantID int64              `json:"participant_id"`
	Kind          ContactAddressKind `json:"kind"`
	Value         string             `json:"value"`
}

func (s *Store) initialCardDAVContactsTx(ctx context.Context, tx *loggedTx, personID int64) ([]CardDAVParticipantContact, error) {
	var members []ParticipantIdentityMember
	const manual = `SELECT participant_id FROM person_participants WHERE person_id = ? AND NOT carddav_owned`
	if err := s.readParticipantIdentityMembers(ctx, tx.callerTransaction(), &members, manual, []any{personID}, true); err != nil {
		return nil, err
	}

	var points []personCreateContactPoint
	owners := make(map[string]int64)
	add := func(id int64, point personCreateContactPoint) {
		key := serviceFormattedContactKey(point.kind, point.normalized)
		if _, seen := owners[key]; !seen {
			owners[key] = id
			points = append(points, point)
		}
	}
	for _, member := range members {
		// Require a bare mailbox and a recognizable international number.
		// Normalization alone can accept opaque identifiers containing digits.
		if member.Email != "" {
			email, err := newPersonCreateContactPoint(ContactAddressEmail, PersonCreateContact{Value: member.Email})
			if err == nil {
				add(member.ParticipantID, email)
			}
		}
		if phone, ok := cardDAVParticipantAddressValue(ContactAddressPhone, member.Phone); ok {
			add(member.ParticipantID, personCreateContactPoint{kind: phone.kind, normalized: phone.value})
		}
	}

	if len(points) == 0 {
		return nil, nil
	}
	// Claiming an identifier of a participant bound elsewhere could displace
	// that person's automatic binding on the next reconciliation.
	var holders cardDAVParticipantHolders
	if err := holders.load(ctx, tx); err != nil {
		return nil, err
	}
	// A saved point already renders on its own person's card. Never copy it
	// onto another person's card either, even under a service-specific spelling.
	formatted, err := s.loadServiceFormattedContactOwnersTx(ctx, tx, points, false)
	if err != nil {
		return nil, err
	}
	var contacts []CardDAVParticipantContact
	for _, point := range points {
		key := serviceFormattedContactKey(point.kind, point.normalized)
		people := holders.people[cardDAVParticipantAddress{point.kind, point.normalized}]
		if len(formatted.persons[key]) > 0 || len(people) > 1 || len(people) == 1 && people[0] != personID {
			continue
		}
		where, args := personCreateCuratedMatch(point.kind, point.normalized)
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_contact_points c WHERE `+where+`)`, args...).Scan(&held); err != nil {
			return nil, fmt.Errorf("check published contact owner: %w", err)
		}
		if !held {
			contacts = append(contacts, CardDAVParticipantContact{ParticipantID: owners[key], Kind: point.kind, Value: point.normalized})
		}
	}
	return contacts, nil
}
