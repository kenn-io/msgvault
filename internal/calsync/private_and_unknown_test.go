package calsync

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calevent"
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
	ev.Raw = []byte(`{"id":"e1","status":"confirmed","summary":"Quarterly roadmap","description":"Discuss budget and hiring","location":"Room 4B","start":{"dateTime":"2026-04-19T16:00:00Z"},"end":{"dateTime":"2026-04-19T17:00:00Z"},"attendees":[{"email":"bob@example.com","displayName":"Bob"}]}`)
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
		Raw:        []byte(`{"id":"e1","visibility":"private","status":"confirmed","start":{"dateTime":"2026-04-19T16:00:00Z"},"end":{"dateTime":"2026-04-19T17:00:00Z"}}`),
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

	// Cancelling and then reconfirming the private event at a new time (19:00)
	// must update schedule, status, body, and calendar projection while keeping
	// the archived title, notes, location, and attendees.
	m.IncEvents["T3"] = [][]gcal.Event{{{ID: "e1", Status: gcal.StatusCancelled}}}
	m.IncNextToken["T3"] = "T4"
	resCancel, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, resCancel.EventsCancelled)

	movedStart := time.Date(2026, 4, 19, 19, 0, 0, 0, time.UTC)
	movedEnd := time.Date(2026, 4, 19, 20, 0, 0, 0, time.UTC)
	moved := gcal.Event{
		ID:         "e1",
		Status:     gcal.StatusConfirmed,
		Visibility: "private",
		Start:      gcal.EventDateTime{DateTime: movedStart},
		End:        gcal.EventDateTime{DateTime: movedEnd},
		Raw:        []byte(`{"id":"e1","visibility":"private","status":"confirmed","start":{"dateTime":"2026-04-19T19:00:00Z"},"end":{"dateTime":"2026-04-19T20:00:00Z"}}`),
	}
	m.IncEvents["T4"] = [][]gcal.Event{{moved}}
	m.IncNextToken["T4"] = "T5"
	resMoved, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, resMoved.EventsUpdated)

	msg, ok = getMsg(t, st, srcs[0].ID, "e1")
	require.True(ok)
	assert.Equal("Quarterly roadmap", msg.subject.String)
	assert.Equal(movedStart, msg.sentAt.Time.UTC())
	body, err = st.GetMessageBodyText(t.Context(), msg.id)
	require.NoError(err)
	assert.Contains(body, "Discuss budget and hiring")
	assert.Contains(body, "19:00")

	raw, err = st.GetMessageRawContext(t.Context(), msg.id)
	require.NoError(err)
	metaRow, err = st.GetMessageMetadataContext(t.Context(), msg.id)
	require.NoError(err)
	decoded, present, err := calevent.Decode(gcal.RawFormat, raw, []byte(metaRow.String), "UTC")
	require.NoError(err)
	require.True(present)
	assert.Equal("confirmed", decoded.Status)
	require.NotNil(decoded.Start)
	assert.Equal(movedStart, decoded.Start.UTC())
	require.Len(decoded.Attendees, 1)
	assert.Equal("bob@example.com", decoded.Attendees[0].Email)
}

func TestSyncAllowsOwnerToClearPrivateEventDetails(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "primary", Summary: "Primary", AccessRole: "owner"}}
	ev := timedEvent("e1", "Private Draft", gcal.Attendee{Email: "bob@example.com", DisplayName: "Bob"})
	ev.Description = "Temporary notes"
	ev.Location = "Room 1"
	m.FullEvents["primary"] = [][]gcal.Event{{ev}}
	m.FullSyncToken["primary"] = "T1"

	s, st := newSyncer(t, m, Options{})
	_, err := s.Full(t.Context())
	require.NoError(err)

	cleared := gcal.Event{
		ID:         "e1",
		Status:     gcal.StatusConfirmed,
		Visibility: "private",
		Start:      ev.Start,
		End:        ev.End,
	}
	m.IncEvents["T1"] = [][]gcal.Event{{cleared}}
	m.IncNextToken["T1"] = "T2"
	res, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, res.EventsUpdated)

	msg, ok := getMsg(t, st, primarySource(t, st).ID, "e1")
	require.True(ok)
	assert.Empty(msg.subject.String)
	body, err := st.GetMessageBodyText(t.Context(), msg.id)
	require.NoError(err)
	assert.NotContains(body, "Temporary notes")
	assert.NotContains(body, "Room 1")
}

func TestSyncRespectsWriterWithoutPrivateAccessAndRoleChanges(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	// 1. writerWithoutPrivateAccess receives redacted private events and must preserve details.
	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "shared@example.com", Summary: "Shared", AccessRole: "writerWithoutPrivateAccess"}}
	ev := timedEvent("e1", "Confidential Review", gcal.Attendee{Email: "bob@example.com", DisplayName: "Bob"})
	ev.Description = "Private agenda"
	ev.Raw = []byte(`{"id":"e1","status":"confirmed","summary":"Confidential Review","description":"Private agenda","start":{"dateTime":"2026-04-19T16:00:00Z"},"end":{"dateTime":"2026-04-19T17:00:00Z"},"attendees":[{"email":"bob@example.com","displayName":"Bob"}]}`)
	m.FullEvents["shared@example.com"] = [][]gcal.Event{{ev}}
	m.FullSyncToken["shared@example.com"] = "T1"

	s, st := newSyncer(t, m, Options{AllCalendars: true})
	_, err := s.Full(t.Context())
	require.NoError(err)

	redacted := gcal.Event{
		ID: "e1", Status: gcal.StatusConfirmed, Visibility: "private",
		Start: ev.Start, End: ev.End,
		Raw: []byte(`{"id":"e1","visibility":"private","status":"confirmed","start":{"dateTime":"2026-04-19T16:00:00Z"},"end":{"dateTime":"2026-04-19T17:00:00Z"}}`),
	}
	m.IncEvents["T1"] = [][]gcal.Event{{redacted}}
	m.IncNextToken["T1"] = "T2"
	_, err = s.Incremental(t.Context())
	require.NoError(err)

	srcs, err := st.GetSourcesByTypeAndAccountContext(t.Context(), gcal.SourceType, "alice@example.com")
	require.NoError(err)
	require.Len(srcs, 1)
	msg, ok := getMsg(t, st, srcs[0].ID, "e1")
	require.True(ok)
	assert.Equal("Confidential Review", msg.subject.String)

	// 2. Role promoted from writerWithoutPrivateAccess -> writer: clearing private
	// details on the next incremental sync is now honored.
	m.Calendars[0].AccessRole = "writer"
	m.IncEvents["T2"] = [][]gcal.Event{{redacted}}
	m.IncNextToken["T2"] = "T3"
	_, err = s.Incremental(t.Context())
	require.NoError(err)

	msg, ok = getMsg(t, st, srcs[0].ID, "e1")
	require.True(ok)
	assert.Empty(msg.subject.String, "writer clearing private details must be applied")

	// Restore details while still writer, then demote to reader and trigger a 410 resync.
	ev2 := timedEvent("e2", "Board Sync", gcal.Attendee{Email: "carol@example.com", DisplayName: "Carol"})
	ev2.Description = "Board notes"
	ev2.Raw = []byte(`{"id":"e2","status":"confirmed","summary":"Board Sync","description":"Board notes","start":{"dateTime":"2026-04-20T16:00:00Z"},"end":{"dateTime":"2026-04-20T17:00:00Z"},"attendees":[{"email":"carol@example.com","displayName":"Carol"}]}`)
	m.IncEvents["T3"] = [][]gcal.Event{{ev2}}
	m.IncNextToken["T3"] = "T4"
	_, err = s.Incremental(t.Context())
	require.NoError(err)

	m.Calendars[0].AccessRole = "reader"
	m.GoneTokens["T4"] = true
	redacted2 := gcal.Event{
		ID: "e2", Status: gcal.StatusConfirmed, Visibility: "private",
		Start: ev2.Start, End: ev2.End,
		Raw: []byte(`{"id":"e2","visibility":"private","status":"confirmed","start":{"dateTime":"2026-04-20T16:00:00Z"},"end":{"dateTime":"2026-04-20T17:00:00Z"}}`),
	}
	m.FullEvents["shared@example.com"] = [][]gcal.Event{{redacted2}}
	m.FullSyncToken["shared@example.com"] = "T5"
	_, err = s.Incremental(t.Context())
	require.NoError(err)

	msg2, ok := getMsg(t, st, srcs[0].ID, "e2")
	require.True(ok)
	assert.Equal("Board Sync", msg2.subject.String, "demotion to reader before 410 resync must preserve archived private details")
	body2, err := st.GetMessageBodyText(t.Context(), msg2.id)
	require.NoError(err)
	assert.Contains(body2, "Board notes")
	assert.Contains(body2, "Carol")
}

func TestSyncDefaultSelectionContinuesAfterWriterWithoutPrivateAccessChange(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "team@example.com", Summary: "Team", AccessRole: "writer"}}
	ev := timedEvent("e1", "Initial Public Event")
	m.FullEvents["team@example.com"] = [][]gcal.Event{{ev}}
	m.FullSyncToken["team@example.com"] = "T1"

	s, _ := newSyncer(t, m, Options{})
	res, err := s.Full(t.Context())
	require.NoError(err)
	assert.Equal(1, res.CalendarsSynced)

	// Calendar permission changes from writer -> writerWithoutPrivateAccess.
	// Sync 1 records the new role; sync 2 (default options, min role = writer)
	// must still include the calendar and archive new public events.
	m.Calendars[0].AccessRole = "writerWithoutPrivateAccess"
	m.IncEvents["T1"] = nil
	m.IncNextToken["T1"] = "T2"
	res2, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, res2.CalendarsSynced)

	pub := timedEvent("e2", "New Public Event")
	m.IncEvents["T2"] = [][]gcal.Event{{pub}}
	m.IncNextToken["T2"] = "T3"
	res3, err := s.Incremental(t.Context())
	require.NoError(err)
	assert.Equal(1, res3.CalendarsSynced)
	assert.Equal(1, res3.EventsAdded)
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
	require.ErrorContains(err, "taem@group.calendar.google.com")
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
	require.ErrorContains(err, "missing@group.calendar.google.com")
	assert.Equal(1, resInc.CalendarsSynced)

	// RegisterCalendars also rejects unknown IDs.
	_, err = New(m, st, Options{
		AccountEmail: "alice@example.com",
		Calendars:    []string{"nope@group.calendar.google.com"},
	}).RegisterCalendars(t.Context())
	require.ErrorContains(err, "nope@group.calendar.google.com")
}
