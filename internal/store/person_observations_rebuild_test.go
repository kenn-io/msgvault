package store_test

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
	"strings"
	"testing"
)

func TestObservationOwnerAdoptionRetainsCitations(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run")
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	before := observationGet(t, f.store, id)
	require.NotEmpty(t, before.Evidence)
	owner, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	assert.Equal(t, id, owner.ID)
	assert.Equal(t, before.Evidence, observationGet(t, f.store, id).Evidence)
}

func TestObservationSplitPreservesReaffirmedOwnerDecisions(t *testing.T) {
	for _, action := range []personobs.DecisionAction{personobs.DecisionActionConfirm, personobs.DecisionActionUnsure, personobs.DecisionActionPin, personobs.DecisionActionUnpin} {
		t.Run(string(action), func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			survivor := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] runs")
			absorbed := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] runs")
			observationDecide(t, f.store, absorbed, action)
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			decided := observationDecideAsActor(t, f.store, survivor, action, "api")
			observationSplit(t, f.store, merge, f.aliceID)
			got := observationGet(t, f.store, survivor)
			assert.Equal(t, decided.OwnerState, got.OwnerState)
			assert.Equal(t, decided.Pinned, got.Pinned)
		})
	}
}

func TestObservationOwnerCitationsSurviveMergeAndSplit(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run")
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	before := observationGet(t, f.store, id)
	require.Positive(t, before.MentionCount)
	require.Positive(t, before.SupportedCount)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	after := observationGet(t, f.store, id)
	require.NotEmpty(t, after.Evidence)
	assert.Equal(t, before.MentionCount, after.MentionCount)
	assert.Equal(t, before.SupportedCount, after.SupportedCount)
	assert.Equal(t, before.FirstSeenAt, after.FirstSeenAt)
	assert.Equal(t, before.LastSeenAt, after.LastSeenAt)
	page, err := f.store.ListPersonObservations(t.Context(), f.bobPersonID, personobs.Filter{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, before.MentionCount, page.Items[0].MentionCount)
	assert.Equal(t, before.SupportedCount, page.Items[0].SupportedCount)
	observationSplit(t, f.store, merge, f.aliceID)
	require.NotEmpty(t, observationGet(t, f.store, id).Evidence)
}

func TestObservationRetainedCitationsRequireCurrentSource(t *testing.T) {
	for _, change := range []string{"edit", "delete", "soft-delete", "source-delete", "draft", "mailing-list"} {
		t.Run(change, func(t *testing.T) {
			f, in, generation := observationBatchFixture(t, "I run")
			id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
			applyObservationInput(t, f.store, in, generation)
			_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
			require.NoError(t, err)
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			before := observationGet(t, f.store, id)
			require.NotEmpty(t, before.Evidence)
			var reinforced bool
			for _, event := range before.Events {
				if event.Event == "reinforced" && strings.Contains(event.Detail, "I run") {
					reinforced = true
				}
			}
			require.True(t, reinforced)
			ref, err := peoplesweep.DecodePersonSweepEvidenceRef(in.Proposals[0].Support[0].Evidence.SourceRef)
			require.NoError(t, err)
			switch change {
			case "edit":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE message_bodies SET body_text=? WHERE message_id=?`), "I swim", ref.MessageID)
			case "delete":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`DELETE FROM messages WHERE id=?`), ref.MessageID)
			case "soft-delete":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`), ref.MessageID)
			case "source-delete":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?`), ref.MessageID)
			case "draft":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET draft_authored=TRUE WHERE id=?`), ref.MessageID)
			case "mailing-list":
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET list_id=? WHERE id=?`), "updates.example.test", ref.MessageID)
			}
			require.NoError(t, err)
			detail := observationGet(t, f.store, id)
			assert.Empty(t, detail.Evidence)
			assert.Equal(t, before.MentionCount, detail.MentionCount)
			assert.Equal(t, before.FirstSeenAt, detail.FirstSeenAt)
			assert.Equal(t, before.LastSeenAt, detail.LastSeenAt)
			if change != "edit" {
				assert.Zero(t, detail.SupportedCount)
			}
			for _, event := range detail.Events {
				assert.NotContains(t, event.Detail, "I run")
			}
			page, err := f.store.ListPersonObservations(t.Context(), f.bobPersonID, personobs.Filter{})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.Equal(t, detail.MentionCount, page.Items[0].MentionCount)
			assert.Equal(t, detail.SupportedCount, page.Items[0].SupportedCount)
			assert.Equal(t, detail.FirstSeenAt, page.Items[0].FirstSeenAt)
			assert.Equal(t, detail.LastSeenAt, page.Items[0].LastSeenAt)
			observationSplit(t, f.store, merge, f.aliceID)
			detail = observationGet(t, f.store, id)
			assert.Empty(t, detail.Evidence)
			assert.Equal(t, before.MentionCount, detail.MentionCount)
			assert.Equal(t, before.FirstSeenAt, detail.FirstSeenAt)
			assert.Equal(t, before.LastSeenAt, detail.LastSeenAt)
			if change != "edit" {
				assert.Zero(t, detail.SupportedCount)
			}
			for _, event := range detail.Events {
				assert.NotContains(t, event.Detail, "I run")
			}
		})
	}
}

func TestObservationSplitSuppressionFollowsDecisionTarget(t *testing.T) {
	for _, absorbedTarget := range []bool{false, true} {
		for _, action := range []personobs.DecisionAction{personobs.DecisionActionReject, personobs.DecisionActionForget} {
			t.Run(string(action)+map[bool]string{false: "/survivor", true: "/absorbed"}[absorbedTarget], func(t *testing.T) {
				f, in, _ := observationBatchFixture(t, "I run")
				survivor := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] runs")
				absorbed := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] runs")
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				target := survivor
				if absorbedTarget {
					target = absorbed
				}
				observationDecideAsActor(t, f.store, target, action, "api")
				restoredID := observationSplit(t, f.store, merge, f.aliceID)
				for _, personID := range []int64{f.bobPersonID, restoredID} {
					blocks, err := f.store.ListObservationSuppressions(t.Context(), personID)
					require.NoError(t, err)
					want := 0
					if (personID == restoredID) == absorbedTarget {
						want = 1
					}
					assert.Len(t, blocks, want)
				}
			})
		}
	}
}

func TestObservationSplitKeepsClearedForgottenCollision(t *testing.T) {
	f, in, _ := observationBatchFixture(t, "I run")
	survivor := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] runs")
	absorbed := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] runs")
	observationDecide(t, f.store, survivor, personobs.DecisionActionForget)
	observationDecide(t, f.store, absorbed, personobs.DecisionActionForget)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	key := personobs.ContentKey(personobs.LevelExplicit, "", "[PERSON] runs")
	require.NoError(t, f.store.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "api"))
	restoredID := observationSplit(t, f.store, merge, f.aliceID)
	for _, personID := range []int64{f.bobPersonID, restoredID} {
		blocks, err := f.store.ListObservationSuppressions(t.Context(), personID)
		require.NoError(t, err)
		assert.Empty(t, blocks)
	}
}

func TestObservationConvertedCopyRetainsCitationAndForgetLineage(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run")
	root := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	derived := observationDerived(t, f.store, in, generation, personobs.LevelDeductive, "[PERSON] exercises", root)
	observationDecide(t, f.store, derived, personobs.DecisionActionPin)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	page, err := f.store.ListPersonObservations(t.Context(), f.bobPersonID, personobs.Filter{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	copyID := page.Items[0].ID
	require.NotEmpty(t, observationGet(t, f.store, copyID).Evidence)
	observationDecideAsActor(t, f.store, copyID, personobs.DecisionActionForget, "api")
	restoredID := observationSplit(t, f.store, merge, f.aliceID)
	blocks, err := f.store.ListObservationSuppressions(t.Context(), restoredID)
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	assert.Equal(t, page.Items[0].ContentKey, blocks[0].ContentKey)
	blocks, err = f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	assert.Empty(t, blocks)
}

func TestObservationSplitRejectsUnknownCitationRecoveryVersion(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run")
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET retained_citations=? WHERE id=?`), `{"version":2,"items":[]}`, id)
	require.NoError(t, err)
	source, err := f.store.GetPersonContext(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	_, err = f.store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: source.ID, ExpectedSourceRevision: source.Revision, MergeID: merge.Merge.ID, ParticipantIDs: []int64{f.aliceID}, IdempotencyKey: "unknown-recovery", Actor: "owner"})
	require.ErrorIs(t, err, store.ErrPersonMergeSnapshotCorrupt)
	var personID int64
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT person_id FROM person_observations WHERE id=?`), id).Scan(&personID))
	assert.Equal(t, source.ID, personID)
}

func TestObservationSplitDecisionWithPriorSameKeyRejections(t *testing.T) {
	for _, absorbedTarget := range []bool{false, true} {
		t.Run(map[bool]string{false: "survivor", true: "absorbed"}[absorbedTarget], func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			survivor := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] runs")
			absorbed := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] runs")
			observationDecideAsActor(t, f.store, survivor, personobs.DecisionActionReject, "prior-survivor")
			observationDecideAsActor(t, f.store, absorbed, personobs.DecisionActionReject, "prior-absorbed")
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			target := survivor
			if absorbedTarget {
				target = absorbed
			}
			observationDecideAsActor(t, f.store, target, personobs.DecisionActionForget, "post-merge")
			restoredID := observationSplit(t, f.store, merge, f.aliceID)
			for _, personID := range []int64{f.bobPersonID, restoredID} {
				blocks, err := f.store.ListObservationSuppressions(t.Context(), personID)
				require.NoError(t, err)
				require.Len(t, blocks, 1)
				wantActor := "prior-survivor"
				if personID == restoredID {
					wantActor = "prior-absorbed"
				}
				if (personID == restoredID) == absorbedTarget {
					wantActor = "post-merge"
				}
				assert.Equal(t, wantActor, blocks[0].Actor)
			}
		})
	}
}

func TestObservationSplitRetainsIndependentMachineSensitivity(t *testing.T) {
	f, in, _ := observationBatchFixture(t, "I run")
	survivor := observationOwnerRow(t, f.store, f.bobPersonID, in.Proposals[0].Content)
	absorbed := observationOwnerRow(t, f.store, in.PersonID, in.Proposals[0].Content)
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET sensitive=TRUE WHERE id=?`), absorbed)
	require.NoError(t, err)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	in.PersonID = f.bobPersonID
	in.Generation.PersonID = f.bobPersonID
	in.Proposals[0].Sensitive = true
	in.Proposals[0].PersonID = f.bobPersonID
	_, err = f.store.SetPersonTrackingContext(t.Context(), f.bobPersonID, true)
	require.NoError(t, err)
	for i := range in.Proposals[0].Support {
		in.Proposals[0].Support[i].Evidence.PersonID = f.bobPersonID
		in.Proposals[0].Support[i].Evidence.SubjectPersonID = &f.bobPersonID
	}
	generation := insertPersonFactSchemaGeneration(t, f.store, f.bobPersonID, "independent-sensitive")
	batch, err := f.store.PreparePersonObservationBatch(t.Context(), in)
	require.NoError(t, err)
	result, err := f.store.ApplyPersonObservationBatch(t.Context(), batch, generation, "extractor")
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, survivor, result.Items[0].ObservationID)
	observationSplit(t, f.store, merge, f.aliceID)
	assert.True(t, observationGet(t, f.store, survivor).Sensitive)
}

func TestObservationEndRejectedKeepsSuppression(t *testing.T) {
	f, in, _ := observationBatchFixture(t, "I run")
	id := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] swims")
	observationDecide(t, f.store, id, personobs.DecisionActionReject)
	ended := observationDecide(t, f.store, id, personobs.DecisionActionEnd)
	assert.Equal(t, personobs.StatusSuperseded, ended.Status)
	require.NotNil(t, ended.ValidUntil)
	blocks, err := f.store.ListObservationSuppressions(t.Context(), in.PersonID)
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	assert.Equal(t, ended.ContentKey, blocks[0].ContentKey)
}
