package carddavtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestConflictReviewRejectsStaleArtifactWithoutRefreshing(t *testing.T) {
	for _, field := range []string{"body", "person", "inference", "generation", "book", "mapping", "etag", "conflict", "mutation", "token"} {
		t.Run(field, func(t *testing.T) {
			require := require.New(t)
			st, _, book, mapping := carddavfixture.SeededConflictMapping(t)
			conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavfixture.ConflictCapture(mapping))
			require.NoError(err)
			plan := carddavfixture.ConflictApprovalPlan(t, st, conflict.ID)
			switch field {
			case "body":
				plan.Body = append(plan.Body, '\n')
			case "person":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE persons SET display_name='Changed' WHERE id=?`), *mapping.PersonID)
			case "inference":
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: *mapping.PersonID, Text: "New inference", Source: store.ProvenanceExtraction})
			case "generation":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_accounts SET connection_generation=connection_generation+1`)
			case "book":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision=sync_revision+1 WHERE id=?`), book.ID)
			case "mapping":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET mapping_revision=mapping_revision+1 WHERE id=?`), mapping.ID)
			case "etag":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET remote_etag='changed' WHERE id=?`), conflict.ID)
			case "conflict":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET review_revision=review_revision+1 WHERE id=?`), conflict.ID)
			case "mutation":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications(person_id,desired,address_book_id,href) VALUES (?,TRUE,?,?)`), *mapping.PersonID, book.ID, mapping.Href)
			case "token":
				plan.ApprovalToken = "invalid"
			}
			require.NoError(err)
			before, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			require.ErrorIs(st.ApproveCardDAVConflictLocalContext(t.Context(), plan), store.ErrCardDAVReviewStale)
			after, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(t, before, after)
		})
	}
}

func TestPendingReviewRejectsStaleArtifactWithoutAuthorizing(t *testing.T) {
	for _, field := range []string{"body", "person", "inference", "generation", "book", "mutation", "href", "token"} {
		t.Run(field, func(t *testing.T) {
			require := require.New(t)
			st, _, book := storetest.NewCardDAVStore(t)
			personID := carddavfixture.InferenceReviewPerson(t, st)
			initial := carddavfixture.ReviewedCurrentPlan(t, st, personID)
			_, err := st.PrepareCardDAVPublicationContext(t.Context(), initial.Publication)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_publications SET approved_body_sha256=NULL,approved_inference_revision=NULL,approved_mutation_revision=NULL WHERE person_id=?`), personID)
			require.NoError(err)
			source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
			require.NoError(err)
			fence, err := store.CardDAVPendingReviewFence(source)
			require.NoError(err)
			plan := store.CardDAVPendingCreateApprovalPlan{Fence: fence, Body: source.Publication.OutgoingBody, ApprovalToken: carddavfixture.ReviewToken(t, fence)}
			switch field {
			case "body":
				plan.Body = append(plan.Body, '\n')
			case "person":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE persons SET display_name='Changed' WHERE id=?`), personID)
			case "inference":
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: personID, Text: "New inference", Source: store.ProvenanceExtraction})
			case "generation":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_accounts SET connection_generation=connection_generation+1`)
			case "book":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision=sync_revision+1 WHERE id=?`), book.ID)
			case "mutation":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_publications SET mutation_revision=mutation_revision+1 WHERE person_id=?`), personID)
			case "href":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_publications SET href=href || '-changed' WHERE person_id=?`), personID)
			case "token":
				plan.ApprovalToken = "invalid"
			}
			require.NoError(err)
			before, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			_, err = st.ApprovePendingCardDAVCreateContext(t.Context(), plan)
			require.ErrorIs(err, store.ErrCardDAVReviewStale)
			after, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			assert.Equal(t, before, after)
		})
	}
}

func TestConflictLocalPreparationChecksDurableApproval(t *testing.T) {
	for _, field := range []string{"body", "inference", "generation", "book", "mapping", "approval_revision", "approval_inference", "remote_etag"} {
		t.Run(field, func(t *testing.T) {
			require := require.New(t)
			st, conflict := carddavfixture.ApprovedInferenceConflict(t)
			source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), conflict.ID)
			require.NoError(err)
			plan := store.CardDAVConflictLocalPlan{ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision, RemoteETag: conflict.RemoteETag, OutgoingSemanticHash: "local-hash"}
			switch field {
			case "body":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET local_body=? WHERE id=?`), append(conflict.LocalBody, '\n'), conflict.ID)
			case "inference":
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: source.Person.ID, Text: "Later inferred", Source: store.ProvenanceExtraction})
			case "generation":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_accounts SET connection_generation=connection_generation+1`)
			case "book":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision=sync_revision+1 WHERE id=?`), source.Book.ID)
			case "mapping":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET mapping_revision=mapping_revision+1 WHERE id=?`), source.Resource.ID)
			case "approval_revision":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET approved_conflict_revision=approved_conflict_revision+1 WHERE id=?`), conflict.ID)
			case "approval_inference":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET approved_local_inference_revision=0 WHERE id=?`), conflict.ID)
			case "remote_etag":
				plan.RemoteETag = `"later"`
			}
			require.NoError(err)
			_, err = st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
			require.Error(err)
			_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), source.Person.ID)
			require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
		})
	}
}

func TestConflictRefreshClearsApprovedArtifact(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, approved := carddavfixture.ApprovedInferenceConflict(t)
	source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), approved.ID)
	require.NoError(err)
	capture := carddavfixture.ConflictCapture(source.Resource)
	capture.LocalHash = source.Snapshot.Fingerprint
	capture.RemoteETag = `"new"`
	refreshed, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	assert.Equal(approved.ReviewRevision+1, refreshed.ReviewRevision)
	assert.Nil(refreshed.ApprovedLocalBodySHA256)
	assert.Nil(refreshed.ApprovedLocalInferenceRevision)
	assert.Nil(refreshed.ApprovedConflictRevision)
	assert.Empty(refreshed.LocalEnvelopeMetadata)
}
