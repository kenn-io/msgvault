package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/sourcescope"
)

func TestMeetingSuggestionsRankingSignals(t *testing.T) {
	r := require.New(t)
	start := time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)
	member := suggestMember{ID: 1, DurationKnown: true, Title: "Weekly planning", Start: start, End: start.Add(30 * time.Minute), Emails: map[string]bool{"guest@example.com": true, "room@example.com": true, "self@example.com": true, "declined@example.com": true}}
	event := calendarwindow.CalendarOccurrence{Ref: "evt:2", Subject: "Weekly planning", Start: start, End: start.Add(30 * time.Minute), Attendees: []calevent.Attendee{{Email: "Guest@example.com"}, {Email: "guest@example.com"}, {Email: "room@example.com", Role: "room"}, {Email: "self@example.com", IsCopySelf: true}, {Email: "declined@example.com", RSVP: "declined"}}}
	result, ok := rankMeetingSuggestion(member, event)
	r.True(ok)
	r.Equal(1, result.SharedAttendees)
	r.Equal(2, result.TitleTokens)
	r.Equal(30, result.OverlapMinutes)
	event.Start = member.End.Add(-20 * time.Second)
	event.End = member.End.Add(time.Minute)
	result, ok = rankMeetingSuggestion(member, event)
	r.True(ok)
	r.Equal(1, result.OverlapMinutes)
	event.Start = member.End
	event.End = event.Start.Add(time.Hour)
	_, ok = rankMeetingSuggestion(member, event)
	r.False(ok)
}

func TestMeetingSuggestionsWithheldTitle(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "title-event", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	data, note := projectionFixture(t, st, "title-note", "meeting_json", `{}`)
	data.Message.Subject = sql.NullString{String: "Example event", Valid: true}
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	for _, ref := range []meetinglink.Ref{{Kind: "msg", MessageID: note}, {Kind: "evt", MessageID: event}} {
		for _, id := range []int64{-1, 0, note, event} {
			seen := map[int64]bool{}
			var classify func(context.Context, []int64) (map[int64]bool, error)
			if id == -1 {
				classify = func(context.Context, []int64) (map[int64]bool, error) { return map[int64]bool{}, nil }
			} else if id != 0 {
				classify = func(_ context.Context, ids []int64) (map[int64]bool, error) {
					r.Contains(ids, id)
					for _, classified := range ids {
						r.False(seen[classified])
						seen[classified] = true
					}
					return map[int64]bool{id: true}, nil
				}
			}
			page, err := st.SuggestMeetingLinksContext(t.Context(), ref, 10, classify)
			r.NoError(err)
			r.Len(page.Suggestions, 1)
			if id <= 0 {
				r.Equal(2, page.Suggestions[0].TitleTokens)
			} else {
				r.Zero(page.Suggestions[0].TitleTokens)
			}
		}
	}
}

func TestMeetingSuggestionsRankingAndSavedChoices(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, first := calendarFixture(t, st, "rank-first", `{"id":"first","iCalUID":"first@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T10:30:00Z"},"attendees":[{"email":"guest@example.com"}]}`)
	calendarFixture(t, st, "rank-first-copy", `{"id":"first","iCalUID":"first@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T10:30:00Z"},"attendees":[{"email":"guest@example.com"}]}`, "copy@example.com")
	_, second := calendarFixture(t, st, "rank-second", `{"id":"second","start":{"dateTime":"2027-03-14T10:25:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"attendees":[{"email":"guest@example.com"},{"email":"other@example.com"}]}`)
	data, note := projectionFixture(t, st, "rank-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	_, err = st.db.ExecContext(t.Context(), `UPDATE meeting_details SET duration_seconds=1800 WHERE message_id=?`, note)
	r.NoError(err)
	participant, err := st.EnsureParticipant("guest@example.com", "", "")
	r.NoError(err)
	other, err := st.EnsureParticipant("other@example.com", "", "")
	r.NoError(err)
	r.NoError(st.ReplaceMessageRecipients(note, "to", []int64{participant, other}, nil))
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	page, err := st.SuggestMeetingLinksContext(t.Context(), noteRef, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 2)
	r.Equal(fmt.Sprintf("evt:%d", second), page.Suggestions[0].Ref)
	r.Equal(2, page.Suggestions[0].SharedAttendees)
	r.Equal(5, page.Suggestions[0].OverlapMinutes)
	r.Equal(fmt.Sprintf("evt:%d", first), page.Suggestions[1].Ref)
	r.Equal(1, page.Suggestions[1].SharedAttendees)
	r.Equal(30, page.Suggestions[1].OverlapMinutes)
	for _, suggestion := range page.Suggestions {
		partner, err := meetinglink.Parse(suggestion.Ref)
		r.NoError(err)
		_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, partner, "link")
		r.NoError(err)
	}
	page, err = st.SuggestMeetingLinksContext(t.Context(), noteRef, 10, nil)
	r.NoError(err)
	r.Empty(page.Suggestions)
}

func TestMeetingSuggestionsOccurrences(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, master := calendarFixture(t, st, "suggest-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"],"attendees":[{"email":"guest@example.com"}]}`)
	calendarFixture(t, st, "suggest-moved", `{"id":"moved","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-21T10:00:00Z"},"start":{"dateTime":"2027-03-21T13:00:00Z"},"end":{"dateTime":"2027-03-21T14:00:00Z"},"attendees":[{"email":"guest@example.com"}]}`)
	data, note := projectionFixture(t, st, "suggest-moved-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 21, 13, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	participant, err := st.EnsureParticipant("guest@example.com", "", "")
	r.NoError(err)
	r.NoError(st.ReplaceMessageRecipients(note, "to", []int64{participant}, nil))
	ref, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270321T100000Z", master))
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), ref, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	r.Equal(note, page.Suggestions[0].MemberMessageID)
	r.Equal(1, page.Suggestions[0].SharedAttendees)
}

func TestMeetingSuggestionsOldNotes(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "old-event", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	for i := range 3 {
		format, raw := "meeting_json", `{}`
		if i == 0 {
			format, raw = "circleback_json", `{"meeting":{"durationSeconds":604800}}`
		}
		data, _ := projectionFixture(t, st, fmt.Sprintf("old-note-%d", i), format, raw)
		at := time.Date(2027, 3, 8, 10, 0, 0, 0, time.UTC)
		if i == 2 {
			at = time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)
		}
		data.Message.SentAt = sql.NullTime{Time: at, Valid: true}
		_, err := st.UpsertMessage(data.Message)
		r.NoError(err)
	}
	page, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 2)
}

func TestMeetingSuggestionsSecondLinkedOccurrence(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, master := calendarFixture(t, st, "linked-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	_, bridge := projectionFixture(t, st, "linked-bridge", "meeting_json", `{}`)
	data, candidate := projectionFixture(t, st, "linked-candidate", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 21, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	first, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", master))
	r.NoError(err)
	second, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270321T100000Z", master))
	r.NoError(err)
	bridgeRef := meetinglink.Ref{Kind: "msg", MessageID: bridge}
	_, err = st.DecideMeetingLinkContext(t.Context(), bridgeRef, first, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), bridgeRef, second, "link")
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), second, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	r.Equal(candidate, page.Suggestions[0].MemberMessageID)
}

func TestMeetingSuggestionsBroadWindow(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	st.meetingSuggestionCandidateCapOverride = 10
	calendar, event := calendarFixture(t, st, "broad-event", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	for i := range 11 {
		data, _ := projectionFixture(t, st, fmt.Sprintf("broad-note-%d", i), "meeting_json", `{}`)
		data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
		_, err := st.UpsertMessage(data.Message)
		r.NoError(err)
	}
	_, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.ErrorIs(err, calendarwindow.ErrQueryTooBroad)
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{calendar.Message.SourceID})
	page, err := st.SuggestMeetingLinksContext(ctx, meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.NoError(err)
	r.Empty(page.Suggestions)
}

func TestMeetingSuggestionsAllDayAndPartialExpansion(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "tokyo-day", `{"id":"tokyo","start":{"date":"2027-03-15","timeZone":"Asia/Tokyo"},"end":{"date":"2027-03-16","timeZone":"Asia/Tokyo"}}`)
	_, unsupported := calendarFixture(t, st, "unsupported", `{"id":"unsupported","start":{"dateTime":"2027-03-14T16:00:00Z"},"end":{"dateTime":"2027-03-14T17:00:00Z"},"recurrence":["RRULE:FREQ=YEARLY;BYWEEKNO=20"]}`)
	calendarFixture(t, st, "unsupported-exception", `{"id":"unsupported-edit","recurringEventId":"unsupported","originalStartTime":{"dateTime":"2027-03-14T16:00:00Z"},"start":{"dateTime":"2027-03-14T16:00:00Z"},"end":{"dateTime":"2027-03-14T17:00:00Z"}}`)
	noteData, note := projectionFixture(t, st, "tokyo-note", "meeting_json", `{}`)
	noteData.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 16, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(noteData.Message)
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note}, 10, nil)
	r.NoError(err)
	r.NotEmpty(page.Unexpandable)
	r.Equal(unsupported, page.Unexpandable[0].MessageID)
	reverse, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.NoError(err)
	r.Len(reverse.Suggestions, 1)
	r.Equal(note, reverse.Suggestions[0].MemberMessageID)
	ref, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T160000Z", unsupported))
	r.NoError(err)
	reverse, err = st.SuggestMeetingLinksContext(t.Context(), ref, 10, nil)
	r.NoError(err)
	r.Len(reverse.Suggestions, 1)
	r.Equal(note, reverse.Suggestions[0].MemberMessageID)
	r.NotEmpty(reverse.Unexpandable)
	_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note}, meetinglink.Ref{Kind: "evt", MessageID: event}, "link")
	r.NoError(err)
	page, err = st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note}, 10, nil)
	r.NoError(err)
	r.NotEmpty(page.Unexpandable)
	r.Equal(unsupported, page.Unexpandable[0].MessageID)
	r.Len(page.Suggestions, 1)
	r.Equal(fmt.Sprintf("evt:%d@20270314T160000Z", unsupported), page.Suggestions[0].Ref)
}

func TestMeetingSuggestionsExcludeConflictingLink(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, first := calendarFixture(t, st, "conflict-first", `{"id":"first","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	_, second := calendarFixture(t, st, "conflict-second", `{"id":"second","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	_, bridge := projectionFixture(t, st, "conflict-bridge", "meeting_json", `{}`)
	data, note := projectionFixture(t, st, "conflict-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	a := meetinglink.Ref{Kind: "evt", MessageID: first}
	b := meetinglink.Ref{Kind: "evt", MessageID: second}
	bridgeRef := meetinglink.Ref{Kind: "msg", MessageID: bridge}
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err = st.DecideMeetingLinkContext(t.Context(), bridgeRef, a, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), bridgeRef, b, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, a, "unlink")
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), noteRef, 10, nil)
	r.NoError(err)
	r.Empty(page.Suggestions)
}

func TestMeetingSuggestionsLimit(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	for i := range 12 {
		calendarFixture(t, st, fmt.Sprintf("limit-event-%d", i), fmt.Sprintf(`{"id":"event-%d","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, i))
	}
	data, note := projectionFixture(t, st, "limit-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	ref := meetinglink.Ref{Kind: "msg", MessageID: note}
	for _, tc := range []struct{ limit, want int }{{0, 10}, {1, 1}} {
		page, err := st.SuggestMeetingLinksContext(t.Context(), ref, tc.limit, nil)
		r.NoError(err)
		r.Len(page.Suggestions, tc.want)
		for i := 1; i < len(page.Suggestions); i++ {
			previous, err := meetinglink.Parse(page.Suggestions[i-1].Ref)
			r.NoError(err)
			current, err := meetinglink.Parse(page.Suggestions[i].Ref)
			r.NoError(err)
			r.Less(previous.MessageID, current.MessageID)
		}
	}
}

func TestMeetingSuggestionsDeduplicatedSeed(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	for _, kind := range []string{"msg", "evt", "recurring"} {
		t.Run(kind, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			recurring := kind == "recurring"
			raw := `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			if recurring {
				raw = `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
			}
			_, event := calendarFixture(t, st, "seed-event", raw)
			data, note := projectionFixture(t, st, "seed-note", "meeting_json", `{}`)
			data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
			_, err := st.UpsertMessage(data.Message)
			r.NoError(err)
			var survivor, duplicate int64
			if kind == "msg" {
				survivor = note
				_, duplicate = projectionFixture(t, st, "duplicate-note", "meeting_json", `{}`)
			} else {
				survivor = event
				_, duplicate = calendarFixture(t, st, "duplicate-event", raw)
			}
			_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "seed-duplicate")
			r.NoError(err)
			if recurring {
				kind = "evt"
			}
			old := meetinglink.Ref{Kind: kind, MessageID: duplicate}
			current := meetinglink.Ref{Kind: kind, MessageID: survivor}
			if recurring {
				old, err = meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", duplicate))
				r.NoError(err)
				current, err = meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", survivor))
				r.NoError(err)
			}
			want, err := st.SuggestMeetingLinksContext(t.Context(), current, 10, nil)
			r.NoError(err)
			r.Len(want.Suggestions, 1)
			got, err := st.SuggestMeetingLinksContext(t.Context(), old, 10, nil)
			r.NoError(err)
			r.Equal(want, got)
			ctx := sourcescope.WithSourceIDs(t.Context(), []int64{})
			_, err = st.SuggestMeetingLinksContext(ctx, old, 10, nil)
			r.ErrorIs(err, sql.ErrNoRows)
		})
	}
}

func TestMeetingSuggestionsKeepsEligibleGroupedNote(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "grouped-event", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"group_20270314T100000Z"}}`
	var notes []int64
	for i, title := range []string{"Other", "Example event"} {
		data, note := projectionFixture(t, st, fmt.Sprintf("grouped-note-%d", i), "granola_json", raw)
		data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
		data.Message.Subject = sql.NullString{String: title, Valid: true}
		_, err := st.UpsertMessage(data.Message)
		r.NoError(err)
		notes = append(notes, note)
	}
	eventRef := meetinglink.Ref{Kind: "evt", MessageID: event}
	_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, meetinglink.Ref{Kind: "msg", MessageID: notes[1]}, "unlink")
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), eventRef, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	r.Equal(notes[0], page.Suggestions[0].MemberMessageID)
}

func TestMeetingSuggestionsIncompleteEventWarnings(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	for _, tc := range []struct{ name, raw string }{
		{"missing end", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"}}`},
		{"cancelled", `{"id":"event","status":"cancelled"}`},
		{"timed cancelled", `{"id":"cancelled","status":"cancelled","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, event := calendarFixture(t, st, "incomplete-event", tc.raw)
			data, _ := projectionFixture(t, st, "incomplete-note", "meeting_json", `{}`)
			data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
			_, err := st.UpsertMessage(data.Message)
			r.NoError(err)
			ref := meetinglink.Ref{Kind: "evt", MessageID: event}
			record, err := st.MeetingRecordContext(t.Context(), ref)
			r.NoError(err)
			page, err := st.SuggestMeetingLinksContext(t.Context(), ref, 10, nil)
			r.NoError(err)
			r.Equal(record.Unexpandable, page.Unexpandable)
			r.Empty(page.Suggestions)
		})
	}
}

func TestMeetingSuggestionsSubsecondOverlap(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "fraction-event", `{"id":"fraction","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T10:30:00.0001Z"}}`)
	data, note := projectionFixture(t, st, "fraction-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 30, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	for _, ref := range []meetinglink.Ref{{Kind: "msg", MessageID: note}, {Kind: "evt", MessageID: event}} {
		page, err := st.SuggestMeetingLinksContext(t.Context(), ref, 10, nil)
		r.NoError(err)
		r.Len(page.Suggestions, 1)
	}
}

func TestMeetingSuggestionsMixedDurationRanking(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	eventData, event := calendarFixture(t, st, "mixed-event", `{"id":"mixed","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T10:30:00Z"}}`)
	eventData.Message.Subject = sql.NullString{String: "Standup", Valid: true}
	_, err := st.UpsertMessage(eventData.Message)
	r.NoError(err)
	var notes []int64
	for i, title := range []string{"Other", "Standup", "Other"} {
		data, note := projectionFixture(t, st, fmt.Sprintf("mixed-note-%d", i), "meeting_json", `{}`)
		data.Message.Subject = sql.NullString{String: title, Valid: true}
		data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
		_, err = st.UpsertMessage(data.Message)
		r.NoError(err)
		notes = append(notes, note)
	}
	_, err = st.db.ExecContext(t.Context(), `UPDATE meeting_details SET duration_seconds=60 WHERE message_id=?`, notes[0])
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 3)
	r.Equal(notes[0], page.Suggestions[0].MemberMessageID)
	r.Equal(1, page.Suggestions[0].OverlapMinutes)
	r.Equal(notes[1], page.Suggestions[1].MemberMessageID)
	r.Equal(30, page.Suggestions[1].OverlapMinutes)
	r.Equal(notes[2], page.Suggestions[2].MemberMessageID)
	r.Equal(30, page.Suggestions[2].OverlapMinutes)
}

func TestMeetingSuggestionsZeroAndMissingDuration(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	_, event := calendarFixture(t, st, "duration-event", `{"id":"duration","start":{"dateTime":"2027-03-14T10:05:00Z"},"end":{"dateTime":"2027-03-14T10:20:00Z"}}`)
	zeroData, zero := projectionFixture(t, st, "zero-duration", "meeting_json", `{"duration_seconds":0,"chatwoot":{}}`)
	insideData, inside := projectionFixture(t, st, "zero-during-event", "meeting_json", `{"duration_seconds":0,"chatwoot":{}}`)
	missingData, missing := projectionFixture(t, st, "missing-duration", "meeting_json", `{}`)
	zeroData.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	insideData.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 10, 0, 0, time.UTC), Valid: true}
	missingData.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(zeroData.Message)
	r.NoError(err)
	_, err = st.UpsertMessage(insideData.Message)
	r.NoError(err)
	_, err = st.UpsertMessage(missingData.Message)
	r.NoError(err)

	members, err := st.suggestionMembers(t.Context(), []int64{zero, missing})
	r.NoError(err)
	r.Len(members, 2)
	r.True(members[0].DurationKnown)
	r.Equal(members[0].Start, members[0].End)
	r.False(members[1].DurationKnown)
	r.Equal(30*time.Minute, members[1].End.Sub(members[1].Start))

	page, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: zero}, 10, nil)
	r.NoError(err)
	r.Empty(page.Suggestions)
	page, err = st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: inside}, 10, nil)
	r.NoError(err)
	r.Empty(page.Suggestions)
	page, err = st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: missing}, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	r.Equal(fmt.Sprintf("evt:%d", event), page.Suggestions[0].Ref)
	page, err = st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	r.Equal(missing, page.Suggestions[0].MemberMessageID)
}

func TestMeetingSuggestionsBudgetAfterFirstResult(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	for i := range 2 {
		calendarFixture(t, st, fmt.Sprintf("budget-event-%d", i), fmt.Sprintf(`{"id":"budget-%d","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, i))
	}
	data, note := projectionFixture(t, st, "budget-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	ref := meetinglink.Ref{Kind: "msg", MessageID: note}
	low, high := 1, calrecur.RequestReadBudget+1
	for low < high {
		budget := low + (high-low)/2
		_, err := st.suggestMeetingLinksContext(t.Context(), ref, 1, nil, budget)
		if err == nil {
			high = budget
		} else {
			r.ErrorIs(err, calendarwindow.ErrQueryTooBroad)
			low = budget + 1
		}
	}
	oneCandidateBudget := low
	r.LessOrEqual(oneCandidateBudget, calrecur.RequestReadBudget)
	page, err := st.suggestMeetingLinksContext(t.Context(), ref, 1, nil, oneCandidateBudget)
	r.NoError(err)
	r.Len(page.Suggestions, 1)
	page, err = st.suggestMeetingLinksContext(t.Context(), ref, 2, nil, oneCandidateBudget)
	r.Len(page.Suggestions, 1)
	r.ErrorIs(err, calendarwindow.ErrQueryTooBroad)
}

func TestMeetingSuggestionsLateNotePrefersTimedMeeting(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	calendarFixture(t, st, "holiday", `{"id":"holiday","summary":"School holidays","start":{"date":"2027-03-14"},"end":{"date":"2027-03-15"}}`)
	_, meeting := calendarFixture(t, st, "budget", `{"id":"budget","summary":"Budget review","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T10:30:00Z"}}`)
	data, note := projectionFixture(t, st, "late-note", "meeting_json", `{}`)
	data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 25, 0, 0, time.UTC), Valid: true}
	_, err := st.UpsertMessage(data.Message)
	r.NoError(err)
	_, err = st.db.ExecContext(t.Context(), `UPDATE meeting_details SET duration_seconds=1800 WHERE message_id=?`, note)
	r.NoError(err)
	page, err := st.SuggestMeetingLinksContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note}, 10, nil)
	r.NoError(err)
	r.Len(page.Suggestions, 2)
	r.Equal(fmt.Sprintf("evt:%d", meeting), page.Suggestions[0].Ref)
}
