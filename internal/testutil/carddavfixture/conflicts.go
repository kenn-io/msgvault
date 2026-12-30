package carddavfixture

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vcard"
	"go.kenn.io/msgvault/internal/vcardmap"
)

func ApprovedStandaloneConflict(t *testing.T) (*store.Store, *carddavrecord.Conflict) {
	t.Helper()
	return StandaloneConflict(t, true)
}

func StandaloneConflict(t *testing.T, inferred bool) (*store.Store, *carddavrecord.Conflict) {
	t.Helper()
	st, account, book := storetest.NewCardDAVStore(t)
	_, seedErr := st.DB().ExecContext(t.Context(), `INSERT INTO persons(vcard_uid,display_name) VALUES ('standalone','Standalone')`)
	require.NoError(t, seedErr)
	remote := RemoteResource(book.CanonicalURL+"standalone.vcf", "standalone", "Standalone", "", `"base"`)
	remote.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:standalone\r\nFN:Standalone\r\nEND:VCARD\r\n")
	remote.Emails = nil
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote}})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(t, err)
	if inferred {
		_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: *mapping.PersonID, Text: "Approved inference", Source: store.ProvenanceExtraction})
		require.NoError(t, err)
	}
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
	require.NoError(t, err)
	capture := ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	c, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(t, err)
	plan := ConflictApprovalPlan(t, st, c.ID)
	require.NoError(t, st.ApproveCardDAVConflictLocalContext(t.Context(), plan))
	c, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
	require.NoError(t, err)
	return st, c
}

func SeededConflictMapping(
	t *testing.T,
) (*store.Store, carddavrecord.Account, carddavrecord.AddressBook, *carddavrecord.Resource) {
	t.Helper()
	st, account, book := storetest.NewCardDAVStore(t)
	remote := RemoteResource(
		book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`,
	)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, NextSyncToken: "token-1",
		Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(t, err)
	return st, account, book, mapping
}

func ConflictCapture(mapping *carddavrecord.Resource) carddavrecord.ConflictCapture {
	return carddavrecord.ConflictCapture{
		AddressBookID: mapping.AddressBookID,
		Href:          mapping.Href, ExpectedMappingRevision: mapping.MappingRevision,
		BaseLocalHash: mapping.LocalHash, LocalHash: mapping.LocalHash,
		BaseRemoteHash: mapping.RemoteSemanticHash,
		BaseRemoteETag: mapping.RemoteETag, RemoteETag: `"two"`,
		LocalBody:  []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Local\r\nEND:VCARD\r\n"),
		RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Remote\r\nEND:VCARD\r\n"),
	}
}

func SeededTombstoneConflict(
	t *testing.T, mappedPerson bool,
) (*store.Store, carddavrecord.Account, carddavrecord.AddressBook, *carddavrecord.Resource, *carddavrecord.Conflict, carddavrecord.RemoteResource) {
	t.Helper()
	st, account, book, mapping := SeededConflictMapping(t)
	if mappedPerson {
		require.NotNil(t, mapping.PersonID)
		snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
		require.NoError(t, err)
		_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
			PersonID: *mapping.PersonID, Desired: true, AddressBookID: book.ID, Href: mapping.Href,
			OutgoingBody: mapping.RemoteBody, OutgoingSemanticHash: mapping.RemoteSemanticHash,
			LocalHash: snapshot.Fingerprint,
		})
		require.NoError(t, err)
		pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
			PersonID: *mapping.PersonID, Desired: false, AddressBookID: book.ID, Href: mapping.Href,
		})
		require.NoError(t, err)
		mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
		require.NoError(t, err)
		remote := RemoteResource(mapping.Href, "remote-alice", "Alice Remote", "remote@example.test", `"two"`)
		remote.SemanticHash = "semantic-remote-two"
		conflict, err := st.RecordCardDAVPublicationConflictContext(t.Context(), *pending,
			carddavrecord.ConflictCapture{
				AddressBookID: book.ID, Href: mapping.Href,
				ExpectedMappingRevision: mapping.MappingRevision,
				BaseLocalHash:           mapping.LocalHash, LocalHash: pending.LocalHash,
				BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
				RemoteETag: remote.RemoteETag, RemoteBody: remote.RemoteBody,
				LocalTombstone: true,
			})
		require.NoError(t, err)
		mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
		require.NoError(t, err)
		return st, account, book, mapping, conflict, remote
	}

	require.NotNil(t, mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(t, err)
	require.NoError(t, st.DeletePersonContext(t.Context(), person.ID, person.Revision))
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(t, err)
	remote := RemoteResource(mapping.Href, "remote-alice", "Alice Remote", "remote@example.test", `"two"`)
	remote.SemanticHash = "semantic-remote-two"
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: mapping.Href,
		ExpectedMappingRevision: mapping.MappingRevision,
		BaseLocalHash:           mapping.LocalHash, LocalHash: mapping.LocalHash,
		BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
		RemoteETag: remote.RemoteETag, RemoteBody: remote.RemoteBody,
		LocalTombstone: true,
	})
	require.NoError(t, err)
	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(t, err)
	return st, account, book, mapping, conflict, remote
}

func RefreshedTombstonePlan(
	t *testing.T, st *store.Store, account carddavrecord.Account, book carddavrecord.AddressBook,
	mapping *carddavrecord.Resource,
) (carddavrecord.SyncPlan, carddavrecord.RemoteResource) {
	t.Helper()
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(t, err)
	require.Len(t, books, 1)
	latest := RemoteResource(mapping.Href, "remote-alice", "Alice Latest", "latest@example.test", `"latest"`)
	latest.SemanticHash = "semantic-remote-latest"
	return carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, NextSyncToken: "latest-token",
		Upserts: []carddavrecord.RemoteResource{latest},
		Conflicts: []carddavrecord.ConflictCapture{{
			AddressBookID: book.ID, Href: mapping.Href,
			ExpectedMappingRevision: mapping.MappingRevision,
			BaseLocalHash:           mapping.LocalHash, LocalHash: mapping.LocalHash,
			BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
			RemoteETag: latest.RemoteETag, RemoteBody: latest.RemoteBody,
			LocalTombstone: true,
		}},
	}, latest
}

func RetainedRemote(href, etag string, body []byte) carddavrecord.RemoteResource {
	return carddavrecord.RemoteResource{
		Href: href, RemoteUID: "remote-alice", RemoteETag: etag,
		RemoteBody: body, SemanticHash: "retained-remote-hash", DisplayName: "Remote",
	}
}

func InferenceReviewPerson(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name) VALUES ('review-person', 'Review Person') RETURNING id`).Scan(&id))
	return id
}

func RemoteResource(href, uid, name, email, etag string) carddavrecord.RemoteResource {
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:" + name + "\r\nEMAIL:" + email + "\r\nEND:VCARD\r\n")
	return carddavrecord.RemoteResource{
		Href: href, RemoteUID: uid, RemoteETag: etag, RemoteBody: body,
		SemanticHash: "semantic-" + uid, DisplayName: name, Emails: []string{email},
	}
}

func ConflictApprovalPlan(t *testing.T, st *store.Store, id int64) store.CardDAVConflictLocalApprovalPlan {
	t.Helper()
	source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), id)
	require.NoError(t, err)
	envelope, err := vcardmap.ProjectPersonEnvelope(*source.Snapshot, source.Envelope.ResourceEnvelope)
	require.NoError(t, err)
	envelope, err = envelope.PrepareWireRender(vcard.Version30)
	require.NoError(t, err)
	metadata, err := vcard.MarshalResourceMetadata(envelope)
	require.NoError(t, err)
	fence, err := store.CardDAVConflictReviewFence(source, envelope.StoredBody)
	require.NoError(t, err)
	return store.CardDAVConflictLocalApprovalPlan{Fence: fence, Body: envelope.StoredBody, EnvelopeMetadata: metadata, ApprovalToken: ReviewToken(t, fence)}
}

func ApprovedInferenceConflict(t *testing.T) (*store.Store, *carddavrecord.Conflict) {
	t.Helper()
	require := require.New(t)
	st, _, _, mapping := SeededConflictMapping(t)
	_, err := st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: *mapping.PersonID, Text: "Inferred local", Source: store.ProvenanceExtraction})
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	capture := ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	plan := ConflictApprovalPlan(t, st, conflict.ID)
	require.NoError(st.ApproveCardDAVConflictLocalContext(t.Context(), plan))
	conflict, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	return st, conflict
}

func ReviewedCurrentPlan(t *testing.T, st *store.Store, personID int64) store.CardDAVReviewedPublicationPlan {
	t.Helper()
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(t, err)
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:review-person\r\nFN:Review Person\r\nEND:VCARD\r\n")
	plan := store.CardDAVPublicationPlan{PersonID: personID, Desired: true,
		AddressBookID: source.Book.ID, Href: source.Book.CanonicalURL + source.Person.VCardUID + ".vcf",
		OutgoingBody: body, OutgoingSemanticHash: "semantic", LocalHash: source.Snapshot.Fingerprint}
	fence, err := store.CardDAVCurrentReviewFence(source, body, plan.Href)
	require.NoError(t, err)
	return store.CardDAVReviewedPublicationPlan{Publication: plan, Fence: fence, ApprovalToken: ReviewToken(t, fence)}
}

// ReviewToken returns the approval token for fence.
func ReviewToken(t *testing.T, fence store.CardDAVReviewArtifactFence) string {
	t.Helper()
	token, err := store.CardDAVReviewToken(fence)
	require.NoError(t, err)
	return token
}
