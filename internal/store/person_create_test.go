package store_test

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestStandalonePersonDuplicateRefusal(t *testing.T) {
	email, phone := store.ContactAddressEmail, store.ContactAddressPhone
	identifier := func(identifierType string) func(*storetest.Fixture, store.ContactAddressKind, string) int64 {
		return func(f *storetest.Fixture, _ store.ContactAddressKind, value string) int64 {
			_, err := f.Store.EnsureParticipantByIdentifier(identifierType, value, "Existing Example")
			require.NoError(f.T, err)
			return 0
		}
	}
	for _, tc := range []struct {
		name             string
		kind             store.ContactAddressKind
		value, duplicate string
		existing         func(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64
	}{
		{"curated email", email, "alex@example.com", "ALEX@example.com", curatedContact},
		{"curated phone", phone, "+12025550123", "+1 (202) 555-0123", curatedContact},
		{"observed email", email, "alex@example.com", "ALEX@example.com",
			func(f *storetest.Fixture, _ store.ContactAddressKind, value string) int64 {
				f.EnsureParticipant(value, "Existing Example", "example.com")
				return 0
			}},
		{"observed phone", phone, "+12025550123", "+1 (202) 555-0123",
			func(f *storetest.Fixture, _ store.ContactAddressKind, value string) int64 {
				_, err := f.Store.EnsurePhoneParticipantContext(f.T.Context(), value, "Existing Example")
				require.NoError(f.T, err)
				return 0
			}},
		{"sms phone identifier", phone, "+12025550124", "+1 (202) 555-0124", identifier("synctech_sms")},
		{"mms email identifier", email, "mms@example.com", "MMS@example.com", identifier("synctech_sms")},
		{"beeper phone alias", phone, "+12025550125", "+1 202 555 0125", identifier("beeper")},
		{"observation-only email", email, "observed@example.com", "Observed@Example.com", observedContact},
		{"observation-only phone", phone, "+12025550126", "+1 (202) 555-0126", observedContact},
		{"telegram curated phone", phone, "+1 (202) 555-0127", "+12025550127", telegramCuratedPhone},
		{"telegram observed phone", phone, "+1 (202) 555-0128", "+12025550128", telegramObservedPhone},
		{"matrix curated email", email, "Alex@Example.com", "alex@example.com", matrixCuratedContact},
		{"matrix observed email", email, "Alex@Example.com", "alex@example.com", matrixObservedContact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			existingID := tc.existing(f, tc.kind, tc.value)
			input := store.PersonCreateInput{Name: "Duplicate Example"}
			if tc.kind == store.ContactAddressEmail {
				input.Emails = []store.PersonCreateContact{{Value: tc.duplicate}}
			} else {
				input.Phones = []store.PersonCreateContact{{Value: tc.duplicate}}
			}
			person, err := f.Store.CreateStandalonePersonContext(t.Context(), input)
			assert.Nil(person)
			require.ErrorIs(err, store.ErrPersonContactExists)
			var conflict *store.PersonContactExistsError
			require.ErrorAs(err, &conflict)
			assert.Equal(existingID, conflict.PersonID)
			assert.Contains(err.Error(), "Existing Example")
		})
	}
}

func TestStandalonePersonDuplicateRefusalSanitizesImportedName(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	f.EnsureParticipant("alex@example.test", "Imported \x1b[31mExample\x1b[0m", "example.test")

	_, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.test"}},
	})
	var conflict *store.PersonContactExistsError
	require.ErrorAs(err, &conflict)
	assert.Contains(err.Error(), "(Imported Example)")
	assert.NotContains(err.Error(), "\x1b")
}

func TestStandalonePersonConcurrentDuplicate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		wg.Go(func() {
			<-start
			_, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.com"}}})
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	var created, duplicates int
	for err := range errs {
		if err == nil {
			created++
		} else {
			require.ErrorIs(err, store.ErrPersonContactExists)
			duplicates++
		}
	}
	assert.Equal(1, created)
	assert.Equal(1, duplicates)
	people, err := f.Store.ListPersonsContext(t.Context())
	require.NoError(err)
	assert.Len(people, 1)
}

func TestStandalonePersonRefusesContactInPromotedCluster(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	first := f.EnsureParticipant("first@example.com", "First Example", "example.com")
	second := f.EnsureParticipant("second@example.com", "Second Example", "example.com")
	_, err := f.Store.LinkParticipants(first, second)
	require.NoError(err)
	existing, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), second)
	require.NoError(err)
	_, err = f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{Name: "Duplicate", Emails: []store.PersonCreateContact{{Value: "first@example.com"}}})
	var conflict *store.PersonContactExistsError
	require.ErrorAs(err, &conflict)
	assert.Equal(existing.ID, conflict.PersonID)
}

func TestStandalonePersonReusesCompanyAndRefusesAmbiguousOrg(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	company, err := f.Store.CreateOrganizationContext(t.Context(),
		store.OrganizationInput{Name: "Example Company", Kind: store.OrganizationKindCompany})
	require.NoError(err)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(),
		store.PersonCreateInput{Name: "Alex Example", Org: " example  company ", Title: " Engineer "})
	require.NoError(err)
	employments, err := f.Store.ListEmploymentsContext(t.Context(),
		store.EmploymentFilter{PersonID: person.ID})
	require.NoError(err)
	require.Len(employments, 1)
	assert.Equal(company.ID, employments[0].OrganizationID)
	require.NotNil(employments[0].Title)
	assert.Equal("Engineer", *employments[0].Title)

	_, err = f.Store.CreateOrganizationContext(t.Context(),
		store.OrganizationInput{Name: "Example Company", Kind: store.OrganizationKindCompany})
	require.NoError(err)
	_, err = f.Store.CreateStandalonePersonContext(t.Context(),
		store.PersonCreateInput{Name: "Sam Example", Org: "Example Company"})
	require.ErrorIs(err, store.ErrPersonCreateInvalid)
	assert.Contains(err.Error(), "matches several organizations")
	people, err := f.Store.ListPersonsContext(t.Context())
	require.NoError(err)
	assert.Len(people, 1)
}

func TestValidatePersonCreateInput(t *testing.T) {
	email := func(value, kind string) []store.PersonCreateContact {
		return []store.PersonCreateContact{{Value: value, Type: kind}}
	}
	for _, tc := range []struct {
		name  string
		input store.PersonCreateInput
		want  string
	}{
		{"valid", store.PersonCreateInput{Name: "Alex", Emails: email("a@example.com", "work"),
			Org: "Example", Title: "Engineer"}, ""},
		{"vendor type", store.PersonCreateInput{Name: "Alex", Emails: email("a@example.com", "x-assistant")}, ""},
		{"blank name", store.PersonCreateInput{Name: " "}, "name is required"},
		{"name with carriage return", store.PersonCreateInput{Name: "Alex\rExample"}, "CR or NUL"},
		{"name with NUL", store.PersonCreateInput{Name: "Alex\x00Example"}, "CR or NUL"},
		{"long name", store.PersonCreateInput{Name: strings.Repeat("n", store.MaxPersonCreateNameLength+1)},
			"name exceeds"},
		{"name at limit counts runes", store.PersonCreateInput{
			Name: strings.Repeat("é", store.MaxPersonCreateNameLength)}, ""},
		{"long note", store.PersonCreateInput{Name: "Alex",
			Note: strings.Repeat("y", store.MaxPersonCreateNoteLength+1)}, "note exceeds"},
		{"long address", store.PersonCreateInput{Name: "Alex",
			Address: strings.Repeat("z", store.MaxPersonCreateAddressLength+1)}, "address exceeds"},
		{"long title", store.PersonCreateInput{Name: "Alex", Org: "Example",
			Title: strings.Repeat("t", store.MaxPersonCreateTitleLength+1)}, "title exceeds"},
		{"title without org", store.PersonCreateInput{Name: "Alex", Title: "Engineer"},
			"title requires org"},
		{"enrichment source", store.PersonCreateInput{Name: "Alex", Source: store.ProvenanceEnrichment}, ""},
		{"extraction source", store.PersonCreateInput{Name: "Alex", Source: store.ProvenanceExtraction},
			"source must be user or enrichment"},
		{"type with space", store.PersonCreateInput{Name: "Alex", Emails: email("a@example.com", "x y")},
			"must be 1-64 letters"},
		{"type with quote", store.PersonCreateInput{Name: "Alex", Emails: email("a@example.com", `w"`)},
			"must be 1-64 letters"},
		{"email with display name", store.PersonCreateInput{Name: "Alex",
			Emails: email("Alex <a@example.com>", "")}, "bare email address"},
		{"repeated email", store.PersonCreateInput{Name: "Alex", Emails: []store.PersonCreateContact{
			{Value: "a@example.com"}, {Value: "A@example.com"}}}, "repeated email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := store.ValidatePersonCreateInput(tc.input)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, store.ErrPersonCreateInvalid)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestStandalonePersonRejectsMalformedNamesBeforeMutation(t *testing.T) {
	for _, name := range []struct {
		label string
		value string
	}{
		{label: "carriage return", value: "Alex\rExample"},
		{label: "NUL", value: "Alex\x00Example"},
	} {
		for _, source := range []struct {
			label string
			value store.Provenance
		}{
			{label: "default provenance"},
			{label: "enrichment provenance", value: store.ProvenanceEnrichment},
		} {
			t.Run(name.label+"/"+source.label, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				f := storetest.New(t)

				person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
					Name: name.value, Source: source.value,
				})
				assert.Nil(person)
				require.ErrorIs(err, store.ErrPersonCreateInvalid)
				people, err := f.Store.ListPersonsContext(t.Context())
				require.NoError(err)
				assert.Empty(people, "invalid names must be rejected before a person is stored")
			})
		}
	}
}

// curatedContact saves value on an existing person and returns that person.
func curatedContact(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	existing, err := f.Store.CreateStandalonePersonContext(f.T.Context(),
		store.PersonCreateInput{Name: "Existing Example"})
	require.NoError(f.T, err)
	_, err = f.Store.AddPersonContactPointContext(f.T.Context(), existing.ID, store.PersonContactPointInput{
		AddressKind: kind, OriginalValue: value,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(f.T, err)
	return existing.ID
}

// telegramCuratedPhone saves value as a Telegram phone. Telegram's
// normalization keeps the formatting, so the stored value is not E.164.
func telegramCuratedPhone(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	existing, err := f.Store.CreateStandalonePersonContext(f.T.Context(),
		store.PersonCreateInput{Name: "Existing Example"})
	require.NoError(f.T, err)
	_, err = f.Store.AddPersonContactPointContext(f.T.Context(), existing.ID, store.PersonContactPointInput{
		AddressKind: kind, ServiceSlug: new("telegram"), OriginalValue: value,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(f.T, err)
	return existing.ID
}

// telegramObservedPhone records value as a Telegram phone observation, as a
// bridge import does for a contact's phone number.
func telegramObservedPhone(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	participantID := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	_, err := f.Store.RecordContactObservationContext(f.T.Context(), participantID,
		store.ParticipantContactObservationInput{
			AddressKind: kind, ServiceSlug: new("telegram"), OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
	require.NoError(f.T, err)
	return 0
}

// observedContact records value only as a contact observation on a
// participant whose primary address is something else, as Beeper does.
// matrixCuratedContact stores value as typed: Matrix keeps identifier case.
func matrixCuratedContact(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	existing, err := f.Store.CreateStandalonePersonContext(f.T.Context(),
		store.PersonCreateInput{Name: "Existing Example"})
	require.NoError(f.T, err)
	_, err = f.Store.AddPersonContactPointContext(f.T.Context(), existing.ID, store.PersonContactPointInput{
		AddressKind: kind, ServiceSlug: new("matrix"), ScopeKind: new("server"),
		ScopeValue: new("matrix.example.com"), OriginalValue: value,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(f.T, err)
	return existing.ID
}

func matrixObservedContact(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	participantID := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	_, err := f.Store.RecordContactObservationContext(f.T.Context(), participantID,
		store.ParticipantContactObservationInput{
			AddressKind: kind, ServiceSlug: new("matrix"), ScopeKind: new("server"),
			ScopeValue: new("matrix.example.com"), OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
	require.NoError(f.T, err)
	return 0
}

func observedContact(f *storetest.Fixture, kind store.ContactAddressKind, value string) int64 {
	participantID := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	_, err := f.Store.RecordContactObservationContext(f.T.Context(), participantID,
		store.ParticipantContactObservationInput{
			AddressKind: kind, OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
	require.NoError(f.T, err)
	return 0
}

func TestStandalonePersonEnrichmentSourceRequiresExportReview(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.com"}},
		Org: "Example Company", Title: "Engineer", Note: "Met at a conference",
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	notes, err := f.Store.ListPersonAttributeValuesContext(t.Context(), person.ID,
		store.PersonAttributeQuery{DefinitionSlug: store.AttributeSlugNotes})
	require.NoError(err)
	require.Len(notes, 1)
	assert.Equal(store.ProvenanceEnrichment, notes[0].Source)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, person.ID))

	contactOnly, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Riley Example", Phones: []store.PersonCreateContact{{Value: "+12025550199"}},
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, contactOnly.ID))

	user, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Sam Example", Org: "Example Company", Note: "Met at a meetup",
	})
	require.NoError(err)
	assert.Equal(int64(0), inferenceRevision(t, f.Store, user.ID))
}

func inferenceRevision(t *testing.T, st *store.Store, personID int64) int64 {
	t.Helper()
	var revision int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(MAX(inference_revision), 0)
		FROM person_carddav_inference_state WHERE person_id = ?`), personID).Scan(&revision)
	require.NoError(t, err)
	return revision
}

func TestEnrichmentCreatedContactsKeepReviewThroughMerge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	survivor, err := f.Store.CreateStandalonePersonContext(t.Context(),
		store.PersonCreateInput{Name: "Alex Example"})
	require.NoError(err)
	absorbed, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Agent Copy", Emails: []store.PersonCreateContact{{Value: "alex@example.com"}},
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	names, err := f.Store.ListPersonNamesContext(t.Context(), absorbed.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NoError(f.Store.SupersedePersonNameContext(t.Context(), absorbed.ID, names[0].Envelope.ID, nil))
	absorbed, err = f.Store.GetPersonContext(t.Context(), absorbed.ID)
	require.NoError(err)
	require.Equal(int64(0), inferenceRevision(t, f.Store, survivor.ID))
	_, err = f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-enrichment-contacts", Actor: "test",
	})
	require.NoError(err)
	points, err := f.Store.ListPersonContactPointsContext(t.Context(), survivor.ID, true)
	require.NoError(err)
	require.Len(points, 1)
	assert.Equal("alex@example.com", points[0].OriginalValue)
	assert.Equal(store.ProvenanceEnrichment, points[0].Envelope.Source)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, survivor.ID))
}

func TestEnrichmentCreatedNameKeepsReviewThroughMergeAndSplit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	survivor, err := f.Store.CreateStandalonePersonContext(t.Context(),
		store.PersonCreateInput{Name: "Alex Example"})
	require.NoError(err)
	absorbed, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Agent Copy", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	require.Equal(int64(1), inferenceRevision(t, f.Store, absorbed.ID))
	merged, err := f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-enrichment-name", Actor: "test",
	})
	require.NoError(err)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, survivor.ID))
	split, err := f.Store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: survivor.ID, MergeID: merged.Merge.ID,
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-enrichment-name", Actor: "test",
	})
	require.NoError(err)
	require.NotNil(split.NewPerson.DisplayName)
	assert.Equal("Alex Agent Copy", *split.NewPerson.DisplayName)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, split.NewPerson.ID))

	names, err := f.Store.ListPersonNamesContext(t.Context(), split.NewPerson.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), split.NewPerson.ID, names[0].Envelope.ID, nil,
	))
	retired, err := f.Store.GetPersonContext(t.Context(), split.NewPerson.ID)
	require.NoError(err)
	assert.Nil(retired.DisplayName, "the restored inferred name row must retain ownership of its mirror")
}

func TestRetiringInferredNameKeepsEqualCuratedDisplayName(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example",
	})
	require.NoError(err)
	inferredName, err := f.Store.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: new("Alex Example"),
		OriginalValue: "Alex Example",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)

	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), person.ID, inferredName.Envelope.ID, nil,
	))
	updated, err := f.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	require.NotNil(updated.DisplayName)
	assert.Equal("Alex Example", *updated.DisplayName,
		"matching text does not make the inferred row the owner of a curated display name")
}

func TestRetiringEnrichmentNameAfterMergeKeepsSurvivorDisplayName(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	survivor, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example",
	})
	require.NoError(err)
	absorbed, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	merged, err := f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-equal-display-name-ownership", Actor: "test",
	})
	require.NoError(err)
	names, err := f.Store.ListPersonNamesContext(t.Context(), survivor.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), survivor.ID, names[0].Envelope.ID, nil,
	))
	updated, err := f.Store.GetPersonContext(t.Context(), survivor.ID)
	require.NoError(err)
	require.NotNil(updated.DisplayName)
	assert.Equal("Alex Example", *updated.DisplayName,
		"an absorbed inferred row must not take ownership of the survivor's scalar name")
	assert.NotZero(merged.Merge.ID)
}

func TestRetiringInferredNameByProfilePatchInvalidatesDisplayNameConsumers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	counterpart, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Riley Example",
	})
	require.NoError(err)
	_, err = f.Store.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
		SourcePersonID: person.ID, TargetPersonID: counterpart.ID, TypeSlug: "friend",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)

	profile, err := f.Store.GetPersonProfileContext(t.Context(), person.ID)
	require.NoError(err)
	require.Len(profile.Names, 1)
	nameRevisionBefore, err := f.Store.PersonDisplayNameRevision()
	require.NoError(err)
	var counterpartProjectionBefore int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT vcard_projection_revision
		FROM persons WHERE id = ?`), counterpart.ID).Scan(&counterpartProjectionBefore))

	updated, err := f.Store.ApplyPersonProfilePatchContext(t.Context(), person.ID, profile.Person.Revision,
		store.PersonProfilePatch{Names: &store.PersonNamePatch{
			Supersede: []int64{profile.Names[0].Envelope.ID},
		}})
	require.NoError(err)
	assert.Nil(updated.Person.DisplayName)
	nameRevisionAfter, err := f.Store.PersonDisplayNameRevision()
	require.NoError(err)
	assert.Equal(nameRevisionBefore+1, nameRevisionAfter,
		"profile-patch retirement clearing a mirrored name advances the analytics revision")
	var counterpartProjectionAfter int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT vcard_projection_revision
		FROM persons WHERE id = ?`), counterpart.ID).Scan(&counterpartProjectionAfter))
	assert.Equal(counterpartProjectionBefore+1, counterpartProjectionAfter,
		"profile-patch retirement invalidates related-card snapshots")
}

func TestSplitRestoresInferredDisplayNameOwner(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	survivor, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example",
	})
	require.NoError(err)
	absorbed, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	merged, err := f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-equal-display-name-then-split", Actor: "test",
	})
	require.NoError(err)
	split, err := f.Store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: survivor.ID, MergeID: merged.Merge.ID,
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-equal-display-name-owner", Actor: "test",
	})
	require.NoError(err)
	require.NotNil(split.NewPerson.DisplayName)
	assert.Equal("Alex Example", *split.NewPerson.DisplayName)

	names, err := f.Store.ListPersonNamesContext(t.Context(), split.NewPerson.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), split.NewPerson.ID, names[0].Envelope.ID, nil,
	))
	retiredSplitPerson, err := f.Store.GetPersonContext(t.Context(), split.NewPerson.ID)
	require.NoError(err)
	assert.Nil(retiredSplitPerson.DisplayName,
		"the exact split restores ownership of the absorbed inferred name")
	currentSurvivor, err := f.Store.GetPersonContext(t.Context(), survivor.ID)
	require.NoError(err)
	require.NotNil(currentSurvivor.DisplayName)
	assert.Equal("Alex Example", *currentSurvivor.DisplayName,
		"retiring the split inferred name leaves the curated survivor name intact")
}

func TestRetiringInferredNameInvalidatesDisplayNameConsumers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	counterpart, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Riley Example",
	})
	require.NoError(err)
	_, err = f.Store.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
		SourcePersonID: person.ID, TargetPersonID: counterpart.ID, TypeSlug: "friend",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)

	nameRevisionBefore, err := f.Store.PersonDisplayNameRevision()
	require.NoError(err)
	var counterpartProjectionBefore int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT vcard_projection_revision
		FROM persons WHERE id = ?`), counterpart.ID).Scan(&counterpartProjectionBefore))
	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), person.ID, names[0].Envelope.ID, nil,
	))

	nameRevisionAfter, err := f.Store.PersonDisplayNameRevision()
	require.NoError(err)
	assert.Equal(nameRevisionBefore+1, nameRevisionAfter,
		"clearing a mirrored display name advances the analytics revision")
	var counterpartProjectionAfter int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT vcard_projection_revision
		FROM persons WHERE id = ?`), counterpart.ID).Scan(&counterpartProjectionAfter))
	assert.Equal(counterpartProjectionBefore+1, counterpartProjectionAfter,
		"clearing a mirrored display name invalidates related-card snapshots")
}

func TestDisplayNameEditsRetireEnrichmentCreatedName(t *testing.T) {
	firstName := "Alex First"
	secondName := "Alex Second"
	for _, tc := range []struct {
		name    string
		changes []*string
		want    *string
	}{
		{
			name:    "second rename sets the display name",
			changes: []*string{&firstName, &secondName},
			want:    &secondName,
		},
		{
			name:    "clearing removes the display name",
			changes: []*string{nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
				Name: "Alex Enrichment", Source: store.ProvenanceEnrichment,
			})
			require.NoError(err)
			for _, change := range tc.changes {
				person, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, change)
				require.NoError(err)
			}

			names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
			require.NoError(err)
			assert.Empty(names)
			assert.Equal(tc.want, person.DisplayName)
			history, err := f.Store.GetPersonProfileHistoryContext(t.Context(), person.ID)
			require.NoError(err)
			require.Len(history.Names, 1)
			assert.NotNil(history.Names[0].Envelope.SupersededAt)
		})
	}
}

func TestDisplayNameEditPreservesEqualSavedNames(t *testing.T) {
	for _, source := range []store.Provenance{store.ProvenanceUser, store.ProvenanceEnrichment} {
		for _, owner := range []store.Provenance{store.ProvenanceUser, store.ProvenanceEnrichment} {
			for _, clear := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/clear=%t", source, owner, clear), func(t *testing.T) {
					f := storetest.New(t)
					person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
						Name: "Alex Example", Source: owner,
					})
					require.NoError(t, err)
					saved, err := f.Store.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
						NameKind: store.PersonNameFormatted, Formatted: new("Alex Example"),
						Language: new("en"), OriginalValue: "Alex Example",
						Envelope: store.ValueEnvelopeInput{Source: source, VCard: store.VCardIdentity{Property: "FN", PropID: new("saved")}},
					})
					require.NoError(t, err)
					person, err = f.Store.GetPersonContext(t.Context(), person.ID)
					require.NoError(t, err)
					var label *string
					if !clear {
						label = new("Alex Renamed")
					}
					person, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, label)
					require.NoError(t, err)
					assert.Equal(t, label, person.DisplayName)
					names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
					require.NoError(t, err)
					require.Len(t, names, 1)
					assert.Equal(t, *saved, names[0])
				})
			}
		}
	}
}

func TestDisplayNameEditPreservesIndependentInferredAlternateNames(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Enrichment", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	alternate, err := f.Store.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: new("Alexandre Sample"),
		Language: new("fr"), OriginalValue: "Alexandre Sample",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)
	person, err = f.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)

	_, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Alex Renamed"))
	require.NoError(err)

	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	preserved := &names[0]
	assert.Equal(alternate.Envelope.ID, preserved.Envelope.ID)
	assert.Equal(store.ProvenanceEnrichment, preserved.Envelope.Source)
	assert.Equal("Alexandre Sample", preserved.OriginalValue)
	require.NotNil(preserved.Formatted)
	assert.Equal("Alexandre Sample", *preserved.Formatted)
	require.NotNil(preserved.Language)
	assert.Equal("fr", *preserved.Language)
}

func TestDisplayNameEditPreservesUnlinkedNamesOnBothPeople(t *testing.T) {
	f := storetest.New(t)
	var people [2]*store.Person
	var saved [2]*store.PersonName
	for i := range people {
		person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
			Name: "Alex Example", Source: store.ProvenanceUser,
		})
		require.NoError(t, err)
		people[i] = person
		saved[i], err = f.Store.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
			NameKind: store.PersonNameFormatted, Formatted: new("Alex Example"), OriginalValue: "Alex Example",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
		people[i], err = f.Store.GetPersonContext(t.Context(), person.ID)
		require.NoError(t, err)
	}

	renamed, err := f.Store.UpdatePersonDisplayNameContext(t.Context(), people[0].ID, people[0].Revision, new("Alex Renamed"))
	require.NoError(t, err)
	assert.Equal(t, new("Alex Renamed"), renamed.DisplayName)
	other, err := f.Store.GetPersonContext(t.Context(), people[1].ID)
	require.NoError(t, err)
	assert.Equal(t, people[1].DisplayName, other.DisplayName)
	for i, person := range people {
		names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
		require.NoError(t, err)
		require.Len(t, names, 1)
		assert.Equal(t, *saved[i], names[0])
	}
}

func TestInferredReplacementChangingOnlyARenderedParameterNeedsReview(t *testing.T) {
	enrichment := store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment}
	street := "1 Example Street"
	name := "Alex Example"
	for _, tc := range []struct {
		name  string
		patch func(profile *store.PersonProfile) store.PersonProfilePatch
	}{
		{"address GEO", func(profile *store.PersonProfile) store.PersonProfilePatch {
			return store.PersonProfilePatch{Addresses: &store.PersonAddressPatch{
				Supersede: []int64{profile.Addresses[0].Envelope.ID},
				Add: []store.PersonAddressInput{{
					AddressKind: store.PersonAddressPostal, StreetAddress: &street, OriginalValue: street,
					GeoURI: new("geo:40.7,-74.0"), Envelope: enrichment,
				}},
			}}
		}},
		{"contact URI", func(profile *store.PersonProfile) store.PersonProfilePatch {
			return store.PersonProfilePatch{ContactPoints: &store.PersonContactPointPatch{
				Supersede: []int64{profile.ContactPoints[0].Envelope.ID},
				Add: []store.PersonContactPointInput{{
					AddressKind: store.ContactAddressEmail, OriginalValue: "alex@example.com",
					URI: new("mailto:alex+agent@example.com"), Envelope: enrichment,
				}},
			}}
		}},
		{"name SORT-AS", func(profile *store.PersonProfile) store.PersonProfilePatch {
			return store.PersonProfilePatch{Names: &store.PersonNamePatch{
				Supersede: []int64{profile.Names[0].Envelope.ID},
				Add: []store.PersonNameInput{{
					NameKind: store.PersonNameFormatted, Formatted: &name, OriginalValue: name,
					SortAs: new("Example,Alex"), Envelope: enrichment,
				}},
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
				Name: name, Emails: []store.PersonCreateContact{{Value: "alex@example.com"}},
				Address: street, Source: store.ProvenanceEnrichment,
			})
			require.NoError(err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE person_carddav_inference_state
				SET approved_revision = inference_revision WHERE person_id = ?`), person.ID)
			require.NoError(err)
			approved := inferenceRevision(t, f.Store, person.ID)
			profile, err := f.Store.GetPersonProfileContext(t.Context(), person.ID)
			require.NoError(err)
			_, err = f.Store.ApplyPersonProfilePatchContext(t.Context(), person.ID, profile.Person.Revision, tc.patch(profile))
			require.NoError(err)
			assert.Greater(inferenceRevision(t, f.Store, person.ID), approved)
		})
	}
}

// Saving the display name an enrichment-created person already has leaves its
// inferred name row in place, so that row must keep owning the display name.
func TestSavingUnchangedDisplayNameKeepsInferredNameOwnership(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	_, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Alex Example"))
	require.NoError(err)

	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.Equal(store.ProvenanceEnrichment, names[0].Envelope.Source)
	require.NoError(f.Store.SupersedePersonNameContext(
		t.Context(), person.ID, names[0].Envelope.ID, nil,
	))
	retired, err := f.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	assert.Nil(retired.DisplayName, "retiring the inferred name row clears the name it still owns")
}

const (
	seedLogin = "octo-cat"
	seedRef   = "https://github.com/Octo-Cat"
)

func seedProfile() store.PersonProfileSeed {
	return store.PersonProfileSeed{
		Company: "Example Org", Blog: "https://cat.example.test", Email: "octo@example.test", SourceRef: seedRef,
	}
}

// archiveSnapshot captures every row set a seed must leave alone when it
// returns an existing person.
func archiveSnapshot(t *testing.T, st *store.Store) string {
	t.Helper()
	var parts []string
	for _, query := range []string{
		`SELECT id, COALESCE(display_name, ''), revision FROM persons ORDER BY id`,
		`SELECT id, COALESCE(display_name, '') FROM participants ORDER BY id`,
		`SELECT participant_id, identifier_type, identifier_value FROM participant_identifiers ORDER BY participant_id, identifier_type`,
		`SELECT person_id, participant_id FROM person_participants ORDER BY person_id, participant_id`,
		`SELECT id, person_id, COALESCE(formatted, ''), source, updated_at FROM person_names ORDER BY id`,
		`SELECT id, person_id, original_value, source FROM person_contact_points ORDER BY id`,
		`SELECT id, person_id, organization_id, source FROM employments ORDER BY id`,
		`SELECT person_id, inference_revision FROM person_carddav_inference_state ORDER BY person_id`,
		`SELECT key, value FROM archive_metadata ORDER BY key`,
	} {
		func() {
			rows, err := st.DB().QueryContext(t.Context(), query)
			require.NoError(t, err, query)
			defer func() { _ = rows.Close() }()
			columns, err := rows.Columns()
			require.NoError(t, err)
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				require.NoError(t, rows.Scan(pointers...))
				parts = append(parts, fmt.Sprint(values...))
			}
			require.NoError(t, rows.Err())
		}()
	}
	return strings.Join(parts, "\n")
}

func TestSeedPersonFromNewParticipant(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "", seedProfile())
	require.NoError(err)
	require.NotNil(person.Ensure)
	assert.Equal(store.PersonEnsureCreated, person.Ensure.Status)
	assert.Empty(person.Ensure.UnappliedContacts)
	require.NotNil(person.DisplayName)
	assert.Equal(seedLogin, *person.DisplayName)
	require.Len(person.ParticipantIDs, 1)
	participantID, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
	require.NoError(err)
	assert.Equal([]int64{participantID}, person.ParticipantIDs)

	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(err)
	assert.Empty(names, "a login fallback is not a name GitHub supplied")
	points, err := f.Store.ListPersonContactPointsContext(t.Context(), person.ID, true)
	require.NoError(err)
	require.Len(points, 3)
	kinds := map[store.ContactAddressKind][]string{}
	for _, point := range points {
		assert.Equal(store.ProvenanceEnrichment, point.Envelope.Source)
		require.NotNil(point.Envelope.SourceRef)
		assert.Equal(seedRef, *point.Envelope.SourceRef)
		kinds[point.AddressKind] = append(kinds[point.AddressKind], point.OriginalValue)
	}
	assert.Equal([]string{"octo@example.test"}, kinds[store.ContactAddressEmail])
	assert.ElementsMatch([]string{seedRef, "https://cat.example.test"}, kinds[store.ContactAddressURL])
	employments, err := f.Store.ListEmploymentsContext(t.Context(), store.EmploymentFilter{PersonID: person.ID})
	require.NoError(err)
	require.Len(employments, 1)
	assert.Equal(store.ProvenanceEnrichment, employments[0].Source)
	require.NotNil(employments[0].SourceRef)
	assert.Equal(seedRef, *employments[0].SourceRef)
	assert.True(employments[0].IsPrimary, "the new person's company is its primary employment")
	assert.True(employments[0].IsCurrent)
	assert.Equal(int64(1), inferenceRevision(t, f.Store, person.ID))
}

func TestSeedPersonProfileURLFeedsEnrichment(t *testing.T) {
	for _, blog := range []string{"", seedRef} {
		t.Run("blog="+blog, func(t *testing.T) {
			f := storetest.New(t)
			person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "", store.PersonProfileSeed{SourceRef: seedRef, Blog: blog})
			require.NoError(t, err)
			points, err := f.Store.ListPersonContactPointsContext(t.Context(), person.ID, true)
			require.NoError(t, err)
			require.Len(t, points, 1)
			assert.Equal(t, store.ContactAddressURL, points[0].AddressKind)
			assert.Equal(t, seedRef, points[0].OriginalValue)
			input, err := f.Store.LoadRequestInput(t.Context(), personenrichment.WorkLease{PersonID: person.ID})
			require.NoError(t, err)
			require.Len(t, input.PublicProfileURLs, 1)
			assert.Equal(t, points[0].NormalizedValue, input.PublicProfileURLs[0].Value)
		})
	}
}

func TestSeedPersonUsesProfileNameForNewParticipant(t *testing.T) {
	f := storetest.New(t)
	person, err := f.Store.CreatePersonFromParticipantSeedContext(
		t.Context(), "github", seedLogin, "Octo Cat", store.PersonProfileSeed{SourceRef: seedRef})
	require.NoError(t, err)
	require.NotNil(t, person.DisplayName)
	assert.Equal(t, "Octo Cat", *person.DisplayName)
	var name string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(),
		`SELECT display_name FROM participants WHERE id = `+strconv.FormatInt(person.ParticipantIDs[0], 10)).Scan(&name))
	assert.Equal(t, "Octo Cat", name)
	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(t, err)
	require.Len(t, names, 1, "a name GitHub supplied is stored as evidence")
	require.NotNil(t, names[0].Formatted)
	assert.Equal(t, "Octo Cat", *names[0].Formatted)
	assert.Equal(t, store.ProvenanceEnrichment, names[0].Envelope.Source)
	require.NotNil(t, names[0].Envelope.SourceRef)
	assert.Equal(t, seedRef, *names[0].Envelope.SourceRef)
}

func TestSeedPersonReturnsExistingPersonWithoutWriting(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, f *storetest.Fixture) (id int64, displayName string){
		"earlier seed": func(t *testing.T, f *storetest.Fixture) (int64, string) {
			t.Helper()
			first, err := f.Store.CreatePersonFromParticipantSeedContext(
				t.Context(), "github", seedLogin, "Octo Cat", seedProfile())
			require.NoError(t, err)
			return first.ID, "Octo Cat"
		},
		"curated person": func(t *testing.T, f *storetest.Fixture) (int64, string) {
			t.Helper()
			participantID, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
			require.NoError(t, err)
			curated, _, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(
				t.Context(), participantID, new("Curated Name"))
			require.NoError(t, err)
			org, err := f.Store.CreateOrganizationContext(t.Context(),
				store.OrganizationInput{Name: "Curated Org", Kind: store.OrganizationKindCompany})
			require.NoError(t, err)
			_, err = f.Store.AddEmploymentContext(t.Context(), store.EmploymentInput{
				PersonID: curated.ID, OrganizationID: org.ID, Source: store.ProvenanceUser,
			})
			require.NoError(t, err)
			return curated.ID, "Curated Name"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			id, displayName := setup(t, f)
			before := archiveSnapshot(t, f.Store)
			person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "Other Name",
				store.PersonProfileSeed{Company: "Other Org", Email: "other@example.test", SourceRef: seedRef})
			require.NoError(t, err)
			assert.Equal(t, id, person.ID)
			assert.Equal(t, store.PersonEnsureMatchedExisting, person.Ensure.Status)
			require.NotNil(t, person.DisplayName)
			assert.Equal(t, displayName, *person.DisplayName)
			assert.Equal(t, before, archiveSnapshot(t, f.Store))
		})
	}
}

// TestSeedPersonEmailOwnership covers each holder of the profile's email. A
// holder outside the seed's own cluster leaves the email out and reports it;
// the cluster's own participants keep it. Each case fails a different check:
// ignoring people, ignoring participants, or ignoring which cluster is own.
func TestSeedPersonEmailOwnership(t *testing.T) {
	const email = "octo@example.test"
	leftOut := []store.PersonUnappliedContact{{Kind: store.ContactAddressEmail, Value: email}}
	for name, tc := range map[string]struct {
		setup func(t *testing.T, f *storetest.Fixture) (own []int64, verify func(t *testing.T, f *storetest.Fixture))
		want  []store.PersonUnappliedContact
	}{
		"curated person holds it": {want: leftOut, setup: func(t *testing.T, f *storetest.Fixture) ([]int64, func(*testing.T, *storetest.Fixture)) {
			t.Helper()
			holder := curatedContact(f, store.ContactAddressEmail, "OCTO@example.test")
			holderUID := personUID(t, f.Store, holder)
			deliveryBefore, err := f.Store.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{PersonUID: holderUID})
			require.NoError(t, err)
			return nil, func(t *testing.T, f *storetest.Fixture) {
				t.Helper()
				deliveryAfter, err := f.Store.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{PersonUID: holderUID})
				require.NoError(t, err)
				assert.Equal(t, deliveryBefore, deliveryAfter)
				var links, bindings int
				require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_links`).Scan(&links))
				require.NoError(t, f.Store.DB().QueryRowContext(t.Context(),
					`SELECT COUNT(*) FROM person_participants WHERE person_id = `+strconv.FormatInt(holder, 10)).Scan(&bindings))
				assert.Zero(t, links)
				assert.Zero(t, bindings)
			}
		}},
		"unlinked participant holds it": {want: leftOut, setup: func(t *testing.T, f *storetest.Fixture) ([]int64, func(*testing.T, *storetest.Fixture)) {
			t.Helper()
			f.EnsureParticipant(email, "Octo", "example.test")
			return nil, nil
		}},
		"another person's participant holds it": {want: leftOut, setup: func(t *testing.T, f *storetest.Fixture) ([]int64, func(*testing.T, *storetest.Fixture)) {
			t.Helper()
			_, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), f.EnsureParticipant(email, "Octo", "example.test"))
			require.NoError(t, err)
			return nil, nil
		}},
		"own linked participant holds it": {setup: func(t *testing.T, f *storetest.Fixture) ([]int64, func(*testing.T, *storetest.Fixture)) {
			t.Helper()
			own := f.EnsureParticipant(email, "Octo", "example.test")
			github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
			require.NoError(t, err)
			_, err = f.Store.LinkParticipants(own, github)
			require.NoError(t, err)
			return []int64{own}, nil
		}},
		"own cluster and another holder": {want: leftOut, setup: func(t *testing.T, f *storetest.Fixture) ([]int64, func(*testing.T, *storetest.Fixture)) {
			t.Helper()
			_, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "matrix", "Octo@example.test", "Other")
			require.NoError(t, err)
			own := f.EnsureParticipant(email, "Octo", "example.test")
			github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
			require.NoError(t, err)
			_, err = f.Store.LinkParticipants(own, github)
			require.NoError(t, err)
			return []int64{own}, nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			own, verify := tc.setup(t, f)
			person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "Octo Cat", seedProfile())
			require.NoError(t, err)
			if tc.want == nil {
				assert.Empty(t, person.Ensure.UnappliedContacts)
			} else {
				assert.Equal(t, tc.want, person.Ensure.UnappliedContacts)
			}
			kinds := []store.ContactAddressKind{}
			points, err := f.Store.ListPersonContactPointsContext(t.Context(), person.ID, true)
			require.NoError(t, err)
			for _, point := range points {
				kinds = append(kinds, point.AddressKind)
			}
			if tc.want == nil {
				assert.ElementsMatch(t, []store.ContactAddressKind{store.ContactAddressEmail, store.ContactAddressURL, store.ContactAddressURL}, kinds)
			} else {
				assert.Equal(t, []store.ContactAddressKind{store.ContactAddressURL, store.ContactAddressURL}, kinds)
			}
			github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
			require.NoError(t, err)
			assert.ElementsMatch(t, append([]int64{github}, own...), person.ParticipantIDs,
				"a left-out holder is never linked or bound")
			if verify != nil {
				verify(t, f)
			}
		})
	}
}

func TestSeedPersonSkipsAmbiguousCompanyKeepsMatchedAndInferred(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	for range 2 {
		_, err := f.Store.CreateOrganizationContext(t.Context(),
			store.OrganizationInput{Name: "Twin Org", Kind: store.OrganizationKindCompany})
		require.NoError(err)
	}
	solo, err := f.Store.CreateOrganizationContext(t.Context(),
		store.OrganizationInput{Name: "Solo Org", Kind: store.OrganizationKindCompany})
	require.NoError(err)
	for login, want := range map[string]int{"octo-twin": 0, "octo-solo": 1, "octo-new": 1} {
		company := map[string]string{"octo-twin": "Twin Org", "octo-solo": "Solo Org", "octo-new": "Fresh Org"}[login]
		person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", login, "Octo Cat",
			store.PersonProfileSeed{Company: company, SourceRef: seedRef})
		require.NoError(err, login)
		employments, err := f.Store.ListEmploymentsContext(t.Context(), store.EmploymentFilter{PersonID: person.ID})
		require.NoError(err)
		require.Len(employments, want, login)
		for _, employment := range employments {
			assert.Equal(t, store.ProvenanceEnrichment, employment.Source)
			assert.True(t, employment.IsPrimary, login)
			assert.True(t, employment.IsCurrent, login)
			require.NotNil(employment.SourceRef, login)
			assert.Equal(t, seedRef, *employment.SourceRef)
			org, err := f.Store.GetOrganizationContext(t.Context(), employment.OrganizationID)
			require.NoError(err)
			assert.Equal(t, company, org.Name, login)
			if login == "octo-solo" {
				assert.Equal(t, solo.ID, org.ID, "an existing organization is reused")
			} else {
				assert.Greater(t, org.ID, solo.ID, "an unmatched company creates a new organization")
			}
		}
	}
}

func personUID(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	person, err := st.GetPersonContext(t.Context(), id)
	require.NoError(t, err)
	return person.VCardUID
}

func TestSeedPersonDropsInvalidFields(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	dropped, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", "octo-dog", "Bad\rName",
		store.PersonProfileSeed{
			Company: strings.Repeat("o", 300), Email: "Octo Dog <dog@example.test>", Blog: "bad url", SourceRef: seedRef,
		})
	require.NoError(err)
	assert.Equal("octo-dog", *dropped.DisplayName)
	droppedNames, err := f.Store.ListPersonNamesContext(t.Context(), dropped.ID, true)
	require.NoError(err)
	assert.Empty(droppedNames)
	points, err := f.Store.ListPersonContactPointsContext(t.Context(), dropped.ID, true)
	require.NoError(err)
	assert.Len(points, 2, "both the profile URL and the accepted blog are kept")
	employments, err := f.Store.ListEmploymentsContext(t.Context(), store.EmploymentFilter{PersonID: dropped.ID})
	require.NoError(err)
	assert.Empty(employments)
}

func TestSeedPersonPromotesUnboundClusterWithExplicitName(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	lower := f.EnsureParticipant("lower@example.com", "Lower Name", "example.com")
	github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "Existing GitHub Name")
	require.NoError(err)
	_, err = f.Store.LinkParticipants(lower, github)
	require.NoError(err)
	person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "Octo Cat", seedProfile())
	require.NoError(err)
	assert.Equal(store.PersonEnsureCreated, person.Ensure.Status)
	assert.Equal("Octo Cat", *person.DisplayName)
	assert.ElementsMatch([]int64{lower, github}, person.ParticipantIDs)
	var name string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT display_name FROM participants WHERE id = `+strconv.FormatInt(github, 10)).Scan(&name))
	assert.Equal("Existing GitHub Name", name)
}

func TestSeedPersonRefusesClusterSplitAcrossPeople(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	other := f.EnsureParticipant("other@example.com", "Other", "example.com")
	github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
	require.NoError(err)
	for _, id := range []int64{other, github} {
		_, _, err = f.Store.CreatePersonFromParticipantContext(t.Context(), id)
		require.NoError(err)
	}
	// LinkParticipants refuses to join clusters owned by different people, so
	// the split state is written directly. It is reachable only from data that
	// predates that guard or that arrives through a source merge or subset
	// import, which insert links without LinkParticipants.
	_, err = f.Store.DB().ExecContext(t.Context(),
		f.Store.Rebind(`INSERT INTO participant_links (participant_a, participant_b) VALUES (?, ?)`),
		min(other, github), max(other, github))
	require.NoError(err)
	before := archiveSnapshot(t, f.Store)
	_, err = f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "Octo Cat", seedProfile())
	require.ErrorIs(err, store.ErrPersonBindingConflict)
	assert.Equal(t, before, archiveSnapshot(t, f.Store))
}

func TestSeedPersonFailureRollsBackPersonAndParticipant(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	query := `CREATE TRIGGER seed_fail BEFORE INSERT ON person_contact_points
		BEGIN SELECT RAISE(ABORT, 'seed failure'); END`
	if f.Store.IsPostgreSQL() {
		_, err := f.Store.DB().ExecContext(t.Context(), `CREATE FUNCTION seed_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'seed failure'; END $$`)
		require.NoError(err)
		query = `CREATE TRIGGER seed_fail BEFORE INSERT ON person_contact_points FOR EACH ROW EXECUTE FUNCTION seed_fail()`
	}
	_, err := f.Store.DB().ExecContext(t.Context(), query)
	require.NoError(err)
	_, err = f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "Octo Cat", seedProfile())
	require.ErrorContains(err, "seed failure")
	var persons, participants int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM persons`).Scan(&persons))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM participant_identifiers WHERE identifier_type = 'github'`).Scan(&participants))
	assert.Zero(t, persons)
	assert.Zero(t, participants)
}

func TestSeedPersonNameFallsBackToObservedClusterName(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	own := f.EnsureParticipant("alias@example.test", "Observed Alias", "example.test")
	github, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "github", seedLogin, "")
	require.NoError(err)
	_, err = f.Store.LinkParticipants(own, github)
	require.NoError(err)
	person, err := f.Store.CreatePersonFromParticipantSeedContext(t.Context(), "github", seedLogin, "", store.PersonProfileSeed{SourceRef: seedRef})
	require.NoError(err)
	require.NotNil(t, person.DisplayName)
	assert.Equal(t, "Observed Alias", *person.DisplayName)
	names, err := f.Store.ListPersonNamesContext(t.Context(), person.ID, true)
	require.NoError(err)
	assert.Empty(t, names, "an observed name is not GitHub evidence")
}
