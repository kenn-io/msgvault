package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/textutil"
)

var (
	ErrPersonCreateInvalid = errors.New("invalid person creation request")
	ErrPersonContactExists = errors.New("contact already belongs to an existing person or participant")
)

// MaxPersonCreateContacts bounds each of the email and phone lists.
const MaxPersonCreateContacts = 200

// Character limits for the free-text creation fields.
const (
	MaxPersonCreateNameLength    = 256
	MaxPersonCreateOrgLength     = 256
	MaxPersonCreateTitleLength   = 280
	MaxPersonCreateAddressLength = 1000
	MaxPersonCreateNoteLength    = 10000
)

// personCreateContactTypePattern admits the vCard parameter token characters
// the CardDAV renderer can publish as a TYPE value.
var personCreateContactTypePattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// PersonCreateContact is a curated email or phone with an optional vCard type.
type PersonCreateContact struct {
	Value string `json:"value"`
	Type  string `json:"type,omitzero" pattern:"^[A-Za-z0-9-]{1,64}$"`
}

// PersonCreateInput creates a profile without inventing message participants.
type PersonCreateInput struct {
	IfExists PersonIfExists        `json:"if_exists,omitzero" enum:"error,return"`
	Name     string                `json:"name" minLength:"1" maxLength:"256"`
	Emails   []PersonCreateContact `json:"emails,omitempty" maxItems:"200"`
	Phones   []PersonCreateContact `json:"phones,omitempty" maxItems:"200"`
	Org      string                `json:"org,omitzero" maxLength:"256"`
	Title    string                `json:"title,omitzero" maxLength:"280" doc:"Job title at org; requires org"`
	Address  string                `json:"address,omitzero" maxLength:"1000"`
	Note     string                `json:"note,omitzero" maxLength:"10000"`
	Source   Provenance            `json:"source,omitzero" enum:"user,enrichment" doc:"Provenance of every created value; defaults to user"`
}

// PersonContactExistsError identifies a match and the explicit existing-person
// or promotion path. Creation never silently links identities.
type PersonContactExistsError struct {
	Kind          ContactAddressKind
	Value         string
	PersonID      int64
	ParticipantID int64
	Name          string
}

func (e *PersonContactExistsError) Error() string {
	name := ""
	if e.Name != "" {
		name = " (" + textutil.SanitizeTerminal(e.Name) + ")"
	}
	if e.PersonID > 0 {
		return fmt.Sprintf("%s %q matches person %d%s; use msgvault person get %d; "+
			"link observed participants explicitly through POST /api/v1/identity/links",
			e.Kind, e.Value, e.PersonID, name, e.PersonID)
	}
	return fmt.Sprintf("%s %q matches participant %d%s; use msgvault person promote %d",
		e.Kind, e.Value, e.ParticipantID, name, e.ParticipantID)
}

func (e *PersonContactExistsError) Unwrap() error { return ErrPersonContactExists }

type personCreateContactPoint struct {
	kind       ContactAddressKind
	value      string
	normalized string
	typeToken  string
}

// ValidatePersonCreateInput checks creation fields before any archive mutation.
func ValidatePersonCreateInput(input PersonCreateInput) error {
	_, err := validatePersonCreateInput(input)
	return err
}

func validatePersonCreateInput(input PersonCreateInput) ([]personCreateContactPoint, error) {
	switch input.IfExists {
	case "", PersonIfExistsError, PersonIfExistsReturn:
	default:
		return nil, fmt.Errorf("%w: if_exists must be error or return", ErrPersonCreateInvalid)
	}
	if strings.TrimSpace(input.Name) == "" {
		return nil, fmt.Errorf("%w: name is required", ErrPersonCreateInvalid)
	}
	if err := validatePersonNameText("formatted", input.Name); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPersonCreateInvalid, err)
	}
	for _, field := range []struct {
		name, value string
		limit       int
	}{
		{"name", input.Name, MaxPersonCreateNameLength},
		{"org", input.Org, MaxPersonCreateOrgLength},
		{"title", input.Title, MaxPersonCreateTitleLength},
		{"address", input.Address, MaxPersonCreateAddressLength},
		{"note", input.Note, MaxPersonCreateNoteLength},
	} {
		if utf8.RuneCountInString(strings.TrimSpace(field.value)) > field.limit {
			return nil, fmt.Errorf("%w: %s exceeds %d characters",
				ErrPersonCreateInvalid, field.name, field.limit)
		}
	}
	if strings.TrimSpace(input.Title) != "" && strings.TrimSpace(input.Org) == "" {
		return nil, fmt.Errorf("%w: title requires org", ErrPersonCreateInvalid)
	}
	switch input.Source {
	case "", ProvenanceUser, ProvenanceEnrichment:
	default:
		return nil, fmt.Errorf("%w: source must be user or enrichment", ErrPersonCreateInvalid)
	}
	points := make([]personCreateContactPoint, 0, len(input.Emails)+len(input.Phones))
	for _, group := range []struct {
		kind     ContactAddressKind
		contacts []PersonCreateContact
	}{{ContactAddressEmail, input.Emails}, {ContactAddressPhone, input.Phones}} {
		if len(group.contacts) > MaxPersonCreateContacts {
			return nil, fmt.Errorf("%w: at most %d %s contacts are allowed",
				ErrPersonCreateInvalid, MaxPersonCreateContacts, group.kind)
		}
		seen := make(map[string]bool, len(group.contacts))
		for _, contact := range group.contacts {
			point, err := newPersonCreateContactPoint(group.kind, contact)
			if err != nil {
				return nil, err
			}
			if seen[point.normalized] {
				return nil, fmt.Errorf("%w: repeated %s %q",
					ErrPersonCreateInvalid, group.kind, contact.Value)
			}
			seen[point.normalized] = true
			points = append(points, point)
		}
	}
	return points, nil
}

func newPersonCreateContactPoint(
	kind ContactAddressKind, contact PersonCreateContact,
) (personCreateContactPoint, error) {
	value := strings.TrimSpace(contact.Value)
	normalized, err := NormalizeServiceValue(nil, kind, value)
	if err != nil {
		return personCreateContactPoint{}, fmt.Errorf("%w: %s: %w", ErrPersonCreateInvalid, kind, err)
	}
	if kind == ContactAddressEmail {
		parsed, err := mail.ParseAddress(value)
		if err != nil || parsed.Address != value {
			return personCreateContactPoint{}, fmt.Errorf(
				"%w: email must be a bare email address", ErrPersonCreateInvalid)
		}
	}
	typeToken := strings.TrimSpace(contact.Type)
	if typeToken != "" && !personCreateContactTypePattern.MatchString(typeToken) {
		return personCreateContactPoint{}, fmt.Errorf(
			"%w: %s %q has type %q; a type must be 1-64 letters, digits, or hyphens",
			ErrPersonCreateInvalid, kind, value, contact.Type)
	}
	return personCreateContactPoint{
		kind: kind, value: value, normalized: normalized, typeToken: typeToken,
	}, nil
}

// CreateStandalonePersonContext commits the person and its curated values in
// one identity-serialized transaction, including duplicate checks.
func (s *Store) CreateStandalonePersonContext(
	ctx context.Context, input PersonCreateInput,
) (*Person, error) {
	points, err := validatePersonCreateInput(input)
	if err != nil {
		return nil, err
	}
	var person *Person
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		formatted, err := s.loadServiceFormattedContactOwnersTx(ctx, tx, points)
		if err != nil {
			return err
		}
		if input.IfExists == PersonIfExistsReturn {
			matches, err := s.collectPersonContactMatchesTx(ctx, tx, points, formatted, false)
			if err != nil {
				return err
			}
			if len(matches.basis) > 0 {
				person, err = s.resolvePersonCreateMatchesTx(ctx, tx, points, matches)
				return err
			}
		} else {
			for _, point := range points {
				if err := s.refusePersonContactDuplicateTx(ctx, tx, point.kind, point.normalized, formatted); err != nil {
					return err
				}
			}
		}
		uid, err := newVCardUID()
		if err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?) RETURNING id`,
			uid, strings.TrimSpace(input.Name),
		).Scan(&id); err != nil {
			return fmt.Errorf("create standalone person: %w", err)
		}
		if err := s.addStandalonePersonValuesTx(ctx, tx, id, input, points, standaloneValueOptions{}); err != nil {
			return err
		}
		if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
			return err
		}
		if _, err := s.bumpIdentityRevisionScopedContext(ctx, tx); err != nil {
			return err
		}
		person, err = s.getPersonTx(ctx, tx, id)
		if err == nil && input.IfExists == PersonIfExistsReturn {
			person.Ensure = &PersonEnsureInfo{Status: PersonEnsureCreated, MatchBasis: []PersonMatchBasis{}, UnappliedContacts: []PersonUnappliedContact{}}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

// standaloneValueOptions tailors how standalone values are stored. A seed from
// an external profile records where each value came from and skips an
// organization it cannot resolve instead of failing the whole card.
type standaloneValueOptions struct {
	sourceRef        *string
	skipAmbiguousOrg bool
	// skipName leaves out the inferred formatted-name row, for a display
	// name the source did not supply.
	skipName bool
}

// addStandalonePersonValuesTx stores the curated values under input.Source.
// An inferred profile advances its export review revision whatever fields it
// has, so CardDAV publishes the card only after exact-card approval. Its name
// is also kept as an inferred formatted-name row, and display_name records the
// row that owns its mirror so retirement and exact splits preserve provenance.
func (s *Store) addStandalonePersonValuesTx(
	ctx context.Context, tx *loggedTx, personID int64,
	input PersonCreateInput, points []personCreateContactPoint, opts standaloneValueOptions,
) error {
	source := input.Source
	if source == "" {
		source = ProvenanceUser
	}
	if err := s.addStandalonePersonDetailsTx(ctx, tx, personID, input, source, points, opts); err != nil {
		return err
	}
	if !provenanceIsInferred(source) {
		return nil
	}
	if !opts.skipName {
		name := strings.TrimSpace(input.Name)
		nameRow, err := s.addPersonNameTx(ctx, tx, personID, PersonNameInput{
			NameKind: PersonNameFormatted, Formatted: &name, OriginalValue: name,
			Envelope: ValueEnvelopeInput{Source: source, SourceRef: opts.sourceRef},
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET display_name_source_name_id = ? WHERE id = ?`,
			nameRow.Envelope.ID, personID); err != nil {
			return fmt.Errorf("record inferred display name owner for person %d: %w", personID, err)
		}
	}
	return s.advancePersonInferenceExportRevisionTx(ctx, tx, personID)
}

func (s *Store) addStandalonePersonDetailsTx(
	ctx context.Context, tx *loggedTx, personID int64,
	input PersonCreateInput, source Provenance, points []personCreateContactPoint,
	opts standaloneValueOptions,
) error {
	for _, point := range points {
		envelope := ValueEnvelopeInput{Source: source, SourceRef: opts.sourceRef}
		if point.typeToken != "" {
			envelope.TypeTokens = []string{point.typeToken}
		}
		if _, err := s.addPersonContactPointTx(ctx, tx, personID, PersonContactPointInput{
			AddressKind: point.kind, OriginalValue: point.value, Envelope: envelope,
		}); err != nil {
			return err
		}
	}
	if address := strings.TrimSpace(input.Address); address != "" {
		if _, err := s.addPersonAddressTx(ctx, tx, personID, PersonAddressInput{
			AddressKind: PersonAddressPostal, StreetAddress: &address, OriginalValue: address,
			Envelope: ValueEnvelopeInput{Source: source, SourceRef: opts.sourceRef},
		}); err != nil {
			return err
		}
	}
	if org := strings.TrimSpace(input.Org); org != "" {
		// Person-fact generation locks the attribute catalog, then the
		// organizations table, then definitions. Taking them in the same
		// order, before the Notes definition below, keeps PostgreSQL from
		// deadlocking the two transactions.
		if err := s.lockAttributeDefinitionCatalogTx(ctx, tx, false); err != nil {
			return err
		}
		if err := s.createPersonEmploymentTx(ctx, tx, personID, org, input.Title, source, opts); err != nil {
			return err
		}
	}
	if note := strings.TrimSpace(input.Note); note != "" {
		definition, err := s.getAttributeDefinitionByUniversalIDTx(ctx, tx, AttributeUniversalIDNotes)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := s.setPersonAttributeValueTx(ctx, tx, *definition, PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: definition.Slug,
			Value:  AttributeValue{Type: AttributeValueText, Text: &note},
			Source: source,
		}, now, now); err != nil {
			return err
		}
	}
	return nil
}

// createPersonEmploymentTx resolves org with the person-fact organization
// resolver, so creation reuses the same organizations and aliases that sweeps
// and employment facts match.
func (s *Store) createPersonEmploymentTx(
	ctx context.Context, tx *loggedTx, personID int64, org, title string, source Provenance,
	opts standaloneValueOptions,
) error {
	ref := personfacts.OrganizationReference{Name: org}
	prepared, err := s.preparePersonFactOrganizationTx(ctx, tx, ref)
	if err != nil {
		return fmt.Errorf("resolve person organization: %w", err)
	}
	organization, status, err := s.materializePersonFactOrganizationTx(ctx, tx, ref, prepared)
	if err != nil {
		return fmt.Errorf("resolve person organization: %w", err)
	}
	if status == OrganizationAmbiguous {
		if opts.skipAmbiguousOrg {
			return nil
		}
		return fmt.Errorf("%w: org %q matches several organizations; create the person "+
			"without org, then run msgvault employment add --person <id> --organization <id>",
			ErrPersonCreateInvalid, org)
	}
	input := EmploymentInput{
		PersonID: personID, OrganizationID: organization.ID, Title: trimmedOrNil(&title),
		IsCurrent: new(true), IsPrimary: new(true), Source: source, SourceRef: opts.sourceRef,
	}
	if _, err := s.addEmploymentTx(ctx, tx, input); err != nil {
		return err
	}
	if !source.IsDeclared() {
		return nil
	}
	return s.appendManualPersonFactEmploymentPinTx(ctx, tx, personID, string(source))
}

func (s *Store) refusePersonContactDuplicateTx(
	ctx context.Context, tx *loggedTx, kind ContactAddressKind, value string,
	formatted serviceFormattedContactOwners,
) error {
	match := &PersonContactExistsError{Kind: kind, Value: value}
	curated, curatedArgs := personCreateCuratedMatch(kind, value)
	err := tx.QueryRowContext(ctx, `
		SELECT c.person_id, COALESCE(p.display_name, '')
		FROM person_contact_points c JOIN persons p ON p.id = c.person_id
		WHERE `+curated+`
		ORDER BY c.person_id LIMIT 1`, curatedArgs...).Scan(&match.PersonID, &match.Name)
	if err == nil {
		return match
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check curated contact duplicates: %w", err)
	}
	key := serviceFormattedContactKey(kind, value)
	if owners := formatted.persons[key]; len(owners) > 0 {
		match.PersonID, match.Name = owners[0].id, owners[0].name
		return match
	}
	found, err := s.findObservedContactParticipantTx(ctx, tx, kind, value, match)
	if err != nil {
		return err
	}
	if !found {
		owners := formatted.participants[key]
		if len(owners) == 0 {
			return nil
		}
		match.ParticipantID, match.Name = owners[0].id, owners[0].name
	}
	edges, err := s.loadLinkEdgesTxContext(ctx, tx)
	if err != nil {
		return err
	}
	ids, err := personIDsForParticipantsTx(ctx, tx, sortedComponentMembers(match.ParticipantID, edges))
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		match.PersonID = ids[0]
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(display_name, '') FROM persons WHERE id = ?`, match.PersonID,
		).Scan(&match.Name); err != nil {
			return fmt.Errorf("load matched person %d: %w", match.PersonID, err)
		}
	}
	return match
}

// contactOwner is a person or participant that already holds a contact.
type contactOwner struct {
	id    int64
	name  string
	bound bool // the participant is already attached to a person
}

// serviceFormattedContactOwners maps the canonical form of an email or phone
// to the people and the participants that hold it under a service
// normalization that does not produce that form, each in ascending ID order.
// Refusal reports the lowest owner; return mode needs every owner to detect
// ambiguity. Keys come from serviceFormattedContactKey.
type serviceFormattedContactOwners struct {
	persons, participants map[string][]contactOwner
	loaded                map[ContactAddressKind]bool // kinds loadSaved has read
}

func serviceFormattedContactKey(kind ContactAddressKind, canonical string) string {
	return string(kind) + ":" + canonical
}

// loadServiceFormattedContactOwnersTx reads, once per creation, the current
// emails and phones a service stored in a form the indexed lookup cannot
// find. Telegram keeps "+1 (202) 555-0123" as typed rather than in E.164, and
// Matrix keeps an email's case. Rows are read only for kinds the request
// contains and canonicalized like the request.
func (s *Store) loadServiceFormattedContactOwnersTx(
	ctx context.Context, tx *loggedTx, points []personCreateContactPoint,
) (serviceFormattedContactOwners, error) {
	owners := serviceFormattedContactOwners{
		persons: map[string][]contactOwner{}, participants: map[string][]contactOwner{},
	}
	return owners, owners.loadWhere(ctx, tx, points, "TRUE", s.cardDAVIMessageCloudUserSQL())
}

// Only query the owner sets requested by the caller.
func (owners serviceFormattedContactOwners) load(ctx context.Context, tx *loggedTx, points []personCreateContactPoint) error {
	return owners.loadWhere(ctx, tx, points, "TRUE", "")
}

func (owners serviceFormattedContactOwners) loadWhere(ctx context.Context, tx *loggedTx, points []personCreateContactPoint, observationWhere, bridgeUser string) error {
	// Each kind lists the normalizations whose stored values already match
	// the canonical form, so the indexed lookup finds them.
	canonicalNormalizations := map[ContactAddressKind][]any{
		ContactAddressPhone: {NormalizationPhoneE164, NormalizationByAddressKind},
		ContactAddressEmail: {NormalizationEmail, NormalizationLower,
			NormalizationStripAtLower, NormalizationByAddressKind},
	}
	for kind, canonical := range canonicalNormalizations {
		if !slices.ContainsFunc(points, func(point personCreateContactPoint) bool {
			return point.kind == kind
		}) {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(canonical)), ", ")
		// A Beeper iMessage ID carries a participant's number.
		bridged := ""
		if kind == ContactAddressPhone && bridgeUser != "" {
			bridged = `
				UNION ALL SELECT pi.participant_id, COALESCE(p.display_name, ''), '', ` + bridgeUser + `,
					EXISTS (SELECT 1 FROM person_participants pp WHERE pp.participant_id = pi.participant_id)
				FROM participant_identifiers pi JOIN participants p ON p.id = pi.participant_id
				WHERE pi.identifier_type = 'beeper' AND pi.scope_kind IS NULL AND pi.scope_value IS NULL`
		}
		for _, lookup := range []struct {
			owners map[string][]contactOwner
			query  string
		}{
			{owners.persons, `
				SELECT c.person_id, COALESCE(p.display_name, ''), c.original_value, CAST(NULL AS TEXT), TRUE
				FROM person_contact_points c JOIN persons p ON p.id = c.person_id
				WHERE c.address_kind = ? AND c.normalization NOT IN (` + placeholders + `)
				  AND c.active_until IS NULL AND c.superseded_at IS NULL
				ORDER BY c.person_id, c.id`},
			{owners.participants, `
				SELECT o.participant_id, COALESCE(p.display_name, ''), o.original_value, CAST(NULL AS TEXT),
					EXISTS (SELECT 1 FROM person_participants pp WHERE pp.participant_id = o.participant_id)
				FROM participant_contact_observations o JOIN participants p ON p.id = o.participant_id
				WHERE o.address_kind = ? AND o.normalization NOT IN (` + placeholders + `)
				  AND o.active_until IS NULL AND o.superseded_at IS NULL AND ` + observationWhere + bridged + `
				ORDER BY 1`},
		} {
			if lookup.owners == nil {
				continue
			}
			if err := loadServiceFormattedRowsTx(ctx, tx, lookup.owners, kind,
				lookup.query, append([]any{kind}, canonical...)); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadServiceFormattedRowsTx(
	ctx context.Context, tx *loggedTx, owners map[string][]contactOwner,
	kind ContactAddressKind, query string, args []any,
) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("load service-formatted %s contacts: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var owner contactOwner
		var original string
		var user *string
		if err := rows.Scan(&owner.id, &owner.name, &original, &user, &owner.bound); err != nil {
			return fmt.Errorf("scan service-formatted %s contact: %w", kind, err)
		}
		if user != nil {
			original = cardDAVIMessageCloudPhone(*user)
		}
		// A value that does not normalize as this kind cannot match one.
		canonical, err := NormalizeServiceValue(nil, kind, original)
		if err != nil {
			continue
		}
		// Rows arrive in owner ID order, so skipping a repeat of the last
		// owner keeps each list ascending and free of duplicates.
		key := serviceFormattedContactKey(kind, canonical)
		if held := owners[key]; len(held) == 0 || held[len(held)-1].id != owner.id {
			owners[key] = append(held, owner)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read service-formatted %s contacts: %w", kind, err)
	}
	return nil
}

// findObservedContactParticipantTx looks up the lowest participant observed
// with value: as its primary address, as an identifier of any type (merge
// aliases and service identifiers, matched like EmailParticipantContext and
// PhoneParticipantContext), or as a current contact observation. Each arm
// reads through an index.
func (s *Store) findObservedContactParticipantTx(
	ctx context.Context, tx *loggedTx, kind ContactAddressKind, value string,
	match *PersonContactExistsError,
) (bool, error) {
	err := tx.QueryRowContext(ctx, `
		SELECT p.id, COALESCE(p.display_name, '') FROM participants p
		WHERE p.id IN (SELECT participant_id FROM (`+s.observedContacts(false)+`) observed
			WHERE kind = ? AND value = ?)
		ORDER BY p.id LIMIT 1`, kind, value).Scan(&match.ParticipantID, &match.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check observed contact duplicates: %w", err)
	}
	return true, nil
}

// PersonProfileSeed is public profile data that seeds a new person's card as
// inferred evidence. SourceRef names the page each value came from.
type PersonProfileSeed struct {
	Company, Blog, Email, SourceRef string
}

// CreatePersonFromParticipantSeedContext makes the person that owns the
// participant (identifierType, identifierValue), creating the participant
// when it is new, and seeds the card from seed. displayName is the profile's
// name; the identifier value names the person when it is blank or unusable.
// A participant cluster that already has a person is returned with no write,
// and one split across people is a binding conflict. Everything commits or
// rolls back together. Fields that fail the creation limits are dropped, and
// an email another person or an unlinked participant holds is reported in
// UnappliedContacts and never linked or bound.
func (s *Store) CreatePersonFromParticipantSeedContext(
	ctx context.Context, identifierType, identifierValue, displayName string, seed PersonProfileSeed,
) (*Person, error) {
	identifierType = strings.TrimSpace(identifierType)
	identifierValue = strings.TrimSpace(identifierValue)
	if identifierType == "" || identifierValue == "" {
		return nil, errors.New("identifier type and value are required")
	}
	profileName := strings.TrimSpace(displayName)
	if validatePersonNameText("display_name", profileName) != nil ||
		utf8.RuneCountInString(profileName) > MaxPersonCreateNameLength {
		profileName = ""
	}
	var person *Person
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		participantID, found, err := participantIdentifierTargetTx(ctx, tx, identifierType, identifierValue)
		if err != nil {
			return err
		}
		newName := profileName
		members := []int64{}
		if found {
			newName = "" // An existing participant keeps its own name.
			edges, err := s.loadComponentEdgesTxContext(ctx, tx, participantID, participantID)
			if err != nil {
				return err
			}
			members = sortedComponentMembers(participantID, edges)
			owners, err := personIDsForParticipantsTx(ctx, tx, members)
			if err != nil {
				return err
			}
			if len(owners) > 1 {
				return newPersonBindingConflict(owners)
			}
			if len(owners) == 1 {
				person, err = s.getPersonTx(ctx, tx, owners[0])
				if err != nil {
					return err
				}
				person.Ensure = &PersonEnsureInfo{
					Status: PersonEnsureMatchedExisting, MatchBasis: []PersonMatchBasis{},
					UnappliedContacts: []PersonUnappliedContact{},
				}
				return nil
			}
		}
		participantID, err = s.ensureParticipantByIdentifierTx(ctx, tx, identifierType, identifierValue, newName)
		if err != nil {
			return err
		}
		if !found {
			members = []int64{participantID}
		}
		personName := profileName
		if personName == "" {
			observed, err := observedPersonDisplayNameTx(ctx, tx, members)
			if err != nil {
				return err
			}
			if observed != nil {
				personName = *observed
			} else {
				personName = identifierValue
			}
		}
		promoted, _, err := s.createPersonFromComponentTx(ctx, tx, members, nil, &personName)
		if err != nil {
			return err
		}
		unapplied, err := s.seedPersonProfileTx(ctx, tx, promoted.ID, personName, profileName != "", seed)
		if err != nil {
			return err
		}
		if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
			return err
		}
		person, err = s.getPersonTx(ctx, tx, promoted.ID)
		if err != nil {
			return err
		}
		person.Ensure = &PersonEnsureInfo{
			Status: PersonEnsureCreated, MatchBasis: []PersonMatchBasis{}, UnappliedContacts: unapplied,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

// seedPersonProfileTx stores the seed under enrichment provenance, so the card
// needs export approval. The name row is stored only when the profile supplied
// the name. An email another person or an unlinked participant holds is left
// out and returned, since an address on two cards would give CardDAV delivery
// two holders for one endpoint. A company that matches no organization creates
// one, as person create --org does; one that matches several is left out.
func (s *Store) seedPersonProfileTx(
	ctx context.Context, tx *loggedTx, personID int64, name string, nameFromProfile bool, seed PersonProfileSeed,
) ([]PersonUnappliedContact, error) {
	unapplied := []PersonUnappliedContact{}
	input := PersonCreateInput{Name: name, Source: ProvenanceEnrichment}
	if org := strings.TrimSpace(seed.Company); utf8.RuneCountInString(org) <= MaxPersonCreateOrgLength {
		input.Org = org
	}
	var points []personCreateContactPoint
	for _, field := range []struct {
		kind  ContactAddressKind
		value string
	}{{ContactAddressEmail, seed.Email}, {ContactAddressURL, seed.SourceRef}, {ContactAddressURL, seed.Blog}} {
		point, err := newPersonCreateContactPoint(field.kind, PersonCreateContact{Value: field.value})
		if err != nil {
			continue
		}
		if slices.ContainsFunc(points, func(existing personCreateContactPoint) bool {
			return existing.kind == point.kind && existing.normalized == point.normalized
		}) {
			continue
		}
		if field.kind == ContactAddressEmail {
			// The seed's own participants are already bound, so its own cluster
			// resolves to personID. Any other holder, curated or observed,
			// leaves the email out and reports it.
			single := []personCreateContactPoint{point}
			formatted, err := s.loadServiceFormattedContactOwnersTx(ctx, tx, single)
			if err != nil {
				return nil, err
			}
			matches, err := s.collectPersonContactMatchesTx(ctx, tx, single, formatted, false)
			if err != nil {
				return nil, err
			}
			held := len(matches.participants) > 0
			for id := range matches.people {
				held = held || id != personID
			}
			if held {
				unapplied = append(unapplied, PersonUnappliedContact{Kind: point.kind, Value: point.value})
				continue
			}
		}
		points = append(points, point)
	}
	opts := standaloneValueOptions{skipAmbiguousOrg: true, skipName: !nameFromProfile}
	if ref := strings.TrimSpace(seed.SourceRef); ref != "" {
		opts.sourceRef = &ref
	}
	return unapplied, s.addStandalonePersonValuesTx(ctx, tx, personID, input, points, opts)
}
