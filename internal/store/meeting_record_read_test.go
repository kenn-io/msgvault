package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

func TestMeetingRecordNoteLookupSharesBudget(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"event_20270314T100000Z"}}`
	projectionFixture(t, st, "first", "granola_json", raw)
	projectionFixture(t, st, "second", "granola_json", raw)
	budget := 1
	_, err := st.meetingNoteKeys(t.Context(), []string{meetinglink.CanonicalKey("google_event_id", "owner@example.com", "event_20270314T100000Z", nil).Text()}, &budget)
	assert.ErrorIs(t, err, calendarwindow.ErrQueryTooBroad)
}

func TestMeetingRecordSkipsUnrelatedExceptionsWithinBudget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	data, master := calendarFixture(t, st, "master-budget", `{"id":"cap-series","iCalUID":"uid@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	const readLimit = 10
	bulkCalendarCandidates(t, st, data.Message.SourceID, data.Message.ConversationID, "exception", readLimit+2)
	_, err := st.db.Exec(`UPDATE calendar_events SET ical_uid = 'uid@example.org' WHERE kind = 'exception'`)
	require.NoError(err)
	ctx, release, err := st.BeginReadSnapshotContext(t.Context())
	require.NoError(err)
	defer release()
	at := time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)
	key := meetinglink.CanonicalKey("ical_uid", "", "uid@example.org", &at)
	budget := readLimit
	var unexpandable []calendarwindow.CalendarUnexpandable
	matches, err := st.meetingOccurrencesForKeys(ctx, []meetinglink.Key{key}, &budget, &unexpandable)
	require.NoError(err)
	require.Len(matches[key], 1)
	assert.Equal(fmt.Sprintf("evt:%d@20270314T100000Z", master), matches[key][0].Ref)
}

func occurrenceIdentity(t *testing.T, key string) calrecur.Identity {
	t.Helper()
	_, identity, ok := calrecur.ParseInstanceID("event_" + key)
	require.True(t, ok)
	return identity
}
