package store_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

func emptyEventBrief() json.RawMessage {
	return json.RawMessage(`{"last_meaningful_interaction":null,"highlights":[],"follow_ups":[],"appreciations":[],"uncertainties":[],"possible_attributes":[]}`)
}

func storeEventCandidate(t *testing.T, packet map[string]any, announcement, date, text, question string) json.RawMessage {
	t.Helper()
	var highlight map[string]any
	if context, ok := packet["brief_context"].(map[string]any); ok {
		if events, ok := context["events"].([]any); ok && len(events) > 0 {
			highlight, _ = events[0].(map[string]any)
		}
	}
	var resolutionID, resolutionQuote string
	seeds, ok := packet["seeds"].([]any)
	require.True(t, ok)
	for _, raw := range seeds {
		item, ok := raw.(map[string]any)
		require.True(t, ok)
		quote, _ := item["excerpt"].(string)
		id, _ := item["id"].(string)
		if strings.Contains(quote, announcement) && highlight == nil {
			highlight = map[string]any{
				"text": text, "speaker": "person", "evidence_ids": []string{id},
				"observed_at": nil, "confidence_basis_points": 900,
				"life_event": map[string]any{
					"date": date, "anchor_id": id, "quote": announcement,
					"question": question, "resolution": nil,
				},
			}
		}
		if strings.Contains(quote, "I cancelled the interview.") {
			resolutionID, resolutionQuote = id, "I cancelled the interview."
		}
	}
	require.NotNil(t, highlight, "packet must carry the announcement or retained event")
	event, ok := highlight["life_event"].(map[string]any)
	require.True(t, ok)
	delete(event, "state")
	if resolutionID != "" {
		anchorID, ok := event["anchor_id"].(string)
		require.True(t, ok)
		event["resolution"] = map[string]any{"evidence_id": resolutionID, "quote": resolutionQuote}
		highlight["evidence_ids"] = []string{anchorID, resolutionID}
	}
	var output map[string]any
	require.NoError(t, json.Unmarshal(emptyEventBrief(), &output))
	output["highlights"] = []any{highlight}
	encoded, err := json.Marshal(output)
	require.NoError(t, err)
	return encoded
}

func newStoreEventFixture(t *testing.T, suffix string) (briefWorkerEndToEndFixture, *time.Time, int64) {
	t.Helper()
	f := newBriefWorkerEndToEndFixture(t, suffix)
	anchor := f.journal.insertMessage(t, "event-anchor-"+suffix, "chat", f.journal.aliceID,
		time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))
	addSweepBody(t, f.journal, anchor, "I interview on September 2.")
	now := f.now
	f.worker.Clock = func() time.Time { return now }
	sequence := 0
	f.worker.NewID = func() string { sequence++; return fmt.Sprintf("event-%s-%d", suffix, sequence) }
	f.runner.candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, "I interview on September 2.", "2026-09-02", "their interview", "How did the interview go?")
	}
	return f, &now, anchor
}

func runStoreEvent(t *testing.T, f briefWorkerEndToEndFixture, mode peoplesweep.BriefMode) peoplesweep.RunResult {
	t.Helper()
	result, err := f.worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental,
		PersonID: f.journal.alicePersonID, Limit: 1, Brief: mode,
	})
	require.NoError(t, err)
	return result
}

func TestPersonSweepEventLifecyclePersistsDateOnlyRefreshAndResolution(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, now, _ := newStoreEventFixture(t, "lifecycle")
	st, person := f.journal.store, f.journal.alicePersonID
	first := runStoreEvent(t, f, peoplesweep.BriefModeForce)
	require.Equal(1, first.PeopleSucceeded)
	upcoming, err := st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal("v2", upcoming.ProgramVersion)
	assert.Contains(upcoming.RenderedText, "Upcoming:")
	assert.NotContains(upcoming.RenderedText, "How did the interview go?")
	var initialBoundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(upcoming.Boundary, &initialBoundary))
	require.Len(initialBoundary.EventMemory, 1)

	// The provider omits the event; Go carries it. Only the clock changes.
	f.runner.candidate = func(map[string]any) json.RawMessage { return emptyEventBrief() }
	*now = time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	profile, err := f.worker.Config.Profile()
	require.NoError(err)
	sweepCursorsToHighWater(t, st, person, profile, *now)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`DELETE FROM person_sweep_work WHERE person_id = ?`), person)
	require.NoError(err)
	due := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	require.Equal(1, due.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal(2, current.Version)
	assert.Contains(current.RenderedText, "How did the interview go?")
	var dueBoundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(current.Boundary, &dueBoundary))
	assert.Equal(initialBoundary.ThroughSequence, dueBoundary.ThroughSequence)
	assert.Nil(dueBoundary.NextEventAt)
	pointers, err := st.ListPersonBriefEvidenceContext(t.Context(), current.ID)
	require.NoError(err)
	require.Len(pointers, 1)
	assert.True(pointers[0].Supported)
	before := f.runner.briefRequests
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(before, f.runner.briefRequests, "the date-only transition does not repeat after success")

	resolution := f.journal.insertMessage(t, "event-resolution", "chat", f.journal.aliceID, now.Add(time.Hour))
	addSweepBody(t, f.journal, resolution, "I cancelled the interview.")
	f.runner.candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, "I interview on September 2.", "2026-09-02", "their interview", "How did the interview go?")
	}
	*now = now.Add(2 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(before, f.runner.briefRequests, "fresh activity inside the 24h event cooldown does not make a paid brief call")

	*now = now.Add(22 * time.Hour)
	resolved := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	require.Equal(1, resolved.PeopleSucceeded)
	current, err = st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal(3, current.Version)
	assert.Contains(current.RenderedText, "Resolved:")
	assert.NotContains(current.RenderedText, "How did the interview go?")
	pointers, err = st.ListPersonBriefEvidenceContext(t.Context(), current.ID)
	require.NoError(err)
	assert.Len(pointers, 2)
}

func TestPersonSweepEventAtLastJSONDatePreservesBoundaryAndMemory(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _, _ := newStoreEventFixture(t, "last-json-date")
	f.runner.candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, "I interview on September 2.", "9999-12-31", "their interview", "How did the interview go?")
	}
	result := runStoreEvent(t, f, peoplesweep.BriefModeForce)
	require.Equal(1, result.PeopleSucceeded)
	stored, err := f.journal.store.GetPersonBriefContext(t.Context(), f.journal.alicePersonID, 0)
	require.NoError(err)
	var boundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(stored.Boundary, &boundary))
	assert.Positive(boundary.ThroughSequence)
	assert.False(boundary.AdmissionThroughEventTime.IsZero())
	assert.Nil(boundary.NextEventAt)
	require.Len(boundary.EventMemory, 1)
	var output peoplesweep.BriefOutput
	require.NoError(json.Unmarshal(stored.Structured, &output))
	require.Len(output.Highlights, 1)
	require.NotNil(output.Highlights[0].LifeEvent)
	require.NotNil(output.Highlights[0].LifeEvent.Date)
	assert.Equal("9999-12-31", *output.Highlights[0].LifeEvent.Date)
	require.Len(boundary.EventMemory[0].Sources, 1)

	f.runner.candidate = func(map[string]any) json.RawMessage { return emptyEventBrief() }
	result = runStoreEvent(t, f, peoplesweep.BriefModeForce)
	require.Equal(1, result.PeopleSucceeded)
	replayed, err := f.journal.store.GetPersonBriefContext(t.Context(), f.journal.alicePersonID, 0)
	require.NoError(err)
	assert.Equal(stored.Version+1, replayed.Version)
	var replayBoundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(replayed.Boundary, &replayBoundary))
	assert.Equal(boundary.ThroughSequence, replayBoundary.ThroughSequence)
	assert.Equal(boundary.AdmissionThroughEventTime, replayBoundary.AdmissionThroughEventTime)
	assert.Equal(boundary.EventMemory, replayBoundary.EventMemory)
}

func TestPersonSweepEventRetiresCurrentParagraphOnceWhenAllTextIsGone(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, now, _ := newStoreEventFixture(t, "retire")
	st, person := f.journal.store, f.journal.alicePersonID
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM messages WHERE conversation_id = ?`), f.journal.conversationID)
	require.NoError(err)
	*now = now.Add(2 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	_, err = st.GetPersonBriefContext(t.Context(), person, 0)
	require.ErrorIs(err, store.ErrPersonBriefNotFound)
	history, err := st.ListPersonBriefVersionsContext(t.Context(), person, 0, 10)
	require.NoError(err)
	require.Len(history, 1)
	assert.Equal(store.PersonBriefStatusSuperseded, history[0].Status)
	assert.NotNil(history[0].SupersededAt)
	var boundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(history[0].Boundary, &boundary))
	assert.False(boundary.AdmissionThroughEventTime.IsZero())
	before := f.runner.briefRequests
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(before, f.runner.briefRequests, "empty retired history makes no provider call")
	newAnchor := f.journal.insertMessage(t, "event-after-retirement", "chat", f.journal.aliceID, now.Add(time.Hour))
	addSweepBody(t, f.journal, newAnchor, "I interview on September 2.")
	*now = now.Add(2 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal(2, current.Version)
	assert.Contains(current.RenderedText, "Upcoming:")
	var refreshed peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(current.Boundary, &refreshed))
	assert.True(refreshed.AdmissionThroughEventTime.After(boundary.AdmissionThroughEventTime))
}

func TestPersonSweepEventRetiresLostSourceWithOtherEligibleTextAndEmptyOutput(t *testing.T) {
	checks := assert.New(t)
	required := require.New(t)
	f, now, anchor := newStoreEventFixture(t, "lost-source")
	st, person := f.journal.store, f.journal.alicePersonID
	ordinary := f.journal.insertMessage(t, "event-ordinary", "chat", f.journal.aliceID, now.Add(-time.Hour))
	addSweepBody(t, f.journal, ordinary, "An ordinary update.")
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	prior, err := st.GetPersonBriefContext(t.Context(), person, 0)
	required.NoError(err)
	pointers, err := st.ListPersonBriefEvidenceContext(t.Context(), prior.ID)
	required.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM messages WHERE id = ?`), anchor)
	required.NoError(err)
	*now = now.Add(2 * time.Hour)
	f.runner.candidate = func(map[string]any) json.RawMessage { return emptyEventBrief() }
	before := f.runner.briefRequests
	result := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	checks.Equal(before+1, f.runner.briefRequests)
	required.Len(result.People, 1)
	checks.Equal(peoplesweep.FailureInvalidOutput, result.People[0].BriefFailureClass)
	checks.GreaterOrEqual(result.People[0].Usage.Requests, 1)
	_, err = st.GetPersonBriefContext(t.Context(), person, 0)
	required.ErrorIs(err, store.ErrPersonBriefNotFound)
	history, err := st.ListPersonBriefVersionsContext(t.Context(), person, 0, 10)
	required.NoError(err)
	required.Len(history, 1)
	checks.Equal(store.PersonBriefStatusSuperseded, history[0].Status)
	checks.Equal(prior.Boundary, history[0].Boundary)
	after, err := st.ListPersonBriefEvidenceContext(t.Context(), prior.ID)
	required.NoError(err)
	required.Len(after, len(pointers))
	for i := range pointers {
		checks.Equal(pointers[i].EvidenceID, after[i].EvidenceID)
		checks.Equal(pointers[i].SourceRef, after[i].SourceRef)
	}

	// Follow-up sweeps inside min_interval must not repeat paid brief calls
	// after an empty replacement retired the brief.
	retiredRequests := f.runner.briefRequests
	for _, step := range []time.Duration{5 * time.Minute, 12 * time.Hour, 3 * 24 * time.Hour} {
		*now = now.Add(step)
		runStoreEvent(t, f, peoplesweep.BriefModeAuto)
		checks.Equal(retiredRequests, f.runner.briefRequests, "retired empty brief waits out min_interval")
	}

	// Once min_interval elapses, the retired brief can recover again.
	*now = now.Add(5 * 24 * time.Hour)
	f.runner.candidate = nil
	recovered := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	required.Equal(1, recovered.PeopleSucceeded)
	checks.Equal(retiredRequests+1, f.runner.briefRequests)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	required.NoError(err)
	checks.Equal(2, current.Version)
}

func TestPersonSweepEventSourceEditAfterProviderReadCommitsNothingThenRetries(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _, anchor := newStoreEventFixture(t, "alignment")
	st, person := f.journal.store, f.journal.alicePersonID
	f.runner.afterBrief = func() {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`),
			"The source was edited after the provider read it.", anchor)
		require.NoError(err)
	}
	// The edit changes an input bound for this attempt, so nothing it read commits.
	raced, err := f.worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental,
		PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	require.ErrorIs(err, store.ErrConversationPolicyStale)
	assert.Zero(raced.PeopleSucceeded)
	_, err = st.GetPersonBriefContext(t.Context(), person, 0)
	require.ErrorIs(err, store.ErrPersonBriefNotFound)

	// The retry reads the edited source and stores a brief built from it.
	f.runner.afterBrief = nil
	f.runner.candidate = nil
	result := runStoreEvent(t, f, peoplesweep.BriefModeForce)
	require.Equal(1, result.PeopleSucceeded)
	require.Len(result.People, 1)
	assert.Empty(result.People[0].BriefFailureClass)
	assert.Equal(1, result.People[0].BriefVersion)
}

func TestPersonSweepEventRetirementRequiresLeaseAndExactVersion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, now, _ := newStoreEventFixture(t, "fence")
	st, person := f.journal.store, f.journal.alicePersonID
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	_, err := st.EnsurePersonSweepWork(t.Context(), person, true)
	require.NoError(err)
	lease, err := st.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
		PersonID: person, WorkerID: "event-retirement-test", LeaseDuration: time.Minute,
	})
	require.NoError(err)
	require.NotNil(lease)
	require.Error(st.RetirePersonSweepBrief(t.Context(), *lease, 2, *now))
	stale := *lease
	stale.Fence++
	require.ErrorIs(st.RetirePersonSweepBrief(t.Context(), stale, 1, *now), peoplesweep.ErrLeaseLost)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal(1, current.Version)
	require.NoError(st.RetirePersonSweepBrief(t.Context(), *lease, 1, *now))
	_, err = st.GetPersonBriefContext(t.Context(), person, 0)
	require.ErrorIs(err, store.ErrPersonBriefNotFound)
}

func TestPersonSweepEventUpgradesLegacyBriefLazilyOnQualifyingActivity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, now, _ := newStoreEventFixture(t, "bootstrap")
	st, person := f.journal.store, f.journal.alicePersonID
	// The announcement is older than ordinary overlap but inside the bounded
	// initial window. A v1 brief has no typed event state or date trigger.
	for i := range f.config.Brief.OverlapItems + 2 {
		id := f.journal.insertMessage(t, fmt.Sprintf("bootstrap-newer-%d", i), "chat", f.journal.aliceID,
			time.Date(2026, 9, 1, 11, i, 0, 0, time.UTC))
		addSweepBody(t, f.journal, id, "Just a routine update.")
	}
	f.runner.candidate = nil
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	var boundary peoplesweep.BriefBoundary
	require.NoError(json.Unmarshal(current.Boundary, &boundary))
	boundary.EventMemoryVersion = 0
	boundary.EventMemory = nil
	boundary.NextEventAt = nil
	boundary.AdmissionThroughEventTime = time.Time{}
	legacyBoundary, err := json.Marshal(boundary)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_briefs
		SET program_version = 'v1', renderer_policy = ?, boundary_json = ? WHERE id = ?`),
		peoplesweep.BriefRendererPolicyV1, string(legacyBoundary), current.ID)
	require.NoError(err)
	f.runner.candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, "I interview on September 2.", "2026-09-02", "their interview", "How did the interview go?")
	}

	// Upgrading does not trigger an immediate burst with no qualifying activity.
	before := f.runner.briefRequests
	*now = now.Add(time.Minute)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(before, f.runner.briefRequests, "v1 brief does not trigger an immediate upgrade burst")

	// New activity before min_interval still waits for the normal cadence.
	earlyMsg := f.journal.insertMessage(t, "bootstrap-early-msg", "chat", f.journal.aliceID, now.Add(time.Hour))
	addSweepBody(t, f.journal, earlyMsg, "Quick check-in.")
	*now = now.Add(2 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(before, f.runner.briefRequests, "v1 brief respects min_interval on new activity")

	// Once min_interval elapses, the v1 brief upgrades lazily using the initial
	// window so the announcement beyond overlap is still discovered.
	*now = now.Add(f.config.Brief.MinInterval)
	result := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	require.Equal(1, result.PeopleSucceeded)
	current, err = st.GetPersonBriefContext(t.Context(), person, 0)
	require.NoError(err)
	assert.Equal(2, current.Version)
	assert.Equal("v2", current.ProgramVersion)
	require.NoError(json.Unmarshal(current.Boundary, &boundary))
	require.Len(boundary.EventMemory, 1)
	assert.Contains(current.RenderedText, "How did the interview go?")
	after := f.runner.briefRequests
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	assert.Equal(after, f.runner.briefRequests, "committed v2 upgrade does not repeat")
}

func TestPersonSweepEventEarlyRefreshRespectsCooldownAndCap(t *testing.T) {
	checks := assert.New(t)
	required := require.New(t)
	f, now, _ := newStoreEventFixture(t, "early-cap")
	st, person := f.journal.store, f.journal.alicePersonID
	// Use a date far ahead so NextEventAt does not trigger during the early-refresh loop.
	f.runner.candidate = func(packet map[string]any) json.RawMessage {
		return storeEventCandidate(t, packet, "I interview on September 2.", "2026-10-15", "their interview", "How did the interview go?")
	}
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	briefs := f.runner.briefRequests

	// Activity inside the 24h cooldown skips paid brief generation.
	msg := f.journal.insertMessage(t, "early-cap-within-cooldown", "chat", f.journal.aliceID, now.Add(time.Hour))
	addSweepBody(t, f.journal, msg, "Still preparing.")
	*now = now.Add(2 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	checks.Equal(briefs, f.runner.briefRequests, "unresolved event waits out 24h cooldown")

	// Three early refreshes at 24h intervals succeed and increment EarlyRefreshes.
	for attempt := 1; attempt <= 3; attempt++ {
		msg = f.journal.insertMessage(t, fmt.Sprintf("early-cap-day-%d", attempt), "chat", f.journal.aliceID, now.Add(24*time.Hour))
		addSweepBody(t, f.journal, msg, fmt.Sprintf("Day %d chatter.", attempt))
		*now = now.Add(24 * time.Hour)
		runStoreEvent(t, f, peoplesweep.BriefModeAuto)
		briefs++
		checks.Equal(briefs, f.runner.briefRequests, "early refresh %d runs after 24h cooldown", attempt)
		current, err := st.GetPersonBriefContext(t.Context(), person, 0)
		required.NoError(err)
		var boundary peoplesweep.BriefBoundary
		required.NoError(json.Unmarshal(current.Boundary, &boundary))
		required.Len(boundary.EventMemory, 1)
		checks.Equal(attempt, boundary.EventMemory[0].EarlyRefreshes)
	}

	// Fourth early refresh after another 24h is blocked by the cap.
	msg = f.journal.insertMessage(t, "early-cap-day-4", "chat", f.journal.aliceID, now.Add(24*time.Hour))
	addSweepBody(t, f.journal, msg, "Day 4 chatter.")
	*now = now.Add(24 * time.Hour)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	checks.Equal(briefs, f.runner.briefRequests, "unresolved event stops early refreshes once capped")

	// Normal min_interval (7d) still refreshes the brief when due.
	*now = now.Add(f.config.Brief.MinInterval)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	checks.Equal(briefs+1, f.runner.briefRequests, "normal min_interval refresh still runs after early cap")
}

func TestPersonSweepEventPolicyRefusalRetiresCurrentOnceWithoutInference(t *testing.T) {
	for _, policy := range []string{"no_sensitive", "no_brief_lane"} {
		t.Run(policy, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f, now, _ := newStoreEventFixture(t, policy)
			st, person := f.journal.store, f.journal.alicePersonID
			runStoreEvent(t, f, peoplesweep.BriefModeForce)
			originalProvider := f.worker.Config.Providers["default"]
			provider := originalProvider
			if policy == "no_sensitive" {
				provider.AllowSensitive = false
			} else {
				provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceMeetingText}
			}
			f.worker.Config.Providers["default"] = provider
			profile, err := f.worker.Config.Profile()
			require.NoError(err)
			_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
			require.NoError(err)
			_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test-owner")
			require.NoError(err)
			sweepCursorsToHighWater(t, st, person, profile, *now)
			beforeBrief, beforeExtraction := f.runner.briefRequests, f.runner.extractionRequests
			*now = now.Add(time.Minute)
			runStoreEvent(t, f, peoplesweep.BriefModeAuto)
			_, err = st.GetPersonBriefContext(t.Context(), person, 0)
			require.ErrorIs(err, store.ErrPersonBriefNotFound)
			history, err := st.ListPersonBriefVersionsContext(t.Context(), person, 0, 10)
			require.NoError(err)
			require.Len(history, 1)
			assert.Equal(store.PersonBriefStatusSuperseded, history[0].Status)
			require.NotNil(history[0].SupersededAt)
			retiredAt := *history[0].SupersededAt
			*now = now.Add(time.Minute)
			runStoreEvent(t, f, peoplesweep.BriefModeAuto)
			history, err = st.ListPersonBriefVersionsContext(t.Context(), person, 0, 10)
			require.NoError(err)
			require.Len(history, 1)
			require.NotNil(history[0].SupersededAt)
			assert.Equal(retiredAt, *history[0].SupersededAt)
			assert.Equal(beforeBrief, f.runner.briefRequests)
			assert.Equal(beforeExtraction, f.runner.extractionRequests)

			// Restoring consented sources creates no message journal entry.
			// A retired event brief must recover through the scheduled path.
			f.worker.Config.Providers["default"] = originalProvider
			*now = now.Add(time.Minute)
			runStoreEvent(t, f, peoplesweep.BriefModeAuto)
			current, err := st.GetPersonBriefContext(t.Context(), person, 0)
			require.NoError(err)
			assert.Equal(2, current.Version)
			assert.Contains(current.RenderedText, "Upcoming:")
			assert.Equal(beforeBrief+1, f.runner.briefRequests)
			*now = now.Add(time.Minute)
			runStoreEvent(t, f, peoplesweep.BriefModeAuto)
			assert.Equal(beforeBrief+1, f.runner.briefRequests, "recovery is not repeated")
		})
	}
}

// A single-item replay preserves its active event when the provider omits it.
func TestPersonSweepEventCapacityPreservesCurrent(t *testing.T) {
	checks := assert.New(t)
	required := require.New(t)
	f, now, _ := newStoreEventFixture(t, "capacity-single-item")
	st, person := f.journal.store, f.journal.alicePersonID
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	prior, err := st.GetPersonBriefContext(t.Context(), person, 0)
	required.NoError(err)
	var boundary peoplesweep.BriefBoundary
	required.NoError(json.Unmarshal(prior.Boundary, &boundary))
	required.Len(boundary.EventMemory, 1)
	f.worker.Config.Brief.MaxItems = 1
	f.worker.Config.Brief.OverlapItems = 0
	*now = time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	f.runner.candidate = func(map[string]any) json.RawMessage { return emptyEventBrief() }
	briefBefore, extractionBefore := f.runner.briefRequests, f.runner.extractionRequests
	result := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	required.Equal(1, result.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(t.Context(), person, 0)
	required.NoError(err)
	required.Len(result.People, 1)
	checks.Equal(briefBefore+1, f.runner.briefRequests)
	checks.Equal(prior.Version+1, current.Version)
	var saved peoplesweep.BriefBoundary
	required.NoError(json.Unmarshal(current.Boundary, &saved))
	checks.Len(saved.EventMemory, 1)
	checks.Equal(boundary.AdmissionThroughEventTime, saved.AdmissionThroughEventTime)
	checks.Equal((f.runner.briefRequests-briefBefore)+(f.runner.extractionRequests-extractionBefore),
		result.People[0].Usage.Requests, "paid inference remains accounted for")
}
