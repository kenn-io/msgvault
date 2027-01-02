package store

import (
	"fmt"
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
		assert.Contains(t, body, "When: 2027-01-15 09:00 EST")
	}
}

func TestICalendarInvalidFloatingRecurrenceDate(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	for _, name := range []string{"RDATE", "EXDATE"} {
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)
			clearSources(t, st)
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
	st := newRFC822IDBackfillBackendStore(t)
	for _, mode := range []string{"file", "email"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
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
	st := newRFC822IDBackfillBackendStore(t)
	for _, mode := range []string{"file", "email"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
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
	st := newRFC822IDBackfillBackendStore(t)
	for _, mode := range []string{"file", "email"} {
		for _, tc := range []struct{ method, properties string }{
			{"REQUEST", "DTSTART:20270303T140000Z\r\nDURATION:PT1H"},
			{"CANCEL", ""},
		} {
			t.Run(mode+"/"+tc.method, func(t *testing.T) {
				r := require.New(t)
				clearSources(t, st)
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
	st := newRFC822IDBackfillBackendStore(t)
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
			clearSources(t, st)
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
	st := newRFC822IDBackfillBackendStore(t)
	for _, tc := range []struct {
		name, duration string
		count          int
	}{
		{"missing end", "", 1},
		{"explicit zero duration", "DURATION:PT0S\r\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			clearSources(t, st)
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
		clearSources(t, st)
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

// The size limit is for one retained event, not for the file that holds it.
// PrepareICalendar checks it, so an oversized event never reaches the archive.
func TestICalendarSizeLimitAppliesPerEvent(t *testing.T) {
	event := func(uid string, padding int) string {
		return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nX-PADDING:" + strings.Repeat("a", padding) + "\r\nEND:VEVENT\r\n"
	}
	calendar := func(events ...string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n")
	}
	prepared, err := PrepareICalendar(calendar(event("first@example.com", maxMeetingRawBytes/2), event("second@example.com", maxMeetingRawBytes/2)))
	require.NoError(t, err)
	require.Len(t, prepared, 2)
	prepared, err = PrepareICalendar(calendar(event("oversized@example.com", maxMeetingRawBytes)))
	require.ErrorIs(t, err, errMeetingRawTooLarge)
	assert.Empty(t, prepared)
}

func TestICalendarRejectsInvalidZoneAtomically(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nUID:sibling@example.com\r\nDTSTAMP:20260701T120000Z\r\nDTSTART:20270706T090000Z\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:old@example.com\r\nDTSTAMP:20260701T120000Z\r\nDTSTART;TZID=Unknown/Zone:20260706T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	_, err := importICalendarForTest(t, st, source, raw)
	require.ErrorContains(t, err, "Unknown/Zone")
	var count int
	require.NoError(t, st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id=?`, source).Scan(&count))
	require.Zero(t, count)
}

func TestICalendarCustomizedZoneRecurrenceAndBody(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	source := icsSource(t, st)
	// Outlook-style Customized Time Zone with DST spanning spring-forward in March 2027.
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Customized Time Zone\r\n" +
		"BEGIN:STANDARD\r\nDTSTART:16011101T020000\r\nRRULE:FREQ=YEARLY;BYDAY=1SU;BYMONTH=11\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\n" +
		"BEGIN:DAYLIGHT\r\nDTSTART:16010301T020000\r\nRRULE:FREQ=YEARLY;BYDAY=2SU;BYMONTH=3\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0400\r\nEND:DAYLIGHT\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:custom-series@example.com\r\nDTSTAMP:20270301T000000Z\r\n" +
		"DTSTART;TZID=Customized Time Zone:20270313T090000\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:Custom zone standup\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n")
	_, err := importICalendarForTest(t, st, source, raw)
	requirements.NoError(err)
	ids := emailEvents(t, st, source)
	requirements.Len(ids, 1)
	var body string
	requirements.NoError(st.db.QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies WHERE message_id=?`, ids[0]).Scan(&body))
	assertions.Contains(body, "When: 2027-03-13 09:00 -05")
	from := time.Date(2027, 3, 13, 0, 0, 0, 0, time.UTC)
	page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 3))
	requirements.NoError(err)
	requirements.Empty(page.Unexpandable)
	requirements.Len(page.Occurrences, 2)
	// March 13 is standard (-05), March 14 is DST (-04): 09:00 local stays 09:00 local.
	assertions.Equal("2027-03-13T14:00:00Z", page.Occurrences[0].Start.UTC().Format(time.RFC3339))
	assertions.Equal("2027-03-14T13:00:00Z", page.Occurrences[1].Start.UTC().Format(time.RFC3339))
}

func TestICalendarCancellationMergeBothOrders(t *testing.T) {
	invite := calendarDocument("REQUEST",
		"SEQUENCE:0\r\nDTSTAMP:20270301T120000Z\r\n"+
			"DTSTART:20270305T140000Z\r\nDURATION:PT1H\r\n"+
			"SUMMARY:Workshop booking\r\n"+
			"LOCATION:Building B\r\n"+
			"DESCRIPTION:Pay at reception\r\n"+
			"ORGANIZER:mailto:host@example.com\r\n"+
			"ATTENDEE:mailto:guest@example.org")
	cancelWithNote := calendarDocument("CANCEL",
		"STATUS:CANCELLED\r\nSEQUENCE:1\r\nDTSTAMP:20270302T120000Z\r\n"+
			"DESCRIPTION:Request reimbursement by Friday\r\n"+
			"ORGANIZER:mailto:host@example.com")

	for _, order := range []string{"invite-then-cancel", "cancel-then-invite"} {
		t.Run(order, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			st := newRFC822IDBackfillBackendStore(t)
			source := icsSource(t, st)
			first, second := invite, cancelWithNote
			if order == "cancel-then-invite" {
				first, second = cancelWithNote, invite
			}
			_, err := importICalendarForTest(t, st, source, first)
			requirements.NoError(err)
			summary, err := importICalendarForTest(t, st, source, second)
			requirements.NoError(err)
			assertions.Equal(1, summary.Changed)

			ids := emailEvents(t, st, source)
			requirements.Len(ids, 1)
			row := calendarRows(t, st, ids[0])[0]
			assertions.Equal("cancelled", row.Event.Status)
			assertions.Equal("Workshop booking", row.Subject)
			requirements.NotNil(row.Event.Start)
			assertions.Equal("2027-03-05T14:00:00Z", row.Event.Start.UTC().Format(time.RFC3339))
			var emails []string
			for _, a := range row.Event.Attendees {
				emails = append(emails, a.Email)
			}
			assertions.ElementsMatch([]string{"host@example.com", "guest@example.org"}, emails)

			// Cancellation instructions are retained and searchable, while details
			// omitted by the sparse cancellation (location, time, attendees) survive.
			var body string
			requirements.NoError(st.db.QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies WHERE message_id=?`, ids[0]).Scan(&body))
			assertions.Contains(body, "Request reimbursement by Friday")
			assertions.Contains(body, "Building B")
			assertions.NotContains(body, "Pay at reception")

			_, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("reimbursement"), 0, 10)
			requirements.NoError(err)
			assertions.EqualValues(1, total)

			// Cancelled visit appears in calendar history in both import orders.
			from := time.Date(2027, 3, 5, 0, 0, 0, 0, time.UTC)
			page, err := st.ListCalendarOccurrencesContext(t.Context(), from, from.AddDate(0, 0, 1))
			requirements.NoError(err)
			requirements.Len(page.Occurrences, 1)
			assertions.Equal("cancelled", page.Occurrences[0].Status)
			assertions.Equal("Workshop booking", page.Occurrences[0].Subject)

			// Re-importing the older invitation is idempotent.
			repeat, err := importICalendarForTest(t, st, source, invite)
			requirements.NoError(err)
			assertions.Zero(repeat.Changed)
			assertions.Equal(1, repeat.Unchanged)
		})
	}
}

func TestICalendarPrepareImportSkipsUnreadableAndOversizedEvents(t *testing.T) {
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:good@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nSUMMARY:Good event\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270303T120000Z\r\nSUMMARY:No UID\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:huge@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270304T120000Z\r\nSUMMARY:Too big\r\nX-PAD:" + strings.Repeat("a", maxMeetingRawBytes) + "\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
	prepared, skipped, err := PrepareICalendarImport(raw)
	require.NoError(t, err)
	require.Len(t, prepared, 1)
	assert.Equal(t, "Good event", prepared[0].component.Summary)
	require.Len(t, skipped, 2)
	assert.Equal(t, "No UID", skipped[0].Summary)
	assert.Equal(t, "huge@example.com", skipped[1].UID)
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
