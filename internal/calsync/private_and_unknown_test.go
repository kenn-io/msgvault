package calsync

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gcal"
)

func TestSyncPreservesArchivedDetailsWhenSharedEventBecomesPrivate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "colleague@example.com", Summary: "Colleague", AccessRole: "reader"}}
	ev := timedEvent("e1", "Quarterly roadmap", gcal.Attendee{Email: "bob@example.com", DisplayName: "Bob"})
	ev.Description = "Discuss budget and hiring"
	ev.Location = "Room 4B"
	ev.Raw = []byte(`{"id":"e1","summary":"Quarterly roadmap","description":"Discuss budget and hiring","location":"Room 4B"}`)
	m.FullEvents["colleague@example.com"] = [][]gcal.Event{{ev}}
	m.FullSyncToken["colleague@example.com"] = "T1"

	s, st := newSyncer(t, m, Options{AllCalendars: true})
	res, err := s.Full(t.Context())
	require.NoError(err)
	require.Equal(1, res.EventsAdded)

	// Next incremental sync delivers the event marked private with stripped fields.
	redacted := gcal.Event{
		ID:         "e1",
		Status:     gcal.StatusConfirmed,
		Visibility: "private",
		Start:      ev.Start,
		End:        ev.End,
		Raw:        []byte(`{"id":"e1","visibility":"private","status":"confirmed"}`),
	}
	m.IncEvents["T1"] = [][]gcal.Event{{redacted}}
	m.IncNextToken["T1"] = "T2"

	res2, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, res2.EventsUpdated)

	srcs, err := st.GetSourcesByTypeAndAccountContext(t.Context(), gcal.SourceType, "alice@example.com")
	require.NoError(err)
	require.Len(srcs, 1)
	msg, ok := getMsg(t, st, srcs[0].ID, "e1")
	require.True(ok)

	assert.Equal("Quarterly roadmap", msg.subject.String)
	body, err := st.GetMessageBodyText(t.Context(), msg.id)
	require.NoError(err)
	assert.Contains(body, "Discuss budget and hiring")
	assert.Contains(body, "Room 4B")
	assert.Contains(body, "Bob")

	raw, err := st.GetMessageRawContext(t.Context(), msg.id)
	require.NoError(err)
	assert.Contains(string(raw), "Quarterly roadmap")
	assert.Contains(string(raw), "Discuss budget and hiring")

	metaRow, err := st.GetMessageMetadataContext(t.Context(), msg.id)
	require.NoError(err)
	var meta map[string]any
	require.NoError(json.Unmarshal([]byte(metaRow.String), &meta))
	assert.Equal("private", meta["visibility"])

	// Re-syncing the same redacted event is a no-op.
	m.IncEvents["T2"] = [][]gcal.Event{{redacted}}
	m.IncNextToken["T2"] = "T3"
	res3, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(0, res3.EventsUpdated)
}

func TestSyncStripsHTMLDescriptionAndPreservesLinks(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
	ev := timedEvent("html-1", "Planning")
	ev.Description = `<p>Agenda: <a href="https://x.example/doc">pelican plan</a><br>Q&amp;A</p>`
	m.FullEvents["primary"] = [][]gcal.Event{{ev}}
	m.FullSyncToken["primary"] = "T1"

	s, st := newSyncer(t, m, Options{})
	_, err := s.Full(t.Context())
	require.NoError(err)

	msg, ok := getMsg(t, st, primarySource(t, st).ID, "html-1")
	require.True(ok)
	body, err := st.GetMessageBodyText(t.Context(), msg.id)
	require.NoError(err)
	assert.Contains(body, "Agenda: pelican plan")
	assert.Contains(body, "Q&A")
	assert.Contains(body, "https://x.example/doc")
	assert.NotContains(body, "<p>")
	assert.NotContains(body, "<a ")
	assert.NotContains(body, "<br>")
}

func TestSyncErrorsOnUnknownCalendarIDsWhileSyncingValidOnes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{
		{ID: "team@group.calendar.google.com", Summary: "Team", AccessRole: "owner"},
	}
	m.FullEvents["team@group.calendar.google.com"] = [][]gcal.Event{{timedEvent("e1", "Standup")}}
	m.FullSyncToken["team@group.calendar.google.com"] = "T1"

	// Full sync with one valid and one mistyped calendar ID syncs the valid one
	// and reports the missing ID.
	s, st := newSyncer(t, m, Options{
		Calendars: []string{"team@group.calendar.google.com", "taem@group.calendar.google.com"},
	})
	res, err := s.Full(t.Context())
	require.Error(err)
	assert.ErrorContains(err, "taem@group.calendar.google.com")
	assert.Equal(1, res.CalendarsSynced)
	assert.Equal(1, res.EventsAdded)

	// Incremental sync with an unknown calendar ID also returns an error naming it.
	sInc := New(m, st, Options{
		AccountEmail: "alice@example.com",
		Calendars:    []string{"team@group.calendar.google.com", "missing@group.calendar.google.com"},
	})
	m.IncEvents["T1"] = nil
	m.IncNextToken["T1"] = "T2"
	resInc, err := sInc.Incremental(t.Context())
	require.Error(err)
	assert.ErrorContains(err, "missing@group.calendar.google.com")
	assert.Equal(1, resInc.CalendarsSynced)

	// RegisterCalendars also rejects unknown IDs.
	_, err = New(m, st, Options{
		AccountEmail: "alice@example.com",
		Calendars:    []string{"nope@group.calendar.google.com"},
	}).RegisterCalendars(t.Context())
	require.Error(err)
	assert.ErrorContains(err, "nope@group.calendar.google.com")
}
