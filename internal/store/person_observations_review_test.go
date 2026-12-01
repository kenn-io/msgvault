package store_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
)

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

func TestObservationConvertedSummaryOrdersBeforePagination(t *testing.T) {
	for _, derived := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "derived-copy"}[derived], func(t *testing.T) {
			f, in, generation := observationBatchFixture(t, "I run")
			id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
			if derived {
				id = observationDerived(t, f.store, in, generation, personobs.LevelDeductive, "[PERSON] exercises", id)
			}
			observationDecide(t, f.store, id, personobs.DecisionActionPin)
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			page, err := f.store.ListPersonObservations(t.Context(), f.bobPersonID, personobs.Filter{})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			id = page.Items[0].ID
			require.NotNil(t, page.Items[0].LastSeenAt)
			other := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] swims")
			observationDecide(t, f.store, other, personobs.DecisionActionPin)
			page, err = f.store.ListPersonObservations(t.Context(), f.bobPersonID, personobs.Filter{Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.Equal(t, id, page.Items[0].ID, "dated observation sorts before an undated row")
			if !derived {
				restored := observationSplit(t, f.store, merge, f.aliceID)
				page, err = f.store.ListPersonObservations(t.Context(), restored, personobs.Filter{Limit: 1})
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				assert.Equal(t, id, page.Items[0].ID)
			}
		})
	}
}

func TestObservationOwnerMutationSummariesMatchRead(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run")
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	before := observationGet(t, f.store, id)
	require.Positive(t, before.SupportedCount)
	added, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: f.bobPersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	assert.Equal(t, before.MentionCount, added.MentionCount)
	assert.Equal(t, before.SupportedCount, added.SupportedCount)
	assert.Equal(t, before.FirstSeenAt, added.FirstSeenAt)
	assert.Equal(t, before.LastSeenAt, added.LastSeenAt)
}

func TestObservationDecisionRejectsUnusedOptions(t *testing.T) {
	for _, action := range []personobs.DecisionAction{personobs.DecisionActionPin, personobs.DecisionActionConfirm, personobs.DecisionActionForget} {
		t.Run(string(action), func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			id := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] swims")
			row := observationGet(t, f.store, id)
			d := personobs.Decision{ObservationID: id, Action: action, ExpectedUpdatedAt: row.UpdatedAt, Reason: "wrong"}
			if action == personobs.DecisionActionPin {
				d.Reason = ""
				at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				d.EndAt = &at
			}
			_, err := f.store.DecidePersonObservation(t.Context(), d)
			var invalid *personobs.ValidationError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, row.Status, observationGet(t, f.store, id).Status)
		})
	}
}

func TestObservationRetainedCitationsSurviveEvidenceIDReuse(t *testing.T) {
	f, in, generation := observationBatchFixture(t, "I run in the park")
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content})
	require.NoError(t, err)
	observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	_, err = f.store.SetPersonTrackingContext(t.Context(), f.bobPersonID, true)
	require.NoError(t, err)
	bobView := f
	bobView.aliceID, bobView.alicePersonID = f.bobID, f.bobPersonID
	in.PersonID = f.bobPersonID
	in.Generation.PersonID = f.bobPersonID
	in.Proposals[0].PersonID = f.bobPersonID
	in.Proposals[0].Support = []personobs.SupportInput{observationNewSupport(t, bobView, "reused-evidence", "I run near the lake")}
	generation = insertPersonFactSchemaGeneration(t, f.store, f.bobPersonID, "post-merge-observation-generation")
	result := applyObservationInput(t, f.store, in, generation)
	require.Equal(t, id, result.Items[0].ObservationID)
	detail := observationGet(t, f.store, id)
	quotes := make([]string, 0, len(detail.Evidence))
	for _, citation := range detail.Evidence {
		quotes = append(quotes, citation.Quote)
	}
	assert.ElementsMatch(t, []string{"I run in the park", "I run near the lake"}, quotes)
	assert.Equal(t, 2, detail.MentionCount)
	assert.Equal(t, 2, detail.SupportedCount)
	if f.store.IsPostgreSQL() {
		return
	}
	var sequence int
	var database, sourcePath string
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `PRAGMA database_list`).Scan(&sequence, &database, &sourcePath))
	require.NoError(t, f.store.Close())
	destinationDir := t.TempDir()
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 100, store.CopySubsetOptions{IncludeIdentity: true, IncludeProfiles: true, IncludeAttributes: true, IncludeVCardResources: true})
	require.NoError(t, err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, destination.Close()) })
	exported, err := destination.GetPersonObservation(t.Context(), id)
	require.NoError(t, err)
	quotes = quotes[:0]
	for _, citation := range exported.Evidence {
		quotes = append(quotes, citation.Quote)
	}
	assert.ElementsMatch(t, []string{"I run in the park", "I run near the lake"}, quotes)
	assert.Equal(t, 2, exported.MentionCount)
}

func TestObservationEnd(t *testing.T) {
	for _, name := range []string{"ObservationEndDoesNotExtendValidity", "OwnerObservationEndRejectsReversedValidity", "ObservationEndRejectedKeepsSuppression", "plain-end"} {
		t.Run(name, func(t *testing.T) {

			switch name {
			case "ObservationEndDoesNotExtendValidity":
				for _, explicit := range []bool{false, true} {
					t.Run(map[bool]string{false: "default-now", true: "explicit-later"}[explicit], func(t *testing.T) {
						f, in, _ := observationBatchFixture(t, "I run")
						until := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
						row, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: "[PERSON] swims", ValidUntil: &until})
						require.NoError(t, err)
						decision := personobs.Decision{ObservationID: row.ID, Action: personobs.DecisionActionEnd, ExpectedUpdatedAt: row.UpdatedAt}
						if explicit {
							later := until.Add(24 * time.Hour)
							decision.EndAt = &later
						}
						_, err = f.store.DecidePersonObservation(t.Context(), decision)
						require.NoError(t, err)
						assert.Equal(t, &until, observationGet(t, f.store, row.ID).ValidUntil)
						asof := until.Add(12 * time.Hour)
						page, err := f.store.ListPersonObservations(t.Context(), in.PersonID, personobs.Filter{AsOf: &asof})
						require.NoError(t, err)
						assert.Empty(t, page.Items)
					})
				}
			case "OwnerObservationEndRejectsReversedValidity":
				f, in, _ := observationBatchFixture(t, "I run")
				start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
				row, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: "[PERSON] will swim", ValidFrom: &start, Actor: "owner"})
				require.NoError(t, err)
				end := start.Add(-time.Hour)
				_, err = f.store.DecidePersonObservation(t.Context(), personobs.Decision{ObservationID: row.ID, Action: personobs.DecisionActionEnd, ExpectedUpdatedAt: row.UpdatedAt, EndAt: &end, Actor: "owner"})
				require.Error(t, err)
			case "plain-end":
				assert := assert.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				id := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] swims")
				ended := observationDecide(t, f.store, id, personobs.DecisionActionEnd)
				assert.Equal(personobs.StatusSuperseded, ended.Status)
				assert.Equal(personobs.StatusReasonOwnerSuperseded, ended.StatusReason)
				assert.NotNil(ended.ValidUntil)
			case "ObservationEndRejectedKeepsSuppression":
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
		})
	}
}

func TestObservationLinkedCitationsRequireCurrentSource(t *testing.T) {
	for _, name := range []string{"ObservationLinkedCitationsRequireCurrentSource", "ObservationRetainedCitationsRequireCurrentSource"} {
		t.Run(name, func(t *testing.T) {

			switch name {
			case "ObservationLinkedCitationsRequireCurrentSource":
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
			case "ObservationRetainedCitationsRequireCurrentSource":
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
		})
	}
}
