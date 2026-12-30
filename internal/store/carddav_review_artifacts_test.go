package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestConflictArtifactUpgradeAndReopen(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavfixture.ConflictCapture(mapping))
	require.NoError(err)
	for _, column := range []string{"review_revision", "local_inference_revision", "approved_local_body_sha256", "approved_local_inference_revision", "approved_conflict_revision", "local_envelope_metadata", "local_mutation_intent"} {
		_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_conflicts DROP COLUMN `+column)
		require.NoError(err)
	}
	reopened, err := store.Open(store.DBPathForTest(st))
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	for range 2 {
		require.NoError(reopened.InitSchema())
	}
	legacy, err := carddavrepo.New(reopened.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(int64(1), legacy.ReviewRevision)
	assert.Equal(conflict.LocalBody, legacy.LocalBody)
	assert.Nil(legacy.ApprovedConflictRevision)
	plan := carddavfixture.ConflictApprovalPlan(t, reopened, conflict.ID)
	require.NoError(reopened.ApproveCardDAVConflictLocalContext(t.Context(), plan))
	require.NoError(reopened.InitSchema())
	approved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(int64(2), approved.ReviewRevision)
	assert.Equal(plan.Body, approved.LocalBody)
	assert.Equal(plan.EnvelopeMetadata, approved.LocalEnvelopeMetadata)
	require.NotNil(approved.ApprovedConflictRevision)
	assert.Equal(approved.ReviewRevision, *approved.ApprovedConflictRevision)
}

func TestConflictIntentReopenAndRollbackPreserveExactOwnership(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, conflict := carddavfixture.ApprovedInferenceConflict(t)
	source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), conflict.ID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications(person_id,desired,address_book_id,href) VALUES (?,TRUE,?,?)`), source.Person.ID, source.Book.ID, source.Resource.Href)
	require.NoError(err)
	pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision, RemoteETag: conflict.RemoteETag, OutgoingSemanticHash: "local-hash"})
	require.NoError(err)
	require.True(pending.HasExactBodyApproval())
	assert.Equal(conflict.LocalBody, pending.OutgoingBody)
	assert.Equal(conflict.LocalEnvelopeMetadata, pending.OutgoingEnvelopeMetadata)
	reopened, err := store.Open(store.DBPathForTest(st))
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	persisted, err := carddavrepo.New(reopened.Core()).GetPublication(t.Context(), pending.PersonID)
	require.NoError(err)
	assert.Equal(pending.OutgoingBody, persisted.OutgoingBody)
	assert.Equal(pending.OutgoingEnvelopeMetadata, persisted.OutgoingEnvelopeMetadata)
	require.True(persisted.HasExactBodyApproval())
	require.NoError(reopened.RollbackCardDAVPublicationContext(t.Context(), persisted))
	rolledBack, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), pending.PersonID)
	require.NoError(err)
	assert.Empty(rolledBack.OutgoingBody)
	assert.Empty(rolledBack.OutgoingEnvelopeMetadata)
	assert.Nil(rolledBack.ApprovedMutationRevision)
	assert.Nil(rolledBack.ApprovedBodySHA256)
	assert.Nil(rolledBack.ApprovedInferenceRevision)
}

func TestArtifactApprovalRejectsConcurrentPostgresInference(t *testing.T) {
	for _, kind := range []string{"pending", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			require := require.New(t)
			st, _, book := storetest.NewCardDAVStore(t)
			if !st.IsPostgreSQL() {
				t.Skip("requires PostgreSQL repeatable-read row conflicts")
			}
			var personID int64
			var approve func(context.Context) error
			if kind == "pending" {
				personID = carddavfixture.InferenceReviewPerson(t, st)
				initial := carddavfixture.ReviewedCurrentPlan(t, st, personID)
				_, err := st.PrepareCardDAVPublicationContext(t.Context(), initial.Publication)
				require.NoError(err)
				source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
				require.NoError(err)
				fence, err := store.CardDAVPendingReviewFence(source)
				require.NoError(err)
				plan := store.CardDAVPendingCreateApprovalPlan{Fence: fence, Body: source.Publication.OutgoingBody, ApprovalToken: carddavfixture.ReviewToken(t, fence)}
				approve = func(ctx context.Context) error {
					_, err := st.ApprovePendingCardDAVCreateContext(ctx, plan)
					return err
				}
			} else {
				account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
				require.NoError(err)
				remote := carddavfixture.RemoteResource(book.CanonicalURL+"race.vcf", "race", "Race Person", "race@example.test", `"base"`)
				_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote}})
				require.NoError(err)
				mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
				require.NoError(err)
				personID = *mapping.PersonID
				conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavfixture.ConflictCapture(mapping))
				require.NoError(err)
				plan := carddavfixture.ConflictApprovalPlan(t, st, conflict.ID)
				approve = func(ctx context.Context) error { return st.ApproveCardDAVConflictLocalContext(ctx, plan) }
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			reached, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			st.SetCardDAVPublicationReviewBeforePersonLockHookForTest(func() {
				once.Do(func() {
					close(reached)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			})
			defer st.SetCardDAVPublicationReviewBeforePersonLockHookForTest(nil)
			done := make(chan error, 1)
			go func() { done <- approve(ctx) }()
			select {
			case <-reached:
			case <-ctx.Done():
				require.NoError(ctx.Err())
			}
			_, err := st.AppendPersonNoteContext(ctx, store.PersonNoteAppendInput{PersonID: personID, Text: "First inference during approval", Source: store.ProvenanceExtraction})
			require.NoError(err)
			close(resume)
			require.ErrorIs(<-done, store.ErrCardDAVReviewStale)
		})
	}
}
