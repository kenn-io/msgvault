package store

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonSweepBriefEligibilityReportsEnrollmentAndBoundary(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newPersonBriefFixture(t, "sweep-eligibility")

	_, _, err := f.store.PersonSweepBriefEligibility(t.Context(), 0)
	requirements.Error(err, "a person id is required")

	_, enrolled, err := f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	requirements.NoError(err)
	checks.False(enrolled, "a tracked but unenrolled person is not eligible")

	_, err = f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, true, "test", false)
	requirements.NoError(err)
	eligibility, enrolled, err := f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	requirements.NoError(err)
	requirements.True(enrolled)
	checks.Equal(f.personID, eligibility.PersonID)
	checks.Zero(eligibility.Version, "a person with no brief yet reports version zero")
	checks.Nil(eligibility.Boundary)

	f.applyBrief(t, f.briefInsert(7700, personBriefNow))
	eligibility, enrolled, err = f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	requirements.NoError(err)
	requirements.True(enrolled)
	checks.Equal(1, eligibility.Version)
	checks.Equal(PersonBriefStatusCurrent, eligibility.Status)
	requirements.NotNil(eligibility.GeneratedAt)
	requirements.NotNil(eligibility.Boundary)
	checks.Equal(int64(7700), eligibility.Boundary.ThroughSequence,
		"the boundary bounds the new-activity check")
	checks.Equal([]string{"conversation_text"}, eligibility.Boundary.Lanes)

	_, err = f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, false, "test", false)
	requirements.NoError(err)
	_, enrolled, err = f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	requirements.NoError(err)
	checks.False(enrolled, "unenrolling stops the scheduler from spending on the person")
}

func TestPersonSweepBriefEligibilityRejectsUnknownEventMemoryVersion(t *testing.T) {
	f := newPersonBriefFixture(t, "future-event-memory")
	_, err := f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, true, "test", false)
	require.NoError(t, err)
	input := f.briefInsert(7700, personBriefNow)
	input.Boundary = jsontext.Value(`{"event_memory_version":2,"through_sequence":7700}`)
	f.applyBrief(t, input)
	_, _, err = f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	assert.Error(t, err)
}

// A stored boundary joins event memory to same-row structured highlights by AnchorID.
func TestPersonSweepBriefEligibilityReconstructsSameRowEvents(t *testing.T) {
	defaultBoundary := `{"event_memory_version":1,"event_memory":[{"anchor_id":"first","sources":[{"message_id":41}]},{"anchor_id":"second","sources":[{"message_id":42}]}]}`
	for _, tc := range []struct {
		name       string
		structured string
		boundary   string
		wantError  bool
	}{
		{
			name:       "ordered events",
			structured: `{"highlights":[{"text":"ordinary"},{"text":"move","life_event":{"anchor_id":"first","state":"upcoming"}},{"text":"trip","life_event":{"anchor_id":"second","state":"resolved"}}]}`,
			boundary:   defaultBoundary,
		},
		{
			name:       "reordered events join by anchor id",
			structured: `{"highlights":[{"text":"trip","life_event":{"anchor_id":"second","state":"resolved"}},{"text":"ordinary"},{"text":"move","life_event":{"anchor_id":"first","state":"upcoming"}}]}`,
			boundary:   defaultBoundary,
		},
		{
			name:       "extra structured event does not fail join",
			structured: `{"highlights":[{"text":"extra","life_event":{"anchor_id":"third","state":"upcoming"}},{"text":"move","life_event":{"anchor_id":"first","state":"upcoming"}},{"text":"trip","life_event":{"anchor_id":"second","state":"resolved"}}]}`,
			boundary:   defaultBoundary,
		},
		{
			name:       "missing structured anchor",
			structured: `{"highlights":[{"text":"move","life_event":{"anchor_id":"first"}}]}`,
			boundary:   defaultBoundary,
			wantError:  true,
		},
		{
			name:       "missing boundary anchor id",
			structured: `{"highlights":[{"text":"move","life_event":{"anchor_id":"first"}}]}`,
			boundary:   `{"event_memory_version":1,"event_memory":[{"sources":[{"message_id":41}]}]}`,
			wantError:  true,
		},
		{
			name:       "duplicate boundary anchor id",
			structured: `{"highlights":[{"text":"move","life_event":{"anchor_id":"first"}}]}`,
			boundary:   `{"event_memory_version":1,"event_memory":[{"anchor_id":"first","sources":[{"message_id":41}]},{"anchor_id":"first","sources":[{"message_id":42}]}]}`,
			wantError:  true,
		},
		{
			name:       "invalid structured shape",
			structured: `{"highlights":"invalid"}`,
			boundary:   defaultBoundary,
			wantError:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPersonBriefFixture(t, "same-row-event-memory")
			_, err := f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, true, "test", false)
			require.NoError(t, err)
			input := f.briefInsert(7700, personBriefNow)
			input.Structured = jsontext.Value(tc.structured)
			input.Boundary = jsontext.Value(tc.boundary)
			f.applyBrief(t, input)
			got, enrolled, err := f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, enrolled)
			require.NotNil(t, got.Boundary)
			require.Len(t, got.Boundary.EventMemory, 2)
			first, second := got.Boundary.EventMemory[0], got.Boundary.EventMemory[1]
			assert.Equal(t, "first", first.AnchorID)
			assert.Equal(t, "second", second.AnchorID)
			assert.Equal(t, "move", first.Highlight.Text)
			assert.Equal(t, "trip", second.Highlight.Text)
			require.NotNil(t, first.Highlight.LifeEvent)
			require.NotNil(t, second.Highlight.LifeEvent)
			assert.Equal(t, "first", first.Highlight.LifeEvent.AnchorID)
			assert.Equal(t, "second", second.Highlight.LifeEvent.AnchorID)
			require.Len(t, first.Sources, 1)
			require.Len(t, second.Sources, 1)
			assert.Equal(t, int64(41), first.Sources[0].MessageID)
			assert.Equal(t, int64(42), second.Sources[0].MessageID)
		})
	}
}

func TestPersonSweepBriefEligibilityRejectsFutureProgramWithoutRetiringHistory(t *testing.T) {
	f := newPersonBriefFixture(t, "future-program")
	_, err := f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, true, "test", false)
	require.NoError(t, err)
	input := f.briefInsert(7700, personBriefNow)
	input.ProgramVersion = "v99"
	f.applyBrief(t, input)
	_, _, err = f.store.PersonSweepBriefEligibility(t.Context(), f.personID)
	require.ErrorContains(t, err, "unsupported program version")
	brief, err := f.store.GetPersonBriefContext(t.Context(), f.personID, 0)
	require.NoError(t, err)
	assert.Equal(t, "v99", brief.ProgramVersion)
}
