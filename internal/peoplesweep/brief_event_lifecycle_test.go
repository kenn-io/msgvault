package peoplesweep

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func eventHighlight(item EvidenceItem, date string) BriefHighlight {
	var day *string
	if date != "" {
		day = &date
	}
	id := packetEvidenceID(item)
	return BriefHighlight{Text: "their move", Speaker: BriefSpeakerPerson,
		EvidenceIDs: []string{id}, ConfidenceBasisPoints: 900,
		LifeEvent: &BriefLifeEvent{Date: day, AnchorID: id, Quote: item.Excerpt,
			Question: "How did the move go?", State: BriefEventUpcoming}}
}

func eventCandidate(t *testing.T, highlights ...BriefHighlight) json.RawMessage {
	t.Helper()
	output := briefOutputJSON{}
	for _, highlight := range highlights {
		encoded, err := json.Marshal(highlight)
		require.NoError(t, err)
		var candidate map[string]any
		require.NoError(t, json.Unmarshal(encoded, &candidate))
		if event, ok := candidate["life_event"].(map[string]any); ok {
			delete(event, "state")
		}
		encoded, err = json.Marshal(candidate)
		require.NoError(t, err)
		output.Highlights = append(output.Highlights, string(encoded))
	}
	return output.raw()
}

func eventWindow(t *testing.T, archive *briefFakeArchive, previous *BriefBoundary, at string) BriefWindow {
	t.Helper()
	request := briefWindowRequest(t)
	request.MaxItems = 12
	request.OverlapItems = 0
	request.Previous = previous
	var err error
	request.AsOf, err = time.Parse(time.RFC3339, at)
	require.NoError(t, err)
	window, err := BuildBriefWindow(t.Context(), archive, request)
	require.NoError(t, err)
	return window
}

func eventResult(t *testing.T, window BriefWindow, raw json.RawMessage) BriefResult {
	t.Helper()
	parsed, err := ParseBrief(raw, window, window.Request.Profile)
	require.NoError(t, err)
	result, err := renderBriefResult(parsed, window, window.Request.AsOf)
	require.NoError(t, err)
	return result
}

func TestBriefEventLifecycleCarriesEvidenceAndRetiresQuestion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	anchor := briefWindowItem(10, SourceConversationText, 10, "I move on August 15.")
	archive := &briefFakeArchive{items: []EvidenceItem{anchor}}
	window := eventWindow(t, archive, nil, "2026-08-14T12:00:00Z")
	highlight := eventHighlight(anchor, "2026-08-15")
	upcoming := eventResult(t, window, eventCandidate(t, highlight))
	assert.Contains(upcoming.Rendered.Text, "Upcoming:")
	assert.NotContains(upcoming.Rendered.Text, highlight.LifeEvent.Question)
	require.NotNil(upcoming.Boundary.NextEventAt)
	assert.Equal("2026-08-16T00:00:00Z", upcoming.Boundary.NextEventAt.Format(time.RFC3339))

	// No new activity and no ordinary overlap: the old anchor is still read,
	// and a provider omission cannot erase its question after the date passes.
	window = eventWindow(t, archive, &upcoming.Boundary, "2026-08-16T00:00:00Z")
	due := eventResult(t, window, eventCandidate(t))
	assert.Contains(due.Rendered.Text, "You may want to ask about their move: "+highlight.LifeEvent.Question)
	assert.Nil(due.Boundary.NextEventAt)
	require.Len(due.Evidence, 1)
	require.Len(due.Boundary.EventMemory, 1)
	assert.Equal(BriefEventFollowUp, due.Boundary.EventMemory[0].Highlight.LifeEvent.State)

	resolution := briefWindowItem(11, SourceConversationText, 17, "I cancelled the move.")
	archive.items = append(archive.items, resolution)
	highlight.EvidenceIDs = append(highlight.EvidenceIDs, packetEvidenceID(resolution))
	highlight.LifeEvent.Resolution = &BriefEventResolution{EvidenceID: packetEvidenceID(resolution), Quote: resolution.Excerpt}
	window = eventWindow(t, archive, &due.Boundary, "2026-08-18T12:00:00Z")
	resolved := eventResult(t, window, eventCandidate(t, highlight))
	assert.Contains(resolved.Rendered.Text, "Resolved:")
	assert.NotContains(resolved.Rendered.Text, highlight.LifeEvent.Question)
	require.Len(resolved.Evidence, 2)

	// A model cannot reopen a supported resolution by returning the original
	// announcement alone, even during an explicit regeneration.
	window = eventWindow(t, archive, &resolved.Boundary, "2026-08-19T12:00:00Z")
	stillResolved := eventResult(t, window, eventCandidate(t, eventHighlight(anchor, "2026-08-15")))
	assert.NotContains(stillResolved.Rendered.Text, highlight.LifeEvent.Question)
	assert.Equal(BriefEventResolved, stillResolved.Boundary.EventMemory[0].Highlight.LifeEvent.State)
	ordinals, ok := BriefCitationOrdinals(ParsedBriefOutput(t, stillResolved), len(stillResolved.Evidence))
	require.True(ok)
	assert.Equal([]int{0, 1}, ordinals[BriefSentenceKey{Kind: BriefSentenceHighlight, Index: 0}])
}

func ParsedBriefOutput(t *testing.T, result BriefResult) BriefOutput {
	t.Helper()
	var output BriefOutput
	require.NoError(t, json.Unmarshal(result.Structured, &output))
	return output
}

func TestBriefEventReplayNeverReintroducesEvictedAnchors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	anchor := briefWindowItem(10, SourceConversationText, 10, "I move on August 15.")
	anchor.EventTime = anchor.EventTime.Add(123 * time.Millisecond)
	archive := &briefFakeArchive{items: []EvidenceItem{anchor}}
	initial := eventWindow(t, archive, nil, "2026-08-14T12:00:00Z")
	first := eventResult(t, initial, eventCandidate(t, eventHighlight(anchor, "2026-08-15")))
	assert.Equal(anchor.EventTime, first.Boundary.AdmissionThroughEventTime)
	previous := first.Boundary
	previous.EventMemory = nil // resolved event evicted; watermark survives
	previous.NextEventAt = nil
	request := initial.Request
	request.Previous = &previous
	request.OverlapItems = 4
	request.AsOf = request.AsOf.Add(72 * time.Hour)
	window, err := BuildBriefWindow(t.Context(), archive, request)
	require.NoError(err)
	h := eventHighlight(anchor, "2026-08-15")
	h.LifeEvent.Quote = "move on August 15" // another real substring cannot bypass admission
	parsed, err := ParseBrief(eventCandidate(t, h), window, request.Profile)
	require.NoError(err)
	assert.Empty(parsed.Output.Highlights)
	assert.Equal(1, parsed.DroppedItemCount)

	// New evidence ABOVE the previous high water is admitted before the next
	// watermark is advanced; comparing to the current maximum would lose it.
	fresh := briefWindowItem(11, SourceConversationText, 12, "I interview on August 20.")
	archive.items = append(archive.items, fresh)
	window, err = BuildBriefWindow(t.Context(), archive, request)
	require.NoError(err)
	parsed, err = ParseBrief(eventCandidate(t, eventHighlight(fresh, "2026-08-20")), window, request.Profile)
	require.NoError(err)
	require.Len(parsed.Output.Highlights, 1)
	assert.Equal(packetEvidenceID(fresh), parsed.Output.Highlights[0].LifeEvent.AnchorID)
}

func TestBriefEventFutureSourceDoesNotPoisonAdmission(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	anchor := briefWindowItem(10, SourceConversationText, 10, "I move on August 20.")
	future := briefWindowItem(11, SourceConversationText, 25, "I start a course in September.")
	archive := &briefFakeArchive{items: []EvidenceItem{anchor, future}}
	window := eventWindow(t, archive, nil, "2026-08-14T12:00:00Z")
	first := eventResult(t, window, eventCandidate(t, eventHighlight(anchor, "2026-08-20"),
		eventHighlight(future, "2026-09-01")))
	require.Len(first.Boundary.EventMemory, 1)
	assert.Equal(packetEvidenceID(anchor), first.Boundary.EventMemory[0].Highlight.LifeEvent.AnchorID)
	assert.Equal(window.Request.AsOf, first.Boundary.AdmissionThroughEventTime)

	next := briefWindowItem(12, SourceConversationText, 15, "I have an interview next week.")
	archive.items = append(archive.items, next)
	request := window.Request
	request.Previous = &first.Boundary
	request.OverlapItems = 2
	request.AsOf = time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	window, err := BuildBriefWindow(t.Context(), archive, request)
	require.NoError(err)
	second := eventResult(t, window, eventCandidate(t, eventHighlight(next, "2026-08-22"),
		eventHighlight(future, "2026-09-01")))
	require.Len(second.Boundary.EventMemory, 2)
	assert.Equal(packetEvidenceID(next), second.Boundary.EventMemory[1].Highlight.LifeEvent.AnchorID)
	assert.Equal(BriefEventUpcoming, second.Boundary.EventMemory[1].Highlight.LifeEvent.State)
	assert.Equal(request.AsOf, second.Boundary.AdmissionThroughEventTime)
}

func TestBriefEventRetainedFutureSourceKeepsPriorWatermark(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	anchor := briefWindowItem(10, SourceConversationText, 25, "I start a course in September.")
	resolution := briefWindowItem(11, SourceConversationText, 26, "I cancelled the course.")
	archive := &briefFakeArchive{items: []EvidenceItem{anchor}}
	first := eventResult(t, eventWindow(t, archive, nil, "2026-08-26T00:00:00Z"),
		eventCandidate(t, eventHighlight(anchor, "2026-09-01")))
	archive.items = append(archive.items, resolution)
	// A corrected wall clock can precede a source already admitted on an earlier run.
	window := eventWindow(t, archive, &first.Boundary, "2026-08-16T00:00:00Z")
	update := eventHighlight(anchor, "2026-09-01")
	update.EvidenceIDs = append(update.EvidenceIDs, packetEvidenceID(resolution))
	update.LifeEvent.Resolution = &BriefEventResolution{EvidenceID: packetEvidenceID(resolution), Quote: resolution.Excerpt}
	resolved := eventResult(t, window, eventCandidate(t, update))
	require.Len(resolved.Boundary.EventMemory, 1)
	assert.Equal(BriefEventResolved, resolved.Boundary.EventMemory[0].Highlight.LifeEvent.State)
	assert.Equal(first.Boundary.AdmissionThroughEventTime, resolved.Boundary.AdmissionThroughEventTime)
}

func TestBriefEventRevisionSourceLossRemovesMemory(t *testing.T) {
	fixture := revisedBriefEventFixture(t)
	anchor, later, window, replayed := fixture.anchor, fixture.later, fixture.window, fixture.replayed
	ordinary := briefWindowItem(12, SourceConversationText, 11, "An ordinary update.")
	for _, loss := range []string{"deleted", "excluded"} {
		t.Run(loss, func(t *testing.T) {
			checks, required := assert.New(t), require.New(t)
			items := []EvidenceItem{anchor, later, ordinary}
			request := window.Request
			request.Previous = &replayed.Boundary
			request.OverlapItems = 2
			switch loss {
			case "deleted":
				items = []EvidenceItem{anchor, ordinary}
			case "excluded":
				request.Profile.SourceUntil = "2026-08-11"
			}
			next, err := BuildBriefWindow(t.Context(), &briefFakeArchive{items: items}, request)
			required.NoError(err)
			checks.Contains(briefMessageIDs(next.Items), anchor.Ref.MessageID)
			checks.Contains(briefMessageIDs(next.Items), ordinary.Ref.MessageID)
			checks.Empty(next.Batch.Packet.BriefContext.Events)
		})
	}
}

func TestBriefEventMemoryRespectsExclusionAndOperationalErrors(t *testing.T) {
	require := require.New(t)
	anchor := briefWindowItem(10, SourceConversationText, 10, "I move on August 15.")
	archive := &briefFakeArchive{items: []EvidenceItem{anchor}}
	window := eventWindow(t, archive, nil, "2026-08-14T12:00:00Z")
	first := eventResult(t, window, eventCandidate(t, eventHighlight(anchor, "2026-08-15")))
	request := window.Request
	request.Previous = &first.Boundary
	request.OverlapItems = 0
	archive.hydrateFailures = map[int64]error{10: errors.New("database unavailable")}
	_, err := BuildBriefWindow(t.Context(), archive, request)
	require.ErrorContains(err, "database unavailable")
	archive.hydrateFailures = nil
	request.Profile.SourceSince = "2026-08-11"
	_, err = BuildBriefWindow(t.Context(), archive, request)
	require.ErrorIs(err, ErrNoBriefEvidence)
	request.Profile.SourceSince = "2026-01-01"
	archive.items = nil
	_, err = BuildBriefWindow(t.Context(), archive, request)
	require.ErrorIs(err, ErrNoBriefEvidence)

	archive.items = []EvidenceItem{anchor}
	request.MaxBytes = 1
	_, err = BuildBriefWindow(t.Context(), archive, request)
	require.ErrorIs(err, ErrEvidenceItemTooLarge, "the required archive item itself cannot fit in one byte")
}

func TestBriefEventQuestionsSurviveParagraphTrimmingTogether(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	archive := &briefFakeArchive{}
	highlights := make([]BriefHighlight, 0, 8)
	for i := range 8 {
		item := briefWindowItem(int64(10+i), SourceConversationText, 10+i, fmt.Sprintf("I have event %d.", i))
		archive.items = append(archive.items, item)
		h := eventHighlight(item, "2026-08-18")
		h.LifeEvent.Question = fmt.Sprintf("Question %d: %s?", i, strings.Repeat("x", 160))
		highlights = append(highlights, h)
	}
	window := eventWindow(t, archive, nil, "2026-08-20T12:00:00Z")
	window.Request.MaxRenderedRunes = 240
	result := eventResult(t, window, eventCandidate(t, highlights...))
	output := ParsedBriefOutput(t, result)
	require.Len(output.Highlights, 8)
	require.Len(result.Boundary.EventMemory, 8)
	for _, h := range highlights {
		assert.Contains(result.Rendered.Text, h.LifeEvent.Question)
	}
	_, ok := BriefCitationOrdinals(output, len(result.Evidence))
	assert.True(ok)
}

func TestBriefEventRejectionDiscardsDerivedMemoryWithoutBootstrappingOldAnchors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config, _ := workerTestConfig(t)
	now := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	anchor := briefWindowItem(10, SourceConversationText, 10, "I move on August 15.")
	boundary := &BriefBoundary{EventMemoryVersion: 1, AdmissionThroughEventTime: anchor.EventTime,
		EventMemory: []BriefEventMemory{{Highlight: eventHighlight(anchor, "2026-08-15"), Sources: []EvidenceRef{anchor.Ref}}}}
	store := &briefFakeStore{enrolled: true, eligibility: BriefEligibility{
		Version: 1, Status: BriefStatusRejected, Boundary: boundary}}
	worker := Worker{Config: config, Brief: store, Archive: &briefFakeArchive{items: []EvidenceItem{anchor}}}
	plan, err := worker.planPersonBrief(t.Context(), 7, BriefModeAuto, briefWindowProfile(), now)
	require.NoError(err)
	assert.True(plan.run)
	require.NotNil(plan.previous)
	assert.Empty(plan.previous.EventMemory, "rejection cannot endlessly carry the same unwanted event")
	assert.Equal(boundary.AdmissionThroughEventTime, plan.previous.AdmissionThroughEventTime)
	assert.Equal(1, plan.previous.EventMemoryVersion, "rejection does not reset admission")
}

func TestBriefEventPreflightFailureDoesNotBlockExtraction(t *testing.T) {
	for _, name := range []string{"packet size", "historical source read"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			items := briefWorkerArchiveItems()
			highlight := eventHighlight(items[0], "2026-09-02")
			brief := &briefFakeStore{enrolled: true, highWater: 90, changedAfter: 91,
				eligibility: BriefEligibility{Version: 1, Status: BriefStatusCurrent,
					Boundary: &BriefBoundary{ThroughSequence: 40, EventMemoryVersion: 1,
						EventMemory: []BriefEventMemory{{Highlight: highlight, Sources: []EvidenceRef{items[0].Ref}}}}}}
			archive := &briefFakeArchive{items: items}
			var config func(*BriefConfig)
			if name == "historical source read" {
				archive.hydrateFailures = map[int64]error{items[0].Ref.MessageID: errors.New("historical source unavailable")}
			} else {
				archive.hasLastContact = true
				archive.lastContact = BriefLastContact{MessageID: items[1].Ref.MessageID, SourceID: items[1].Ref.SourceID}
				workerConfig, catalog := workerTestConfig(t)
				mutateTestProvider(&workerConfig, func(p *ProviderConfig) { p.AllowSensitive = true })
				profile, err := workerConfig.Profile()
				require.NoError(err)
				now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
				worker := Worker{Config: workerConfig, Brief: brief, Archive: archive}
				plan, err := worker.planPersonBrief(t.Context(), 7, BriefModeAuto, profile, now)
				require.NoError(err)
				window, err := BuildBriefWindow(t.Context(), archive, worker.briefWindowRequest(7, catalog, profile, plan, 0))
				require.NoError(err)
				require.Greater(window.Boundary.InputBytes, 1)
				config = func(c *BriefConfig) { c.MaxBytes = window.Boundary.InputBytes - 1 }
				archive.hydrateCalls = nil
			}
			outcome := runBriefWorkerCase(t, briefWorkerCase{brief: brief, archive: archive, briefConfig: config,
				responses: []DriverResponse{briefDriverResponse(json.RawMessage(`{"claims":[]}`), "extraction")}})
			require.NoError(outcome.err)
			require.Len(outcome.sink.requests, 1, "usable extraction still commits")
			applied := outcome.sink.requests[0]
			assert.Nil(applied.Brief)
			assert.NotEmpty(applied.BriefFailureClass)
			assert.False(applied.BriefRetryAt.IsZero())
			assert.NotEmpty(applied.CursorAdvances)
			wantReads := []int64{90}
			if name == "packet size" {
				// The retained source and the distinct last-contact item each
				// need hydration before the byte limit can be evaluated.
				wantReads = append(wantReads, 90)
			}
			assert.Equal(wantReads, outcome.archive.hydrateCalls, "the failed preflight is not repeated")
		})
	}
}

func TestBriefEventPlannedRefreshBuildsItsArchiveWindowOnce(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	items := briefWorkerArchiveItems()
	highlight := eventHighlight(items[0], "2026-09-02")
	brief := &briefFakeStore{enrolled: true, highWater: 90, changedAfter: 91,
		eligibility: BriefEligibility{Version: 1, Status: BriefStatusCurrent,
			Boundary: &BriefBoundary{ThroughSequence: 40, EventMemoryVersion: 1,
				EventMemory: []BriefEventMemory{{Highlight: highlight, Sources: []EvidenceRef{items[0].Ref}}}}}}
	outcome := runBriefWorkerCase(t, briefWorkerCase{brief: brief, archive: &briefFakeArchive{items: items},
		responses: []DriverResponse{
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "extraction"),
			briefDriverResponse(eventCandidate(t), "brief"),
		}})
	require.NoError(outcome.err)
	require.Len(outcome.sink.requests, 1)
	require.NotNil(outcome.sink.requests[0].Brief)
	assert.Equal([]ProviderCallCoordinate{
		{BatchOrdinal: 0, CallOrdinal: 0, Purpose: ProviderCallPurposePrimary},
		{BatchOrdinal: 1, CallOrdinal: 0, Purpose: ProviderCallPurposeBrief},
	}, briefCallCoordinates(outcome.sink.requests[0]))
	assert.Len(outcome.archive.candidateCalls, 1, "one refresh must not repeat archive listing")
	assert.Len(outcome.archive.hydrateCalls, 1, "retained sources are read once for the paid packet")
}

func TestBriefEventFreshActivityRespectsIntervalForResolvedMemory(t *testing.T) {
	config, _ := workerTestConfig(t)
	now := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		states         []BriefEventState
		age            time.Duration
		earlyRefreshes int
		wantRun        bool
		wantEarly      bool
	}{
		{"resolved only past cooldown", []BriefEventState{BriefEventResolved}, 25 * time.Hour, 0, false, false},
		{"unresolved inside 24h cooldown", []BriefEventState{BriefEventFollowUp}, time.Hour, 0, false, false},
		{"mixed unresolved past 24h cooldown", []BriefEventState{BriefEventResolved, BriefEventFollowUp}, 24 * time.Hour, 0, true, true},
		{"unresolved at early refresh cap", []BriefEventState{BriefEventFollowUp}, 24 * time.Hour, briefEventMaxEarlyRefreshes, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := assert.New(t)
			required := require.New(t)
			generated := now.Add(-tc.age)
			memory := make([]BriefEventMemory, 0, len(tc.states))
			for index, state := range tc.states {
				anchor := briefWindowItem(int64(10+index), SourceConversationText, 10+index, "I have an event.")
				highlight := eventHighlight(anchor, "2026-08-15")
				highlight.LifeEvent.State = state
				sources := []EvidenceRef{anchor.Ref}
				if state == BriefEventResolved {
					resolution := briefWindowItem(int64(20+index), SourceConversationText, 15+index, "The event finished.")
					highlight.EvidenceIDs = append(highlight.EvidenceIDs, packetEvidenceID(resolution))
					highlight.LifeEvent.Resolution = &BriefEventResolution{EvidenceID: packetEvidenceID(resolution), Quote: resolution.Excerpt}
					sources = append(sources, resolution.Ref)
				}
				memory = append(memory, BriefEventMemory{
					AnchorID:       highlight.LifeEvent.AnchorID,
					EarlyRefreshes: tc.earlyRefreshes,
					Highlight:      highlight,
					Sources:        sources,
				})
			}
			store := &briefFakeStore{enrolled: true, highWater: 41, changedAfter: 41,
				eligibility: BriefEligibility{Version: 3, Status: BriefStatusCurrent, GeneratedAt: &generated,
					Boundary: &BriefBoundary{ThroughSequence: 40, EventMemoryVersion: 1, EventMemory: memory}}}
			worker := Worker{Config: config, Brief: store, Archive: &briefFakeArchive{}}
			plan, err := worker.planPersonBrief(t.Context(), 7, BriefModeAuto, briefWindowProfile(), now)
			required.NoError(err)
			checks.Equal(tc.wantRun, plan.run)
			checks.Equal(tc.wantEarly, plan.earlyEventRefresh)
		})
	}
}
