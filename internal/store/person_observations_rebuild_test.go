package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestObservationSplitPreservesReaffirmedOwnerDecisions(t *testing.T) {
	for _, action := range []personobs.DecisionAction{personobs.DecisionActionConfirm, personobs.DecisionActionUnsure, personobs.DecisionActionPin, personobs.DecisionActionUnpin} {
		t.Run(string(action), func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			survivor := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] runs")
			absorbed := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] runs")
			if action == personobs.DecisionActionUnpin {
				observationDecide(t, f.store, survivor, personobs.DecisionActionPin)
				require.True(t, observationGet(t, f.store, survivor).Pinned)
			}
			observationDecide(t, f.store, absorbed, action)
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			decided := observationDecideAsActor(t, f.store, survivor, action, "api")
			if action == personobs.DecisionActionUnpin {
				assert.False(t, decided.Pinned)
				assert.False(t, observationGet(t, f.store, survivor).Pinned)
			}
			observationSplit(t, f.store, merge, f.aliceID)
			got := observationGet(t, f.store, survivor)
			assert.Equal(t, decided.OwnerState, got.OwnerState)
			assert.Equal(t, decided.Pinned, got.Pinned)
		})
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

func TestObservationOwnerCitationsSurviveMergeAndSplit(t *testing.T) {
	for _, name := range []string{"ObservationOwnerCitationsSurviveMergeAndSplit", "ObservationMergeOwnerReinforcedByMachineRetainsCitationSummaries", "ObservationMergeConvertsPinnedExplicitMachineRow"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "ObservationOwnerCitationsSurviveMergeAndSplit":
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
			case "ObservationMergeOwnerReinforcedByMachineRetainsCitationSummaries":
				assert := assert.New(t)
				require := require.New(t)
				f, in, generation := observationBatchFixture(t, "I run")
				id := observationOwnerRow(t, f.store, in.PersonID, in.Proposals[0].Content)
				result := applyObservationInput(t, f.store, in, generation)
				require.Equal(id, result.Items[0].ObservationID)
				require.Len(observationGet(t, f.store, id).Evidence, 1)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				moved := observationGet(t, f.store, id)
				assert.Equal(personobs.OriginOwner, moved.Origin)
				assert.NotEmpty(moved.Evidence)
				assert.Equal(1, moved.MentionCount)
				assert.NotNil(moved.FirstSeenAt)
				assert.NotNil(moved.LastSeenAt)
				newID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, id)
				assert.Equal(newID, restored.PersonID)
				assert.NotEmpty(restored.Evidence)
				assert.Equal(1, restored.MentionCount)
				assert.NotNil(restored.FirstSeenAt)
				assert.NotNil(restored.LastSeenAt)
			case "ObservationMergeConvertsPinnedExplicitMachineRow":
				assert := assert.New(t)
				require := require.New(t)
				f, in, generation := observationBatchFixture(t, "I run")
				id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET pinned=TRUE WHERE id=?`), id)
				require.NoError(err)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				moved := observationGet(t, f.store, id)
				assert.Equal(personobs.OriginOwner, moved.Origin)
				assert.Nil(moved.GenerationID)
				assert.Empty(moved.ProgramFingerprint)
				assert.Equal(personfacts.DirectOther, moved.Directness)
				assert.NotEmpty(moved.Evidence)
				assert.True(moved.Pinned)
				assert.Equal(1, moved.MentionCount)
				assert.NotNil(moved.FirstSeenAt)
				assert.NotNil(moved.LastSeenAt)
				newID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, id)
				assert.Equal(newID, restored.PersonID)
				assert.Equal(personobs.OriginOwner, restored.Origin)
				assert.Nil(restored.GenerationID)
				assert.NotEmpty(restored.Evidence)
				assert.Equal(1, restored.MentionCount)
				assert.NotNil(restored.FirstSeenAt)
				assert.NotNil(restored.LastSeenAt)
			}
		})
	}
}

func TestObservationSplitSuppressionFollowsDecisionTarget(t *testing.T) {
	for _, name := range []string{"ObservationSplitSuppressionFollowsDecisionTarget", "ObservationSplitRestoresPostMergeRejectionSuppressionToAbsorbedPerson", "ObservationSplitRestoresAPIDecisionRejectionToAbsorbedPerson", "ObservationSplitRestoresAPIForgottenSuppressionWithoutEvents", "ObservationSplitDecisionWithPriorSameKeyRejections", "ObservationSplitPreservesSurvivorSuppressionAfterPostMergeRejection"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "ObservationSplitSuppressionFollowsDecisionTarget":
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
			case "ObservationSplitRestoresPostMergeRejectionSuppressionToAbsorbedPerson":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] swims"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				key := personobs.ContentKey(personobs.LevelExplicit, "", content)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				observationDecide(t, f.store, observation, personobs.DecisionActionReject)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				rejected := observationGet(t, f.store, observation)
				assert.Equal(newPersonID, rejected.PersonID)
				assert.Equal(personobs.StatusRejected, rejected.Status)
				assert.Equal(personobs.StatusReasonOwnerRejected, rejected.StatusReason)
				var absorbedSuppressions, survivorSuppressions int
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), newPersonID, key).Scan(&absorbedSuppressions))
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), f.bobPersonID, key).Scan(&survivorSuppressions))
				assert.Equal(1, absorbedSuppressions)
				assert.Zero(survivorSuppressions)
			case "ObservationSplitRestoresAPIDecisionRejectionToAbsorbedPerson":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] prefers tea"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				key := observationGet(t, f.store, observation).ContentKey
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				rejected := observationDecideAsActor(t, f.store, observation, personobs.DecisionActionReject, "api")
				require.Equal(personobs.StatusRejected, rejected.Status)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, observation)
				assert.Equal(newPersonID, restored.PersonID)
				assert.Equal(personobs.StatusRejected, restored.Status)
				absorbedSuppressions, err := f.store.ListObservationSuppressions(t.Context(), newPersonID)
				require.NoError(err)
				require.Len(absorbedSuppressions, 1)
				assert.Equal(key, absorbedSuppressions[0].ContentKey)
				assert.Equal("owner-rejected", absorbedSuppressions[0].Reason)
				assert.Equal("api", absorbedSuppressions[0].Actor)
				survivorSuppressions, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
				require.NoError(err)
				assert.Empty(survivorSuppressions)
			case "ObservationSplitRestoresAPIForgottenSuppressionWithoutEvents":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] likes tea"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				key := observationGet(t, f.store, observation).ContentKey
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				observationDecideAsActor(t, f.store, observation, personobs.DecisionActionForget, "api")
				_, err := f.store.GetPersonObservation(t.Context(), observation)
				require.Error(err)
				var events int
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
					`SELECT COUNT(*) FROM person_observation_events WHERE observation_id=?`), observation).Scan(&events))
				assert.Zero(events)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				absorbedSuppressions, err := f.store.ListObservationSuppressions(t.Context(), newPersonID)
				require.NoError(err)
				require.Len(absorbedSuppressions, 1)
				assert.Equal(key, absorbedSuppressions[0].ContentKey)
				assert.Equal("owner-forgotten", absorbedSuppressions[0].Reason)
				assert.Equal("api", absorbedSuppressions[0].Actor)
				survivorSuppressions, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
				require.NoError(err)
				assert.Empty(survivorSuppressions)
			case "ObservationSplitDecisionWithPriorSameKeyRejections":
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
			case "ObservationSplitPreservesSurvivorSuppressionAfterPostMergeRejection":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] swims"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				key := personobs.ContentKey(personobs.LevelExplicit, "", content)
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_suppressions(person_id,content_key,reason,actor)
		VALUES(?,?,'owner-forgotten','owner')`), f.bobPersonID, key)
				require.NoError(err)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				observationDecide(t, f.store, observation, personobs.DecisionActionReject)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				rejected := observationGet(t, f.store, observation)
				assert.Equal(newPersonID, rejected.PersonID)
				assert.Equal(personobs.StatusRejected, rejected.Status)
				assert.Equal(personobs.StatusReasonOwnerRejected, rejected.StatusReason)
				var survivorReason, absorbedReason string
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT reason FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), f.bobPersonID, key).Scan(&survivorReason))
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT reason FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), newPersonID, key).Scan(&absorbedReason))
				assert.Equal("owner-forgotten", survivorReason)
				assert.Equal("owner-rejected", absorbedReason)
			}
		})
	}
}

func TestObservationSplitKeepsClearedForgottenCollision(t *testing.T) {
	for _, name := range []string{"ObservationSplitKeepsClearedForgottenCollision", "ObservationSplitDoesNotRestoreClearedAPISuppression"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "ObservationSplitKeepsClearedForgottenCollision":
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
			case "ObservationSplitDoesNotRestoreClearedAPISuppression":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] prefers green tea"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				key := observationGet(t, f.store, observation).ContentKey
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				rejected := observationDecideAsActor(t, f.store, observation, personobs.DecisionActionReject, "api")
				require.Equal(personobs.StatusRejected, rejected.Status)
				require.NoError(f.store.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "api"))

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				absorbedSuppressions, err := f.store.ListObservationSuppressions(t.Context(), newPersonID)
				require.NoError(err)
				assert.Empty(absorbedSuppressions)
				survivorSuppressions, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
				require.NoError(err)
				assert.Empty(survivorSuppressions)
				var active int
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_suppressions
		WHERE person_id IN (?,?) AND content_key=? AND cleared_at IS NULL`), newPersonID, f.bobPersonID, key).Scan(&active))
				assert.Zero(active)
			}
		})
	}
}

func TestObservationSplitPreservesDistinctForgottenTargets(t *testing.T) {
	for _, absorbedFirst := range []bool{false, true} {
		for _, mode := range []string{"blocked", "cleared", "readded", "reused"} {
			name := map[bool]string{false: "survivor-first", true: "absorbed-first"}[absorbedFirst] + "/" + mode
			t.Run(name, func(t *testing.T) {
				if mode == "reused" {
					testutil.SkipIfPostgres(t, "SQLite plain integer primary keys may be reused")
				}
				f, in, _ := observationBatchFixture(t, "I run")
				const content = "[PERSON] runs"
				survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
				absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				ids := []int64{survivor, absorbed}
				if absorbedFirst {
					ids[0], ids[1] = ids[1], ids[0]
				}
				for _, id := range ids {
					actor := "survivor-owner"
					if id == absorbed {
						actor = "absorbed-owner"
					}
					observationDecideAsActor(t, f.store, id, personobs.DecisionActionForget, actor)
				}
				key := personobs.ContentKey(personobs.LevelExplicit, "", content)
				var active, observations, events int
				require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*) FROM person_observation_suppressions WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), f.bobPersonID, key).Scan(&active))
				assert.Equal(t, 1, active)
				require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*) FROM person_observations WHERE id IN (?,?)`), survivor, absorbed).Scan(&observations))
				assert.Zero(t, observations)
				require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*) FROM person_observation_events WHERE observation_id IN (?,?)`), survivor, absorbed).Scan(&events))
				assert.Zero(t, events)
				if mode == "cleared" {
					require.NoError(t, f.store.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "owner"))
				}
				var oldSuppressionID int64
				if mode == "reused" {
					require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT id FROM person_observation_suppressions WHERE cleared_at IS NULL`).Scan(&oldSuppressionID))
					_, err := f.store.DB().ExecContext(t.Context(), `DELETE FROM person_observation_suppressions WHERE id=?`, oldSuppressionID)
					require.NoError(t, err)
				}
				if mode == "readded" || mode == "reused" {
					added, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: f.bobPersonID, Content: content, Actor: "new-owner"})
					require.NoError(t, err)
					observationDecideAsActor(t, f.store, added.ID, personobs.DecisionActionForget, "new-owner")
					if mode == "reused" {
						var id int64
						var prior any
						require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT id,prior_decisions FROM person_observation_suppressions WHERE cleared_at IS NULL`).Scan(&id, &prior))
						assert.Equal(t, oldSuppressionID, id)
						assert.Nil(t, prior)
					}
				}
				restoredID := observationSplit(t, f.store, merge, f.aliceID)
				for _, original := range []struct {
					personID int64
					actor    string
				}{{f.bobPersonID, "survivor-owner"}, {restoredID, "absorbed-owner"}} {
					var count int
					var actor, reason string
					require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*),COALESCE(MAX(actor),''),COALESCE(MAX(reason),'') FROM person_observation_suppressions WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), original.personID, key).Scan(&count, &actor, &reason))
					if mode == "cleared" || ((mode == "readded" || mode == "reused") && original.personID == restoredID) {
						assert.Zero(t, count)
					} else {
						if mode == "readded" || mode == "reused" {
							original.actor = "new-owner"
						}
						assert.Equal(t, 1, count)
						assert.Equal(t, original.actor, actor)
						assert.Equal(t, "owner-forgotten", reason)
					}
				}
			})
		}
	}
}

// Both split orders use the owner Store routes; counter reads diagnose which
// restored person would reuse an already occupied observation number.
func TestObservationNestedSplitAllowsConsecutiveOwnerAdds(t *testing.T) {
	for _, middleBefore := range []bool{false, true} {
		for _, newestFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("middle-before=%t/newest-first=%t", middleBefore, newestFirst), func(t *testing.T) {
				f, in, _ := observationBatchFixture(t, "I run")
				third := mustPromotedPerson(t.Context(), t, f.store, "third@example.test", "Third")
				for i, personID := range []int64{in.PersonID, f.bobPersonID, third.ID} {
					if personID == f.bobPersonID && !middleBefore {
						continue
					}
					_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: personID, Content: fmt.Sprintf("[PERSON] enjoys activity %d", i), Actor: "owner"})
					require.NoError(t, err)
				}
				first := observationMergeUnique(t, f.store, f.bobPersonID, in.PersonID)
				if !middleBefore {
					_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: f.bobPersonID, Content: "[PERSON] enjoys activity 1", Actor: "owner"})
					require.NoError(t, err)
				}

				second := observationMergeUnique(t, f.store, third.ID, f.bobPersonID)
				splits := []struct{ mergeID, participantID int64 }{{first.Merge.ID, f.aliceID}, {second.Merge.ID, f.bobID}}
				if newestFirst {
					splits[0], splits[1] = splits[1], splits[0]
				}
				for _, selected := range splits {
					// An older merge moves with its current owner when a newer merge is split.
					var sourceID int64
					require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT current_person_id FROM person_merges WHERE id=?`), selected.mergeID).Scan(&sourceID))
					participants := []int64{selected.participantID}
					if newestFirst && selected.mergeID == second.Merge.ID {
						participants = append(participants, f.aliceID)
					}
					restored := observationSplitUnique(t, f.store, sourceID, selected.mergeID, participants...)
					for _, personID := range []int64{sourceID, restored} {
						var clock, maximum int64
						require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COALESCE(MAX(last_sequence),0) FROM person_observation_clocks WHERE person_id=?`), personID).Scan(&clock))
						require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COALESCE(MAX(sequence),0) FROM person_observations WHERE person_id=?`), personID).Scan(&maximum))
						t.Logf("merge=%d person=%d clock=%d max=%d", selected.mergeID, personID, clock, maximum)
						assert.GreaterOrEqual(t, clock, maximum)
						for n := range 2 {
							_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: personID, Content: fmt.Sprintf("[PERSON] starts activity after merge %d person %d add %d", selected.mergeID, personID, n), Actor: "owner"})
							assert.NoError(t, err, "merge=%d person=%d consecutive add=%d", selected.mergeID, personID, n+1)
						}
					}
				}
			})
		}
	}
}

func observationMergeUnique(t *testing.T, st *store.Store, survivorID, absorbedID int64) *store.PersonMergeResult {
	t.Helper()
	survivor, err := st.GetPersonContext(t.Context(), survivorID)
	require.NoError(t, err)
	absorbed, err := st.GetPersonContext(t.Context(), absorbedID)
	require.NoError(t, err)
	result, err := st.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: survivorID, AbsorbedID: absorbedID, ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: fmt.Sprintf("hosted-merge-%d-%d", survivorID, absorbedID), Actor: "owner"})
	require.NoError(t, err)
	return result
}

func observationSplitUnique(t *testing.T, st *store.Store, sourceID, mergeID int64, participantIDs ...int64) int64 {
	t.Helper()
	source, err := st.GetPersonContext(t.Context(), sourceID)
	require.NoError(t, err)
	result, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: sourceID, ExpectedSourceRevision: source.Revision, MergeID: mergeID, ParticipantIDs: participantIDs, IdempotencyKey: fmt.Sprintf("hosted-split-%d", mergeID), Actor: "owner"})
	require.NoError(t, err)
	return result.NewPerson.ID
}

func TestObservationNestedSplitReplaysMixedSuppressionHistory(t *testing.T) {
	for _, action := range []string{"no-change", "clear", "reject"} {
		t.Run(action, func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			third := mustPromotedPerson(t.Context(), t, f.store, "third@example.test", "Third")
			const content = "[PERSON] runs"
			key := personobs.ContentKey(personobs.LevelExplicit, "", content)
			add := func(personID int64) int64 {
				row, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: personID, Content: content, Actor: "owner"})
				require.NoError(t, err)
				return row.ID
			}
			reject := func(id int64, reason, actor string) {
				row := observationGet(t, f.store, id)
				_, err := f.store.DecidePersonObservation(t.Context(), personobs.Decision{ObservationID: id, Action: personobs.DecisionActionReject, Reason: reason, Actor: actor, ExpectedUpdatedAt: row.UpdatedAt})
				require.NoError(t, err)
			}
			a := add(in.PersonID)
			reject(a, "wrong", "old-wrong")
			b := add(f.bobPersonID)
			reject(b, "outdated", "new-outdated")
			require.NoError(t, f.store.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "owner"))
			observationMergeUnique(t, f.store, f.bobPersonID, in.PersonID)
			c := add(third.ID)
			reject(c, "wrong", "third-wrong")
			merged := observationMergeUnique(t, f.store, third.ID, f.bobPersonID)
			if action == "clear" {
				require.NoError(t, f.store.ClearObservationSuppression(t.Context(), third.ID, key, "owner"))
			}
			if action == "reject" {
				reject(a, "wrong", "latest-owner")
			}
			restored := observationSplitUnique(t, f.store, third.ID, merged.Merge.ID, f.bobID, f.aliceID)
			for _, personID := range []int64{third.ID, restored} {
				blocks, err := f.store.ListObservationSuppressions(t.Context(), personID)
				require.NoError(t, err)
				if action == "clear" {
					assert.Empty(t, blocks, "person=%d", personID)
				} else {
					require.Len(t, blocks, 1, "person=%d", personID)
					if action == "reject" && personID == restored {
						assert.Equal(t, "latest-owner", blocks[0].Actor)
					}
				}
			}
		})
	}
}
