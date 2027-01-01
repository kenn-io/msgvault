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
	"strings"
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

// A service point counts when its service stores an ordinary phone number.
const savedPoint = `c.scope_kind IS NULL AND c.scope_value IS NULL
 AND (c.service_id IS NULL OR c.address_kind = 'phone'
 AND c.normalization IN ('` + NormalizationPhoneE164 + `', '` + NormalizationByAddressKind + `'))
 AND (c.source = 'user' OR (c.source = 'enrichment' AND c.source_ref IS NULL))`

// observedContacts selects each participant's primary addresses, identifiers,
// and current observations, with each value as its index stores it. Eligible
// keeps the evidence that discovery, ownership, and retention may use.
func (s *Store) observedContacts(eligible bool) string {
	only := func(where string) string {
		if !eligible {
			return ""
		}
		return " AND " + where
	}
	return `SELECT p.id AS participant_id, 'participant' AS matched, 'email' AS kind, LOWER(p.email_address) AS value
 FROM participants p WHERE p.email_address IS NOT NULL` + only(FullParticipantValueWhere("p.id", "'email'", "p.email_address")) + `
 UNION ALL SELECT p.id, 'participant', 'phone', p.phone_number
 FROM participants p WHERE p.phone_number IS NOT NULL` + only(FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")) + `
 UNION ALL SELECT i.participant_id, 'identifier',
 CASE WHEN i.identifier_value LIKE '+%' AND i.identifier_value NOT LIKE '%@%' THEN 'phone' ELSE 'email' END,
 LOWER(i.identifier_value) FROM participant_identifiers i WHERE TRUE` + only(s.fullParticipantIdentifierWhere("i")) + `
 UNION ALL SELECT o.participant_id, 'observation', o.address_kind, o.normalized_value
 FROM participant_contact_observations o
 WHERE o.address_kind IN ('email','phone') AND o.active_until IS NULL AND o.superseded_at IS NULL` + only(savedObservationWhere())
}

// Teams imports keep unverified claims without a source reference.
// Only verified resolution also sets the participant's primary email.
func savedObservationWhere() string {
	return FullObservationWhere("o") + `
 AND NOT (o.address_kind='email' AND o.source_ref IS NULL AND EXISTS (
 SELECT 1 FROM sources src JOIN participants member ON member.id=o.participant_id
 WHERE src.id=o.source_id AND src.source_type='teams' AND COALESCE(LOWER(member.email_address),'')<>o.normalized_value))`
}

// cardDAVIMessageCloudPhone returns the number in a Beeper iMessage user ID,
// or "" for any other ID.
func cardDAVIMessageCloudPhone(user string) string {
	if match := cardDAVIMessageCloudID.FindStringSubmatch(user); match != nil {
		return match[1]
	}
	return ""
}

func (s *Store) normalizedMemberContacts(ctx context.Context, q *loggedTx, members []int64) ([]personCreateContactPoint, error) {
	placeholders, args := sortedIDPlaceholders(members)
	rows, err := q.QueryContext(ctx, `SELECT kind, value, CAST(NULL AS TEXT) FROM (`+s.observedContacts(true)+`) o
		WHERE participant_id IN (`+placeholders+`)
		UNION ALL SELECT 'phone', '', `+s.cardDAVIMessageCloudUserSQL()+` FROM participant_identifiers pi
		WHERE pi.participant_id IN (`+placeholders+`) AND pi.identifier_type = 'beeper'
		AND pi.scope_kind IS NULL AND pi.scope_value IS NULL`, slices.Concat(args, args)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var points []personCreateContactPoint
	seen := make(map[string]bool)
	for rows.Next() {
		var point personCreateContactPoint
		var user *string
		if err := rows.Scan(&point.kind, &point.value, &user); err != nil {
			return nil, err
		}
		if user != nil {
			point.value = cardDAVIMessageCloudPhone(*user)
		}
		point.normalized, err = NormalizeServiceValue(nil, point.kind, point.value)
		if errors.Is(err, ErrNormalizationRejected) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if key := serviceFormattedContactKey(point.kind, point.normalized); !seen[key] {
			seen[key] = true
			points = append(points, point)
		}
	}
	return points, rows.Err()
}

// loadSaved reads the holders of each kind in points once, so a pass with no
// phone number never reads Beeper iMessage IDs.
func (s *Store) loadSaved(ctx context.Context, tx *loggedTx, owners *serviceFormattedContactOwners, points []personCreateContactPoint) error {
	if owners.loaded == nil {
		owners.loaded = make(map[ContactAddressKind]bool)
		owners.persons = make(map[string][]contactOwner)
		owners.participants = make(map[string][]contactOwner)
	}
	var missing []personCreateContactPoint
	for _, point := range points {
		if !owners.loaded[point.kind] {
			owners.loaded[point.kind] = true
			missing = append(missing, point)
		}
	}
	return owners.loadWhere(ctx, tx, missing, savedObservationWhere(), s.cardDAVIMessageCloudUserSQL())
}

// savedByPerson reports whether person saved one of the addresses.
func savedByPerson(ctx context.Context, tx *loggedTx, person int64, points []personCreateContactPoint) (bool, error) {
	for _, point := range points {
		var saved bool
		match, args := personCreateCuratedMatch(point.kind, point.normalized)
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_contact_points c
			WHERE `+match+` AND `+savedPoint+` AND c.person_id = ?)`, append(args, person)...).Scan(&saved)
		if err != nil || saved {
			return saved, err
		}
	}
	return false, nil
}

// formattedPhoneHeldElsewhere reports whether another person's attached sender
// stores one of the numbers with separators, which no index finds.
func (s *Store) formattedPhoneHeldElsewhere(ctx context.Context, q *loggedTx, owner int64, points []personCreateContactPoint) (bool, error) {
	for _, point := range points {
		if point.kind != ContactAddressPhone {
			continue
		}
		var held bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM (`+s.observedContacts(true)+`) o
			WHERE participant_id IN (SELECT participant_id FROM person_participants WHERE person_id <> ?)
			AND kind = 'phone' AND `+StrippedPhoneSQL("value")+` = ?)`, owner, point.normalized).Scan(&held)
		if err != nil || held {
			return held, err
		}
	}
	return false, nil
}

// savedContactOwner returns a single owner across the whole component.
// Imported points can rule out a match but cannot establish one on their own.
func (s *Store) savedContactOwner(ctx context.Context, q *loggedTx, members []int64, formatted *serviceFormattedContactOwners) (int64, error) {
	points, err := s.normalizedMemberContacts(ctx, q, members)
	if err != nil {
		return 0, err
	}
	if err := s.loadSaved(ctx, q, formatted, points); err != nil {
		return 0, err
	}
	matches, err := s.collectPersonContactMatchesTx(ctx, q, points, *formatted, true)
	if err != nil || len(matches.people) != 1 {
		return 0, err
	}
	owner := slices.Collect(maps.Keys(matches.people))[0]
	saved, err := savedByPerson(ctx, q, owner, points)
	if err != nil || !saved {
		return 0, err
	}
	held, err := s.formattedPhoneHeldElsewhere(ctx, q, owner, points)
	if err != nil || held {
		return 0, err
	}
	rejected, err := s.savedContactOwnerRejectedTx(ctx, q, owner, members)
	if err != nil || rejected {
		return 0, err
	}
	return owner, nil
}

func (s *Store) suppressPersonParticipantMatchTx(
	ctx context.Context, tx *loggedTx, personID, participantID int64,
) error {
	leftKind, leftID, rightKind, rightID, err := canonicalMatchEndpoints(
		IdentityMatchParticipant, participantID, IdentityMatchPerson, personID,
	)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE identity_match_candidates
		SET state = ?, application_pending = FALSE, decided_by = 'user',
		    decided_at = `+s.dialect.Now()+`, updated_at = `+s.dialect.Now()+`
		WHERE left_kind = ? AND left_id = ? AND right_kind = ? AND right_id = ?
		  AND state <> ?`,
		IdentityMatchStateRejected, leftKind, leftID, rightKind, rightID, IdentityMatchStateRejected,
	); err != nil {
		return fmt.Errorf("reject person-participant match candidates on unbind: %w", err)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM identity_match_candidates
		WHERE left_kind = ? AND left_id = ? AND right_kind = ? AND right_id = ?
		  AND state = ?
	)`, leftKind, leftID, rightKind, rightID, IdentityMatchStateRejected).Scan(&exists); err != nil {
		return fmt.Errorf("check person-participant unbind suppression: %w", err)
	}
	if exists {
		return nil
	}
	basis := IdentityMatchEmail
	var email, phone sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT email_address, phone_number FROM participants WHERE id = ?`,
		participantID,
	).Scan(&email, &phone); err == nil {
		if strings.TrimSpace(email.String) == "" && strings.TrimSpace(phone.String) != "" {
			basis = IdentityMatchPhone
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO identity_match_candidates (
		left_kind, left_id, right_kind, right_id, basis, state,
		source, source_ref, application_pending, decided_by, decided_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, 'person_unbind', FALSE, 'user', `+s.dialect.Now()+`)`,
		leftKind, leftID, rightKind, rightID,
		basis, IdentityMatchStateRejected, ProvenanceUser,
	); err != nil {
		return fmt.Errorf("record person-participant unbind suppression: %w", err)
	}
	return nil
}

func (s *Store) savedContactOwnerRejectedTx(
	ctx context.Context, tx *loggedTx, owner int64, members []int64,
) (bool, error) {
	if len(members) == 0 {
		return false, nil
	}
	marks := placeholders(len(members))
	args := make([]any, 0, 2*len(members)+6)
	args = append(args, IdentityMatchStateRejected, IdentityMatchParticipant)
	args = appendInt64Args(args, members)
	args = append(args, IdentityMatchPerson, owner, IdentityMatchPerson, owner, IdentityMatchParticipant)
	args = appendInt64Args(args, members)
	var rejected bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM identity_match_candidates
		WHERE state = ?
		  AND ((left_kind = ? AND left_id IN (`+marks+`) AND right_kind = ? AND right_id = ?)
		    OR (left_kind = ? AND left_id = ? AND right_kind = ? AND right_id IN (`+marks+`)))
	)`, args...).Scan(&rejected)
	if err != nil {
		return false, fmt.Errorf("check rejected saved-contact owner %d: %w", owner, err)
	}
	return rejected, nil
}

// participantsDetachmentSuppressedTx reports whether combining participant a
// and participant b would violate an active person-participant or
// participant-participant rejection recorded by an explicit detach/unbind.
func (s *Store) participantsDetachmentSuppressedTx(
	ctx context.Context, tx *loggedTx, a, b int64,
) (bool, error) {
	edges, err := s.loadComponentEdgesTxContext(ctx, tx, a, b)
	if err != nil {
		return false, err
	}
	personID, unionMembers, err := s.personForClusterUnionTx(ctx, tx, a, b, edges)
	if err != nil {
		if errors.Is(err, ErrPersonBindingConflict) {
			return true, nil
		}
		return false, err
	}
	if personID != 0 {
		rejected, err := s.savedContactOwnerRejectedTx(ctx, tx, personID, unionMembers)
		if err != nil || rejected {
			return rejected, err
		}
	}
	compA := slices.Collect(maps.Keys(componentOf(a, edges)))
	compB := slices.Collect(maps.Keys(componentOf(b, edges)))
	if len(compA) == 0 || len(compB) == 0 {
		return false, nil
	}
	marksA := placeholders(len(compA))
	marksB := placeholders(len(compB))
	args := make([]any, 0, 2*(len(compA)+len(compB))+5)
	args = append(args, IdentityMatchStateRejected, IdentityMatchParticipant, IdentityMatchParticipant)
	args = appendInt64Args(args, compA)
	args = appendInt64Args(args, compB)
	args = appendInt64Args(args, compB)
	args = appendInt64Args(args, compA)
	var rejected bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM identity_match_candidates
		WHERE state = ? AND left_kind = ? AND right_kind = ?
		  AND ((left_id IN (`+marksA+`) AND right_id IN (`+marksB+`))
		    OR (left_id IN (`+marksB+`) AND right_id IN (`+marksA+`)))
	)`, args...).Scan(&rejected)
	if err != nil {
		return false, fmt.Errorf("check participant detachment suppression (%d, %d): %w", a, b, err)
	}
	return rejected, nil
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

// savedContactPoints selects the addresses one person alone holds and saved.
const savedContactPoints = `
	SELECT c.address_kind, LOWER(c.normalized_value) AS value FROM person_contact_points c
	WHERE c.address_kind IN ('email','phone') AND c.active_until IS NULL AND c.superseded_at IS NULL
	GROUP BY c.address_kind, LOWER(c.normalized_value)
	HAVING COUNT(DISTINCT c.person_id) = 1 AND MAX(CASE WHEN ` + savedPoint + ` THEN 1 ELSE 0 END) = 1`

// A join here would make SQLite build the whole participant list instead of
// searching each index for the saved values.
func (s *Store) savedContactCandidates() string {
	return `WITH saved AS (` + savedContactPoints + `)
	SELECT o.participant_id FROM (` + s.observedContacts(false) + `) o
	WHERE o.value IN (SELECT value FROM saved)
	AND NOT EXISTS (SELECT 1 FROM person_participants WHERE participant_id = o.participant_id)`
}

func (s *Store) savedContactCandidateIDs(ctx context.Context, tx *loggedTx, formatted *serviceFormattedContactOwners) ([]int64, error) {
	saved, err := queryProfileRowsTx(ctx, tx, savedContactPoints, func(row scanner) (*personCreateContactPoint, error) {
		var point personCreateContactPoint
		err := row.Scan(&point.kind, &point.normalized)
		return &point, err
	})
	if err != nil || len(saved) == 0 {
		return nil, err
	}
	if err := s.loadSaved(ctx, tx, formatted, saved); err != nil {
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
	for _, point := range saved {
		for _, participant := range formatted.participants[serviceFormattedContactKey(point.kind, point.normalized)] {
			if !participant.bound {
				ids = append(ids, participant.id)
			}
		}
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

type personCreateMatches struct {
	basis                []PersonMatchBasis
	people, participants map[int64]bool
}

// collectPersonContactMatchesTx reads every stored representation, or with
// eligible only usable evidence. Link state is loaded only on an observed hit,
// and each component is resolved once.
func (s *Store) collectPersonContactMatchesTx(
	ctx context.Context, tx *loggedTx, points []personCreateContactPoint, formatted serviceFormattedContactOwners,
	eligible bool,
) (*personCreateMatches, error) {
	matches := &personCreateMatches{basis: []PersonMatchBasis{}, people: map[int64]bool{}, participants: map[int64]bool{}}
	type cluster struct {
		canonical int64
		people    []int64
	}
	resolved := map[int64]*cluster{}
	resolve := func(id int64) (*cluster, error) {
		if result := resolved[id]; result != nil {
			return result, nil
		}
		members, err := s.linkedMembersTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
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
		rows, err := tx.QueryContext(ctx, `
			SELECT c.person_id, 0, 'contact_point' FROM person_contact_points c WHERE `+curatedSQL+`
			UNION
			SELECT 0, participant_id, matched FROM (`+s.observedContacts(eligible)+`) observed
			WHERE kind = ? AND value = ?
			ORDER BY 1, 2, 3`, append(curatedArgs, point.kind, point.normalized)...)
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
