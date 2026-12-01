package store_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
)

func observationDecideAsActor(
	t *testing.T,
	st *store.Store,
	id int64,
	action personobs.DecisionAction,
	actor string,
) personobs.Observation {
	t.Helper()
	current := observationGet(t, st, id)
	result, err := st.DecidePersonObservation(t.Context(), personobs.Decision{
		ObservationID: id, Action: action, ExpectedUpdatedAt: current.UpdatedAt, Actor: actor,
	})
	require.NoError(t, err)
	return result
}

func insertMachineObservationForMerge(t *testing.T, f personSweepJournalFixture, personID int64, generationKey, evidenceKey string) int64 {
	t.Helper()
	if personID == f.bobPersonID {
		f.aliceID, f.alicePersonID = f.bobID, f.bobPersonID
	}
	_, err := f.store.SetPersonTrackingContext(t.Context(), personID, true)
	require.NoError(t, err)
	support := observationNewSupport(t, f, evidenceKey, "I remember")
	fingerprint := strings.Repeat("a", 64)
	generationID := insertPersonFactSchemaGeneration(t, f.store, personID, generationKey)
	input := personobs.BatchInput{PersonID: personID, ProgramFingerprint: fingerprint, Actor: "owner", Generation: &personfacts.GenerationInput{PersonID: personID, ProgramFingerprint: fingerprint}, Proposals: []personobs.ProposedObservation{{PersonID: personID, Level: personobs.LevelExplicit, Origin: personobs.OriginExtraction, Kind: personobs.KindState, Content: "[PERSON] remembers", Attribution: personobs.AttributionSelf, ConfidenceBP: 800, Support: []personobs.SupportInput{support}}}}
	result := applyObservationInput(t, f.store, input, generationID)
	require.Positive(t, result.Items[0].ObservationID)
	return result.Items[0].ObservationID
}

func observationMergeDependent(t *testing.T, st *store.Store, personID, premiseID int64, content string) int64 {
	t.Helper()
	fingerprint := strings.Repeat("a", 64)
	generationID := insertPersonFactSchemaGeneration(t, st, personID, "merge-dependent")
	input := personobs.BatchInput{PersonID: personID, ProgramFingerprint: fingerprint, Actor: "owner", Generation: &personfacts.GenerationInput{PersonID: personID, ProgramFingerprint: fingerprint}}
	return observationDerived(t, st, input, generationID, personobs.LevelDeductive, content, premiseID)
}

func TestObservationSplitRemovesPostMergeCrossPersonSupportAndCitations(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, in, _ := observationBatchFixture(t, "I run")
	premise := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] likes tea")
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)

	generationID := insertPersonFactSchemaGeneration(t, f.store, f.bobPersonID, "post-merge-observation-generation")
	evidenceID := insertPersonFactSchemaEvidence(t, f.store, f.bobPersonID, "post-merge-observation-evidence")
	messageID := f.insertMessage(t, "post-merge-evidence", "email", f.bobID, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_evidence
			(observation_id,evidence_id,generation_id,quote_start,quote_end,quote_sha256,
			 exclusion_reason,message_id,conversation_id,conversation_kind,authored_by_person,author_is_owner,event_time)
		VALUES(?,?,?,0,1,?,'',?,?,'email',TRUE,FALSE,CURRENT_TIMESTAMP)`),
		premise, evidenceID, generationID, fmt.Sprintf("%x", sha256.Sum256([]byte("e"))), messageID, f.conversationID)
	require.NoError(err)

	in.PersonID = f.bobPersonID
	in.Generation.PersonID = f.bobPersonID
	dependent := observationDerived(t, f.store, in, generationID, personobs.LevelDeductive, "[PERSON] enjoys a warm drink", premise)
	assert.Equal(personobs.StatusActive, observationGet(t, f.store, dependent).Status)
	assert.Len(observationGet(t, f.store, premise).Evidence, 1)

	newPersonID := observationSplit(t, f.store, merge, f.aliceID)
	restoredPremise := observationGet(t, f.store, premise)
	assert.Equal(newPersonID, restoredPremise.PersonID)
	assert.Empty(restoredPremise.Evidence)
	assert.Zero(restoredPremise.MentionCount)
	assert.Equal(personobs.StatusUnsupported, observationGet(t, f.store, dependent).Status)

	var crossingPremises, crossPersonCitations int
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_premises edge
		JOIN person_observations derived ON derived.id=edge.derived_id
		JOIN person_observations premise ON premise.id=edge.premise_id
		WHERE derived.person_id<>premise.person_id`)).Scan(&crossingPremises))
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_evidence citation
		JOIN person_observations observation ON observation.id=citation.observation_id
		JOIN person_fact_evidence evidence ON evidence.id=citation.evidence_id
		WHERE observation.person_id<>evidence.person_id`)).Scan(&crossPersonCitations))
	assert.Zero(crossingPremises)
	assert.Zero(crossPersonCitations)
}

func TestObservationSplitReconcilesReferencesForPartialAncestorRestoration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, in, _ := observationBatchFixture(t, "I run")
	premise := observationOwnerRow(t, f.store, f.bobPersonID, "[PERSON] likes tea")
	firstMerge := observationMerge(t, f.store, f.alicePersonID, f.bobPersonID)

	current := mustPromotedPerson(t.Context(), t, f.store,
		"split-ancestor-current@example.com", "Current")
	absorbed, err := f.store.GetPersonContext(t.Context(), firstMerge.Person.ID)
	require.NoError(err)
	secondMerge, err := f.store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: current.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: current.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "observation-ancestor-partial-merge",
		Actor:                    "owner",
	})
	require.NoError(err)

	in.PersonID = secondMerge.Person.ID
	in.Generation.PersonID = secondMerge.Person.ID
	generation := insertPersonFactSchemaGeneration(
		t, f.store, secondMerge.Person.ID, "observation-ancestor-partial-generation",
	)
	var nextSequence int64
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COALESCE(MAX(sequence),0)+1 FROM person_observations WHERE person_id=?`),
		secondMerge.Person.ID).Scan(&nextSequence))
	evidenceObservation := insertObservationRow(
		t, f.store, secondMerge.Person.ID, nextSequence,
		personobs.LevelExplicit, "[PERSON] keeps a journal",
	)
	evidenceGeneration := insertPersonFactSchemaGeneration(
		t, f.store, secondMerge.Person.ID, "observation-ancestor-partial-evidence-generation",
	)
	evidence := insertPersonFactSchemaEvidence(
		t, f.store, secondMerge.Person.ID, "observation-ancestor-partial-evidence",
	)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		UPDATE person_observations
		SET origin='extraction', generation_id=?, program_fingerprint=?,
			directness='direct-self', confidence_bp=800 WHERE id=?`),
		evidenceGeneration, strings.Repeat("b", 64), evidenceObservation)
	require.NoError(err)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_evidence
			(observation_id,evidence_id,generation_id,quote_start,quote_end,quote_sha256,
			 exclusion_reason,message_id,conversation_id,conversation_kind,
			 authored_by_person,author_is_owner,event_time)
		VALUES(?,?,?,0,1,?,'',1,1,'email',FALSE,FALSE,CURRENT_TIMESTAMP)`),
		evidenceObservation, evidence, evidenceGeneration, fmt.Sprintf("%x", sha256.Sum256([]byte("e"))))
	require.NoError(err)
	err = observationSetClock(t, f.store, secondMerge.Person.ID, nextSequence)
	require.NoError(err)
	derived := observationDerived(t, f.store, in, generation,
		personobs.LevelDeductive, "[PERSON] enjoys tea", premise)
	assert.Equal(personobs.StatusActive, observationGet(t, f.store, derived).Status)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_evidence
			(observation_id,evidence_id,generation_id,quote_start,quote_end,quote_sha256,
			 exclusion_reason,message_id,conversation_id,conversation_kind,
			 authored_by_person,author_is_owner,event_time)
		SELECT ?,evidence_id,generation_id,quote_start,quote_end,quote_sha256,
			exclusion_reason,message_id,conversation_id,conversation_kind,
			authored_by_person,author_is_owner,event_time
		FROM person_observation_evidence WHERE observation_id=?`), premise, evidenceObservation)
	require.NoError(err)
	assert.Len(observationGet(t, f.store, premise).Evidence, 1)

	source, err := f.store.GetPersonContext(t.Context(), secondMerge.Person.ID)
	require.NoError(err)
	split, err := f.store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID:         source.ID,
		MergeID:                secondMerge.Merge.ID,
		ParticipantIDs:         []int64{f.bobID},
		ExpectedSourceRevision: source.Revision,
		IdempotencyKey:         "observation-ancestor-partial-split",
		Actor:                  "owner",
	})
	require.NoError(err)
	assert.False(split.ExactReversal)
	assert.Equal(split.NewPerson.ID, observationGet(t, f.store, premise).PersonID)
	assert.Empty(observationGet(t, f.store, premise).Evidence)
	assert.Equal(personobs.StatusUnsupported, observationGet(t, f.store, derived).Status)
	assert.Empty(observationGet(t, f.store, derived).Premises)

	var crossingPremises, crossPersonCitations int
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_premises edge
		JOIN person_observations derived ON derived.id=edge.derived_id
		JOIN person_observations premise ON premise.id=edge.premise_id
		WHERE derived.person_id<>premise.person_id`)).Scan(&crossingPremises))
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_evidence citation
		JOIN person_observations observation ON observation.id=citation.observation_id
		JOIN person_fact_evidence evidence ON evidence.id=citation.evidence_id
		WHERE observation.person_id<>evidence.person_id`)).Scan(&crossPersonCitations))
	assert.Zero(crossingPremises)
	assert.Zero(crossPersonCitations)
}

func TestObservationSplitEndDoesNotCreateSuppression(t *testing.T) {
	for _, name := range []string{"ObservationSplitEndDoesNotCreateSuppression", "ObservationSplitPreservesPostMergeOwnerEndDecision"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f, in, _ := observationBatchFixture(t, "I run")

			switch name {
			case "ObservationSplitEndDoesNotCreateSuppression":
				content := "[PERSON] enjoys tea"
				observation := observationOwnerRow(t, f.store, in.PersonID, content)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				ended := observationDecideAsActor(t, f.store, observation, personobs.DecisionActionEnd, "api")
				require.Equal(personobs.StatusSuperseded, ended.Status)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				assert.Equal(personobs.StatusSuperseded, observationGet(t, f.store, observation).Status)
				absorbedSuppressions, err := f.store.ListObservationSuppressions(t.Context(), newPersonID)
				require.NoError(err)
				assert.Empty(absorbedSuppressions)
				survivorSuppressions, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
				require.NoError(err)
				assert.Empty(survivorSuppressions)
			case "ObservationSplitPreservesPostMergeOwnerEndDecision":
				content := "[PERSON] runs"
				kept := observationOwnerRow(t, f.store, f.bobPersonID, content)
				absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
				key := personobs.ContentKey(personobs.LevelExplicit, "", content)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)

				end := time.Date(2026, time.July, 4, 0, 0, 0, 0, time.UTC)
				current := observationGet(t, f.store, absorbed)
				_, err := f.store.DecidePersonObservation(t.Context(), personobs.Decision{ObservationID: absorbed, Action: personobs.DecisionActionEnd, ExpectedUpdatedAt: current.UpdatedAt, EndAt: &end, Actor: "owner"})
				require.NoError(err)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				ended := observationGet(t, f.store, absorbed)
				assert.Equal(newPersonID, ended.PersonID)
				assert.Equal(personobs.StatusSuperseded, ended.Status)
				assert.Equal(personobs.StatusReasonOwnerSuperseded, ended.StatusReason)
				require.NotNil(ended.ValidUntil)
				assert.True(end.Equal(*ended.ValidUntil))
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, kept).Status)
				var absorbedSuppressions, survivorSuppressions int
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), newPersonID, key).Scan(&absorbedSuppressions))
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_suppressions
		WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), f.bobPersonID, key).Scan(&survivorSuppressions))
				assert.Zero(absorbedSuppressions)
				assert.Zero(survivorSuppressions)
			}
		})
	}
}

func TestObservationSplitPreservesReaffirmedSensitivityWithoutCategories(t *testing.T) {
	for _, name := range []string{"ObservationSplitPreservesReaffirmedSensitivityWithoutCategories", "ObservationSplitPreservesMergeAddedCategoryAfterReinforcement", "ObservationSplitRetainsIndependentMachineSensitivity"} {
		t.Run(name, func(t *testing.T) {

			switch name {
			case "ObservationSplitPreservesReaffirmedSensitivityWithoutCategories":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] runs"
				kept := observationOwnerRow(t, f.store, f.bobPersonID, content)
				incoming := observationOwnerRow(t, f.store, in.PersonID, content)
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`UPDATE person_observations SET sensitive=TRUE WHERE id=?`), incoming)
				require.NoError(err)

				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				merged := observationGet(t, f.store, kept)
				require.True(merged.Sensitive)
				require.Empty(merged.Categories)

				reaffirmed, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{
					PersonID: f.bobPersonID, Content: content, Actor: "api",
				})
				require.NoError(err)
				require.Equal(kept, reaffirmed.ID)

				_ = observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, kept)
				assert.True(restored.Sensitive)
				assert.Empty(restored.Categories)
			case "ObservationSplitPreservesMergeAddedCategoryAfterReinforcement":
				assert := assert.New(t)
				require := require.New(t)
				f, in, _ := observationBatchFixture(t, "I run")
				content := "[PERSON] remembers"
				absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
				kept := observationOwnerRow(t, f.store, f.bobPersonID, content)
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_categories(observation_id,category,source)
		VALUES(?,'health','owner')`), absorbed)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`UPDATE person_observations SET sensitive=TRUE WHERE id=?`), absorbed)
				require.NoError(err)

				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				reinforced := personobs.BatchInput{PersonID: f.bobPersonID, Proposals: []personobs.ProposedObservation{{
					Level: personobs.LevelExplicit, Origin: personobs.OriginOwner, Kind: personobs.KindState,
					Content: content, ConfidenceBP: 1000, ModelCategories: []personobs.Category{personobs.CategoryHealth},
				}}}
				result := applyObservationInput(t, f.store, reinforced, 0)
				require.Len(result.Items, 1)
				require.Equal("reinforced", result.Items[0].Outcome)
				require.Equal(kept, result.Items[0].ObservationID)

				observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, kept)
				assert.Contains(restored.Categories, personobs.CategoryHealth)
				assert.True(restored.Sensitive)
			case "ObservationSplitRetainsIndependentMachineSensitivity":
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
		})
	}
}

func TestObservationMergeCollisionPromotesSurvivorMachineRowToOwner(t *testing.T) {
	for _, name := range []string{"ObservationMergeCollisionPromotesSurvivorMachineRowToOwner", "ObservationSplitPreservesPostMergeOwnerAssertionOfCollision", "ObservationSplitRefreshesEvidenceSupportAfterCollision", "ObservationSplitDoesNotRestoreCitationForDeletedObservation", "ObservationProtectedCopyCollisionPromotesSurvivorMachineRow"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			switch name {
			case "ObservationMergeCollisionPromotesSurvivorMachineRowToOwner":
				f, _, _ := observationBatchFixture(t, "I run")
				kept := insertMachineObservationForMerge(
					t, f, f.bobPersonID, "merge-survivor", "merge-survivor-evidence",
				)
				dependent := observationMergeDependent(
					t, f.store, f.bobPersonID, kept, "[PERSON] has a memory",
				)
				err := observationSetClock(t, f.store, f.bobPersonID, 2)
				require.NoError(err)
				incoming := observationOwnerRow(t, f.store, f.alicePersonID, "[PERSON] remembers")
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET pinned=TRUE,owner_state='confirmed' WHERE id=?`), incoming)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_categories(observation_id,category,source)
		VALUES(?,'health','owner')`), incoming)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET sensitive=TRUE WHERE id=?`), incoming)
				require.NoError(err)

				merge := observationMerge(t, f.store, f.bobPersonID, f.alicePersonID)
				moved := observationGet(t, f.store, kept)
				assert.Equal(personobs.OriginOwner, moved.Origin)
				assert.Nil(moved.GenerationID)
				assert.Empty(moved.ProgramFingerprint)
				assert.Equal(personfacts.DirectOther, moved.Directness)
				assert.Empty(moved.SupportFlag)
				assert.Len(moved.Evidence, 1)
				assert.True(moved.Pinned)
				assert.Equal(personobs.OwnerStateConfirmed, moved.OwnerState)
				assert.True(moved.Sensitive)
				assert.Contains(moved.Categories, personobs.CategoryHealth)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, dependent).Status)
				assert.True(observationGet(t, f.store, dependent).Sensitive)
				assert.Contains(observationGet(t, f.store, dependent).Categories, personobs.CategoryHealth)
				assert.Equal(personobs.StatusSuperseded, observationGet(t, f.store, incoming).Status)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, kept)
				assert.Equal(personobs.OriginExtraction, restored.Origin)
				assert.False(restored.Sensitive)
				assert.NotContains(restored.Categories, personobs.CategoryHealth)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, dependent).Status)
				assert.False(observationGet(t, f.store, dependent).Sensitive)
				assert.NotContains(observationGet(t, f.store, dependent).Categories, personobs.CategoryHealth)
				assert.Len(restored.Evidence, 1)
				assert.Equal(newPersonID, observationGet(t, f.store, incoming).PersonID)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, incoming).Status)
				assert.True(observationGet(t, f.store, incoming).Sensitive)
				assert.Contains(observationGet(t, f.store, incoming).Categories, personobs.CategoryHealth)
			case "ObservationSplitPreservesPostMergeOwnerAssertionOfCollision":
				f, _, _ := observationBatchFixture(t, "I run")
				kept := insertMachineObservationForMerge(
					t, f, f.bobPersonID, "owner-reassert-merge", "owner-reassert-evidence",
				)
				incoming := observationOwnerRow(t, f.store, f.alicePersonID, "[PERSON] remembers")
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`UPDATE person_observations SET pinned=TRUE,owner_state='confirmed' WHERE id=?`), incoming)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`INSERT INTO person_observation_categories(observation_id,category,source) VALUES(?,'health','owner')`), incoming)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`UPDATE person_observations SET sensitive=TRUE WHERE id=?`), incoming)
				require.NoError(err)

				merge := observationMerge(t, f.store, f.bobPersonID, f.alicePersonID)
				confirmed, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{
					PersonID: f.bobPersonID, Content: "[PERSON] remembers", Actor: "api",
				})
				require.NoError(err)
				require.Equal(kept, confirmed.ID)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, kept)
				assert.Equal(f.bobPersonID, restored.PersonID)
				assert.Equal(personobs.OriginOwner, restored.Origin)
				assert.Nil(restored.GenerationID)
				assert.Len(restored.Evidence, 1)
				assert.Equal(personobs.OwnerStateConfirmed, restored.OwnerState)
				assert.Contains(restored.Categories, personobs.CategoryHealth)
				assert.True(restored.Sensitive)
				assert.NotEqual(newPersonID, restored.PersonID)
			case "ObservationSplitRefreshesEvidenceSupportAfterCollision":
				f, in, _ := observationBatchFixture(t, "I run")
				kept := insertMachineObservationForMerge(
					t, f, f.bobPersonID, "split-collision", "split-collision-evidence",
				)
				dependent := observationMergeDependent(
					t, f.store, f.bobPersonID, kept, "[PERSON] has a memory",
				)
				err := observationSetClock(t, f.store, f.bobPersonID, 2)
				require.NoError(err)
				incoming := observationOwnerRow(t, f.store, in.PersonID, "[PERSON] remembers")
				statusUpdate := observationStatusInput(t, f.store, f.bobPersonID, kept, false, 7)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)

				assert.Equal(personobs.StatusActive, observationGet(t, f.store, kept).Status)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, dependent).Status)
				_, err = f.store.ApplyPersonFactGenerationContext(t.Context(), statusUpdate, nil)
				require.NoError(err)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, kept).Status)

				observationSplit(t, f.store, merge, f.aliceID)
				withdrawn := observationGet(t, f.store, kept)
				assert.Equal(personobs.OriginExtraction, withdrawn.Origin)
				assert.Zero(withdrawn.SupportedCount)
				assert.Equal(personobs.StatusUnsupported, withdrawn.Status)
				assert.Equal(personobs.StatusReasonEvidenceUnsupported, withdrawn.StatusReason)
				assert.Equal(personobs.StatusUnsupported, observationGet(t, f.store, dependent).Status)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, incoming).Status)
			case "ObservationSplitDoesNotRestoreCitationForDeletedObservation":
				f, in, _ := observationBatchFixture(t, "I run")
				kept := insertMachineObservationForMerge(
					t, f, f.bobPersonID, "deleted-citation-merge", "deleted-citation-evidence",
				)
				content := "[PERSON] remembers"
				err := observationSetClock(t, f.store, f.bobPersonID, 1)
				require.NoError(err)
				incoming := observationOwnerRow(t, f.store, in.PersonID, content)
				merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
				assert.Equal(personobs.OriginOwner, observationGet(t, f.store, kept).Origin)

				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(
					`DELETE FROM person_observations WHERE id=?`), kept)
				require.NoError(err)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				assert.Equal(newPersonID, observationGet(t, f.store, incoming).PersonID)
				var citationCount int
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT COUNT(*) FROM person_observation_evidence WHERE observation_id=?`), kept).Scan(&citationCount))
				assert.Zero(citationCount)
			case "ObservationProtectedCopyCollisionPromotesSurvivorMachineRow":
				f, in, generation := observationBatchFixture(t, "I run")
				root := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
				derived := observationDerived(t, f.store, in, generation, personobs.LevelDeductive, "[PERSON] remembers", root)
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observations SET owner_state='confirmed',sensitive=TRUE WHERE id=?`), derived)
				require.NoError(err)
				_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_observation_categories(observation_id,category,source)
		VALUES(?,'health','owner')`), derived)
				require.NoError(err)
				kept := insertMachineObservationForMerge(
					t, f, f.bobPersonID, "protected-merge-survivor", "protected-merge-survivor-evidence",
				)
				err = observationSetClock(t, f.store, f.bobPersonID, 1)
				require.NoError(err)

				merge := observationMerge(t, f.store, f.bobPersonID, f.alicePersonID)
				var copyID int64
				require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT observation_id FROM person_observation_events
		WHERE event='merge-converted' AND related_observation_id=?`), derived).Scan(&copyID))
				moved := observationGet(t, f.store, kept)
				assert.Equal(personobs.OriginOwner, moved.Origin)
				assert.Nil(moved.GenerationID)
				assert.Len(moved.Evidence, 1)
				assert.True(moved.Sensitive)
				assert.Contains(moved.Categories, personobs.CategoryHealth)
				assert.Equal(personobs.StatusSuperseded, observationGet(t, f.store, copyID).Status)

				newPersonID := observationSplit(t, f.store, merge, f.aliceID)
				restored := observationGet(t, f.store, kept)
				assert.Equal(personobs.OriginExtraction, restored.Origin)
				assert.Len(restored.Evidence, 1)
				assert.NotContains(restored.Categories, personobs.CategoryHealth)
				assert.Equal(newPersonID, observationGet(t, f.store, copyID).PersonID)
				assert.Equal(personobs.StatusActive, observationGet(t, f.store, copyID).Status)
			}
		})
	}
}

func observationSetClock(t *testing.T, st *store.Store, personID, sequence int64) error {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_observation_clocks(person_id,last_sequence) VALUES(?,?) ON CONFLICT(person_id) DO UPDATE SET last_sequence=CASE WHEN person_observation_clocks.last_sequence < excluded.last_sequence THEN excluded.last_sequence ELSE person_observation_clocks.last_sequence END`), personID, sequence)
	return err
}
