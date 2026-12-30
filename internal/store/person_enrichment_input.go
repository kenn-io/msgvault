package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

func (s *Store) personEnrichmentTime() time.Time {
	if s.personEnrichmentClock != nil {
		return s.personEnrichmentClock().UTC()
	}
	return time.Now().UTC()
}

// SetPersonEnrichmentClockForTest installs a deterministic clock on one Store.
// Tests that drive a worker with a fixed clock install the same clock here so
// the worker and the store agree on the time, including UTC day boundaries.
func SetPersonEnrichmentClockForTest(s *Store, clock func() time.Time) {
	s.personEnrichmentClock = clock
}

// LoadRequestInput lets a restarted worker reconstruct
// requests from current durable person state rather than a cached raw payload.
func (s *Store) LoadRequestInput(
	ctx context.Context, lease personenrichment.WorkLease,
) (personenrichment.RequestInput, error) {
	person, err := s.GetPersonContext(ctx, lease.PersonID)
	if err != nil {
		return personenrichment.RequestInput{}, err
	}
	catalog, err := s.BuildPersonFactCatalogContext(ctx, true)
	if err != nil {
		return personenrichment.RequestInput{}, err
	}
	input := personenrichment.RequestInput{
		PersonID: person.ID, PersonRevision: person.Revision, Catalog: catalog, Trigger: lease.Trigger,
	}
	input.PersonUIDs, err = s.personUIDs(ctx, person)
	if err != nil {
		return input, err
	}
	if person.DisplayName != nil {
		if value := strings.TrimSpace(*person.DisplayName); value != "" {
			input.Names = append(input.Names, personenrichment.IdentityCandidate{
				StableID: person.ID, Value: value, Primary: true, ActiveFrom: person.UpdatedAt.UTC(),
			})
		}
	}
	names, err := s.ListPersonNamesContext(ctx, person.ID, true)
	if err != nil {
		return input, err
	}
	for _, name := range names {
		if value := strings.TrimSpace(name.OriginalValue); value != "" {
			input.Names = append(input.Names, personenrichment.IdentityCandidate{
				StableID: name.Envelope.ID, Value: value,
				Primary:    name.Envelope.Pref != nil && *name.Envelope.Pref == 1,
				ActiveFrom: valueEnvelopeActiveFrom(name.Envelope),
			})
		}
	}
	participantRows, err := s.db.QueryContext(ctx, `
		SELECT p.id, CASE WHEN `+FullParticipantNameWhere("p.id", "p.display_name")+` THEN p.display_name END,
 CASE WHEN `+FullParticipantValueWhere("p.id", "'email'", "p.email_address")+` THEN p.email_address END,
 CASE WHEN `+FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+` THEN p.phone_number END, p.created_at
		FROM person_participants pp
		JOIN participants p ON p.id = pp.participant_id
		WHERE pp.person_id = ? ORDER BY p.id`, person.ID)
	if err != nil {
		return input, fmt.Errorf("load person enrichment participant identities: %w", err)
	}
	for participantRows.Next() {
		var id int64
		var displayName, email, phone sql.NullString
		var created nullableTimestamp
		if err := participantRows.Scan(&id, &displayName, &email, &phone, &created); err != nil {
			_ = participantRows.Close()
			return input, fmt.Errorf("scan person enrichment participant identity: %w", err)
		}
		activeFrom := time.Time{}
		if created.Valid {
			activeFrom = created.Time
		}
		if displayName.Valid && strings.TrimSpace(displayName.String) != "" {
			input.Names = append(input.Names, personenrichment.IdentityCandidate{
				StableID: id, Value: displayName.String, ActiveFrom: activeFrom,
			})
		}
		if email.Valid && strings.TrimSpace(email.String) != "" {
			input.Emails = append(input.Emails, personenrichment.IdentityCandidate{
				StableID: id, Value: email.String, ActiveFrom: activeFrom,
			})
		}
		if phone.Valid && strings.TrimSpace(phone.String) != "" {
			input.Phones = append(input.Phones, personenrichment.IdentityCandidate{
				StableID: id, Value: phone.String, ActiveFrom: activeFrom,
			})
		}
	}
	if err := participantRows.Close(); err != nil {
		return input, fmt.Errorf("close person enrichment participant identities: %w", err)
	}
	if err := participantRows.Err(); err != nil {
		return input, fmt.Errorf("iterate person enrichment participant identities: %w", err)
	}
	points, err := s.ListPersonContactPointsContext(ctx, person.ID, true)
	if err != nil {
		return input, err
	}
	for _, point := range points {
		candidate := personenrichment.IdentityCandidate{
			StableID: point.Envelope.ID, Value: point.NormalizedValue,
			Primary:    point.Envelope.Pref != nil && *point.Envelope.Pref == 1,
			ActiveFrom: valueEnvelopeActiveFrom(point.Envelope),
		}
		switch point.AddressKind {
		case ContactAddressEmail:
			input.Emails = append(input.Emails, candidate)
		case ContactAddressPhone:
			input.Phones = append(input.Phones, candidate)
		case ContactAddressURL:
			input.PublicProfileURLs = append(input.PublicProfileURLs, candidate)
		case ContactAddressDisplayName, ContactAddressUsername, ContactAddressIMPP, ContactAddressSocial,
			ContactAddressCalendar, ContactAddressContactURI, ContactAddressOrgDirectory,
			ContactAddressLanguage, ContactAddressProviderIdentity:
			// These classes are not one of the approved enrichment identity primitives.
		}
	}
	employments, err := s.ListEmploymentsContext(ctx, EmploymentFilter{
		PersonID: person.ID, CurrentOnly: true, Limit: MaxEmploymentPageSize,
	})
	if err != nil {
		return input, err
	}
	for _, employment := range employments {
		organization, err := s.GetOrganizationContext(ctx, employment.OrganizationID)
		if err != nil {
			return input, err
		}
		if organization.RetiredAt != nil || strings.TrimSpace(organization.Name) == "" {
			continue
		}
		input.CurrentCompanies = append(input.CurrentCompanies, personenrichment.IdentityCandidate{
			StableID: employment.ID, Value: organization.Name, Primary: employment.IsPrimary,
			ActiveFrom: employment.CreatedAt.UTC(),
		})
	}
	return input, nil
}

// personUIDs returns the permanent ID of a person and every ID they had before.
// A merge retires an ID, and a split gives the person a new one, so an opt-out
// recorded under an earlier ID still applies.
func (s *Store) personUIDs(ctx context.Context, person *Person) ([]string, error) {
	uids := []string{person.VCardUID}
	rows, err := s.db.QueryContext(ctx, `SELECT retired_uid FROM person_uid_aliases
		WHERE surviving_person_id = ? ORDER BY retired_uid`, person.ID)
	if err != nil {
		return nil, fmt.Errorf("load retired person IDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("scan retired person ID: %w", err)
		}
		uids = append(uids, uid)
	}
	return uids, rows.Err()
}

func valueEnvelopeActiveFrom(envelope ValueEnvelope) time.Time {
	if envelope.ActiveFrom != nil {
		return envelope.ActiveFrom.UTC()
	}
	return envelope.CreatedAt.UTC()
}

// EnrichmentRuntime shares the archive clock, person errors and integration-test hooks.
func (s *Store) EnrichmentRuntime() ledger.Runtime {
	return ledger.Runtime{Now: s.personEnrichmentTime, Hooks: &s.enrichmentHooks,
		ErrPersonNotFound: ErrPersonNotFound, ErrPersonRevisionConflict: ErrPersonRevisionConflict}
}
