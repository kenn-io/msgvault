package tui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
)

func peopleDateModel(t *testing.T) Model {
	t.Helper()
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	return resizeModel(t, New(nil, Options{DisplayLocation: zone}), 200, 30)
}

func TestPeopleContactDatesUseDisplayLocation(t *testing.T) {
	midnight := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"evening mail", time.Date(2026, 12, 9, 2, 30, 0, 0, time.UTC), "2026-12-08 21:30"},
		{"possible all-day event", midnight, "2026-12-15 UTC"},
		{"after midnight", midnight.Add(time.Second), "2026-12-14 19:00"},
		{"missing", time.Time{}, "—"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := peopleDateModel(t)
			contact := contentTestContact()
			contact.FirstAt, contact.LastAt = tc.at, tc.at
			m.peopleState.directory.Rows = []query.PersonSummary{contact}
			assert.Contains(t, m.renderPeopleView(), tc.want)

			m.peopleState.contact = &contact
			assert.Contains(t, m.peopleHeaderView(), "First "+tc.want+" | Latest "+tc.want)
			overview := m.peopleContactTabLines()
			assert.Contains(t, overview, " First interaction: "+tc.want)
			assert.Contains(t, overview, " Latest interaction: "+tc.want)
		})
	}
}

func TestPeopleTimedRowsUseDisplayLocation(t *testing.T) {
	m := peopleDateModel(t)
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	m.peopleState.inboxTypes = []peopleInboxType{{key: "sms", sources: []query.PersonInboxRow{{LatestReceivedAt: &at}}}}
	m.peopleState.selectedInboxType = "sms"
	m.peopleState.conversations = []query.ConversationRow{{LastMessageAt: at}}
	m.peopleState.meetings = []query.MessageSummary{{SentAt: at}}
	m.peopleState.files = []query.FileRow{{OccurredAt: at}}
	m.peopleState.level = peopleLevelInboxSources
	inboxes := m.peopleInboxLines()
	m.peopleState.level = peopleLevelConversations
	for name, lines := range map[string][]string{
		"inboxes":       inboxes,
		"conversations": m.peopleInboxLines(),
		"meetings":      m.peopleMeetingLines(),
		"files":         m.peopleFileLines(),
	} {
		assert.Contains(t, strings.Join(lines, "\n"), "2026-12-08 19:00", name)
	}
}

func TestPeopleActivityGroupsLocalDayAcrossPages(t *testing.T) {
	contact := contentTestContact()
	m := peopleContentModel(&fakePeopleContentBackend{fakePeopleBackend: &fakePeopleBackend{}}, &contact)
	m.peopleState.location = peopleDateModel(t).peopleState.location
	m.peopleState.tab = peopleTabActivity
	midnight := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"rows":[
			{"key":"calendar:3","message_type":"calendar_event","occurred_at":"2026-12-09T02:30:00Z"},
			{"key":"calendar:2","message_type":"calendar_event","occurred_at":"2026-12-09T00:00:00Z","all_day_date":"2026-12-09"}
		],"next_cursor":"next"}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	engine, err := daemonclient.NewEngine(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	page, err := daemonclient.NewPeopleBrowser(engine).ListActivity(t.Context(), peoplebrowser.ActivityPageRequest{ParticipantID: contact.ID, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page.Rows, 2)
	assert.Equal(t, "2026-12-09", page.Rows[1].AllDayDate)
	msg := peopleActivityLoadedMsg{
		requestID: m.peopleState.requestID, participantID: contact.ID, presentationGeneration: m.presentationGeneration,
		page: page,
	}
	m = sendMsg(t, m, msg)
	msg.append, msg.cursor = true, "next"
	msg.page = &peoplebrowser.ActivityPage{Rows: []query.EntryRow{{Key: "email:1", OccurredAt: midnight.Add(-time.Hour)}}}
	m = sendMsg(t, m, msg)
	lines := m.peopleActivityLines()
	require.Len(t, lines, 8)
	assert.Equal(t, " 2026-12-08", lines[2])
	assert.Equal(t, " 2026-12-09", lines[4])
	assert.Equal(t, " 2026-12-08", lines[6])
	assert.Contains(t, lines[3], "● 21:30")
	assert.Contains(t, lines[5], "● 00:00")
	assert.Contains(t, lines[7], "● 18:00")
}

func TestPeopleMeetingDatesMatchMeetingsMode(t *testing.T) {
	m := peopleDateModel(t)
	at := time.Date(2026, 12, 9, 2, 30, 0, 0, time.UTC)
	m.meetingState.messages = []query.MessageSummary{{SentAt: at}}
	m.meetingState.detail = &query.MessageDetail{SentAt: at}
	assert.Contains(t, m.meetingListView(), "2026-12-08 21:30")
	assert.Contains(t, m.meetingDetailLines(), "When: Tue, 08 Dec 2026 21:30:00 EST")
}

func TestPeopleBriefDatesUseDisplayLocation(t *testing.T) {
	m := peopleDateModel(t)
	brief := testPersonBrief()
	at := time.Date(2026, 12, 9, 2, 30, 0, 0, time.UTC)
	midnight := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	brief.GeneratedAt = midnight
	brief.RejectedAt = &midnight
	brief.Items[0].Evidence[0].EventTime = at
	brief.Items[1].Evidence[0].EventTime = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	m.peopleState.brief = brief
	lines := m.peopleBriefStructuredLines()
	assert.Contains(t, lines[0], "Brief v2, 2026-12-08")
	assert.Contains(t, lines, " Rejected 2026-12-08")
	assert.Contains(t, lines, "     2026-12-08")
	assert.Contains(t, lines, "     2026-12-15 UTC")
}
