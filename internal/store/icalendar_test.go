package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
)

func importICalendarForTest(t *testing.T, st *Store, sourceID int64, raw []byte) (ICalendarImportSummary, error) {
	t.Helper()
	prepared, err := PrepareICalendar(raw)
	if err != nil {
		return ICalendarImportSummary{}, err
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
func icsSource(t *testing.T, st *Store) int64 {
	t.Helper()
	source, err := st.GetOrCreateSource("ics", "synthetic-calendar")
	require.NoError(t, err)
	return source.ID
}

func TestICalendarUIDCommas(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	const props = "DTSTAMP:20270301T120000Z\r\nORGANIZER:mailto:owner@example.com\r\nDTSTART:20270302T120000Z\r\nEND:VEVENT\r\n"
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:series,1@example.com\r\n" + props +
		"BEGIN:VEVENT\r\nUID:series,2@example.com\r\n" + props +
		"END:VCALENDAR\r\n"
	_, err := importICalendarForTest(t, st, source, []byte(raw))
	require.NoError(t, err)
	var uids []string
	for _, id := range emailEvents(t, st, source) {
		uids = append(uids, calendarRows(t, st, id)[0].Event.ICalUID)
	}
	assert.ElementsMatch(t, []string{"series,1@example.com", "series,2@example.com"}, uids)
}

func TestICalendarDeclaredTimeZone(t *testing.T) {
	requirements := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	text := string(calendarDocument("REQUEST", "DTSTAMP:20270101T000000Z\r\nDTSTART:20270115T090000"))
	text = strings.Replace(text, "BEGIN:VEVENT", "X-WR-TIMEZONE:America/New_York\r\nBEGIN:VEVENT", 1)
	text = strings.Replace(text, "END:VCALENDAR", "BEGIN:VEVENT\r\nUID:second@example.com\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270115T090000\r\nEND:VEVENT\r\nEND:VCALENDAR", 1)
	source := icsSource(t, st)
	_, err := importICalendarForTest(t, st, source, []byte(text))
	requirements.NoError(err)
	ids := emailEvents(t, st, source)
	requirements.Len(ids, 2)
	for _, id := range ids {
		row := calendarRows(t, st, id)[0]
		requirements.NotNil(row.Event.Start)
		requirements.Equal("2027-01-15T14:00:00Z", row.Event.Start.Format(time.RFC3339))
		var body string
		requirements.NoError(st.db.QueryRowContext(t.Context(), "SELECT body_text FROM message_bodies WHERE message_id=?", id).Scan(&body))
		assert.Contains(t, body, "When: 2027-01-15 09:00")
	}
}

func TestICalendarInvalidFloatingRecurrenceDate(t *testing.T) {
	for _, name := range []string{"RDATE", "EXDATE"} {
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			source := icsSource(t, st)
			property := name + ":20270303T090000,invalid"
			raw := calendarDocument("REQUEST", "DTSTART:20270302T090000Z\r\nRRULE:FREQ=DAILY;COUNT=2\r\n"+property)
			_, err := importICalendarForTest(t, st, source, raw)
			requirements.NoError(err)
			ids := emailEvents(t, st, source)
			requirements.Len(ids, 1)
			requirements.Contains(calendarRows(t, st, ids[0])[0].Event.Recurrence, property)
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 3))
			requirements.NoError(err)
			requirements.Empty(page.Occurrences)
			requirements.Len(page.Unexpandable, 1)
			requirements.Equal(ids[0], page.Unexpandable[0].MessageID)
		})
	}
}

func TestICalendarCancelledSeriesOccurrences(t *testing.T) {
	for _, mode := range []string{"file", "email"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			source := icsSource(t, st)
			if mode == "email" {
				mail, err := st.GetOrCreateSource("mbox", "owner@example.com")
				r.NoError(err)
				source = mail.ID
			}
			for i, event := range [][]byte{
				calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=3\r\nSUMMARY:Original\r\nORGANIZER:mailto:organizer@example.com"),
				calendarDocument("REQUEST", "SEQUENCE:1\r\nDTSTART:20270302T140000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=3\r\nSUMMARY:Updated\r\nORGANIZER:mailto:organizer@example.com"),
				calendarDocument("CANCEL", "SEQUENCE:2\r\nORGANIZER:mailto:organizer@example.com"),
			} {
				if mode == "email" {
					persistInviteEmailForSource(t, st, source, fmt.Sprintf("cancelled-series-%d", i), inviteEmail(event))
				} else {
					_, err := importICalendarForTest(t, st, source, event)
					r.NoError(err)
				}
			}
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 3))
			r.NoError(err)
			r.Empty(page.Occurrences)
			r.Empty(page.Unexpandable)
		})
	}
}

func TestICalendarCancelledSeriesKeepsArchivedExceptions(t *testing.T) {
	for _, mode := range []string{"file", "email"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			source := icsSource(t, st)
			if mode == "email" {
				mail, err := st.GetOrCreateSource("mbox", "owner@example.com")
				r.NoError(err)
				source = mail.ID
			}
			for i, event := range [][]byte{
				[]byte(strings.ReplaceAll(string(calendarFamilyDocument()), "UID:family@example.com\r\n", "UID:family@example.com\r\nORGANIZER:mailto:organizer@example.com\r\n")),
				calendarDocument("CANCEL", "SEQUENCE:1\r\nDTSTAMP:20270301T130000Z\r\nORGANIZER:mailto:organizer@example.com"),
			} {
				if mode == "email" {
					persistInviteEmailForSource(t, st, source, fmt.Sprintf("cancelled-family-%d", i), inviteEmail(event))
				} else {
					_, err := importICalendarForTest(t, st, source, event)
					r.NoError(err)
				}
			}
			from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 3))
			r.NoError(err)
			r.Empty(page.Unexpandable)
			r.Len(page.Occurrences, 1)
			moved := page.Occurrences[0]
			assert.Equal(t, "cancelled", moved.Status)
			assert.Equal(t, time.Date(2027, 3, 3, 14, 0, 0, 0, time.UTC), moved.Start.UTC())
		})
	}
}

func TestICalendarRangeMakesSeriesUnexpandable(t *testing.T) {
	for _, mode := range []string{"file", "email"} {
		for _, tc := range []struct{ method, properties string }{
			{"REQUEST", "DTSTART:20270303T140000Z\r\nDURATION:PT1H"},
			{"CANCEL", ""},
		} {
			t.Run(mode+"/"+tc.method, func(t *testing.T) {
				r := require.New(t)
				st := newRFC822IDBackfillBackendStore(t)
				var source int64
				if mode == "email" {
					src, err := st.GetOrCreateSource("mbox", "owner@example.com")
					r.NoError(err)
					source = src.ID
				} else {
					source = icsSource(t, st)
				}
				master := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=20\r\nORGANIZER:mailto:organizer@example.com")
				edit := calendarDocument(tc.method, "RECURRENCE-ID;RANGE=THISANDFUTURE:20270303T120000Z\r\n"+tc.properties+"\r\nORGANIZER:mailto:organizer@example.com")
				if mode == "email" {
					persistInviteEmailForSource(t, st, source, "range-master", inviteEmail(master))
					persistInviteEmailForSource(t, st, source, "range-edit", inviteEmail(edit))
				} else {
					_, err := importICalendarForTest(t, st, source, master)
					r.NoError(err)
					_, err = importICalendarForTest(t, st, source, edit)
					r.NoError(err)
				}
				from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
				for _, day := range []int{0, 8} {
					start := from.AddDate(0, 0, day)
					page, err := st.ListCalendarOccurrencesContext(t.Context(), start, start.AddDate(0, 0, 1))
					r.NoError(err)
					r.Empty(page.Occurrences)
					r.Len(page.Unexpandable, 1)
					r.Equal("unsupported recurrence: RANGE=THISANDFUTURE", page.Unexpandable[0].Reason)
				}
				replacement := calendarDocument("REQUEST", "SEQUENCE:1\r\nRECURRENCE-ID:20270303T120000Z\r\nDTSTART:20270303T150000Z\r\nDURATION:PT1H\r\nORGANIZER:mailto:organizer@example.com")
				if mode == "email" {
					persistInviteEmailForSource(t, st, source, "range-replacement", inviteEmail(replacement))
				} else {
					_, err := importICalendarForTest(t, st, source, replacement)
					r.NoError(err)
				}
				page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 3))
				r.NoError(err)
				r.Empty(page.Unexpandable)
				r.Len(page.Occurrences, 3)
				r.Equal(15, page.Occurrences[1].Start.Hour())
			})
		}
	}
}

func TestICSFamilyLookupUsesIndexes(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	t.Setenv("MSGVAULT_TEST_DB", "")
	st := newRFC822IDBackfillBackendStore(t)
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+icsFamilyQuery, 0, 1, 1, "family", "family", 1, "family", 1)
	requirements.NoError(err)
	defer func() { requirements.NoError(rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		requirements.NoError(rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	requirements.NoError(rows.Err())
	plan := strings.Join(details, "\n")
	assertions.Contains(plan, "idx_source_merge_archive_only_original")
	assertions.Contains(plan, "idx_calendar_events_series_id")
}

func testICalendarEqualRevisionIgnored(t *testing.T) {
	t.Helper()
	assertions, requirements := assert.New(t), require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	raw := calendarDocument("REQUEST", "SEQUENCE:2\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nSUMMARY:First")
	first, err := importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	requirements.Equal(1, first.Changed)
	ids := emailEvents(t, st, source)
	requirements.Len(ids, 1)
	changed := []byte(strings.Replace(string(raw), "SUMMARY:First", "SUMMARY:Changed", 1))
	duplicate, err := importICalendarForTest(t, st, source, changed)
	requirements.NoError(err)
	assertions.Zero(duplicate.Changed)
	assertions.Equal(1, duplicate.Unchanged)
	assertions.Equal(ids, emailEvents(t, st, source))
	before, err := st.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	later := strings.Replace(string(changed), "20270301T120000Z", "20270301T130000Z", 1)
	_, err = importICalendarForTest(t, st, source, []byte(later))
	requirements.NoError(err)
	after, err := st.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	assertions.Greater(after, before)
	assertions.Equal("Changed", calendarRows(t, st, ids[0])[0].Subject)
}

func testICalendarCancellationWinsRevisionTie(t *testing.T) {
	t.Helper()
	assertions, requirements := assert.New(t), require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	raw := calendarDocument("REQUEST", "SEQUENCE:2\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nSUMMARY:First\r\nRRULE:FREQ=DAILY;COUNT=2\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.org")
	_, err := importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	ids := emailEvents(t, st, source)
	requirements.Len(ids, 1)
	cancel := calendarDocument("CANCEL", "STATUS:CANCELLED\r\nSEQUENCE:2\r\nDTSTAMP:20270301T120000Z")
	before, err := st.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	_, err = importICalendarForTest(t, st, source, cancel)
	requirements.NoError(err)
	after, err := st.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	assertions.Greater(after, before)
	row := calendarRows(t, st, ids[0])[0]
	assertions.Equal("cancelled", row.Event.Status)
	assertions.Equal("series", row.Event.Kind)
	_, err = importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	assertions.Equal("cancelled", calendarRows(t, st, ids[0])[0].Event.Status)
}

func TestICalendarRawIsNotEmailDedupEvidence(t *testing.T) {
	requirements := require.New(t)

	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	first := string(calendarDocument("REQUEST", "DTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z"))
	event := "BEGIN:VEVENT\r\nUID:other@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270303T120000Z\r\nEND:VEVENT\r\n"
	raw := []byte(strings.Replace(first, "END:VCALENDAR\r\n", event+"END:VCALENDAR\r\n", 1))
	_, err := importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	requirements.Len(emailEvents(t, st, source), 2)
	candidates, err := st.GetAllRawMIMECandidates(t.Context(), source)
	requirements.NoError(err)
	assert.Empty(t, candidates, "calendar event bytes are not email deduplication evidence")
}

func TestICalendarCancelledExceptionOccurrenceAndConversationStats(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	_, err := importICalendarForTest(t, st, source, calendarFamilyDocument())
	requirements.NoError(err)
	_, err = importICalendarForTest(t, st, source, calendarDocument("CANCEL", "STATUS:CANCELLED\r\nSEQUENCE:1\r\nRECURRENCE-ID:20270303T120000Z"))
	requirements.NoError(err)
	from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 2))
	requirements.NoError(err)
	requirements.Len(page.Occurrences, 2)
	assertions.Equal("cancelled", page.Occurrences[1].Status)
	assertions.Equal("Original series", page.Occurrences[1].Subject)
	var count int
	var last time.Time
	requirements.NoError(st.db.QueryRow(`SELECT c.message_count,c.last_message_at FROM conversations c JOIN messages m ON m.conversation_id=c.id WHERE m.id=?`, emailEvents(t, st, source)[0]).Scan(&count, &last))
	assertions.Equal(2, count)
	assertions.Equal(time.Date(2027, 3, 3, 14, 0, 0, 0, time.UTC), last.UTC())
}

func TestICalendarCancelledExceptionOccurrences(t *testing.T) {
	for _, tc := range []struct {
		name, props, subject string
		emails               []string
	}{
		{"unedited occurrence inherits master", "", "Team meeting", []string{"guest@example.org", "owner@example.com"}},
		{"explicit sparse fields kept", "SUMMARY:Called off\r\nATTENDEE:mailto:other@example.org\r\n", "Team meeting", []string{"guest@example.org", "owner@example.com"}},
		{"start without details inherits master", "DTSTART:20270303T120000Z\r\n", "Team meeting", []string{"guest@example.org", "owner@example.com"}},
		{"start with explicit fields kept", "DTSTART:20270303T120000Z\r\nSUMMARY:Called off\r\nATTENDEE:mailto:other@example.org\r\n", "Team meeting", []string{"guest@example.org", "owner@example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			_, source := persistInviteEmail(t, st, "master", emailFrom("owner@example.com", calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:Team meeting\r\nATTENDEE:mailto:guest@example.org\r\nORGANIZER:mailto:owner@example.com")))
			cancel := []byte(strings.ReplaceAll(string(calendarDocument("CANCEL", "RECURRENCE-ID:20270303T120000Z\r\n"+tc.props+"ORGANIZER:mailto:owner@example.com")), "METHOD:CANCEL\r\n", ""))
			mail := []byte(strings.Replace(string(emailFrom("owner@example.com", cancel)), "text/calendar", "text/calendar; method=CANCEL", 1))
			persistInviteEmailForSource(t, st, source, "sparse-cancel", mail)
			ids := emailEvents(t, st, source)
			requirements.Len(ids, 2)
			retained, err := st.GetMessageRaw(ids[1])
			requirements.NoError(err)
			assertions.Equal(cancel, retained)
			from := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
			requirements.NoError(err)
			requirements.Len(page.Occurrences, 1)
			assertions.Equal(tc.subject, page.Occurrences[0].Subject)
			assertions.Equal("cancelled", page.Occurrences[0].Status)
			var emails []string
			for _, attendee := range page.Occurrences[0].Attendees {
				emails = append(emails, attendee.Email)
			}
			assertions.ElementsMatch(tc.emails, emails)
		})
	}
}

func TestICalendarCancellationEnd(t *testing.T) {
	for _, tc := range []struct {
		name, duration string
		count          int
	}{
		{"missing end", "", 1},
		{"explicit zero duration", "DURATION:PT0S\r\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			source := icsSource(t, st)
			_, err := importICalendarForTest(t, st, source, calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2"))
			requirements.NoError(err)
			_, err = importICalendarForTest(t, st, source, calendarDocument("CANCEL", "RECURRENCE-ID:20270303T120000Z\r\nDTSTART:20270303T120000Z\r\n"+tc.duration))
			requirements.NoError(err)
			from := time.Date(2027, 3, 3, 12, 30, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.Add(15*time.Minute))
			requirements.NoError(err)
			requirements.Len(page.Occurrences, tc.count)
			if tc.count > 0 {
				assert.Equal(t, "cancelled", page.Occurrences[0].Status)
			}
		})
	}
	t.Run("implicit all-day end", func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		st := newRFC822IDBackfillBackendStore(t)
		source := icsSource(t, st)
		raw := strings.Replace(string(calendarDocument("REQUEST", "DTSTART;VALUE=DATE:20270310")), "METHOD:REQUEST\r\n", "", 1)
		_, err := importICalendarForTest(t, st, source, []byte(raw))
		requirements.NoError(err)
		_, err = importICalendarForTest(t, st, source, calendarDocument("CANCEL", "SEQUENCE:1\r\nSTATUS:CANCELLED"))
		requirements.NoError(err)
		from := time.Date(2027, 3, 10, 0, 0, 0, 0, time.UTC)
		page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
		requirements.NoError(err)
		requirements.Len(page.Occurrences, 1)
		assertions.Equal("cancelled", page.Occurrences[0].Status)
		assertions.Equal("2027-03-11", page.Occurrences[0].EndDate)
	})
}

func TestICalendarImportsLargeFileWithSmallEvents(t *testing.T) {
	requirements := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	padding := strings.Repeat("a", maxMeetingRawBytes/2)
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nUID:first@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nX-PADDING:" + padding + "\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:second@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T130000Z\r\nX-PADDING:" + padding + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	summary, err := importICalendarForTest(t, st, source, []byte(raw))
	requirements.NoError(err)
	requirements.Equal(2, summary.Changed)
}

func TestICalendarOversizedRevisionPreservesEvent(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	initial := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nSUMMARY:Original")
	_, err := importICalendarForTest(t, st, source, initial)
	requirements.NoError(err)
	revision := calendarDocument("REQUEST", "SEQUENCE:1\r\nDTSTART:20270302T120000Z\r\nDURATION:PT1H\r\nSUMMARY:Updated\r\nDESCRIPTION:"+strings.Repeat("x", maxMeetingRawBytes))
	_, err = importICalendarForTest(t, st, source, revision)
	requirements.ErrorIs(err, errMeetingRawTooLarge)
	from := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
	requirements.NoError(err)
	requirements.Len(page.Occurrences, 1)
	assertions.Equal("Original", page.Occurrences[0].Subject)
	assertions.Empty(page.Unexpandable)
}

func TestICalendarRoomAttendeesAreNotParticipants(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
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
		requirements.NoError(st.db.QueryRow(`SELECT COUNT(*) FROM participants WHERE email_address=?`, tc.email).Scan(&count))
		assertions.Equal(tc.want, count, tc.email)
	}
}

func TestICalendarAttendeeEmailSearch(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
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
		require.NoError(t, st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients r JOIN participants p ON p.id=r.participant_id WHERE p.email_address=? AND r.recipient_type='to'`, tc.email).Scan(&count))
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
	st = newRFC822IDBackfillBackendStore(t)
	source = icsSource(t, st)
	raw = calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER;EMAIL=host@example.org:https://example.org/users/A\r\nATTENDEE;EMAIL=guest@example.org:https://example.org/users/a")
	raw = []byte(strings.Replace(string(raw), "family@example.com", "case-sensitive@example.com", 1))
	_, err = importICalendarForTest(t, st, source, raw)
	require.NoError(t, err)
	_, total, err = st.SearchMessagesQueryContext(t.Context(), search.Parse("to:guest@example.org"), 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
}

func TestICalendarRejectsInvalidZoneAtomically(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VTIMEZONE\r\nTZID:Custom/Test\r\nBEGIN:STANDARD\r\nDTSTART:20270101T000000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:sibling@example.com\r\nDTSTAMP:20260701T120000Z\r\nDTSTART:20270706T090000Z\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:old@example.com\r\nDTSTAMP:20260701T120000Z\r\nDTSTART;TZID=Custom/Test:20260706T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	_, err := importICalendarForTest(t, st, source, raw)
	require.ErrorContains(t, err, "Custom/Test")
	var count int
	require.NoError(t, st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id=?`, source).Scan(&count))
	require.Zero(t, count)
}

func TestICalendarNominalDurationUnexpandable(t *testing.T) {
	for _, tc := range []struct{ name, props string }{
		{"nominal duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:P1D"},
		{"spring gap", "DTSTART;TZID=America/New_York:20270314T023000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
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

func TestICalendarCancelledAllDayOccurrence(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	_, err := importICalendarForTest(t, st, source, calendarDocument("CANCEL", "STATUS:CANCELLED\r\nRECURRENCE-ID;VALUE=DATE:20261031"))
	require.NoError(t, err)
	ids := emailEvents(t, st, source)
	require.Len(t, ids, 1)
	dates, err := st.AllDayDates(t.Context(), ids)
	require.NoError(t, err)
	assert.Equal(t, "2026-10-31", dates[ids[0]])
}

func TestICalendarAddGuest(t *testing.T) {
	for name, raw := range map[string][]byte{
		"single": calendarDocument("PUBLISH", "DTSTAMP:20270301T120000Z\r\nDTSTART:20270302T110000Z\r\nDURATION:PT1H"),
		"series": calendarFamilyDocument(),
	} {
		t.Run(name, func(t *testing.T) {
			st := newRFC822IDBackfillBackendStore(t)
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
	st := newRFC822IDBackfillBackendStore(t)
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
	require.NoError(t, st.db.QueryRow("SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_id = ?", source).Scan(&conversations))
	assert.Equal(t, 1, conversations)
}

func TestICalendarAddGuestCancelledDate(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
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
			st := newRFC822IDBackfillBackendStore(t)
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
			st := newRFC822IDBackfillBackendStore(t)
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
			st := newRFC822IDBackfillBackendStore(t)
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
	guest := event(organizer, "1", series) + event(organizer, "0", edit("14"))
	for name, tc := range map[string]struct {
		imports []string
		status  string
		hour    int
	}{
		"date moved again after the guest leaves": {[]string{event("", "0", series), event(organizer, "1", series) + event(organizer, "1", edit("14")), event("", "2", series) + event("", "2", edit("16"))}, "confirmed", 16},
		"date cancelled after an old file":        {[]string{plain, guest, plain, event(organizer, "2", "STATUS:CANCELLED\r\n"+edit("14"))}, "cancelled", 12},
		"only the date revised, old file again":   {[]string{plain, event(organizer, "0", series) + event(organizer, "1", edit("14")), plain, event(organizer, "2", "STATUS:CANCELLED\r\n"+edit("14"))}, "cancelled", 12},
	} {
		t.Run(name, func(t *testing.T) {
			st := newRFC822IDBackfillBackendStore(t)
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
			st := newRFC822IDBackfillBackendStore(t)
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
				require.NoError(t, st.db.QueryRow(`SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE subject IN ('First','First edit')`).Scan(&conversations))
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
	st := newRFC822IDBackfillBackendStore(t)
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

func TestICalendarCancelSeriesAfterAddingGuest(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	const series = "DTSTAMP:20270301T120000Z\r\nDTSTART:20270302T110000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:Lunch\r\nDESCRIPTION:Bring snacks"
	const organizer = "ORGANIZER:mailto:owner@example.com"
	for _, raw := range [][]byte{
		calendarDocument("PUBLISH", series),
		calendarDocument("PUBLISH", series+"\r\n"+organizer+"\r\nATTENDEE:mailto:guest@example.com\r\nSEQUENCE:1"),
		calendarDocument("CANCEL", organizer+"\r\nDTSTAMP:20270301T130000Z\r\nSEQUENCE:2\r\nSUMMARY:Lunch\r\nRRULE:FREQ=DAILY;COUNT=2"),
	} {
		_, err := importICalendarForTest(t, st, source, raw)
		require.NoError(t, err)
	}
	ids := emailEvents(t, st, source)
	require.Len(t, ids, 1)
	event := calendarRows(t, st, ids[0])[0].Event
	assert.Equal(t, "cancelled", event.Status)
	assert.Equal(t, "series", event.Kind)
	require.NotNil(t, event.Start)
	assert.Equal(t, time.Date(2027, 3, 2, 11, 0, 0, 0, time.UTC), event.Start.UTC())
	var emails []string
	for _, attendee := range event.Attendees {
		emails = append(emails, attendee.Email)
	}
	assert.Contains(t, emails, "guest@example.com")
	raw, err := st.GetMessageRaw(ids[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), "DESCRIPTION:Bring snacks")
}

func TestICalendarCancelEditedDateWithNewOrganizer(t *testing.T) {
	const revision = "ORGANIZER:mailto:owner@example.com\r\nSEQUENCE:1\r\nDTSTAMP:"
	update := calendarDocument("CANCEL", revision+"20270301T130000Z\r\nRECURRENCE-ID:20270303T120000Z")
	st := newRFC822IDBackfillBackendStore(t)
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

func TestICalendarNameSearch(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	raw := calendarDocument("REQUEST", "DTSTART:20270302T120000Z\r\nORGANIZER;CN=Brackenridge:mailto:host@example.org\r\nATTENDEE:mailto:host@example.org\r\nATTENDEE;CN=Wintergreen:mailto:guest@example.org")
	_, err := importICalendarForTest(t, st, icsSource(t, st), raw)
	require.NoError(t, err)
	for _, name := range []string{"Brackenridge", "Wintergreen"} {
		_, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse(name), 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total, name)
	}
}

func TestCalendarSeriesRejectsTimedMoveAfterAllDayChange(t *testing.T) {
	series, err := PrepareICalendar(calendarDocument("REQUEST", "DTSTAMP:20270302T120000Z\r\nDTSTART;VALUE=DATE:20270302\r\nRRULE:FREQ=DAILY;COUNT=3\r\nSUMMARY:All day"))
	require.NoError(t, err)
	family, err := PrepareICalendar(calendarFamilyDocument())
	require.NoError(t, err)
	generated, known := calendarSeriesGenerates(t.Context(), series[0], family[1])
	assert.False(t, generated)
	assert.True(t, known)
}
