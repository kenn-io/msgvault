package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestConflictOwnedIntentReopenPreservesEvidenceAndIdentity(t *testing.T) {
	for _, finish := range []string{"commit", "rollback", "mismatch"} {
		t.Run(finish, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, c := carddavfixture.ApprovedStandaloneConflict(t)
			pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteETag: c.RemoteETag, OutgoingSemanticHash: "approved"})
			require.NoError(err)
			require.True(pending.ConflictOwned)
			persisted, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			require.Contains(string(persisted.LocalMutationIntent), `"version":1`)
			source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), c.ID)
			require.NoError(err)
			// A pull refresh must reject the plan while the operation is ambiguous.
			capture := carddavfixture.ConflictCapture(source.Resource)
			capture.LocalHash = source.Snapshot.Fingerprint
			capture.RemoteETag = `"newer"`
			_, err = st.RecordCardDAVConflictContext(t.Context(), capture)
			require.ErrorIs(err, carddavrecord.ErrPublicationPending)
			retained, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			assert.Equal(persisted.LocalMutationIntent, retained.LocalMutationIntent)
			assert.Equal(persisted.MappingRevision, retained.MappingRevision)
			moved := carddavrecord.RemoteResource{Href: pending.Href + "-moved", PreviousHref: pending.Href, RemoteUID: source.Resource.RemoteUID, RemoteETag: source.Resource.RemoteETag, RemoteBody: source.Resource.RemoteBody, SemanticHash: source.Resource.RemoteSemanticHash}
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: source.Book.ID, ConnectionGeneration: source.ConnectionGeneration, SyncRevision: source.Book.SyncRevision, Upserts: []carddavrecord.RemoteResource{moved}})
			require.ErrorIs(err, carddavrecord.ErrPublicationPending)
			plan := carddavfixture.ConflictApprovalPlan(t, st, c.ID)
			require.ErrorIs(st.ApproveCardDAVConflictLocalContext(t.Context(), plan), store.ErrCardDAVReviewStale)
			person, err := st.GetPersonContext(t.Context(), pending.PersonID)
			require.NoError(err)
			require.ErrorIs(st.DeletePersonContext(t.Context(), person.ID, person.Revision), store.ErrPersonCardDAVPublished)
			var otherID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO persons(vcard_uid,display_name) VALUES ('intent-survivor','Survivor') RETURNING id`).Scan(&otherID))
			other, err := st.GetPersonContext(t.Context(), otherID)
			require.NoError(err)
			merge := store.PersonMergeRequest{SurvivorID: other.ID, AbsorbedID: person.ID, ExpectedSurvivorRevision: other.Revision, ExpectedAbsorbedRevision: person.Revision, Actor: "test", IdempotencyKey: "intent-merge"}
			_, err = st.MergePersonsContext(t.Context(), merge)
			require.ErrorIs(err, store.ErrPersonCardDAVPublished)
			reopened, err := store.Open(store.DBPathForTest(st))
			require.NoError(err)
			t.Cleanup(func() { _ = reopened.Close() })
			require.NoError(reopened.InitSchema())
			c, err = carddavrepo.New(reopened.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			restored, err := c.LocalMutationPublication()
			require.NoError(err)
			assert.Equal(pending, restored)
			_, err = carddavrepo.New(reopened.Core()).GetPublication(t.Context(), person.ID)
			require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
			switch finish {
			case "commit":
				t.Logf("body=%s metadata=%s", pending.OutgoingBody, pending.OutgoingEnvelopeMetadata)
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: person.ID, Text: "Newer inference after intent", Source: store.ProvenanceExtraction})
				require.NoError(err)
				require.NoError(reopened.CommitCardDAVConflictLocalIntentContext(t.Context(), store.CardDAVCanonicalMutation{Publication: *restored, Remote: carddavrecord.RemoteResource{Href: pending.Href, RemoteUID: person.VCardUID, RemoteETag: `"settled"`, RemoteBody: pending.OutgoingBody, SemanticHash: pending.OutgoingSemanticHash}}))
			case "rollback":
				require.NoError(reopened.RollbackCardDAVConflictLocalIntentContext(t.Context(), *restored))
			case "mismatch":
				require.NoError(reopened.ResetCardDAVConflictLocalIntentContext(t.Context(), *restored, carddavrecord.RemoteResource{Href: pending.Href, RemoteETag: `"different"`, RemoteBody: c.RemoteBody, SemanticHash: "different"}, false))
			}
			cleared, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			assert.Empty(cleared.LocalMutationIntent)
			person, err = st.GetPersonContext(t.Context(), person.ID)
			require.NoError(err)
			merge.ExpectedAbsorbedRevision = person.Revision
			if finish == "rollback" {
				require.NoError(st.DeletePersonContext(t.Context(), person.ID, person.Revision))
			} else {
				_, err = st.MergePersonsContext(t.Context(), merge)
				require.NoError(err)
			}
		})
	}
}

func TestConflictOwnedIntentSurvivesLegacyTableUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, c := carddavfixture.ApprovedStandaloneConflict(t)
	pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteETag: c.RemoteETag, OutgoingSemanticHash: "approved"})
	require.NoError(err)
	c, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
	require.NoError(err)
	require.NoError(carddavfixture.RecreateE7CardDAVConflicts(t, st))
	binary := "BLOB"
	if st.IsPostgreSQL() {
		binary = "BYTEA"
	}
	// A partially upgraded database already has durable evidence, but lacks the
	// e7 pending constraint. The SQLite rebuild must copy these bytes as well.
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_conflicts ADD COLUMN review_revision INTEGER NOT NULL DEFAULT 1`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_conflicts ADD COLUMN local_mutation_intent `+binary)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_conflicts ADD COLUMN local_envelope_metadata `+binary)
	require.NoError(err)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO carddav_conflicts(address_book_id,href,base_local_hash,local_hash,base_remote_hash,base_remote_etag,remote_etag,mapping_revision,local_body,remote_body,local_mutation_intent,local_envelope_metadata,review_revision) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`), c.AddressBookID, c.Href, c.BaseLocalHash, c.LocalHash, c.BaseRemoteHash, c.BaseRemoteETag, c.RemoteETag, c.MappingRevision, c.LocalBody, c.RemoteBody, c.LocalMutationIntent, c.LocalEnvelopeMetadata, c.ReviewRevision).Scan(&id))
	require.NoError(st.InitSchema())
	require.NoError(st.InitSchema())
	reopened, err := store.Open(store.DBPathForTest(st))
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	upgraded, err := carddavrepo.New(reopened.Core()).GetConflict(t.Context(), id)
	require.NoError(err)
	assert.Equal(c.LocalMutationIntent, upgraded.LocalMutationIntent)
	assert.Equal(c.LocalEnvelopeMetadata, upgraded.LocalEnvelopeMetadata)
	restored, err := upgraded.LocalMutationPublication()
	require.NoError(err)
	pending.ResolutionConflictID = id
	assert.Equal(pending, restored)
	require.NoError(reopened.RollbackCardDAVConflictLocalIntentContext(t.Context(), *restored))
}
