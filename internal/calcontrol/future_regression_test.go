package calcontrol

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teambition/rrule-go"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/gcal"
)

func TestFutureRecurrenceMustMatchReplacementStart(t *testing.T) {
	for _, tc := range []struct {
		name, oldRule, replacement             string
		oldAllDay, newAllDay, first, wantError bool
	}{
		{name: "all-day to timed inherited UNTIL", oldRule: "RRULE:FREQ=DAILY;UNTIL=20261020", oldAllDay: true, wantError: true},
		{name: "timed to all-day inherited UNTIL", oldRule: "RRULE:FREQ=DAILY;UNTIL=20261020T090000Z", newAllDay: true, wantError: true},
		{name: "first occurrence inherited UNTIL", oldRule: "RRULE:FREQ=DAILY;UNTIL=20261020", oldAllDay: true, first: true, wantError: true},
		{name: "explicit mismatched UNTIL", oldRule: "RRULE:FREQ=DAILY;COUNT=14", replacement: "RRULE:FREQ=DAILY;UNTIL=20261020", wantError: true},
		{name: "explicit compatible timed UNTIL", oldRule: "RRULE:FREQ=DAILY;UNTIL=20261020", replacement: "RRULE:FREQ=DAILY;UNTIL=20261020T090000Z", oldAllDay: true},
		{name: "explicit compatible all-day UNTIL", oldRule: "RRULE:FREQ=DAILY;UNTIL=20261020T090000Z", replacement: "RRULE:FREQ=DAILY;UNTIL=20261020", newAllDay: true},
		{name: "weekly Monday moved Tuesday", oldRule: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=4", wantError: true},
		{name: "explicit Monday still mismatches Tuesday", oldRule: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=4", replacement: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=3", wantError: true},
		{name: "rule with no matching second", oldRule: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=4", replacement: "RRULE:FREQ=SECONDLY;INTERVAL=60;BYSECOND=1", wantError: true},
		{name: "interval that overflows", oldRule: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=4", replacement: "RRULE:FREQ=MONTHLY;INTERVAL=9223372036854775807", wantError: true},
		{name: "explicit Tuesday matches", oldRule: "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=4", replacement: "RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start := gcal.EventDateTime{DateTime: time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
			end := gcal.EventDateTime{DateTime: start.DateTime.Add(time.Hour), TimeZone: "UTC"}
			selected := gcal.EventDateTime{DateTime: start.DateTime.AddDate(0, 0, 7), TimeZone: "UTC"}
			selectedEnd := gcal.EventDateTime{DateTime: selected.DateTime.Add(time.Hour), TimeZone: "UTC"}
			if tc.first {
				selected, selectedEnd = start, end
			}
			if tc.oldAllDay {
				start = gcal.EventDateTime{Date: "2026-10-05"}
				end = gcal.EventDateTime{Date: "2026-10-06"}
				selected = gcal.EventDateTime{Date: "2026-10-12"}
				selectedEnd = gcal.EventDateTime{Date: "2026-10-13"}
				if tc.first {
					selected, selectedEnd = start, end
				}
			}
			newStart := gcal.EventDateTime{DateTime: time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC), TimeZone: "UTC"}
			newEnd := gcal.EventDateTime{DateTime: newStart.DateTime.Add(time.Hour), TimeZone: "UTC"}
			if tc.newAllDay {
				newStart = gcal.EventDateTime{Date: "2026-10-13"}
				newEnd = gcal.EventDateTime{Date: "2026-10-14"}
			}
			r.Action, r.EventID, r.Scope = "update", "series", "future"
			r.OriginalStart = selected.DateTime.Format(time.RFC3339)
			if tc.oldAllDay {
				r.OriginalStart = selected.Date
			}
			r.Event = gcal.EventInput{Start: &newStart, End: &newEnd}
			if tc.replacement != "" {
				r.Event.Recurrence = &[]string{tc.replacement}
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, End: end, Recurrence: []string{tc.oldRule}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: selectedEnd}}
			_, err := s.Execute(t.Context(), r, nil)
			if tc.wantError {
				requirements.ErrorIs(err, ErrInvalid)
				if tc.name == "explicit mismatched UNTIL" {
					assertions.Contains(err.Error(), "UNTIL must match")
				}
				assertions.Empty(f.calls)
			} else {
				requirements.NoError(err)
				assertions.Equal([]string{"patch:series", "insert"}, f.calls)
			}
		})
	}
}

func TestFirstFuturePatchValidatesMergedBounds(t *testing.T) {
	for _, tc := range []struct {
		name               string
		startOnly, invalid bool
	}{
		{"valid start-only", true, false}, {"start after preserved end", true, true}, {"valid end-only", false, false}, {"end before preserved start", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", start.DateTime.Format(time.RFC3339)
			changed := start
			if tc.startOnly {
				changed.DateTime = start.DateTime.Add(30 * time.Minute)
				if tc.invalid {
					changed.DateTime = end.DateTime.Add(time.Hour)
				}
				r.Event = gcal.EventInput{Start: &changed}
			} else {
				changed.DateTime = end.DateTime.Add(time.Hour)
				if tc.invalid {
					changed.DateTime = start.DateTime.Add(-time.Hour)
				}
				r.Event = gcal.EventInput{End: &changed}
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: start, Start: start, End: end}}
			_, err := s.Execute(t.Context(), r, nil)
			if tc.invalid {
				requirements.ErrorIs(err, ErrInvalid)
				assertions.Empty(f.calls)
				return
			}
			requirements.NoError(err)
			if tc.startOnly {
				assertions.Nil(f.input.End)
			} else {
				assertions.Nil(f.input.Start)
			}
			assertions.Equal([]string{"patch:series"}, f.calls)
		})
	}
}

func TestFutureInstanceRejectsDifferentOriginalStart(t *testing.T) {
	s, f, r := fixture(t)
	start, end := *r.Event.Start, *r.Event.End
	r.Action, r.EventID, r.Scope, r.OriginalStart = "delete", "selected", "future", "2026-10-04T09:00:00Z"
	r.Event = gcal.EventInput{}
	selected := gcal.EventDateTime{DateTime: start.DateTime.AddDate(0, 0, 1)}
	f.EventsByID["team@example.com"] = map[string]gcal.Event{"selected": {ID: "selected", RecurringEventID: "series", OriginalStartTime: selected}, "series": {ID: "series", Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}}
	f.instances = []gcal.Event{{ID: "different", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: start.DateTime.AddDate(0, 0, 2)}}}
	_, err := s.Execute(t.Context(), r, nil)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "does not match")
	assert.Empty(t, f.calls)
}

func TestFutureCountRulesAndFirstDelete(t *testing.T) {
	for _, tc := range []struct {
		name, rule, start, selected string
		allDay, deleteFirst         bool
		remaining                   int
	}{
		{"weekdays", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR;COUNT=10", "2026-10-05", "2026-10-07", false, false, 8},
		{"monthly first Monday", "FREQ=MONTHLY;BYDAY=1MO;COUNT=4", "2026-10-05", "2026-11-02", false, false, 3},
		{"all-day count", "FREQ=DAILY;COUNT=4", "2026-10-02", "2026-10-03", true, false, 3},
		{"first future delete", "FREQ=DAILY;COUNT=4", "2026-10-02", "2026-10-02", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			startDate, err := time.Parse("2006-01-02", tc.start)
			requirements.NoError(err)
			selectedDate, err := time.Parse("2006-01-02", tc.selected)
			requirements.NoError(err)
			start := gcal.EventDateTime{DateTime: startDate.Add(9 * time.Hour), TimeZone: "UTC"}
			end := gcal.EventDateTime{DateTime: start.DateTime.Add(time.Hour), TimeZone: "UTC"}
			selected := gcal.EventDateTime{DateTime: selectedDate.Add(9 * time.Hour), TimeZone: "UTC"}
			selectedEnd := gcal.EventDateTime{DateTime: selected.DateTime.Add(time.Hour), TimeZone: "UTC"}
			if tc.allDay {
				start = gcal.EventDateTime{Date: tc.start}
				end = gcal.EventDateTime{Date: startDate.AddDate(0, 0, 1).Format("2006-01-02")}
				selected = gcal.EventDateTime{Date: tc.selected}
				selectedEnd = gcal.EventDateTime{Date: selectedDate.AddDate(0, 0, 1).Format("2006-01-02")}
			}
			r.Action, r.EventID, r.Scope = "update", "series", "future"
			r.OriginalStart = selected.DateTime.Format(time.RFC3339)
			if tc.allDay {
				r.OriginalStart = selected.Date
			}
			r.Event = gcal.EventInput{Summary: r.Event.Summary}
			if tc.deleteFirst {
				r.Action = "delete"
				r.Event = gcal.EventInput{}
			}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {ID: "series", ETag: `"v1"`, Start: start, End: end, Recurrence: []string{"RRULE:" + tc.rule}}}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: selectedEnd}}
			result, err := s.Execute(t.Context(), r, nil)
			requirements.NoError(err)
			if tc.deleteFirst {
				assertions.Equal([]string{"delete:series"}, f.calls)
				assertions.Equal(`"v1"`, f.options.IfMatch)
				return
			}
			requirements.Len(result.Plan, 2)
			requirements.NotNil(result.Plan[1].Event.Recurrence)
			option, err := rrule.StrToROption((*result.Plan[1].Event.Recurrence)[0][6:])
			requirements.NoError(err)
			instant, _ := selected.Instant()
			option.Dtstart = instant
			rule, err := rrule.NewRRule(*option)
			requirements.NoError(err)
			assertions.Len(rule.All(), tc.remaining)
			assertions.Equal(`"v1"`, f.patchOptions[0].IfMatch)
		})
	}
}

type restoreFailureFake struct {
	*controlFake

	restoreError    error
	missingResponse bool
}

func (f *restoreFailureFake) InsertEvent(context.Context, string, gcal.EventInput, gcal.MutationOptions) (*gcal.Event, error) {
	f.calls = append(f.calls, "insert")
	return nil, errors.New("quota exhausted")
}
func (f *restoreFailureFake) PatchEvent(ctx context.Context, cal, id string, in gcal.EventInput, opt gcal.MutationOptions) (*gcal.Event, error) {
	event, err := f.controlFake.PatchEvent(ctx, cal, id, in, opt)
	if len(f.patchOptions) == 1 {
		return event, err
	}
	if f.restoreError != nil {
		return nil, f.restoreError
	}
	if f.missingResponse {
		return nil, nil //nolint:nilnil // Exercise a provider success that omits the required event response.
	}
	restored := *event
	restored.ID = id
	restored.Recurrence = *in.Recurrence
	return &restored, nil
}

func TestFutureFailedReplacementRestoresWithReturnedETag(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		restoreError                            error
		missingETag, missingResponse, writeOnly bool
		code                                    string
		receipts                                int
	}{
		{name: "restored", code: "calendar_partial", receipts: 2},
		{name: "write-only restored", writeOnly: true, code: "calendar_partial", receipts: 2},
		{name: "changed meanwhile", restoreError: errors.New("precondition failed"), code: "calendar_partial", receipts: 1},
		{name: "unknown restoration", restoreError: gcal.ErrOutcomeUnknown, code: "calendar_outcome_unknown", receipts: 1},
		{name: "empty restoration response", missingResponse: true, code: "calendar_outcome_unknown", receipts: 1},
		{name: "missing truncation ETag", missingETag: true, code: "calendar_partial", receipts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			start, end := *r.Event.Start, *r.Event.End
			r.Action, r.EventID, r.Scope, r.OriginalStart = "update", "series", "future", "2026-10-03T09:00:00Z"
			r.Event = gcal.EventInput{Summary: r.Event.Summary}
			original := gcal.Event{ID: "series", ETag: `"v1"`, Start: start, End: end, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"}}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": original}
			selected := gcal.EventDateTime{DateTime: start.DateTime.AddDate(0, 0, 1)}
			f.instances = []gcal.Event{{ID: "instance", RecurringEventID: "series", OriginalStartTime: selected, Start: selected, End: gcal.EventDateTime{DateTime: selected.DateTime.Add(time.Hour)}}}
			f.result = original
			f.result.ETag = `"v2"`
			if tc.missingETag {
				f.result.ETag = ""
			}
			s.Client = &restoreFailureFake{controlFake: f, restoreError: tc.restoreError, missingResponse: tc.missingResponse}
			var archived []gcal.Event
			s.Persist = func(_ context.Context, _ gcal.Calendar, event gcal.Event) (int64, error) {
				archived = append(archived, event)
				return 42, nil
			}
			var grant *agentgrant.Grant
			if tc.writeOnly {
				grant = &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionCalendarWrite}, Sources: []agentgrant.SourceRef{{Type: gcal.SourceType, Identifier: "person@example.com/team@example.com"}}}
			}
			result, err := s.Execute(t.Context(), r, grant)
			requirements.NoError(err)
			assertions.Equal(tc.code, result.OutcomeCode)
			assertions.Equal(tc.code == "calendar_outcome_unknown", result.OutcomeUnknown)
			requirements.Len(result.Writes, tc.receipts)
			assertions.Len(archived, tc.receipts)
			assertions.Equal(`"v1"`, f.patchOptions[0].IfMatch)
			if tc.missingETag {
				assertions.Equal([]string{"patch:series", "insert"}, f.calls)
				assertions.Contains(result.Error, "omitted its ETag")
				return
			}
			assertions.Equal([]string{"patch:series", "insert", "patch:series"}, f.calls)
			requirements.Len(f.patchOptions, 2)
			assertions.Equal(`"v2"`, f.patchOptions[1].IfMatch)
			assertions.Equal(gcal.EventInput{Recurrence: &original.Recurrence}, f.patchInputs[1])
			if tc.receipts == 2 {
				assertions.Equal("restore", result.Writes[1].Action)
				assertions.True(result.Writes[1].Archived)
				assertions.Equal(original.Recurrence, archived[1].Recurrence)
				assertions.Contains(result.Error, "original recurrence restored")
			}
			if tc.writeOnly {
				assertions.Empty(result.Writes[0].Event.ETag)
				assertions.Empty(result.Writes[1].Event.Recurrence)
			}
		})
	}
}

func TestFutureSplitCountsUnmatchedSeriesStart(t *testing.T) {
	// Series starts on Monday 2027-03-01 and repeats every Tuesday.
	monday := time.Date(2027, time.March, 1, 9, 0, 0, 0, time.UTC)
	tuesday1 := time.Date(2027, time.March, 2, 9, 0, 0, 0, time.UTC)
	tuesday2 := time.Date(2027, time.March, 9, 9, 0, 0, 0, time.UTC)
	tuesday4 := time.Date(2027, time.March, 23, 9, 0, 0, 0, time.UTC)

	t.Run("delete from first Tuesday keeps Monday kickoff", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday1, TimeZone: "UTC"}
		r.Action, r.EventID, r.Scope = "delete", "series", "future"
		r.OriginalStart = tuesday1.Format(time.RFC3339)
		r.Event = gcal.EventInput{}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end, Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-1", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday1.Add(time.Hour), TimeZone: "UTC"},
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 1)
		assertions.Equal("update", result.Plan[0].Action)
		assertions.Equal([]string{"patch:series"}, f.calls)
		requirements.NotNil(result.Plan[0].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;UNTIL=20270302T085959Z;BYDAY=TU"}, *result.Plan[0].Event.Recurrence)
	})

	t.Run("all-day delete from first Tuesday keeps Monday kickoff", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		r.Action, r.EventID, r.Scope = "delete", "series", "future"
		r.OriginalStart = "2027-03-02"
		r.Event = gcal.EventInput{}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`,
			Start: gcal.EventDateTime{Date: "2027-03-01"}, End: gcal.EventDateTime{Date: "2027-03-02"},
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-1", RecurringEventID: "series",
			OriginalStartTime: gcal.EventDateTime{Date: "2027-03-02"},
			Start:             gcal.EventDateTime{Date: "2027-03-02"},
			End:               gcal.EventDateTime{Date: "2027-03-03"},
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 1)
		assertions.Equal("update", result.Plan[0].Action)
		assertions.Equal([]string{"patch:series"}, f.calls)
		requirements.NotNil(result.Plan[0].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;UNTIL=20270301;BYDAY=TU"}, *result.Plan[0].Event.Recurrence)
	})

	t.Run("update from first Tuesday splits and preserves Monday kickoff", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday1, TimeZone: "UTC"}
		summary := "Renamed Tuesday sync"
		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = tuesday1.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Summary: "Kickoff", Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=4"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-1", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday1.Add(time.Hour), TimeZone: "UTC"},
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		assertions.Equal([]string{"patch:series", "insert"}, f.calls)
		requirements.NotNil(result.Plan[0].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;UNTIL=20270302T085959Z;BYDAY=TU"}, *result.Plan[0].Event.Recurrence)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;COUNT=3;BYDAY=TU"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("COUNT=4 split one week later leaves 2 remaining meetings", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday2, TimeZone: "UTC"}
		summary := "Later Tuesdays"
		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = tuesday2.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Summary: "Kickoff", Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=4"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-2", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday2.Add(time.Hour), TimeZone: "UTC"},
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		assertions.Equal([]string{"patch:series", "insert"}, f.calls)
		requirements.NotNil(result.Plan[0].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;UNTIL=20270309T085959Z;BYDAY=TU"}, *result.Plan[0].Event.Recurrence)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;COUNT=2;BYDAY=TU"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("COUNT=4 rejects fifth occurrence after unmatched DTSTART", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday4, TimeZone: "UTC"}
		r.Action, r.EventID, r.Scope = "delete", "series", "future"
		r.OriginalStart = tuesday4.Format(time.RFC3339)
		r.Event = gcal.EventInput{}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=4"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-4", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday4.Add(time.Hour), TimeZone: "UTC"},
		}}

		_, err := s.Execute(t.Context(), r, nil)
		requirements.ErrorIs(err, ErrInvalid)
		assertions.Empty(f.calls)
	})

	t.Run("delete from Monday kickoff itself deletes whole series", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		r.Action, r.EventID, r.Scope = "delete", "series", "future"
		r.OriginalStart = monday.Format(time.RFC3339)
		r.Event = gcal.EventInput{}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU"},
		}}
		f.instances = []gcal.Event{{
			ID: "mon-1", RecurringEventID: "series", OriginalStartTime: start,
			Start: start, End: end,
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 1)
		assertions.Equal("delete", result.Plan[0].Action)
		assertions.Equal([]string{"delete:series"}, f.calls)
	})

	t.Run("update from first Tuesday rejects overlap with retained Monday kickoff", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday1, TimeZone: "UTC"}
		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = tuesday1.Format(time.RFC3339)
		r.Event = gcal.EventInput{
			Start:      &start,
			End:        &end,
			Recurrence: &[]string{"RRULE:FREQ=WEEKLY;BYDAY=MO"},
		}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-1", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday1.Add(time.Hour), TimeZone: "UTC"},
		}}

		_, err := s.Execute(t.Context(), r, nil)
		requirements.ErrorIs(err, ErrInvalid)
		assertions.Contains(err.Error(), "overlaps a retained occurrence")
		assertions.Empty(f.calls)
	})

	t.Run("fall-back DST fold DTSTART does not double count first meeting", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		loc, err := time.LoadLocation("Europe/Berlin")
		requirements.NoError(err)
		// 2027-10-31 02:30+02:00 is the first occurrence of Berlin's repeated hour.
		first, err := time.Parse(time.RFC3339, "2027-10-31T02:30:00+02:00")
		requirements.NoError(err)
		second := time.Date(2027, time.November, 1, 2, 30, 0, 0, loc)
		third := time.Date(2027, time.November, 2, 2, 30, 0, 0, loc)
		start := gcal.EventDateTime{DateTime: first, TimeZone: "Europe/Berlin"}
		end := gcal.EventDateTime{DateTime: first.Add(time.Hour), TimeZone: "Europe/Berlin"}
		summary := "Updated Berlin sync"

		// Splitting on Nov 1 leaves COUNT=2 (Nov 1, Nov 2), not COUNT=1.
		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = second.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=3"},
		}}
		f.instances = []gcal.Event{
			{ID: "i2", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: second}, Start: gcal.EventDateTime{DateTime: second}, End: gcal.EventDateTime{DateTime: second.Add(time.Hour)}},
			{ID: "i3", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: third}, Start: gcal.EventDateTime{DateTime: third}, End: gcal.EventDateTime{DateTime: third.Add(time.Hour)}},
		}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=DAILY;COUNT=2"}, *result.Plan[1].Event.Recurrence)

		// Selecting the third and final occurrence must also succeed with COUNT=1.
		r.OriginalStart = third.Format(time.RFC3339)
		r.DryRun = true
		result, err = s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=DAILY;COUNT=1"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("spring-forward skipped wall time does not consume COUNT", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		loc, err := time.LoadLocation("America/Los_Angeles")
		requirements.NoError(err)
		// Saturday 2027-03-13 02:30-08:00; Sunday 2027-03-14 02:30 does not exist.
		// Valid COUNT=3 meetings: Mar 13 (DTSTART), Mar 21, Mar 28.
		sat := time.Date(2027, time.March, 13, 2, 30, 0, 0, loc)
		sun2 := time.Date(2027, time.March, 21, 2, 30, 0, 0, loc)
		sun3 := time.Date(2027, time.March, 28, 2, 30, 0, 0, loc)
		start := gcal.EventDateTime{DateTime: sat, TimeZone: "America/Los_Angeles"}
		end := gcal.EventDateTime{DateTime: sat.Add(time.Hour), TimeZone: "America/Los_Angeles"}
		summary := "Updated LA sync"

		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = sun2.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=SU;COUNT=3"},
		}}
		f.instances = []gcal.Event{
			{ID: "i2", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: sun2}, Start: gcal.EventDateTime{DateTime: sun2}, End: gcal.EventDateTime{DateTime: sun2.Add(time.Hour)}},
			{ID: "i3", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: sun3}, Start: gcal.EventDateTime{DateTime: sun3}, End: gcal.EventDateTime{DateTime: sun3.Add(time.Hour)}},
		}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;COUNT=2;BYDAY=SU"}, *result.Plan[1].Event.Recurrence)

		// Selecting the final occurrence on Mar 28 must succeed with COUNT=1.
		r.OriginalStart = sun3.Format(time.RFC3339)
		r.DryRun = true
		result, err = s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;COUNT=1;BYDAY=SU"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("timed series with date-only UNTIL preserves final meeting on split", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		start := gcal.EventDateTime{DateTime: monday, TimeZone: "UTC"}
		end := gcal.EventDateTime{DateTime: monday.Add(time.Hour), TimeZone: "UTC"}
		selected := gcal.EventDateTime{DateTime: tuesday1, TimeZone: "UTC"}
		summary := "Updated with date-only UNTIL"
		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = tuesday1.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU;UNTIL=20270309"},
		}}
		f.instances = []gcal.Event{{
			ID: "tue-1", RecurringEventID: "series", OriginalStartTime: selected,
			Start: selected, End: gcal.EventDateTime{DateTime: tuesday1.Add(time.Hour), TimeZone: "UTC"},
		}}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		requirements.NotNil(result.Plan[1].Event.Recurrence)
		assertions.Equal([]string{"RRULE:FREQ=WEEKLY;UNTIL=20270309T235959Z;BYDAY=TU"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("spring-forward overlap check rejects moved replacement overlapping retained occurrence", func(t *testing.T) {
		requirements := require.New(t)
		s, f, r := fixture(t)
		loc, err := time.LoadLocation("America/Los_Angeles")
		requirements.NoError(err)
		// Valid COUNT=4 meetings: Mar 13 (DTSTART), Mar 21, Mar 28, Apr 4
		// (Mar 14 02:30 is skipped by DST). Splitting Mar 28 leaves COUNT=2;
		// moving the replacement start back to Mar 7 skips Mar 14 and lands on
		// Mar 21, overlapping the retained Mar 21 occurrence.
		sat := time.Date(2027, time.March, 13, 2, 30, 0, 0, loc)
		mar28 := time.Date(2027, time.March, 28, 2, 30, 0, 0, loc)
		mar07 := time.Date(2027, time.March, 7, 2, 30, 0, 0, loc)
		start := gcal.EventDateTime{DateTime: sat, TimeZone: "America/Los_Angeles"}
		end := gcal.EventDateTime{DateTime: sat.Add(time.Hour), TimeZone: "America/Los_Angeles"}
		newStart := gcal.EventDateTime{DateTime: mar07, TimeZone: "America/Los_Angeles"}
		newEnd := gcal.EventDateTime{DateTime: mar07.Add(time.Hour), TimeZone: "America/Los_Angeles"}

		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = mar28.Format(time.RFC3339)
		r.Event = gcal.EventInput{Start: &newStart, End: &newEnd}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`, Start: start, End: end,
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=SU;COUNT=4"},
		}}
		f.instances = []gcal.Event{{
			ID: "mar28", RecurringEventID: "series",
			OriginalStartTime: gcal.EventDateTime{DateTime: mar28},
			Start:             gcal.EventDateTime{DateTime: mar28},
			End:               gcal.EventDateTime{DateTime: mar28.Add(time.Hour)},
		}}

		_, err = s.Execute(t.Context(), r, nil)
		requirements.ErrorContains(err, "overlaps a retained occurrence")
	})

	for _, tc := range []struct {
		name        string
		start       time.Time
		selected    time.Time
		rule        string
		wantNewRule string
	}{
		{
			name:        "daily with WKST=SU",
			start:       time.Date(2027, time.March, 1, 9, 0, 0, 0, time.UTC),
			selected:    time.Date(2027, time.March, 2, 9, 0, 0, 0, time.UTC),
			rule:        "RRULE:FREQ=DAILY;WKST=SU;COUNT=3",
			wantNewRule: "RRULE:FREQ=DAILY;WKST=SU;COUNT=2",
		},
		{
			name:        "daily with BYHOUR=9,17",
			start:       time.Date(2027, time.March, 1, 9, 0, 0, 0, time.UTC),
			selected:    time.Date(2027, time.March, 1, 17, 0, 0, 0, time.UTC),
			rule:        "RRULE:FREQ=DAILY;BYHOUR=9,17;COUNT=3",
			wantNewRule: "RRULE:FREQ=DAILY;COUNT=2;BYHOUR=9,17",
		},
		{
			name:        "yearly fourth Thursday with BYSETPOS=4",
			start:       time.Date(2027, time.November, 25, 9, 0, 0, 0, time.UTC),
			selected:    time.Date(2028, time.November, 23, 9, 0, 0, 0, time.UTC),
			rule:        "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=TH;BYSETPOS=4;COUNT=3",
			wantNewRule: "RRULE:FREQ=YEARLY;COUNT=2;BYSETPOS=4;BYMONTH=11;BYDAY=TH",
		},
	} {
		t.Run("fallback rule stays editable/"+tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			s, f, r := fixture(t)
			summary := "Updated fallback rule"
			start := gcal.EventDateTime{DateTime: tc.start, TimeZone: "UTC"}
			end := gcal.EventDateTime{DateTime: tc.start.Add(time.Hour), TimeZone: "UTC"}
			selected := gcal.EventDateTime{DateTime: tc.selected, TimeZone: "UTC"}

			r.Action, r.EventID, r.Scope = "update", "series", "future"
			r.OriginalStart = tc.selected.Format(time.RFC3339)
			r.Event = gcal.EventInput{Summary: &summary}
			f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
				ID: "series", ETag: `"v1"`, Start: start, End: end,
				Recurrence: []string{tc.rule},
			}}
			f.instances = []gcal.Event{{
				ID: "inst", RecurringEventID: "series",
				OriginalStartTime: selected, Start: selected,
				End: gcal.EventDateTime{DateTime: tc.selected.Add(time.Hour), TimeZone: "UTC"},
			}}

			result, err := s.Execute(t.Context(), r, nil)
			requirements.NoError(err)
			requirements.Len(result.Plan, 2)
			requirements.NotNil(result.Plan[1].Event.Recurrence)
			assertions.Equal([]string{tc.wantNewRule}, *result.Plan[1].Event.Recurrence)
		})
	}

	t.Run("overlap check detects longer earlier retained exception", func(t *testing.T) {
		requirements := require.New(t)
		s, f, r := fixture(t)
		day1 := time.Date(2027, time.March, 1, 9, 0, 0, 0, time.UTC)
		day2 := time.Date(2027, time.March, 2, 9, 0, 0, 0, time.UTC)
		day3 := time.Date(2027, time.March, 3, 9, 0, 0, 0, time.UTC)
		// Retained exception on day1 is moved to 08:00-13:00 on Mar 2, ending
		// AFTER day2's 09:00-10:00 meeting. Starting the replacement on Mar 1
		// at 11:00-12:00 leaves the first replacement clear while the second
		// (Mar 2 11:00-12:00) overlaps only the longer earlier exception.
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`,
			Start:      gcal.EventDateTime{DateTime: day1, TimeZone: "UTC"},
			End:        gcal.EventDateTime{DateTime: day1.Add(time.Hour), TimeZone: "UTC"},
			Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=4"},
		}}
		f.FullEvents = map[string][][]gcal.Event{"team@example.com": {{{
			ID: "long-ex", RecurringEventID: "series",
			OriginalStartTime: gcal.EventDateTime{DateTime: day1, TimeZone: "UTC"},
			Start:             gcal.EventDateTime{DateTime: day2.Add(-time.Hour), TimeZone: "UTC"},
			End:               gcal.EventDateTime{DateTime: day2.Add(4 * time.Hour), TimeZone: "UTC"},
		}}}}
		f.instances = []gcal.Event{{
			ID: "day3", RecurringEventID: "series",
			OriginalStartTime: gcal.EventDateTime{DateTime: day3, TimeZone: "UTC"},
			Start:             gcal.EventDateTime{DateTime: day3, TimeZone: "UTC"},
			End:               gcal.EventDateTime{DateTime: day3.Add(time.Hour), TimeZone: "UTC"},
		}}
		newStart := gcal.EventDateTime{DateTime: day1.Add(2 * time.Hour), TimeZone: "UTC"}
		newEnd := gcal.EventDateTime{DateTime: day1.Add(3 * time.Hour), TimeZone: "UTC"}
		r.Action, r.EventID, r.Scope, r.DryRun = "update", "series", "future", true
		r.OriginalStart = day3.Format(time.RFC3339)
		r.Event = gcal.EventInput{Start: &newStart, End: &newEnd}

		_, err := s.Execute(t.Context(), r, nil)
		requirements.ErrorContains(err, "overlaps a retained occurrence")

		// Touching the exception's end (13:00-14:00 Mar 2) remains allowed.
		touchStart := gcal.EventDateTime{DateTime: day2.Add(4 * time.Hour), TimeZone: "UTC"}
		touchEnd := gcal.EventDateTime{DateTime: day2.Add(5 * time.Hour), TimeZone: "UTC"}
		r.Event = gcal.EventInput{Start: &touchStart, End: &touchEnd}
		_, err = s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
	})

	t.Run("fallback rule handles Berlin fall-back DST without double counting", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		s, f, r := fixture(t)
		loc, err := time.LoadLocation("Europe/Berlin")
		requirements.NoError(err)
		first := time.Date(2027, time.October, 31, 2, 30, 0, 0, time.FixedZone("CEST", 2*3600)).In(loc)
		second := time.Date(2027, time.November, 1, 2, 30, 0, 0, loc)
		third := time.Date(2027, time.November, 2, 2, 30, 0, 0, loc)
		summary := "Updated fallback Berlin"
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`,
			Start:      gcal.EventDateTime{DateTime: first, TimeZone: "Europe/Berlin"},
			End:        gcal.EventDateTime{DateTime: first.Add(time.Hour), TimeZone: "Europe/Berlin"},
			Recurrence: []string{"RRULE:FREQ=DAILY;WKST=SU;COUNT=3"},
		}}
		f.instances = []gcal.Event{
			{ID: "i2", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: second}, Start: gcal.EventDateTime{DateTime: second}, End: gcal.EventDateTime{DateTime: second.Add(time.Hour)}},
			{ID: "i3", RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{DateTime: third}, Start: gcal.EventDateTime{DateTime: third}, End: gcal.EventDateTime{DateTime: third.Add(time.Hour)}},
		}
		r.Action, r.EventID, r.Scope, r.DryRun = "update", "series", "future", true
		r.OriginalStart = second.Format(time.RFC3339)
		r.Event = gcal.EventInput{Summary: &summary}

		result, err := s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		assertions.Equal([]string{"RRULE:FREQ=DAILY;WKST=SU;COUNT=2"}, *result.Plan[1].Event.Recurrence)

		r.OriginalStart = third.Format(time.RFC3339)
		result, err = s.Execute(t.Context(), r, nil)
		requirements.NoError(err)
		requirements.Len(result.Plan, 2)
		assertions.Equal([]string{"RRULE:FREQ=DAILY;WKST=SU;COUNT=1"}, *result.Plan[1].Event.Recurrence)
	})

	t.Run("fallback replacement rule detects LA spring-forward overlap", func(t *testing.T) {
		requirements := require.New(t)
		s, f, r := fixture(t)
		loc, err := time.LoadLocation("America/Los_Angeles")
		requirements.NoError(err)
		sat := time.Date(2027, time.March, 13, 2, 30, 0, 0, loc)
		mar28 := time.Date(2027, time.March, 28, 2, 30, 0, 0, loc)
		mar07 := time.Date(2027, time.March, 7, 2, 30, 0, 0, loc)
		newStart := gcal.EventDateTime{DateTime: mar07, TimeZone: "America/Los_Angeles"}
		newEnd := gcal.EventDateTime{DateTime: mar07.Add(time.Hour), TimeZone: "America/Los_Angeles"}
		replacementRule := []string{"RRULE:FREQ=WEEKLY;BYDAY=SU;BYHOUR=2;COUNT=2"}

		r.Action, r.EventID, r.Scope = "update", "series", "future"
		r.OriginalStart = mar28.Format(time.RFC3339)
		r.Event = gcal.EventInput{Start: &newStart, End: &newEnd, Recurrence: &replacementRule}
		f.EventsByID["team@example.com"] = map[string]gcal.Event{"series": {
			ID: "series", ETag: `"v1"`,
			Start:      gcal.EventDateTime{DateTime: sat, TimeZone: "America/Los_Angeles"},
			End:        gcal.EventDateTime{DateTime: sat.Add(time.Hour), TimeZone: "America/Los_Angeles"},
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=SU;COUNT=4"},
		}}
		f.instances = []gcal.Event{{
			ID: "mar28", RecurringEventID: "series",
			OriginalStartTime: gcal.EventDateTime{DateTime: mar28},
			Start:             gcal.EventDateTime{DateTime: mar28},
			End:               gcal.EventDateTime{DateTime: mar28.Add(time.Hour)},
		}}

		_, err = s.Execute(t.Context(), r, nil)
		requirements.ErrorContains(err, "overlaps a retained occurrence")
	})
}
