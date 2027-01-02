package store_test

import (
	"fmt"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func importRecurringICSAndProject(
	t *testing.T,
	ics string,
	timezone string,
	confirmOwner bool,
) (*storetest.Fixture, int64) {
	t.Helper()
	f := storetest.New(t)
	ctx := t.Context()

	prepared, err := store.PrepareICalendar([]byte(ics))
	require.NoError(t, err)
	source, err := f.Store.GetOrCreateSourceContext(ctx, "ics", "demo-calendar")
	require.NoError(t, err)
	if confirmOwner {
		require.NoError(t, f.Store.AddAccountIdentityContext(ctx, source.ID, "owner@example.test", "test"))
	}
	_, err = f.Store.PersistICalendarContext(ctx, source.ID, prepared)
	require.NoError(t, err)

	var participantID int64
	require.NoError(t, f.Store.DB().QueryRowContext(
		ctx, f.Store.Rebind(`SELECT id FROM participants WHERE email_address = ?`), "ada@example.test",
	).Scan(&participantID))

	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(t, err)

	if timezone == "" {
		timezone = "UTC"
	}
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{
		Timezone: timezone,
	})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)

	return f, person.ID
}

func personDayDates(days []store.PersonDay) []string {
	dates := make([]string, len(days))
	for i, d := range days {
		dates[i] = d.LocalDate
	}
	return dates
}

func TestPersonDaysContext_RecurringMeetings(t *testing.T) {
	const baseHeader = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//demo//EN\r\n"
	const baseFooter = "END:VCALENDAR\r\n"
	const masterEvent = "" +
		"BEGIN:VEVENT\r\n" +
		"UID:weekly@example.test\r\n" +
		"DTSTAMP:20240201T000000Z\r\n" +
		"SUMMARY:Check-in\r\n" +
		"DTSTART:20240305T160000Z\r\n" +
		"DTEND:20240305T163000Z\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=3\r\n" +
		"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
		"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
		"END:VEVENT\r\n"

	cases := []struct {
		name      string
		ics       string
		wantDates []string
	}{
		{
			name:      "unchanged three-week series lists all three dates",
			ics:       baseHeader + masterEvent + baseFooter,
			wantDates: []string{"2024-03-19", "2024-03-12", "2024-03-05"},
		},
		{
			name: "cancelled first date is omitted",
			ics: baseHeader + masterEvent +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240305T160000Z\r\n" +
				"DTSTART:20240305T160000Z\r\n" +
				"DTEND:20240305T163000Z\r\n" +
				"STATUS:CANCELLED\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-19", "2024-03-12"},
		},
		{
			name: "moved first date appears on new date only",
			ics: baseHeader + masterEvent +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240305T160000Z\r\n" +
				"DTSTART:20240307T160000Z\r\n" +
				"DTEND:20240307T163000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-19", "2024-03-12", "2024-03-07"},
		},
		{
			name: "exdate first date is omitted",
			ics: baseHeader +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"DTSTART:20240305T160000Z\r\n" +
				"DTEND:20240305T163000Z\r\n" +
				"RRULE:FREQ=WEEKLY;COUNT=3\r\n" +
				"EXDATE:20240305T160000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-19", "2024-03-12"},
		},
		{
			name: "exception moved outside series bounds is still included",
			ics: baseHeader + masterEvent +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240305T160000Z\r\n" +
				"DTSTART:20240228T160000Z\r\n" +
				"DTEND:20240228T163000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240319T160000Z\r\n" +
				"DTSTART:20240328T160000Z\r\n" +
				"DTEND:20240328T163000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-28", "2024-03-12", "2024-02-28"},
		},
		{
			name: "person removed from a moved exception is omitted on both dates",
			ics: baseHeader + masterEvent +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240305T160000Z\r\n" +
				"DTSTART:20240307T160000Z\r\n" +
				"DTEND:20240307T163000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Other Person;PARTSTAT=ACCEPTED:mailto:other@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-19", "2024-03-12"},
		},
		{
			name: "person added only to one exception sees only that date",
			ics: baseHeader +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"DTSTART:20240305T160000Z\r\n" +
				"DTEND:20240305T163000Z\r\n" +
				"RRULE:FREQ=WEEKLY;COUNT=3\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Other Person;PARTSTAT=ACCEPTED:mailto:other@example.test\r\n" +
				"END:VEVENT\r\n" +
				"BEGIN:VEVENT\r\n" +
				"UID:weekly@example.test\r\n" +
				"DTSTAMP:20240201T000000Z\r\n" +
				"SUMMARY:Check-in\r\n" +
				"RECURRENCE-ID:20240312T160000Z\r\n" +
				"DTSTART:20240314T160000Z\r\n" +
				"DTEND:20240314T163000Z\r\n" +
				"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
				"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
				"END:VEVENT\r\n" + baseFooter,
			wantDates: []string{"2024-03-14"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, personID := importRecurringICSAndProject(t, tc.ics, "UTC", false)

			// Unbounded request (no from/to), matching GET /api/v1/people/{id}/days.
			page, err := f.Store.PersonDaysContext(t.Context(), store.PersonDaysRequest{
				PersonID: personID,
			})
			require.NoError(t, err)
			assert.Equal(t, int64(len(tc.wantDates)), page.TotalCount)
			assert.Equal(t, tc.wantDates, personDayDates(page.Days))
			for _, day := range page.Days {
				assert.Equal(t, int64(1), day.EventCount, "date %s", day.LocalDate)
				assert.Equal(t, int64(0), day.DirectCount, "date %s", day.LocalDate)
				assert.Equal(t, int64(0), day.EntryCount, "date %s", day.LocalDate)
			}

			// Bounded request covering the same range produces the exact same days.
			bounded, err := f.Store.PersonDaysContext(t.Context(), store.PersonDaysRequest{
				PersonID: personID,
				From:     "2024-02-01",
				To:       "2024-04-30",
			})
			require.NoError(t, err)
			assert.Equal(t, page.TotalCount, bounded.TotalCount)
			assert.Equal(t, tc.wantDates, personDayDates(bounded.Days))
		})
	}
}

func TestPersonDaysContext_RecurringMeetingsMergeCountsFilterAndPagination(t *testing.T) {
	ics := "" +
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//demo//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:weekly@example.test\r\n" +
		"DTSTAMP:20240201T000000Z\r\n" +
		"SUMMARY:Check-in\r\n" +
		"DTSTART:20240305T160000Z\r\n" +
		"DTEND:20240305T163000Z\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=3\r\n" +
		"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
		"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	f, personID := importRecurringICSAndProject(t, ics, "UTC", true)
	ctx := t.Context()

	// Add a regular email and a daily note entry on March 12 so all three count
	// sources merge on the same day.
	ownerID := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	adaID := f.EnsureParticipant("ada@example.test", "Ada Example", "example.test")
	require.NoError(t, f.Store.AddAccountIdentityContext(ctx, f.Source.ID, "owner@example.test", "test"))
	msg := f.NewMessage().
		WithSourceMessageID("email-mar-12").
		WithSentAt(time.Date(2024, 3, 12, 12, 0, 0, 0, time.UTC)).
		WithIsFromMe(true).
		Build()
	msgID, err := f.Store.UpsertMessage(msg)
	require.NoError(t, err)
	require.NoError(t, f.Store.ReplaceMessageRecipients(msgID, "from", []int64{ownerID}, []string{"Owner"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(msgID, "to", []int64{adaID}, []string{"Ada Example"}))
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)

	_, err = f.Store.CreateDailyNoteEntryContext(ctx, store.DailyNoteEntryInput{
		LocalDate: "2024-03-12",
		Body:      "Follow up after Tuesday check-in",
		Author:    "Owner",
		PersonIDs: []int64{personID},
	})
	require.NoError(t, err)

	// Filtering with From AFTER the series's first date must still return the
	// later occurrences on March 12 and 19.
	filtered, err := f.Store.PersonDaysContext(ctx, store.PersonDaysRequest{
		PersonID: personID,
		From:     "2024-03-10",
		To:       "2024-03-31",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), filtered.TotalCount)
	require.Len(t, filtered.Days, 2)
	assert.Equal(t, store.PersonDay{
		LocalDate: "2024-03-19", EventCount: 1, DirectCount: 1, EntryCount: 0,
	}, filtered.Days[0])
	assert.Equal(t, store.PersonDay{
		LocalDate: "2024-03-12", EventCount: 2, DirectCount: 2, EntryCount: 1,
	}, filtered.Days[1])

	// Pagination across all 3 dates.
	page2, err := f.Store.PersonDaysContext(ctx, store.PersonDaysRequest{
		PersonID: personID,
		Limit:    1,
		Offset:   1,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), page2.TotalCount)
	require.Len(t, page2.Days, 1)
	assert.Equal(t, "2024-03-12", page2.Days[0].LocalDate)
	assert.Equal(t, int64(2), page2.Days[0].EventCount)
	assert.Equal(t, int64(2), page2.Days[0].DirectCount)
	assert.Equal(t, int64(1), page2.Days[0].EntryCount)
}

func TestPersonDaysContext_RecurringMeetingsRespectActivityTimezone(t *testing.T) {
	// 01:00 UTC on March 6 and March 13 is March 5 (20:00 EST) and March 12 (21:00 EDT) in America/New_York.
	ics := fmt.Sprintf("" +
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//demo//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:late-evening@example.test\r\n" +
		"DTSTAMP:20240201T000000Z\r\n" +
		"SUMMARY:Evening sync\r\n" +
		"DTSTART:20240306T010000Z\r\n" +
		"DTEND:20240306T013000Z\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=2\r\n" +
		"ORGANIZER;CN=Owner:mailto:owner@example.test\r\n" +
		"ATTENDEE;CN=Ada Example;PARTSTAT=ACCEPTED:mailto:ada@example.test\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n")

	f, personID := importRecurringICSAndProject(t, ics, "America/New_York", false)
	page, err := f.Store.PersonDaysContext(t.Context(), store.PersonDaysRequest{
		PersonID: personID,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), page.TotalCount)
	assert.Equal(t, []string{"2024-03-12", "2024-03-05"}, personDayDates(page.Days))
}
