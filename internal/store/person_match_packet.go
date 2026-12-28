package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/personmatch"
)

type PersonMatchPairSummaries struct {
	Left      personmatch.PairEndpoint
	Right     personmatch.PairEndpoint
	Truncated bool
	// LeftGuardIdentifiers and RightGuardIdentifiers hold stable IDs that
	// only the local conflict guard reads. Packets never copy them.
	LeftGuardIdentifiers  []personmatch.PairIdentifier
	RightGuardIdentifiers []personmatch.PairIdentifier
}

// PersonMatchPairSummariesContext reads only the two participant identity
// summaries for a consented scoring packet. It never reads messages or notes.
func (s *Store) PersonMatchPairSummariesContext(ctx context.Context, leftID, rightID int64) (PersonMatchPairSummaries, error) {
	return s.personMatchPairSummariesContext(ctx, s.db, leftID, rightID)
}

func (s *Store) personMatchPairSummariesContext(ctx context.Context, q identityMatchReviewQuerier, leftID, rightID int64) (PersonMatchPairSummaries, error) {
	if leftID <= 0 || rightID <= 0 || leftID == rightID {
		return PersonMatchPairSummaries{}, errors.New("invalid person match participant pair")
	}
	result := PersonMatchPairSummaries{
		Left:  personmatch.PairEndpoint{Kind: "participant", Identifiers: []personmatch.PairIdentifier{}},
		Right: personmatch.PairEndpoint{Kind: "participant", Identifiers: []personmatch.PairIdentifier{}},
	}
	rows, err := q.QueryContext(ctx, `SELECT id, CASE WHEN `+FullParticipantNameWhere("participants.id", "participants.display_name")+` THEN display_name END,
 CASE WHEN `+FullParticipantValueWhere("participants.id", "'email'", "participants.email_address")+` THEN email_address END,
 CASE WHEN `+FullParticipantValueWhere("participants.id", "'phone'", "participants.phone_number")+` THEN phone_number END
 FROM participants WHERE id IN (?, ?)`, leftID, rightID)
	if err != nil {
		return result, fmt.Errorf("read person match pair: %w", err)
	}
	seen := map[int64]bool{}
	for rows.Next() {
		var id int64
		var name, email, phone sql.NullString
		if err := rows.Scan(&id, &name, &email, &phone); err != nil {
			_ = rows.Close()
			return result, err
		}
		var endpoint *personmatch.PairEndpoint
		if id == leftID {
			endpoint = &result.Left
		} else {
			endpoint = &result.Right
		}
		endpoint.DisplayName = boundedIdentityField(name.String, 128, &result.Truncated)
		endpoint.Email = boundedIdentityField(email.String, 256, &result.Truncated)
		endpoint.Phone = boundedIdentityField(phone.String, 64, &result.Truncated)
		seen[id] = true
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return result, err
	}
	if !seen[leftID] || !seen[rightID] {
		return result, ErrIdentityMatchEndpointNotFound
	}
	for _, participantID := range []int64{leftID, rightID} {
		rows, err = q.QueryContext(ctx, `SELECT pi.participant_id, pi.identifier_type, pi.identifier_value,
		COALESCE(cs.slug, ''), COALESCE(pi.scope_kind, ''), COALESCE(pi.scope_value, '')
		FROM participant_identifiers pi LEFT JOIN communication_services cs ON cs.id = pi.service_id
		WHERE pi.participant_id = ? AND `+s.fullParticipantIdentifierWhere("pi")+` ORDER BY pi.id LIMIT 65`, participantID)
		if err != nil {
			return result, fmt.Errorf("read person match pair identifiers: %w", err)
		}
		identifierRows := 0
		for rows.Next() {
			identifierRows++
			var id int64
			var kind, value, serviceSlug, scopeKind, scopeValue string
			if err := rows.Scan(&id, &kind, &value, &serviceSlug, &scopeKind, &scopeValue); err != nil {
				_ = rows.Close()
				return result, err
			}
			result.addIdentifier(id == leftID, kind, value, serviceSlug, scopeKind, scopeValue)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return result, err
		}
		if identifierRows >= 65 {
			result.Truncated = true
		}
	}
	return result, err
}

func (s *PersonMatchPairSummaries) addIdentifier(left bool, kind, value, serviceSlug, scopeKind, scopeValue string) {
	endpoint, guard := &s.Right, &s.RightGuardIdentifiers
	if left {
		endpoint, guard = &s.Left, &s.LeftGuardIdentifiers
	}
	identifiers := &endpoint.Identifiers
	if guardOnlyIdentifierType(kind) {
		identifiers = guard
	} else if !scorableIdentifierType(kind) {
		return
	} else if len(*identifiers) >= 8 {
		s.Truncated = true
		return
	}
	*identifiers = append(*identifiers, personmatch.PairIdentifier{
		Type: kind, Value: boundedIdentityField(value, 256, &s.Truncated),
		ServiceSlug: boundedIdentityField(serviceSlug, 128, &s.Truncated),
		ScopeKind:   scopeKind, ScopeValue: boundedIdentityField(scopeValue, 128, &s.Truncated),
	})
}

func boundedIdentityField(value string, maxRunes int, truncated *bool) string {
	prefix := textcut.PrefixRunes(value, maxRunes)
	if len(prefix) < len(value) {
		*truncated = true
	}
	return prefix
}

func scorableIdentifierType(kind string) bool {
	switch kind {
	case "email", "phone", sourceTypeBeeper, "apple_id", "whatsapp", "imessage":
		return true
	default:
		return false
	}
}

// guardOnlyIdentifierType reports stable IDs that may block a match locally
// but must never be disclosed to the scorer.
func guardOnlyIdentifierType(kind string) bool {
	return kind == "signal_aci"
}
