package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
)

func TestObservationLinkedCitationsRequireCurrentSource(t *testing.T) {
	for _, merged := range []bool{false, true} {
		for _, change := range []string{"edit", "delete", "draft", "list", "unsupported"} {
			t.Run(fmt.Sprintf("merged=%t/%s", merged, change), func(t *testing.T) {
				f, in, generation := observationBatchFixture(t, "I run")
				id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
				applyObservationInput(t, f.store, in, generation)
				_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
				require.NoError(t, err)
				var merge *store.PersonMergeResult
				if merged {
					merge = observationMerge(t, f.store, in.PersonID, f.bobPersonID)
				}
				before := observationGet(t, f.store, id)
				require.Len(t, before.Evidence, 1)
				require.Equal(t, "I run", before.Evidence[0].Quote)
				ref, err := peoplesweep.DecodePersonSweepEvidenceRef(in.Proposals[0].Support[0].Evidence.SourceRef)
				require.NoError(t, err)
				switch change {
				case "edit":
					_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE message_bodies SET body_text=? WHERE message_id=?`), "I swim", ref.MessageID)
				case "delete":
					_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`DELETE FROM messages WHERE id=?`), ref.MessageID)
				case "draft":
					_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET draft_authored=TRUE WHERE id=?`), ref.MessageID)
				case "list":
					_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE messages SET list_id=? WHERE id=?`), "updates.example.test", ref.MessageID)
				case "unsupported":
					observationStatusGeneration(t, f.store, in.PersonID, id, false, 1)
				}
				require.NoError(t, err)
				check := func() {
					after := observationGet(t, f.store, id)
					require.Len(t, after.Evidence, 1) // Historical IDs/exclusions remain useful for healing.
					assert.Empty(t, after.Evidence[0].Quote)
					for _, event := range after.Events {
						assert.NotContains(t, event.Detail, "I run")
					}
				}
				check()
				if merge != nil {
					observationSplit(t, f.store, merge, f.bobID)
					check()
				}
			})
		}
	}
}

func TestOwnerObservationRepeatedLiftsPreserveClearedHistory(t *testing.T) {
	for _, action := range []string{"clear", "readd"} {
		t.Run(action, func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			row, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: "[PERSON] runs"})
			require.NoError(t, err)
			for range 2 {
				observationDecide(t, f.store, row.ID, personobs.DecisionActionReject)
				require.NoError(t, f.store.ClearObservationSuppression(t.Context(), in.PersonID, row.ContentKey, "owner"))
				var err error
				row, err = f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: row.Content})
				require.NoError(t, err)
			}
			history := func() map[int64]string {
				rows, err := f.store.DB().QueryContext(t.Context(), f.store.Rebind(`SELECT id,cleared_at FROM person_observation_suppressions WHERE person_id=? ORDER BY id`), in.PersonID)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				result := map[int64]string{}
				for rows.Next() {
					var id int64
					var cleared string
					require.NoError(t, rows.Scan(&id, &cleared))
					result[id] = cleared
				}
				require.NoError(t, rows.Err())
				return result
			}
			before := history()
			require.Len(t, before, 2)
			countLifts := func() int {
				var count int
				require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*) FROM person_observation_events WHERE observation_id=? AND event='suppression-lifted'`), row.ID).Scan(&count))
				return count
			}
			beforeLifts := countLifts()
			for range 2 {
				if action == "clear" {
					require.NoError(t, f.store.ClearObservationSuppression(t.Context(), in.PersonID, row.ContentKey, "owner"))
				} else {
					_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: row.Content})
					require.NoError(t, err)
				}
			}
			assert.Equal(t, before, history())
			assert.Equal(t, beforeLifts, countLifts())
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			restoredID := observationSplit(t, f.store, merge, f.aliceID)
			blocks, err := f.store.ListObservationSuppressions(t.Context(), restoredID)
			require.NoError(t, err)
			assert.Empty(t, blocks)
		})
	}
}

func TestObservationCollisionKeepsOriginalCitationOwnership(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run in the park")
	alice := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.SetPersonTrackingContext(t.Context(), f.bobPersonID, true)
	require.NoError(t, err)
	bobView := f
	bobView.aliceID, bobView.alicePersonID = f.bobID, f.bobPersonID
	proposal := in.Proposals[0]
	proposal.PersonID = f.bobPersonID
	proposal.Support = []personobs.SupportInput{observationNewSupport(t, bobView, "bob-running", "I run near the lake")}
	bobInput := personobs.BatchInput{PersonID: f.bobPersonID, ProgramFingerprint: in.ProgramFingerprint, Proposals: []personobs.ProposedObservation{proposal}, Generation: &personfacts.GenerationInput{PersonID: f.bobPersonID, ProgramFingerprint: in.ProgramFingerprint}}
	bobGeneration := insertPersonFactSchemaGeneration(t, f.store, f.bobPersonID, "bob-observation-generation")
	bob := applyObservationInput(t, f.store, bobInput, bobGeneration).Items[0].ObservationID
	for _, personID := range []int64{in.PersonID, f.bobPersonID} {
		_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: personID, Content: proposal.Content})
		require.NoError(t, err)
	}
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	check := func(id int64, personID int64, quote string) {
		detail := observationGet(t, f.store, id)
		assert.Equal(t, personID, detail.PersonID)
		require.Len(t, detail.Evidence, 1)
		assert.Equal(t, quote, detail.Evidence[0].Quote)
	}
	check(alice, f.bobPersonID, "I run in the park")
	check(bob, f.bobPersonID, "I run near the lake")
	assert.Equal(t, personobs.StatusSuperseded, observationGet(t, f.store, alice).Status)
	restored := observationSplit(t, f.store, merge, f.aliceID)
	check(alice, restored, "I run in the park")
	check(bob, f.bobPersonID, "I run near the lake")
}
