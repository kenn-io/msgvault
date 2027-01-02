package carddavtest

import (
	"context"
	"database/sql"
	"testing"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

// An ETag header need not be valid UTF-8. Such a fence once encoded to nothing,
// so its token approved every other artifact with such an ETag.
func TestReviewTokenBindsFenceWithInvalidUTF8ETag(t *testing.T) {
	etag := "\"caf\xe9\""
	reviewed := store.CardDAVReviewArtifactFence{Kind: store.CardDAVReviewCurrent, PersonID: 1, BodySHA256: "reviewed", RemoteETag: &etag}
	changed := reviewed
	changed.BodySHA256 = "changed"
	assert.NotEqual(t, carddavfixture.ReviewToken(t, reviewed), carddavfixture.ReviewToken(t, changed))
	assert.NotEqual(t, carddavrecord.BodySHA256(nil), carddavfixture.ReviewToken(t, reviewed))
}

func TestOptOutUnpublishedRejectsChangedPublicationOrTarget(t *testing.T) {
	for _, change := range []string{"publication", "target"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			st, _, book := storetest.NewCardDAVStore(t)
			require.NoError(t, st.SetCardDAVBookRolesContext(ctx, book.ID, store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, PublishPolicy: "all"}, nil))
			personID := carddavfixture.InferenceReviewPerson(t, st)
			if change == "publication" {
				plan := carddavfixture.ReviewedCurrentPlan(t, st, personID).Publication
				_, err := st.PrepareCardDAVPublicationContext(ctx, plan)
				require.NoError(t, err)
				require.ErrorIs(t, st.OptOutUnpublishedCardDAVPersonContext(ctx, book.ID, personID), carddavrecord.ErrPublicationChanged)
			} else {
				require.NoError(t, st.SetCardDAVBookRolesContext(ctx, book.ID, store.CardDAVBookRoles{IsSubscribed: true}, nil))
				require.ErrorIs(t, st.OptOutUnpublishedCardDAVPersonContext(ctx, book.ID, personID), carddavrecord.ErrNoWriteTarget)
			}
			var count int
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT count(*) FROM carddav_publication_optouts WHERE address_book_id = ? AND person_id = ?`), book.ID, personID).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestReviewedPublicationStoreRejectsChangedArtifactFences(t *testing.T) {
	for _, field := range []string{"body", "person", "inference", "generation", "book_revision", "write_target", "href", "token", "mapping", "mutation", "conflict", "etag"} {
		t.Run(field, func(t *testing.T) {
			require := require.New(t)
			st, _, book := storetest.NewCardDAVStore(t)
			personID := carddavfixture.InferenceReviewPerson(t, st)
			_, err := st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: personID, Text: "Inferred", Source: store.ProvenanceExtraction})
			require.NoError(err)
			plan := carddavfixture.ReviewedCurrentPlan(t, st, personID)
			switch field {
			case "body":
				plan.Publication.OutgoingBody = append(plan.Publication.OutgoingBody, '\n')
			case "person":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE persons SET display_name = ? WHERE id = ?`), "Changed Person", personID)
			case "inference":
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: personID, Text: "Later", Source: store.ProvenanceExtraction})
			case "generation":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_accounts SET connection_generation = connection_generation + 1`)
			case "book_revision":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision = sync_revision + 1 WHERE id = ?`), book.ID)
			case "write_target":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET is_write_target = FALSE WHERE id = ?`), book.ID)
			case "href":
				plan.Publication.Href += "-changed"
			case "token":
				plan.ApprovalToken = "wrong"
			case "mapping":
				n := int64(1)
				plan.Fence.MappingRevision = &n
			case "mutation":
				n := int64(1)
				plan.Fence.MutationRevision = &n
			case "conflict":
				n := int64(1)
				plan.Fence.ConflictID = &n
			case "etag":
				etag := "changed"
				plan.Fence.RemoteETag = &etag
			}
			require.NoError(err)
			_, err = st.PrepareReviewedCardDAVPublicationContext(t.Context(), plan)
			require.ErrorIs(err, store.ErrCardDAVReviewStale)
			var approvedRevision int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT approved_revision FROM person_carddav_inference_state WHERE person_id = ?`), personID).Scan(&approvedRevision))
			assert.Zero(t, approvedRevision)
			_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
		})
	}
}

func TestCardDAVPersonCoordinatorSharesScopedViewsAndCancelsWaiters(t *testing.T) {
	require := require.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	personID := carddavfixture.InferenceReviewPerson(t, st)
	release, err := st.AcquireCardDAVPersonOperation(t.Context(), personID)
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan error, 1)
	go func() {
		unlock, err := st.ScopedToSync(1, 1).AcquireCardDAVPersonOperation(ctx, personID)
		if unlock != nil {
			unlock()
		}
		canceled <- err
	}()
	cancel()
	require.ErrorIs(<-canceled, context.Canceled)
	other, err := st.AcquireCardDAVPersonOperation(t.Context(), personID+1)
	require.NoError(err)
	other()
	release()
	release()
	final, err := st.ScopedToSync(1, 1).AcquireCardDAVPersonOperation(t.Context(), personID)
	require.NoError(err)
	final()
}

func TestAppendNotesDoesNotAdvanceDebtForDeclaredBlankOrDryRun(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	personID := carddavfixture.InferenceReviewPerson(t, st)
	_, err := st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: personID, Text: "Inferred", Source: store.ProvenanceExtraction})
	require.NoError(err)
	for _, input := range []store.PersonNoteAppendInput{
		{PersonID: personID, Text: "Declared", Source: store.ProvenanceUser},
		{PersonID: personID, Text: "Preview", Source: store.ProvenanceExtraction, DryRun: true},
		{PersonID: personID, Text: " ", Source: store.ProvenanceExtraction},
	} {
		_, err := st.AppendPersonNoteContext(t.Context(), input)
		if input.Text == " " {
			require.Error(err)
		} else {
			require.NoError(err)
		}
		source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
		require.NoError(err)
		assert.Equal(int64(1), source.Inference.InferenceRevision)
		assert.Zero(source.Inference.ApprovedRevision)
	}
}

func TestReviewedPublicationZeroStateRemainsSparseAndIntentAuthorized(t *testing.T) {
	require := require.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	personID := carddavfixture.InferenceReviewPerson(t, st)
	plan := carddavfixture.ReviewedCurrentPlan(t, st, personID)
	pending, err := st.PrepareReviewedCardDAVPublicationContext(t.Context(), plan)
	require.NoError(err)
	require.NotNil(pending.ApprovedInferenceRevision)
	assert.Zero(t, *pending.ApprovedInferenceRevision)
	var revision int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT inference_revision FROM person_carddav_inference_state WHERE person_id = ?`), personID).Scan(&revision)
	require.ErrorIs(err, sql.ErrNoRows)
	require.NoError(st.RollbackCardDAVPublicationContext(t.Context(), pending))
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestReviewedPublicationUpgradeLeavesLegacyIntentUnapproved(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	personID := carddavfixture.InferenceReviewPerson(t, st)
	plan := carddavfixture.ReviewedCurrentPlan(t, st, personID)
	pending, err := st.PrepareCardDAVPublicationContext(t.Context(), plan.Publication)
	require.NoError(err)
	// Exercise the production legacy column migrations by reopening a schema
	// with a real old pending intent and without any new proof columns.
	for _, column := range []string{"approved_body_sha256", "approved_inference_revision", "approved_mutation_revision", "outgoing_envelope_metadata"} {
		_, err := st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_publications DROP COLUMN `+column)
		require.NoError(err)
	}
	for range 2 {
		require.NoError(st.InitSchema())
	}
	upgraded, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(pending.OutgoingBody, upgraded.OutgoingBody)
	assert.Equal(pending.MutationRevision, upgraded.MutationRevision)
	assert.Nil(upgraded.ApprovedBodySHA256)
	assert.Nil(upgraded.ApprovedInferenceRevision)
	assert.Nil(upgraded.ApprovedMutationRevision)
	assert.Empty(upgraded.OutgoingEnvelopeMetadata)
}

func TestCurrentPublicationPreparationRechecksRenderedPlan(t *testing.T) {
	t.Run("book revision", func(t *testing.T) {
		st, _, book := storetest.NewCardDAVStore(t)
		personID := carddavfixture.InferenceReviewPerson(t, st)
		reviewed := carddavfixture.ReviewedCurrentPlan(t, st, personID)
		reviewed.Publication.SourceFence = &reviewed.Fence
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision = sync_revision + 1 WHERE id = ?`), book.ID)
		require.NoError(t, err)
		_, err = st.PrepareCardDAVPublicationContext(t.Context(), reviewed.Publication)
		require.ErrorIs(t, err, carddavrecord.ErrStalePlan)
		_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
		require.ErrorIs(t, err, carddavrecord.ErrPublicationNotFound)
	})

	all := store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true, PublishPolicy: "all"}
	for _, change := range []string{
		"before first publish", "unpublish", "manual", "transfer", "new publication",
		"identity candidate", "decided identity conflict", "source conflict",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			st, account, source, mapping := carddavfixture.SeededConflictMapping(t)
			books := addCardDAVRoleTransitionBook(t, st, account, source)
			target := books[1]
			require.NoError(t, st.SetCardDAVBookRolesContext(ctx, target.ID, all, nil))
			require.NotNil(t, mapping.PersonID)
			id := *mapping.PersonID
			if change == "identity candidate" || change == "decided identity conflict" {
				id = carddavfixture.InferenceReviewPerson(t, st)
			}
			ids, err := carddavrepo.New(st.Core()).ListAutoPublishPersonIDs(ctx, account.ID)
			require.NoError(t, err)
			require.Contains(t, ids, id)

			publish := func() {
				t.Helper()
				plan := carddavfixture.ReviewedCurrentPlan(t, st, id).Publication
				plan.ExplicitPublish = true
				pending, err := st.PrepareCardDAVPublicationContext(ctx, plan)
				require.NoError(t, err)
				require.NoError(t, st.CommitCardDAVPublicationContext(ctx, store.CardDAVCanonicalMutation{
					Publication: *pending, Remote: carddavrecord.RemoteResource{
						Href: plan.Href, RemoteETag: "one", RemoteBody: plan.OutgoingBody, SemanticHash: plan.OutgoingSemanticHash,
					},
				}))
			}
			reviewed := carddavfixture.ReviewedCurrentPlan(t, st, id)
			plan := reviewed.Publication
			plan.SourceFence = &reviewed.Fence
			plan.AutoPublish = true

			switch change {
			case "before first publish":
				require.NoError(t, st.OptOutUnpublishedCardDAVPersonContext(ctx, target.ID, id))
			case "unpublish":
				publish()
				pending, err := st.PrepareCardDAVPublicationContext(ctx, store.CardDAVPublicationPlan{
					PersonID: id, AddressBookID: target.ID, Href: plan.Href, Desired: false,
					DiscardUnsavedDetails: true, ExpectedCardETag: "one",
				})
				require.NoError(t, err)
				require.NoError(t, st.CommitCardDAVPublicationContext(ctx, store.CardDAVCanonicalMutation{Publication: *pending, Tombstone: true}))
			case "new publication":
				publish()
			case "manual":
				manual := all
				manual.PublishPolicy = "manual"
				require.NoError(t, st.SetCardDAVBookRolesContext(ctx, target.ID, manual, nil))
			case "transfer":
				require.NoError(t, st.SetCardDAVBookRolesContext(ctx, source.ID, all, nil))
			case "identity candidate", "decided identity conflict":
				candidate, _, err := st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
					LeftKind: store.IdentityMatchCardDAVResource, LeftID: mapping.ID,
					RightKind: store.IdentityMatchPerson, RightID: id,
					Basis: store.IdentityMatchEmail, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceCardDAVImport,
				})
				require.NoError(t, err)
				if change == "decided identity conflict" {
					_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateConflict, string(store.ProvenanceUser), nil)
					require.NoError(t, err)
				}
			case "source conflict":
				// The source changes without invalidating the target book's fence.
				_, err = st.RecordCardDAVConflictContext(ctx, carddavfixture.ConflictCapture(mapping))
				require.NoError(t, err)
			}

			prepared, err := st.PrepareCardDAVPublicationContext(ctx, plan)
			switch change {
			case "transfer":
				require.ErrorIs(t, err, carddavrecord.ErrNoWriteTarget)
			default:
				require.NoError(t, err)
				assert.True(t, prepared.Noop)
				assert.False(t, prepared.Desired)
			}
			if change == "unpublish" || change == "before first publish" {
				ids, err := carddavrepo.New(st.Core()).ListAutoPublishPersonIDs(ctx, account.ID)
				require.NoError(t, err)
				assert.NotContains(t, ids, id)
				publish()
				var count int
				require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM carddav_publication_optouts
					WHERE address_book_id = ? AND person_id = ?`), target.ID, id).Scan(&count))
				assert.Zero(t, count)
			}
		})
	}
}
