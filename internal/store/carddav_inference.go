package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/vcard"
)

type CardDAVReviewArtifactKind string

const (
	CardDAVReviewCurrent  CardDAVReviewArtifactKind = "current"
	CardDAVReviewPending  CardDAVReviewArtifactKind = "pending"
	CardDAVReviewConflict CardDAVReviewArtifactKind = "conflict"
)

type CardDAVReviewArtifactFence struct {
	InitialContactsHash  string                    `json:"initial_contacts_hash,omitzero"`
	Kind                 CardDAVReviewArtifactKind `json:"kind"`
	PersonID             int64                     `json:"person_id"`
	BodySHA256           string                    `json:"body_sha256"`
	PersonFingerprint    string                    `json:"person_fingerprint"`
	InferenceRevision    int64                     `json:"inference_revision"`
	ConnectionGeneration int64                     `json:"connection_generation"`
	AddressBookID        int64                     `json:"address_book_id"`
	BookSyncRevision     int64                     `json:"book_sync_revision"`
	PublicationVersion   vcard.Version             `json:"publication_version,omitzero"`
	Href                 string                    `json:"href"`
	MappingRevision      *int64                    `json:"mapping_revision"`
	RemoteETag           *string                   `json:"remote_etag"`
	MutationRevision     *int64                    `json:"mutation_revision"`
	ConflictID           *int64                    `json:"conflict_id"`
	ConflictRevision     *int64                    `json:"conflict_revision"`
}

type CardDAVPublicationReviewSource struct {
	InitialContacts        []CardDAVParticipantContact
	Person                 Person
	Snapshot               *PersonVCardSnapshot
	Inference              carddavrecord.InferenceExportState
	ConnectionGeneration   int64
	Book                   carddavrecord.AddressBook
	Publication            *carddavrecord.Publication
	Resource               *carddavrecord.Resource
	Envelope               *VCardResourceEnvelopeRecord
	HasImportedNameHistory bool
	Conflict               *carddavrecord.Conflict
}

// personInferenceExportProjection deliberately omits media bytes and every
// non-rendering input. It keeps the source classification so a declared value
// becoming inferred invalidates review even when its textual value is equal.
type personInferenceExportProjection struct {
	Attributes      []personInferenceExportAttribute  `json:"attributes"`
	Employments     []personInferenceExportEmployment `json:"employments"`
	ContactPoints   []personInferenceExportComponent  `json:"contact_points"`
	Addresses       []personInferenceExportComponent  `json:"addresses"`
	Names           []personInferenceExportComponent  `json:"names"`
	Dates           []personInferenceExportComponent  `json:"dates"`
	Categories      []personInferenceExportComponent  `json:"categories"`
	Media           []personInferenceExportComponent  `json:"media"`
	DerivedFullName *string                           `json:"derived_full_name,omitempty"`
}

type personInferenceExportAttribute struct {
	RowID    int64              `json:"-"`
	Slot     string             `json:"-"`
	Property string             `json:"property"`
	Type     AttributeValueType `json:"type"`
	Value    string             `json:"value"`
	Inferred bool               `json:"inferred"`
}

type personInferenceExportEmployment struct {
	RowID        int64    `json:"-"`
	Organization []string `json:"organization"`
	Title        string   `json:"title"`
	Role         string   `json:"role"`
	Inferred     bool     `json:"inferred"`
}

// personInferenceExportComponent is one exportable name, contact point, or
// postal address. Row holds every rendered value of the row, so a replacement
// that changes only a parameter such as GEO, URI, or SORT-AS still differs.
// Inferred ones carry review debt like attributes do, so a merge or split that
// moves them changes the receiving person's projection.
type personInferenceExportComponent struct {
	RowID    int64  `json:"-"`
	Row      string `json:"row"`
	Inferred bool   `json:"inferred"`
}

// inferenceExportEnvelope keeps the envelope fields a vCard property renders.
// Database identity, provenance detail, and timestamps stay out so a merge
// that moves an unchanged row compares equal.
type inferenceExportEnvelope struct {
	Pref       *int     `json:"pref"`
	TypeTokens []string `json:"type_tokens"`
	Group      *string  `json:"group"`
	PropID     *string  `json:"prop_id"`
	PID        []string `json:"pid"`
	AltID      *string  `json:"altid"`
}

// newInferenceExportComponent encodes a rendered property projection together
// with the envelope fields that also render on the property.
func newInferenceExportComponent[T any](row T, envelope ValueEnvelope) (personInferenceExportComponent, error) {
	encoded, err := json.Marshal(struct {
		Row      T                       `json:"row"`
		Envelope inferenceExportEnvelope `json:"envelope"`
	}{row, inferenceExportEnvelope{
		Pref: envelope.Pref, TypeTokens: envelope.TypeTokens,
		Group: envelope.VCard.Group, PropID: envelope.VCard.PropID,
		PID: envelope.VCard.PID, AltID: envelope.VCard.AltID,
	}}, json.Deterministic(true))
	if err != nil {
		return personInferenceExportComponent{}, fmt.Errorf("encode inference export component: %w", err)
	}
	return personInferenceExportComponent{
		RowID: envelope.ID, Row: string(encoded), Inferred: provenanceIsInferred(envelope.Source),
	}, nil
}

func (s *Store) loadPersonInferenceExportProjectionTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (personInferenceExportProjection, error) {
	attributes, err := s.loadPersonVCardAttributesTx(ctx, tx, personID)
	if err != nil {
		return personInferenceExportProjection{}, err
	}
	projection := personInferenceExportProjection{
		Attributes:  make([]personInferenceExportAttribute, 0),
		Employments: make([]personInferenceExportEmployment, 0),
	}
	for _, attribute := range attributes {
		if attribute.Definition.VCardProperty == nil {
			continue
		}
		for _, value := range attribute.Values {
			if value.Value.Type == AttributeValueJSON || value.Value.Type == AttributeValueRecordReference || vcard.IsReservedProperty(*attribute.Definition.VCardProperty) {
				continue
			}
			canonical, err := value.Value.CanonicalString()
			if err != nil {
				return personInferenceExportProjection{}, err
			}
			if value.Value.Type == AttributeValueTimestamp {
				canonical = value.Value.Timestamp.UTC().Format("20060102T150405Z")
			}
			projection.Attributes = append(projection.Attributes, personInferenceExportAttribute{
				RowID:    value.ID,
				Slot:     fmt.Sprintf("%d/%d", attribute.Definition.ID, value.Ordinal),
				Property: strings.ToUpper(strings.TrimSpace(*attribute.Definition.VCardProperty)),
				Type:     value.Value.Type,
				Value:    canonical,
				Inferred: provenanceIsInferred(value.Source),
			})
		}
	}
	employments, err := s.listAllEmploymentsContext(ctx, tx, EmploymentFilter{PersonID: personID})
	if err != nil {
		return personInferenceExportProjection{}, err
	}
	for _, employment := range employments {
		if !employment.IsCurrent || !employment.IsPrimary {
			continue
		}
		organization, err := getOrganizationTx(ctx, tx, employment.OrganizationID)
		if err != nil {
			return personInferenceExportProjection{}, err
		}
		contributor := personInferenceExportEmployment{
			RowID:        employment.ID,
			Organization: vcard.OrganizationComponents(organization.Name, inferenceExportEmploymentText(employment.Department)),
			Title:        inferenceExportEmploymentText(employment.Title),
			Role:         inferenceExportEmploymentText(employment.Role),
			Inferred:     provenanceIsInferred(employment.Source),
		}
		if len(contributor.Organization) != 0 || contributor.Title != "" || contributor.Role != "" {
			projection.Employments = append(projection.Employments, contributor)
		}
	}
	if err := s.loadPersonInferenceExportContactsTx(
		ctx, tx, personID, true, true, &projection,
	); err != nil {
		return personInferenceExportProjection{}, err
	}
	if err := s.loadPersonInferenceExportDetailsTx(
		ctx, tx, personID, true, &projection,
	); err != nil {
		return personInferenceExportProjection{}, err
	}
	return projection, nil
}

func (s *Store) loadPersonInferenceExportDetailsTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	currentOnly bool,
	projection *personInferenceExportProjection,
) error {
	dates, err := s.listPersonDatesTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Dates = make([]personInferenceExportComponent, 0, len(dates))
	for _, date := range dates {
		if !provenanceIsInferred(date.Envelope.Source) {
			continue
		}
		rendered, ok := date.VCardProjection()
		if !ok {
			continue
		}
		component, err := newInferenceExportComponent(rendered, date.Envelope)
		if err != nil {
			return err
		}
		projection.Dates = append(projection.Dates, component)
	}
	categories, err := s.listPersonCategoriesTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Categories = make([]personInferenceExportComponent, 0, len(categories))
	for _, category := range categories {
		if !provenanceIsInferred(category.Envelope.Source) {
			continue
		}
		rendered, ok := category.VCardProjection()
		if !ok {
			continue
		}
		component, err := newInferenceExportComponent(rendered, category.Envelope)
		if err != nil {
			return err
		}
		projection.Categories = append(projection.Categories, component)
	}
	mediaItems, err := s.listPersonMediaTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Media = make([]personInferenceExportComponent, 0, len(mediaItems))
	for _, item := range mediaItems {
		if !provenanceIsInferred(item.Envelope.Source) {
			continue
		}
		rendered, ok := item.VCardProjection()
		if !ok {
			continue
		}
		component, err := newInferenceExportComponent(rendered, item.Envelope)
		if err != nil {
			return err
		}
		projection.Media = append(projection.Media, component)
	}
	return nil
}

func (s *Store) loadPersonInferenceExportContactsTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	currentOnly, profileFallbacks bool,
	projection *personInferenceExportProjection,
) error {
	points, err := s.listPersonContactPointsTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.ContactPoints = make([]personInferenceExportComponent, 0, len(points))
	for _, point := range points {
		if !provenanceIsInferred(point.Envelope.Source) {
			continue
		}
		rendered, ok := point.VCardProjection()
		if !ok {
			continue
		}
		envelope := point.Envelope
		component, err := newInferenceExportComponent(rendered, envelope)
		if err != nil {
			return err
		}
		projection.ContactPoints = append(projection.ContactPoints, component)
	}
	names, err := s.listPersonNamesTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Names = make([]personInferenceExportComponent, 0, len(names))
	for _, name := range names {
		rendered, ok := name.VCardProjection()
		if !ok {
			continue
		}
		envelope := name.Envelope
		component, err := newInferenceExportComponent(rendered, envelope)
		if err != nil {
			return err
		}
		projection.Names = append(projection.Names, component)
	}
	if currentOnly {
		var displayName sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE id = ?`, personID).Scan(&displayName); err != nil {
			return fmt.Errorf("read person %d display name for CardDAV inference projection: %w", personID, err)
		}
		profile := PersonProfile{
			Person: Person{ID: personID, DisplayName: nullStringPtr(displayName)},
			Names:  names,
		}
		if !personInferenceProjectionHasRenderedFullName(profile, projection.Attributes) {
			if value, _, inferred, ok := profile.DerivedVCardFullName(); ok {
				if inferred {
					projection.DerivedFullName = &value
				}
			} else {
				candidates, err := renderedNameFallbackCandidates(names, projection.Attributes)
				if err != nil {
					return fmt.Errorf("derive inferred CardDAV name fallback full name: %w", err)
				}
				// profileFallbacks is false when the caller did not load
				// attributes and employment, so ORG candidates are unknown.
				if len(candidates) == 0 && profileFallbacks {
					candidates = organizationFallbackCandidates(*projection)
					if len(candidates) == 0 {
						candidates, err = contactFallbackCandidates(points, projection.Attributes)
						if err != nil {
							return fmt.Errorf("derive inferred CardDAV contact fallback full name: %w", err)
						}
					}
				}
				exposure, exposed, err := fallbackFullNameExposure(candidates)
				if err != nil {
					return err
				}
				if exposed {
					projection.DerivedFullName = &exposure
				}
			}
		}
	}
	addresses, err := s.listPersonAddressesTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Addresses = make([]personInferenceExportComponent, 0, len(addresses))
	for _, address := range addresses {
		if !provenanceIsInferred(address.Envelope.Source) {
			continue
		}
		rendered, ok, err := address.VCardProjection()
		if err != nil {
			// Legacy rows can contain values rejected by the current vCard
			// parser. Keep their identity as inferred debt so migration and
			// corrective edits remain possible; publication still validates
			// renderability.
			projection.Addresses = append(projection.Addresses, personInferenceExportComponent{
				RowID: address.Envelope.ID, Inferred: true,
			})
			continue
		}
		if !ok {
			continue
		}
		envelope := address.Envelope
		component, err := newInferenceExportComponent(rendered, envelope)
		if err != nil {
			return err
		}
		projection.Addresses = append(projection.Addresses, component)
	}
	return nil
}

// organizationFallbackCandidates mirrors the renderer's ORG fallback, which
// comes after N and before EMAIL and TEL. The current primary employment and
// attributes mapped to ORG both render ORG occurrences.
func organizationFallbackCandidates(projection personInferenceExportProjection) []fallbackFullNameCandidate {
	candidates := attributeFallbackCandidates(projection.Attributes, "ORG")
	for _, employment := range projection.Employments {
		if len(employment.Organization) == 0 {
			continue
		}
		candidates = append(candidates, fallbackFullNameCandidate{
			Table: "employments", RowID: employment.RowID,
			Value: strings.Join(employment.Organization, ";"), Inferred: employment.Inferred,
		})
	}
	return candidates
}

func personProfileHasRenderedFullName(profile PersonProfile) bool {
	for _, name := range profile.Names {
		projection, renders := name.VCardProjection()
		if renders && projection.Property == "FN" {
			return true
		}
	}
	return false
}

func personInferenceProjectionHasRenderedFullName(
	profile PersonProfile, attributes []personInferenceExportAttribute,
) bool {
	if personProfileHasRenderedFullName(profile) {
		return true
	}
	// The vCard projector treats any portable FN attribute as present, even
	// when its scalar value is empty, so it suppresses the derived fallback.
	for _, attribute := range attributes {
		if attribute.Property == "FN" {
			return true
		}
	}
	return false
}

// fallbackFullNameCandidate is one row that can supply the FN the resource
// renderer derives when a card has no formatted or structured name. Table
// keeps row IDs from different tables distinct.
type fallbackFullNameCandidate struct {
	Table    string `json:"table"`
	RowID    int64  `json:"row_id"`
	Value    string `json:"value"`
	Inferred bool   `json:"inferred"`
}

// attributeFallbackCandidates returns attribute values whose definition maps
// to property. The renderer reads every occurrence of that property in the
// merged card, whether a native row or an attribute rendered it.
func attributeFallbackCandidates(
	attributes []personInferenceExportAttribute, property string,
) []fallbackFullNameCandidate {
	var candidates []fallbackFullNameCandidate
	for _, attribute := range attributes {
		if attribute.Property != property {
			continue
		}
		value := strings.TrimSpace(attribute.Value)
		if scheme, rest, ok := strings.Cut(value, ":"); ok &&
			(property == "EMAIL" && strings.EqualFold(scheme, "mailto") ||
				property == "TEL" && strings.EqualFold(scheme, "tel")) {
			value = strings.TrimSpace(rest)
		}
		if value != "" {
			candidates = append(candidates, fallbackFullNameCandidate{
				Table: "person_attribute_values", RowID: attribute.RowID, Value: value,
				Inferred: attribute.Inferred,
			})
		}
	}
	return candidates
}

// fallbackFullNameExposure records the order-dependent FN fallback. The
// renderer takes the first candidate in the merged card, and the merge keeps a
// persisted occurrence in place while it appends a replacement row, so profile
// order cannot predict which candidate renders. Any inferred candidate can
// therefore become the visible FN. The exposure names every candidate row, so
// replacing one, even with an identical value, requires a new review. Merges
// move rows without changing their IDs, so moving an unchanged row compares
// equal.
func fallbackFullNameExposure(candidates []fallbackFullNameCandidate) (string, bool, error) {
	if !slices.ContainsFunc(candidates, func(candidate fallbackFullNameCandidate) bool {
		return candidate.Inferred
	}) {
		return "", false, nil
	}
	encoded, err := json.Marshal(candidates, json.Deterministic(true))
	if err != nil {
		return "", false, fmt.Errorf("encode CardDAV fallback full name candidates: %w", err)
	}
	return string(encoded), true, nil
}

// renderedNameFallbackCandidates mirrors the resource renderer's first-N
// fallback. A phonetic N or an attribute mapped to N can supply the visible FN
// when the profile has no formatted, structured, or display name.
func renderedNameFallbackCandidates(
	names []PersonName, attributes []personInferenceExportAttribute,
) ([]fallbackFullNameCandidate, error) {
	candidates := attributeFallbackCandidates(attributes, "N")
	for _, name := range names {
		projection, renders := name.VCardProjection()
		if !renders || projection.Property != "N" {
			continue
		}
		components, err := vcard.SplitStructuredText(projection.Value)
		if err != nil {
			if strings.ContainsAny(projection.Value, "\r\x00") {
				// Legacy malformed rows remain in the projection as inferred
				// review debt, but cannot supply a publishable fallback FN.
				continue
			}
			return nil, err
		}
		ordered := make([]string, 0, 5)
		for _, index := range []int{3, 1, 2, 0, 4} {
			if index >= len(components) {
				continue
			}
			if component := strings.TrimSpace(components[index]); component != "" {
				ordered = append(ordered, component)
			}
		}
		if len(ordered) == 0 {
			continue
		}
		candidates = append(candidates, fallbackFullNameCandidate{
			Table: personNamesTableName, RowID: name.Envelope.ID, Value: strings.Join(ordered, " "),
			Inferred: provenanceIsInferred(name.Envelope.Source),
		})
	}
	return candidates, nil
}

// contactFallbackCandidates mirrors the renderer's EMAIL-then-TEL fallback:
// the first property kind with a usable value supplies the FN.
func contactFallbackCandidates(
	points []PersonContactPoint, attributes []personInferenceExportAttribute,
) ([]fallbackFullNameCandidate, error) {
	for _, property := range []string{"EMAIL", "TEL"} {
		candidates := attributeFallbackCandidates(attributes, property)
		for _, point := range points {
			projection, ok := point.VCardProjection()
			if !ok || projection.Property != property {
				continue
			}
			value, err := vcard.UnescapeText(projection.Value)
			if err != nil {
				if strings.ContainsAny(projection.Value, "\r\x00") {
					// Keep malformed legacy contacts in the inferred review
					// projection, but do not use them as a fallback name.
					continue
				}
				return nil, err
			}
			value = strings.TrimSpace(value)
			if scheme, rest, ok := strings.Cut(value, ":"); ok &&
				(property == "EMAIL" && strings.EqualFold(scheme, "mailto") ||
					property == "TEL" && strings.EqualFold(scheme, "tel")) {
				value = rest
			}
			if value != "" {
				candidates = append(candidates, fallbackFullNameCandidate{
					Table: personmerge.PersonContactPointsTableName, RowID: point.Envelope.ID, Value: value,
					Inferred: provenanceIsInferred(point.Envelope.Source),
				})
			}
		}
		if len(candidates) > 0 {
			return candidates, nil
		}
	}
	return nil, nil
}

func inferenceExportEmploymentText(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func provenanceIsInferred(source Provenance) bool {
	return source == ProvenanceExtraction || source == ProvenanceEnrichment
}

func inferenceExportProjectionChanged(
	before, after personInferenceExportProjection,
) (bool, error) {
	// Comparing a multiset ignores row identity, ordinal gaps and catalog
	// ordering while retaining duplicate property occurrences. Declared
	// contributors cannot independently create inference debt.
	encode := func(projection personInferenceExportProjection) ([]string, error) {
		projection = inferredExportContributors(projection)
		values := make([]string, 0, len(projection.Attributes)+len(projection.Employments))
		for _, attribute := range projection.Attributes {
			encoded, err := json.Marshal(attribute, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "attribute:"+string(encoded))
		}
		for _, employment := range projection.Employments {
			encoded, err := json.Marshal(employment, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "employment:"+string(encoded))
		}
		for _, contact := range projection.ContactPoints {
			encoded, err := json.Marshal(contact, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "contact:"+string(encoded))
		}
		for _, address := range projection.Addresses {
			encoded, err := json.Marshal(address, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "address:"+string(encoded))
		}
		for _, name := range projection.Names {
			encoded, err := json.Marshal(name, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "name:"+string(encoded))
		}
		for _, date := range projection.Dates {
			encoded, err := json.Marshal(date, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "date:"+string(encoded))
		}
		for _, category := range projection.Categories {
			encoded, err := json.Marshal(category, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "category:"+string(encoded))
		}
		for _, media := range projection.Media {
			encoded, err := json.Marshal(media, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "media:"+string(encoded))
		}
		if projection.DerivedFullName != nil {
			encoded, err := json.Marshal(projection.DerivedFullName, json.Deterministic(true))
			if err != nil {
				return nil, err
			}
			values = append(values, "derived-full-name:"+string(encoded))
		}
		slices.Sort(values)
		return values, nil
	}
	left, err := encode(before)
	if err != nil {
		return false, fmt.Errorf("encode prior inference export projection: %w", err)
	}
	right, err := encode(after)
	if err != nil {
		return false, fmt.Errorf("encode updated inference export projection: %w", err)
	}
	return !slices.Equal(left, right), nil
}

func inferenceExportProjectionHasInferred(projection personInferenceExportProjection) bool {
	if projection.DerivedFullName != nil {
		return true
	}
	for _, attribute := range projection.Attributes {
		if attribute.Inferred {
			return true
		}
	}
	for _, employment := range projection.Employments {
		if employment.Inferred {
			return true
		}
	}
	for _, contact := range projection.ContactPoints {
		if contact.Inferred {
			return true
		}
	}
	for _, address := range projection.Addresses {
		if address.Inferred {
			return true
		}
	}
	for _, name := range projection.Names {
		if name.Inferred {
			return true
		}
	}
	for _, date := range projection.Dates {
		if date.Inferred {
			return true
		}
	}
	for _, category := range projection.Categories {
		if category.Inferred {
			return true
		}
	}
	for _, media := range projection.Media {
		if media.Inferred {
			return true
		}
	}
	return false
}

func (s *Store) backfillCardDAVInferenceExportState(ctx context.Context) error {
	return s.backfillCardDAVInferenceExportStateVersion(ctx, false)
}

func (s *Store) backfillCardDAVInferenceExportStateV2(ctx context.Context) error {
	return s.backfillCardDAVInferenceExportStateVersion(ctx, true)
}

func (s *Store) backfillCardDAVInferenceExportStateV3(ctx context.Context) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT person_id FROM carddav_resources r WHERE person_id IS NOT NULL AND mapping_status='mapped' AND governance='local' GROUP BY person_id ORDER BY person_id`)
		if err != nil {
			return fmt.Errorf("list people for CardDAV inference backfill: %w", err)
		}
		ids, err := scanInt64Rows(rows)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		for _, id := range ids {
			var current, history personInferenceExportProjection
			if err := s.loadPersonInferenceExportContactsTx(ctx, tx, id, true, false, &current); err != nil {
				return err
			}
			if err := s.loadPersonInferenceExportContactsTx(ctx, tx, id, false, false, &history); err != nil {
				return err
			}
			currentRows, retired := inferredContactRows(current), inferredContactRows(history)
			hasRetired := false
			for table, rowIDs := range retired {
				for rowID := range rowIDs {
					if currentRows[table][rowID] {
						delete(rowIDs, rowID)
					} else {
						hasRetired = true
					}
				}
			}
			if !hasRetired {
				continue
			}
			matches, err := s.contactInferenceMappingsMatchTx(ctx, tx, id, retired, `EXISTS(SELECT 1 FROM carddav_resources r WHERE r.person_id=e.person_id AND r.mapping_status='mapped' AND r.governance='local' AND e.source_ref='carddav:' || CAST(r.address_book_id AS TEXT) AND e.source_resource_uid=r.href)`, true)
			if err != nil {
				return err
			}
			if matches {
				if err := s.advancePersonInferenceExportRevisionTx(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Store) backfillCardDAVInferenceExportStateV4(ctx context.Context) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		detailState, err := s.loadAllDetailRowInferenceStateTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM persons ORDER BY id`)
		if err != nil {
			return fmt.Errorf("list people for CardDAV detail inference backfill: %w", err)
		}
		ids, err := scanInt64Rows(rows)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		for _, personID := range ids {
			if err := s.backfillPersonCardDAVInferenceV4Tx(ctx, tx, personID, detailState); err != nil {
				return err
			}
		}
		if err := s.backfillCardDAVApprovedVCardVersionsTx(ctx, tx); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) backfillCardDAVApprovedVCardVersionsTx(ctx context.Context, tx *loggedTx) error {
	rows, err := tx.QueryContext(ctx, `SELECT person_id, approved_address_book_id
		FROM person_carddav_inference_state
		WHERE approved_revision > 0 AND approved_address_book_id IS NOT NULL AND approved_vcard_version IS NULL
		ORDER BY person_id`)
	if err != nil {
		return fmt.Errorf("list approved CardDAV inference rows for version backfill: %w", err)
	}
	type target struct {
		personID, bookID int64
	}
	var targets []target
	for rows.Next() {
		var item target
		if err := rows.Scan(&item.personID, &item.bookID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan approved CardDAV inference row for version backfill: %w", err)
		}
		targets = append(targets, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, item := range targets {
		version, err := s.provenLegacyCardDAVApprovalVersionTx(ctx, tx, item.personID, item.bookID)
		if err != nil {
			return err
		}
		if version == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_carddav_inference_state
			SET approved_vcard_version = ? WHERE person_id = ?`, string(version), item.personID); err != nil {
			return fmt.Errorf("backfill approved CardDAV vCard version: %w", err)
		}
	}
	return nil
}

// provenLegacyCardDAVApprovalVersionTx returns the vCard version only when a
// pre-91 approval can be proven not to widen rendered fields: either the
// effective target is vCard 3.0 (which omits v4-only properties) or a unique
// locally-published vCard 4.0 resource already exists on that book. Unmapped
// or ambiguous approvals on v4-only books stay NULL so they require review.
func (s *Store) provenLegacyCardDAVApprovalVersionTx(
	ctx context.Context, tx *loggedTx, personID, bookID int64,
) (vcard.Version, error) {
	if bookID <= 0 {
		return "", nil
	}
	var rawVersions []byte
	err := tx.QueryRowContext(ctx, `SELECT supported_vcard_versions FROM carddav_address_books WHERE id = ?`, bookID).Scan(&rawVersions)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load CardDAV address book versions: %w", err)
	}
	var book carddavrecord.AddressBook
	if err := json.Unmarshal(rawVersions, &book.SupportedVCardVersions); err != nil {
		return "", fmt.Errorf("decode CardDAV address book versions: %w", err)
	}
	resource, err := carddavrecord.FindResourceForPerson(ctx, tx, bookID, personID, "")
	if errors.Is(err, carddavrecord.ErrResourceAmbiguous) {
		return "", nil
	}
	if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return "", err
	}
	var stored vcard.Version
	if resource != nil {
		envelope, envErr := s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", bookID), resource.Href)
		if envErr != nil && !errors.Is(envErr, ErrVCardResourceNotFound) {
			return "", envErr
		}
		if envelope != nil {
			stored = envelope.RenderMetadata.StoredVersion
		}
	}
	effective := book.PublicationVersion(stored)
	if effective == vcard.Version30 {
		return vcard.Version30, nil
	}
	// Legacy schema-90 approvals did not record which vCard version the user
	// reviewed. A stored v4 resource can come from a server-side v3->v4
	// conversion or matching a remote v4 card after a failed v3 create, so
	// leave legacy v4 approvals unversioned (pending review).
	return "", nil
}

type detailBackfillInferenceState struct {
	inferred                map[string]map[int64]bool
	existing                map[string]map[int64]bool
	inferredDatesOrMedia    map[int64]bool
	inferredCurrentCategory map[int64]bool
	inferredHistoryCategory map[int64]bool
}

func (s *Store) loadAllDetailRowInferenceStateTx(
	ctx context.Context, tx *loggedTx,
) (*detailBackfillInferenceState, error) {
	state := &detailBackfillInferenceState{
		inferred:                make(map[string]map[int64]bool, 3),
		existing:                make(map[string]map[int64]bool, 3),
		inferredDatesOrMedia:    make(map[int64]bool),
		inferredCurrentCategory: make(map[int64]bool),
		inferredHistoryCategory: make(map[int64]bool),
	}
	for _, table := range []string{"person_dates", "person_media"} {
		state.inferred[table] = make(map[int64]bool)
		state.existing[table] = make(map[int64]bool)
		rows, queryErr := tx.QueryContext(ctx, `SELECT id, person_id, source FROM `+table)
		if queryErr != nil {
			return nil, fmt.Errorf("load %s inference state for CardDAV backfill: %w", table, queryErr)
		}
		for rows.Next() {
			var id, personID int64
			var source Provenance
			if scanErr := rows.Scan(&id, &personID, &source); scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan %s inference state for CardDAV backfill: %w", table, scanErr)
			}
			state.existing[table][id] = true
			if provenanceIsInferred(source) {
				state.inferred[table][id] = true
				state.inferredDatesOrMedia[personID] = true
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return nil, rowsErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return nil, closeErr
		}
	}
	// Load person_categories in one pass so backfill does not full-scan
	// person_categories once per person (its indexes are partial on active rows).
	state.inferred["person_categories"] = make(map[int64]bool)
	state.existing["person_categories"] = make(map[int64]bool)
	catRows, err := tx.QueryContext(ctx, `SELECT id, person_id, original_value, normalized_value, source, active_until, superseded_at FROM person_categories`)
	if err != nil {
		return nil, fmt.Errorf("load person_categories inference state for CardDAV backfill: %w", err)
	}
	for catRows.Next() {
		var id, personID int64
		var originalValue, normalizedValue string
		var source Provenance
		var activeUntil, supersededAt sql.NullString
		if scanErr := catRows.Scan(&id, &personID, &originalValue, &normalizedValue, &source, &activeUntil, &supersededAt); scanErr != nil {
			_ = catRows.Close()
			return nil, fmt.Errorf("scan person_categories inference state for CardDAV backfill: %w", scanErr)
		}
		state.existing["person_categories"][id] = true
		if !provenanceIsInferred(source) {
			continue
		}
		state.inferred["person_categories"][id] = true
		cat := PersonCategory{OriginalValue: originalValue, NormalizedValue: normalizedValue}
		if _, ok := cat.VCardProjection(); !ok {
			continue
		}
		state.inferredHistoryCategory[personID] = true
		if !activeUntil.Valid && !supersededAt.Valid {
			state.inferredCurrentCategory[personID] = true
		}
	}
	if err := errors.Join(catRows.Err(), catRows.Close()); err != nil {
		return nil, err
	}
	return state, nil
}

func detailMappingNeedsReview(
	mapping vcard.NativeMapping, inferred, existing map[string]map[int64]bool,
) bool {
	if _, isDetail := existing[mapping.Table]; !isDetail {
		return false
	}
	return inferred[mapping.Table][mapping.RowID] || !existing[mapping.Table][mapping.RowID]
}

func envelopeMetadataHasInferredDetail(
	raw []byte, inferred, existing map[string]map[int64]bool,
) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	envelope, err := vcard.UnmarshalResourceMetadata(raw)
	if err != nil {
		return false, err
	}
	for _, mapping := range envelope.NativeMappings {
		if detailMappingNeedsReview(mapping, inferred, existing) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) backfillPersonCardDAVInferenceV4Tx(
	ctx context.Context, tx *loggedTx, personID int64,
	detailState *detailBackfillInferenceState,
) error {
	needsReview := detailState.inferredCurrentCategory[personID]
	hasHistory := detailState.inferredHistoryCategory[personID]
	if detailState.inferredDatesOrMedia[personID] {
		var current, history personInferenceExportProjection
		if err := s.loadPersonInferenceExportDatesAndMediaTx(ctx, tx, personID, true, &current); err != nil {
			return err
		}
		needsReview = needsReview || inferenceExportProjectionHasInferred(current)
		if err := s.loadPersonInferenceExportDatesAndMediaTx(ctx, tx, personID, false, &history); err != nil {
			return err
		}
		hasHistory = hasHistory || inferenceExportProjectionHasInferred(history)
	}

	if !needsReview {
		var err error
		needsReview, err = s.personPublishedEnvelopesNeedDetailReviewTx(ctx, tx, personID, detailState.inferred, detailState.existing)
		if err != nil {
			return err
		}
	}
	pendingCreate, err := s.invalidateLegacyCardDAVPendingCreateV4Tx(ctx, tx, personID, hasHistory, detailState.inferred, detailState.existing)
	if err != nil {
		return err
	}
	conflictCreate, err := s.invalidateLegacyCardDAVConflictCreatesV4Tx(ctx, tx, personID, hasHistory, detailState.inferred, detailState.existing)
	if err != nil {
		return err
	}
	updateIntent, err := s.personHasPendingUpdateDetailInferenceTx(ctx, tx, personID, detailState.inferred, detailState.existing)
	if err != nil {
		return err
	}
	if needsReview || pendingCreate || conflictCreate || updateIntent {
		return s.advancePersonInferenceExportRevisionTx(ctx, tx, personID)
	}
	return nil
}

func (s *Store) loadPersonInferenceExportDatesAndMediaTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	currentOnly bool,
	projection *personInferenceExportProjection,
) error {
	dates, err := s.listPersonDatesTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Dates = make([]personInferenceExportComponent, 0, len(dates))
	for _, date := range dates {
		if !provenanceIsInferred(date.Envelope.Source) {
			continue
		}
		rendered, ok := date.VCardProjection()
		if !ok {
			continue
		}
		component, err := newInferenceExportComponent(rendered, date.Envelope)
		if err != nil {
			return err
		}
		projection.Dates = append(projection.Dates, component)
	}
	mediaItems, err := s.listPersonMediaTx(ctx, tx, personID, currentOnly)
	if err != nil {
		return err
	}
	projection.Media = make([]personInferenceExportComponent, 0, len(mediaItems))
	for _, media := range mediaItems {
		if !provenanceIsInferred(media.Envelope.Source) {
			continue
		}
		rendered, ok := media.VCardProjection()
		if !ok {
			continue
		}
		component, err := newInferenceExportComponent(rendered, media.Envelope)
		if err != nil {
			return err
		}
		projection.Media = append(projection.Media, component)
	}
	return nil
}

func (s *Store) personPublishedEnvelopesNeedDetailReviewTx(
	ctx context.Context, tx *loggedTx, personID int64,
	inferred, existing map[string]map[int64]bool,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.source_resource_uid, e.resource_metadata
		FROM vcard_resource_envelopes e
		WHERE e.person_id = ? AND (
			EXISTS(SELECT 1 FROM carddav_publications p
				WHERE p.person_id = e.person_id AND p.desired = TRUE
				  AND e.source_ref = 'carddav:' || CAST(p.address_book_id AS TEXT)
				  AND e.source_resource_uid = p.href)
			OR EXISTS(SELECT 1 FROM carddav_resources r
				WHERE r.person_id = e.person_id AND r.mapping_status = 'mapped' AND r.governance = 'local'
				  AND e.source_ref = 'carddav:' || CAST(r.address_book_id AS TEXT)
				  AND e.source_resource_uid = r.href)
		)`, personID)
	if err != nil {
		return false, fmt.Errorf("load published CardDAV detail mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	matched := false
	for rows.Next() {
		var href string
		var raw sql.NullString
		if err := rows.Scan(&href, &raw); err != nil {
			return false, err
		}
		if !raw.Valid {
			continue
		}
		ok, err := envelopeMetadataHasInferredDetail([]byte(raw.String), inferred, existing)
		if err != nil {
			return false, fmt.Errorf("decode detail inference metadata for %s: %w", href, err)
		}
		if ok {
			matched = true
		}
	}
	return matched, rows.Err()
}

func (s *Store) invalidateLegacyCardDAVPendingCreateV4Tx(
	ctx context.Context, tx *loggedTx, personID int64, hasHistory bool,
	inferred, existing map[string]map[int64]bool,
) (bool, error) {
	var metadata []byte
	err := tx.QueryRowContext(ctx, `SELECT outgoing_envelope_metadata FROM carddav_publications
		WHERE person_id = ? AND pending_operation = ?`, personID, carddavrecord.MutationCreate).Scan(&metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load pending CardDAV create ownership: %w", err)
	}
	invalidate := hasHistory
	if !invalidate {
		invalidate, err = envelopeMetadataHasInferredDetail(metadata, inferred, existing)
		if err != nil {
			return false, fmt.Errorf("decode pending CardDAV create ownership: %w", err)
		}
	}
	if !invalidate {
		return false, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE carddav_publications
		SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL
		WHERE person_id=? AND pending_operation=?`, personID, carddavrecord.MutationCreate)
	if err != nil {
		return false, fmt.Errorf("invalidate legacy CardDAV create approval: %w", err)
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

func (s *Store) invalidateLegacyCardDAVConflictCreatesV4Tx(
	ctx context.Context, tx *loggedTx, personID int64, hasHistory bool,
	inferred, existing map[string]map[int64]bool,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.local_mutation_intent FROM carddav_conflicts c
		WHERE c.status=? AND c.local_mutation_intent IS NOT NULL
		  AND EXISTS(SELECT 1 FROM carddav_resources r WHERE r.address_book_id=c.address_book_id
			AND r.href=c.href AND r.person_id=?)`, carddavrecord.ConflictUnresolved, personID)
	if err != nil {
		return false, fmt.Errorf("load legacy CardDAV conflict creates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	intents := make(map[int64]carddavrecord.ConflictIntentV1)
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return false, err
		}
		var intent carddavrecord.ConflictIntentV1
		if err := json.Unmarshal(raw, &intent); err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict create: %w", err)
		}
		if intent.Operation != carddavrecord.MutationCreate {
			continue
		}
		invalidate := hasHistory
		if !invalidate {
			invalidate, err = envelopeMetadataHasInferredDetail(intent.EnvelopeMetadata, inferred, existing)
			if err != nil {
				return false, fmt.Errorf("decode legacy CardDAV conflict create ownership: %w", err)
			}
		}
		if invalidate {
			intents[id] = intent
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for id, intent := range intents {
		intent.AuthorizationGeneration = 0
		encoded, err := json.Marshal(intent, json.Deterministic(true))
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=?,
			approved_local_body_sha256=NULL, approved_local_inference_revision=NULL, approved_conflict_revision=NULL
			WHERE id=?`, encoded, id); err != nil {
			return false, fmt.Errorf("invalidate legacy CardDAV conflict create approval: %w", err)
		}
	}
	return len(intents) > 0, nil
}

func (s *Store) personHasPendingUpdateDetailInferenceTx(
	ctx context.Context, tx *loggedTx, personID int64,
	inferred, existing map[string]map[int64]bool,
) (bool, error) {
	var pendingMetadata []byte
	err := tx.QueryRowContext(ctx, `SELECT outgoing_envelope_metadata FROM carddav_publications
		WHERE person_id=? AND pending_operation=?`, personID, carddavrecord.MutationUpdate).Scan(&pendingMetadata)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("load pending CardDAV update ownership: %w", err)
	}
	if matched, err := envelopeMetadataHasInferredDetail(pendingMetadata, inferred, existing); err != nil {
		return false, fmt.Errorf("decode pending CardDAV update ownership: %w", err)
	} else if matched {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.local_mutation_intent FROM carddav_conflicts c
		WHERE c.status=? AND c.local_mutation_intent IS NOT NULL
		  AND EXISTS(SELECT 1 FROM carddav_resources r WHERE r.address_book_id=c.address_book_id
			AND r.href=c.href AND r.person_id=?)`, carddavrecord.ConflictUnresolved, personID)
	if err != nil {
		return false, fmt.Errorf("load legacy CardDAV conflict update intents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var intent carddavrecord.ConflictIntentV1
		if err := json.Unmarshal(raw, &intent); err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict update intent: %w", err)
		}
		if intent.Operation != carddavrecord.MutationUpdate || intent.PersonID != personID {
			continue
		}
		if matched, err := envelopeMetadataHasInferredDetail(intent.EnvelopeMetadata, inferred, existing); err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict update ownership: %w", err)
		} else if matched {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) backfillCardDAVInferenceExportStateVersion(ctx context.Context, contactsOnly bool) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM persons ORDER BY id`)
		if err != nil {
			return fmt.Errorf("list people for CardDAV inference export backfill: %w", err)
		}
		defer func() { _ = rows.Close() }()
		personIDs := make([]int64, 0)
		for rows.Next() {
			var personID int64
			if err := rows.Scan(&personID); err != nil {
				return fmt.Errorf("scan CardDAV inference export backfill person: %w", err)
			}
			personIDs = append(personIDs, personID)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate CardDAV inference export backfill people: %w", err)
		}
		for _, personID := range personIDs {
			if contactsOnly {
				if err := s.backfillPersonCardDAVInferenceV2Tx(ctx, tx, personID); err != nil {
					return err
				}
				continue
			}
			projection, err := s.loadPersonInferenceExportProjectionTx(ctx, tx, personID)
			if err != nil {
				return fmt.Errorf("load CardDAV inference export backfill projection: %w", err)
			}
			needsReview := inferenceExportProjectionHasInferred(projection)
			if !needsReview {
				needsReview, err = s.personHasPublishedInferenceHistoryTx(ctx, tx, personID)
				if err != nil {
					return err
				}
			}
			if needsReview {
				if _, err := tx.ExecContext(ctx, `INSERT INTO person_carddav_inference_state
                    (person_id, inference_revision) VALUES (?, 1)
                    ON CONFLICT(person_id) DO NOTHING`, personID); err != nil {
					return fmt.Errorf("initialize CardDAV inference export state: %w", err)
				}
			}
		}
		return nil
	})
}

func (s *Store) backfillPersonCardDAVInferenceV2Tx(ctx context.Context, tx *loggedTx, personID int64) error {
	var current, history personInferenceExportProjection
	if err := s.loadPersonInferenceExportContactsTx(ctx, tx, personID, true, false, &current); err != nil {
		return err
	}
	needsReview := inferenceExportProjectionHasInferred(current)
	if err := s.loadPersonInferenceExportContactsTx(ctx, tx, personID, false, false, &history); err != nil {
		return err
	}
	if inferenceExportProjectionHasInferred(history) {
		if !needsReview {
			var err error
			needsReview, err = s.personHasPublishedContactInferenceTx(ctx, tx, personID, history)
			if err != nil {
				return err
			}
		}
		// Frozen requests may still contain inferred contributors retired since
		// the request. Their v1 approval never covered these fields.
		result, err := tx.ExecContext(ctx, `UPDATE carddav_publications
            SET approved_body_sha256=NULL, approved_inference_revision=NULL, approved_mutation_revision=NULL
            WHERE person_id=? AND pending_operation=?`, personID, carddavrecord.MutationCreate)
		if err != nil {
			return fmt.Errorf("invalidate legacy CardDAV create approval: %w", err)
		}
		pending, err := result.RowsAffected()
		if err != nil {
			return err
		}
		conflict, err := s.invalidateLegacyCardDAVConflictCreatesTx(ctx, tx, personID)
		if err != nil {
			return err
		}
		updateIntent, err := s.personHasPendingUpdateInferenceTx(ctx, tx, personID, history)
		if err != nil {
			return err
		}
		needsReview = needsReview || pending > 0 || conflict || updateIntent
	}
	if needsReview {
		return s.advancePersonInferenceExportRevisionTx(ctx, tx, personID)
	}
	return nil
}

// personHasPendingUpdateInferenceTx recognizes inferred contributors captured
// by an ordinary pending UPDATE or unresolved conflict intent even when the
// row is retired and the stored remote envelope never owned that property.
// Keep both intents unchanged so recovery can still confirm the exact canonical
// write read-only.
func (s *Store) personHasPendingUpdateInferenceTx(
	ctx context.Context, tx *loggedTx, personID int64, history personInferenceExportProjection,
) (bool, error) {
	return s.personHasPendingUpdateInferenceRowsTx(ctx, tx, personID, inferredContactRows(history))
}

func (s *Store) personHasPendingUpdateInferenceRowsTx(
	ctx context.Context, tx *loggedTx, personID int64, inferredRows map[string]map[int64]bool,
) (bool, error) {
	var pendingMetadata []byte
	err := tx.QueryRowContext(ctx, `SELECT outgoing_envelope_metadata FROM carddav_publications
        WHERE person_id=? AND pending_operation=?`, personID, carddavrecord.MutationUpdate).Scan(&pendingMetadata)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("load pending CardDAV update ownership: %w", err)
	}
	if len(pendingMetadata) > 0 {
		envelope, err := vcard.UnmarshalResourceMetadata(pendingMetadata)
		if err != nil {
			return false, fmt.Errorf("decode pending CardDAV update ownership: %w", err)
		}
		for _, mapping := range envelope.NativeMappings {
			if inferredRows[mapping.Table][mapping.RowID] {
				return true, nil
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.local_mutation_intent FROM carddav_conflicts c
        WHERE c.status=? AND c.local_mutation_intent IS NOT NULL
          AND EXISTS(SELECT 1 FROM carddav_resources r WHERE r.address_book_id=c.address_book_id
            AND r.href=c.href AND r.person_id=?)`, carddavrecord.ConflictUnresolved, personID)
	if err != nil {
		return false, fmt.Errorf("load legacy CardDAV conflict update intents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var intent carddavrecord.ConflictIntentV1
		if err := json.Unmarshal(raw, &intent); err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict update intent: %w", err)
		}
		if intent.Operation != carddavrecord.MutationUpdate || intent.PersonID != personID || len(intent.EnvelopeMetadata) == 0 {
			continue
		}
		envelope, err := vcard.UnmarshalResourceMetadata(intent.EnvelopeMetadata)
		if err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict update ownership: %w", err)
		}
		for _, mapping := range envelope.NativeMappings {
			if inferredRows[mapping.Table][mapping.RowID] {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func inferredContactRows(projection personInferenceExportProjection) map[string]map[int64]bool {
	byTable := map[string]map[int64]bool{}
	for table, components := range map[string][]personInferenceExportComponent{
		personNamesTableName: projection.Names, personmerge.PersonContactPointsTableName: projection.ContactPoints,
		personAddressesTableName: projection.Addresses,
	} {
		byTable[table] = make(map[int64]bool)
		for _, component := range components {
			if component.Inferred {
				byTable[table][component.RowID] = true
			}
		}
	}
	return byTable
}

func (s *Store) personHasPublishedContactInferenceTx(ctx context.Context, tx *loggedTx, personID int64, history personInferenceExportProjection) (bool, error) {
	return s.contactInferenceMappingsMatchTx(ctx, tx, personID, inferredContactRows(history), `EXISTS(SELECT 1 FROM carddav_publications p
            WHERE p.person_id=e.person_id AND p.desired=TRUE
              AND e.source_ref='carddav:' || CAST(p.address_book_id AS TEXT)
              AND e.source_resource_uid=p.href)`, false)
}

func (s *Store) contactInferenceMappingsMatchTx(ctx context.Context, tx *loggedTx, personID int64, byTable map[string]map[int64]bool, predicate string, validateMetadata bool) (bool, error) {
	mappingsExpr := "json_extract(e.resource_metadata, '$.native_mappings')"
	if s.IsPostgreSQL() {
		mappingsExpr = "e.resource_metadata ->> 'native_mappings'"
	}
	if validateMetadata {
		mappingsExpr = "e.resource_metadata"
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.source_resource_uid, `+mappingsExpr+` FROM vcard_resource_envelopes e WHERE e.person_id=? AND `+predicate, personID)
	if err != nil {
		return false, fmt.Errorf("load contact inference mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	matched := false
	for rows.Next() {
		var href string
		var raw sql.NullString
		if err := rows.Scan(&href, &raw); err != nil {
			return false, err
		}
		if !raw.Valid {
			continue
		}
		var mappings []vcard.NativeMapping
		if validateMetadata {
			envelope, err := vcard.UnmarshalResourceMetadata([]byte(raw.String))
			if err != nil {
				return false, fmt.Errorf("decode contact inference metadata for %s: %w", href, err)
			}
			mappings = envelope.NativeMappings
		} else if err := json.Unmarshal([]byte(raw.String), &mappings); err != nil {
			return false, fmt.Errorf("decode contact inference mappings: %w", err)
		}
		for _, mapping := range mappings {
			if byTable[mapping.Table][mapping.RowID] {
				matched = true
				if !validateMetadata {
					return true, nil
				}
				break
			}
		}
	}
	return matched, rows.Err()
}

func (s *Store) invalidateLegacyCardDAVConflictCreatesTx(ctx context.Context, tx *loggedTx, personID int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.local_mutation_intent FROM carddav_conflicts c
        WHERE c.status=? AND c.local_mutation_intent IS NOT NULL
          AND EXISTS(SELECT 1 FROM carddav_resources r WHERE r.address_book_id=c.address_book_id
            AND r.href=c.href AND r.person_id=?)`, carddavrecord.ConflictUnresolved, personID)
	if err != nil {
		return false, fmt.Errorf("load legacy CardDAV conflict creates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	intents := make(map[int64]carddavrecord.ConflictIntentV1)
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return false, err
		}
		var intent carddavrecord.ConflictIntentV1
		if err := json.Unmarshal(raw, &intent); err != nil {
			return false, fmt.Errorf("decode legacy CardDAV conflict create: %w", err)
		}
		if intent.Operation == carddavrecord.MutationCreate {
			intents[id] = intent
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for id, intent := range intents {
		// Preserve bytes for canonical confirmation. After a 404, the stale
		// authorization releases this intent and requires a fresh review.
		intent.AuthorizationGeneration = 0
		encoded, err := json.Marshal(intent, json.Deterministic(true))
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=?,
            approved_local_body_sha256=NULL, approved_local_inference_revision=NULL, approved_conflict_revision=NULL
            WHERE id=?`, encoded, id); err != nil {
			return false, fmt.Errorf("invalidate legacy CardDAV conflict create approval: %w", err)
		}
	}
	return len(intents) > 0, nil
}

// personHasPublishedInferenceHistoryTx conservatively recognizes prior inferred
// contributors only for an existing desired or pending publication. Applied
// projection references survive physical deletion; claims alone prove nothing.
func (s *Store) personHasPublishedInferenceHistoryTx(ctx context.Context, tx *loggedTx, personID int64) (bool, error) {
	var published bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM carddav_publications
    WHERE person_id = ? AND (desired = TRUE OR pending_operation IS NOT NULL))`, personID).Scan(&published); err != nil {
		return false, fmt.Errorf("check historical inference publication: %w", err)
	}
	if !published {
		return false, nil
	}
	var employmentHistory bool
	if err := tx.QueryRowContext(ctx, `SELECT
    EXISTS(SELECT 1 FROM employments WHERE person_id = ? AND source IN ('extraction', 'enrichment'))
    OR EXISTS(SELECT 1 FROM person_fact_decisions d
       WHERE d.person_id = ? AND d.action = 'applied' AND d.projection_kind = 'employment'
         AND d.projection_row_id IS NOT NULL AND EXISTS(SELECT 1 FROM person_fact_claims c
           WHERE c.id = d.claim_id AND c.origin IN ('extraction', 'enrichment', 'brief')))`, personID, personID).Scan(&employmentHistory); err != nil {
		return false, fmt.Errorf("check inferred employment history: %w", err)
	}
	if employmentHistory {
		return true, nil
	}
	// Retired attribute values keep their provenance. Include applied references
	// as well, since native mappings can outlive the referenced projection row.
	rows, err := tx.QueryContext(ctx, `SELECT v.id, d.vcard_property,
    v.value_json IS NULL AND v.value_record_id IS NULL
    FROM person_attribute_values v JOIN attribute_definitions d ON d.id = v.definition_id
    WHERE v.person_id = ? AND v.source IN ('extraction', 'enrichment')
    UNION ALL SELECT d.projection_row_id, NULL, FALSE FROM person_fact_decisions d
    WHERE d.person_id = ? AND d.action = 'applied' AND d.projection_kind = 'person_attribute'
      AND d.projection_row_id IS NOT NULL AND EXISTS(SELECT 1 FROM person_fact_claims c
        WHERE c.id = d.claim_id AND c.origin IN ('extraction', 'enrichment', 'brief'))`, personID, personID)
	if err != nil {
		return false, fmt.Errorf("load inferred attribute history: %w", err)
	}
	inferredRows := make(map[int64]bool)
	portable := false
	for rows.Next() {
		var id int64
		var property sql.NullString
		var supported bool
		if err := rows.Scan(&id, &property, &supported); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan inferred attribute history: %w", err)
		}
		inferredRows[id] = true
		if supported && property.Valid && strings.TrimSpace(property.String) != "" && !vcard.IsReservedProperty(property.String) {
			portable = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate inferred attribute history: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if portable {
		return true, nil
	}
	if len(inferredRows) == 0 {
		return false, nil
	}
	// Select only mapping metadata: full envelopes may contain large media bodies
	// and property trees, which are irrelevant to migration attribution.
	mappingsExpr := "json_extract(resource_metadata, '$.native_mappings')"
	if s.IsPostgreSQL() {
		mappingsExpr = "resource_metadata ->> 'native_mappings'"
	}
	rows, err = tx.QueryContext(ctx, `SELECT `+mappingsExpr+` FROM vcard_resource_envelopes
    WHERE person_id = ? AND source_ref = 'carddav:' || CAST((SELECT address_book_id
       FROM carddav_publications WHERE person_id = ?) AS TEXT)`, personID, personID)
	if err != nil {
		return false, fmt.Errorf("load historical native mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	found := false
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return false, fmt.Errorf("scan historical native mappings: %w", err)
		}
		if !raw.Valid {
			continue
		}
		var mappings []vcard.NativeMapping
		if err := json.Unmarshal([]byte(raw.String), &mappings); err != nil {
			return false, fmt.Errorf("decode historical native mappings: %w", err)
		}
		for _, mapping := range mappings {
			if mapping.Table == "person_attribute_values" && inferredRows[mapping.RowID] {
				found = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate historical native mappings: %w", err)
	}
	return found, nil
}

// advancePersonInferenceExportRevisionTx serializes first invalidation with
// review approval on the person row, then creates or advances the sparse state
// row in the caller-owned transaction.
func (s *Store) advancePersonInferenceExportRevisionTx(
	ctx context.Context, tx *loggedTx, personID int64,
) error {
	var lockedID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM persons WHERE id = ?`+
		s.dialect.SelectForUpdate(), personID).Scan(&lockedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPersonNotFound
		}
		return fmt.Errorf("lock person inference export state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_carddav_inference_state
		(person_id, inference_revision) VALUES (?, 1)
		ON CONFLICT(person_id) DO UPDATE SET
		inference_revision = person_carddav_inference_state.inference_revision + 1`, personID); err != nil {
		return fmt.Errorf("advance person inference export revision: %w", err)
	}
	return nil
}

func (s *Store) getCardDAVInferenceExportStateTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (carddavrecord.InferenceExportState, error) {
	state := carddavrecord.InferenceExportState{PersonID: personID}
	var generation, bookID sql.NullInt64
	var approvedVersion sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT inference_revision, approved_revision,
		approved_connection_generation, approved_address_book_id, approved_vcard_version
		FROM person_carddav_inference_state WHERE person_id = ?`, personID).Scan(
		&state.InferenceRevision, &state.ApprovedRevision, &generation, &bookID, &approvedVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return carddavrecord.InferenceExportState{}, fmt.Errorf("load person inference export state: %w", err)
	}
	state.ApprovedConnectionGeneration = dbcore.NullInt64(generation)
	state.ApprovedAddressBookID = dbcore.NullInt64(bookID)
	if approvedVersion.Valid {
		state.ApprovedVCardVersion = vcard.Version(approvedVersion.String)
	}
	return state, nil
}

func (s *Store) clearCardDAVInferenceApprovalsForBooksTx(
	ctx context.Context, tx *loggedTx, bookIDs ...int64,
) error {
	placeholders, args := sortedIDPlaceholders(bookIDs)
	if placeholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_carddav_inference_state
		SET approved_revision = 0, approved_connection_generation = NULL,
		approved_address_book_id = NULL, approved_vcard_version = NULL
		WHERE approved_address_book_id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("clear CardDAV inference approvals for books: %w", err)
	}
	conflictArgs := append([]any{carddavrecord.ConflictUnresolved}, args...)
	if _, err := tx.ExecContext(ctx, `UPDATE carddav_conflicts
		SET approved_local_body_sha256 = NULL, approved_local_inference_revision = NULL,
		approved_conflict_revision = NULL
		WHERE status = ? AND address_book_id IN (`+placeholders+`)`, conflictArgs...); err != nil {
		return fmt.Errorf("clear CardDAV conflict inference approvals for books: %w", err)
	}
	return nil
}

func (source *CardDAVPublicationReviewSource) PublicationVersion() vcard.Version {
	if source == nil {
		return ""
	}
	var stored vcard.Version
	if source.Envelope != nil {
		stored = source.Envelope.RenderMetadata.StoredVersion
	}
	return source.Book.PublicationVersion(stored)
}

func cardDAVBodyVCardVersion(body, metadata []byte) vcard.Version {
	if len(metadata) > 0 {
		if envelope, err := vcard.UnmarshalResourceMetadata(metadata); err == nil && envelope.RenderMetadata.StoredVersion != "" {
			return envelope.RenderMetadata.StoredVersion
		}
	}
	if len(body) > 0 {
		if envelope, err := vcard.ParseResourceEnvelope(body); err == nil && envelope.RenderMetadata.StoredVersion != "" {
			return envelope.RenderMetadata.StoredVersion
		}
	}
	return ""
}

func (s *Store) effectiveCardDAVPublicationVersionTx(
	ctx context.Context, tx *loggedTx, personID, bookID int64,
) (vcard.Version, error) {
	if bookID <= 0 {
		return "", nil
	}
	var rawVersions []byte
	err := tx.QueryRowContext(ctx, `SELECT supported_vcard_versions FROM carddav_address_books WHERE id = ?`, bookID).Scan(&rawVersions)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load CardDAV address book versions: %w", err)
	}
	var book carddavrecord.AddressBook
	if err := json.Unmarshal(rawVersions, &book.SupportedVCardVersions); err != nil {
		return "", fmt.Errorf("decode CardDAV address book versions: %w", err)
	}
	var stored vcard.Version
	resource, err := carddavrecord.FindResourceForPerson(ctx, tx, bookID, personID, "")
	if errors.Is(err, carddavrecord.ErrResourceAmbiguous) {
		return "", nil
	}
	if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return "", err
	}
	if resource != nil {
		envelope, envErr := s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", bookID), resource.Href)
		if envErr != nil && !errors.Is(envErr, ErrVCardResourceNotFound) {
			return "", envErr
		}
		if envelope != nil {
			stored = envelope.RenderMetadata.StoredVersion
		}
	}
	return book.PublicationVersion(stored), nil
}

// LoadCardDAVPublicationReviewSourceContext reads all rendering inputs and
// publication fences from one consistent database snapshot.
func (s *Store) LoadCardDAVPublicationReviewSourceContext(
	ctx context.Context, personID int64,
) (*CardDAVPublicationReviewSource, error) {
	var source *CardDAVPublicationReviewSource
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		source, err = s.loadCardDAVPublicationReviewSourceTx(ctx, tx, personID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return source, nil
}

func (s *Store) loadCardDAVPublicationReviewSourceTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (*CardDAVPublicationReviewSource, error) {
	inference, err := s.getCardDAVInferenceExportStateTx(ctx, tx, personID)
	if err != nil {
		return nil, err
	}
	source := &CardDAVPublicationReviewSource{Inference: inference}
	publication, err := carddavrecord.GetPublication(ctx, tx, personID, "")
	if err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return nil, err
	}
	source.Publication = publication
	books, err := carddavrecord.ListAddressBooks(ctx, tx.Tx, s.Rebind, carddavrecord.AllAccounts)
	if err != nil {
		return nil, err
	}
	var capturedBookID int64
	if publication != nil && (publication.Desired || publication.PendingOperation != "") {
		capturedBookID = publication.AddressBookID
		if capturedBookID == 0 {
			return nil, ErrCardDAVAddressBookNotFound
		}
	}
	for _, book := range books {
		if (capturedBookID != 0 && book.ID == capturedBookID) ||
			(capturedBookID == 0 && book.IsWriteTarget && book.IsSubscribed) {
			source.Book = book
			break
		}
	}
	snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, personID, source.Book.ID, "")
	if err != nil {
		return nil, err
	}
	if source.Book.ID == 0 {
		if capturedBookID != 0 {
			return nil, ErrCardDAVAddressBookNotFound
		}
		return nil, carddavrecord.ErrNoWriteTarget
	}
	source.Person, source.Snapshot = snapshot.Profile.Person, snapshot
	account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, source.Book.ID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, carddavrecord.ErrNoWriteTarget
	}
	source.ConnectionGeneration = account.ConnectionGeneration
	resource, err := carddavrecord.FindResourceForPerson(ctx, tx, source.Book.ID, personID, "")
	if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return nil, err
	}
	source.Resource = resource
	if resource == nil && publication == nil && len(source.Person.ParticipantIDs) > 0 {
		source.InitialContacts, err = s.initialCardDAVContactsTx(ctx, tx, personID, snapshot.Profile.ContactPoints)
		if err != nil {
			return nil, err
		}
	}
	href := ""
	if resource != nil {
		href = resource.Href
		source.HasImportedNameHistory, err = carddavrecord.HasImportedNameHistory(ctx, tx, source.Book.ID, personID, href)
		if err != nil {
			return nil, err
		}
		source.Envelope, err = s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", source.Book.ID), href)
		if err != nil {
			return nil, err
		}
	} else if publication != nil {
		href = publication.Href
	}
	if href != "" {
		conflict, err := carddavrecord.ScanConflict(tx.QueryRowContext(ctx,
			`SELECT `+carddavrecord.ConflictColumns+` FROM carddav_conflicts
    WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`, source.Book.ID, href))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("load CardDAV review conflict: %w", err)
		}
		if err == nil {
			source.Conflict = conflict
		}
	}
	if (publication == nil || publication.PendingOperation == "") &&
		(!source.Book.IsSubscribed || (!source.Book.IsWriteTarget && source.Conflict == nil)) {
		return nil, carddavrecord.ErrNoWriteTarget
	}
	return source, nil
}

var (
	ErrCardDAVInferenceReviewRequired = errors.New("CardDAV inference export review is required")
	ErrCardDAVReviewStale             = errors.New("CardDAV publication review is stale")
)

// CardDAVReviewedPublicationPlan binds approval and preparation in one transaction.
type CardDAVReviewedPublicationPlan struct {
	Publication   CardDAVPublicationPlan
	Fence         CardDAVReviewArtifactFence
	ApprovalToken string
}

// CardDAVReviewToken uses a versioned struct encoding, including explicit null
// optional fences. It is separate from the persisted native vCard fingerprint.
//
// Servers choose the ETag and href bytes, and an ETag header need not be valid
// UTF-8. The encoding replaces invalid bytes, so such a fence still binds the
// approval to its other fields.
func CardDAVReviewToken(fence CardDAVReviewArtifactFence) (string, error) {
	body, err := json.Marshal(struct {
		Version int                        `json:"version"`
		Fence   CardDAVReviewArtifactFence `json:"fence"`
	}{Version: 1, Fence: fence}, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return "", fmt.Errorf("encode CardDAV review fence: %w", err)
	}
	return carddavrecord.BodySHA256(body), nil
}

func CardDAVCurrentReviewFence(source *CardDAVPublicationReviewSource, body []byte, href string) (CardDAVReviewArtifactFence, error) {
	var storedVersion vcard.Version
	if source.Envelope != nil {
		storedVersion = source.Envelope.RenderMetadata.StoredVersion
	}
	fence := CardDAVReviewArtifactFence{
		Kind: CardDAVReviewCurrent, PersonID: source.Person.ID, BodySHA256: carddavrecord.BodySHA256(body),
		PersonFingerprint: source.Snapshot.Fingerprint, InferenceRevision: source.Inference.InferenceRevision,
		ConnectionGeneration: source.ConnectionGeneration, AddressBookID: source.Book.ID,
		BookSyncRevision: source.Book.SyncRevision, PublicationVersion: source.Book.PublicationVersion(storedVersion),
		Href: href,
	}
	if len(source.InitialContacts) != 0 {
		// The prepare transaction checks the proposed body, so fence its
		// observed inputs independently of the curated profile fingerprint.
		contacts, err := json.Marshal(source.InitialContacts, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
		if err != nil {
			return CardDAVReviewArtifactFence{}, fmt.Errorf("encode CardDAV initial contacts: %w", err)
		}
		fence.InitialContactsHash = carddavrecord.BodySHA256(contacts)
	}
	if source.Resource != nil {
		revision, etag := source.Resource.MappingRevision, source.Resource.RemoteETag
		fence.MappingRevision, fence.RemoteETag = &revision, &etag
		fence.Href = source.Resource.Href
	}
	if source.Publication != nil {
		revision := source.Publication.MutationRevision
		fence.MutationRevision = &revision
	}
	return fence, nil
}

func (s *Store) PrepareReviewedCardDAVPublicationContext(ctx context.Context, plan CardDAVReviewedPublicationPlan) (*carddavrecord.Publication, error) {
	if !plan.Publication.Desired || plan.Publication.PersonID <= 0 || plan.Publication.AddressBookID <= 0 ||
		plan.Publication.Href == "" || len(plan.Publication.OutgoingBody) == 0 || plan.Publication.OutgoingSemanticHash == "" ||
		plan.Publication.LocalHash == "" || plan.ApprovalToken == "" {
		return nil, carddavrecord.ErrInvalidPlan
	}
	return s.prepareCardDAVPublicationContext(ctx, plan.Publication, &plan)
}

func (s *Store) approveCardDAVInferenceTx(ctx context.Context, tx *loggedTx, state carddavrecord.InferenceExportState, generation, bookID int64, version vcard.Version) error {
	// Keep the all-zero state sparse. The caller already holds the person lock,
	// which also serializes approval with the first inference-state insertion.
	if state.InferenceRevision == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE person_carddav_inference_state SET approved_revision = inference_revision,
  approved_connection_generation = ?, approved_address_book_id = ?, approved_vcard_version = NULLIF(?, '') WHERE person_id = ?`,
		generation, bookID, string(version), state.PersonID)
	return err
}

func (s *Store) clearPersonCardDAVInferenceApprovalTx(ctx context.Context, tx *loggedTx, personID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE person_carddav_inference_state SET approved_revision = 0,
  approved_connection_generation = NULL, approved_address_book_id = NULL, approved_vcard_version = NULL WHERE person_id = ?`, personID)
	return err
}

func (s *Store) loadCardDAVPublicationReviewRequiredTx(ctx context.Context, tx *loggedTx, source *CardDAVPublicationStateSource) error {
	state, err := s.getCardDAVInferenceExportStateTx(ctx, tx, source.PersonID)
	if err != nil {
		return err
	}
	bookID := source.AddressBookID
	if !source.HasPublication {
		bookID = source.ProspectiveBookID
	}
	account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, bookID)
	if err != nil {
		return err
	}
	generation := int64(0)
	if account != nil {
		generation = account.ConnectionGeneration
	}
	publicationVersion, err := s.effectiveCardDAVPublicationVersionTx(ctx, tx, source.PersonID, bookID)
	if err != nil {
		return err
	}
	source.InferenceReviewRequired = state.ReviewRequired(generation, bookID, publicationVersion)
	if source.PendingOperation == carddavrecord.MutationCreate {
		pending, err := carddavrecord.GetPublication(ctx, tx, source.PersonID, "")
		if err != nil {
			return err
		}
		source.InferenceReviewRequired = source.InferenceReviewRequired || !pending.HasExactBodyApproval()
	}
	if source.ConflictID != 0 && state.InferenceRevision > 0 {
		conflict, err := carddavrecord.GetConflict(ctx, tx, source.ConflictID, "")
		if err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT sync_revision FROM carddav_address_books WHERE id=?`, bookID).Scan(&revision); err != nil {
			return err
		}
		source.InferenceReviewRequired = source.InferenceReviewRequired || !conflict.HasExactLocalApproval(state, generation, revision)
	}
	return nil
}

func nullableCardDAVMetadata(metadata []byte) any {
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

// lockCardDAVPublicationOperationTx gives publication completion and recovery
// the same account/book/person/publication order as preparation.
func (s *Store) lockCardDAVPublicationOperationTx(ctx context.Context, tx *loggedTx, personID, bookID int64) (*carddavrecord.Publication, error) {
	if err := s.lockCardDAVPublicationTargetTx(ctx, tx, bookID); err != nil {
		return nil, err
	}
	if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
		return nil, err
	}

	if s.cardDAVReviewPersonLockHook != nil {
		s.cardDAVReviewPersonLockHook()
	}
	if err := s.lockPersonVCardProjectionTx(ctx, tx, personID, ""); err != nil {
		return nil, err
	}
	current, err := carddavrecord.GetPublication(ctx, tx, personID, s.dialect.SelectForUpdate())
	if err != nil {
		return nil, err
	}
	if current.AddressBookID != bookID {
		return nil, carddavrecord.ErrStalePlan
	}
	return current, nil
}

func validateCardDAVPublicationMetadata(body, metadata []byte, sourceRef, href, uid string) (vcard.ResourceEnvelope, error) {
	envelope, err := vcard.UnmarshalResourceMetadata(metadata)
	if err != nil {
		return vcard.ResourceEnvelope{}, carddavrecord.ErrInvalidPlan
	}
	envelope.SourceRef, envelope.SourceResourceUID, envelope.Href, envelope.CanonicalPersonUID = sourceRef, href, href, uid
	envelope.OriginalRawBytes, envelope.StoredBody = body, body
	prepared, err := prepareVCardEnvelope(envelope)
	if err != nil {
		return vcard.ResourceEnvelope{}, fmt.Errorf("%w: invalid publication ownership metadata", carddavrecord.ErrInvalidPlan)
	}
	return prepared, nil
}

func (s *Store) putCardDAVPublicationEnvelopeTx(ctx context.Context, tx *loggedTx, bookID, personID int64, href string, outgoingBody, metadata, canonicalBody []byte) error {
	uid, err := vcardCanonicalUIDTx(ctx, tx, personID)
	if err != nil {
		return err
	}
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	prepared, err := validateCardDAVPublicationMetadata(outgoingBody, metadata, sourceRef, href, uid)
	if err != nil {
		return err
	}
	canonical, err := vcard.ParseResourceEnvelope(canonicalBody)
	if err != nil {
		return err
	}
	canonical.SourceRef, canonical.SourceResourceUID, canonical.Href, canonical.CanonicalPersonUID = sourceRef, href, href, uid
	rebound, err := vcard.RebindResourceOwnership(prepared, canonical, true)
	if errors.Is(err, vcard.ErrResourceOwnershipMismatch) {
		return carddavrecord.ErrPublicationMismatch
	}
	if err != nil {
		return err
	}
	return s.putCardDAVPreparedEnvelopeTx(ctx, tx, bookID, personID, href, rebound)
}

func (s *Store) lockCardDAVPublicationTargetTx(ctx context.Context, tx *loggedTx, bookID int64) error {
	account, err := carddavrecord.GetAccountForBook(ctx, tx.Tx, s.Rebind, bookID)
	if err != nil {
		return err
	}
	if account == nil {
		return ErrCardDAVAddressBookNotFound
	}
	if lock := s.dialect.RowWriterLockSQL("carddav_accounts", "connection_generation"); lock != "" {
		if _, err := tx.ExecContext(ctx, lock, account.ID); err != nil {
			return err
		}
	}
	var locked int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM carddav_accounts WHERE id = ?`+s.dialect.SelectForUpdate(), account.ID).Scan(&locked); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM carddav_address_books WHERE id = ?`+s.dialect.SelectForUpdate(), bookID).Scan(&locked); err != nil {
		return err
	}
	return nil
}
