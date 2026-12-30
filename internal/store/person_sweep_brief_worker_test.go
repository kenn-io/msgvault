package store_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func briefPacketEventContextEvents(t *testing.T, packet map[string]any) []any {
	t.Helper()
	context, ok := packet["brief_context"].(map[string]any)
	require.True(t, ok, "brief packet must carry event context")
	events, exists := context["events"]
	require.True(t, exists)
	if events == nil {
		return nil
	}
	list, ok := events.([]any)
	require.True(t, ok)
	return list
}

func TestPersonSweepWorkerLeavesOwnerAttributesAlone(t *testing.T) {
	f := brieftest.New(t, "owner-fields")
	st, personID := f.Journal.Store, f.Journal.AlicePersonID
	for slug, value := range map[string]store.AttributeValue{
		store.AttributeSlugContactFrequency: {Type: store.AttributeValueInteger, Integer: new(int64(14))},
		store.AttributeSlugPersonality:      {Type: store.AttributeValueText, Text: new("patient")},
	} {
		_, err := st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: slug, Value: value, Source: store.ProvenanceUser,
		})
		require.NoError(t, err)
	}
	before, err := st.ListPersonAttributeValuesContext(t.Context(), personID, store.PersonAttributeQuery{})
	require.NoError(t, err)
	require.Len(t, before, 2)
	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.PeopleSucceeded)
	require.NotEmpty(t, f.Runner.ExtractionInput)
	require.Len(t, f.Runner.BriefPackets, 1)
	brief, err := json.Marshal(f.Runner.BriefPackets[0])
	require.NoError(t, err)
	for _, input := range []string{f.Runner.ExtractionInput, string(brief)} {
		assert.NotContains(t, input, store.AttributeUniversalIDContactFrequency)
		assert.NotContains(t, input, store.AttributeUniversalIDPersonality)
		assert.Contains(t, input, store.AttributeUniversalIDPrimaryChannel)
	}
	after, err := st.ListPersonAttributeValuesContext(t.Context(), personID, store.PersonAttributeQuery{})
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// TestPersonSweepWorkerStoresARealBriefThroughApplyPersonSweep is the
// worker-to-store seam: a brief the real ParseBrief and RenderBrief produced,
// over a real archive window, committed by the real ApplyPersonSweep.
func TestPersonSweepWorkerStoresARealBriefThroughApplyPersonSweep(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.New(t, "brief-e2e")
	st := f.Journal.Store
	personID := f.Journal.AlicePersonID

	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	requirements.Equal(1, f.Runner.BriefRequests, "exactly one brief call, no repair")
	requirements.Len(result.People, 1)
	checks.Equal("attempt-brief-e2e", result.People[0].AttemptID)
	checks.Equal(1, result.People[0].BriefVersion)
	checks.Empty(result.People[0].BriefFailureClass)

	stored, err := st.GetPersonBriefContext(t.Context(), personID, 0)
	requirements.NoError(err)
	checks.Equal(1, stored.Version)
	checks.Equal(store.PersonBriefStatusCurrent, stored.Status)
	checks.Equal(peoplesweep.BriefProgramID, stored.ProgramID)
	checks.Equal(peoplesweep.BriefProgramFingerprint(), stored.ProgramFingerprint)
	checks.Equal(peoplesweep.BriefRendererPolicyV2, stored.RendererPolicy)
	checks.Contains(stored.RenderedText, "Last time you talked")
	checks.Equal(string(f.Config.Providers["default"].Protocol), stored.Provider)
	checks.Equal("provider-v1", stored.ProviderVersion)
	checks.Equal("gpt-test", stored.Model)
	checks.Equal("model-v1", stored.ModelVersion)
	checks.Zero(stored.DroppedItemCount, "a well-evidenced brief drops nothing")

	// The structure re-validates against the frozen schema it was stored under.
	var structured map[string]any
	requirements.NoError(json.Unmarshal(stored.Structured, &structured))
	checks.Len(structured["highlights"], 1)
	checks.Len(structured["follow_ups"], 1)
	checks.Empty(structured["appreciations"])

	var boundary peoplesweep.BriefBoundary
	requirements.NoError(json.Unmarshal(stored.Boundary, &boundary))
	highWater := brieftest.LatestSweepSequence(t, st)
	checks.Equal(highWater, boundary.ThroughSequence,
		"the boundary records the archive high water the plan captured")
	checks.Equal(2, boundary.ItemCount)
	checks.Equal([]string{"conversation_text"}, boundary.Lanes)

	pointers, err := st.ListPersonBriefEvidenceContext(t.Context(), stored.ID)
	requirements.NoError(err)
	requirements.Len(pointers, 1, "the brief cited one item, so it has one pointer")
	checks.Zero(pointers[0].Ordinal)
	checks.True(pointers[0].Supported)
	checks.NotEmpty(pointers[0].SourceRef)
	var evidencePerson int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT person_id FROM person_fact_evidence WHERE id = ?`),
		pointers[0].EvidenceID).Scan(&evidencePerson))
	checks.Equal(personID, evidencePerson,
		"the pointer references a real person_fact_evidence row for this person")

	var briefClaims int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM person_fact_claims
		WHERE person_id = ? AND generation_id = ? AND origin = 'brief'`),
		personID, stored.GenerationID).Scan(&briefClaims))
	checks.Zero(briefClaims, "brief suggestions must not enter the profile fact ledger")
	checks.Zero(result.ProjectedWrites, "a brief suggestion must not change the curated profile")
	checks.Len(structured["possible_attributes"], 1, "the saved brief retains the suggestion")

	var attemptStatus, briefFailureClass string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT status, brief_failure_class FROM person_sweep_attempts WHERE id = ?`),
		"attempt-brief-e2e").Scan(&attemptStatus, &briefFailureClass))
	checks.Equal("succeeded", attemptStatus)
	checks.Empty(briefFailureClass)

	var briefBatches int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM person_sweep_batches
		WHERE attempt_id = ? AND purpose = 'brief' AND status = 'succeeded'`),
		"attempt-brief-e2e").Scan(&briefBatches))
	checks.Equal(1, briefBatches, "the brief call is reconciled like any other")
}

// The status-only case: no changed seed, so extraction runs no batch, and the
// brief call is the only provider work in the attempt. The generation must
// still carry the provider identity rather than the host-only one.
func TestPersonSweepWorkerStoresABriefOnAStatusOnlyAttemptThroughApplyPersonSweep(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.New(t, "brief-e2e-status")
	st := f.Journal.Store
	personID := f.Journal.AlicePersonID

	// Sweep the two in-range messages, then journal one more change the profile
	// cannot use: a message dated before source_since. The optimistic cursor
	// still advances over it, so the attempt has real cursor progress and no
	// changed seed — a genuine status-only extraction. The brief window works
	// from event time rather than the cursor, so it still sees the two
	// in-range messages.
	profile, err := f.Config.Profile()
	requirements.NoError(err)
	sweepCursorsToHighWater(t, st, personID, profile, f.Now)
	f.Journal.InsertMessage(t, "brief-e2e-status-out-of-range", "chat", f.Journal.AliceID,
		time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC))

	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	requirements.Len(result.People, 1)
	checks.Equal(1, result.People[0].BriefVersion)

	stored, err := st.GetPersonBriefContext(t.Context(), personID, 0)
	requirements.NoError(err)
	var provider, model string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT provider, model FROM person_fact_generations WHERE id = ?`),
		stored.GenerationID).Scan(&provider, &model))
	checks.NotEqual(peoplesweep.StatusOnlyProvider, provider,
		"a completed brief call makes the generation a provider generation")
	checks.Equal("gpt-test", model)

	// The extraction half really did run no batch: the brief is the only
	// provider call in the attempt, and it took ordinal zero.
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT batch_ordinal, call_ordinal, purpose FROM person_sweep_batches
		WHERE attempt_id = ? ORDER BY batch_ordinal, call_ordinal`),
		"attempt-brief-e2e-status")
	requirements.NoError(err)
	defer func() { requirements.NoError(rows.Close()) }()
	coordinates := make([]peoplesweep.ProviderCallCoordinate, 0, 1)
	for rows.Next() {
		var coordinate peoplesweep.ProviderCallCoordinate
		requirements.NoError(rows.Scan(&coordinate.BatchOrdinal,
			&coordinate.CallOrdinal, &coordinate.Purpose))
		coordinates = append(coordinates, coordinate)
	}
	requirements.NoError(rows.Err())
	checks.Equal([]peoplesweep.ProviderCallCoordinate{{BatchOrdinal: 0, CallOrdinal: 0,
		Purpose: peoplesweep.ProviderCallPurposeBrief}}, coordinates)
}

// A manual force for a person who is not enrolled is refused before any work is
// published and before any provider call is paid for.
func TestPersonSweepWorkerRefusesAForcedBriefForAnUnenrolledPersonEndToEnd(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.New(t, "brief-e2e-unenrolled")
	st := f.Journal.Store
	personID := f.Journal.AlicePersonID
	_, err := st.SetPersonBriefEnrollmentContext(t.Context(), personID, false, "test-owner", false)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`DELETE FROM person_sweep_work WHERE person_id = ?`), personID)
	requirements.NoError(err)

	_, err = f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	requirements.ErrorIs(err, peoplesweep.ErrPersonBriefNotEnrolled)
	checks.Zero(f.Runner.BriefRequests, "and pays for no provider call")

	var workRows, runRows int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM person_sweep_work WHERE person_id = ?`), personID).Scan(&workRows))
	checks.Zero(workRows, "an unenrolled person must not have work published")
	requirements.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_sweep_runs`).Scan(&runRows))
	checks.Zero(runRows, "a request that cannot produce a brief starts no run")
}

// sweepCursorsToHighWater marks one person's sweep as fully caught up: the
// optimistic cursor at the journal high water, reconciliation complete, and a
// recent backstop. It is the durable state a finished scheduled sweep leaves.
func sweepCursorsToHighWater(
	t *testing.T, st *store.Store, personID int64, profile peoplesweep.ProviderProfile, now time.Time,
) {
	t.Helper()
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), profile.AllowSensitive)
	require.NoError(t, err)
	keys := make([]peoplesweep.CursorKey, 0, len(profile.AllowedSources))
	for _, lane := range profile.AllowedSources {
		keys = append(keys, peoplesweep.CursorKey{PersonID: personID, SourceLane: lane,
			ProgramFingerprint: peoplesweep.ProgramFingerprint(),
			CatalogFingerprint: catalog.Fingerprint})
	}
	_, err = sweep.New(st.Core()).EnsurePersonSweepCursors(t.Context(), keys)
	require.NoError(t, err)
	result, err := st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE person_sweep_cursors
		SET optimistic_sequence = ?, reconciliation_complete = TRUE,
		    reconcile_after_key = reconcile_upper_key, last_backstop_at = ?
		WHERE person_id = ?`), brieftest.LatestSweepSequence(t, st), now, personID)
	require.NoError(t, err)
	changed, err := result.RowsAffected()
	require.NoError(t, err)
	require.Positive(t, changed, "the person must already have sweep cursors")
}

func TestPersonSweepWorkerSchedulesBriefForCaughtUpPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-caught-up")
	profile, err := f.Config.Profile()
	require.NoError(err)
	sweepCursorsToHighWater(t, f.Journal.Store, f.Journal.AlicePersonID, profile, f.Now)
	_, err = f.Journal.Store.DB().ExecContext(t.Context(), `DELETE FROM person_sweep_work`)
	require.NoError(err)
	ids := 0
	f.Worker.NewID = func() string {
		ids++
		return fmt.Sprintf("scheduled-caught-up-%d", ids)
	}
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1,
		Brief: peoplesweep.BriefModeSkip,
	}
	skipped, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	assert.Zero(skipped.PeopleAttempted)
	request.Brief = peoplesweep.BriefModeAuto
	f.Worker.Config.Brief.Enabled = new(false)
	disabled, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	assert.Zero(disabled.PeopleAttempted)
	f.Worker.Config.Brief.Enabled = new(true)
	result, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(result.People, 1)
	assert.Equal(1, result.People[0].BriefVersion)
}

func TestPersonSweepWorkerSchedulesBriefWhenIntervalElapsesAfterExtraction(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-interval")
	now := f.Now
	f.Worker.Clock = func() time.Time { return now }
	f.Worker.Config.Brief.MinInterval = 2 * time.Hour
	ids := 0
	f.Worker.NewID = func() string {
		ids++
		return fmt.Sprintf("scheduled-interval-%d", ids)
	}
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1,
	}
	first, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(first.People, 1)
	require.Equal(1, first.People[0].BriefVersion)
	profile, err := f.Config.Profile()
	require.NoError(err)
	sweepCursorsToHighWater(t, f.Journal.Store, f.Journal.AlicePersonID, profile, now)
	now = now.Add(time.Hour)
	message := f.Journal.InsertMessage(t, "scheduled-interval-new", "chat", f.Journal.AliceID, now)
	f.Journal.AddBody(t, message, "The first week went well")
	extraction, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(extraction.People, 1)
	assert.Zero(extraction.People[0].BriefVersion, "new activity is extracted before the brief interval")
	now = now.Add(time.Hour)
	due, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(due.People, 1)
	assert.Equal(2, due.People[0].BriefVersion, "elapsed interval schedules the already extracted activity")
}

func TestPersonSweepWorkerSchedulesRejectedBriefWithoutNewActivity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-rejected")
	ids := 0
	f.Worker.NewID = func() string {
		ids++
		return fmt.Sprintf("scheduled-rejected-%d", ids)
	}
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1,
	}
	first, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(first.People, 1)
	require.Equal(1, first.People[0].BriefVersion)
	profile, err := f.Config.Profile()
	require.NoError(err)
	sweepCursorsToHighWater(t, f.Journal.Store, f.Journal.AlicePersonID, profile, f.Now)
	_, err = f.Journal.Store.RejectPersonBriefContext(t.Context(), f.Journal.AlicePersonID, 0,
		"The summary missed the point", f.Now)
	require.NoError(err)
	regenerated, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(regenerated.People, 1)
	assert.Equal(2, regenerated.People[0].BriefVersion)
}

func TestPersonSweepWorkerDoesNotRestoreRejectedEventMemoryFromAnInFlightWindow(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "rejected-event-memory-race")
	st, personID := f.Journal.Store, f.Journal.AlicePersonID
	quote := "I am moving to Riverton on September 10."
	message := f.Journal.InsertMessage(t, "rejected-event-memory-race", "chat",
		f.Journal.AliceID, time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC))
	f.Journal.AddBody(t, message, quote)
	f.Runner.Candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, quote, "2026-09-10", "their move", "How did the move go?")
	}
	f.Worker.Clock = func() time.Time { return f.Now }
	id := 0
	f.Worker.NewID = func() string {
		id++
		return fmt.Sprintf("rejected-event-memory-race-%d", id)
	}
	request := peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce}
	first, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(first.People, 1)
	assert.Equal(1, first.People[0].BriefVersion)
	prior, err := st.GetPersonBriefContext(t.Context(), personID, 1)
	require.NoError(err)
	var priorBoundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(prior.Boundary, &priorBoundary))
	require.Len(priorBoundary.EventMemory, 1)

	f.Runner.Candidate = nil
	newMessage := f.Journal.InsertMessage(t, "rejected-event-memory-new-activity", "chat",
		f.Journal.AliceID, f.Now.Add(-time.Hour))
	f.Journal.AddBody(t, newMessage, "I started a new role yesterday.")
	f.Runner.AfterBrief = func() {
		rejected, rejectErr := st.RejectPersonBriefContext(t.Context(), personID, 0,
			"The event question was not wanted", f.Now)
		require.NoError(rejectErr)
		assert.Equal(prior.Version, rejected.Version)
	}
	second, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(second.People, 1)
	assert.Zero(second.People[0].BriefVersion,
		"a result based on rejected event memory is not stored")
	assert.Equal(peoplesweep.FailureInvalidOutput, second.People[0].BriefFailureClass)
	require.Len(f.Runner.BriefPackets, 2)
	assert.Len(briefPacketEventContextEvents(t, f.Runner.BriefPackets[1]), 1,
		"the rejected event was present in the in-flight packet")
	rejected, err := st.GetPersonBriefContext(t.Context(), personID, 1)
	require.NoError(err)
	assert.Equal(store.PersonBriefStatusRejected, rejected.Status)
	versions, err := st.ListPersonBriefVersionsContext(t.Context(), personID, 0, 10)
	require.NoError(err)
	require.Len(versions, 1, "the rejected version remains the only stored version")

	f.Runner.AfterBrief = nil
	f.Now = f.Now.Add(time.Hour)
	third, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(third.People, 1)
	assert.Equal(2, third.People[0].BriefVersion)
	require.Len(f.Runner.BriefPackets, 3)
	assert.Empty(briefPacketEventContextEvents(t, f.Runner.BriefPackets[2]),
		"a later retry starts without the rejected event memory")
	current, err := st.GetPersonBriefContext(t.Context(), personID, 0)
	require.NoError(err)
	var currentBoundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(current.Boundary, &currentBoundary))
	assert.Empty(currentBoundary.EventMemory)
}

func TestPersonSweepWorkerReconsidersBriefDeferredByBudget(t *testing.T) {
	for _, retry := range []string{"due", "forced"} {
		t.Run(retry, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := brieftest.New(t, "scheduled-budget-"+retry)
			st, personID := f.Journal.Store, f.Journal.AlicePersonID
			f.Worker.Clock = func() time.Time { return time.Now().UTC() }
			f.Worker.Config.RetryBase, f.Worker.Config.RetryMax = time.Hour, 4*time.Hour
			ids := 0
			f.Worker.NewID = func() string {
				ids++
				return fmt.Sprintf("scheduled-budget-%s-%d", retry, ids)
			}
			f.Worker.Config.Budgets.MaxRequestsPerPerson = 1
			request := peoplesweep.RunRequest{
				Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1,
			}
			deferred, err := f.Worker.Run(t.Context(), request)
			require.NoError(err)
			require.Len(deferred.People, 1)
			require.Equal(peoplesweep.FailureBudget, deferred.People[0].BriefFailureClass)
			assert.Equal(1, deferred.PeopleSucceeded, "extraction still succeeds")
			assert.Zero(deferred.People[0].BriefVersion)
			var count int
			var failure string
			var backedOff bool
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT attempt_count, last_failure_class, available_at > CURRENT_TIMESTAMP
				FROM person_sweep_work WHERE person_id = ?`), personID).Scan(&count, &failure, &backedOff))
			assert.Equal(1, count)
			assert.Equal(string(peoplesweep.FailureBudget), failure)
			assert.True(backedOff)
			profile, err := f.Config.Profile()
			require.NoError(err)
			sweepCursorsToHighWater(t, st, personID, profile, time.Now().UTC())
			f.Worker.Config.Budgets.MaxRequestsPerPerson = 2
			waiting, err := f.Worker.Run(t.Context(), request)
			require.NoError(err)
			assert.Zero(waiting.PeopleAttempted, "reconciliation must preserve brief retry backoff")
			message := f.Journal.InsertMessage(t, "during-brief-backoff-"+retry, "chat", f.Journal.AliceID, time.Now().UTC())
			f.Journal.AddBody(t, message, "The new role is going well")
			waiting, err = f.Worker.Run(t.Context(), request)
			require.NoError(err)
			require.Zero(waiting.PeopleAttempted, "new journal activity must not bypass brief retry backoff")
			var dirtyThrough int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT dirty_through_sequence FROM person_sweep_work WHERE person_id = ?`), personID).Scan(&dirtyThrough))
			assert.Equal(brieftest.LatestSweepSequence(t, st), dirtyThrough, "new activity remains queued")
			if retry == "forced" {
				request.Kind, request.PersonID, request.Brief = peoplesweep.RunManual, personID, peoplesweep.BriefModeForce
			} else {
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(
					`UPDATE person_sweep_work SET available_at = ? WHERE person_id = ?`), time.Now().UTC().Add(-time.Hour), personID)
				require.NoError(err)
			}
			retried, err := f.Worker.Run(t.Context(), request)
			require.NoError(err)
			require.Len(retried.People, 1)
			assert.Equal(1, retried.People[0].BriefVersion)
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT COUNT(*) FROM person_sweep_work WHERE person_id = ? AND last_failure_class <> ''`), personID).Scan(&count))
			assert.Zero(count, "successful generation clears retry failure state")
		})
	}
}

func TestPersonSweepWorkerDoesNotScheduleCaughtUpBriefWithoutEvidence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-no-evidence")
	_, err := f.Journal.Store.DB().ExecContext(t.Context(), f.Journal.Store.Rebind(
		`UPDATE sources SET source_type = 'gmail' WHERE id = ?`), f.Journal.SourceID)
	require.NoError(err)
	profile, err := f.Config.Profile()
	require.NoError(err)
	sweepCursorsToHighWater(t, f.Journal.Store, f.Journal.AlicePersonID, profile, f.Now)
	_, err = f.Journal.Store.DB().ExecContext(t.Context(), `DELETE FROM person_sweep_work`)
	require.NoError(err)
	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1,
	})
	require.NoError(err)
	assert.Zero(result.PeopleAttempted, "an email-only archive cannot produce a brief")
}

func TestPersonSweepWorkerSchedulesBriefBeyondFirstTrackedPage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-page")
	st := f.Journal.Store
	_, err := st.SetPersonBriefEnrollmentContext(t.Context(), f.Journal.AlicePersonID, false, "test-owner", false)
	require.NoError(err)
	_, err = st.SetPersonBriefEnrollmentContext(t.Context(), f.Journal.BobPersonID, true, "test-owner", true)
	require.NoError(err)
	message := f.Journal.InsertMessage(t, "scheduled-page-bob", "chat", f.Journal.BobID, f.Now)
	f.Journal.AddBody(t, message, "I finished the move")
	profile, err := f.Config.Profile()
	require.NoError(err)
	for _, personID := range []int64{f.Journal.AlicePersonID, f.Journal.BobPersonID} {
		sweepCursorsToHighWater(t, st, personID, profile, f.Now)
	}
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM person_sweep_work`)
	require.NoError(err)
	f.Worker.Config.WorkBatchSize = 1
	ids := 0
	f.Worker.NewID = func() string {
		ids++
		return fmt.Sprintf("scheduled-page-%d", ids)
	}
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, Limit: 1,
		PersonID: f.Journal.AlicePersonID,
	}
	scoped, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	assert.Zero(scoped.PeopleAttempted)
	var queued int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_sweep_work`).Scan(&queued))
	assert.Zero(queued, "a person-scoped run does not publish another person's brief work")
	request.Kind, request.PersonID = peoplesweep.RunScheduled, 0
	result, err := f.Worker.Run(t.Context(), request)
	require.NoError(err)
	require.Len(result.People, 1)
	assert.Equal(f.Journal.BobPersonID, result.People[0].PersonID)
	assert.Equal(1, result.People[0].BriefVersion)
}

func TestPersonSweepWorkerBriefAdmissionFailureKeepsOtherExtractionWork(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "scheduled-admission")
	_, err := f.Journal.Store.SetPersonTrackingContext(t.Context(), f.Journal.BobPersonID, true)
	require.NoError(err)
	message := f.Journal.InsertMessage(t, "scheduled-admission-bob", "chat", f.Journal.BobID, f.Now)
	f.Journal.AddBody(t, message, "I finished the move")
	f.Worker.Config.Brief.MaxBytes = 1
	ids := 0
	f.Worker.NewID = func() string {
		ids++
		return fmt.Sprintf("scheduled-admission-%d", ids)
	}
	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 2,
	})
	require.NoError(err)
	require.Len(result.People, 2)
	for _, person := range result.People {
		assert.NotEmpty(person.CursorAdvances, "both people's extraction progress commits")
		if person.PersonID == f.Journal.AlicePersonID {
			assert.NotEmpty(person.BriefFailureClass, "the oversized brief is a per-person outcome")
			assert.Zero(person.BriefVersion)
		} else {
			assert.Equal(f.Journal.BobPersonID, person.PersonID)
			assert.Empty(person.BriefFailureClass)
		}
	}
}

func TestPersonSweepWorkerDiscardsObsoleteBriefRetry(t *testing.T) {
	for _, mode := range []string{"unenrolled", "disabled"} {
		for _, newActivity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/new_activity=%t", mode, newActivity), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				f := brieftest.New(t, "obsolete-brief")
				st, personID := f.Journal.Store, f.Journal.AlicePersonID
				f.Worker.Clock = func() time.Time { return time.Now().UTC() }
				ids := 0
				f.Worker.NewID = func() string {
					ids++
					return fmt.Sprintf("obsolete-brief-%d", ids)
				}
				f.Worker.Config.Budgets.MaxRequestsPerPerson = 1
				request := peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled,
					Mode: peoplesweep.RunIncremental, Limit: 1}
				first, err := f.Worker.Run(t.Context(), request)
				require.NoError(err)
				require.Len(first.People, 1)
				require.Equal(peoplesweep.FailureBudget, first.People[0].BriefFailureClass)
				profile, err := f.Config.Profile()
				require.NoError(err)
				sweepCursorsToHighWater(t, st, personID, profile, time.Now().UTC())
				if mode == "unenrolled" {
					_, err = st.SetPersonBriefEnrollmentContext(t.Context(), personID, false, "", false)
					require.NoError(err)
				} else {
					f.Worker.Config.Brief.Enabled = new(false)
				}
				if newActivity {
					message := f.Journal.InsertMessage(t, "after-brief-disabled", "chat", f.Journal.AliceID, time.Now().UTC())
					f.Journal.AddBody(t, message, "The new role is going well")
				}
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(
					`UPDATE person_sweep_work SET available_at = ? WHERE person_id = ?`), time.Now().UTC().Add(-time.Hour), personID)
				require.NoError(err)
				callsBefore := f.Runner.ExtractionRequests
				result, err := f.Worker.Run(t.Context(), request)
				require.NoError(err, "obsolete brief work must finish without another retry")
				assert.Equal(1, result.PeopleSucceeded)
				assert.Zero(f.Runner.BriefRequests)
				if newActivity {
					assert.Greater(f.Runner.ExtractionRequests, callsBefore, "real extraction work must still run")
				} else {
					assert.Equal(callsBefore, f.Runner.ExtractionRequests, "idle work must not call the provider")
				}
				var remaining int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
					`SELECT COUNT(*) FROM person_sweep_work WHERE person_id = ?`), personID).Scan(&remaining))
				assert.Zero(remaining)
				next, err := f.Worker.Run(t.Context(), request)
				require.NoError(err)
				assert.Zero(next.PeopleAttempted, "obsolete work must not recur on the next tick")
			})
		}
	}
}

func TestCompleteIdlePersonSweepKeepsNewWorkAndRequiresCurrentLease(t *testing.T) {
	for _, name := range []string{"idle", "new activity", "stale fence"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := brieftest.New(t, "idle-completion")
			st, personID := f.Journal.Store, f.Journal.AlicePersonID
			profile, err := f.Config.Profile()
			require.NoError(err)
			sweepCursorsToHighWater(t, st, personID, profile, time.Now().UTC())
			catalog, err := st.BuildPersonFactCatalogContext(t.Context(), profile.AllowSensitive)
			require.NoError(err)
			_, err = sweep.New(st.Core()).EnsurePersonSweepWork(t.Context(), personID, true)
			require.NoError(err)
			lease := brieftest.ClaimSweep(t, st, "idle-completion")
			switch name {
			case "new activity":
				message := f.Journal.InsertMessage(t, "after-idle-assembly", "chat", f.Journal.AliceID, time.Now().UTC())
				f.Journal.AddBody(t, message, "The new role is going well")
			case "stale fence":
				lease.Fence--
			}
			err = sweep.New(st.Core()).CompleteIdlePersonSweep(t.Context(), *lease, peoplesweep.ProgramFingerprint(), catalog.Fingerprint)
			if name == "stale fence" {
				require.ErrorIs(err, peoplesweep.ErrLeaseLost)
			} else {
				require.NoError(err)
			}
			var count int
			var owner string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT COUNT(*), COALESCE(MAX(lease_owner), '') FROM person_sweep_work WHERE person_id = ?`),
				personID).Scan(&count, &owner))
			switch name {
			case "idle":
				assert.Zero(count)
			case "new activity":
				assert.Equal(1, count, "activity arriving after assembly remains queued")
				assert.Empty(owner, "new work can be claimed by the next run")
			case "stale fence":
				assert.Equal(1, count)
				assert.Equal("idle-completion", owner, "a stale worker cannot release the current claim")
			}
		})
	}
}
