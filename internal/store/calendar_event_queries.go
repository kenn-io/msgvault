package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/gcal/gcalmodel"
)

var ErrQueryTooBroad = errors.New("calendar query is too broad")

type CalendarEventRow struct {
	MessageID, SourceID int64
	SubjectOriginID     int64
	Subject             string
	CalendarID          string
	DeletedFromSource   bool
	EmailInvite         bool
	EventType           string
	Event               calevent.Event
}

const calendarSeriesCap = 2000

var maxCalendarSeries = calendarSeriesCap

const maxCalendarExceptions = 20000
const calendarCandidateMargin = 28 * time.Hour

var calendarEventSelect = `SELECT e.message_id, m.source_id, COALESCE(m.subject, ''),
 m.deleted_from_source_at IS NOT NULL, ` + calendarEmailInvite + `,
 e.ical_uid, e.provider_event_id, e.series_provider_id, e.kind, e.original_start_at, e.original_start_date,
 e.status, e.all_day, e.start_at, e.end_at, e.start_date, e.end_date,
 e.event_time_zone, e.calendar_time_zone, e.recurrence_json, m.metadata
 ` + calendarEventFrom

// Anyone can email an invitation, so emailed series yield to synced calendars
// when a window holds too many.
var calendarEmailInvite = calevent.EmailInviteSQL("m.message_type", "(SELECT src.source_type FROM sources src WHERE src.id = m.source_id)",
	"EXISTS (SELECT 1 FROM source_merge_archive_only_messages a WHERE a.message_id = m.id)")

var calendarEventFrom = `FROM calendar_events e JOIN messages m ON m.id = e.message_id
 WHERE m.deleted_at IS NULL
 AND ` + calendarEventVisibility("e", "m") + `
 AND `

// Keep unique archived events. A live copy wins over archived copies; among
// archived copies, the lowest message ID wins within the merged source.
func calendarEventVisibility(event, message string) string {
	return calendarEventVisibilityExcluding(event, message, "")
}

func calendarEventVisibilityExcluding(event, message, exclusion string) string {
	return fmt.Sprintf(`NOT EXISTS (
 SELECT 1 FROM source_merge_archive_only_messages am
 WHERE am.message_id = %[2]s.id AND am.original_source_message_id <> '' AND EXISTS (
  SELECT 1 FROM calendar_events other JOIN messages om ON om.id = other.message_id
  WHERE other.provider_event_id = %[1]s.provider_event_id
  AND om.source_id = %[2]s.source_id AND om.deleted_at IS NULL%[3]s
  AND (NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages oa WHERE oa.message_id = om.id AND oa.original_source_message_id <> '')
   OR other.message_id < %[1]s.message_id)))`, event, message, exclusion)
}

func queryCalendarEventRowsWithinBudget(ctx context.Context, r SQLReader, predicate string, args []any, budget int) ([]CalendarEventRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Public callers supply a snapshot: probe only IDs before decoding event
	// payloads or loading attendees, and stop once the budget is exceeded.
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	predicate = "(" + predicate + ")" + scope
	args = append(append([]any(nil), args...), scopeArgs...)
	probe := `SELECT COUNT(*) FROM (SELECT e.message_id ` + calendarEventFrom + "(" + predicate + ") LIMIT ?) AS candidates"
	probeArgs := append([]any(nil), args...)
	probeArgs = append(probeArgs, budget+1)
	var count int
	if err := r.QueryRowContext(ctx, probe, probeArgs...).Scan(&count); err != nil {
		return nil, fmt.Errorf("probe calendar event breadth: %w", err)
	}
	if count > budget {
		return nil, fmt.Errorf("%w; narrow the window", ErrQueryTooBroad)
	}
	return queryCalendarEventRows(ctx, r, predicate, args, budget+1)
}

func queryCalendarEventRows(ctx context.Context, r SQLReader, predicate string, args []any, limit int) ([]CalendarEventRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query := calendarEventSelect + "(" + predicate + ") ORDER BY e.message_id"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	result, err := r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query calendar events: %w", err)
	}
	defer func() { _ = result.Close() }()
	var out []CalendarEventRow
	for result.Next() {
		var row CalendarEventRow
		e := &row.Event
		var original, start, end nullableTimestamp
		var originalDate, recurrence string
		var uid, metadata sql.NullString
		err := result.Scan(&row.MessageID, &row.SourceID, &row.Subject, &row.DeletedFromSource, &row.EmailInvite,
			&uid, &e.ProviderEventID, &e.SeriesProviderID, &e.Kind, &original, &originalDate, &e.Status, &e.AllDay,
			&start, &end, &e.StartDate, &e.EndDate, &e.EventTimeZone, &e.CalendarTimeZone, &recurrence, &metadata)
		if err != nil {
			_ = result.Close()
			return nil, fmt.Errorf("scan calendar event: %w", err)
		}
		e.ICalUID = uid.String
		row.EventType = calendarEventType(metadata.String)
		if originalDate != "" {
			e.Original = &calrecur.Identity{Date: originalDate, AllDay: true}
		} else if original.Valid {
			e.Original = &calrecur.Identity{Instant: original.Time.UTC()}
		}
		if start.Valid {
			value := start.Time.UTC()
			e.Start = &value
		}
		if end.Valid {
			value := end.Time.UTC()
			e.End = &value
		}
		if err := json.Unmarshal([]byte(recurrence), &e.Recurrence); err != nil {
			_ = result.Close()
			return nil, fmt.Errorf("decode calendar recurrence %d: %w", row.MessageID, err)
		}
		out = append(out, row)
	}
	iterationErr, closeErr := result.Err(), result.Close()
	if iterationErr != nil {
		return nil, fmt.Errorf("iterate calendar events: %w", iterationErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close calendar events: %w", closeErr)
	}
	if err := loadCalendarAttendees(ctx, r, out); err != nil {
		return nil, err
	}
	return out, nil
}

// calendarEventType reads Google's event type from calendar event metadata.
// Missing or unreadable metadata has none.
func calendarEventType(metadata string) string {
	var event struct {
		EventType string `json:"event_type"`
	}
	if err := json.Unmarshal([]byte(metadata), &event); err != nil {
		return ""
	}
	return event.EventType
}

func loadCalendarAttendees(ctx context.Context, r SQLReader, events []CalendarEventRow) error {
	byID := make(map[int64]int, len(events))
	for i, event := range events {
		byID[event.MessageID] = i
	}
	for start := 0; start < len(events); start += 500 {
		end := min(start+500, len(events))
		args := make([]any, end-start)
		for i := start; i < end; i++ {
			args[i-start] = events[i].MessageID
		}
		rows, err := r.QueryContext(ctx, `SELECT message_id, email, display_name, role, rsvp, is_copy_self FROM calendar_event_attendees WHERE message_id IN (`+placeholders(len(args))+`) ORDER BY message_id, ordinal`, args...)
		if err != nil {
			return fmt.Errorf("read calendar attendees: %w", err)
		}
		for rows.Next() {
			var id int64
			var attendee calevent.Attendee
			if err := rows.Scan(&id, &attendee.Email, &attendee.DisplayName, &attendee.Role, &attendee.RSVP, &attendee.IsCopySelf); err != nil {
				_ = rows.Close() //nolint:sqlclosecheck // Close this batch before returning.
				return fmt.Errorf("scan calendar attendee: %w", err)
			}
			i := byID[id]
			events[i].Event.Attendees = append(events[i].Event.Attendees, attendee)
		}
		iterationErr, closeErr := rows.Err(), rows.Close()
		if iterationErr != nil {
			return fmt.Errorf("iterate calendar attendees: %w", iterationErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close calendar attendees: %w", closeErr)
		}
	}
	return nil
}

// calendarEventRowsInWindow returns the window's events. When emailed series
// were left out to stay within the series cap, omitted is the newest of them.
func calendarEventRowsInWindow(ctx context.Context, r SQLReader, dialect Dialect, from, to time.Time) (events []CalendarEventRow, omitted int64, err error) {
	// Empty calendars need no window queries.
	var hasEvents bool
	if err := r.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM calendar_events)`).Scan(&hasEvents); err != nil {
		return nil, 0, fmt.Errorf("check for calendar events: %w", err)
	}
	if !hasEvents {
		return nil, 0, nil
	}
	lower, upper := from.UTC().Add(-calendarCandidateMargin), to.UTC().Add(calendarCandidateMargin)
	// RDATE can precede DTSTART by any amount. Retain those masters for exact
	// expansion rather than treating their stored start as the earliest instance.
	// A cancelled series, or one deleted at the source, keeps only its archived
	// exceptions, so it never counts toward the series cap.
	masters, omitted, err := queryCalendarMastersPreferringSynced(ctx, r, `e.kind = 'series' AND m.deleted_from_source_at IS NULL AND e.status <> 'cancelled' AND (e.start_at IS NULL OR e.start_at < ? OR e.recurrence_json LIKE '%RDATE%') AND (e.recurrence_end_at IS NULL OR e.recurrence_end_at >= ?)`, []any{upper, lower})
	if err != nil {
		return nil, 0, err
	}
	// Standalones count toward the request budget; cap them before materializing
	// more candidates than any occurrence reader could consider. Unknown bounds
	// remain candidates so the reader can report them.
	singles, err := queryCalendarEventRowsWithinBudget(ctx, r, `e.kind = 'single' AND ((e.start_at < ? AND e.end_at >= ?) OR (e.status <> 'cancelled' AND (e.start_at IS NULL OR e.end_at IS NULL)))`, []any{upper, lower}, calrecur.RequestReadBudget)
	if err != nil {
		return nil, 0, err
	}
	exceptions, err := queryCalendarExceptionsInWindow(ctx, r, dialect, lower, upper)
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[int64]CalendarEventRow, len(masters)+len(singles)+len(exceptions))
	for _, rows := range [][]CalendarEventRow{masters, singles, exceptions} {
		for _, row := range rows {
			byID[row.MessageID] = row
		}
	}
	seriesCount := len(masters)
	// A moved exception brings its old master into the candidate set, restricted
	// to the same source.
	for start := 0; start < len(exceptions); start += 500 {
		end := min(start+500, len(exceptions))
		ids := make([]any, 0, end-start)
		var seriesIDs []any
		seen := make(map[string]bool, end-start)
		for _, exception := range exceptions[start:end] {
			ids = append(ids, exception.MessageID)
			if id := exception.Event.SeriesProviderID; !seen[id] {
				seen[id] = true
				seriesIDs = append(seriesIDs, id)
			}
		}
		// Name the parent IDs directly so the provider index finds the few
		// candidates even before the planner has statistics; otherwise the
		// EXISTS runs once for every archived event.
		predicate := `e.kind IN ('series', 'single') AND e.provider_event_id IN (` + placeholders(len(seriesIDs)) + `)
   AND EXISTS (SELECT 1 FROM calendar_events x JOIN messages mx ON mx.id = x.message_id
   WHERE x.message_id IN (` + placeholders(len(ids)) + `)
   AND x.series_provider_id = e.provider_event_id AND mx.source_id = m.source_id)`
		parents, err := queryCalendarSeriesWithinBudget(ctx, r, predicate, append(seriesIDs, ids...))
		if err != nil {
			return nil, 0, err
		}
		for _, row := range parents {
			if _, exists := byID[row.MessageID]; !exists {
				// A cancelled or source-deleted parent only places its archived
				// exceptions.
				if row.Event.Kind == calendarSeriesKind && !row.DeletedFromSource && row.Event.Status != calendarCancelledStatus {
					if seriesCount == maxCalendarSeries {
						if row.EmailInvite {
							omitted = max(omitted, row.MessageID)
							continue
						}
						// A synced series takes the place of the oldest emailed one.
						oldest := oldestEmailedSeries(byID)
						if oldest == 0 {
							return nil, 0, calendarSeriesLimitError()
						}
						delete(byID, oldest)
						omitted = max(omitted, oldest)
						seriesCount--
					}
					seriesCount++
				}
				byID[row.MessageID] = row
			}
		}
	}
	out := make([]CalendarEventRow, 0, len(byID))
	for _, row := range byID {
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b CalendarEventRow) int { return cmp.Compare(a.MessageID, b.MessageID) })
	return out, omitted, nil
}

// oldestEmailedSeries returns the message ID of the oldest emailed series that
// counts toward the series cap, or 0.
func oldestEmailedSeries(rows map[int64]CalendarEventRow) int64 {
	oldest := int64(0)
	for id, row := range rows {
		if row.EmailInvite && row.Event.Kind == calendarSeriesKind && !row.DeletedFromSource &&
			row.Event.Status != calendarCancelledStatus && (oldest == 0 || id < oldest) {
			oldest = id
		}
	}
	return oldest
}

// queryCalendarMastersPreferringSynced keeps every synced series and fills the
// rest of the cap with the newest emailed ones.
func queryCalendarMastersPreferringSynced(ctx context.Context, r SQLReader, predicate string, args []any) ([]CalendarEventRow, int64, error) {
	rows, err := queryCalendarSeriesWithinBudget(ctx, r, predicate, args)
	if !errors.Is(err, ErrQueryTooBroad) {
		return rows, 0, err
	}
	synced, err := queryCalendarSeriesWithinBudget(ctx, r, predicate+" AND NOT "+calendarEmailInvite, args)
	if err != nil {
		return nil, 0, err
	}
	predicate += " AND " + calendarEmailInvite
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	omittedArgs := append(append(slices.Clone(args), scopeArgs...), maxCalendarSeries-len(synced))
	var omitted int64
	if err := r.QueryRowContext(ctx, `SELECT e.message_id `+calendarEventFrom+"("+predicate+")"+scope+` ORDER BY e.message_id DESC LIMIT 1 OFFSET ?`, omittedArgs...).Scan(&omitted); err != nil {
		return nil, 0, fmt.Errorf("find newest emailed calendar series: %w", err)
	}
	emailed, err := queryCalendarSeriesWithinBudget(ctx, r, predicate+" AND e.message_id > ?", append(slices.Clone(args), omitted))
	return append(synced, emailed...), omitted, err
}

func calendarSeriesLimitError() error {
	return fmt.Errorf("%w: more than %d recurring series overlap the window; a narrower window will not reduce open-ended series", ErrQueryTooBroad, maxCalendarSeries)
}

func queryCalendarSeriesWithinBudget(ctx context.Context, r SQLReader, predicate string, args []any) ([]CalendarEventRow, error) {
	rows, err := queryCalendarEventRowsWithinBudget(ctx, r, predicate, args, maxCalendarSeries)
	if errors.Is(err, ErrQueryTooBroad) {
		return nil, calendarSeriesLimitError()
	}
	return rows, err
}

func queryCalendarExceptionsInWindow(ctx context.Context, r SQLReader, dialect Dialect, lower, upper time.Time) ([]CalendarEventRow, error) {
	predicate, args := calendarExceptionWindow(dialect, lower, upper)
	return queryCalendarEventRowsWithinBudget(ctx, r, predicate, args, maxCalendarExceptions)
}

func calendarExceptionWindow(dialect Dialect, lower, upper time.Time) (string, []any) {
	// A shortened series may end before the window. Look up each exception's
	// own visible master to retain its full original interval without loading
	// unrelated series or charging them against the series budget.
	// Resolve source visibility by message ID so PostgreSQL can use the provider
	// index first instead of scanning the source's messages for every exception.
	timedEnd := `julianday(e.original_start_at) + (julianday(p.end_at) - julianday(p.start_at)) >= julianday(?)`
	dateEnd := `julianday(e.original_start_date) + (julianday(p.end_date) - julianday(p.start_date)) >= julianday(?)`
	if dialect.DriverName() == postgresDriverName {
		timedEnd = `e.original_start_at + (p.end_at - p.start_at) >= ?`
		// Rows archived by earlier versions can hold year 0, which has no date.
		date := func(column string) string {
			return `(CASE WHEN ` + column + ` >= '0001-01-01' THEN ` + column + `::date END)`
		}
		dateEnd = date("e.original_start_date") + ` + (` + date("p.end_date") + ` - ` + date("p.start_date") + `) >= ?::date`
	}
	predicate := `e.kind = 'exception' AND ((e.recurrence_json LIKE '%RECURRENCE-ID;RANGE=THISANDFUTURE:%' AND EXISTS (
    SELECT 1 FROM calendar_events p JOIN messages pm ON pm.id = p.message_id
    WHERE p.kind = 'series' AND p.provider_event_id = e.series_provider_id AND pm.source_id = m.source_id
    AND pm.deleted_at IS NULL AND ` + calendarEventVisibility("p", "pm") + `
    AND (p.start_at IS NULL OR p.start_at < ? OR p.recurrence_json LIKE '%RDATE%')
    AND (p.recurrence_end_at IS NULL OR p.recurrence_end_at >= ?))) OR (e.start_at < ? AND e.end_at >= ?) OR
  (e.start_at IS NULL AND e.end_at >= ?) OR
  (e.end_at IS NULL AND e.start_at < ?) OR
  (e.original_start_at >= ? AND e.original_start_at < ?) OR
   (e.original_start_date >= ? AND e.original_start_date < ?) OR
   EXISTS (SELECT 1 FROM calendar_events p
    WHERE p.kind IN ('series', 'single') AND p.provider_event_id = e.series_provider_id
    AND (SELECT pm.source_id FROM messages pm WHERE pm.id = p.message_id AND pm.deleted_at IS NULL
     AND ` + calendarEventVisibility("p", "pm") + `) = m.source_id
    AND ((e.original_start_at < ? AND ` + timedEnd + `) OR
    (e.original_start_date < ? AND ` + dateEnd + `))) OR
	   (e.original_start_at IS NULL AND e.original_start_date = ''))`
	dateLower, dateUpper := lower.Format(time.DateOnly), upper.AddDate(0, 0, 1).Format(time.DateOnly)
	return predicate, []any{
		upper, lower, upper, lower, lower, upper, lower, upper, dateLower, dateUpper,
		upper, dialect.TimestampParam(lower), dateUpper, dateLower,
	}
}

// Only sparse cancellations inherit omitted details from the master.
func inheritCalendarCancellation(ctx context.Context, r *loggedDB, row, master CalendarEventRow) (CalendarEventRow, error) {
	var stored []byte
	var compression, format sql.NullString
	if err := r.QueryRowContext(ctx, `SELECT raw_data, compression, raw_format FROM message_raw WHERE message_id = ?`, row.MessageID).Scan(&stored, &compression, &format); err != nil {
		return row, fmt.Errorf("read cancellation evidence: %w", err)
	}
	if format.String == rawFormatICS {
		return inheritSparseCalendarCancellation(row, master, nil), nil
	}
	raw, _, err := decodeMessageRawBounded(stored, compression, maxMeetingRawBytes, errMeetingRawTooLarge)
	if err != nil {
		return row, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return row, fmt.Errorf("decode cancellation evidence: %w", err)
	}
	if fields["start"] != nil || fields["end"] != nil {
		return row, nil
	}
	return inheritSparseCalendarCancellation(row, master, fields), nil
}

func inheritSparseCalendarCancellation(row, master CalendarEventRow, fields map[string]any) CalendarEventRow {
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
