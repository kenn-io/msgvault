package icalendartest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func importICalendarForTest(t *testing.T, st *store.Store, sourceID int64, raw []byte) (store.ICalendarImportSummary, error) {
	t.Helper()
	prepared, err := store.PrepareICalendar(raw)
	if err != nil {
		return store.ICalendarImportSummary{}, err
	}
	return st.PersistICalendarContext(t.Context(), sourceID, prepared)
}

func calendarDocument(method, props string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nMETHOD:" + method + "\r\nBEGIN:VEVENT\r\nUID:family@example.com\r\n" + props + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
}

func calendarFamilyDocument() []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nMETHOD:REQUEST\r\n" +
		"BEGIN:VEVENT\r\nUID:family@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:Original series\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:family@example.com\r\nDTSTAMP:20270301T120000Z\r\nRECURRENCE-ID:20270303T120000Z\r\nDTSTART:20270303T140000Z\r\nDURATION:PT1H\r\nSUMMARY:Moved occurrence\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
}

func icsSource(t *testing.T, st *store.Store) int64 {
	t.Helper()
	source, err := st.GetOrCreateSource("ics", "synthetic-calendar")
	require.NoError(t, err)
	return source.ID
}

func emailEvents(t *testing.T, st *store.Store, source int64) []int64 {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id=? AND message_type='calendar_event' ORDER BY id`), source)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func TestICalendarAddGuest(t *testing.T) {
	for name, raw := range map[string][]byte{
		"single": calendarDocument("PUBLISH", "DTSTAMP:20270301T120000Z\r\nDTSTART:20270302T110000Z\r\nDURATION:PT1H"),
		"series": calendarFamilyDocument(),
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			_, err := importICalendarForTest(t, st, source, raw)
			require.NoError(t, err)
			ids := emailEvents(t, st, source)
			updated := strings.NewReplacer(
				"DTSTAMP:", "ORGANIZER:mailto:owner@example.com\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1\r\nDTSTAMP:",
				"DTSTART:20270302T110000Z", "DTSTART:20270302T120000Z",
				"DTSTART:20270303T140000Z", "DTSTART:20270303T150000Z",
			).Replace(string(raw))
			summary, err := importICalendarForTest(t, st, source, []byte(updated))
			require.NoError(t, err)
			assert.Equal(t, len(ids), summary.Changed)
			require.Equal(t, ids, emailEvents(t, st, source))
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
			require.NoError(t, err)
			require.Len(t, page.Occurrences, len(ids))
			assert.Equal(t, 12, page.Occurrences[0].Start.Hour())
			if name == "series" {
				assert.Equal(t, 15, page.Occurrences[1].Start.Hour())
			}
			summary, err = importICalendarForTest(t, st, source, []byte(updated))
			require.NoError(t, err)
			assert.Equal(t, len(ids), summary.Unchanged)
		})
	}
}

func TestICalendarMoveOccurrenceAfterAddingGuest(t *testing.T) {
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	family := string(calendarFamilyDocument())
	series, _, ok := strings.Cut(family, "END:VEVENT\r\n")
	require.True(t, ok)
	series += "END:VEVENT\r\nEND:VCALENDAR\r\n"
	withGuest := strings.NewReplacer("DTSTAMP:", "ORGANIZER:mailto:owner@example.com\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1\r\nDTSTAMP:")
	for _, raw := range []string{series, withGuest.Replace(series), withGuest.Replace(family)} {
		_, err := importICalendarForTest(t, st, source, []byte(raw))
		require.NoError(t, err)
	}
	ids := emailEvents(t, st, source)
	require.Len(t, ids, 2)
	var conversations int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_id = ?"), source).Scan(&conversations))
	assert.Equal(t, 1, conversations)
}

// The moved date was first saved next to its series, and arrives alone after
// the series gained a guest.
func TestICalendarMovedDateAloneAfterSeriesGainsGuest(t *testing.T) {
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	family := string(calendarFamilyDocument())
	series, _, ok := strings.Cut(family, "END:VEVENT\r\n")
	require.True(t, ok)
	series += "END:VEVENT\r\nEND:VCALENDAR\r\n"
	header, _, ok := strings.Cut(family, "BEGIN:VEVENT")
	require.True(t, ok)
	moved := header + family[strings.LastIndex(family, "BEGIN:VEVENT"):]
	withGuest := strings.NewReplacer("DTSTAMP:", "ORGANIZER:mailto:owner@example.com\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1\r\nDTSTAMP:")
	for _, raw := range []string{family, withGuest.Replace(series), withGuest.Replace(moved)} {
		_, err := importICalendarForTest(t, st, source, []byte(raw))
		require.NoError(t, err)
	}
	require.Len(t, emailEvents(t, st, source), 2)
	from := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Len(t, page.Occurrences, 1)
	assert.Equal(t, 14, page.Occurrences[0].Start.UTC().Hour())
}

func TestICalendarAddGuestCancelledDate(t *testing.T) {
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	raw := strings.Replace(string(calendarFamilyDocument()), "RECURRENCE-ID:", "STATUS:CANCELLED\r\nRECURRENCE-ID:", 1)
	_, err := importICalendarForTest(t, st, source, []byte(raw))
	require.NoError(t, err)
	ids := emailEvents(t, st, source)
	updated := strings.ReplaceAll(raw, "DTSTAMP:", "ORGANIZER:mailto:owner@example.com\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1\r\nDTSTAMP:")
	_, err = importICalendarForTest(t, st, source, []byte(updated))
	require.NoError(t, err)
	require.Equal(t, ids, emailEvents(t, st, source))
	from := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Len(t, page.Occurrences, 1)
	assert.Equal(t, "cancelled", page.Occurrences[0].Status)
}

func TestICalendarAddGuestCancellationKeepsDetails(t *testing.T) {
	const organizer = "ORGANIZER:mailto:owner@example.com\r\n"
	event := func(props string) string {
		return "BEGIN:VEVENT\r\nUID:family@example.com\r\n" + organizer + "DTSTAMP:20270301T130000Z\r\nSEQUENCE:1\r\n" + props + "END:VEVENT\r\n"
	}
	const rule = "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:Original series\r\n"
	const date = "RECURRENCE-ID:20270303T120000Z\r\n"
	for name, tc := range map[string]struct {
		events      string
		occurrences int
	}{
		"date without title": {event(rule) + event("STATUS:CANCELLED\r\n"+date), 2},
		"date with title":    {event(rule) + event("STATUS:CANCELLED\r\nSUMMARY:Moved occurrence\r\n"+date), 2},
		"whole series":       {event("STATUS:CANCELLED\r\n"+rule) + event("STATUS:CANCELLED\r\n"+date), 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			original := strings.Replace(string(calendarFamilyDocument()), "SUMMARY:Moved occurrence", "SUMMARY:Moved occurrence\r\nDESCRIPTION:Bring snacks\r\nATTENDEE:mailto:first@example.com", 1)
			update := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" + tc.events + "END:VCALENDAR\r\n"
			for _, raw := range []string{original, update, strings.ReplaceAll(update, "SEQUENCE:1", "SEQUENCE:2")} {
				_, err := importICalendarForTest(t, st, source, []byte(raw))
				require.NoError(t, err)
			}
			ids := emailEvents(t, st, source)
			require.Len(t, ids, 2)
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
			require.NoError(t, err)
			require.Empty(t, page.Unexpandable)
			// A cancelled series lists only its edited dates.
			require.Len(t, page.Occurrences, tc.occurrences)
			cancelled := 0
			for _, occurrence := range page.Occurrences {
				if occurrence.Status == "cancelled" {
					cancelled++
				}
			}
			assert.Equal(t, 1, cancelled)
			raw, err := st.GetMessageRaw(ids[1])
			require.NoError(t, err)
			assert.Contains(t, string(raw), "DESCRIPTION:Bring snacks")
			assert.Contains(t, string(raw), "first@example.com")
		})
	}
}

func TestICalendarAddGuestKeepsUnrevisedPartsLinked(t *testing.T) {
	const organizer = "ORGANIZER:mailto:owner@example.com\r\nDTSTAMP:"
	family := string(calendarFamilyDocument())
	cancelled := strings.Replace(family, "RECURRENCE-ID:", "STATUS:CANCELLED\r\nRECURRENCE-ID:", 1)
	for name, tc := range map[string]struct {
		saved       string
		seriesNewer bool
		status      string
		hour        int
	}{
		"cancelled date, newer series": {cancelled, true, "cancelled", 12},
		"moved date, newer series":     {family, true, "confirmed", 14},
		"moved date, older series":     {strings.Replace(family, "DTSTAMP:", "SEQUENCE:2\r\nDTSTAMP:", 1), false, "confirmed", 14},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			series, edit, ok := strings.Cut(strings.Replace(tc.saved, "SEQUENCE:2\r\n", "", 1), "END:VEVENT\r\n")
			require.True(t, ok)
			newer := &edit
			if tc.seriesNewer {
				newer = &series
			}
			*newer = strings.Replace(*newer, "DTSTAMP:", "SEQUENCE:1\r\nDTSTAMP:", 1)
			update := strings.ReplaceAll(series+"END:VEVENT\r\n"+edit, "DTSTAMP:", organizer)
			for _, raw := range []string{tc.saved, update, update} {
				_, err := importICalendarForTest(t, st, source, []byte(raw))
				require.NoError(t, err)
			}
			require.Len(t, emailEvents(t, st, source), 2)
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
			require.NoError(t, err)
			require.Empty(t, page.Unexpandable)
			require.Len(t, page.Occurrences, 2)
			assert.Equal(t, tc.status, page.Occurrences[1].Status)
			assert.Equal(t, tc.hour, page.Occurrences[1].Start.UTC().Hour())
		})
	}
}

func TestICalendarRemoveGuestKeepsPartsLinked(t *testing.T) {
	const organizer = "ORGANIZER:mailto:owner@example.com\r\nDTSTAMP:"
	family := string(calendarFamilyDocument())
	cancelled := strings.Replace(family, "RECURRENCE-ID:", "STATUS:CANCELLED\r\nRECURRENCE-ID:", 1)
	for name, tc := range map[string]struct {
		saved, revised, status string
		hour                   int
	}{
		"cancelled date":            {cancelled, "", "cancelled", 12},
		"moved date":                {family, "", "confirmed", 14},
		"moved date, guest revised": {family, "SEQUENCE:1\r\n", "confirmed", 14},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			series, edit, ok := strings.Cut(tc.saved, "END:VEVENT\r\n")
			require.True(t, ok)
			revision := func(seriesProps, editProps, stamp string) string {
				return strings.Replace(series, "DTSTAMP:", seriesProps+stamp, 1) + "END:VEVENT\r\n" + strings.Replace(edit, "DTSTAMP:", editProps+stamp, 1)
			}
			added := revision("SEQUENCE:1\r\n", tc.revised, organizer)
			removed := revision("SEQUENCE:2\r\n", tc.revised, "DTSTAMP:")
			for _, raw := range []string{tc.saved, added, removed, removed} {
				_, err := importICalendarForTest(t, st, source, []byte(raw))
				require.NoError(t, err)
				from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
				page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
				require.NoError(t, err)
				require.Empty(t, page.Unexpandable)
				require.Len(t, page.Occurrences, 2)
				assert.Equal(t, tc.status, page.Occurrences[1].Status)
				assert.Equal(t, tc.hour, page.Occurrences[1].Start.UTC().Hour())
			}
			require.Len(t, emailEvents(t, st, source), 2)
		})
	}
}

func TestICalendarGuestChangesFollowEditedDates(t *testing.T) {
	const organizer = "ORGANIZER:mailto:owner@example.com\r\n"
	event := func(organizer, revision, props string) string {
		return "BEGIN:VEVENT\r\nUID:family@example.com\r\n" + organizer + "SEQUENCE:" + revision + "\r\nDTSTAMP:20270301T120000Z\r\nDURATION:PT1H\r\nSUMMARY:Lunch\r\n" + props + "\r\nEND:VEVENT\r\n"
	}
	const series = "DTSTART:20270302T120000Z\r\nRRULE:FREQ=DAILY;COUNT=2"
	edit := func(hour string) string {
		return "DTSTART:20270303T" + hour + "0000Z\r\nRECURRENCE-ID:20270303T120000Z"
	}
	plain := event("", "0", series) + event("", "0", edit("14"))
	// Only the moved date names an organizer.
	mixed := event("", "0", series) + event(organizer, "0", edit("14"))
	guest := event(organizer, "1", series) + event(organizer, "0", edit("14"))
	for name, tc := range map[string]struct {
		imports []string
		status  string
		hour    int
	}{
		"date moved again after the guest leaves": {[]string{event("", "0", series), event(organizer, "1", series) + event(organizer, "1", edit("14")), event("", "2", series) + event("", "2", edit("16"))}, "confirmed", 16},
		"series gains the moved date's organizer": {[]string{mixed, event(organizer, "1", series)}, "confirmed", 14},
		"old complete file after a newer one":     {[]string{mixed, event(organizer, "1", series) + event(organizer, "0", edit("14")), mixed}, "confirmed", 14},
		"date cancelled after an old file":        {[]string{plain, guest, plain, event(organizer, "2", "STATUS:CANCELLED\r\n"+edit("14"))}, "cancelled", 12},
		"only the date revised, old file again":   {[]string{plain, event(organizer, "0", series) + event(organizer, "1", edit("14")), plain, event(organizer, "2", "STATUS:CANCELLED\r\n"+edit("14"))}, "cancelled", 12},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			for _, events := range tc.imports {
				_, err := importICalendarForTest(t, st, source, []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n"+events+"END:VCALENDAR\r\n"))
				require.NoError(t, err)
			}
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
			require.NoError(t, err)
			require.Len(t, page.Occurrences, 2)
			assert.Equal(t, tc.status, page.Occurrences[1].Status)
			assert.Equal(t, tc.hour, page.Occurrences[1].Start.UTC().Hour())
		})
	}
}

func TestICalendarKeepsEventsSharingUID(t *testing.T) {
	event := func(organizer, revision, props, title string) string {
		if organizer != "" {
			organizer = "ORGANIZER:mailto:" + organizer + "@example.com\r\n"
		}
		return "BEGIN:VEVENT\r\nUID:shared@example.com\r\n" + organizer + "SEQUENCE:" + revision + "\r\nDTSTAMP:20270301T120000Z\r\nDURATION:PT1H\r\n" + props + "\r\nSUMMARY:" + title + "\r\nEND:VEVENT\r\n"
	}
	const start = "DTSTART:20270302T120000Z"
	const series = start + "\r\nRRULE:FREQ=DAILY;COUNT=2"
	const edit = "DTSTART:20270303T140000Z\r\nRECURRENCE-ID:20270303T120000Z"
	plain, first, second := event("", "0", start, "Plain"), event("first", "1", start, "First"), event("second", "2", start, "Second")
	plainSeries := event("", "0", series, "Plain") + event("", "0", edit, "Plain edit")
	firstSeries := event("first", "0", series, "First")
	for name, tc := range map[string]struct {
		imports []string
		want    []string
	}{
		"same file":                    {[]string{plain + first, plain + first}, []string{"First", "Plain"}},
		"two organizers, later files":  {[]string{plain, first, second, first}, []string{"First", "Second"}},
		"two organizers, one file":     {[]string{plain, first, first + second, event("first", "3", start, "First again") + second}, []string{"First again", "Second"}},
		"edit of the organizer's copy": {[]string{plainSeries + firstSeries, event("first", "1", edit, "First edit"), firstSeries + event("first", "1", edit, "First edit")}, []string{"Plain", "Plain edit", "First", "First edit"}},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			for _, events := range tc.imports {
				_, err := importICalendarForTest(t, st, source, []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n"+events+"END:VCALENDAR\r\n"))
				require.NoError(t, err)
			}
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
			require.NoError(t, err)
			var titles []string
			for _, occurrence := range page.Occurrences {
				titles = append(titles, occurrence.Subject)
			}
			assert.ElementsMatch(t, tc.want, titles)
			if slices.Contains(tc.want, "First edit") {
				var conversations int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE subject IN ('First','First edit')`).Scan(&conversations))
				assert.Equal(t, 1, conversations)
			}
		})
	}
}

func TestICalendarCancelAfterAddingGuest(t *testing.T) {
	for name, fields := range map[string]string{
		"without start": "",
		"title only":    "\r\nSUMMARY:Lunch",
		"with start":    "\r\nDTSTART:20270302T110000Z",
	} {
		t.Run(name, func(t *testing.T) {
			testICalendarCancelAfterAddingGuest(t, fields)
		})
	}
}

func testICalendarCancelAfterAddingGuest(t *testing.T, fields string) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	const details = "DTSTAMP:20270301T120000Z\r\nDTSTART:20270302T110000Z\r\nDURATION:PT1H\r\nSUMMARY:Lunch"
	const organizer = "ORGANIZER:mailto:owner@example.com"
	for _, raw := range [][]byte{
		calendarDocument("PUBLISH", details),
		calendarDocument("PUBLISH", details+"\r\n"+organizer+"\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1"),
		calendarDocument("CANCEL", organizer+"\r\nDTSTAMP:20270301T130000Z\r\nSEQUENCE:2"+fields),
	} {
		_, err := importICalendarForTest(t, st, source, raw)
		require.NoError(t, err)
	}
	start := time.Date(2027, 3, 2, 11, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), start, start.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, page.Occurrences, 1)
	event := page.Occurrences[0]
	assert.Equal(t, "cancelled", event.Status)
	assert.Equal(t, "Lunch", event.Subject)
	assert.True(t, start.Equal(event.Start))
}

func TestICalendarCancelEditedDateWithNewOrganizer(t *testing.T) {
	const revision = "ORGANIZER:mailto:owner@example.com\r\nSEQUENCE:1\r\nDTSTAMP:"
	update := calendarDocument("CANCEL", revision+"20270301T130000Z\r\nRECURRENCE-ID:20270303T120000Z")
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	for _, raw := range [][]byte{calendarFamilyDocument(), update} {
		_, err := importICalendarForTest(t, st, source, raw)
		require.NoError(t, err)
	}
	from := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Len(t, page.Occurrences, 1)
	event := page.Occurrences[0]
	assert.Equal(t, "Moved occurrence", event.Subject)
	assert.True(t, from.Add(14*time.Hour).Equal(event.Start))
}

func TestICalendarRoomAttendeesAreNotParticipants(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	raw := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER:mailto:organizer@example.com\r\nATTENDEE:mailto:guest@example.org\r\nATTENDEE;CUTYPE=ROOM:mailto:conference@example.org")
	_, err := importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	for _, tc := range []struct {
		email string
		want  int
	}{
		{"organizer@example.com", 1}, {"guest@example.org", 1},
		{"conference@example.org", 0},
	} {
		var count int
		requirements.NoError(st.DB().QueryRow(st.Rebind(`SELECT COUNT(*) FROM participants WHERE email_address=?`), tc.email).Scan(&count))
		assertions.Equal(tc.want, count, tc.email)
	}
}

func TestICalendarAttendeeEmailSearch(t *testing.T) {
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	for i, attendee := range []string{
		"ATTENDEE:mailto:robin@example.org",
		"ATTENDEE;EMAIL=robin@example.org:urn:uuid:1234",
		"ATTENDEE;EMAIL=^'robin^'@example.org:urn:uuid:3456",
		`ATTENDEE;EMAIL="^'robin guest^'@example.org":urn:uuid:5678`,
	} {
		raw := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER:mailto:host@example.org\r\n"+attendee)
		raw = []byte(strings.Replace(string(raw), "family@example.com", fmt.Sprintf("event%d@example.com", i), 1))
		_, err := importICalendarForTest(t, st, source, raw)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		email, query string
		count        int
	}{
		{"robin@example.org", "to:robin@example.org", 3},
		{"robin guest@example.org", `to:"robin guest"`, 1},
	} {
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM message_recipients r JOIN participants p ON p.id=r.participant_id WHERE p.email_address=? AND r.recipient_type='to'`), tc.email).Scan(&count))
		assert.Equal(t, tc.count, count)
		_, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse(tc.query), 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, tc.count, total)
	}
	raw := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER;EMAIL=host@example.org:urn:uuid:host\r\nATTENDEE;EMAIL=host@example.org:urn:uuid:host")
	raw = []byte(strings.Replace(string(raw), "family@example.com", "organizer@example.com", 1))
	_, err := importICalendarForTest(t, st, source, raw)
	require.NoError(t, err)
	_, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:host@example.org"), 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	st = testutil.NewTestStore(t)
	source = icsSource(t, st)
	raw = calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER;EMAIL=host@example.org:https://example.org/users/A\r\nATTENDEE;EMAIL=guest@example.org:https://example.org/users/a")
	raw = []byte(strings.Replace(string(raw), "family@example.com", "case-sensitive@example.com", 1))
	_, err = importICalendarForTest(t, st, source, raw)
	require.NoError(t, err)
	_, total, err = st.SearchMessagesQueryContext(t.Context(), search.Parse("to:guest@example.org"), 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
}

func TestICalendarNominalDurationUnexpandable(t *testing.T) {
	for _, tc := range []struct{ name, props string }{
		{"nominal duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:P1D"},
		{"spring gap", "DTSTART;TZID=America/New_York:20270314T023000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			st := testutil.NewTestStore(t)
			source := icsSource(t, st)
			_, err := importICalendarForTest(t, st, source, calendarDocument("REQUEST", tc.props+"\r\nRRULE:FREQ=DAILY;COUNT=3"))
			r.NoError(err)
			from := time.Date(2027, 3, 13, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 4))
			r.NoError(err)
			r.Len(page.Unexpandable, 1)
			r.Empty(page.Occurrences)
			r.Contains(page.Unexpandable[0].Reason, "unsupported")
		})
	}
}

// A calendar server links a moved date to its series across organizers.
func TestICalendarMovedOccurrenceWithGuestKeepsSeriesLink(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source := icsSource(t, st)
	raw := strings.Replace(string(calendarFamilyDocument()), "RECURRENCE-ID:", "ORGANIZER:mailto:host@example.org\r\nATTENDEE:mailto:guest@example.org\r\nRECURRENCE-ID:", 1)
	header, _, found := strings.Cut(raw, "BEGIN:VEVENT")
	requirements.True(found)
	edit := raw[strings.LastIndex(raw, "BEGIN:VEVENT"):]
	series := strings.TrimSuffix(strings.TrimPrefix(raw, header), edit)
	later := header + series + strings.NewReplacer("RECURRENCE-ID:", "SEQUENCE:2\r\nRECURRENCE-ID:", "T140000Z", "T150000Z").Replace(edit)
	from := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		document string
		hour     int
	}{{raw, 14}, {later, 15}} {
		prepared, err := store.PrepareCalendarResource([]byte(step.document), "")
		requirements.NoError(err)
		_, err = st.PersistICalendarContext(t.Context(), source, prepared)
		requirements.NoError(err)
		page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
		requirements.NoError(err)
		requirements.Len(page.Occurrences, 1)
		assertions.Equal(step.hour, page.Occurrences[0].Start.UTC().Hour())
	}
	var conversations int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_id=?`), source).Scan(&conversations))
	assertions.Equal(1, conversations)
}
