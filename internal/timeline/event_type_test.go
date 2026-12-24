package timeline_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
)

func TestTimelineCalendarEventTypes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	guest := f.EnsureParticipant("guest@example.test", "Guest", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipant(guest)
	require.NoError(err)
	source, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
	require.NoError(err)
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), source.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))

	seed := func(key, title, eventType string, start time.Time) int64 {
		end := start.Add(time.Hour)
		id, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: source.ID, SourceMessageID: key, MessageType: "calendar_event", SentAt: sql.NullTime{Time: start, Valid: true}, Subject: sql.NullString{String: title, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: title},
			RawMIME: []byte(fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q},"end":{"dateTime":%q},"attendees":[{"email":"guest@example.test"}]}`,
				key, start.Format(time.RFC3339), end.Format(time.RFC3339))),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: fmt.Sprintf(`{"calendar_id":"owner@example.test","event_type":%q}`, eventType), Valid: true},
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(id, "to", []int64{guest}, []string{"Guest"}))
		return id
	}

	now := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	seed("older-meeting", "Older meeting", "default", now.AddDate(0, -2, 0))
	homeID := seed("home", "Home", "workingLocation", now.Add(time.Hour))
	seed("focus", "Deep work", "focusTime", now.Add(2*time.Hour))
	// More newer working locations than one person read considers.
	for i := range 201 {
		seed(fmt.Sprintf("office-%d", i), "Office", "workingLocation", now.AddDate(0, 0, -1).Add(-time.Duration(i)*time.Hour))
	}

	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	src := timeline.Sources{Store: f.Store, Location: time.UTC, Clock: func() time.Time { return now }}
	scope := timeline.Scope{Owner: true, AllowCalendar: true}
	titles := func(entries []timeline.Entry) []string {
		var out []string
		for _, e := range entries {
			if e.Meeting != nil {
				out = append(out, e.Meeting.Title.Text)
			}
		}
		return out
	}

	day, err := timeline.Build(t.Context(), src, timeline.Request{Date: "2026-10-22", Scope: scope})
	require.NoError(err)
	require.Len(day.Days, 1)
	assert.Equal([]string{"Deep work"}, titles(day.Days[0].Meetings))
	assert.Equal([]string{"Deep work"}, titles(day.Upcoming))
	assert.False(day.Truncated)
	assert.Contains(timeline.Markdown(day), "[focus time] Deep work")

	person, err := timeline.Build(t.Context(), src, timeline.Request{With: "guest@example.test", Scope: scope})
	require.NoError(err)
	assert.Equal([]string{"Deep work", "Older meeting"}, titles(person.History))

	around, err := timeline.Build(t.Context(), src, timeline.Request{Around: "2026-10-22T09:30:00Z", Scope: scope})
	require.NoError(err)
	assert.Equal([]string{"Deep work"}, titles(around.History))

	anchored, err := timeline.Build(t.Context(), src, timeline.Request{Around: fmt.Sprintf("evt:%d", homeID), Scope: scope})
	require.NoError(err)
	assert.Equal([]string{"Home", "Deep work"}, titles(anchored.History))

	page, err := f.Store.ListCalendarOccurrencesContext(t.Context(), now, now.Add(3*time.Hour))
	require.NoError(err)
	types := map[string]string{}
	for _, occurrence := range page.Occurrences {
		types[occurrence.Subject] = occurrence.EventType
	}
	assert.Equal("workingLocation", types["Home"])
	assert.Equal("focusTime", types["Deep work"])
}
