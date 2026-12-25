package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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

const savedPoint = `c.service_id IS NULL AND c.scope_kind IS NULL AND c.scope_value IS NULL
 AND (c.source = 'user' OR (c.source = 'enrichment' AND c.source_ref IS NULL))`

// Use the same eligible evidence for discovery, ownership, and retention.
func (s *Store) observedContacts() string {
	return s.observedContactsOfKind(ContactAddressEmail) + `
 UNION ALL ` + s.observedContactsOfKind(ContactAddressPhone)
}

// observedContactsOfKind selects the observed emails or phones. Its values are
// the expressions that the archive indexes, except for phones of participants
// and identifiers. Observations a service stored in its own format do not match
// here; loadSaved finds them.
func (s *Store) observedContactsOfKind(kind ContactAddressKind) string {
	const phoneIdentifier = `(i.identifier_value LIKE '+%' AND i.identifier_value NOT LIKE '%@%')`
	column, identifiers, normalize := "p.email_address", "NOT "+phoneIdentifier, func(value string) string { return "LOWER(" + value + ")" }
	if kind == ContactAddressPhone {
		column, identifiers, normalize = "p.phone_number", phoneIdentifier, StrippedPhoneSQL
	}
	literal := "'" + string(kind) + "'"
	return `SELECT p.id AS participant_id, ` + literal + ` AS kind, ` + normalize(column) + ` AS value FROM participants p
 WHERE ` + column + ` IS NOT NULL AND ` + FullParticipantValueWhere("p.id", literal, column) + `
 UNION ALL SELECT i.participant_id, ` + literal + `, ` + normalize("i.identifier_value") + ` FROM participant_identifiers i
 WHERE ` + identifiers + ` AND ` + s.fullParticipantIdentifierWhere("i") + `
 UNION ALL SELECT o.participant_id, ` + literal + `, o.normalized_value FROM participant_contact_observations o
 WHERE o.address_kind=` + literal + ` AND o.active_until IS NULL AND o.superseded_at IS NULL
 AND ` + savedObservationWhere()
}

// Teams imports keep unverified claims without a source reference.
// Only verified resolution also sets the participant's primary email.
func savedObservationWhere() string {
	return FullObservationWhere("o") + `
 AND NOT (o.address_kind='email' AND o.source_ref IS NULL AND EXISTS (
 SELECT 1 FROM sources src JOIN participants member ON member.id=o.participant_id
 WHERE src.id=o.source_id AND src.source_type='teams' AND COALESCE(LOWER(member.email_address),'')<>o.normalized_value))`
}

func (s *Store) normalizedMemberContacts(ctx context.Context, q *loggedTx, members []int64) ([]personCreateContactPoint, error) {
	placeholders, args := sortedIDPlaceholders(members)
	rows, err := q.QueryContext(ctx, `SELECT kind, value FROM (`+s.observedContacts()+`) o WHERE participant_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var points []personCreateContactPoint
	for rows.Next() {
		var point personCreateContactPoint
		if err := rows.Scan(&point.kind, &point.value); err != nil {
			return nil, err
		}
		point.normalized, err = NormalizeServiceValue(nil, point.kind, point.value)
		if errors.Is(err, ErrNormalizationRejected) {
			continue
		}
		if err != nil {
			return nil, err
		}
		points = append(points, point)
	}
	return points, rows.Err()
}

func (s *Store) savedContactObservations(kind ContactAddressKind, value string, extra []contactOwner) (string, []any) {
	observed := `SELECT participant_id FROM (` + s.observedContactsOfKind(kind) + `) eligible WHERE value = ?`
	args := []any{value}
	if participants := extra; len(participants) > 0 {
		ids := make([]int64, len(participants))
		for i, participant := range participants {
			ids[i] = participant.id
		}
		placeholders, values := sortedIDPlaceholders(ids)
		observed += " UNION ALL SELECT id FROM participants WHERE id IN (" + placeholders + ")"
		args = append(args, values...)
	}
	return observed, args
}

func loadSaved(ctx context.Context, tx *loggedTx, owners *serviceFormattedContactOwners) error {
	owners.persons = make(map[string][]contactOwner)
	owners.participants = make(map[string][]contactOwner)
	return owners.loadWhere(ctx, tx, []personCreateContactPoint{{kind: ContactAddressPhone}, {kind: ContactAddressEmail}}, savedObservationWhere())
}

// savedContactOwner returns a single owner across the whole component.
// Imported points can rule out a match but cannot establish one on their own.
func (s *Store) savedContactOwner(ctx context.Context, q *loggedTx, members []int64, formatted *serviceFormattedContactOwners) (int64, error) {
	var owner int64
	var eligible bool
	points, err := s.normalizedMemberContacts(ctx, q, members)
	if err != nil {
		return 0, err
	}
	seen := make(map[string]bool)
	for _, point := range points {
		kind, value := point.kind, point.normalized
		if formatted.persons == nil {
			if err := loadSaved(ctx, q, formatted); err != nil {
				return 0, err
			}
		}
		key := serviceFormattedContactKey(kind, value)
		if seen[key] {
			continue
		}
		seen[key] = true
		match, args := personCreateCuratedMatch(kind, value)
		observed, observedArgs := s.savedContactObservations(kind, value, formatted.participants[key])
		var first, last, saved sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT MIN(person_id), MAX(person_id), MAX(saved) FROM (
			SELECT c.person_id, CASE WHEN `+savedPoint+` THEN 1 ELSE 0 END AS saved
			FROM person_contact_points c WHERE `+match+`
			UNION ALL
			SELECT pp.person_id, 0 FROM person_participants pp
			JOIN (`+observed+`) o ON o.participant_id = pp.participant_id
		) owners`, append(args, observedArgs...)...).Scan(&first, &last, &saved)
		if err != nil {
			return 0, err
		}
		for _, other := range formatted.persons[key] {
			if owner != 0 && other.id != owner {
				return 0, nil
			}
			owner = other.id
		}
		if !first.Valid {
			continue
		}
		if first.Int64 != last.Int64 || owner != 0 && owner != first.Int64 {
			return 0, nil
		}
		owner = first.Int64
		eligible = eligible || saved.Int64 == 1
	}
	if !eligible {
		return 0, nil
	}
	return owner, nil
}

// AttachSavedContacts retries unmatched senders after each successful import.
func (s *Store) AttachSavedContacts(ctx context.Context) {
	if writableSnapshot(ctx, s.db.DB) != nil {
		return
	}
	if err := s.attachSavedContacts(ctx); err != nil {
		slog.WarnContext(ctx, "Could not attach participants to saved contacts", "error", err)
	}
}

const savedContactPoints = `
        SELECT c.address_kind, c.normalized_value FROM person_contact_points c
        WHERE c.active_until IS NULL AND c.superseded_at IS NULL AND ` + savedPoint

func (s *Store) savedContactCandidates() string {
	return `WITH saved AS (` + savedContactPoints + `)
    SELECT o.participant_id FROM (` + s.observedContacts() + `) o
    JOIN saved c ON c.address_kind = o.kind AND c.normalized_value = o.value
    WHERE NOT EXISTS (SELECT 1 FROM person_participants WHERE participant_id = o.participant_id)
    GROUP BY o.participant_id`
}

func (s *Store) savedContactCandidateIDs(ctx context.Context, tx *loggedTx, formatted *serviceFormattedContactOwners) ([]int64, error) {
	if err := loadSaved(ctx, tx, formatted); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, s.savedContactCandidates())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids, err := scanInt64Rows(rows)
	if err != nil {
		return nil, err
	}
	if len(formatted.participants) == 0 {
		slices.Sort(ids)
		return ids, nil
	}
	saved, err := tx.QueryContext(ctx, savedContactPoints)
	if err != nil {
		return nil, err
	}
	defer func() { _ = saved.Close() }()
	var matches []int64
	for saved.Next() {
		var kind ContactAddressKind
		var value string
		if err := saved.Scan(&kind, &value); err != nil {
			return nil, err
		}
		for _, participant := range formatted.participants[serviceFormattedContactKey(kind, value)] {
			matches = append(matches, participant.id)
		}
	}
	if err := saved.Err(); err != nil {
		return nil, err
	}
	// Keep attached owners in formatted for ambiguity checks.
	for batch := range slices.Chunk(matches, 500) {
		placeholders, args := sortedIDPlaceholders(batch)
		unbound, err := tx.QueryContext(ctx, `SELECT p.id FROM participants p WHERE p.id IN (`+placeholders+`)
			AND NOT EXISTS (SELECT 1 FROM person_participants pp WHERE pp.participant_id = p.id)`, args...)
		if err != nil {
			return nil, err
		}
		extra, err := scanInt64Rows(unbound)
		_ = unbound.Close()
		if err != nil {
			return nil, err
		}
		ids = append(ids, extra...)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (s *Store) attachSavedContacts(ctx context.Context) error {
	// Idle imports can already hold a shared policy fence. Check for a
	// unique match first, then resolve it again under the write locks.
	var pending bool
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		pending, err = s.matchSavedContactsTx(ctx, tx, false)
		return err
	})
	if err != nil || !pending {
		return err
	}
	return s.withPolicyAttributionTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockParticipantDirectoryMutationTxContext(ctx, tx); err != nil {
			return err
		}
		_, err := s.matchSavedContactsTx(ctx, tx, true)
		return err
	})
}

func (s *Store) matchSavedContactsTx(ctx context.Context, tx *loggedTx, apply bool) (bool, error) {
	var formatted serviceFormattedContactOwners
	candidates, err := s.savedContactCandidateIDs(ctx, tx, &formatted)
	if err != nil {
		return false, err
	}
	changed := make(cardDAVPersonSet)
	for _, id := range candidates {
		members, err := s.linkedMembersTx(ctx, tx, id)
		if err != nil {
			return false, err
		}
		bound, err := personIDsForParticipantsTx(ctx, tx, members)
		if err != nil {
			return false, err
		}
		if len(bound) != 0 {
			continue
		}
		owner, err := s.savedContactOwner(ctx, tx, members, &formatted)
		if err != nil {
			return false, err
		}
		if owner == 0 {
			continue
		}
		if !apply {
			return true, nil
		}
		inserted, err := s.bindPersonParticipantsOwnedTx(ctx, tx, owner, members, personMemberOwner{match: true})
		if err != nil {
			return false, err
		}
		if inserted {
			changed[owner] = struct{}{}
		}
	}
	return len(changed) != 0, s.finishAutomaticMemberChangesTx(ctx, tx, changed)
}

// personCreateObservedMatches selects each participant that holds value as its
// primary address, an identifier, or a current contact observation, with the
// representation that matched.
func personCreateObservedMatches(kind ContactAddressKind, value string) (string, []any) {
	primary := `LOWER(email_address) = ?`
	if kind == ContactAddressPhone {
		primary = `phone_number = ?`
	}
	return `SELECT id AS participant_id, 'participant' AS matched FROM participants WHERE ` + primary + `
		UNION
		SELECT participant_id, 'identifier' FROM participant_identifiers WHERE LOWER(identifier_value) = ?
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
		observedSQL, observedArgs := personCreateObservedMatches(point.kind, point.normalized)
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
