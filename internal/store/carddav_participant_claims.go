package store

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/vcard"
)

type cardDAVParticipantAddress struct {
	kind  ContactAddressKind
	value string
}
type cardDAVPersonSet map[int64]struct{}
type cardDAVUncertainKinds map[ContactAddressKind]bool

// Admission is deliberately stricter than phone normalization: the latter also
// accepts text containing digits, which is unsafe evidence for automatic ownership.
func cardDAVParticipantAddressValue(kind ContactAddressKind, raw string) (cardDAVParticipantAddress, bool) {
	if kind == ContactAddressPhone {
		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(strings.ToLower(raw), "tel:") {
			if len(vcard.TelephoneParameters(raw)) != 0 {
				return cardDAVParticipantAddress{}, false
			}
			raw = vcard.TelephoneNumber(raw)
		}
		if !strings.HasPrefix(raw, "+") && !strings.HasPrefix(raw, "00") {
			return cardDAVParticipantAddress{}, false
		}
		for i, r := range raw {
			if r >= '0' && r <= '9' {
				continue
			}
			if unicode.IsSpace(r) || strings.ContainsRune("()-./", r) || r == '+' && i == 0 {
				continue
			}
			return cardDAVParticipantAddress{}, false
		}
	}
	value, err := NormalizeServiceValue(nil, kind, raw)
	return cardDAVParticipantAddress{kind, value}, err == nil
}

func (s *Store) cardDAVParticipantClaimsTx(ctx context.Context, tx *loggedTx, wanted map[cardDAVParticipantAddress]bool) (map[cardDAVParticipantAddress]cardDAVPersonSet, map[cardDAVParticipantAddress]cardDAVPersonSet, map[cardDAVParticipantAddress]cardDAVPersonSet, map[int64]cardDAVUncertainKinds, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT resource.person_id, resource.remote_body,
 conflict.id IS NOT NULL,
 CASE WHEN conflict.local_tombstone THEN NULL ELSE conflict.local_body END,
 CASE WHEN conflict.remote_tombstone THEN NULL ELSE conflict.remote_body END
 FROM carddav_resources resource
 LEFT JOIN carddav_conflicts conflict ON conflict.address_book_id = resource.address_book_id
   AND conflict.href = resource.href AND conflict.status = 'unresolved'
 WHERE resource.mapping_status = ? AND resource.person_id IS NOT NULL
 AND EXISTS (SELECT 1 FROM carddav_address_books book
   WHERE book.id = resource.address_book_id AND book.is_subscribed = TRUE)
 AND (conflict.id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM carddav_publications publication
   WHERE publication.person_id = resource.person_id
   AND publication.address_book_id = resource.address_book_id AND publication.href = resource.href
   AND publication.pending_operation = 'create')) ORDER BY resource.id`, CardDAVMappingMapped)
	if err != nil {
		return nil, nil, nil, nil, 0, fmt.Errorf("read CardDAV participant claims: %w", err)
	}
	defer func() { _ = rows.Close() }()
	claims := map[cardDAVParticipantAddress]cardDAVPersonSet{}
	conflicted := map[cardDAVParticipantAddress]cardDAVPersonSet{}
	common := map[cardDAVParticipantAddress]cardDAVPersonSet{}
	uncertain := map[int64]cardDAVUncertainKinds{}
	markUncertain := func(personID int64, kinds cardDAVUncertainKinds) {
		if uncertain[personID] == nil {
			uncertain[personID] = cardDAVUncertainKinds{}
		}
		for kind := range kinds {
			uncertain[personID][kind] = true
		}
	}
	scanned := 0
	for rows.Next() {
		var personID int64
		var body, localBody, remoteBody []byte
		var hasConflict bool
		if err := rows.Scan(&personID, &body, &hasConflict, &localBody, &remoteBody); err != nil {
			return nil, nil, nil, nil, 0, err
		}
		if hasConflict {
			local, _, localUncertain := cardDAVParticipantAddresses(localBody)
			remote, _, remoteUncertain := cardDAVParticipantAddresses(remoteBody)
			if len(localBody) > 0 {
				markUncertain(personID, localUncertain)
			}
			if len(remoteBody) > 0 {
				markUncertain(personID, remoteUncertain)
			}
			for _, addresses := range []map[cardDAVParticipantAddress]struct{}{local, remote} {
				for key := range addresses {
					if conflicted[key] == nil {
						conflicted[key] = cardDAVPersonSet{}
					}
					conflicted[key][personID] = struct{}{}
				}
			}
			// An address both snapshots keep can still support an existing automatic member.
			for key := range local {
				if _, ok := remote[key]; ok {
					if common[key] == nil {
						common[key] = cardDAVPersonSet{}
					}
					common[key][personID] = struct{}{}
				}
			}
			continue
		}
		addresses, ok, incomplete := cardDAVParticipantAddresses(body)
		markUncertain(personID, incomplete)
		if !ok {
			continue
		}
		for key := range addresses {
			if wanted != nil && !wanted[key] {
				continue
			}
			if claims[key] == nil {
				claims[key] = cardDAVPersonSet{}
			}
			claims[key][personID] = struct{}{}
		}
		scanned++
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, 0, err
	}
	return claims, conflicted, common, uncertain, scanned, nil
}

func cardDAVParticipantAddresses(body []byte) (map[cardDAVParticipantAddress]struct{}, bool, cardDAVUncertainKinds) {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return nil, false, cardDAVUncertainKinds{"": true}
	}
	addresses := map[cardDAVParticipantAddress]struct{}{}
	incomplete := cardDAVUncertainKinds{}
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		var kind ContactAddressKind
		switch strings.ToUpper(property.Name) {
		case "EMAIL":
			kind = ContactAddressEmail
		case "TEL":
			kind = ContactAddressPhone
		default:
			continue
		}
		property.RawValue, err = vcard.DecodeLegacyRawValue(property)
		if err != nil {
			incomplete[kind] = true
			continue
		}
		value, uri, err := vcard.ContactPointValue(envelope.RenderMetadata.StoredVersion, property)
		if err != nil {
			incomplete[kind] = true
			continue
		}
		if kind == ContactAddressPhone && uri != "" {
			value = uri
		}
		key, ok := cardDAVParticipantAddressValue(kind, value)
		if !ok {
			continue
		}
		addresses[key] = struct{}{}
	}
	return addresses, true, incomplete
}

var cardDAVIMessageCloudID = regexp.MustCompile(`^@_[a-z0-9][a-z0-9.-]*_imessagecloud_(\+[1-9][0-9]*):beeper\.com$`)

// The embedded number is a fallback for participants without an explicit
// phone. The scalar subquery returns one verified user per bridge ID.
func (s *Store) cardDAVIMessageCloudUserSQL() string {
	user, match := beeperIdentifierOriginSQL("pi", "o", "src", "origin", s.IsPostgreSQL())
	return `CASE WHEN pi.identifier_type = 'beeper' AND pi.identifier_value LIKE 'beeper:%imessagecloud%'
 AND NOT EXISTS (SELECT 1 FROM participants ph
   WHERE ph.id = pi.participant_id AND ph.phone_number IS NOT NULL)
 AND NOT EXISTS (SELECT 1 FROM participant_identifiers px
   WHERE px.participant_id = pi.participant_id AND px.identifier_type = 'phone'
   AND px.scope_kind IS NULL AND px.scope_value IS NULL) THEN (
 SELECT ` + user + ` FROM participant_contact_observations o
 JOIN communication_services service ON service.id = o.service_id AND service.slug = 'imessage'
 JOIN sources src ON src.id = o.source_id
 JOIN sources origin ON ` + match + `
 WHERE origin.identifier <> '' AND o.source = 'archive_observation'
 AND ` + fullIdentifierObservationWhere("pi", "o", s.IsPostgreSQL()) + ` LIMIT 1) END`
}

func (s *Store) visitCardDAVParticipantAddressesTx(ctx context.Context, tx *loggedTx, fullOnly bool, ids []int64, visit func(int64, cardDAVParticipantAddress)) error {
	var email, phone, identifier string
	if fullOnly {
		email = " AND " + FullParticipantValueWhere("p.id", "'email'", "p.email_address")
		phone = " AND " + FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")
		identifier = " AND " + s.fullParticipantIdentifierWhere("pi")
	}
	if ids != nil {
		email += " AND p.id IN (SELECT id FROM selected)"
		phone += " AND p.id IN (SELECT id FROM selected)"
		identifier += " AND pi.participant_id IN (SELECT id FROM selected)"
	}
	query := `SELECT id, 'email', email_address, NULL FROM participants p WHERE email_address IS NOT NULL` + email + `
 UNION ALL SELECT id, 'phone', phone_number, NULL FROM participants p WHERE phone_number IS NOT NULL` + phone + `
 UNION ALL SELECT pi.participant_id, pi.identifier_type, pi.identifier_value, ` + s.cardDAVIMessageCloudUserSQL() + `
 FROM participant_identifiers pi
 WHERE pi.scope_kind IS NULL AND pi.scope_value IS NULL
 AND pi.identifier_type IN (` + cardDAVParticipantIdentifierTypes + `)` + identifier
	seenBridgePhones := map[cardDAVAddressMatch]struct{}{}
	scan := func(rows *loggedRows) error {
		var id int64
		var kind, value string
		var user *string
		if err := rows.Scan(&id, &kind, &value, &user); err != nil {
			return err
		}
		if user != nil {
			match := cardDAVIMessageCloudID.FindStringSubmatch(*user)
			if match == nil {
				return nil
			}
			value = match[1]
		}
		key, ok := cardDAVParticipantAddressFromIdentifier(kind, value)
		if !ok {
			return nil
		}
		if user != nil {
			// Multiple bridge IDs can supply the same phone after a participant merge.
			phone := cardDAVAddressMatch{id, key}
			if _, seen := seenBridgePhones[phone]; seen {
				return nil
			}
			seenBridgePhones[phone] = struct{}{}
		}
		visit(id, key)
		return nil
	}
	if ids != nil {
		// The bridge lookup contains LIKE wildcards, which the chunk helper formats.
		return queryInChunksContext(ctx, tx, ids, nil, "WITH selected AS (SELECT id FROM participants WHERE id IN (%s)) "+
			strings.ReplaceAll(query, "%", "%%"), scan)
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) cardDAVParticipantMatchesTx(ctx context.Context, tx *loggedTx, claims, conflicted, common map[cardDAVParticipantAddress]cardDAVPersonSet, wanted map[cardDAVParticipantAddress]bool) (map[int64]cardDAVPersonSet, map[int64]cardDAVPersonSet, map[int64]cardDAVPersonSet, map[int64][]int64, map[int64]cardDAVUncertainKinds, error) {
	// Compare normalized values globally, including aliases and formatted
	// phones. Only possible holders need the more expensive Full predicates.
	var ids []int64
	if wanted != nil {
		if len(wanted) == 0 {
			// No address to match; an empty ID list would scan every participant.
			return nil, nil, nil, nil, nil, nil
		}
		holders := cardDAVPersonSet{}
		err := s.visitCardDAVParticipantAddressesTx(ctx, tx, false, nil, func(id int64, key cardDAVParticipantAddress) {
			if wanted[key] {
				holders[id] = struct{}{}
			}
		})
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		ids = sortedInt64Set(holders)
	}
	var candidates, disputedCandidates, commonCandidates []cardDAVAddressMatch
	participantKinds := map[int64]cardDAVUncertainKinds{}
	err := s.visitCardDAVParticipantAddressesTx(ctx, tx, wanted != nil, ids, func(id int64, key cardDAVParticipantAddress) {
		if wanted != nil && !wanted[key] {
			return
		}
		if participantKinds[id] == nil {
			participantKinds[id] = cardDAVUncertainKinds{}
		}
		participantKinds[id][key.kind] = true
		if len(claims[key]) > 0 {
			candidates = append(candidates, cardDAVAddressMatch{id, key})
		}
		if len(conflicted[key]) > 0 {
			disputedCandidates = append(disputedCandidates, cardDAVAddressMatch{id, key})
		}
		if len(common[key]) > 0 {
			commonCandidates = append(commonCandidates, cardDAVAddressMatch{id, key})
		}
	})
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("read participant addresses for CardDAV binding: %w", err)
	}
	matched, shadowed := cardDAVMatchCandidates(claims, candidates)
	disputed, disputedShadowed := cardDAVMatchCandidates(conflicted, disputedCandidates)
	retained, commonShadowed := cardDAVMatchCandidates(common, commonCandidates)
	for id, holders := range commonShadowed {
		shadowed[id] = append(shadowed[id], holders...)
	}
	for id, holders := range disputedShadowed {
		shadowed[id] = append(shadowed[id], holders...)
	}
	return matched, disputed, retained, shadowed, participantKinds, nil
}

type cardDAVAddressMatch struct {
	id  int64
	key cardDAVParticipantAddress
}

// All holders contribute manual owners when checking for conflicts.
func cardDAVMatchCandidates(claims map[cardDAVParticipantAddress]cardDAVPersonSet, candidates []cardDAVAddressMatch) (map[int64]cardDAVPersonSet, map[int64][]int64) {
	matched, shadowed := map[int64]cardDAVPersonSet{}, map[int64][]int64{}
	holders := map[cardDAVParticipantAddress]cardDAVPersonSet{}
	for _, candidate := range candidates {
		if holders[candidate.key] == nil {
			holders[candidate.key] = cardDAVPersonSet{}
		}
		holders[candidate.key][candidate.id] = struct{}{}
	}
	for _, candidate := range candidates {
		for holder := range holders[candidate.key] {
			if holder != candidate.id {
				shadowed[candidate.id] = append(shadowed[candidate.id], holder)
			}
		}
		if matched[candidate.id] == nil {
			matched[candidate.id] = cardDAVPersonSet{}
		}
		for personID := range claims[candidate.key] {
			matched[candidate.id][personID] = struct{}{}
		}
	}
	return matched, shadowed
}

// cardDAVParticipantIdentifierTypes are the unscoped identifier types whose
// values are email addresses or phone numbers a card can name.
const cardDAVParticipantIdentifierTypes = `'email','phone','apple_id','whatsapp','imessage','synctech_sms','google_voice','imazing_csv','beeper','chatwoot'`

// cardDAVParticipantAddressFromIdentifier classifies a stored participant
// value the same way for binding and for card-to-person resolution.
func cardDAVParticipantAddressFromIdentifier(identifierType, value string) (cardDAVParticipantAddress, bool) {
	kind := ContactAddressPhone
	if identifierType == "email" || (identifierType == "apple_id" || identifierType == "imessage" || identifierType == "synctech_sms") && strings.Contains(value, "@") {
		kind = ContactAddressEmail
	}
	return cardDAVParticipantAddressValue(kind, value)
}

// cardDAVParticipantHolders indexes the people bound to participants by each
// participant address. A sync plan builds it on first use and shares it across
// its cards: participant binding reconciles only after every card is applied,
// so membership read here stays current for the whole plan.
type cardDAVParticipantHolders struct {
	people map[cardDAVParticipantAddress][]int64
}

func (h *cardDAVParticipantHolders) load(ctx context.Context, tx *loggedTx) error {
	rows, err := tx.QueryContext(ctx, `SELECT binding.person_id, 'email', participant.email_address
 FROM person_participants binding JOIN participants participant ON participant.id = binding.participant_id
 WHERE participant.email_address IS NOT NULL
 UNION ALL SELECT binding.person_id, 'phone', participant.phone_number
 FROM person_participants binding JOIN participants participant ON participant.id = binding.participant_id
 WHERE participant.phone_number IS NOT NULL
 UNION ALL SELECT binding.person_id, identifier.identifier_type, identifier.identifier_value
 FROM person_participants binding JOIN participant_identifiers identifier ON identifier.participant_id = binding.participant_id
 WHERE identifier.scope_kind IS NULL AND identifier.scope_value IS NULL
 AND identifier.identifier_type IN (`+cardDAVParticipantIdentifierTypes+`)`)
	if err != nil {
		return fmt.Errorf("read bound participant addresses for CardDAV matching: %w", err)
	}
	defer func() { _ = rows.Close() }()
	people := map[cardDAVParticipantAddress]cardDAVPersonSet{}
	for rows.Next() {
		var personID int64
		var identifierType, value string
		if err := rows.Scan(&personID, &identifierType, &value); err != nil {
			return fmt.Errorf("scan bound participant address: %w", err)
		}
		key, ok := cardDAVParticipantAddressFromIdentifier(identifierType, value)
		if !ok {
			continue
		}
		if people[key] == nil {
			people[key] = cardDAVPersonSet{}
		}
		people[key][personID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read bound participant addresses: %w", err)
	}
	h.people = make(map[cardDAVParticipantAddress][]int64, len(people))
	for key, set := range people {
		h.people[key] = slices.Sorted(maps.Keys(set))
	}
	return nil
}

// peopleTx returns the people bound to a participant holding address. People
// already mapped to a different card are skipped, including cards bound
// earlier in the same plan: an address shared by two cards does not establish
// that they are one person.
func (h *cardDAVParticipantHolders) peopleTx(ctx context.Context, tx *loggedTx, address cardDAVParticipantAddress, resourceID int64, remoteUID string) ([]int64, error) {
	if h.people == nil {
		if err := h.load(ctx, tx); err != nil {
			return nil, err
		}
	}
	var people []int64
	for _, personID := range h.people[address] {
		var available bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM persons WHERE id = ?)
			AND NOT EXISTS (SELECT 1 FROM carddav_resources existing
			WHERE existing.person_id = ? AND existing.id <> ?
			AND (existing.remote_uid IS NULL OR existing.remote_uid <> ? OR ? = ''))`,
			personID, personID, resourceID, remoteUID, remoteUID).Scan(&available); err != nil {
			return nil, fmt.Errorf("check CardDAV participant holder: %w", err)
		}
		if available {
			people = append(people, personID)
		}
	}
	return people, nil
}
