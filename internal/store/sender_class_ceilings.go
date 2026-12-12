package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/senderclass"
)

// Ceiling lookup target kinds, matched by the requested CTE in SQL.
const (
	ceilingTargetParticipant = "participant"
	ceilingTargetPerson      = "person"
)

type SenderClassCeilings struct {
	Participants map[int64]senderclass.Relationship
	Persons      map[int64]senderclass.Relationship
}

type ceilingRow struct {
	kind    string
	id      int64
	address string
}

func (c SenderClassCeilings) of(kind string) map[int64]senderclass.Relationship {
	if kind == ceilingTargetPerson {
		return c.Persons
	}
	return c.Participants
}

// unfoldableAddress reports an address containing a non-ASCII rune with
// distinct Unicode case forms (such as É or é). SQLite's ASCII-only LOWER
// cannot match non-ASCII case across recorded envelopes or participant rows,
// so a negative ("none") result for such an address cannot be trusted.
func unfoldableAddress(address string) bool {
	for _, r := range address {
		if r >= utf8.RuneSelf && (unicode.ToLower(r) != r || unicode.ToUpper(r) != r || unicode.SimpleFold(r) != r) {
			return true
		}
	}
	return false
}

// SenderClassCeilingsContext derives ceilings from exact participant primary addresses,
// explicitly bound person members, and a person's current saved email
// contact points (user-entered or imported from an address book). Link
// clusters, aliases, inferred contact points, names, profile text, and activity
// tiers cannot transfer trust.
// The entire bounded lookup shares one snapshot and source scope. A missing
// target with no valid qualifying email address is omitted, as is a target
// with an unfoldable address and no positive result; errors return no partial result.
func (s *Store) SenderClassCeilingsContext(ctx context.Context, participantIDs, personIDs, allowedSourceIDs []int64) (SenderClassCeilings, error) {
	if err := ctx.Err(); err != nil {
		return SenderClassCeilings{}, err
	}
	out := SenderClassCeilings{Participants: map[int64]senderclass.Relationship{}, Persons: map[int64]senderclass.Relationship{}}
	var values []string
	var args []any
	for kind, ids := range map[string][]int64{ceilingTargetParticipant: participantIDs, ceilingTargetPerson: personIDs} {
		for _, id := range ids {
			if id <= 0 {
				return SenderClassCeilings{}, errors.New("sender ceiling target id must be positive")
			}
			values = append(values, "('"+kind+"',CAST(? AS BIGINT))")
			args = append(args, id)
		}
	}
	if len(values) == 0 {
		return out, nil
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return SenderClassCeilings{}, err
	}
	defer release()
	rows, err := ReadDBContext(ctx, s.DB()).QueryContext(ctx, s.Rebind(`WITH requested(kind,target_id) AS (VALUES `+strings.Join(values, ",")+`)
		SELECT r.kind,r.target_id,COALESCE(p.email_address,'') FROM requested r
		JOIN participants p ON r.kind='participant' AND p.id=r.target_id
		UNION ALL
		SELECT r.kind,r.target_id,COALESCE(p.email_address,'') FROM requested r
		JOIN person_participants pp ON r.kind='person' AND pp.person_id=r.target_id JOIN participants p ON p.id=pp.participant_id
		UNION ALL
		SELECT r.kind,r.target_id,cp.normalized_value FROM requested r
		JOIN person_contact_points cp ON r.kind='person' AND cp.person_id=r.target_id
		WHERE cp.address_kind='email' AND cp.service_id IS NULL AND cp.active_until IS NULL AND cp.superseded_at IS NULL
		AND cp.source IN ('user','carddav_import','vcard_import')
		LIMIT 5001`), args...)
	if err != nil {
		return SenderClassCeilings{}, fmt.Errorf("read sender ceiling identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var targets, omitted []ceilingRow
	var addresses []string
	rowCount := 0
	for rows.Next() {
		var row ceilingRow
		if err := rows.Scan(&row.kind, &row.id, &row.address); err != nil {
			return SenderClassCeilings{}, err
		}
		rowCount++
		if rowCount > 5000 {
			return SenderClassCeilings{}, ErrSenderRelationshipLimit
		}
		row.address = strings.TrimSpace(row.address)
		unfoldable := unfoldableAddress(row.address)
		row.address = strings.ToLower(row.address)
		if !validSenderRelationshipAddress(row.address) {
			continue
		}
		if unfoldable {
			omitted = append(omitted, row)
		} else if _, exists := out.of(row.kind)[row.id]; !exists {
			out.of(row.kind)[row.id] = senderclass.RelationshipNone
		}
		targets = append(targets, row)
		addresses = append(addresses, row.address)
	}
	if err := rows.Err(); err != nil {
		return SenderClassCeilings{}, err
	}
	_ = rows.Close()
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	evidence := map[string]SenderRelationshipEvidence{}
	for start := 0; start < len(addresses); start += MaxSenderRelationshipAddresses {
		batch, err := s.SenderRelationships(ctx, addresses[start:min(start+MaxSenderRelationshipAddresses, len(addresses))], allowedSourceIDs)
		if err != nil {
			return SenderClassCeilings{}, err
		}
		maps.Copy(evidence, batch)
	}
	for _, target := range targets {
		ceiling := senderclass.Relationship(evidence[target.address].Relationship)
		if ceiling != senderclass.RelationshipContact && ceiling != senderclass.RelationshipKnown {
			continue
		}
		if result := out.of(target.kind); result[target.id] != senderclass.RelationshipContact {
			result[target.id] = ceiling
		}
	}
	for _, row := range omitted {
		if result := out.of(row.kind); result[row.id] != senderclass.RelationshipContact && result[row.id] != senderclass.RelationshipKnown {
			delete(result, row.id)
		}
	}
	return out, nil
}

// SenderCeilingReadout is omitted when a bounded lookup is unavailable.
type SenderCeilingReadout struct {
	SenderClassCeiling      senderclass.Relationship `json:"sender_class_ceiling,omitempty" enum:"contact,known,none"`
	SenderClassCeilingBasis senderclass.Basis        `json:"sender_class_ceiling_basis,omitempty" enum:"curated_person,owner_sent_to,no_relationship"`
}

func SenderCeiling(ceiling senderclass.Relationship) SenderCeilingReadout {
	switch ceiling {
	case senderclass.RelationshipContact:
		return SenderCeilingReadout{ceiling, senderclass.CuratedPerson}
	case senderclass.RelationshipKnown:
		return SenderCeilingReadout{ceiling, senderclass.OwnerSentTo}
	case senderclass.RelationshipNone:
		return SenderCeilingReadout{ceiling, senderclass.NoRelationship}
	default:
		return SenderCeilingReadout{}
	}
}
