package carddavtest

import (
	"bytes"
	"fmt"
	"testing"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/vcard"
	"go.kenn.io/msgvault/internal/vcardmap"
)

func TestCardDAVApplyPersistsLosslessEnvelopeAndMaterializesSubscribedPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice Example", "alice@example.test", `"one"`)

	result, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, NextSyncToken: "token-1",
		Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	assert.Equal(1, result.Created)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(input.RemoteBody, resource.RemoteBody)
	assert.Equal(carddavrecord.GovernanceRemote, resource.Governance)

	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", input.Href)
	require.NoError(err)
	assert.Equal(input.RemoteBody, envelope.StoredBody)
	assert.Equal(input.Href, envelope.SourceResourceUID)
	assert.Equal(*resource.PersonID, envelope.PersonID)

	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Equal("token-1", books[0].SyncToken)
	assert.Equal(book.SyncRevision+1, books[0].SyncRevision)
}

func TestCardDAVImportAdoptsValidRemoteUIDAndKeepsInvalidUIDsLocal(t *testing.T) {
	tests := []struct {
		name         string
		uid          string
		wantAdopt    bool
		duplicateUID bool
	}{
		{name: "UUID", uid: "77822e26-3cd5-40d0-a0fd-6f0ff63b204b", wantAdopt: true},
		{name: "urn:uuid URI", uid: "urn:uuid:77822e26-3cd5-40d0-a0fd-6f0ff63b204b", wantAdopt: true},
		{name: "uppercase urn:uuid URI", uid: "URN:UUID:77822e26-3cd5-40d0-a0fd-6f0ff63b204b", wantAdopt: true},
		{name: "URI with vCard delimiters", uid: "urn:example:person,one;two"},
		{name: "HTTP URI with path", uid: "https://contacts.example.test/people/1"},
		{name: "braced UUID", uid: "{77822e26-3cd5-40d0-a0fd-6f0ff63b204b}"},
		{name: "duplicate UID", uid: "77822e26-3cd5-40d0-a0fd-6f0ff63b204b", duplicateUID: true},
		{name: "malformed whitespace", uid: "not a valid UID"},
		{name: "empty", uid: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			resource := carddavfixture.RemoteResource(book.CanonicalURL+"contact.vcf", test.uid,
				"Example Person", "person@example.test", `"one"`)
			if test.duplicateUID {
				resource.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + test.uid +
					"\r\nUID:" + test.uid + "\r\nFN:Example Person\r\n" +
					"EMAIL:person@example.test\r\nEND:VCARD\r\n")
			}

			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
				SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{resource},
			})
			require.NoError(err)
			mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, resource.Href)
			require.NoError(err)
			require.NotNil(mapping.PersonID)
			person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
			require.NoError(err)
			if test.wantAdopt {
				assert.Equal(test.uid, person.VCardUID)
			} else {
				assert.NotEqual(test.uid, person.VCardUID)
				assert.NotEmpty(person.VCardUID)
			}
		})
	}
}

func TestCardDAVImportMintsUIDWhenRemoteUIDIsAlreadyUsed(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		ConnectionName: "personal", BaseURL: "https://contacts.example.test/dav", Username: "example",
		PrincipalURL: "https://contacts.example.test/principal/",
		HomeURL:      "https://contacts.example.test/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: "https://contacts.example.test/books/main/", DisplayName: "Main"},
			{CanonicalURL: "https://contacts.example.test/books/lookup/", DisplayName: "Lookup"},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	book := books[1]
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID,
		store.CardDAVBookRoles{IsLookupSource: true}, nil))
	const takenUID = "77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
	var existingPersonID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, ?) RETURNING id`), takenUID, "Existing Person").Scan(&existingPersonID))
	resource := carddavfixture.RemoteResource(book.CanonicalURL+"contact.vcf", "unbound-remote-uid", "New Person", "", `"one"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{resource},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, resource.Href)
	require.NoError(err)
	require.Nil(mapping.PersonID)
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchCardDAVResource, LeftID: mapping.ID,
		RightKind: store.IdentityMatchPerson, RightID: existingPersonID,
		Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate,
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID,
		store.IdentityMatchStateRejected, "test", nil)
	require.NoError(err)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID,
		store.CardDAVBookRoles{IsSubscribed: true, IsLookupSource: true}, nil))
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	for _, current := range books {
		if current.ID == book.ID {
			book = current
			break
		}
	}
	resource = carddavfixture.RemoteResource(resource.Href, takenUID, "New Person", "new-person@example.test", `"two"`)
	resource.SemanticHash = "semantic-new-person"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{resource},
	})
	require.NoError(err)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, resource.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	assert.NotEqual(existingPersonID, *mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.NotEmpty(person.VCardUID)
	assert.NotEqual(takenUID, person.VCardUID)
}

func TestCardDAVReimportAfterTombstoneMintsFreshUID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	const remoteUID = "77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
	input := carddavfixture.RemoteResource(book.CanonicalURL+"contact.vcf", remoteUID,
		"Example Person", "person@example.test", `"one"`)
	applyPlan := func(upserts ...carddavrecord.RemoteResource) {
		books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
		require.NoError(err)
		require.Len(books, 1)
		_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: books[0].SyncRevision, ReplaceAll: true, Upserts: upserts,
		})
		require.NoError(err)
	}

	applyPlan(input)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	deletedID := *mapping.PersonID
	person, err := st.GetPersonContext(t.Context(), deletedID)
	require.NoError(err)
	require.Equal(remoteUID, person.VCardUID)

	applyPlan()
	_, err = st.GetPersonContext(t.Context(), deletedID)
	require.ErrorIs(err, store.ErrPersonNotFound)

	applyPlan(input)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	assert.NotEqual(deletedID, *mapping.PersonID)
	person, err = st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.NotEqual(remoteUID, person.VCardUID, "a deleted person's UID must stay retired")
}

func TestDeletePersonRetiresUIDForLaterCardDAVImports(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	const retiredUID = "77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, ?) RETURNING id`), retiredUID, "Deleted Person").Scan(&personID))
	deleted, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), personID, deleted.Revision))

	input := carddavfixture.RemoteResource(book.CanonicalURL+"contact.vcf", retiredUID,
		"Example Person", "person@example.test", `"one"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.NotEqual(retiredUID, person.VCardUID)
}

func TestCardDAVResourceMoveRewritesProjectionProvenanceBeforeRemoteEdit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	oldHref := book.CanonicalURL + "alice-old.vcf"
	initial := carddavfixture.RemoteResource(oldHref, "remote-alice", "Alice Initial", "initial@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, oldHref)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	personID := *mapping.PersonID
	assert.True(mapping.OwnsDisplayName)

	newHref := book.CanonicalURL + "alice-new.vcf"
	moved := carddavfixture.RemoteResource(newHref, "remote-alice", "Alice Moved", "moved@example.test", `"two"`)
	moved.PreviousHref = oldHref
	moved.SemanticHash = "semantic-remote-alice-moved"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{moved},
	})
	require.NoError(err)

	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NotNil(names[0].Formatted)
	assert.Equal("Alice Moved", *names[0].Formatted)
	points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(points, 1)
	assert.Equal("moved@example.test", points[0].OriginalValue)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, oldHref)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, newHref)
	require.NoError(err)
	assert.True(mapping.OwnsDisplayName)
}

func TestCardDAVResourceMoveCarriesRelationshipAndOrganizationProvenance(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	oldHref := book.CanonicalURL + "alice-old.vcf"
	card := carddavfixture.RemoteResource(oldHref, "remote-alice", "Alice Example", "alice@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{card},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, oldHref)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	related := storetest.CreateEnvelopePerson(t, st, "bob@example.test")
	sourceRef := fmt.Sprintf("carddav:%d", book.ID)
	resolution, err := st.ResolveRelatedValueContext(t.Context(), store.RelatedImport{
		PersonID: *mapping.PersonID, RawValue: related.VCardUID, RawType: "agent",
		ValueKind: store.RelatedValueKindText, Source: store.ProvenanceCardDAVImport,
		SourceRef: &sourceRef, SourceResourceUID: &oldHref,
		VCardIdentity: store.VCardIdentity{Property: "RELATED"}, Actor: "system",
	})
	require.NoError(err)
	require.NotNil(resolution.Relationship)
	require.NotNil(resolution.Review)
	organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{
		Name: "Example Company", Kind: store.OrganizationKindCompany,
	})
	require.NoError(err)
	_, err = st.ReplaceOrganizationProfileContext(t.Context(), organization.ID, organization.Revision,
		store.OrganizationProfileInput{Names: []store.OrganizationNameInput{{
			Name: "Example", NameKind: store.OrganizationNameKindAlias,
			Envelope: store.ValueEnvelopeInput{
				Source: store.ProvenanceCardDAVImport, SourceRef: &sourceRef, SourceResourceUID: &oldHref,
				VCard: store.VCardIdentity{Property: "ORG"},
			},
		}}})
	require.NoError(err)

	card.PreviousHref, card.Href, card.RemoteETag = oldHref, book.CanonicalURL+"alice-new.vcf", `"two"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{card},
	})
	require.NoError(err)

	relationship, err := st.GetPersonRelationshipContext(t.Context(), resolution.Relationship.ID)
	require.NoError(err)
	assert.Equal(&card.Href, relationship.SourceResourceUID)
	assert.Equal(resolution.Relationship.Revision+1, relationship.Revision)
	reviews, err := st.ListRelationshipReviewsContext(t.Context(),
		store.RelationshipReviewListOptions{PersonID: *mapping.PersonID})
	require.NoError(err)
	require.Len(reviews, 1)
	assert.Equal(&card.Href, reviews[0].SourceResourceUID)
	profile, err := st.GetOrganizationProfileContext(t.Context(), organization.ID, false)
	require.NoError(err)
	require.Len(profile.Names, 1)
	assert.Equal(&card.Href, profile.Names[0].Envelope.SourceResourceUID)
}

func TestCardDAVResourceMovePreservesConcurrentLocalEditConflict(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	oldHref := book.CanonicalURL + "alice-old.vcf"
	initial := carddavfixture.RemoteResource(oldHref, "remote-alice", "Alice Initial", "initial@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, oldHref)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	_, err = st.AddPersonContactPointContext(t.Context(), *mapping.PersonID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "local-edit@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Local Label"))
	require.NoError(err)
	beforeMove, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.NotEqual(mapping.LocalHash, beforeMove.Fingerprint)

	newHref := book.CanonicalURL + "alice-new.vcf"
	moved := carddavfixture.RemoteResource(newHref, "remote-alice", "Alice Remote Edit", "remote-edit@example.test", `"two"`)
	moved.PreviousHref = oldHref
	moved.SemanticHash = "semantic-remote-alice-moved"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{moved},
		Conflicts: []carddavrecord.ConflictCapture{{
			AddressBookID: book.ID, Href: newHref,
			ExpectedMappingRevision: mapping.MappingRevision,
			BaseLocalHash:           mapping.LocalHash, LocalHash: beforeMove.Fingerprint,
			BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
			RemoteETag: moved.RemoteETag, LocalBody: []byte("local edit"), RemoteBody: moved.RemoteBody,
		}},
	})
	require.NoError(err)

	movedMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, newHref)
	require.NoError(err)
	assert.False(movedMapping.OwnsDisplayName)
	assert.Equal(mapping.LocalHash, movedMapping.LocalHash,
		"the href rewrite must not rebase away the genuine local edit")
	afterMove, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.NotEqual(beforeMove.Fingerprint, afterMove.Fingerprint,
		"rewritten provenance changes the projection fingerprint")
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(conflicts, 1)
	assert.Equal(newHref, conflicts[0].Href)
	assert.Equal(mapping.LocalHash, conflicts[0].BaseLocalHash)
	assert.Equal(afterMove.Fingerprint, conflicts[0].LocalHash)
}

func TestCardDAVRebaseKeepsGeneratedFullNameOnNamelessPublication(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	href := book.CanonicalURL + "nameless.vcf"
	input := carddavrecord.RemoteResource{
		Href: href, RemoteUID: "nameless", RemoteETag: `"one"`,
		RemoteBody:   []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:nameless\r\nEND:VCARD\r\n"),
		SemanticHash: "nameless-v1",
	}
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID

	input = publishCardDAVResource(t, st, book, input)
	input.RemoteBody = bytes.Replace(input.RemoteBody, []byte("END:VCARD"), []byte("NOTE:Remote edit\r\nEND:VCARD"), 1)
	input.DisplayName = "Unnamed Contact"
	input.RemoteETag = `"two"`
	input.SemanticHash = "nameless-note-v2"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)

	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, new("Local Example"))
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), fmt.Sprintf("carddav:%d", book.ID), href)
	require.NoError(err)
	projected, err := vcardmap.ProjectPersonEnvelope(*snapshot, envelope.ResourceEnvelope)
	require.NoError(err)
	parsed, err := vcard.ParseResourceEnvelope(projected.StoredBody)
	require.NoError(err)
	var fullNames []string
	for _, occurrence := range parsed.PropertyTree {
		if occurrence.Property.Name != "FN" {
			continue
		}
		value, valueErr := vcard.PropertyValue(parsed.RenderMetadata.StoredVersion, occurrence.Property)
		require.NoError(valueErr)
		fullNames = append(fullNames, value)
	}
	assert.Equal([]string{"Local Example"}, fullNames)
}

func TestCardDAVApplyRebasesUntouchedRemoteProjectionAndTombstoneBaseline(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	href := book.CanonicalURL + "alice.vcf"
	initial := carddavfixture.RemoteResource(href, "remote-alice", "Alice Initial", "initial@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	personID := *mapping.PersonID
	storetest.InsertProviderIdentity(t, st, personID, "carddav-rebase", "opaque-before-rebase")

	updated := carddavfixture.RemoteResource(href, "remote-alice", "Alice Remote", "remote@example.test", `"two"`)
	updated.SemanticHash = "semantic-remote-alice-updated"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{updated},
	})
	require.NoError(err)
	assert.Zero(storetest.ProviderIdentityCount(t, st, personID))

	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NotNil(person.DisplayName)
	assert.Equal("Alice Remote", *person.DisplayName)
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 1)
	require.NotNil(names[0].Formatted)
	assert.Equal("Alice Remote", *names[0].Formatted)
	points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(points, 1)
	assert.Equal("remote@example.test", points[0].OriginalValue)
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	assert.Equal(updated.SemanticHash, after.RemoteSemanticHash)
	assert.Equal(after.LocalHash, storetest.MustPersonSnapshot(t, st, personID).Fingerprint)
	require.NotNil(after.PersonRevisionAtBind)
	assert.Equal(person.Revision, *after.PersonRevisionAtBind)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", href)
	require.NoError(err)
	assert.Equal(updated.RemoteBody, envelope.StoredBody)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 2, RemovedHrefs: []string{href},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.ErrorIs(err, store.ErrPersonNotFound,
		"a later tombstone must delete the still-untouched rebased import")
}

// Earlier versions stored a vCard 2.1 name as its encoded text. An edit that
// leaves FN alone keeps that row's ownership, so the rebase must replace it.
func TestCardDAVRebaseRefreshesPreviouslyEncodedName(t *testing.T) {
	for _, curated := range []bool{false, true} {
		t.Run(fmt.Sprintf("curated=%t", curated), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			card := carddavfixture.RemoteResource(book.CanonicalURL+"legacy.vcf", "legacy", "José", "old@example.test", `"one"`)
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:legacy\r\n" +
				"FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Jos=C3=A9\r\nEMAIL:old@example.test\r\nEND:VCARD\r\n")
			carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			personID := *resource.PersonID

			// Restore the rows an earlier version wrote for this card.
			for _, query := range []string{
				`UPDATE person_names SET formatted = 'Jos=C3=A9', original_value = 'Jos=C3=A9' WHERE person_id = ?`,
				`UPDATE persons SET display_name = 'Jos=C3=A9' WHERE id = ?`,
			} {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(query), personID)
				require.NoError(err)
			}
			want := []string{"José"}
			if curated {
				_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
					NameKind: store.PersonNameFormatted, Formatted: new("Pepe"),
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
				require.NoError(err)
				want = append(want, "Pepe")
			}
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET local_hash = ? WHERE id = ?`),
				storetest.MustPersonSnapshot(t, st, personID).Fingerprint, resource.ID)
			require.NoError(err)
			if curated {
				// A published contact still accepts remote edits after a local one.
				publication, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
					PersonID: personID, Desired: true, AddressBookID: book.ID, Href: card.Href,
					OutgoingBody: card.RemoteBody, OutgoingSemanticHash: card.SemanticHash,
					LocalHash: storetest.MustPersonSnapshot(t, st, personID).Fingerprint,
				})
				require.NoError(err)
				require.True(publication.Noop)
			}

			card.RemoteBody = bytes.ReplaceAll(card.RemoteBody, []byte("old@"), []byte("new@"))
			card.RemoteETag, card.SemanticHash, card.Emails = `"two"`, "semantic-legacy-two", []string{"new@example.test"}
			carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(err)
			require.NotNil(person.DisplayName)
			assert.Equal("José", *person.DisplayName)
			names, err := st.ListPersonNamesContext(t.Context(), personID, true)
			require.NoError(err)
			var got []string
			for _, name := range names {
				require.NotNil(name.Formatted)
				got = append(got, *name.Formatted)
			}
			assert.ElementsMatch(want, got)
			points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
			require.NoError(err)
			require.Len(points, 1)
			assert.Equal("new@example.test", points[0].OriginalValue)
		})
	}
}

func TestCardDAVDisplayNameRevisionTracksRebaseAndRetirement(t *testing.T) {
	t.Run("rebase", func(t *testing.T) {
		require := require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		href := book.CanonicalURL + "rebase.vcf"
		initial := carddavfixture.RemoteResource(href, "remote-rebase", "Alice Initial", "rebase@example.test", `"one"`)
		_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
		})
		require.NoError(err)
		before, err := st.PersonDisplayNameRevision()
		require.NoError(err)

		updated := carddavfixture.RemoteResource(href, "remote-rebase", "Alice Updated", "updated@example.test", `"two"`)
		updated.SemanticHash = "semantic-remote-rebase-updated"
		_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{updated},
		})
		require.NoError(err)
		after, err := st.PersonDisplayNameRevision()
		require.NoError(err)
		require.Equal(before+1, after)
	})

	t.Run("retirement", func(t *testing.T) {
		require := require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		href := book.CanonicalURL + "retire.vcf"
		input := carddavfixture.RemoteResource(href, "remote-retire", "Alice Retired", "retire@example.test", `"one"`)
		_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
		})
		require.NoError(err)
		resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
		require.NoError(err)
		require.NotNil(resource.PersonID)
		participantID, err := st.EnsureParticipantByIdentifier("email", input.Emails[0], input.DisplayName)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(
			`INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`),
			*resource.PersonID, participantID)
		require.NoError(err)
		before, err := st.PersonDisplayNameRevision()
		require.NoError(err)

		_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
			BaseURL: "https://contacts-new.example/dav", Username: "alice",
			PrincipalURL: "https://contacts-new.example/principal/alice/",
			HomeURL:      "https://contacts-new.example/books/alice/",
		})
		require.NoError(err)
		after, err := st.PersonDisplayNameRevision()
		require.NoError(err)
		require.Equal(before+1, after)
	})
}

func TestCardDAVApplyDoesNotRebaseOnETagOnlyOrUserOwnedState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	href := book.CanonicalURL + "alice.vcf"
	initial := carddavfixture.RemoteResource(href, "remote-alice", "Alice Initial", "initial@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	personID := *mapping.PersonID
	before, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)

	etagOnly := initial
	etagOnly.RemoteETag = `"two"`
	etagOnly.RemoteBody = append([]byte(nil), initial.RemoteBody...)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{etagOnly},
	})
	require.NoError(err)
	afterETag, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(before.Revision, afterETag.Revision, "ETag churn must not rewrite the person projection")

	var noteID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO daily_note_entries (local_date, ordinal, body)
		VALUES ('2026-08-19', 1, 'synthetic note') RETURNING id`).Scan(&noteID))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO daily_note_entry_persons (entry_id, person_id) VALUES (?, ?)`), noteID, personID)
	require.NoError(err)
	remoteEdit := carddavfixture.RemoteResource(href, "remote-alice", "Alice Remote", "remote@example.test", `"three"`)
	remoteEdit.SemanticHash = "semantic-remote-alice-updated"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 2, Upserts: []carddavrecord.RemoteResource{remoteEdit},
	})
	require.NoError(err)
	afterUserState, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NotNil(afterUserState.DisplayName)
	assert.Equal("Alice Initial", *afterUserState.DisplayName)
	var links int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM daily_note_entry_persons
		WHERE entry_id = ? AND person_id = ?`), noteID, personID).Scan(&links))
	assert.Equal(1, links)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", href)
	require.NoError(err)
	assert.Equal(remoteEdit.RemoteBody, envelope.StoredBody,
		"the lossless remote ledger still advances while user-owned state blocks projection rebasing")
}

func TestCardDAVETagRefreshPreservesLocallyDeletedMapping(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
		"local-deleted-mapping").Scan(&personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "deleted@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"deleted.vcf", "remote-deleted", "Deleted", "deleted@example.test", `"one"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), personID, person.Revision))

	deleted, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Equal(carddavrecord.MappingMapped, deleted.MappingStatus)
	assert.Nil(deleted.PersonID)
	input.RemoteETag = `"two"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)

	refreshed, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Equal(`"two"`, refreshed.RemoteETag)
	assert.Equal(carddavrecord.MappingMapped, refreshed.MappingStatus)
	assert.Nil(refreshed.PersonID)
	var people int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM persons`).Scan(&people))
	assert.Zero(people, "an ETag-only refresh must not recreate the locally deleted contact")
}

func TestCardDAVApplyBindsExactCanonicalUIDBeforeContactPoints(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid) VALUES ('remote-alice') RETURNING id`).Scan(&personID))
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Remote Name", "new@example.test", `"one"`)

	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(personID, *resource.PersonID)
	assert.Equal(carddavrecord.GovernanceLocal, resource.Governance)
}

func TestCardDAVApplyNeverRebasesLocalGovernedProjection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name)
		VALUES ('remote-alice', 'Local Name') RETURNING id`).Scan(&personID))
	href := book.CanonicalURL + "alice.vcf"
	initial := carddavfixture.RemoteResource(href, "remote-alice", "Remote Initial", "initial@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{initial},
	})
	require.NoError(err)
	updated := carddavfixture.RemoteResource(href, "remote-alice", "Remote Updated", "updated@example.test", `"two"`)
	updated.SemanticHash = "semantic-remote-alice-updated"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{updated},
	})
	require.NoError(err)

	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NotNil(person.DisplayName)
	assert.Equal("Local Name", *person.DisplayName)
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	assert.Empty(names)
	points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
	require.NoError(err)
	assert.Empty(points)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	assert.Equal(carddavrecord.GovernanceLocal, mapping.Governance)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", href)
	require.NoError(err)
	assert.Equal(updated.RemoteBody, envelope.StoredBody)
	baseline := mapping.LocalHash
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Unpublished Local Label"))
	require.NoError(err)
	updated.RemoteETag = `"metadata-only"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 2, Upserts: []carddavrecord.RemoteResource{updated},
	})
	require.NoError(err)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(baseline, mapping.LocalHash)
	assert.NotEqual(snapshot.Fingerprint, mapping.LocalHash)
}

func TestCardDAVEmailBindingStoresLocalCanonicalUIDInEnvelope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid) VALUES ('local-person-uid') RETURNING id`).Scan(&personID))
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-card-uid", "Remote Name", "alice@example.test", `"one"`)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", input.Href)
	require.NoError(err)
	assert.Equal(personID, envelope.PersonID)
	assert.Equal("local-person-uid", envelope.CanonicalPersonUID)
}

func TestCardDAVLookupOnlyResourceRetainsBytesWithoutCreatingPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books
		SET is_write_target = FALSE, is_subscribed = FALSE, is_lookup_source = TRUE
		WHERE id = ?`), book.ID)
	require.NoError(err)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"directory.vcf", "directory-entry", "Directory Entry", "directory@example.test", `"one"`)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Nil(resource.PersonID)
	assert.Equal(carddavrecord.MappingUnbound, resource.MappingStatus)
	assert.Equal(input.RemoteBody, resource.RemoteBody)
	people, err := st.ListPersonsContext(t.Context())
	require.NoError(err)
	assert.Empty(people)
}

func TestCardDAVAmbiguousContactMatchCreatesReviewCandidateWithoutMerging(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	personIDs := make([]int64, 2)
	for index := range personIDs {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
			"local-uid-"+string(rune('a'+index))).Scan(&personIDs[index]))
		_, err := st.AddPersonContactPointContext(t.Context(), personIDs[index], store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	input := carddavfixture.RemoteResource(book.CanonicalURL+"shared.vcf", "remote-shared", "Shared", "shared@example.test", `"one"`)

	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Nil(resource.PersonID)
	assert.Equal(carddavrecord.MappingAmbiguous, resource.MappingStatus)

	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), []store.IdentityMatchState{store.IdentityMatchStateConflict}, 10, 0)
	require.NoError(err)
	require.Len(candidates, 2)
	for _, candidate := range candidates {
		assert.Equal(store.IdentityMatchCardDAVResource, candidate.LeftKind)
		assert.Equal(resource.ID, candidate.LeftID)
		assert.Equal(store.IdentityMatchPerson, candidate.RightKind)
	}
}

func TestCardDAVCandidateAcceptanceBindsPersonAndPreservesReviewedDecisions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books
		SET is_write_target = FALSE WHERE id = ?`), book.ID)
	require.NoError(err)
	personIDs := make([]int64, 2)
	for index := range personIDs {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
			"local-uid-"+string(rune('a'+index))).Scan(&personIDs[index]))
		_, err := st.AddPersonContactPointContext(t.Context(), personIDs[index], store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	input := carddavfixture.RemoteResource(book.CanonicalURL+"shared.vcf", "remote-shared", "Shared", "shared@example.test", `"one"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(),
		[]store.IdentityMatchState{store.IdentityMatchStateConflict}, 10, 0)
	require.NoError(err)
	require.Len(candidates, 2)

	_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidates[0].ID, "system", nil)
	require.ErrorIs(err, store.ErrIdentityMatchNotAcceptable)
	accepted, _, err := st.AcceptIdentityMatchCandidateContext(t.Context(), candidates[0].ID, "user", nil)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateAccepted, accepted.State)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(candidates[0].RightID, *resource.PersonID)
	assert.Equal(carddavrecord.MappingMapped, resource.MappingStatus)
	assert.Equal(carddavrecord.GovernanceLocal, resource.Governance)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", input.Href)
	require.NoError(err)
	assert.Equal(candidates[0].RightID, envelope.PersonID)

	refreshed := input
	refreshed.RemoteETag = `"two"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{refreshed},
	})
	require.NoError(err)
	reviewed, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	require.Len(reviewed, 2)
	states := map[int64]store.IdentityMatchState{}
	for _, candidate := range reviewed {
		states[candidate.ID] = candidate.State
	}
	assert.Equal(store.IdentityMatchStateAccepted, states[candidates[0].ID])
	assert.Equal(store.IdentityMatchStateRejected, states[candidates[1].ID])

	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{
		IsLookupSource: true,
	}, nil))
	demoted, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Nil(demoted.PersonID)
	for _, candidate := range candidates {
		kept, getErr := st.GetIdentityMatchCandidateContext(t.Context(), candidate.ID)
		require.NoError(getErr)
		assert.Equal(states[candidate.ID], kept.State)
	}

	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{
		IsSubscribed: true, IsLookupSource: true,
	}, nil))
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true,
		CompletesFullReconcile: true, Upserts: []carddavrecord.RemoteResource{refreshed},
	})
	require.NoError(err)
	rebound, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(rebound.PersonID)
	assert.Equal(candidates[0].RightID, *rebound.PersonID,
		"full reconciliation must honor the reviewed acceptance")
}

func TestCardDAVReconciliationPreservesRejectedCandidate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	for index := range 2 {
		var personID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
			"local-uid-"+string(rune('a'+index))).Scan(&personID))
		_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	input := carddavfixture.RemoteResource(book.CanonicalURL+"shared.vcf", "remote-shared", "Shared", "shared@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	require.Len(candidates, 2)
	rejected, err := st.DecideIdentityMatchCandidateContext(t.Context(), candidates[0].ID,
		store.IdentityMatchStateRejected, "user", nil)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateRejected, rejected.State)
	otherPersonID := candidates[1].RightID
	person, err := st.GetPersonContext(t.Context(), otherPersonID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), otherPersonID, person.Revision))

	input.RemoteETag = `"two"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	refreshed, err := st.GetIdentityMatchCandidateContext(t.Context(), rejected.ID)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateRejected, refreshed.State)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.NotEqual(rejected.RightID, *resource.PersonID,
		"a reviewed rejection must remain excluded when it becomes the sole local match")
	assert.Equal(carddavrecord.GovernanceRemote, resource.Governance)
	candidates, err = st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	assert.Len(candidates, 1)
}

func TestCardDAVResourceRefreshReconcilesAmbiguousCandidatesToUniqueMatch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	personIDs := make([]int64, 2)
	for index := range personIDs {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
			"local-uid-"+string(rune('a'+index))).Scan(&personIDs[index]))
		_, err := st.AddPersonContactPointContext(t.Context(), personIDs[index], store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	_, err := st.AddPersonContactPointContext(t.Context(), personIDs[0], store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "unique@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	href := book.CanonicalURL + "shared.vcf"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{
			carddavfixture.RemoteResource(href, "remote-shared", "Shared", "shared@example.test", `"one"`),
		},
	})
	require.NoError(err)
	before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	participantID, err := st.EnsureParticipantByIdentifier("example", "shared", "Shared")
	require.NoError(err)
	manualCandidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchCardDAVResource, LeftID: before.ID,
		RightKind: store.IdentityMatchParticipant, RightID: participantID,
		Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate,
		Source: store.ProvenanceSystem,
	})
	require.NoError(err)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{
			carddavfixture.RemoteResource(href, "remote-shared", "Shared", "unique@example.test", `"two"`),
		},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(personIDs[0], *resource.PersonID)
	assert.Equal(carddavrecord.MappingMapped, resource.MappingStatus)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(manualCandidate.ID, candidates[0].ID)
	assert.Equal(store.ProvenanceSystem, candidates[0].Source)
}

func TestCardDAVResourceRefreshReplacesThenRemovesAmbiguousCandidates(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	personIDs := make([]int64, 4)
	for index := range personIDs {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`),
			"local-uid-"+string(rune('a'+index))).Scan(&personIDs[index]))
		email := "shared@example.test"
		if index >= 2 {
			email = "different@example.test"
		}
		_, err := st.AddPersonContactPointContext(t.Context(), personIDs[index], store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: email,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	href := book.CanonicalURL + "shared.vcf"
	for revision, input := range []carddavrecord.RemoteResource{
		carddavfixture.RemoteResource(href, "remote-shared", "Shared", "shared@example.test", `"one"`),
		carddavfixture.RemoteResource(href, "remote-shared", "Shared", "different@example.test", `"two"`),
	} {
		_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: book.SyncRevision + int64(revision), Upserts: []carddavrecord.RemoteResource{input},
		})
		require.NoError(err)
	}
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	require.Len(candidates, 2)
	assert.ElementsMatch([]int64{personIDs[2], personIDs[3]},
		[]int64{candidates[0].RightID, candidates[1].RightID})

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 2, Upserts: []carddavrecord.RemoteResource{
			carddavfixture.RemoteResource(href, "remote-shared", "Shared", "none@example.test", `"three"`),
		},
	})
	require.NoError(err)
	candidates, err = st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	assert.Empty(candidates)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(carddavrecord.GovernanceRemote, resource.Governance)
}

func TestCardDAVApplyFenceRollsBackWholePlan(t *testing.T) {
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`)

	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, ReplaceAll: true, NextSyncToken: "must-not-land",
		Upserts: []carddavrecord.RemoteResource{input},
	})
	require.ErrorIs(err, carddavrecord.ErrStalePlan)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	books, listErr := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(listErr)
	assert.Empty(t, books[0].SyncToken)
}

func publishCardDAVResource(t *testing.T, st *store.Store, book carddavrecord.AddressBook, input carddavrecord.RemoteResource) carddavrecord.RemoteResource {
	t.Helper()
	require := require.New(t)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	snapshot, err := st.LoadCardDAVPersonSnapshotContext(t.Context(), *mapping.PersonID, book.ID, "")
	require.NoError(err)
	sourceRef := fmt.Sprintf("carddav:%d", book.ID)
	envelope, err := st.GetVCardResourceEnvelopeContext(t.Context(), sourceRef, input.Href)
	require.NoError(err)
	projected, err := vcardmap.ProjectPersonEnvelope(*snapshot, envelope.ResourceEnvelope)
	require.NoError(err)
	metadata, err := vcard.MarshalResourceMetadata(projected)
	require.NoError(err)
	pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: *mapping.PersonID, Desired: true, AddressBookID: book.ID, Href: input.Href,
		OutgoingBody: projected.StoredBody, OutgoingEnvelopeMetadata: metadata,
		OutgoingSemanticHash: "published", LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	input.RemoteBody, input.SemanticHash, input.RemoteETag = projected.StoredBody, "published", `"published"`
	require.NoError(st.CommitCardDAVPublicationContext(t.Context(), store.CardDAVCanonicalMutation{Publication: *pending, Remote: input}))

	return input
}

func TestCardDAVApplyMissingOwnerConflictCaptureRollsBackWholePlan(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	ordinary := carddavfixture.RemoteResource(book.CanonicalURL+"ordinary.vcf", "00000000-0000-4000-8000-000000000001", "Ordinary", "source@example.test", `"one"`)
	protected := carddavfixture.RemoteResource(book.CanonicalURL+"protected.vcf", "00000000-0000-4000-8000-000000000002", "Protected", "import@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, NextSyncToken: "before",
		Upserts: []carddavrecord.RemoteResource{ordinary, protected},
	})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, protected.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	_, err = st.AddPersonContactPointContext(t.Context(), *mapping.PersonID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	protected = publishCardDAVResource(t, st, book, protected)

	resources := make([]*carddavrecord.Resource, 0, 2)
	snapshots := make([]*store.PersonVCardSnapshot, 0, 2)
	for _, input := range []carddavrecord.RemoteResource{ordinary, protected} {
		resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
		require.NoError(err)
		resources = append(resources, resource)
		native, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
		require.NoError(err)
		require.Equal(native.Fingerprint, resource.LocalHash)
		snapshots = append(snapshots, native)
	}
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	beforeBook := books[0]
	ordinary = carddavfixture.RemoteResource(ordinary.Href, ordinary.RemoteUID, "Ordinary", "changed@example.test", `"two"`)
	ordinary.SemanticHash = "source-edit"
	protected.RemoteBody = bytes.Replace(protected.RemoteBody, []byte("local@example.test"), []byte("edited@example.test"), 1)
	protected.SemanticHash, protected.RemoteETag = "protected-edit", `"two"`
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: beforeBook.SyncRevision, NextSyncToken: "must-not-land",
		Upserts: []carddavrecord.RemoteResource{ordinary, protected},
	})
	require.ErrorIs(err, carddavrecord.ErrStalePlan)
	for i, before := range resources {
		after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, before.Href)
		require.NoError(err)
		assert.Equal(before, after)
		native, err := st.LoadPersonVCardSnapshotContext(t.Context(), *before.PersonID)
		require.NoError(err)
		assert.Equal(snapshots[i].Fingerprint, native.Fingerprint)
	}
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Equal(beforeBook.SyncToken, books[0].SyncToken)
	assert.Equal(beforeBook.SyncRevision, books[0].SyncRevision)
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Empty(conflicts)
}

func TestCardDAVRemoteChangesIgnoreDeliveryPolicyOwnership(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
	require.NoError(err)
	state, err := st.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{PersonUID: person.VCardUID, Endpoint: "alice@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{
		PersonUID: person.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "approve",
	})
	require.NoError(err)

	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	changed := carddavfixture.RemoteResource(input.Href, "remote-alice", "Alice", "alice-new@example.test", `"two"`)
	changed.SemanticHash = "semantic-remote-alice-changed"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{changed},
	})
	require.NoError(err)
	points, err := st.ListPersonContactPointsContext(t.Context(), person.ID, true)
	require.NoError(err)
	assert.Equal([]string{"alice-new@example.test"}, contactPointValues(points))
}

func TestCardDAVTombstoneDeletesOnlyUntouchedRemoteGovernedPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`)
	protected := carddavfixture.RemoteResource(book.CanonicalURL+"protected.vcf", "remote-protected", "Protected", "protected@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{input, protected},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	protectedResource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, protected.Href)
	require.NoError(err)
	require.NotNil(protectedResource.PersonID)
	protectedPerson, err := st.GetPersonContext(t.Context(), *protectedResource.PersonID)
	require.NoError(err)
	pState, err := st.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{PersonUID: protectedPerson.VCardUID})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{
		PersonUID: protectedPerson.VCardUID, ExpectedRevision: pState.Revision,
		Policy: store.DeliverySendAllowed, ScopeAcknowledgement: store.DeliveryPersonAllRoutes,
		Actor: "owner", Reason: "protect",
	})
	require.NoError(err)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, ReplaceAll: true,
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.ErrorIs(err, store.ErrPersonNotFound)
	_, err = st.GetPersonContext(t.Context(), protectedPerson.ID)
	require.NoError(err, "delivery policy protects person from tombstone deletion")

	// A canonical UID match is locally governed and is only unmapped.
	var curatedID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid) VALUES ('curated-uid') RETURNING id`).Scan(&curatedID))
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	curated := carddavfixture.RemoteResource(book.CanonicalURL+"curated.vcf", "curated-uid", "Curated", "curated@example.test", `"two"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{curated},
	})
	require.NoError(err)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true,
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), curatedID)
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, curated.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)

	// A user edit changes the imported person's projection, so a concurrent
	// remote deletion retains the mapping and records an edit/delete conflict.
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	edited := carddavfixture.RemoteResource(book.CanonicalURL+"edited.vcf", "remote-edited", "Edited", "edited@example.test", `"three"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true, Upserts: []carddavrecord.RemoteResource{edited},
	})
	require.NoError(err)
	editedResource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, edited.Href)
	require.NoError(err)
	require.NotNil(editedResource.PersonID)
	_, err = st.AddPersonContactPointContext(t.Context(), *editedResource.PersonID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "user-edit@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	localSnapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *editedResource.PersonID)
	require.NoError(err)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, ReplaceAll: true,
		Conflicts: []carddavrecord.ConflictCapture{{
			AddressBookID: book.ID, Href: editedResource.Href,
			ExpectedMappingRevision: editedResource.MappingRevision,
			BaseLocalHash:           editedResource.LocalHash, LocalHash: localSnapshot.Fingerprint,
			BaseRemoteHash: editedResource.RemoteSemanticHash,
			BaseRemoteETag: editedResource.RemoteETag,
			LocalBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-edited\r\n" +
				"FN:Edited\r\nEMAIL:user-edit@example.test\r\nEND:VCARD\r\n"),
			RemoteTombstone: true,
		}},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), *editedResource.PersonID)
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, editedResource.Href)
	require.NoError(err)
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(conflicts, 1)
	assert.True(conflicts[0].RemoteTombstone)
}

func TestCardDAVTombstoneDeletesImportedPersonAfterRemoteMappingBeforeLocalDuplicate(t *testing.T) {
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	remote := carddavfixture.RemoteResource(
		book.CanonicalURL+"remote.vcf", "10000000-0000-4000-8000-000000000001", "Shared", "shared@example.test", `"one"`,
	)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(err)
	remoteMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(err)
	require.NotNil(remoteMapping.PersonID)
	personID := *remoteMapping.PersonID
	require.Equal(carddavrecord.GovernanceRemote, remoteMapping.Governance)

	duplicate := carddavfixture.RemoteResource(
		book.CanonicalURL+"duplicate.vcf", remote.RemoteUID, "Shared", "shared@example.test", `"two"`,
	)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{duplicate},
	})
	require.NoError(err)
	duplicateMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, duplicate.Href)
	require.NoError(err)
	require.NotNil(duplicateMapping.PersonID)
	require.Equal(personID, *duplicateMapping.PersonID)
	require.Equal(carddavrecord.GovernanceLocal, duplicateMapping.Governance)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 2, RemovedHrefs: []string{remote.Href},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 3, RemovedHrefs: []string{duplicate.Href},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.ErrorIs(err, store.ErrPersonNotFound)
}

func TestCardDAVTombstoneRetainsPublishedImportedPerson(t *testing.T) {
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	remote := carddavfixture.RemoteResource(
		book.CanonicalURL+"published-import.vcf", "published-import", "Published", "published@example.test", `"one"`,
	)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	publication, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: personID, Desired: true, AddressBookID: book.ID, Href: remote.Href,
		OutgoingBody: remote.RemoteBody, OutgoingSemanticHash: remote.SemanticHash,
		LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	require.True(publication.Noop)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, RemovedHrefs: []string{remote.Href},
	})
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestCardDAVTombstonePreservesPublicationInAnotherBook(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	books := discoverTwoCardDAVBooks(t, st)
	book, target := books[0], books[1]
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), book.AccountID)
	require.NoError(err)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), account.ID)
	require.NoError(err)
	book = books[0]
	remote := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "alice", "Alice", "alice@example.test", `"one"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	href := bindCardDAVResource(t, st, target, personID, "published-alice")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications
		(person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`), personID, target.ID, href)
	require.NoError(err)

	result, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, RemovedHrefs: []string{remote.Href},
	})
	require.NoError(err)
	assert.Equal(t, 1, result.Removed)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.True(t, publication.Desired)
	assert.Equal(t, href, publication.Href)
}

func TestCardDAVTombstoneRetainsImportedProjectionForUserEditedPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"retained.vcf", "remote-retained", "Retained", "retained@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	var noteID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO daily_note_entries (local_date, ordinal, body)
		VALUES ('2026-08-20', 1, 'retain normal tombstone projection') RETURNING id`).Scan(&noteID))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO daily_note_entry_persons (entry_id, person_id) VALUES (?, ?)`), noteID, personID)
	require.NoError(err)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, RemovedHrefs: []string{input.Href},
	})
	require.NoError(err)
	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	require.NotNil(person.DisplayName)
	assert.Equal(input.DisplayName, *person.DisplayName)
	names, err := st.ListPersonNamesContext(t.Context(), personID, true)
	require.NoError(err)
	require.Len(names, 1)
	assert.Equal(input.DisplayName, names[0].OriginalValue)
	points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
	require.NoError(err)
	assert.Equal([]string{input.Emails[0]}, contactPointValues(points))
	var noteLinks int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM daily_note_entry_persons
		WHERE entry_id = ? AND person_id = ?`), noteID, personID).Scan(&noteLinks))
	assert.Equal(1, noteLinks)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestCardDAVTombstoneRetainsTrackedImportedPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"tracked.vcf", "remote-tracked", "Tracked", "tracked@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	tracked, err := st.SetPersonTrackingContext(t.Context(), personID, true)
	require.NoError(err)
	assert.True(tracked.Tracked)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, RemovedHrefs: []string{input.Href},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	retainedTracking, err := st.GetPersonTrackingContext(t.Context(), personID)
	require.NoError(err)
	assert.True(retainedTracking.Tracked)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func contactPointValues(points []store.PersonContactPoint) []string {
	values := make([]string, 0, len(points))
	for _, point := range points {
		values = append(values, point.OriginalValue)
	}
	return values
}

func TestCardDAVTombstoneRemovesIdentityCandidatesReferencingImportedPerson(t *testing.T) {
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	participantID, err := st.EnsureParticipantByIdentifier("example", "alice", "Alice")
	require.NoError(err)
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchPerson, LeftID: personID,
		RightKind: store.IdentityMatchParticipant, RightID: participantID,
		Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate,
		Source: store.ProvenanceSystem,
	})
	require.NoError(err)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, RemovedHrefs: []string{input.Href},
	})
	require.NoError(err)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.ErrorIs(err, store.ErrPersonNotFound)
	_, err = st.GetIdentityMatchCandidateContext(t.Context(), candidate.ID)
	require.ErrorIs(err, store.ErrIdentityMatchNotFound)
	var dangling int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM identity_match_candidates
		WHERE (left_kind = 'person' AND left_id = ?)
		   OR (right_kind = 'person' AND right_id = ?)`), personID, personID).Scan(&dangling))
	assert.Zero(t, dangling)
}

func TestCardDAVRelatedRemoteUpdatesUseOneTransactionSnapshot(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%t", reverse), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			inputs := []carddavrecord.RemoteResource{
				carddavfixture.RemoteResource(book.CanonicalURL+"a.vcf", "a", "Alice", "alice@example.test", `"one"`),
				carddavfixture.RemoteResource(book.CanonicalURL+"b.vcf", "b", "Bob", "bob@example.test", `"one"`),
			}
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: inputs})
			require.NoError(err)
			first, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, inputs[0].Href)
			require.NoError(err)
			second, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, inputs[1].Href)
			require.NoError(err)
			_, err = st.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{SourcePersonID: *first.PersonID, TargetPersonID: *second.PersonID, TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "test"})
			require.NoError(err)
			for i := range inputs {
				inputs[i] = publishCardDAVResource(t, st, book, inputs[i])
			}
			inputs[0].RemoteBody = bytes.Replace(inputs[0].RemoteBody, []byte("FN:Alice"), []byte("FN:Alicia"), 1)
			inputs[0].DisplayName, inputs[0].SemanticHash, inputs[0].RemoteETag = "Alicia", "renamed", `"two"`
			inputs[1].RemoteBody = bytes.Replace(inputs[1].RemoteBody, []byte("bob@example.test"), []byte("changed@example.test"), 1)
			inputs[1].Emails, inputs[1].SemanticHash, inputs[1].RemoteETag = []string{"changed@example.test"}, "email-edit", `"two"`
			if reverse {
				inputs[0], inputs[1] = inputs[1], inputs[0]
			}
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision, Upserts: inputs, NextSyncToken: "after"})
			require.NoError(err)
			for _, input := range inputs {
				resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
				require.NoError(err)
				snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
				require.NoError(err)
				assert.Equal(snapshot.Fingerprint, resource.LocalHash)
			}
			person, err := st.GetPersonContext(t.Context(), *first.PersonID)
			require.NoError(err)
			assert.Equal(new("Alicia"), person.DisplayName)
			points, err := st.ListPersonContactPointsContext(t.Context(), *second.PersonID, true)
			require.NoError(err)
			require.Len(points, 1)
			assert.Equal("changed@example.test", points[0].OriginalValue)
		})
	}
}

func TestCardDAVDisplayNameOwnershipUpgrade(t *testing.T) {
	for _, local := range []string{"untouched", "published", "renamed", "cleared", "same-text", "ambiguous"} {
		t.Run(local, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			input := carddavfixture.RemoteResource(book.CanonicalURL+"person.vcf", "person", "Alice", "alice@example.test", `"one"`)
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input}})
			require.NoError(err)
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
			require.NoError(err)
			assert.True(resource.OwnsDisplayName)
			if local == "published" {
				input = publishCardDAVResource(t, st, book, input)
			}
			if local != "untouched" && local != "published" {
				person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
				require.NoError(err)
				label := new("Alice")
				if local == "renamed" {
					label = new("Local")
				}
				if local == "cleared" {
					label = nil
				}
				_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, label)
				require.NoError(err)
				resource, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
				require.NoError(err)
				assert.False(resource.OwnsDisplayName)
			}
			if local == "ambiguous" {
				_, err = st.AddPersonNameContext(t.Context(), *resource.PersonID, store.PersonNameInput{
					NameKind: store.PersonNameFormatted, Formatted: new("Other"), OriginalValue: "Other",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceCardDAVImport, SourceRef: new(fmt.Sprintf("carddav:%d", book.ID)), SourceResourceUID: new(input.Href)},
				})
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET person_revision_at_bind = (SELECT revision FROM persons WHERE id = ?) WHERE id = ?`), *resource.PersonID, resource.ID)
				require.NoError(err)
			}

			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM applied_migrations WHERE name = ?`), "carddav_display_name_ownership_v1")
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_resources DROP COLUMN owns_display_name`)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value = '1' WHERE key = 'schema_version'`)
			require.NoError(err)
			require.NoError(st.InitSchema())
			resource, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
			require.NoError(err)
			assert.Equal(local == "untouched" || local == "published", resource.OwnsDisplayName)
			require.NoError(st.InitSchema())
			resource, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
			require.NoError(err)
			assert.Equal(local == "untouched" || local == "published", resource.OwnsDisplayName)
			if local == "published" {
				input.RemoteBody = bytes.Replace(input.RemoteBody, []byte("FN:Alice"), []byte("FN:Alicia"), 1)
				input.DisplayName, input.SemanticHash, input.RemoteETag = "Alicia", "renamed", `"two"`
				books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
				require.NoError(err)
				_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision, Upserts: []carddavrecord.RemoteResource{input}})
				require.NoError(err)
				person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
				require.NoError(err)
				assert.Equal(new("Alicia"), person.DisplayName)
			}
		})
	}
}

func TestCardDAVMergedCardBaselines(t *testing.T) {
	for _, action := range []string{"chat handles", "remote update", "move", "split", "published split", "local edit", "unresolved conflict", "pending publication"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			books := discoverTwoCardDAVBooks(t, st)
			book, other := books[0], books[1]
			account, err := carddavrepo.New(st.Core()).GetAccountByID(ctx, book.AccountID)
			require.NoError(t, err)
			require.NoError(t, st.SetCardDAVBookRolesContext(ctx, other.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
			require.NoError(t, st.SetCardDAVBookRolesContext(ctx, book.ID, store.CardDAVBookRoles{IsSubscribed: true, IsWriteTarget: true, ChatHandles: new(action == "chat handles")}, nil))
			work := carddavfixture.RemoteResource(book.CanonicalURL+"work.vcf", "work", "Zoe Ng", "work@example.test", "one")
			home := carddavfixture.RemoteResource(other.CanonicalURL+"home.vcf", "home", "Zoe Ng", "home@example.test", "one")
			pid, err := st.EnsureParticipant("home@example.test", "Zoe Ng", "example.test")
			require.NoError(t, err)
			if action == "chat handles" {
				storetest.ObservedChatUsername(t, st, pid, "telegram", "zoeng")
			}
			carddavfixture.ApplyParticipantBindingCards(t, st, *account, book, work)
			carddavfixture.ApplyParticipantBindingCards(t, st, *account, other, home)
			left := carddavfixture.BindingCardPerson(t, st, book, work.Href)
			right := carddavfixture.BindingCardPerson(t, st, other, home.Href)
			if action == "local edit" {
				right, err = st.UpdatePersonDisplayNameContext(ctx, right.ID, right.Revision, new("Local name"))
				require.NoError(t, err)
			}
			merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
				SurvivorID: left.ID, AbsorbedID: right.ID, ExpectedSurvivorRevision: left.Revision, ExpectedAbsorbedRevision: right.Revision,
				IdempotencyKey: "merge", Actor: "test",
			})
			require.NoError(t, err)
			check := func(book carddavrecord.AddressBook, card carddavrecord.RemoteResource, wantConflict bool) {
				t.Helper()
				card.SemanticHash += "-next"
				conflict, err := st.CardDAVRemoteUpdateNeedsConflictContext(ctx, book.ID, card.Href, card)
				require.NoError(t, err)
				assert.Equal(t, wantConflict, conflict, card.Href)
			}
			check(book, work, false)
			check(other, home, action == "local edit")
			switch action {
			case "remote update", "chat handles":
				work = publishCardDAVResource(t, st, book, work)
				work.RemoteBody = bytes.ReplaceAll(work.RemoteBody, []byte("work@example.test"), []byte("new@example.test"))
				work.Emails, work.SemanticHash, work.RemoteETag = []string{"new@example.test"}, "changed", "two"
				before, err := st.LoadPersonVCardSnapshotContext(ctx, left.ID)
				require.NoError(t, err)
				carddavfixture.ApplyParticipantBindingCards(t, st, *account, book, work)
				after, err := st.LoadPersonVCardSnapshotContext(ctx, left.ID)
				require.NoError(t, err)
				require.NotEqual(t, before.Fingerprint, after.Fingerprint)
				check(other, home, false)
				if action == "chat handles" {
					require.Contains(t, string(work.RemoteBody), "zoeng")
					check(book, work, false)
					home.RemoteBody = bytes.ReplaceAll(home.RemoteBody, []byte("home@example.test"), []byte("other@example.test"))
					home.Emails, home.SemanticHash, home.RemoteETag = []string{"other@example.test"}, "changed", "two"
					carddavfixture.ApplyParticipantBindingCards(t, st, *account, other, home)
					check(book, work, false)
					person := carddavfixture.BindingCardPerson(t, st, book, work.Href)
					_, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, new("Local name"))
					require.NoError(t, err)
					check(book, work, true)
				}
			case "move", "unresolved conflict", "pending publication":
				beforeMove, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, work.Href)
				require.NoError(t, err)
				switch action {
				case "unresolved conflict":
					_, err = st.RecordCardDAVConflictContext(ctx, carddavfixture.ConflictCapture(beforeMove))
					require.NoError(t, err)
				case "pending publication":
					pending, err := st.PrepareCardDAVPublicationContext(ctx, store.CardDAVPublicationPlan{
						PersonID: left.ID, Desired: true, AddressBookID: book.ID, Href: work.Href,
						OutgoingBody:         bytes.ReplaceAll(work.RemoteBody, []byte("Zoe Ng"), []byte("Zoe")),
						OutgoingSemanticHash: "pending", LocalHash: beforeMove.LocalHash,
					})
					require.NoError(t, err)
					require.NotEmpty(t, pending.PendingOperation)
				}
				home.PreviousHref, home.Href = home.Href, other.CanonicalURL+"moved.vcf"
				carddavfixture.ApplyParticipantBindingCards(t, st, *account, other, home)
				if action != "move" {
					afterMove, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, work.Href)
					require.NoError(t, err)
					require.NotEqual(t, beforeMove.LocalHash, storetest.MustPersonSnapshot(t, st, left.ID).Fingerprint)
					assert.Equal(t, beforeMove.LocalHash, afterMove.LocalHash)
					return
				}
				check(book, work, false)
			case "split", "published split":
				if action == "published split" {
					require.NoError(t, st.SetCardDAVBookRolesContext(ctx, other.ID, store.CardDAVBookRoles{IsSubscribed: true, IsWriteTarget: true}, nil))
					home = publishCardDAVResource(t, st, other, home)
				}
				_, err = st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
					SourcePersonID: left.ID, MergeID: merged.Merge.ID, ParticipantIDs: right.ParticipantIDs,
					ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "split", Actor: "test",
				})
				require.NoError(t, err)
				check(book, work, false)
				check(other, home, action == "published split")
			}
		})
	}
}

func TestCardDAVPublishedCardAfterOtherAccountMove(t *testing.T) {
	ctx := t.Context()
	st, account, home := storetest.NewCardDAVStore(t)
	work := discoverTwoCardDAVBooks(t, st)[0]
	other, err := carddavrepo.New(st.Core()).GetAccountByID(ctx, work.AccountID)
	require.NoError(t, err)
	require.NotEqual(t, account.ID, other.ID)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, home.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, work.ID, store.CardDAVBookRoles{IsSubscribed: true, IsWriteTarget: true}, nil))
	moved := carddavfixture.RemoteResource(home.CanonicalURL+"home.vcf", "home", "Zoe Ng", "home@example.test", "one")
	card := carddavfixture.RemoteResource(work.CanonicalURL+"work.vcf", "work", "Zoe Ng", "work@example.test", "one")
	carddavfixture.ApplyParticipantBindingCards(t, st, account, home, moved)
	carddavfixture.ApplyParticipantBindingCards(t, st, *other, work, card)
	left := carddavfixture.BindingCardPerson(t, st, work, card.Href)
	right := carddavfixture.BindingCardPerson(t, st, home, moved.Href)
	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: left.ID, AbsorbedID: right.ID, ExpectedSurvivorRevision: left.Revision, ExpectedAbsorbedRevision: right.Revision,
		IdempotencyKey: "merge", Actor: "test",
	})
	require.NoError(t, err)
	card = publishCardDAVResource(t, st, work, card)
	moved.PreviousHref, moved.Href = moved.Href, home.CanonicalURL+"moved.vcf"
	carddavfixture.ApplyParticipantBindingCards(t, st, account, home, moved)
	card.SemanticHash += "-next"
	conflict, err := st.CardDAVRemoteUpdateNeedsConflictContext(ctx, work.ID, card.Href, card)
	require.NoError(t, err)
	assert.False(t, conflict)
}
