package carddav

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestCreateStandalonePersonAndPublish(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.com", Type: "work"}},
		Phones: []store.PersonCreateContact{{Value: "+12025550123", Type: "cell"}},
		Org:    "Example Company", Title: "Engineer", Address: "123 Example Street", Note: "Met at a conference",
	})
	require.NoError(err)
	require.Empty(person.ParticipantIDs)
	require.NoError(service.PublishPerson(t.Context(), person.ID))
	fixture.mu.Lock()
	body := string(fixture.body)
	puts := fixture.puts
	fixture.mu.Unlock()
	assert.Equal(1, puts)
	assert.Equal(1, strings.Count(body, "FN:Alex Example\r\n"))
	assert.Contains(body, "UID:"+person.VCardUID)
	assert.Contains(body, "EMAIL;TYPE=work:alex@example.com")
	assert.Contains(body, "TEL;TYPE=cell:+12025550123")
	assert.Contains(body, "ORG:Example Company")
	assert.Contains(body, "TITLE:Engineer")
	assert.Contains(body, "123 Example Street")
	assert.Contains(body, "NOTE:Met at a conference")

	current, err := st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, current.Revision, new("Alex Renamed"))
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), person.ID))
	fixture.mu.Lock()
	body = string(fixture.body)
	puts = fixture.puts
	fixture.mu.Unlock()
	assert.Equal(2, puts)
	assert.Equal(1, strings.Count(body, "\r\nFN"), body)
	assert.Contains(body, "FN:Alex Renamed\r\n")
	assert.NotContains(body, "Alex Example")
}

func TestDisplayNameEditRejectsCarriageReturnWithoutChangingCard(t *testing.T) {
	t.Parallel()
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Source: store.ProvenanceEnrichment,
	})
	require.NoError(t, err)
	preview, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(t, err)
	require.True(t, preview.ReviewRequired)
	require.NoError(t, service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))

	person, err = st.GetPersonContext(t.Context(), person.ID)
	require.NoError(t, err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Alex\rRenamed"))
	require.ErrorIs(t, err, store.ErrInvalidPersonNameText)

	preview, err = service.PreviewPublication(t.Context(), person.ID)
	require.NoError(t, err)
	assert.False(t, preview.ReviewRequired)
	assert.Contains(t, preview.VCard, "FN:Alex Example\r\n")
	require.NoError(t, service.PublishPerson(t.Context(), person.ID))
	fixture.mu.Lock()
	assert.Equal(t, 1, fixture.puts)
	assert.Contains(t, string(fixture.body), "FN:Alex Example\r\n")
	fixture.mu.Unlock()
}

func TestEnrichmentCreatedPersonPublishesOnlyAfterApproval(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.com"}},
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	require.ErrorIs(service.PublishPerson(t.Context(), person.ID), store.ErrCardDAVInferenceReviewRequired)
	fixture.mu.Lock()
	assert.Zero(fixture.puts)
	fixture.mu.Unlock()
	preview, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.Contains(preview.VCard, "alex@example.com")
	require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
	fixture.mu.Lock()
	puts, body := fixture.puts, string(fixture.body)
	fixture.mu.Unlock()
	assert.Equal(1, puts)
	assert.Contains(body, "EMAIL:alex@example.com")
}

func TestEnrichmentCreatedNameReplacementLeavesOneFN(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Agent Name", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	publishReviewed := func() string {
		preview, err := service.PreviewPublication(t.Context(), person.ID)
		require.NoError(err)
		require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		return string(fixture.body)
	}
	body := publishReviewed()
	assert.Equal(1, strings.Count(body, "\r\nFN"), body)
	assert.Contains(body, "FN:Alex Agent Name\r\n")

	profile, err := st.GetPersonProfileContext(t.Context(), person.ID)
	require.NoError(err)
	require.Len(profile.Names, 1)
	replacement := "Alex Example"
	_, err = st.ApplyPersonProfilePatchContext(t.Context(), person.ID, profile.Person.Revision, store.PersonProfilePatch{
		Names: &store.PersonNamePatch{
			Supersede: []int64{profile.Names[0].Envelope.ID},
			Add: []store.PersonNameInput{{
				NameKind: store.PersonNameFormatted, Formatted: &replacement, OriginalValue: replacement,
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			}},
		},
	})
	require.NoError(err)
	if err := service.PublishPerson(t.Context(), person.ID); err != nil {
		require.ErrorIs(err, store.ErrCardDAVInferenceReviewRequired)
		body = publishReviewed()
	} else {
		fixture.mu.Lock()
		body = string(fixture.body)
		fixture.mu.Unlock()
	}
	assert.Equal(1, strings.Count(body, "\r\nFN"), body)
	assert.Contains(body, "FN:Alex Example\r\n")
	assert.NotContains(body, "Alex Agent Name")
}

func TestEnrichmentCreatedPersonRenamedCardRequiresReview(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Agent Name", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	preview, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(err)
	assert.Contains(preview.VCard, "FN:Alex Agent Name\r\n")
	require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))

	current, err := st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, current.Revision, new("Alex Renamed"))
	require.NoError(err)

	preview, err = service.PreviewPublication(t.Context(), person.ID)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.Contains(preview.VCard, "FN:Alex Renamed\r\n")
	assert.NotContains(preview.VCard, "Alex Agent Name")
	require.ErrorIs(service.PublishPerson(t.Context(), person.ID), store.ErrCardDAVInferenceReviewRequired)
	fixture.mu.Lock()
	assert.Equal(1, fixture.puts)
	fixture.mu.Unlock()
	require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
	fixture.mu.Lock()
	assert.Equal(2, fixture.puts)
	assert.Contains(string(fixture.body), "FN:Alex Renamed\r\n")
	assert.NotContains(string(fixture.body), "Alex Agent Name")
	fixture.mu.Unlock()
}

func TestDisplayNameEditKeepsSavedNameOnPublishedCard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change *string
	}{
		{name: "rename", change: new("Alex Renamed")},
		{name: "clear"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &mutationFixture{}
			service, st, _, _ := seededMutationService(t, fixture)
			person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
				Name: "Alex Example", Source: store.ProvenanceEnrichment,
			})
			require.NoError(t, err)
			_, err = st.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
				NameKind: store.PersonNameFormatted, Formatted: new("Alex Example"), OriginalValue: "Alex Example",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			publish := func() string {
				preview, err := service.PreviewPublication(t.Context(), person.ID)
				require.NoError(t, err)
				require.NoError(t, service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
				fixture.mu.Lock()
				defer fixture.mu.Unlock()
				return string(fixture.body)
			}
			body := publish()
			assert.Equal(t, 2, strings.Count(body, "FN:Alex Example\r\n"), body)

			person, err = st.GetPersonContext(t.Context(), person.ID)
			require.NoError(t, err)
			_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, tc.change)
			require.NoError(t, err)
			body = publish()
			assert.Equal(t, 1, strings.Count(body, "\r\nFN"), body)
			assert.Contains(t, body, "FN:Alex Example\r\n")
		})
	}
}

func TestApprovedEnrichmentPersonNeedsReviewAfterInferredReplacement(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	person, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Alex Example", Emails: []store.PersonCreateContact{{Value: "alex@example.com"}},
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	preview, err := service.PreviewPublication(t.Context(), person.ID)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))

	profile, err := st.GetPersonProfileContext(t.Context(), person.ID)
	require.NoError(err)
	require.Len(profile.ContactPoints, 1)
	_, err = st.ApplyPersonProfilePatchContext(t.Context(), person.ID, profile.Person.Revision, store.PersonProfilePatch{
		ContactPoints: &store.PersonContactPointPatch{
			Supersede: []int64{profile.ContactPoints[0].Envelope.ID},
			Add: []store.PersonContactPointInput{{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alex.new@example.com",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
			}},
		},
	})
	require.NoError(err)
	fixture.mu.Lock()
	putsBefore := fixture.puts
	fixture.mu.Unlock()
	require.ErrorIs(service.PublishPerson(t.Context(), person.ID), store.ErrCardDAVInferenceReviewRequired)
	fixture.mu.Lock()
	assert.Equal(putsBefore, fixture.puts)
	fixture.mu.Unlock()

	_, err = st.AddPersonAddressContext(t.Context(), person.ID, store.PersonAddressInput{
		AddressKind: store.PersonAddressPostal, StreetAddress: new("1 Inferred Street"),
		OriginalValue: "1 Inferred Street", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)
	preview, err = service.PreviewPublication(t.Context(), person.ID)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "alex.new@example.com")
	assert.NotContains(body, "alex@example.com")
}

func TestInferredContactIdentityReplacementRequiresReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity store.VCardIdentity
		wire     string
	}{
		{"group", store.VCardIdentity{Group: new("item1")}, "item1.EMAIL:alex@example.com"},
		{"PROP-ID", store.VCardIdentity{PropID: new("email1")}, "EMAIL;PROP-ID=email1:alex@example.com"},
		{"PID", store.VCardIdentity{PID: []string{"1"}}, "EMAIL;PID=1:alex@example.com"},
		{"ALTID", store.VCardIdentity{AltID: new("alternate1")}, "EMAIL;ALTID=alternate1:alex@example.com"},
		{"unchanged", store.VCardIdentity{}, "EMAIL:alex@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := &mutationFixture{}
			service, st, id, book := seededMutationService(t, fixture)
			_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["4.0"]' WHERE id = ?`), book.ID)
			require.NoError(err)
			point, err := st.AddPersonContactPointContext(t.Context(), id, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alex@example.com",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
			})
			require.NoError(err)
			preview, err := service.PreviewPublication(t.Context(), id)
			require.NoError(err)
			require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))
			person, err := st.GetPersonContext(t.Context(), id)
			require.NoError(err)
			_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
				ContactPoints: &store.PersonContactPointPatch{
					Supersede: []int64{point.Envelope.ID},
					Add: []store.PersonContactPointInput{{
						AddressKind: store.ContactAddressEmail, OriginalValue: "alex@example.com",
						Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment, VCard: tc.identity},
					}},
				},
			})
			require.NoError(err)
			preview, err = service.PreviewPublication(t.Context(), id)
			require.NoError(err)
			assert.Contains(preview.VCard, tc.wire)
			if tc.name == "unchanged" {
				assert.False(preview.ReviewRequired)
				require.NoError(service.PublishPerson(t.Context(), id))
			} else {
				assert.True(preview.ReviewRequired)
				require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
			}
			fixture.mu.Lock()
			assert.Equal(1, fixture.puts)
			fixture.mu.Unlock()
		})
	}
}

func TestNonRenderingInferredContactPreservesPublicationApproval(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := &mutationFixture{}
	service, st, id, _ := seededMutationService(t, fixture)
	appendInferenceReviewNote(t, st, id, "Reviewed note")
	preview, err := service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))
	for _, kind := range []store.ContactAddressKind{
		store.ContactAddressUsername, store.ContactAddressIMPP, store.ContactAddressURL,
		store.ContactAddressCalendar, store.ContactAddressContactURI, store.ContactAddressOrgDirectory,
	} {
		_, err = st.AddPersonContactPointContext(t.Context(), id, store.PersonContactPointInput{
			AddressKind: kind, OriginalValue: "@alice",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
		})
		require.NoError(err)
	}
	after, err := service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.False(after.ReviewRequired)
	assert.Equal(preview.VCard, after.VCard)
	require.NoError(service.PublishPerson(t.Context(), id))
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	view, err := service.PublicationView(t.Context(), id)
	require.NoError(err)
	assert.False(view.InferenceReviewRequired)
	fixture.mu.Lock()
	assert.Equal(1, fixture.puts)
	fixture.mu.Unlock()
}

func TestEnrichmentDisplayNameUpdateRequiresReviewAndRepeats(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, id, _ := seededMutationService(t, fixture)

	// Initial user-declared publication succeeds without review.
	require.NoError(service.PublishPerson(t.Context(), id))
	fixture.mu.Lock()
	assert.Equal(1, fixture.puts)
	fixture.mu.Unlock()

	// An enrichment display-name update requires CardDAV review before publishing.
	person, err := st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameWithSourceContext(t.Context(), id, person.Revision, new("Agent Name One"), store.ProvenanceEnrichment)
	require.NoError(err)
	require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
	preview, err := service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
	assert.Contains(preview.VCard, "FN:Agent Name One\r\n")
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))
	fixture.mu.Lock()
	assert.Equal(2, fixture.puts)
	assert.Contains(string(fixture.body), "FN:Agent Name One\r\n")
	fixture.mu.Unlock()

	// A second enrichment rename after approval requires review again and replaces the first FN.
	person, err = st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameWithSourceContext(t.Context(), id, person.Revision, new("Agent Name Two"), store.ProvenanceEnrichment)
	require.NoError(err)
	require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
	preview, err = service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
	assert.Contains(preview.VCard, "FN:Agent Name Two\r\n")
	assert.NotContains(preview.VCard, "Agent Name One")
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))
	fixture.mu.Lock()
	assert.Equal(3, fixture.puts)
	assert.Contains(string(fixture.body), "FN:Agent Name Two\r\n")
	assert.NotContains(string(fixture.body), "Agent Name One")
	fixture.mu.Unlock()

	// A user rename supersedes the inferred name; after reviewing that transition,
	// clearing the user-declared display name via enrichment also requires review.
	person, err = st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), id, person.Revision, new("User Declared"))
	require.NoError(err)
	preview, err = service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))

	person, err = st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameWithSourceContext(t.Context(), id, person.Revision, nil, store.ProvenanceEnrichment)
	require.NoError(err)
	require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
	preview, err = service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
}

func TestEnrichmentPromotedPersonWithDisplayNameRequiresReview(t *testing.T) {
	t.Run("explicit display name requires review", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		fixture := &mutationFixture{}
		service, st, _, _ := seededMutationService(t, fixture)

		namedParticipant, err := st.EnsureParticipant("named-promote@example.com", "Observed Name", "example.com")
		require.NoError(err)
		person, created, err := st.CreatePersonFromParticipantWithDisplayNameSourceContext(
			t.Context(), namedParticipant, new("Agent Seeded"), store.ProvenanceEnrichment,
		)
		require.NoError(err)
		require.True(created)
		require.ErrorIs(service.PublishPerson(t.Context(), person.ID), store.ErrCardDAVInferenceReviewRequired)
		preview, err := service.PreviewPublication(t.Context(), person.ID)
		require.NoError(err)
		assert.True(preview.ReviewRequired)
		assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
		assert.Contains(preview.VCard, "FN:Agent Seeded\r\n")
		require.NoError(service.PublishReviewedPerson(t.Context(), person.ID, preview.ApprovalToken))
		fixture.mu.Lock()
		assert.Equal(1, fixture.puts)
		assert.Contains(string(fixture.body), "FN:Agent Seeded\r\n")
		fixture.mu.Unlock()
	})

	t.Run("observed promotion and repromotion do not require review", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		fixture := &mutationFixture{}
		service, st, _, _ := seededMutationService(t, fixture)

		observedParticipant, err := st.EnsureParticipant("observed-promote@example.com", "Observed Only", "example.com")
		require.NoError(err)
		observedPerson, created, err := st.CreatePersonFromParticipantWithDisplayNameSourceContext(
			t.Context(), observedParticipant, nil, store.ProvenanceEnrichment,
		)
		require.NoError(err)
		require.True(created)
		preview, err := service.PreviewPublication(t.Context(), observedPerson.ID)
		require.NoError(err)
		assert.False(preview.ReviewRequired)
		require.NoError(service.PublishPerson(t.Context(), observedPerson.ID))

		// Re-promoting an existing person with an enrichment display_name keeps the saved name without requiring review.
		repromoted, created, err := st.CreatePersonFromParticipantWithDisplayNameSourceContext(
			t.Context(), observedParticipant, new("Ignored Agent Name"), store.ProvenanceEnrichment,
		)
		require.NoError(err)
		require.False(created)
		assert.Equal(new("Observed Only"), repromoted.DisplayName)
		preview, err = service.PreviewPublication(t.Context(), observedPerson.ID)
		require.NoError(err)
		assert.False(preview.ReviewRequired)
	})
}

func TestEnrichmentDisplayNamePreservesSavedNamesAndReviewsWhenExposed(t *testing.T) {
	t.Run("separately saved formatted name is not duplicated or replaced", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		fixture := &mutationFixture{}
		service, st, id, _ := seededMutationService(t, fixture)

		nameRow, err := st.AddPersonNameContext(t.Context(), id, store.PersonNameInput{
			NameKind: store.PersonNameFormatted, Formatted: new("Saved Full Name"), OriginalValue: "Saved Full Name",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		require.NoError(service.PublishPerson(t.Context(), id))
		fixture.mu.Lock()
		assert.Equal(1, strings.Count(string(fixture.body), "\r\nFN"), string(fixture.body))
		assert.Contains(string(fixture.body), "FN:Saved Full Name\r\n")
		fixture.mu.Unlock()

		// Assistant renames display_name: keeps saved FN untouched without duplicating it or needing review.
		person, err := st.GetPersonContext(t.Context(), id)
		require.NoError(err)
		_, err = st.UpdatePersonDisplayNameWithSourceContext(t.Context(), id, person.Revision, new("Agent Label"), store.ProvenanceEnrichment)
		require.NoError(err)
		preview, err := service.PreviewPublication(t.Context(), id)
		require.NoError(err)
		assert.False(preview.ReviewRequired)
		assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
		assert.Contains(preview.VCard, "FN:Saved Full Name\r\n")
		assert.NotContains(preview.VCard, "Agent Label")

		// Later, when the user removes the saved FN, the assistant display_name supplies FN and requires review.
		person, err = st.GetPersonContext(t.Context(), id)
		require.NoError(err)
		_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
			Names: &store.PersonNamePatch{Supersede: []int64{nameRow.Envelope.ID}},
		})
		require.NoError(err)
		require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
		preview, err = service.PreviewPublication(t.Context(), id)
		require.NoError(err)
		assert.True(preview.ReviewRequired)
		assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
		assert.Contains(preview.VCard, "FN:Agent Label\r\n")
	})

	t.Run("separately saved structured name is not replaced by display label", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		fixture := &mutationFixture{}
		service, st, id, _ := seededMutationService(t, fixture)

		nameRow, err := st.AddPersonNameContext(t.Context(), id, store.PersonNameInput{
			NameKind: store.PersonNameStructured, GivenName: new("Alex"), FamilyName: new("Example"),
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		require.NoError(service.PublishPerson(t.Context(), id))
		fixture.mu.Lock()
		assert.Contains(string(fixture.body), "FN:Alex Example\r\n")
		fixture.mu.Unlock()

		person, err := st.GetPersonContext(t.Context(), id)
		require.NoError(err)
		_, err = st.UpdatePersonDisplayNameWithSourceContext(t.Context(), id, person.Revision, new("Agent Label"), store.ProvenanceEnrichment)
		require.NoError(err)
		preview, err := service.PreviewPublication(t.Context(), id)
		require.NoError(err)
		assert.False(preview.ReviewRequired)
		assert.Equal(1, strings.Count(preview.VCard, "\r\nFN"), preview.VCard)
		assert.Contains(preview.VCard, "FN:Alex Example\r\n")
		assert.NotContains(preview.VCard, "Agent Label")

		// Removing the structured name exposes the assistant display_name and requires review.
		person, err = st.GetPersonContext(t.Context(), id)
		require.NoError(err)
		_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
			Names: &store.PersonNamePatch{Supersede: []int64{nameRow.Envelope.ID}},
		})
		require.NoError(err)
		require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
		preview, err = service.PreviewPublication(t.Context(), id)
		require.NoError(err)
		assert.True(preview.ReviewRequired)
		assert.Contains(preview.VCard, "FN:Agent Label\r\n")
	})
}

func TestEnrichmentClearPublishedAttributeRequiresReviewWithoutManualPin(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, id, _ := seededMutationService(t, fixture)

	vcardProp := "X-EXPORTED-FIELD"
	exportedDef, err := st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{
		UniversalID: "d8e47b90-81c2-46d0-b964-8b2f5ce77441", ObjectType: store.AttributeObjectPerson,
		Slug: "exported_field", Label: "Exported field",
		ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
		Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true,
		VCardProperty: &vcardProp,
	})
	require.NoError(err)
	_, err = st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{
		UniversalID: "0fb0f1fd-f35d-40d4-a16a-f8a427f55b90", ObjectType: store.AttributeObjectPerson,
		Slug: "internal_field", Label: "Internal field",
		ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
		Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true,
	})
	require.NoError(err)

	val1 := "published-value"
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: id, DefinitionSlug: "exported_field",
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &val1}, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	val2 := "internal-value"
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: id, DefinitionSlug: "internal_field",
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &val2}, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), id))
	fixture.mu.Lock()
	assert.Contains(string(fixture.body), "X-EXPORTED-FIELD:published-value\r\n")
	fixture.mu.Unlock()

	manualPinCount := func(slug string) int {
		t.Helper()
		var count int
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM person_fact_pin_events
			WHERE person_id = ? AND target_key = ? AND pinned = TRUE
		`), id, slug).Scan(&count)
		require.NoError(err)
		return count
	}
	pinsBefore := manualPinCount(exportedDef.UniversalID)

	// Assistant clearing a non-exported attribute does not require CardDAV review.
	_, err = st.SupersedePersonAttributeValueContext(t.Context(), store.PersonAttributeSupersedeInput{
		PersonID: id, DefinitionSlug: "internal_field", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	preview, err := service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.False(preview.ReviewRequired)

	// Assistant clearing an already-published exported attribute requires CardDAV review and records no manual pin.
	_, err = st.SupersedePersonAttributeValueContext(t.Context(), store.PersonAttributeSupersedeInput{
		PersonID: id, DefinitionSlug: "exported_field", Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	assert.Equal(pinsBefore, manualPinCount(exportedDef.UniversalID))
	require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
	preview, err = service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.NotContains(preview.VCard, "X-EXPORTED-FIELD")
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))

	// Direct user clear publishes without requiring review and records a manual pin.
	val3 := "user-value"
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: id, DefinitionSlug: "exported_field",
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &val3}, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), id))
	pinsBeforeUserClear := manualPinCount(exportedDef.UniversalID)
	_, err = st.SupersedePersonAttributeValueContext(t.Context(), store.PersonAttributeSupersedeInput{
		PersonID: id, DefinitionSlug: "exported_field",
	})
	require.NoError(err)
	assert.Greater(manualPinCount(exportedDef.UniversalID), pinsBeforeUserClear)
	require.NoError(service.PublishPerson(t.Context(), id))
}

func TestEnrichmentRemovePublishedContactPointRequiresReview(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, id, _ := seededMutationService(t, fixture)

	// Publish a contact with a user-declared full name, two user-declared emails, and a non-exported sort name.
	_, err := st.AddPersonNameContext(t.Context(), id, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: new("Alex Example"), OriginalValue: "Alex Example",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	sortName, err := st.AddPersonNameContext(t.Context(), id, store.PersonNameInput{
		NameKind: store.PersonNameSort, SortAs: new("Example,Alex"), OriginalValue: "Example,Alex",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	email1, err := st.AddPersonContactPointContext(t.Context(), id, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alex.one@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	email2, err := st.AddPersonContactPointContext(t.Context(), id, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alex.two@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), id))
	fixture.mu.Lock()
	assert.Contains(string(fixture.body), "alex.one@example.com")
	assert.Contains(string(fixture.body), "alex.two@example.com")
	fixture.mu.Unlock()

	// Assistant removing a non-exported row does not require CardDAV review.
	person, err := st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
		Source: store.ProvenanceEnrichment,
		Names:  &store.PersonNamePatch{Supersede: []int64{sortName.Envelope.ID}},
	})
	require.NoError(err)
	preview, err := service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.False(preview.ReviewRequired)

	// Assistant removing a published user-declared email without replacement requires CardDAV review.
	person, err = st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
		Source:        store.ProvenanceEnrichment,
		ContactPoints: &store.PersonContactPointPatch{Supersede: []int64{email1.Envelope.ID}},
	})
	require.NoError(err)
	fixture.mu.Lock()
	putsBefore := fixture.puts
	fixture.mu.Unlock()
	require.ErrorIs(service.PublishPerson(t.Context(), id), store.ErrCardDAVInferenceReviewRequired)
	fixture.mu.Lock()
	assert.Equal(putsBefore, fixture.puts)
	fixture.mu.Unlock()
	preview, err = service.PreviewPublication(t.Context(), id)
	require.NoError(err)
	assert.True(preview.ReviewRequired)
	assert.NotContains(preview.VCard, "alex.one@example.com")
	assert.Contains(preview.VCard, "FN:Alex Example\r\n")
	require.NoError(service.PublishReviewedPerson(t.Context(), id, preview.ApprovalToken))

	// Direct user removal of the second published email publishes without requiring review.
	person, err = st.GetPersonContext(t.Context(), id)
	require.NoError(err)
	_, err = st.ApplyPersonProfilePatchContext(t.Context(), id, person.Revision, store.PersonProfilePatch{
		ContactPoints: &store.PersonContactPointPatch{Supersede: []int64{email2.Envelope.ID}},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), id))
}
