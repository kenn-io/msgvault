package carddavtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/vcard"
)

func TestPublicationVersionUsesV4OnlyWhenItIsTheOnlyAdvertisedVersion(t *testing.T) {
	t.Parallel()
	assert.Equal(t, vcard.Version30, carddavrecord.AddressBook{}.PublicationVersion(""))
	assert.Equal(t, vcard.Version30, carddavrecord.AddressBook{SupportedVCardVersions: []string{"3.0", "4.0"}}.PublicationVersion(""))
	assert.Equal(t, vcard.Version40, carddavrecord.AddressBook{SupportedVCardVersions: []string{"4.0"}}.PublicationVersion(""))
}

func TestCardDAVPublicationStateSourceDoesNotCopyMutationEvidence(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name)
		VALUES ('safe-source-person', 'Safe Source Person') RETURNING id`).Scan(&personID))
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	privateMarker := "private-mutation-evidence"
	_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: personID, Desired: true, AddressBookID: book.ID,
		Href:                 book.CanonicalURL + "safe-source-person.vcf",
		OutgoingBody:         []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:" + privateMarker + "\r\nEND:VCARD\r\n"),
		OutgoingSemanticHash: privateMarker, LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)

	source, err := st.GetCardDAVPublicationStateSourceContext(t.Context(), personID)
	require.NoError(err)
	encoded, err := json.Marshal(source) //nolint:musttag // Marshal the internal projection to prove private fields are absent.
	require.NoError(err)
	assert.NotContains(string(encoded), privateMarker)
	assert.NotContains(string(encoded), "OutgoingBody")
}

func TestCardDAVPublicationPreparePersistsExactCreateIntent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	var personID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name)
		VALUES ('local-person', 'Local Person') RETURNING id`).Scan(&personID))
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	body := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:local-person\r\nFN:Local Person\r\nEND:VCARD\r\n")

	prepared, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: personID, Desired: true, AddressBookID: book.ID,
		Href: book.CanonicalURL + "local-person.vcf", OutgoingBody: body,
		OutgoingSemanticHash: "semantic", LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	assert.Equal(carddavrecord.MutationCreate, prepared.PendingOperation)
	assert.Equal(account.ConnectionGeneration, prepared.ConnectionGeneration)
	assert.Equal(book.SyncRevision, prepared.BookSyncRevision)
	assert.Equal(body, prepared.OutgoingBody)
	assert.True(prepared.Desired)
}

func TestDeletePersonRejectsCardDAVPublicationState(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			remote := carddavfixture.RemoteResource(book.CanonicalURL+"published.vcf", "published", "Published",
				"published@example.test", `"one"`)
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
				SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
			})
			require.NoError(err)
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
			require.NoError(err)
			semanticHash := remote.SemanticHash
			if pending {
				semanticHash += "-changed"
			}
			publication, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
				PersonID: *resource.PersonID, Desired: true, AddressBookID: book.ID, Href: remote.Href,
				OutgoingBody: remote.RemoteBody, OutgoingSemanticHash: semanticHash,
				LocalHash: snapshot.Fingerprint,
			})
			require.NoError(err)
			assert.Equal(pending, publication.PendingOperation != "")

			person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
			require.NoError(err)
			err = st.DeletePersonContext(t.Context(), person.ID, person.Revision)
			require.ErrorIs(err, store.ErrPersonCardDAVPublished)
			_, err = st.GetPersonContext(t.Context(), person.ID)
			require.NoError(err)
			_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), person.ID)
			require.NoError(err)
		})
	}
}

func TestCardDAVPublicationPrepareNoopsWhenMappedSemanticHashMatches(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"same.vcf", "same", "Same", "same@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
	require.NoError(err)

	prepared, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: *resource.PersonID, Desired: true, AddressBookID: book.ID, Href: input.Href,
		OutgoingBody: input.RemoteBody, OutgoingSemanticHash: input.SemanticHash,
		LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	assert.True(prepared.Noop)
	assert.Empty(prepared.PendingOperation)
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Equal(resource.MappingRevision, after.MappingRevision)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), *resource.PersonID)
	require.NoError(err)
	assert.True(publication.Desired)
	assert.Empty(publication.PendingOperation)
}

func TestCardDAVPublicationCommitMarksExistingLocalResourceByOrderingEvidence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	remote := carddavfixture.RemoteResource(book.CanonicalURL+"published.vcf", "published", "Published",
		"published@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(err)
	require.False(resource.LocallyPublished)
	require.NotNil(resource.PersonID)

	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
	require.NoError(err)
	updatedBody := bytes.Replace(remote.RemoteBody, []byte("END:VCARD"), []byte("NOTE:Local edit\r\nEND:VCARD"), 1)
	updatedHash := remote.SemanticHash + "-updated"
	pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: *resource.PersonID, Desired: true, AddressBookID: book.ID, Href: remote.Href,
		OutgoingBody: updatedBody, OutgoingSemanticHash: updatedHash, LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	require.Equal(carddavrecord.MutationUpdate, pending.PendingOperation)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_publications SET created_at = ? WHERE person_id = ?`),
		"2020-01-01 00:00:00", *resource.PersonID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET created_at = ? WHERE id = ?`),
		"2020-01-02 00:00:00", resource.ID)
	require.NoError(err)
	updated := remote
	updated.RemoteETag, updated.RemoteBody, updated.SemanticHash = `"two"`, updatedBody, updatedHash
	require.NoError(st.CommitCardDAVPublicationContext(t.Context(), store.CardDAVCanonicalMutation{
		Publication: *pending, Remote: updated,
	}))

	resource, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(err)
	assert.True(resource.LocallyPublished)
}

func TestCardDAVPublicationRejectsAmbiguousMappedResource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	first := carddavfixture.RemoteResource(book.CanonicalURL+"first.vcf", "10000000-0000-4000-8000-000000000001", "Duplicate",
		"duplicate@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{first},
	})
	require.NoError(err)
	firstResource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, first.Href)
	require.NoError(err)
	require.NotNil(firstResource.PersonID)
	second := carddavfixture.RemoteResource(book.CanonicalURL+"second.vcf", first.RemoteUID, "Duplicate",
		"duplicate@example.test", `"two"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision + 1, Upserts: []carddavrecord.RemoteResource{second},
	})
	require.NoError(err)
	secondResource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, second.Href)
	require.NoError(err)
	require.NotNil(secondResource.PersonID)
	assert.Equal(*firstResource.PersonID, *secondResource.PersonID)

	_, err = carddavrepo.New(st.Core()).GetResourceForPerson(t.Context(), book.ID, *firstResource.PersonID)
	require.ErrorIs(err, carddavrecord.ErrResourceAmbiguous)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *firstResource.PersonID)
	require.NoError(err)
	_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: *firstResource.PersonID, Desired: true, AddressBookID: book.ID,
		Href: first.Href, OutgoingBody: first.RemoteBody,
		OutgoingSemanticHash: "updated", LocalHash: snapshot.Fingerprint,
	})
	require.ErrorIs(err, carddavrecord.ErrResourceAmbiguous)
}

func TestCardDAVPublicationThrottleRollbackRestoresMappedRevisionAndPreservesLongestGate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book := storetest.NewCardDAVStore(t)
	input := carddavfixture.RemoteResource(book.CanonicalURL+"local-person.vcf", "local-person", "Local Person", "local@example.test", `"one"`)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *resource.PersonID)
	require.NoError(err)
	prepared, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: *resource.PersonID, Desired: true, AddressBookID: book.ID,
		Href: input.Href, OutgoingBody: input.RemoteBody,
		OutgoingSemanticHash: "semantic-update", LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	assert.Equal(resource.MappingRevision+1, prepared.MappingRevision)

	longGate := time.Now().Add(time.Hour).UTC()
	require.NoError(carddavrepo.New(st.Core()).SetRetryAfter(t.Context(), longGate, carddavrecord.DefaultAccountID))
	require.NoError(st.RollbackCardDAVPublicationThrottleContext(t.Context(), prepared, time.Now().Add(time.Minute)))
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	require.NoError(err)
	assert.Equal(resource.MappingRevision, after.MappingRevision)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), *resource.PersonID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
	gate, err := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.NotNil(gate)
	assert.WithinDuration(longGate, *gate, time.Second)
}
