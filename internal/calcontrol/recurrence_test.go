package calcontrol

import (
	"cmp"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/gcal"
)

func TestFutureSeriesSplitAndDelete(t *testing.T) {
	for _, action := range []string{"update", "delete"} {
		t.Run(action, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			r.Action = action
			r.EventID = "series"
			r.Scope = "future"
			r.OriginalStart = "2026-10-03T09:00:00Z"
			start, end := *r.Event.Start, *r.Event.End
			if action == "update" {
				r.Event = gcal.EventInput{Summary: r.Event.Summary}
			} else {
				r.Event = gcal.EventInput{}
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", ETag: `"v1"`, Summary: "Original", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)}}}
			result, err := s.Execute(t.Context(), r, nil)
			requirements.NoError(err)
			requirements.NotEmpty(result.Plan)
			assertions.Equal("update", result.Plan[0].Action)
			requirements.Len(f.patchOptions, 1)
			assertions.Equal(`"v1"`, f.patchOptions[0].IfMatch)
			requirements.NotNil(result.Plan[0].Event.Recurrence)
			assertions.Contains((*result.Plan[0].Event.Recurrence)[0], "UNTIL=20261003T085959Z")
			if action == "update" {
				requirements.Len(result.Plan, 2)
				requirements.NotNil(result.Plan[1].Event.Start)
				assertions.Equal(f.instances[0].Start.DateTime, result.Plan[1].Event.Start.DateTime)
				requirements.NotNil(result.Plan[1].Event.Recurrence)
				assertions.Contains((*result.Plan[1].Event.Recurrence)[0], "COUNT=3")
				assertions.Equal([]string{"patch:series", "insert"}, f.calls)
			} else {
				requirements.Len(result.Plan, 1)
				assertions.Equal([]string{"patch:series"}, f.calls)
			}
		})
	}
}

func TestFutureSplitRejectsOverlappingRetainedOccurrences(t *testing.T) {
	for _, tc := range []struct {
		name      string
		original  string
		start     string
		end       string
		allDay    bool
		wantError bool
	}{
		{"duplicate occurrence", "2026-10-03T09:00:00-04:00", "2026-10-02T09:00:00-04:00", "2026-10-02T10:00:00-04:00", false, true},
		{"later replacement overlaps retained occurrence", "2026-10-03T09:00:00-04:00", "2026-10-01T09:00:00-04:00", "2026-10-01T10:00:00-04:00", false, true},
		{"inside final retained occurrence", "2026-10-04T09:00:00-04:00", "2026-10-03T09:30:00-04:00", "2026-10-03T10:30:00-04:00", false, true},
		{"at final retained end", "2026-10-04T09:00:00-04:00", "2026-10-03T14:00:00Z", "2026-10-03T15:00:00Z", false, false},
		{"earlier without overlap", "2026-10-03T09:00:00-04:00", "2026-10-03T08:00:00-04:00", "2026-10-03T09:00:00-04:00", false, false},
		{"earlier between retained occurrences", "2026-10-04T09:00:00-04:00", "2026-10-03T08:00:00-04:00", "2026-10-03T09:00:00-04:00", false, false},
		{"first occurrence has no retained series", "2026-10-02T09:00:00-04:00", "2026-10-01T09:00:00-04:00", "2026-10-01T10:00:00-04:00", false, false},
		{"inside retained all-day occurrence", "2026-10-05", "2026-10-03", "2026-10-04", true, true},
		{"at retained all-day end", "2026-10-05", "2026-10-04", "2026-10-05", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			f.Calendars[0].TimeZone = "America/New_York"
			start, end := gcal.EventDateTime{TimeZone: "America/New_York"}, gcal.EventDateTime{TimeZone: "America/New_York"}
			selected, selectedEnd, changedStart, changedEnd := start, end, start, end
			rule := "RRULE:FREQ=DAILY;COUNT=4"
			if tc.allDay {
				start.Date, end.Date = "2026-10-02", "2026-10-04"
				selected.Date, changedStart.Date, changedEnd.Date = tc.original, tc.start, tc.end
				selectedEnd.Date = "2026-10-07"
				rule = "RRULE:FREQ=DAILY;INTERVAL=3;COUNT=4"
			} else {
				var err error
				start.DateTime, err = time.Parse(time.RFC3339, "2026-10-02T09:00:00-04:00")
				requirements.NoError(err)
				end.DateTime = start.DateTime.Add(time.Hour)
				selected.DateTime, err = time.Parse(time.RFC3339, tc.original)
				requirements.NoError(err)
				selectedEnd.DateTime = selected.DateTime.Add(time.Hour)
				changedStart.DateTime, err = time.Parse(time.RFC3339, tc.start)
				requirements.NoError(err)
				changedEnd.DateTime, err = time.Parse(time.RFC3339, tc.end)
				requirements.NoError(err)
			}
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", tc.original
			r.Event = gcal.EventInput{Start: &changedStart, End: &changedEnd}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
				ID: "series", ETag: `"v1"`, Start: start, End: end, Recurrence: []string{rule},
			}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: selectedEnd}}

			result, err := s.Execute(t.Context(), r, nil)
			if tc.wantError {
				requirements.ErrorIs(err, ErrInvalid)
				assertions.Empty(f.calls, "reject before shortening the original or inserting a replacement")
				return
			}
			requirements.NoError(err)
			wantCalls := []string{"patch:series", "insert"}
			if tc.original == "2026-10-02T09:00:00-04:00" {
				wantCalls = []string{"patch:series"}
			}
			assertions.Equal(wantCalls, f.calls)
			requirements.NotEmpty(result.Plan)
			assertions.Equal(&changedStart, result.Plan[len(result.Plan)-1].Event.Start)
		})
	}
}

func TestFutureSplitChecksRetainedExceptions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		day          int
		hour         int
		minute       int
		exceptionDay int
		summaryOnly  bool
		cancelled    bool
		wantError    bool
	}{
		{name: "forward move overlaps rescheduled earlier occurrence", day: 4, hour: 8, exceptionDay: 4, wantError: true},
		{name: "overlaps rescheduled earlier occurrence", day: 3, hour: 8, exceptionDay: 3, wantError: true},
		{name: "starts when earlier occurrence ends", day: 3, hour: 8, minute: 30, exceptionDay: 3},
		{name: "cancelled exception has no occupied time", day: 3, hour: 8, exceptionDay: 3, cancelled: true},
		{name: "replacement ends before rescheduled occurrence", day: 3, hour: 8, exceptionDay: 10},
		{name: "cancelled original has no occupied time", day: 2, hour: 9, exceptionDay: 3, cancelled: true},
		{name: "rescheduled original has no occupied time", day: 2, hour: 9, exceptionDay: 10},
		{name: "summary edit preserves existing overlap", day: 3, hour: 8, exceptionDay: 3, summaryOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			selected := gcal.EventDateTime{DateTime: time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
			selectedEnd := gcal.EventDateTime{DateTime: selected.DateTime.Add(time.Hour), TimeZone: "UTC"}
			changedStart := gcal.EventDateTime{DateTime: time.Date(2026, 10, tc.day, tc.hour, tc.minute, 0, 0, time.UTC), TimeZone: "UTC"}
			changedEnd := gcal.EventDateTime{DateTime: changedStart.DateTime.Add(time.Hour), TimeZone: "UTC"}
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			if tc.summaryOnly {
				r.Event = gcal.EventInput{Summary: r.Event.Summary}
			} else {
				r.Event = gcal.EventInput{Start: &changedStart, End: &changedEnd}
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
				ID: "series", ETag: `"v1"`, Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
			}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: selectedEnd}}
			exception := gcal.Event{
				ID: "earlier", RecurringEventID: "series", OriginalStartTime: start,
				Start: gcal.EventDateTime{DateTime: time.Date(2026, 10, tc.exceptionDay, 7, 30, 0, 0, time.UTC)},
				End:   gcal.EventDateTime{DateTime: time.Date(2026, 10, tc.exceptionDay, 8, 30, 0, 0, time.UTC)},
			}
			if tc.summaryOnly {
				exception.Start.DateTime = selected.DateTime.Add(30 * time.Minute)
				exception.End.DateTime = selected.DateTime.Add(90 * time.Minute)
			}
			if tc.cancelled {
				exception.Status, exception.Start, exception.End = gcal.StatusCancelled, gcal.EventDateTime{}, gcal.EventDateTime{}
			}
			f.FullEvents["team@example.com"] = [][]gcal.Event{{exception}}

			_, err := s.Execute(t.Context(), r, nil)
			if tc.wantError {
				requirements.ErrorIs(err, ErrInvalid)
				assertions.Empty(f.calls)
				return
			}
			requirements.NoError(err)
			assertions.Equal([]string{"patch:series", "insert"}, f.calls)
		})
	}
}

func TestFutureSeriesUsesCalendarTimezoneWhenEventTimezoneIsMissing(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	loc, err := time.LoadLocation("America/New_York")
	requirements.NoError(err)
	start := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 9, 0, 0, 0, loc)}
	end := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 10, 0, 0, 0, loc)}
	occurrenceStart := time.Date(2024, 3, 11, 9, 0, 0, 0, loc)
	occurrenceEnd := occurrenceStart.Add(time.Hour)
	f.Calendars[0].TimeZone = "America/New_York"
	r.Action, r.EventID, r.Scope = "update", "series", "future"
	r.OriginalStart = "2024-03-11T09:00:00-04:00"
	r.DryRun = true
	summary := "Updated future event"
	r.Event = gcal.EventInput{Summary: &summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=5"},
	}}
	f.FullEvents["team@example.com"] = [][]gcal.Event{{}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: occurrenceStart},
		Start:             gcal.EventDateTime{DateTime: occurrenceStart},
		End:               gcal.EventDateTime{DateTime: occurrenceEnd},
	}}

	result, err := s.Execute(t.Context(), r, nil)
	requirements.NoError(err)
	requirements.Len(result.Plan, 2)
	requirements.NotNil(result.Plan[0].Event.Recurrence)
	assertions.Contains((*result.Plan[0].Event.Recurrence)[0], "UNTIL=20240311T125959Z")
	requirements.NotNil(result.Plan[1].Event.Start)
	assertions.Equal("America/New_York", result.Plan[1].Event.Start.TimeZone)
	assertions.Equal("2024-03-11T13:00:00Z", result.Plan[1].Event.Start.DateTime.UTC().Format(time.RFC3339))
}

func TestFutureSeriesFirstOccurrenceUsesCalendarTimezoneForChangedBounds(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	loc, err := time.LoadLocation("America/New_York")
	requirements.NoError(err)
	start := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 9, 0, 0, 0, loc)}
	end := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 10, 0, 0, 0, loc)}
	changedStart := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 10, 0, 0, 0, loc)}
	changedEnd := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 11, 0, 0, 0, loc)}
	f.Calendars[0].TimeZone = "America/New_York"
	r.Action, r.EventID, r.Scope = "update", "series", "future"
	r.OriginalStart = start.DateTime.Format(time.RFC3339)
	r.Event = gcal.EventInput{Start: &changedStart, End: &changedEnd}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=5"},
	}}
	f.FullEvents["team@example.com"] = [][]gcal.Event{{}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime},
		Start:             start,
		End:               end,
	}}

	result, err := s.Execute(t.Context(), r, nil)

	requirements.NoError(err)
	requirements.Len(result.Plan, 1)
	requirements.NotNil(f.input.Start)
	requirements.NotNil(f.input.End)
	assertions.Equal("America/New_York", f.input.Start.TimeZone)
	assertions.Equal("America/New_York", f.input.End.TimeZone)
	assertions.Equal([]string{"patch:series"}, f.calls)
}

func TestFutureSeriesRequiresTimezoneForTimedRecurrence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	loc, err := time.LoadLocation("America/New_York")
	requirements.NoError(err)
	start := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 9, 0, 0, 0, loc)}
	end := gcal.EventDateTime{DateTime: time.Date(2024, 3, 8, 10, 0, 0, 0, loc)}
	occurrenceStart := time.Date(2024, 3, 11, 9, 0, 0, 0, loc)
	f.Calendars[0].TimeZone = ""
	r.Action, r.EventID, r.Scope = "update", "series", "future"
	r.OriginalStart = "2024-03-11T09:00:00-04:00"
	r.DryRun = true
	summary := "Updated future event"
	r.Event = gcal.EventInput{Summary: &summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=5"},
	}}
	f.FullEvents["team@example.com"] = [][]gcal.Event{{}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: occurrenceStart},
		Start:             gcal.EventDateTime{DateTime: occurrenceStart},
		End:               gcal.EventDateTime{DateTime: occurrenceStart.Add(time.Hour)},
	}}

	_, err = s.Execute(t.Context(), r, nil)
	requirements.ErrorIs(err, ErrInvalid)
	assertions.Contains(err.Error(), "time zone")
	assertions.Empty(f.calls)
}

func TestFutureSplitRejectsStartAfterExistingUntilWithoutNewRule(t *testing.T) {
	requirements := require.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	newStart := gcal.EventDateTime{DateTime: time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
	newEnd := gcal.EventDateTime{DateTime: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC), TimeZone: "UTC"}
	r.Event = gcal.EventInput{Start: &newStart, End: &newEnd}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;UNTIL=20261004T090000Z"},
	}}
	instanceStart := time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: instanceStart},
		Start:             gcal.EventDateTime{DateTime: instanceStart},
		End:               gcal.EventDateTime{DateTime: instanceStart.Add(time.Hour)},
	}}

	_, err := s.Execute(t.Context(), r, nil)

	requirements.ErrorIs(err, ErrInvalid)
	requirements.Empty(f.calls)
}

func TestFutureSplitCopiesOnlyWritableAttendeeFields(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	r.DryRun = true
	r.Event = gcal.EventInput{Summary: r.Event.Summary}
	attendees := []gcal.Attendee{{
		Email: "guest@example.com", DisplayName: "Guest", Self: true, Organizer: true, ResponseStatus: "accepted",
		Resource: true, Optional: true, AdditionalGuests: 2, Comment: "Join remotely",
	}}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Attendees: attendees, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
	}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)},
	}}

	result, err := s.Execute(t.Context(), r, nil)
	requirements.NoError(err)
	requirements.Len(result.Plan, 2)
	requirements.NotNil(result.Plan[1].Event.Attendees)
	requirements.Len(*result.Plan[1].Event.Attendees, 1)
	attendee := (*result.Plan[1].Event.Attendees)[0]
	assertions.Equal("guest@example.com", attendee.Email)
	assertions.Equal("Guest", attendee.DisplayName)
	assertions.False(attendee.Self)
	assertions.False(attendee.Organizer)
	assertions.Empty(attendee.ResponseStatus)
	assertions.True(attendee.Resource)
	assertions.True(attendee.Optional)
	assertions.Equal(2, attendee.AdditionalGuests)
	assertions.Equal("Join remotely", attendee.Comment)
	requirements.NoError(validateEventInput(result.Plan[1].Event))
	assertions.Empty(f.calls)
}

func TestFutureSplitRejectsGuestRSVPStateBeforeWriting(t *testing.T) {
	for _, responseStatus := range []string{"accepted", "declined", "tentative"} {
		t.Run(responseStatus, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			r.Event = gcal.EventInput{Summary: r.Event.Summary}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
				ID: "series", Start: start, End: end,
				Attendees:  []gcal.Attendee{{Email: "guest@example.com", ResponseStatus: responseStatus}},
				Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
			}}
			f.instances = []gcal.Event{{
				ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
				Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)},
			}}

			_, err := s.Execute(t.Context(), r, nil)
			requirements.ErrorIs(err, ErrInvalid)
			assertions.Contains(err.Error(), "RSVP")
			assertions.Empty(f.calls)
		})
	}
}

func TestDelegatedFuturePlanRequiresEventContentGrantForProviderDetails(t *testing.T) {
	for _, tc := range []struct {
		name        string
		permissions []agentgrant.Permission
		wantDetails bool
	}{
		{
			name:        "write only",
			permissions: []agentgrant.Permission{agentgrant.PermissionCalendarWrite, agentgrant.PermissionCalendarInvite},
		},
		{
			name:        "availability read does not expose event details",
			permissions: []agentgrant.Permission{agentgrant.PermissionCalendarWrite, agentgrant.PermissionCalendarInvite, agentgrant.PermissionCalendarRead},
		},
		{
			name:        "event content permission exposes event details",
			permissions: []agentgrant.Permission{agentgrant.PermissionCalendarWrite, agentgrant.PermissionCalendarInvite, agentgrant.PermissionCalendarEventRead},
			wantDetails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			updatedSummary := "Updated planning"
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			r.DryRun = true
			r.Event = gcal.EventInput{Summary: &updatedSummary}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
				ID: "series", Start: start, End: end, Summary: "Private series", Description: "Private agenda", Location: "Private room",
				Attendees:  []gcal.Attendee{{Email: "guest@example.com"}},
				Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
			}}
			f.instances = []gcal.Event{{
				ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
				Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)},
			}}
			grant := &agentgrant.Grant{
				Permissions: tc.permissions,
				Sources:     []agentgrant.SourceRef{{Type: gcal.SourceType, Identifier: "person@example.com/team@example.com"}},
			}

			result, err := s.Execute(t.Context(), r, grant)
			requirements.NoError(err)
			requirements.Len(result.Plan, 2)
			if tc.wantDetails {
				requirements.NotNil(result.Plan[1].Event.Description)
				assertions.Equal("Private agenda", *result.Plan[1].Event.Description)
				requirements.NotNil(result.Plan[1].Event.Attendees)
				requirements.Len(*result.Plan[1].Event.Attendees, 1)
				assertions.Equal("guest@example.com", (*result.Plan[1].Event.Attendees)[0].Email)
			} else {
				assertions.Equal(gcal.EventInput{}, result.Plan[1].Event)
			}
			assertions.Empty(f.calls)
		})
	}
}

func TestDelegatedWriteOnlyFutureSplitExecutesRedactedPlan(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	updatedSummary := "Updated planning"
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{Summary: &updatedSummary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end, Summary: "Private series", Description: "Private agenda", Location: "Private room",
		Attendees:  []gcal.Attendee{{Email: "guest@example.com"}},
		Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
	}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)},
	}}
	grant := &agentgrant.Grant{
		Permissions: []agentgrant.Permission{agentgrant.PermissionCalendarWrite, agentgrant.PermissionCalendarInvite},
		Sources:     []agentgrant.SourceRef{{Type: gcal.SourceType, Identifier: "person@example.com/team@example.com"}},
	}

	result, err := s.Execute(t.Context(), r, grant)
	requirements.NoError(err)
	requirements.Equal([]string{"patch:series", "insert"}, f.calls)
	requirements.NotNil(f.input.Description)
	assertions.Equal("Private agenda", *f.input.Description)
	requirements.NotNil(f.input.Attendees)
	requirements.Len(*f.input.Attendees, 1)
	assertions.Equal("guest@example.com", (*f.input.Attendees)[0].Email)
	assertions.Empty((*f.input.Attendees)[0].ResponseStatus)
	requirements.Len(result.Plan, 2)
	assertions.Equal(gcal.EventInput{}, result.Plan[1].Event)
}

func TestFutureSplitValidatesGeneratedWritesBeforeTruncating(t *testing.T) {
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{Summary: r.Event.Summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
		ID: "series", Start: start, End: end,
		Attendees:  []gcal.Attendee{{Email: "guest@example.com"}, {Email: "GUEST@example.com"}},
		Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
	}}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)},
	}}

	_, err := s.Execute(t.Context(), r, nil)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Empty(t, f.calls)
}

func TestFutureSplitRejectsFieldsItCannotPreserve(t *testing.T) {
	for _, raw := range []string{`{"conferenceData":{"conferenceId":"meeting"}}`, `{"colorId":"4"}`, `{"eventLabelId":"label-1"}`, `{"extendedProperties":{"private":{"key":"value"}}}`, `{"guestsCanInviteOthers":false}`} {
		t.Run(raw, func(t *testing.T) {
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			r.Event = gcal.EventInput{Summary: r.Event.Summary}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}, Raw: jsontext.Value(raw)}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, Start: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)}, End: gcal.EventDateTime{DateTime: end.DateTime.Add(24 * time.Hour)}}}
			_, err := s.Execute(t.Context(), r, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "manual series edit")
			assert.Empty(t, f.calls)
		})
	}
}

func TestFutureSplitRejectsCancelledException(t *testing.T) {
	s, f, r := fixture(t)
	start := *r.Event.Start
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{Summary: r.Event.Summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
	f.FullEvents["team@example.com"] = [][]gcal.Event{{{ID: "cancelled", Status: gcal.StatusCancelled, RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(48 * time.Hour)}}}}
	_, err := s.Execute(t.Context(), r, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "detached exceptions")
	assert.Empty(t, f.calls)
}

func TestFutureAllDaySplitPreservesDateUntil(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := gcal.EventDateTime{Date: "2026-10-02"}, gcal.EventDateTime{Date: "2026-10-03"}
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03"
	r.Event = gcal.EventInput{Summary: r.Event.Summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;UNTIL=20261006"}}}
	f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{Date: "2026-10-03"}, Start: gcal.EventDateTime{Date: "2026-10-03"}, End: gcal.EventDateTime{Date: "2026-10-04"}}}
	result, err := s.Execute(t.Context(), r, nil)
	requirements.NoError(err)
	requirements.Len(result.Plan, 2)
	requirements.NotNil(result.Plan[0].Event.Recurrence)
	assertions.Contains(*result.Plan[0].Event.Recurrence, "RRULE:FREQ=DAILY;UNTIL=20261002")
	requirements.NotNil(result.Plan[1].Event.Recurrence)
	assertions.Contains(*result.Plan[1].Event.Recurrence, "RRULE:FREQ=DAILY;UNTIL=20261006")
	assertions.Equal("2026-10-03", result.Plan[1].Event.Start.Date)
}
func TestSingleSeriesRequiresOriginalAndPreservesRescheduledInstance(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action = "delete"
	r.EventID = "series"
	r.Event = gcal.EventInput{}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY"}}}
	_, err := s.Execute(t.Context(), r, nil)
	requirements.Error(err)
	assertions.Empty(f.calls)
	r.OriginalStart = "2026-10-02T09:00:00Z"
	f.instances = []gcal.Event{{ID: "rescheduled", RecurringEventID: "series", OriginalStartTime: start, Start: gcal.EventDateTime{DateTime: start.DateTime.Add(7 * 24 * time.Hour)}}}
	_, err = s.Execute(t.Context(), r, nil)
	requirements.NoError(err)
	assertions.Equal([]string{"delete:rescheduled"}, f.calls)
}

func TestSingleSeriesMatchesOriginalStartLocallyAcrossPages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.OriginalStart = "delete", "series", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{
		"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY"}},
	}
	selected := gcal.Event{
		ID: "rescheduled", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		Start:             gcal.EventDateTime{DateTime: start.DateTime.Add(7 * 24 * time.Hour)},
	}
	f.instancePages = map[string]gcal.EventsPage{
		"":       {Items: []gcal.Event{{ID: "other"}}, NextPageToken: "page-2"},
		"page-2": {Items: []gcal.Event{selected}},
	}

	_, err := s.Execute(t.Context(), r, nil)
	requirements.NoError(err)
	assertions.Equal([]string{"delete:rescheduled"}, f.calls)
	assertions.Equal([]gcal.EventsListParams{{}, {PageToken: "page-2"}}, f.instanceCalls)
}

func TestSingleSeriesLookupStopsAfter100Pages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.OriginalStart = "delete", "series", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{
		"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY"}},
	}
	f.instancePages = map[string]gcal.EventsPage{}
	token := ""
	for page := range 100 {
		next := fmt.Sprintf("page-%d", page+1)
		f.instancePages[token] = gcal.EventsPage{NextPageToken: next}
		token = next
	}
	f.instancePages[token] = gcal.EventsPage{}

	_, err := s.Execute(t.Context(), r, nil)

	requirements.Error(err)
	assertions.Contains(err.Error(), "instance lookup exceeds 100 pages")
	assertions.Len(f.instanceCalls, 100)
	assertions.Empty(f.calls)
}
func TestFutureRejectsUnmigratableRulesBeforeWriting(t *testing.T) {
	s, f, r := fixture(t)
	start := *r.Event.Start
	r.Action = "delete"
	r.EventID = "series"
	r.Event = gcal.EventInput{}
	r.Scope = "future"
	r.OriginalStart = "2026-10-03T09:00:00Z"
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, Recurrence: []string{"RRULE:FREQ=DAILY", "EXDATE:20261004T090000Z"}}}
	_, err := s.Execute(t.Context(), r, nil)
	require.Error(t, err)
	assert.Empty(t, f.calls)
}
func TestFutureSplitRejectsPrivateCopyBeforeWriting(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s, f, r := fixture(t)
	start := *r.Event.Start
	r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
	r.Event = gcal.EventInput{Summary: r.Event.Summary}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{
		"series": {
			ID: "series", Start: start, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
			Raw: jsontext.Value(`{"privateCopy":true}`),
		},
	}
	f.instances = []gcal.Event{{
		ID: "instance", RecurringEventID: "series",
		OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		Start:             gcal.EventDateTime{DateTime: start.DateTime.Add(24 * time.Hour)},
		End:               gcal.EventDateTime{DateTime: start.DateTime.Add(25 * time.Hour)},
	}}

	_, err := s.Execute(t.Context(), r, nil)
	requirements.ErrorIs(err, ErrInvalid)
	assertions.Contains(err.Error(), "privateCopy")
	assertions.Empty(f.calls)
}

func TestConflictIntersectionsExcludeTouchingBounds(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	start := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	result := conflicts(&gcal.FreeBusyResponse{Calendars: map[string]gcal.CalendarBusy{
		"a@example.com": {Busy: []gcal.BusyPeriod{{Start: start, End: start.Add(time.Hour)}}},
		"b@example.com": {Busy: []gcal.BusyPeriod{{Start: start.Add(30 * time.Minute), End: start.Add(2 * time.Hour)}}},
		"c@example.com": {Busy: []gcal.BusyPeriod{{Start: start.Add(2 * time.Hour), End: start.Add(3 * time.Hour)}}},
	}})
	requirements.Len(result, 1)
	assertions.Equal([]string{"a@example.com", "b@example.com"}, result[0].CalendarIDs)
	assertions.Equal(start.Add(30*time.Minute), result[0].Start)
	assertions.Equal(start.Add(time.Hour), result[0].End)
}

func TestFutureTimedReplacementUsesLocalRetainedAllDayBounds(t *testing.T) {
	for _, tc := range []struct {
		name, changedStart, changedEnd string
		wantError                      bool
	}{
		{"inside retained local day", "2026-10-03T01:00:00Z", "2026-10-03T02:00:00Z", true},
		{"at retained local midnight", "2026-10-03T04:00:00Z", "2026-10-03T05:00:00Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			f.Calendars[0].TimeZone = "America/New_York"
			start, err := time.Parse(time.RFC3339, tc.changedStart)
			requirements.NoError(err)
			end, err := time.Parse(time.RFC3339, tc.changedEnd)
			requirements.NoError(err)
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03"
			r.Event = gcal.EventInput{Start: &gcal.EventDateTime{DateTime: start}, End: &gcal.EventDateTime{DateTime: end}}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: gcal.EventDateTime{Date: "2026-10-02"}, End: gcal.EventDateTime{Date: "2026-10-03"}, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{Date: "2026-10-03"}, Start: gcal.EventDateTime{Date: "2026-10-03"}, End: gcal.EventDateTime{Date: "2026-10-04"}}}
			_, err = s.Execute(t.Context(), r, nil)
			if tc.wantError {
				requirements.ErrorIs(err, ErrInvalid)
				assertions.Empty(f.calls)
			} else {
				requirements.NoError(err)
				assertions.Equal([]string{"patch:series", "insert"}, f.calls)
			}
		})
	}
}

func TestFutureSplitChecksChangedRecurrenceTimeZone(t *testing.T) {
	for _, changedZone := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged schedule", true: "zone changes later occurrences"}[changedZone], func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			masterStart := gcal.EventDateTime{DateTime: time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
			masterEnd := gcal.EventDateTime{DateTime: masterStart.DateTime.Add(time.Hour), TimeZone: "UTC"}
			selected := gcal.EventDateTime{DateTime: time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
			selectedEnd := gcal.EventDateTime{DateTime: selected.DateTime.Add(time.Hour), TimeZone: "UTC"}
			start := selected
			if changedZone {
				start.TimeZone = "America/New_York"
			}
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			r.Event = gcal.EventInput{Start: &start}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: masterStart, End: masterEnd, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=40"}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: selectedEnd}}
			f.FullEvents["team@example.com"] = [][]gcal.Event{{{ID: "earlier", RecurringEventID: "series", OriginalStartTime: masterStart, Start: gcal.EventDateTime{DateTime: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)}, End: gcal.EventDateTime{DateTime: time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC)}}}}
			result, err := s.Execute(t.Context(), r, nil)
			if changedZone {
				requirements.ErrorIs(err, ErrInvalid)
				assertions.Empty(f.calls)
			} else {
				requirements.NoError(err)
				requirements.Len(result.Writes, 2)
			}
		})
	}
}

func TestAllDayOverlapUsesFirstExistingInstant(t *testing.T) {
	got, err := overlapInstant(gcal.EventDateTime{Date: "2026-09-06"}, "America/Santiago")
	require.NoError(t, err)
	assert.Equal(t, "2026-09-06T04:00:00Z", got.UTC().Format(time.RFC3339))
}

func TestOverlapInstantRetainsValidationAndAbsoluteTimes(t *testing.T) {
	for _, tt := range []struct{ date, zone string }{
		{"2026-02-30", "UTC"},
		{"2026-09-06", ""},
		{"2026-09-06", "Invalid/Zone"},
	} {
		_, err := overlapInstant(gcal.EventDateTime{Date: tt.date}, tt.zone)
		require.ErrorIs(t, err, ErrInvalid)
	}
	want := time.Date(2026, time.September, 6, 3, 45, 0, 0, time.UTC)
	got, err := overlapInstant(gcal.EventDateTime{DateTime: want}, "")
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestFutureSplitAcrossSkippedMidnight(t *testing.T) {
	for _, tc := range []struct {
		name, start, end string
		overlaps         bool
	}{
		{"overlaps retained day", "2026-09-06T03:30:00Z", "2026-09-06T04:30:00Z", true},
		{"starts at retained end", "2026-09-06T04:00:00Z", "2026-09-06T05:00:00Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			f.Calendars[0].TimeZone = "America/Santiago"
			start, err := time.Parse(time.RFC3339, tc.start)
			require.NoError(t, err)
			end, err := time.Parse(time.RFC3339, tc.end)
			require.NoError(t, err)
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-09-06"
			r.Event = gcal.EventInput{Start: &gcal.EventDateTime{DateTime: start, TimeZone: "UTC"}, End: &gcal.EventDateTime{DateTime: end, TimeZone: "UTC"}, Recurrence: &[]string{"RRULE:FREQ=DAILY;COUNT=3"}}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: gcal.EventDateTime{Date: "2026-09-05"}, End: gcal.EventDateTime{Date: "2026-09-06"}, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{Date: "2026-09-06"}, Start: gcal.EventDateTime{Date: "2026-09-06"}, End: gcal.EventDateTime{Date: "2026-09-07"}}}
			result, err := s.Execute(t.Context(), r, nil)
			if tc.overlaps {
				require.ErrorIs(t, err, ErrInvalid)
				require.ErrorContains(t, err, "overlaps a retained occurrence")
				assert.Empty(t, f.calls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"patch:series", "insert"}, f.calls)
			require.Len(t, result.Plan, 2)
			require.NotNil(t, f.patchInputs[0].Recurrence)
			assert.Contains(t, *f.patchInputs[0].Recurrence, "RRULE:FREQ=DAILY;UNTIL=20260905")
			assert.Equal(t, r.Event.Start, f.input.Start)
			assert.Equal(t, r.Event.End, f.input.End)
		})
	}
}

func calendarBound(t *testing.T, value, timeZone string) gcal.EventDateTime {
	t.Helper()
	if len(value) == len(time.DateOnly) {
		return gcal.EventDateTime{Date: value}
	}
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return gcal.EventDateTime{DateTime: parsed, TimeZone: timeZone}
}

func TestScopeAllAppliesOccurrenceTimesToFirstMeeting(t *testing.T) {
	type bounds struct{ start, end string }
	const newYork = "America/New_York"
	weekly := bounds{"2027-01-04T09:00:00Z", "2027-01-04T10:00:00Z"}
	march := bounds{"2027-03-15T09:00:00Z", "2027-03-15T10:00:00Z"}
	weeklyNewYork := bounds{"2027-01-04T09:00:00-05:00", "2027-01-04T10:00:00-05:00"}
	marchNewYork := bounds{"2027-03-15T09:00:00-04:00", "2027-03-15T10:00:00-04:00"}
	for _, tc := range []struct {
		name               string
		timeZone           string
		series, occurrence bounds
		original           string // set when the occurrence was rescheduled
		occurrenceZone     string // set when it differs from the series time zone
		requestZone        string // set when the request names a time zone
		request, want      bounds // an empty want bound keeps the series bound
	}{
		{
			name: "later meeting", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{"2027-03-15T10:00:00Z", "2027-03-15T11:00:00Z"},
			want:    bounds{"2027-01-04T10:00:00Z", "2027-01-04T11:00:00Z"},
		},
		{
			name: "date of the first meeting", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{"2027-01-04T10:00:00Z", "2027-01-04T11:00:00Z"},
			want:    bounds{"2027-01-04T10:00:00Z", "2027-01-04T11:00:00Z"},
		},
		{
			name: "local time across a clock change", timeZone: newYork, series: weeklyNewYork, occurrence: marchNewYork,
			request: bounds{"2027-03-15T10:00:00-04:00", "2027-03-15T11:30:00-04:00"},
			want:    bounds{"2027-01-04T10:00:00-05:00", "2027-01-04T11:30:00-05:00"},
		},
		{
			name: "date in the series time zone", timeZone: newYork, series: weeklyNewYork, occurrence: marchNewYork,
			request: bounds{"2027-03-16T00:30:00Z", "2027-03-16T01:30:00Z"},
			want:    bounds{"2027-01-04T20:30:00-05:00", "2027-01-04T21:30:00-05:00"},
		},
		{
			name: "past midnight", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{"2027-03-15T23:00:00Z", "2027-03-16T01:00:00Z"},
			want:    bounds{"2027-01-04T23:00:00Z", "2027-01-05T01:00:00Z"},
		},
		{
			name: "start only", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{start: "2027-03-15T09:30:00Z"},
			want:    bounds{start: "2027-01-04T09:30:00Z"},
		},
		{
			name: "end only", timeZone: newYork, series: weeklyNewYork, occurrence: marchNewYork,
			request: bounds{end: "2027-03-15T10:30:00-04:00"},
			want:    bounds{end: "2027-01-04T10:30:00-05:00"},
		},
		{
			name: "end only on the date of the first meeting", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{end: "2027-01-04T10:30:00Z"},
			want:    bounds{end: "2027-01-04T10:30:00Z"},
		},
		{
			name:       "end only for an overnight daily meeting",
			timeZone:   "UTC",
			series:     bounds{"2027-01-04T22:00:00Z", "2027-01-05T01:00:00Z"},
			occurrence: bounds{"2027-01-05T22:00:00Z", "2027-01-06T01:00:00Z"},
			request:    bounds{end: "2027-01-05T23:30:00Z"},
			want:       bounds{end: "2027-01-04T23:30:00Z"},
		},
		{
			name:       "end only on the start date of an overnight first meeting",
			timeZone:   "UTC",
			series:     bounds{"2027-01-04T22:00:00Z", "2027-01-05T01:00:00Z"},
			occurrence: bounds{"2027-01-05T22:00:00Z", "2027-01-06T01:00:00Z"},
			request:    bounds{end: "2027-01-04T23:00:00Z"},
			want:       bounds{end: "2027-01-04T23:00:00Z"},
		},
		{
			name:       "all-day end only where the first meeting ends and the next begins",
			series:     bounds{"2027-01-04", "2027-01-05"},
			occurrence: bounds{"2027-01-05", "2027-01-06"},
			request:    bounds{end: "2027-01-05"},
			want:       bounds{end: "2027-01-05"},
		},
		{
			name:       "all-day end only between the start and end of the first meeting",
			series:     bounds{"2027-01-04", "2027-01-08"},
			occurrence: bounds{"2027-01-11", "2027-01-15"},
			request:    bounds{end: "2027-01-06"},
			want:       bounds{end: "2027-01-06"},
		},
		{
			name:       "all-day",
			series:     bounds{"2027-01-04", "2027-01-05"},
			occurrence: bounds{"2027-03-15", "2027-03-16"},
			request:    bounds{"2027-03-15", "2027-03-17"},
			want:       bounds{"2027-01-04", "2027-01-06"},
		},
		{
			name: "timed to all-day", timeZone: "UTC", series: weekly, occurrence: march,
			request: bounds{"2027-03-15", "2027-03-16"},
			want:    bounds{"2027-01-04", "2027-01-05"},
		},
		{
			name:       "all-day to timed",
			timeZone:   newYork,
			series:     bounds{"2027-01-04", "2027-01-05"},
			occurrence: bounds{"2027-03-15", "2027-03-16"},
			request:    bounds{"2027-03-15T10:00:00-04:00", "2027-03-15T11:00:00-04:00"},
			want:       bounds{"2027-01-04T10:00:00-05:00", "2027-01-04T11:00:00-05:00"},
		},
		{
			name: "rescheduled meeting", timeZone: "UTC", series: weekly,
			occurrence: bounds{"2027-03-16T14:00:00Z", "2027-03-16T15:00:00Z"}, original: march.start,
			request: bounds{"2027-03-16T10:00:00Z", "2027-03-16T11:00:00Z"},
			want:    bounds{"2027-01-04T10:00:00Z", "2027-01-04T11:00:00Z"},
		},
		{
			name: "first meeting to another day", timeZone: "UTC", series: weekly, occurrence: weekly,
			request: bounds{"2027-01-05T10:00:00Z", "2027-01-05T11:00:00Z"},
			want:    bounds{"2027-01-05T10:00:00Z", "2027-01-05T11:00:00Z"},
		},
		{
			name:       "second pass through the repeated hour",
			timeZone:   newYork,
			series:     bounds{"2027-11-07T01:30:00-05:00", "2027-11-07T02:30:00-05:00"},
			occurrence: bounds{"2027-11-14T01:30:00-05:00", "2027-11-14T02:30:00-05:00"},
			request:    bounds{"2027-11-14T01:30:00-05:00", "2027-11-14T02:30:00-05:00"},
			want:       bounds{"2027-11-07T01:30:00-05:00", "2027-11-07T02:30:00-05:00"},
		},
		{
			name:       "first pass through the repeated hour",
			timeZone:   newYork,
			series:     bounds{"2027-11-07T01:30:00-04:00", "2027-11-07T01:30:00-05:00"},
			occurrence: bounds{"2027-11-14T01:30:00-05:00", "2027-11-14T02:30:00-05:00"},
			request:    bounds{"2027-11-14T01:45:00-05:00", "2027-11-14T02:45:00-05:00"},
			want:       bounds{"2027-11-07T01:45:00-04:00", "2027-11-07T01:45:00-05:00"},
		},
		{
			name: "rescheduled meeting with the request in another time zone", timeZone: newYork, series: weeklyNewYork,
			occurrence: bounds{"2027-03-16T20:00:00-04:00", "2027-03-16T21:00:00-04:00"}, original: marchNewYork.start,
			requestZone: "UTC",
			request:     bounds{"2027-03-17T00:30:00Z", "2027-03-17T01:30:00Z"},
			want:        bounds{"2027-01-05T00:30:00Z", "2027-01-05T01:30:00Z"},
		},
		{
			name: "rescheduled meeting in another time zone", timeZone: newYork, series: weeklyNewYork,
			occurrence: bounds{"2027-03-17T00:00:00Z", "2027-03-17T01:00:00Z"}, original: marchNewYork.start,
			occurrenceZone: "UTC",
			request:        bounds{"2027-03-16T21:00:00-04:00", "2027-03-16T22:00:00-04:00"},
			want:           bounds{"2027-01-04T21:00:00-05:00", "2027-01-04T22:00:00-05:00"},
		},
		{
			name:        "end only on the date of the first meeting in another time zone",
			timeZone:    newYork,
			series:      bounds{"2027-01-04T20:00:00-05:00", "2027-01-04T21:00:00-05:00"},
			occurrence:  bounds{"2027-03-15T20:00:00-04:00", "2027-03-15T21:00:00-04:00"},
			requestZone: "UTC",
			request:     bounds{end: "2027-01-05T02:30:00Z"},
			want:        bounds{end: "2027-01-05T02:30:00Z"},
		},
		{
			name:        "all-day to timed in another time zone than the calendar",
			series:      bounds{"2027-01-04", "2027-01-05"},
			occurrence:  bounds{"2027-03-15", "2027-03-16"},
			requestZone: "Europe/London",
			request:     bounds{"2027-03-15T02:00:00Z", "2027-03-15T03:00:00Z"},
			want:        bounds{"2027-01-04T02:00:00Z", "2027-01-04T03:00:00Z"},
		},
		{
			name:        "winter meeting to another time zone for a series that began in summer",
			timeZone:    newYork,
			series:      bounds{"2026-07-06T23:30:00-04:00", "2026-07-07T00:30:00-04:00"},
			occurrence:  bounds{"2027-01-04T23:30:00-05:00", "2027-01-05T00:30:00-05:00"},
			requestZone: "UTC",
			request:     bounds{"2027-01-05T04:30:00Z", "2027-01-05T05:30:00Z"},
			want:        bounds{"2026-07-06T04:30:00Z", "2026-07-06T05:30:00Z"},
		},
		{
			name:        "summer meeting to another time zone for a series that began in winter",
			timeZone:    newYork,
			series:      bounds{"2027-01-04T00:30:00-05:00", "2027-01-04T01:30:00-05:00"},
			occurrence:  bounds{"2027-07-05T00:30:00-04:00", "2027-07-05T01:30:00-04:00"},
			requestZone: "UTC",
			request:     bounds{"2027-07-05T04:30:00Z", "2027-07-05T05:30:00Z"},
			want:        bounds{"2027-01-05T04:30:00Z", "2027-01-05T05:30:00Z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			f.Calendars[0].TimeZone = newYork
			original := tc.original
			if original == "" {
				original = tc.occurrence.start
			}
			occurrenceZone := cmp.Or(tc.occurrenceZone, tc.timeZone)
			instance := gcal.Event{
				ID: "instance", RecurringEventID: "series", OriginalStartTime: calendarBound(t, original, tc.timeZone),
				Start: calendarBound(t, tc.occurrence.start, occurrenceZone), End: calendarBound(t, tc.occurrence.end, occurrenceZone),
			}
			f.instances = []gcal.Event{instance}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"instance": instance, "series": {
				ID: "series", Recurrence: []string{"RRULE:FREQ=WEEKLY"},
				Start: calendarBound(t, tc.series.start, tc.timeZone), End: calendarBound(t, tc.series.end, tc.timeZone),
			}}
			r.Action, r.Scope, r.Event = actionUpdate, "all", gcal.EventInput{Summary: new("Renamed")}
			if tc.request.start != "" {
				r.Event.Start = new(calendarBound(t, tc.request.start, tc.requestZone))
			}
			if tc.request.end != "" {
				r.Event.End = new(calendarBound(t, tc.request.end, tc.requestZone))
			}
			for _, target := range []struct{ eventID, originalStart string }{{eventID: "instance"}, {"series", original}} {
				r.EventID, r.OriginalStart = target.eventID, target.originalStart
				_, err := s.Execute(t.Context(), r, nil)
				require.NoError(t, err)
				assert.Equal(t, "patch:series", f.calls[len(f.calls)-1])
				assert.Equal(t, new("Renamed"), f.input.Summary)
				for _, bound := range []struct {
					got          *gcal.EventDateTime
					want, series string
				}{{f.input.Start, tc.want.start, tc.series.start}, {f.input.End, tc.want.end, tc.series.end}} {
					want, wantZone := bound.want, cmp.Or(tc.requestZone, tc.timeZone)
					if want == "" {
						// Only timed bounds are repeated to give them a time zone.
						if len(bound.series) == len(time.DateOnly) {
							assert.Nil(t, bound.got)
							continue
						}
						want, wantZone = bound.series, tc.timeZone
					}
					require.NotNil(t, bound.got)
					if bound.got.IsAllDay() {
						assert.Equal(t, want, bound.got.Date)
						assert.True(t, bound.got.DateTime.IsZero())
					} else {
						assert.Equal(t, want, bound.got.DateTime.Format(time.RFC3339))
						assert.Equal(t, wantZone, bound.got.TimeZone)
					}
				}
			}
		})
	}
}

func TestScopeAllRefusesUnclearSeriesStart(t *testing.T) {
	for _, tc := range []struct {
		name, series, occurrence, start, want string
	}{
		{"other date", "2027-01-04T09:00:00-05:00", "2027-03-15T09:00:00-04:00", "2027-03-16T10:00:00-04:00", "use the series event ID"},
		{"other date in the series time zone", "2027-01-04T09:00:00-05:00", "2027-03-15T09:00:00-04:00", "2027-03-15T01:00:00Z", "use the series event ID"},
		{"skipped local time", "2027-03-14T09:00:00-04:00", "2027-03-21T09:00:00-04:00", "2027-03-21T02:30:00-04:00", "clock change"},
		// 04:30 UTC falls on March 13 and 15 in New York, but not on March 14.
		{"time missing from the first date", "2027-03-14T09:00:00-04:00", "2027-12-05T09:00:00-05:00", "2027-12-06T04:30:00Z", "clock change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			at := func(value string, length time.Duration) gcal.EventDateTime {
				timeZone := "America/New_York"
				if strings.HasSuffix(value, "Z") {
					timeZone = "UTC"
				}
				bound := calendarBound(t, value, timeZone)
				bound.DateTime = bound.DateTime.Add(length)
				return bound
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{
				"series": {ID: "series", Recurrence: []string{"RRULE:FREQ=WEEKLY"}, Start: at(tc.series, 0), End: at(tc.series, time.Hour)},
				"instance": {
					ID: "instance", RecurringEventID: "series", OriginalStartTime: at(tc.occurrence, 0),
					Start: at(tc.occurrence, 0), End: at(tc.occurrence, time.Hour),
				},
			}
			r.Action, r.EventID, r.Scope = actionUpdate, "instance", "all"
			r.Event = gcal.EventInput{Start: new(at(tc.start, 0)), End: new(at(tc.start, time.Hour))}

			_, err := s.Execute(t.Context(), r, nil)
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "2027", "a write-only agent must not learn event dates")
			assert.Empty(t, f.calls)
		})
	}
}

func TestScopeAllRefusesUnclearSeriesEnd(t *testing.T) {
	for _, tc := range []struct {
		name, seriesStart, seriesEnd, occurrenceStart, occurrenceEnd, end string
	}{
		{"at the start of the first meeting", "2027-01-04T22:00:00Z", "2027-01-05T01:00:00Z", "2027-01-05T22:00:00Z", "2027-01-06T01:00:00Z", "2027-01-04T22:00:00Z"},
		{"before the start of the first meeting", "2027-01-04T22:00:00Z", "2027-01-05T01:00:00Z", "2027-01-05T22:00:00Z", "2027-01-06T01:00:00Z", "2027-01-04T21:00:00Z"},
		{"all-day at the start of the first meeting", "2027-01-04", "2027-01-05", "2027-01-05", "2027-01-06", "2027-01-04"},
		{"between the first and the selected meeting", "2027-01-04T09:00:00Z", "2027-01-04T10:00:00Z", "2027-03-15T09:00:00Z", "2027-03-15T10:00:00Z", "2027-03-14T10:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			bound := func(value string) gcal.EventDateTime { return calendarBound(t, value, "UTC") }
			f.EventsByID["team@example.com"] = map[string]gcal.Event{
				"series": {ID: "series", Recurrence: []string{"RRULE:FREQ=DAILY"}, Start: bound(tc.seriesStart), End: bound(tc.seriesEnd)},
				"instance": {
					ID: "instance", RecurringEventID: "series", OriginalStartTime: bound(tc.occurrenceStart),
					Start: bound(tc.occurrenceStart), End: bound(tc.occurrenceEnd),
				},
			}
			r.Action, r.EventID, r.Scope = actionUpdate, "instance", "all"
			r.Event = gcal.EventInput{End: new(bound(tc.end))}

			_, err := s.Execute(t.Context(), r, nil)
			require.ErrorIs(t, err, ErrInvalid)
			assert.NotContains(t, err.Error(), "2027", "a write-only agent must not learn event dates")
			assert.Empty(t, f.calls)
		})
	}
}

func TestScopeAllKeepsRequestedDateWithoutLaterOccurrence(t *testing.T) {
	for _, tc := range []struct {
		name, eventID string
		recurrence    *[]string
	}{
		{name: "series ID", eventID: "series"},
		{name: "recurrence removed", eventID: "instance", recurrence: &[]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			bound := func(value string) gcal.EventDateTime { return calendarBound(t, value, "UTC") }
			f.EventsByID["team@example.com"] = map[string]gcal.Event{
				"series": {ID: "series", Recurrence: []string{"RRULE:FREQ=WEEKLY"}, Start: bound("2027-01-04T09:00:00Z"), End: bound("2027-01-04T10:00:00Z")},
				"instance": {
					ID: "instance", RecurringEventID: "series", OriginalStartTime: bound("2027-03-15T09:00:00Z"),
					Start: bound("2027-03-15T09:00:00Z"), End: bound("2027-03-15T10:00:00Z"),
				},
			}
			r.Action, r.EventID, r.Scope = actionUpdate, tc.eventID, "all"
			r.Event = gcal.EventInput{Start: new(bound("2027-03-15T10:00:00Z")), End: new(bound("2027-03-15T11:00:00Z")), Recurrence: tc.recurrence}

			_, err := s.Execute(t.Context(), r, nil)
			require.NoError(t, err)
			assert.Equal(t, "2027-03-15T10:00:00Z", f.input.Start.DateTime.Format(time.RFC3339))
			assert.Equal(t, "2027-03-15T11:00:00Z", f.input.End.DateTime.Format(time.RFC3339))
		})
	}
}

func TestScopeAllRetimesSeriesThroughCancelledOccurrence(t *testing.T) {
	bound := func(value string) *gcal.EventDateTime { return new(calendarBound(t, value, "UTC")) }
	for _, tc := range []struct {
		name, wantStart, wantEnd string
		request                  gcal.EventInput
	}{
		{
			name: "date of the cancelled meeting", request: gcal.EventInput{Start: bound("2027-03-15T10:00:00Z"), End: bound("2027-03-15T11:30:00Z")},
			wantStart: "2027-01-04T10:00:00Z", wantEnd: "2027-01-04T11:30:00Z",
		},
		{
			name: "date of the first meeting", request: gcal.EventInput{Start: bound("2027-01-04T10:00:00Z"), End: bound("2027-01-04T11:30:00Z")},
			wantStart: "2027-01-04T10:00:00Z", wantEnd: "2027-01-04T11:30:00Z",
		},
		{
			name: "end only", request: gcal.EventInput{End: bound("2027-03-15T10:30:00Z")},
			wantStart: "2027-01-04T09:00:00Z", wantEnd: "2027-01-04T10:30:00Z",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, r := fixture(t)
			f.EventsByID["team@example.com"] = map[string]gcal.Event{
				"series": {ID: "series", Recurrence: []string{"RRULE:FREQ=WEEKLY"}, Start: *bound("2027-01-04T09:00:00Z"), End: *bound("2027-01-04T10:00:00Z")},
				// Google guarantees only these fields for a cancelled occurrence.
				"instance": {ID: "instance", RecurringEventID: "series", Status: gcal.StatusCancelled, OriginalStartTime: *bound("2027-03-15T09:00:00Z")},
			}
			r.Action, r.EventID, r.Scope, r.Event = actionUpdate, "instance", "all", tc.request

			_, err := s.Execute(t.Context(), r, nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"patch:series"}, f.calls)
			assert.Equal(t, tc.wantStart, f.input.Start.DateTime.Format(time.RFC3339))
			assert.Equal(t, tc.wantEnd, f.input.End.DateTime.Format(time.RFC3339))
		})
	}
}
