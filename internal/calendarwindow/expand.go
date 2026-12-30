// Package calendarwindow expands archived events and their exceptions within a time window.
package calendarwindow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/gcal/gcalmodel"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	SeriesKind      = "series"
	ExceptionKind   = "exception"
	SingleKind      = "single"
	CancelledStatus = "cancelled"
	WorkLimitReason = "request work limit reached; long-running series count their steps from their start"
)

// Google's event types that readers treat differently from a meeting.
const (
	CalendarEventTypeFocusTime       = "focusTime"
	CalendarEventTypeWorkingLocation = "workingLocation"
)

type CalendarOccurrence struct {
	// The archive row and recurrence identity stay off the wire.
	Row               Row                 `json:"-"`
	Original          calrecur.Identity   `json:"-"`
	OriginalStart     time.Time           `json:"-"`
	SubjectOriginID   int64               `json:"-"`
	Ref               string              `json:"ref,omitempty"`
	MessageID         int64               `json:"message_id"`
	SeriesMessageID   int64               `json:"series_message_id"`
	SourceID          int64               `json:"source_id"`
	Subject           string              `json:"subject"`
	Start             time.Time           `json:"start"`
	End               time.Time           `json:"end"`
	AllDay            bool                `json:"all_day"`
	StartDate         string              `json:"start_date"`
	EndDate           string              `json:"end_date"`
	Status            string              `json:"status"`
	EventType         string              `json:"event_type,omitempty"`
	DeletedFromSource bool                `json:"deleted_from_source"`
	Attendees         []calevent.Attendee `json:"attendees"`
}

type CalendarUnexpandable struct {
	MessageID int64  `json:"message_id"`
	Reason    string `json:"reason"`
}

type CalendarOccurrencePage struct {
	Occurrences  []CalendarOccurrence   `json:"occurrences"`
	Unexpandable []CalendarUnexpandable `json:"unexpandable"`
}

var ErrQueryTooBroad = errors.New("calendar query is too broad")

// Row is a calendar projection with its archive identifiers and source state.
type Row struct {
	MessageID, SourceID int64
	SubjectOriginID     int64
	Subject             string
	CalendarID          string
	DeletedFromSource   bool
	EmailInvite         bool
	EventType           string
	Event               calevent.Event
}

const CandidateMargin = 28 * time.Hour

// DecodeFailureStatus marks events without a decoded provider status. Keep the
// single kind so unknown bounds remain candidates for the occurrence reader.
const DecodeFailureStatus = "decode_error"

// Expander limits repeated detail and consults the archive only for cancellations.
type Expander struct {
	MaxDetailBytes     int
	CancellationFields func(ctx context.Context, messageID int64) (map[string]any, error)
}

// Expand supplies the same effective occurrences to listing and record reads.
func (x Expander) Expand(ctx context.Context, rows []Row, from, to time.Time, filterOverlap bool, budget *int) (CalendarOccurrencePage, error) {
	page := CalendarOccurrencePage{Occurrences: []CalendarOccurrence{}, Unexpandable: []CalendarUnexpandable{}}
	type seriesKey struct {
		source int64
		id     string
	}
	exceptions := map[seriesKey][]Row{}
	masters := map[seriesKey]Row{}
	rangeSeries := map[seriesKey]bool{}
	byID := make(map[int64]Row, len(rows))
	for _, row := range rows {
		byID[row.MessageID] = row
		if row.Event.Kind == SeriesKind || row.Event.Kind == SingleKind {
			masters[seriesKey{row.SourceID, row.Event.ProviderEventID}] = row
		}
		if row.Event.Kind == ExceptionKind {
			key := seriesKey{row.SourceID, row.Event.SeriesProviderID}
			exceptions[key] = append(exceptions[key], row)
			if calendarRangeException(row.Event) {
				rangeSeries[key] = true
			}
		}
	}
	remaining := *budget
	if remaining < 0 {
		return page, BudgetError()
	}
	reported := map[int64]bool{}
	report := func(id int64, reason string) {
		if !reported[id] {
			page.Unexpandable = append(page.Unexpandable, CalendarUnexpandable{MessageID: id, Reason: reason})
			reported[id] = true
		}
	}
	detailBytes := 0
	add := func(row Row, seriesID int64, o calrecur.Occurrence, originalStart time.Time) {
		e := row.Event
		if filterOverlap && (o.Start.IsZero() || o.End.IsZero() || !calendarOccurrenceOverlaps(o, from, to)) {
			return
		}
		status := e.Status
		if o.Cancelled {
			status = CancelledStatus
		}
		attendees := e.Attendees
		if attendees == nil {
			attendees = []calevent.Attendee{}
		}
		subject := row.Subject
		if detail := calendarDetailBytes(row); detailBytes+detail > x.MaxDetailBytes {
			attendees, subject = []calevent.Attendee{}, shortCalendarSubject(subject)
			report(row.MessageID, "some occurrences omit attendees; the window repeats too much event detail")
		} else {
			detailBytes += detail
		}
		original := o.Original
		if original == (calrecur.Identity{}) && e.Kind == ExceptionKind && e.Original != nil {
			original = *e.Original
		}
		ref := meetinglink.OccurrenceRef{MessageID: row.MessageID}
		if seriesID != 0 && original != (calrecur.Identity{}) && (original.AllDay || original.Instant.Nanosecond() == 0) {
			ref = meetinglink.OccurrenceRef{MessageID: seriesID, Identity: original}
		}
		page.Occurrences = append(page.Occurrences, CalendarOccurrence{Row: row, Original: original, OriginalStart: originalStart, SubjectOriginID: row.SubjectOriginID, Ref: meetinglink.FormatOccurrence(ref), MessageID: row.MessageID, SeriesMessageID: seriesID, SourceID: row.SourceID, Subject: subject, Start: o.Start, End: o.End, AllDay: o.AllDay, StartDate: o.StartDate, EndDate: o.EndDate, Status: status, EventType: row.EventType, DeletedFromSource: row.DeletedFromSource, Attendees: attendees})
	}
	addSeriesOccurrence := func(row Row, o calrecur.Occurrence) error {
		effective := row
		if o.HasException {
			effective = byID[o.ExceptionRef]
			if effective.Event.ICalUID == "" {
				effective.Event.ICalUID = row.Event.ICalUID
			}
			if effective.Event.Status == CancelledStatus {
				fields, err := x.CancellationFields(ctx, effective.MessageID)
				if err != nil {
					return err
				}
				// Only sparse cancellations inherit omitted details from the master.
				if fields["start"] == nil && fields["end"] == nil {
					effective = inheritSparseCalendarCancellation(effective, row, fields)
				}
			}
		}
		if row.Event.Status == CancelledStatus {
			o.Cancelled = true
		}
		original := o.Original
		if original == (calrecur.Identity{}) && effective.Event.Original != nil {
			original = *effective.Event.Original
		}
		originalStart, err := OriginalStart(original, row.Event)
		if err != nil {
			return err
		}
		add(effective, row.MessageID, o, originalStart)
		return nil
	}
	// Emailed series use the work budget last, so they cannot starve synced ones.
	ordered := slices.Clone(rows)
	slices.SortStableFunc(ordered, func(a, b Row) int {
		switch {
		case a.EmailInvite == b.EmailInvite:
			return 0
		case a.EmailInvite:
			return 1
		default:
			return -1
		}
	})
	for _, row := range ordered {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		e := row.Event
		if e.Kind == ExceptionKind && e.Original == nil {
			report(row.MessageID, "exception has no original start")
		}
		if e.Kind == ExceptionKind && calendarRangeException(e) {
			_, hasMaster := masters[seriesKey{row.SourceID, e.SeriesProviderID}]
			if !filterOverlap || !hasMaster {
				report(row.MessageID, "unsupported recurrence: RANGE=THISANDFUTURE")
			}
			if filterOverlap {
				continue
			}
		}
		key := seriesKey{row.SourceID, e.ProviderEventID}
		if (e.Kind == SingleKind || e.Kind == SeriesKind) && rangeSeries[key] {
			report(row.MessageID, "unsupported recurrence: RANGE=THISANDFUTURE")
			if !filterOverlap {
				for _, ex := range exceptions[key] {
					if err := addSeriesOccurrence(row, calendarEventOccurrence(ex.Event, ex.MessageID)); err != nil {
						return page, err
					}
				}
			}
			continue
		}
		switch e.Kind {
		case ExceptionKind, SingleKind:
			if _, hasMaster := masters[seriesKey{row.SourceID, e.SeriesProviderID}]; e.Kind == ExceptionKind && hasMaster {
				continue
			}
			if e.Start == nil || e.End == nil {
				report(row.MessageID, MissingBoundsReason(e))
			}
			// A record keeps an identifiable copy whose effective bounds are unavailable.
			if e.Start != nil && e.End != nil || !filterOverlap && (e.Start != nil || e.End != nil || e.Kind == ExceptionKind && e.Original != nil) {
				add(row, 0, calendarEventOccurrence(e, row.MessageID), time.Time{})
			}
			if e.Kind == ExceptionKind || len(exceptions[seriesKey{row.SourceID, e.ProviderEventID}]) == 0 {
				continue
			}
			fallthrough
		case SeriesKind:
			calendarReportMismatchedExceptions(e, exceptions[seriesKey{row.SourceID, e.ProviderEventID}], report)
			occurrences, count, reason, err := expandCalendarSeries(ctx, row, exceptions[seriesKey{row.SourceID, e.ProviderEventID}], from, to, remaining)
			remaining -= count
			if err != nil {
				return page, err
			}
			if reason != "" {
				report(row.MessageID, reason)
			}
			for _, o := range occurrences {
				if err := addSeriesOccurrence(row, o); err != nil {
					return page, err
				}
			}
		}
	}
	slices.SortFunc(page.Occurrences, func(a, b CalendarOccurrence) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.MessageID, b.MessageID)
	})
	*budget = remaining
	return page, nil
}

// shortCalendarSubject cuts a title to 200 characters. It reads only the start
// of the title, because this runs again for every repeat of the event.
func shortCalendarSubject(subject string) string {
	const maxRunes = 200
	return textutil.TruncateRunes(subject, maxRunes)
}

func calendarDetailBytes(row Row) int {
	const attendeeOverhead = 80 // JSON keys, role, and response
	size := len(row.Subject)
	for _, attendee := range row.Event.Attendees {
		size += attendeeOverhead + len(attendee.Email) + len(attendee.DisplayName)
	}
	return size
}

func calendarRangeException(event calevent.Event) bool {
	return slices.ContainsFunc(event.Recurrence, func(line string) bool {
		return strings.HasPrefix(line, "RECURRENCE-ID;RANGE=THISANDFUTURE:")
	})
}

func calendarReportMismatchedExceptions(master calevent.Event, exceptions []Row, report func(int64, string)) {
	for _, exception := range exceptions {
		edit := exception.Event
		if edit.Original != nil && edit.Original.AllDay != master.AllDay && (edit.Start == nil || edit.End == nil) {
			report(exception.MessageID, "exception original type differs from series and event bounds are missing")
		}
	}
}

// calendarEventOccurrence keeps each known bound and leaves unavailable ones zero.
func calendarEventOccurrence(e calevent.Event, id int64) calrecur.Occurrence {
	o := calrecur.Occurrence{AllDay: e.AllDay, StartDate: e.StartDate, EndDate: e.EndDate, Cancelled: e.Status == CancelledStatus, ExceptionRef: id, HasException: true}
	if e.Start != nil {
		o.Start = *e.Start
	}
	if e.End != nil {
		o.End = *e.End
	}
	return o
}

func OriginalStart(original calrecur.Identity, event calevent.Event) (time.Time, error) {
	if !original.AllDay {
		return original.Instant, nil
	}
	if event.EventTimeZone == "" && event.CalendarTimeZone == "" {
		return time.Time{}, nil
	}
	zone, err := calendarEventZone(event)
	if err != nil {
		return time.Time{}, nil //nolint:nilerr // The original instant is unknown when the series zone is unavailable.
	}
	start, _, err := calrecur.CivilDateBoundary(original.Date, zone)
	return start, err
}

func MissingBoundsReason(event calevent.Event) string {
	if event.Status == DecodeFailureStatus {
		return "event data could not be decoded"
	}
	if event.Kind == ExceptionKind {
		return "missing series master and event bounds"
	}
	return "missing event bounds"
}

// Resolve archived exceptions once, then suppress their original generated instances.
func expandCalendarSeries(ctx context.Context, row Row, exceptionRows []Row, from, to time.Time, remaining int) ([]calrecur.Occurrence, int, string, error) {
	set, duration, days, prepareErr := PrepareRecurrence(row.Event)
	var prepared *calrecur.Set
	if prepareErr == nil {
		prepared = &set
	}
	resolved, bounded, err := resolveCalendarExceptions(ctx, prepared, exceptionRows, duration, days)
	if ctx.Err() != nil {
		return nil, 0, "", ctx.Err()
	}
	if prepared == nil || err != nil {
		return bounded, 0, "unsupported recurrence", nil //nolint:nilerr // Report an unsupported series alongside readable occurrences.
	}
	// A cancelled series, or one deleted at the source, keeps only its archived exceptions.
	if row.Event.Kind == SingleKind || row.DeletedFromSource || row.Event.Status == CancelledStatus {
		return resolved, 0, "", nil
	}
	if remaining <= 0 {
		return resolved, 0, WorkLimitReason, nil
	}
	occurrences, count, err := calrecur.Expand(ctx, set, duration, days, from.Add(-CandidateMargin), to.Add(CandidateMargin), min(remaining, calrecur.SeriesReadBudget))
	if err != nil {
		if ctx.Err() != nil {
			return nil, count, "", ctx.Err()
		}
		if errors.Is(err, calrecur.ErrBudgetExceeded) {
			if count > remaining {
				return resolved, count, WorkLimitReason, nil
			}
			return bounded, count, err.Error(), nil
		}
		return bounded, count, "unsupported recurrence", nil
	}
	return append(occurrences, resolved...), count, "", nil
}

// Keep unidentified edits and edits of a former series type alongside resolved overrides.
// Preserve all bounded edits for generation failures.
func resolveCalendarExceptions(ctx context.Context, set *calrecur.Set, rows []Row, duration time.Duration, days int) (resolved, bounded []calrecur.Occurrence, err error) {
	for _, row := range rows {
		e := row.Event
		if e.Start != nil || e.End != nil || e.Original != nil {
			bounded = append(bounded, calendarEventOccurrence(e, row.MessageID))
			if e.Original == nil && (e.Start != nil || e.End != nil) || set != nil && e.Original != nil && e.Original.AllDay != set.AllDay {
				resolved = append(resolved, bounded[len(bounded)-1])
			}
		}
	}
	if set == nil {
		return nil, bounded, nil
	}
	exceptions, err := calendarRecurrenceExceptions(rows)
	if err != nil {
		return nil, bounded, err
	}
	overrides := make(map[string]calrecur.Exception, len(exceptions))
	for _, exception := range exceptions {
		overrides[exception.Original.Key()] = exception
	}
	for _, exception := range overrides {
		if err := ctx.Err(); err != nil {
			return nil, bounded, err
		}
		// A retained edit's old value type cannot identify a current instance.
		// Its recorded bounds were already kept above.
		if exception.Original.AllDay != set.AllDay {
			continue
		}
		o, err := calrecur.EffectiveException(*set, exception, duration, days)
		if err != nil {
			return nil, bounded, err
		}
		resolved = append(resolved, o)
		set.ExDates = append(set.ExDates, exception.Original)
	}
	return resolved, bounded, nil
}

func BudgetError() error {
	return fmt.Errorf("%w; long-running series count steps from their start; a narrower window may not reduce the work", ErrQueryTooBroad)
}

func calendarRecurrenceExceptions(rows []Row) ([]calrecur.Exception, error) {
	exceptions := make([]calrecur.Exception, 0, len(rows))
	for _, row := range rows {
		e := row.Event
		if e.Original == nil {
			continue
		}
		// Explicit dates use the event or calendar zone; omitted bounds inherit the master.
		var zone *time.Location
		if e.EventTimeZone != "" || e.StartDate != "" || e.EndDate != "" {
			var err error
			zone, err = calendarEventZone(e)
			if err != nil {
				return nil, err
			}
		}
		exceptions = append(exceptions, calrecur.Exception{Original: *e.Original, Start: e.Start, End: e.End, StartDate: e.StartDate, EndDate: e.EndDate, Zone: zone, Cancelled: e.Status == CancelledStatus, Ref: row.MessageID})
	}
	return exceptions, nil
}

func calendarEventZone(e calevent.Event) (*time.Location, error) {
	name := e.EventTimeZone
	if name == "" {
		name = e.CalendarTimeZone
	}
	if name == "" {
		return time.UTC, nil
	}
	zone, err := calevent.LoadZone(name)
	if err != nil {
		return nil, fmt.Errorf("calendar time zone: %w", err)
	}
	return zone, nil
}

// All-day dates belong to the query's civil days, independent of the calendar zone.
func calendarOccurrenceOverlaps(o calrecur.Occurrence, from, to time.Time) bool {
	if o.AllDay {
		endDate := to.Format(time.DateOnly)
		if to.Hour() != 0 || to.Minute() != 0 || to.Second() != 0 || to.Nanosecond() != 0 {
			endDate = time.Date(to.Year(), to.Month(), to.Day()+1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
		}
		return o.StartDate < endDate && o.EndDate > from.Format(time.DateOnly)
	}
	return from.Before(to) && calrecur.Overlaps(o.Start, o.End, from, to)
}

func PrepareRecurrence(e calevent.Event) (calrecur.Set, time.Duration, int, error) {
	if e.Start == nil || e.End == nil {
		return calrecur.Set{}, 0, 0, errors.New("missing event bounds")
	}
	zone, err := calendarEventZone(e)
	if err != nil {
		return calrecur.Set{}, 0, 0, err
	}
	set, err := calrecur.ParseSet(*e.Start, e.AllDay, e.StartDate, zone, e.Recurrence)
	if err != nil {
		return set, 0, 0, err
	}
	days := 0
	if e.AllDay {
		first, err := time.Parse(time.DateOnly, e.StartDate)
		if err != nil {
			return set, 0, 0, fmt.Errorf("calendar start date: %w", err)
		}
		last, err := time.Parse(time.DateOnly, e.EndDate)
		if err != nil {
			return set, 0, 0, fmt.Errorf("calendar end date: %w", err)
		}
		days = int(last.Sub(first) / (24 * time.Hour))
	}
	return set, e.End.Sub(*e.Start), days, nil
}

// Unique sorts occurrences by start time after removing duplicate references in place.
func Unique(in []CalendarOccurrence) []CalendarOccurrence {
	slices.SortFunc(in, func(a, b CalendarOccurrence) int { return cmp.Compare(a.Ref, b.Ref) })
	in = slices.CompactFunc(in, func(a, b CalendarOccurrence) bool { return a.Ref == b.Ref })
	slices.SortFunc(in, func(a, b CalendarOccurrence) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.MessageID, b.MessageID); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	return in
}

func inheritSparseCalendarCancellation(row, master Row, fields map[string]any) Row {
	if _, supplied := fields["summary"]; !supplied {
		row.Subject = master.Subject
		row.SubjectOriginID = master.MessageID
	}
	row.Event.Attendees = inheritSparseCalendarAttendees(row.Event.Attendees, master.Event.Attendees, fields)
	return row
}

func inheritSparseCalendarAttendees(own, master []calevent.Attendee, fields map[string]any) []calevent.Attendee {
	attendees := master
	if _, supplied := fields["attendees"]; supplied {
		attendees = own
	}
	organizers := master
	if _, supplied := fields["organizer"]; supplied || slices.ContainsFunc(own, func(a calevent.Attendee) bool { return a.Role == "organizer" }) {
		organizers = own
	}
	attendees = slices.Clone(attendees)
	for _, a := range organizers {
		if a.Role != "organizer" {
			continue
		}
		email := gcalmodel.NormalizeParticipantEmail(a.Email)
		i := slices.IndexFunc(attendees, func(guest calevent.Attendee) bool {
			return email != "" && gcalmodel.NormalizeParticipantEmail(guest.Email) == email
		})
		if i >= 0 {
			attendees[i].Role = "organizer"
		} else {
			attendees = append(attendees, a)
		}
	}
	return slices.DeleteFunc(attendees, func(a calevent.Attendee) bool {
		return a.Role == "organizer" && !slices.ContainsFunc(organizers, func(organizer calevent.Attendee) bool {
			return organizer.Role == "organizer" && gcalmodel.NormalizeParticipantEmail(organizer.Email) == gcalmodel.NormalizeParticipantEmail(a.Email)
		})
	})
}
