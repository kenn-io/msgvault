package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		{"after midnight", midnight.Add(time.Nanosecond), "2026-12-14 19:00"},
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

func TestPeopleActivityKeepsAllDayDates(t *testing.T) {
	m := peopleDateModel(t)
	m.peopleState.activity = []query.EntryRow{
		{OccurredAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), AllDayDate: "2026-12-15", Title: "Holiday"},
		{OccurredAt: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), Title: "Dinner"},
	}
	lines := m.peopleActivityLines()
	require.Len(t, lines, 6)
	assert.Equal(t, " 2026-12-15", lines[2])
	assert.Contains(t, lines[3], "● 00:00")
	assert.Equal(t, " 2026-12-08", lines[4])
	assert.Contains(t, lines[5], "● 19:00")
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
	brief.GeneratedAt = at
	brief.RejectedAt = &at
	brief.Items[0].Evidence[0].EventTime = at
	brief.Items[1].Evidence[0].EventTime = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	m.peopleState.brief = brief
	lines := m.peopleBriefStructuredLines()
	assert.Contains(t, lines[0], "Brief v2, 2026-12-08")
	assert.Contains(t, lines, " Rejected 2026-12-08")
	assert.Contains(t, lines, "     2026-12-08")
	assert.Contains(t, lines, "     2026-12-15 UTC")
}
