package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

type PersonIfExists string

const (
	PersonIfExistsError  PersonIfExists = "error"
	PersonIfExistsReturn PersonIfExists = "return"
)

type PersonEnsureStatus string

const (
	PersonEnsureCreated         PersonEnsureStatus = "created"
	PersonEnsureMatchedExisting PersonEnsureStatus = "matched_existing"
)

const (
	PersonCreateCodeAmbiguous          = "person_ambiguous"
	PersonCreateCodeMatchesParticipant = "person_matches_participant"
)

type PersonMatchBasis struct {
	Kind          ContactAddressKind `json:"kind"`
	Value         string             `json:"value"`
	Matched       string             `json:"matched" enum:"contact_point,participant,identifier,observation"`
	PersonID      *int64             `json:"person_id" nullable:"true" required:"false"`
	ParticipantID *int64             `json:"participant_id" nullable:"true" required:"false"`
}

type PersonUnappliedContact struct {
	Kind  ContactAddressKind `json:"kind"`
	Value string             `json:"value"`
	Type  string             `json:"type,omitzero"`
}

type PersonEnsureInfo struct {
	Status            PersonEnsureStatus       `json:"status" enum:"created,matched_existing"`
	MatchBasis        []PersonMatchBasis       `json:"match_basis"`
	UnappliedContacts []PersonUnappliedContact `json:"unapplied_contacts"`
}

type PersonCreateCandidate struct {
	PersonID      *int64 `json:"person_id" nullable:"true" required:"false"`
	ParticipantID *int64 `json:"participant_id" nullable:"true" required:"false"`
	Name          string `json:"name"`
}

type PersonAmbiguousError struct {
	Candidates []PersonCreateCandidate `json:"candidates"`
	MatchBasis []PersonMatchBasis      `json:"match_basis"`
}

func (e *PersonAmbiguousError) Error() string {
	return "contacts match multiple people or participant clusters"
}

// PersonCreateNext is promotion guidance for an unbound identity cluster.
// It is local to creation; the candidates list is a separate capability.
type PersonCreateNext struct {
	CLI []string            `json:"cli"`
	MCP PersonCreateMCPNext `json:"mcp"`
}

type PersonCreateMCPNext struct {
	Tool      string           `json:"tool"`
	Arguments map[string]int64 `json:"arguments"`
}

type PersonMatchesParticipantError struct {
	ParticipantID int64              `json:"participant_id"`
	MatchBasis    []PersonMatchBasis `json:"match_basis"`
	Next          *PersonCreateNext  `json:"next"`
}

func (e *PersonMatchesParticipantError) Error() string {
	return fmt.Sprintf("contacts match participant %d; use msgvault person promote %d", e.ParticipantID, e.ParticipantID)
}

// These lookups are shared by refusal and return mode. Refusal still
// selects curated contacts first and the lowest observed participant second.
// Each returns its SQL with the arguments in placeholder order.

// personCreateCuratedMatch matches current curated contact points that hold
// value. Its table alias is c.
func personCreateCuratedMatch(kind ContactAddressKind, value string) (string, []any) {
	return `c.address_kind = ? AND c.normalized_value = ?
		AND c.active_until IS NULL AND c.superseded_at IS NULL`, []any{kind, value}
}

// personCreateObservedMatches selects each participant that holds value as its
// primary address, an identifier, or a current contact observation, with the
// representation that matched.
func personCreateObservedMatches(point personCreateContactPoint) (string, []any) {
	kind, value := point.kind, point.normalized
	if kind == ContactAddressUsername {
		return `SELECT o.participant_id, 'observation' AS matched FROM participant_contact_observations o
			WHERE o.address_kind = ? AND o.normalized_value = ?
			  AND o.service_id = (SELECT id FROM communication_services WHERE slug = ?)
			  AND o.active_until IS NULL AND o.superseded_at IS NULL`, []any{kind, value, point.identifierType}
	}
	identifier := `LOWER(identifier_value) = ?`
	primary := `LOWER(email_address) = ?`
	if kind == ContactAddressPhone {
		primary = `phone_number = ?`
		if point.identifierType == PhoneIdentifierType {
			identifier = `identifier_type IN ('phone',` + nativePhoneIdentifierTypes + `) AND identifier_value = ?`
		}
	}
	return `SELECT id AS participant_id, 'participant' AS matched FROM participants WHERE ` + primary + `
		UNION
		SELECT participant_id, 'identifier' FROM participant_identifiers WHERE ` + identifier + `
		UNION
		SELECT o.participant_id, 'observation' FROM participant_contact_observations o
		WHERE o.address_kind = ? AND o.normalized_value = ?
		  AND o.active_until IS NULL AND o.superseded_at IS NULL`, []any{value, value, kind, value}
}

type personCreateMatches struct {
	basis                []PersonMatchBasis
	people, participants map[int64]bool
}

// collectPersonContactMatchesTx reads every stored representation. Link state
// is loaded only on an observed hit, and each component is resolved once.
func (s *Store) collectPersonContactMatchesTx(
	ctx context.Context, tx *loggedTx, points []personCreateContactPoint, formatted serviceFormattedContactOwners,
) (*personCreateMatches, error) {
	matches := &personCreateMatches{basis: []PersonMatchBasis{}, people: map[int64]bool{}, participants: map[int64]bool{}}
	type cluster struct {
		canonical int64
		people    []int64
	}
	var adj map[int64][]int64
	resolved := map[int64]*cluster{}
	resolve := func(id int64) (*cluster, error) {
		if result := resolved[id]; result != nil {
			return result, nil
		}
		if adj == nil {
			edges, err := s.loadLinkEdgesTxContext(ctx, tx)
			if err != nil {
				return nil, err
			}
			adj = buildAdjacency(edges)
		}
		members := slices.Sorted(maps.Keys(componentOfAdj(id, adj)))
		people, err := personIDsForParticipantsTx(ctx, tx, members)
		if err != nil {
			return nil, err
		}
		result := &cluster{canonical: members[0], people: people}
		for _, member := range members {
			resolved[member] = result
		}
		return result, nil
	}
	for _, point := range points {
		curatedSQL, curatedArgs := personCreateCuratedMatch(point.kind, point.normalized)
		if point.kind == ContactAddressUsername {
			curatedSQL += ` AND c.service_id = (SELECT id FROM communication_services WHERE slug = ?)`
			curatedArgs = append(curatedArgs, point.identifierType)
		}
		observedSQL, observedArgs := personCreateObservedMatches(point)
		rows, err := tx.QueryContext(ctx, `
			SELECT c.person_id, 0, 'contact_point' FROM person_contact_points c WHERE `+curatedSQL+`
			UNION
			SELECT 0, participant_id, matched FROM (`+observedSQL+`) observed
			ORDER BY 1, 2, 3`, append(curatedArgs, observedArgs...)...)
		if err != nil {
			return nil, fmt.Errorf("collect person contact matches: %w", err)
		}
		var found []PersonMatchBasis
		curated := false
		for rows.Next() {
			var personID, participantID int64
			match := PersonMatchBasis{Kind: point.kind, Value: point.normalized}
			if err := rows.Scan(&personID, &participantID, &match.Matched); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if personID > 0 {
				match.PersonID = new(personID)
				curated = true
			}
			if participantID > 0 {
				match.ParticipantID = new(participantID)
			}
			found = append(found, match)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("read person contact matches: %w", err)
		}
		// Values a service stored in its own form, such as Telegram phones
		// kept as typed or Matrix emails kept with their case, are matched the
		// same way refusal mode matches them.
		key := serviceFormattedContactKey(point.kind, point.normalized)
		for _, owner := range formatted.persons[key] {
			found = append(found, PersonMatchBasis{
				Kind: point.kind, Value: point.normalized, Matched: "contact_point", PersonID: new(owner.id),
			})
			curated = true
		}
		for _, owner := range formatted.participants[key] {
			found = append(found, PersonMatchBasis{
				Kind: point.kind, Value: point.normalized, Matched: "observation", ParticipantID: new(owner.id),
			})
		}
		for _, match := range found {
			if match.PersonID != nil {
				matches.basis = append(matches.basis, match)
				matches.people[*match.PersonID] = true
				continue
			}
			component, err := resolve(*match.ParticipantID)
			if err != nil {
				return nil, err
			}
			if len(component.people) == 0 {
				// Curated ownership suppresses only redundant unbound evidence
				// on this contact. Bound people and other contacts still count.
				if !curated {
					matches.basis = append(matches.basis, match)
					matches.participants[component.canonical] = true
				}
			} else {
				for _, id := range component.people {
					bound := match
					bound.PersonID = new(id)
					matches.basis = append(matches.basis, bound)
					matches.people[id] = true
				}
			}
		}
	}
	return matches, nil
}

func (s *Store) resolvePersonCreateMatchesTx(ctx context.Context, tx *loggedTx, points []personCreateContactPoint, matches *personCreateMatches) (*Person, error) {
	people := slices.Sorted(maps.Keys(matches.people))
	participants := slices.Sorted(maps.Keys(matches.participants))
	if len(people) == 1 && len(participants) == 0 {
		person, err := s.getPersonTx(ctx, tx, people[0])
		if err != nil {
			return nil, err
		}
		info := &PersonEnsureInfo{Status: PersonEnsureMatchedExisting, MatchBasis: matches.basis, UnappliedContacts: []PersonUnappliedContact{}}
		for _, point := range points {
			matched := false
			for _, match := range matches.basis {
				if match.Kind == point.kind && match.Value == point.normalized {
					matched = true
					break
				}
			}
			if !matched {
				info.UnappliedContacts = append(info.UnappliedContacts, PersonUnappliedContact{Kind: point.kind, Value: point.value, Type: point.typeToken})
			}
		}
		person.Ensure = info
		return person, nil
	}
	if len(people) == 0 && len(participants) == 1 {
		id := participants[0]
		return nil, &PersonMatchesParticipantError{ParticipantID: id, MatchBasis: matches.basis, Next: &PersonCreateNext{CLI: []string{"msgvault", string(AttributeObjectPerson), "promote", strconv.FormatInt(id, 10), "--json"}, MCP: PersonCreateMCPNext{Tool: "promote_person", Arguments: map[string]int64{"participant_id": id}}}}
	}
	candidates := []PersonCreateCandidate{}
	const personTable = "persons"
	for _, group := range []struct {
		ids   []int64
		table string
	}{{people, personTable}, {participants, "participants"}} {
		for _, id := range group.ids {
			candidate := PersonCreateCandidate{}
			if group.table == personTable {
				candidate.PersonID = new(id)
			} else {
				candidate.ParticipantID = new(id)
			}
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(display_name, '') FROM `+group.table+` WHERE id = ?`, id).Scan(&candidate.Name); err != nil {
				return nil, fmt.Errorf("load creation match name: %w", err)
			}
			candidates = append(candidates, candidate)
		}
	}
	return nil, &PersonAmbiguousError{Candidates: candidates, MatchBasis: matches.basis}
}
