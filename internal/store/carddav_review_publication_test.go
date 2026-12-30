package store_test

import (
	"context"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestReviewedPublicationFirstInvalidationRejectsStalePostgresSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL repeatable-read row version conflicts")
	}
	personID := carddavfixture.InferenceReviewPerson(t, st)
	initial := carddavfixture.ReviewedCurrentPlan(t, st, personID)
	pending, err := st.PrepareCardDAVPublicationContext(t.Context(), initial.Publication)
	require.NoError(err)
	require.NoError(st.CommitCardDAVPublicationContext(t.Context(), store.CardDAVCanonicalMutation{
		Publication: *pending, Remote: carddavrecord.RemoteResource{Href: pending.Href, RemoteUID: "review-person",
			RemoteETag: `"one"`, RemoteBody: pending.OutgoingBody, SemanticHash: pending.OutgoingSemanticHash},
	}))
	plan := carddavfixture.ReviewedCurrentPlan(t, st, personID)
	lockedBook, resume := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	st.SetCardDAVPublicationReviewBeforePersonLockHookForTest(func() {
		close(lockedBook)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	})
	defer st.SetCardDAVPublicationReviewBeforePersonLockHookForTest(nil)
	done := make(chan error, 1)
	go func() { _, err := st.PrepareReviewedCardDAVPublicationContext(ctx, plan); done <- err }()
	select {
	case <-lockedBook:
	case <-ctx.Done():
		require.NoError(ctx.Err())
	}
	_, err = st.AppendPersonNoteContext(ctx, store.PersonNoteAppendInput{PersonID: personID, Text: "First inferred detail", Source: store.ProvenanceExtraction})
	require.NoError(err)
	close(resume)
	require.ErrorIs(<-done, store.ErrCardDAVReviewStale)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	assert.Equal(int64(1), source.Inference.InferenceRevision)
	assert.Zero(source.Inference.ApprovedRevision)
	require.NotNil(source.Publication)
	assert.Empty(source.Publication.PendingOperation)
}

func TestReviewedPublicationReopenPreservesExactIntentProof(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	personID := carddavfixture.InferenceReviewPerson(t, st)
	plan := carddavfixture.ReviewedCurrentPlan(t, st, personID)
	pending, err := st.PrepareReviewedCardDAVPublicationContext(t.Context(), plan)
	require.NoError(err)
	reopened, err := store.Open(store.DBPathForTest(st))
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	after, err := carddavrepo.New(reopened.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(pending.OutgoingBody, after.OutgoingBody)
	assert.Equal(pending.ApprovedBodySHA256, after.ApprovedBodySHA256)
	assert.Equal(pending.ApprovedInferenceRevision, after.ApprovedInferenceRevision)
	assert.Equal(pending.ApprovedMutationRevision, after.ApprovedMutationRevision)
}
