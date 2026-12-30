package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

// TimelinePersonMeeting is one projected calendar event or standalone meeting
// transcript linked to a saved person in activity_event_persons.
type TimelinePersonMeeting struct {
	Occurrence          *calendarwindow.CalendarOccurrence
	LinkedTranscriptIDs []int64
	MessageID           int64
	Subject             string
	OccurredAt          time.Time
	LocalDate           string
}

// ErrCalendarOccurrenceNotFound is returned when an evt:<id>[@key] anchor does
// not match any visible archived calendar occurrence.
var ErrCalendarOccurrenceNotFound = errors.New("calendar occurrence not found")

// GetCalendarOccurrenceContext resolves a single evt:<id>[@key] reference within
// the caller's source scope without scanning unrelated calendar series.
func (s *Store) GetCalendarOccurrenceContext(ctx context.Context, rawRef string) (calendarwindow.CalendarOccurrence, error) {
	ref, err := meetinglink.Parse(rawRef)
	if err != nil || ref.Kind != meetinglink.Event {
		return calendarwindow.CalendarOccurrence{}, fmt.Errorf("%w: invalid calendar event reference", ErrInvalidActivityRequest)
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return calendarwindow.CalendarOccurrence{}, err
	}
	defer release()

	budget := calrecur.RequestReadBudget
	key, err := s.meetingOccurrenceKey(ctx, meetinglink.FromRef(ref), &budget)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return calendarwindow.CalendarOccurrence{}, ErrCalendarOccurrenceNotFound
		}
		if errors.Is(err, ErrMeetingOccurrenceRequired) {
			return calendarwindow.CalendarOccurrence{}, fmt.Errorf("%w: %w", ErrInvalidActivityRequest, err)
		}
		return calendarwindow.CalendarOccurrence{}, err
	}
	rows, err := s.meetingEventRows(ctx, "e.message_id = ?", []any{key.ID}, &budget)
	if err != nil {
		return calendarwindow.CalendarOccurrence{}, err
	}
	if len(rows) == 0 {
		return calendarwindow.CalendarOccurrence{}, ErrCalendarOccurrenceNotFound
	}
	row := rows[0]
	var page calendarwindow.CalendarOccurrencePage
	identity := ref.Identity
	if identity == (calrecur.Identity{}) && row.Event.Original != nil {
		identity = *row.Event.Original
	}
	if row.Event.Kind == calendarwindow.SeriesKind && identity != (calrecur.Identity{}) {
		at, parseErr := meetingIdentityTime(identity)
		if parseErr != nil {
			return calendarwindow.CalendarOccurrence{}, fmt.Errorf("%w: invalid occurrence date", ErrInvalidActivityRequest)
		}
		page, err = s.meetingExpandWindow(ctx, rows, at.Add(-48*time.Hour), at.Add(48*time.Hour), &budget)
	} else if row.Event.Start != nil {
		page, err = s.meetingExpandWindow(ctx, rows, row.Event.Start.Add(-24*time.Hour), row.Event.Start.Add(24*time.Hour), &budget)
	} else if identity != (calrecur.Identity{}) {
		// Expand sparse recurring-event exceptions (such as cancellations with
		// originalStartTime and no start/end) together with their related master
		// so inherited occurrence bounds and metadata are populated.
		at, parseErr := meetingIdentityTime(identity)
		if parseErr != nil {
			return calendarwindow.CalendarOccurrence{}, fmt.Errorf("%w: invalid occurrence date", ErrInvalidActivityRequest)
		}
		page, err = s.meetingExpandWindow(ctx, rows, at.Add(-48*time.Hour), at.Add(48*time.Hour), &budget)
	} else if row.Event.End != nil {
		page, err = s.meetingExpandWindow(ctx, rows, row.Event.End.Add(-24*time.Hour), row.Event.End.Add(24*time.Hour), &budget)
	} else {
		page, err = s.calendarExpander().Expand(ctx, rows, time.Time{}, time.Time{}, false, &budget)
	}
	if err != nil {
		return calendarwindow.CalendarOccurrence{}, err
	}
	checkBounds := func(occ calendarwindow.CalendarOccurrence) (calendarwindow.CalendarOccurrence, error) {
		if occ.Start.IsZero() {
			reason := "calendar occurrence bounds are unavailable"
			for _, u := range page.Unexpandable {
				if u.MessageID == occ.MessageID && u.Reason != "" {
					reason = u.Reason
					break
				}
			}
			return calendarwindow.CalendarOccurrence{}, fmt.Errorf("%w: %s", ErrInvalidActivityRequest, reason)
		}
		return occ, nil
	}
	wantRef := key.Reference()
	for _, occ := range page.Occurrences {
		if occ.Ref == wantRef {
			return checkBounds(occ)
		}
		// Single events and exceptions already had their occurrence key validated
		// by meetingOccurrenceKey above, so matching by MessageID accepts valid
		// keyed single-event refs (evt:<id>@<key>) and exception refs.
		if row.Event.Kind != calendarwindow.SeriesKind && occ.MessageID == key.ID {
			return checkBounds(occ)
		}
	}
	return calendarwindow.CalendarOccurrence{}, ErrCalendarOccurrenceNotFound
}

// ResolveTimelineMeetingsContext resolves linked meeting transcript message IDs
// for all occurrences in one batched decision-graph lookup (no per-meeting N+1).
func (s *Store) ResolveTimelineMeetingsContext(ctx context.Context, occurrences []calendarwindow.CalendarOccurrence) (map[string][]int64, error) {
	if len(occurrences) == 0 {
		return map[string][]int64{}, nil
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.resolveTimelineMeetingsInSnapshot(ctx, occurrences)
}

func (s *Store) resolveTimelineMeetingsInSnapshot(ctx context.Context, occurrences []calendarwindow.CalendarOccurrence) (map[string][]int64, error) {
	out := make(map[string][]int64, len(occurrences))
	if len(occurrences) == 0 {
		return out, nil
	}

	budget := calrecur.RequestReadBudget
	seeds := make([]meetinglink.Endpoint, 0, len(occurrences))
	seedByRef := make(map[string]meetinglink.Endpoint, len(occurrences))
	for _, occ := range occurrences {
		if occ.Ref == "" {
			continue
		}
		parsed, err := meetinglink.Parse(occ.Ref)
		if err != nil {
			continue
		}
		seed, err := s.meetingOccurrenceKey(ctx, meetinglink.FromRef(parsed), &budget)
		if err != nil {
			continue
		}
		if _, dup := seedByRef[occ.Ref]; dup {
			continue
		}
		seedByRef[occ.Ref] = seed
		seeds = append(seeds, seed)
	}
	if len(seeds) == 0 {
		return out, nil
	}

	graph, err := s.loadMeetingDecisionGraph(ctx, seeds, &budget, false)
	if err != nil {
		return nil, err
	}
	for ref, seed := range seedByRef {
		record := graph.record(seed)
		if len(record.MessageIDs) == 0 {
			continue
		}
		ids := slices.Clone(record.MessageIDs)
		slices.Sort(ids)
		out[ref] = slices.Compact(ids)
	}
	return out, nil
}

// TimelineTranscriptQuery bounds one read of standalone meeting transcripts.
type TimelineTranscriptQuery struct {
	FromDate              string
	ToDate                string
	OccurredAfter         *time.Time
	OccurredAfterID       int64
	OccurredAfterOrEqual  bool
	OccurredBefore        *time.Time
	OccurredBeforeID      int64
	OccurredBeforeOrEqual bool
	ExcludeIDs            []int64
	Descending            bool
	Limit                 int
}

// TimelinePersonMeetingsPage returns capped person-linked meetings plus any
// unexpandable calendar series warnings and truncation signal.
type TimelinePersonMeetingsPage struct {
	Meetings     []TimelinePersonMeeting
	Unexpandable []calendarwindow.CalendarUnexpandable
	Truncated    bool
}

// ListTimelineTranscriptsContext returns bounded standalone meeting transcripts
// (activity_events with ref_kind = 'meeting' whose message_type is not
// calendar_event) within the optional local-date and timestamp bounds,
// respecting the caller's source scope.
func (s *Store) ListTimelineTranscriptsContext(
	ctx context.Context, q TimelineTranscriptQuery,
) ([]TimelinePersonMeeting, bool, error) {
	if q.Limit < 1 || q.Limit > maxTimelineBurstLimit {
		return nil, false, fmt.Errorf("%w: invalid transcript query limit", ErrInvalidActivityRequest)
	}
	if q.FromDate != "" && !IsValidLocalDate(q.FromDate) {
		return nil, false, fmt.Errorf("%w: invalid from date", ErrInvalidActivityRequest)
	}
	if q.ToDate != "" && !IsValidLocalDate(q.ToDate) {
		return nil, false, fmt.Errorf("%w: invalid to date", ErrInvalidActivityRequest)
	}

	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()

	where := []string{
		"ae.ref_kind = 'meeting'",
		"COALESCE(m.message_type, '') <> ?",
		FullActivityEventWhere("ae"),
	}
	args := []any{messageTypeCalendarEvent}
	if q.FromDate != "" && q.ToDate != "" {
		where = append(where, "ae.local_date BETWEEN ? AND ?")
		args = append(args, q.FromDate, q.ToDate)
	} else if q.FromDate != "" {
		where = append(where, "ae.local_date >= ?")
		args = append(args, q.FromDate)
	} else if q.ToDate != "" {
		where = append(where, "ae.local_date <= ?")
		args = append(args, q.ToDate)
	}
	if q.OccurredAfter != nil {
		after := q.OccurredAfter.UTC()
		switch {
		case q.OccurredAfterID > 0:
			where = append(where, "(ae.occurred_at > ? OR (ae.occurred_at = ? AND ae.message_id > ?))")
			args = append(args, after, after, q.OccurredAfterID)
		case q.OccurredAfterOrEqual:
			where = append(where, "ae.occurred_at >= ?")
			args = append(args, after)
		default:
			where = append(where, "ae.occurred_at > ?")
			args = append(args, after)
		}
	}
	if q.OccurredBefore != nil {
		before := q.OccurredBefore.UTC()
		switch {
		case q.OccurredBeforeID > 0:
			where = append(where, "(ae.occurred_at < ? OR (ae.occurred_at = ? AND ae.message_id < ?))")
			args = append(args, before, before, q.OccurredBeforeID)
		case q.OccurredBeforeOrEqual:
			where = append(where, "ae.occurred_at <= ?")
			args = append(args, before)
		default:
			where = append(where, "ae.occurred_at < ?")
			args = append(args, before)
		}
	}
	if len(q.ExcludeIDs) > 0 {
		where = append(where, "ae.message_id NOT IN ("+placeholders(len(q.ExcludeIDs))+")")
		for _, id := range q.ExcludeIDs {
			args = append(args, id)
		}
	}
	if scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id"); scope != "" {
		where = append(where, strings.TrimPrefix(scope, " AND "))
		args = append(args, scopeArgs...)
	}
	order := "ASC"
	if q.Descending {
		order = "DESC"
	}
	args = append(args, q.Limit+1)

	rows, err := s.meetingSQLReader(ctx).QueryContext(ctx, `
		SELECT ae.message_id, COALESCE(m.subject, ''), ae.occurred_at, ae.local_date
		FROM activity_events ae
		JOIN messages m ON m.id = ae.message_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY ae.occurred_at `+order+`, ae.message_id `+order+`
		LIMIT ?`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("list timeline transcripts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]TimelinePersonMeeting, 0, q.Limit)
	truncated := false
	for rows.Next() {
		var item TimelinePersonMeeting
		var occurred nullableTimestamp
		if scanErr := rows.Scan(&item.MessageID, &item.Subject, &occurred, &item.LocalDate); scanErr != nil {
			return nil, false, fmt.Errorf("scan timeline transcript: %w", scanErr)
		}
		if len(out) == q.Limit {
			truncated = true
			continue
		}
		item.OccurredAt = occurred.Time.UTC()
		out = append(out, item)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, false, rowsErr
	}
	return out, truncated, nil
}

// TimelinePersonMeetingQuery selects bounded calendar occurrences and
// standalone meeting transcripts for either a saved person (PersonID > 0)
// or an unbound participant (ParticipantID > 0).
type TimelinePersonMeetingQuery struct {
	PersonID      int64
	ParticipantID int64
	FromDate      string
	ToDate        string
	Location      *time.Location
	Now           time.Time
	Limit         int
}

// ListTimelinePersonMeetingsContext returns bounded person- or
// participant-linked calendar occurrences (including expanded recurring series
// and exceptions) and standalone meeting transcripts.
func (s *Store) ListTimelinePersonMeetingsContext(
	ctx context.Context, q TimelinePersonMeetingQuery,
) (TimelinePersonMeetingsPage, error) {
	result := TimelinePersonMeetingsPage{
		Meetings:     []TimelinePersonMeeting{},
		Unexpandable: []calendarwindow.CalendarUnexpandable{},
	}
	if (q.PersonID <= 0 && q.ParticipantID <= 0) || q.Limit < 1 || q.Limit > maxTimelineBurstLimit {
		return result, fmt.Errorf("%w: invalid person meeting query", ErrInvalidActivityRequest)
	}
	if q.FromDate != "" && !IsValidLocalDate(q.FromDate) {
		return result, fmt.Errorf("%w: invalid from date", ErrInvalidActivityRequest)
	}
	if q.ToDate != "" && !IsValidLocalDate(q.ToDate) {
		return result, fmt.Errorf("%w: invalid to date", ErrInvalidActivityRequest)
	}
	loc := q.Location
	if loc == nil {
		loc = time.UTC
	}
	now := q.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	fromDate, toDate, limit := q.FromDate, q.ToDate, q.Limit

	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return result, err
	}
	defer release()

	reader := s.meetingSQLReader(ctx)
	meetingSortTime := func(item TimelinePersonMeeting) time.Time {
		if item.Occurrence != nil && item.Occurrence.AllDay && item.Occurrence.StartDate != "" {
			if boundary, _, err := calrecur.CivilDateBoundary(item.Occurrence.StartDate, loc); err == nil {
				return boundary.UTC()
			}
		}
		return item.OccurredAt
	}
	sortPersonMeetings := func(items []TimelinePersonMeeting) {
		slices.SortStableFunc(items, func(a, b TimelinePersonMeeting) int {
			if c := meetingSortTime(b).Compare(meetingSortTime(a)); c != 0 {
				return c
			}
			aRef, bRef := "", ""
			if a.Occurrence != nil {
				aRef = a.Occurrence.Ref
			}
			if b.Occurrence != nil {
				bRef = b.Occurrence.Ref
			}
			if c := cmp.Compare(bRef, aRef); c != 0 {
				return c
			}
			return cmp.Compare(b.MessageID, a.MessageID)
		})
	}

	var memberPred string
	var memberArgs []any
	if q.PersonID > 0 {
		memberPred = "EXISTS (SELECT 1 FROM activity_event_persons aep WHERE aep.message_id = ae.message_id AND aep.person_id = ?)"
		memberArgs = []any{q.PersonID}
	} else {
		edges, err := s.loadComponentEdgesContext(ctx, func(ctx context.Context, query string, args ...any) (rowsScanner, error) {
			return reader.QueryContext(ctx, query, args...) //nolint:rowserrcheck // loadComponentEdgesContext checks rows.Err
		}, q.ParticipantID, q.ParticipantID)
		if err != nil {
			return result, err
		}
		memberPred, memberArgs = timelineParticipantPredicate(q.ParticipantID, edges)
	}

	// 1. Person/participant-linked calendar candidates.
	// When undated, include older completed recurring series and exceptions so
	// historical recurring meetings are not dropped behind the default 1-year
	// trailing window used for ongoing series.
	undated := fromDate == "" && toDate == ""
	expandFrom, expandTo := personCalendarExpansionWindow(fromDate, toDate, loc, now)
	lower := expandFrom.UTC().Add(-calendarwindow.CandidateMargin)
	upper := expandTo.UTC().Add(calendarwindow.CandidateMargin)

	var seriesCond string
	var seriesArgs []any
	var excPred string
	var excArgs []any
	if undated {
		seriesCond = "e.kind = ? AND COALESCE(e.status, '') <> ? AND (e.start_at IS NULL OR e.start_at < ? OR e.recurrence_json LIKE '%RDATE%')"
		seriesArgs = []any{calendarwindow.SeriesKind, calendarwindow.CancelledStatus, upper}
		excPred = "e.kind = ? AND COALESCE(e.status, '') <> ?"
		excArgs = []any{calendarwindow.ExceptionKind, calendarwindow.CancelledStatus}
	} else {
		seriesCond = "e.kind = ? AND COALESCE(e.status, '') <> ? AND (e.start_at IS NULL OR e.start_at < ? OR e.recurrence_json LIKE '%RDATE%') AND (e.recurrence_end_at IS NULL OR e.recurrence_end_at >= ?)"
		seriesArgs = []any{calendarwindow.SeriesKind, calendarwindow.CancelledStatus, upper, lower}
		excPred, excArgs = calendarExceptionWindow(s.dialect, lower, upper)
	}

	singleCond := "e.kind = ? AND COALESCE(e.status, '') <> ?"
	singleArgs := []any{calendarwindow.SingleKind, calendarwindow.CancelledStatus}
	if !undated {
		// Use interval overlap so multi-day single events starting before the
		// requested window are still selected.
		singleCond += " AND ((e.start_at < ? AND e.end_at >= ?) OR (e.start_at IS NULL OR e.end_at IS NULL))"
		singleArgs = append(singleArgs, upper, lower)
	}

	// Working locations are not meetings. Leave them out here so they cannot
	// fill the candidate cap.
	eventType := "m.metadata ->> 'event_type'"
	if s.dialect.DriverName() != postgresDriverName {
		eventType = "CASE WHEN json_valid(m.metadata) THEN m.metadata ->> 'event_type' END"
	}

	calWhere := []string{
		"ae.ref_kind = 'meeting'",
		"m.message_type = ?",
		"m.deleted_from_source_at IS NULL",
		"COALESCE(" + eventType + ", '') <> '" + calendarwindow.CalendarEventTypeWorkingLocation + "'",
		FullActivityEventWhere("ae"),
		memberPred,
		"((" + seriesCond + ") OR (" + excPred + ") OR (" + singleCond + "))",
	}
	calArgs := []any{messageTypeCalendarEvent}
	calArgs = append(calArgs, memberArgs...)
	calArgs = append(calArgs, seriesArgs...)
	calArgs = append(calArgs, excArgs...)
	calArgs = append(calArgs, singleArgs...)
	if scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id"); scope != "" {
		calWhere = append(calWhere, strings.TrimPrefix(scope, " AND "))
		calArgs = append(calArgs, scopeArgs...)
	}
	calArgs = append(calArgs, maxTimelineBurstLimit+1)

	calIDs := make([]int64, 0)
	personCalIDs := make(map[int64]bool)
	recurrenceEnds := make(map[int64]time.Time)
	if err := func() error {
		idRows, queryErr := reader.QueryContext(ctx, `
			SELECT ae.message_id, e.recurrence_end_at
			FROM activity_events ae
			JOIN messages m ON m.id = ae.message_id
			JOIN calendar_events e ON e.message_id = ae.message_id
			WHERE `+strings.Join(calWhere, " AND ")+`
			ORDER BY ae.occurred_at DESC, ae.message_id DESC
			LIMIT ?`, calArgs...)
		if queryErr != nil {
			return fmt.Errorf("list person calendar events: %w", queryErr)
		}
		defer func() { _ = idRows.Close() }()
		for idRows.Next() {
			var id int64
			var recEnd nullableTimestamp
			if scanErr := idRows.Scan(&id, &recEnd); scanErr != nil {
				return fmt.Errorf("scan person calendar event: %w", scanErr)
			}
			if len(calIDs) == maxTimelineBurstLimit {
				result.Truncated = true
				continue
			}
			if !personCalIDs[id] {
				personCalIDs[id] = true
				calIDs = append(calIDs, id)
			}
			if recEnd.Valid {
				recurrenceEnds[id] = recEnd.Time.UTC()
			}
		}
		return idRows.Err()
	}(); err != nil {
		return result, err
	}

	calItems := make([]TimelinePersonMeeting, 0, limit+1)
	if len(calIDs) > 0 {
		budget := calrecur.RequestReadBudget
		inArgs := make([]any, 0, len(calIDs))
		for _, id := range calIDs {
			inArgs = append(inArgs, id)
		}
		seedRows, err := s.meetingEventRows(ctx, "e.message_id IN ("+placeholders(len(calIDs))+")", inArgs, &budget)
		if err != nil {
			return result, err
		}
		page := calendarwindow.CalendarOccurrencePage{
			Occurrences:  []calendarwindow.CalendarOccurrence{},
			Unexpandable: []calendarwindow.CalendarUnexpandable{},
		}
		expandSeedBatch := func(batch []calendarwindow.Row, from, to time.Time) error {
			if len(batch) == 0 {
				return nil
			}
			if undated {
				for _, row := range batch {
					if row.Event.Kind != calendarwindow.SeriesKind {
						continue
					}
					end, known := recurrenceEnds[row.MessageID]
					if !known {
						result.Truncated = true
						break
					}
					omitted, err := s.seriesOutsideWindow(ctx, row, from, to, end, &budget)
					if err != nil {
						return err
					}
					if omitted {
						result.Truncated = true
						break
					}
				}
			}
			relatedRows, err := s.meetingRelatedRows(ctx, batch, from, to, &budget)
			if err != nil {
				return err
			}
			sub, err := s.calendarExpander().Expand(ctx, relatedRows, from, to, false, &budget)
			if err != nil {
				return err
			}
			page.Occurrences = append(page.Occurrences, sub.Occurrences...)
			page.Unexpandable = append(page.Unexpandable, sub.Unexpandable...)
			return nil
		}
		if !undated {
			if err := expandSeedBatch(seedRows, expandFrom, expandTo); err != nil {
				return result, err
			}
		} else {
			type seriesKey struct {
				source int64
				id     string
			}
			olderSeriesKeys := make(map[seriesKey]bool)
			var olderSeries, olderExceptions, recentSeeds []calendarwindow.Row
			for _, row := range seedRows {
				if row.Event.Kind == calendarwindow.SeriesKind {
					if recEnd, ok := recurrenceEnds[row.MessageID]; ok && recEnd.Before(expandFrom) {
						olderSeries = append(olderSeries, row)
						if row.Event.ProviderEventID != "" {
							olderSeriesKeys[seriesKey{row.SourceID, row.Event.ProviderEventID}] = true
						}
					}
				}
			}
			for _, row := range seedRows {
				if row.Event.Kind == calendarwindow.SeriesKind {
					if recEnd, ok := recurrenceEnds[row.MessageID]; ok && recEnd.Before(expandFrom) {
						continue
					}
				}
				if row.Event.Kind == calendarwindow.ExceptionKind {
					if olderSeriesKeys[seriesKey{row.SourceID, row.Event.SeriesProviderID}] {
						continue
					}
					var at time.Time
					if row.Event.Start != nil {
						at = row.Event.Start.UTC()
					} else if row.Event.Original != nil {
						if parsed, err := meetingIdentityTime(*row.Event.Original); err == nil {
							at = parsed.UTC()
						}
					}
					if !at.IsZero() && at.Before(expandFrom) {
						olderExceptions = append(olderExceptions, row)
						continue
					}
				}
				recentSeeds = append(recentSeeds, row)
			}
			if err := expandSeedBatch(recentSeeds, expandFrom, expandTo); err != nil {
				return result, err
			}
			slices.SortStableFunc(olderSeries, func(a, b calendarwindow.Row) int {
				if c := recurrenceEnds[b.MessageID].Compare(recurrenceEnds[a.MessageID]); c != 0 {
					return c
				}
				return cmp.Compare(b.MessageID, a.MessageID)
			})
			for _, row := range olderSeries {
				recEnd := recurrenceEnds[row.MessageID]
				sTo := recEnd.Add(24 * time.Hour)
				if sTo.After(expandTo) {
					sTo = expandTo
				}
				sFrom := recEnd.AddDate(-1, 0, 0)
				if row.Event.Start != nil {
					startBound := row.Event.Start.UTC().Add(-24 * time.Hour)
					if startBound.After(sFrom) {
						sFrom = startBound
					}
				}
				if err := expandSeedBatch([]calendarwindow.Row{row}, sFrom, sTo); err != nil {
					return result, err
				}
			}
			for _, row := range olderExceptions {
				var at time.Time
				if row.Event.Start != nil {
					at = row.Event.Start.UTC()
				} else if row.Event.Original != nil {
					if parsed, err := meetingIdentityTime(*row.Event.Original); err == nil {
						at = parsed.UTC()
					}
				}
				if at.IsZero() {
					continue
				}
				if err := expandSeedBatch([]calendarwindow.Row{row}, at.Add(-48*time.Hour), at.Add(48*time.Hour)); err != nil {
					return result, err
				}
			}
		}
		result.Unexpandable = append(result.Unexpandable, page.Unexpandable...)

		// Verify person/participant membership for any reloaded rows (masters or
		// exceptions) that were pulled in by meetingRelatedRows outside the
		// initial candidate cap.
		extraIDs := make([]int64, 0)
		seenExtra := make(map[int64]bool)
		for _, occ := range page.Occurrences {
			if personCalIDs[occ.MessageID] || seenExtra[occ.MessageID] {
				continue
			}
			seenExtra[occ.MessageID] = true
			extraIDs = append(extraIDs, occ.MessageID)
		}
		if len(extraIDs) > 0 {
			if err := func() error {
				var checkQuery string
				var checkArgs []any
				if q.PersonID > 0 {
					checkQuery = `SELECT message_id FROM activity_event_persons WHERE person_id = ? AND message_id IN (` + placeholders(len(extraIDs)) + `)`
					checkArgs = make([]any, 0, 1+len(extraIDs))
					checkArgs = append(checkArgs, q.PersonID)
					for _, id := range extraIDs {
						checkArgs = append(checkArgs, id)
					}
				} else {
					checkQuery = `SELECT ae.message_id FROM activity_events ae WHERE ` + FullActivityEventWhere("ae") + ` AND ae.message_id IN (` + placeholders(len(extraIDs)) + `) AND ` + memberPred
					checkArgs = make([]any, 0, len(extraIDs)+len(memberArgs))
					for _, id := range extraIDs {
						checkArgs = append(checkArgs, id)
					}
					checkArgs = append(checkArgs, memberArgs...)
				}
				rows, queryErr := reader.QueryContext(ctx, checkQuery, checkArgs...)
				if queryErr != nil {
					return fmt.Errorf("check person calendar membership: %w", queryErr)
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var id int64
					if scanErr := rows.Scan(&id); scanErr != nil {
						return fmt.Errorf("scan person calendar membership: %w", scanErr)
					}
					personCalIDs[id] = true
				}
				return rows.Err()
			}(); err != nil {
				return result, err
			}
		}

		seenRefs := make(map[string]bool, len(page.Occurrences))
		for _, occ := range page.Occurrences {
			if strings.EqualFold(occ.Status, calendarwindow.CancelledStatus) || occ.DeletedFromSource {
				continue
			}
			if !personCalIDs[occ.MessageID] {
				continue
			}
			occFirst, occLast := calendarOccurrenceDateBounds(occ, loc)
			if fromDate != "" && occLast < fromDate {
				continue
			}
			if toDate != "" && occFirst > toDate {
				continue
			}
			refKey := occ.Ref
			if refKey == "" {
				refKey = fmt.Sprintf("evt:%d@%s", occ.MessageID, occ.Start.UTC().Format(time.RFC3339))
			}
			if seenRefs[refKey] {
				continue
			}
			seenRefs[refKey] = true
			occCopy := occ
			calItems = append(calItems, TimelinePersonMeeting{
				Occurrence: &occCopy,
				MessageID:  occ.MessageID,
				Subject:    occ.Subject,
				OccurredAt: occ.Start.UTC(),
				LocalDate:  occFirst,
			})
		}
	}

	sortPersonMeetings(calItems)
	if len(calItems) > limit {
		result.Truncated = true
		calItems = calItems[:limit]
	}

	// 2. Resolve linked transcripts for the retained calendar occurrences before
	// querying standalone transcripts so linked transcripts never consume
	// separate meeting slots.
	linkedTranscriptIDs := make([]int64, 0)
	linkedSeen := make(map[int64]bool)
	if len(calItems) > 0 {
		occs := make([]calendarwindow.CalendarOccurrence, len(calItems))
		for i, item := range calItems {
			occs[i] = *item.Occurrence
		}
		linkedByRef, err := s.resolveTimelineMeetingsInSnapshot(ctx, occs)
		if err != nil {
			return result, err
		}
		for i := range calItems {
			ids := linkedByRef[calItems[i].Occurrence.Ref]
			if len(ids) == 0 {
				continue
			}
			calItems[i].LinkedTranscriptIDs = ids
			for _, id := range ids {
				if !linkedSeen[id] {
					linkedSeen[id] = true
					linkedTranscriptIDs = append(linkedTranscriptIDs, id)
				}
			}
		}
	}

	// 3. Standalone meeting transcripts linked to the person or participant,
	// excluding any transcript already linked to a retained calendar occurrence.
	trWhere := []string{
		"ae.ref_kind = 'meeting'",
		"COALESCE(m.message_type, '') <> ?",
		FullActivityEventWhere("ae"),
		memberPred,
	}
	trArgs := []any{messageTypeCalendarEvent}
	trArgs = append(trArgs, memberArgs...)
	if fromDate != "" && toDate != "" {
		trWhere = append(trWhere, "ae.local_date BETWEEN ? AND ?")
		trArgs = append(trArgs, fromDate, toDate)
	} else if fromDate != "" {
		trWhere = append(trWhere, "ae.local_date >= ?")
		trArgs = append(trArgs, fromDate)
	} else if toDate != "" {
		trWhere = append(trWhere, "ae.local_date <= ?")
		trArgs = append(trArgs, toDate)
	}
	if len(linkedTranscriptIDs) > 0 {
		trWhere = append(trWhere, "ae.message_id NOT IN ("+placeholders(len(linkedTranscriptIDs))+")")
		for _, id := range linkedTranscriptIDs {
			trArgs = append(trArgs, id)
		}
	}
	if scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id"); scope != "" {
		trWhere = append(trWhere, strings.TrimPrefix(scope, " AND "))
		trArgs = append(trArgs, scopeArgs...)
	}
	trArgs = append(trArgs, limit+1)

	merged := make([]TimelinePersonMeeting, 0, len(calItems)+limit)
	merged = append(merged, calItems...)
	if err := func() error {
		trRows, queryErr := reader.QueryContext(ctx, `
			SELECT ae.message_id, COALESCE(m.subject, ''), ae.occurred_at, ae.local_date
			FROM activity_events ae
			JOIN messages m ON m.id = ae.message_id
			WHERE `+strings.Join(trWhere, " AND ")+`
			ORDER BY ae.occurred_at DESC, ae.message_id DESC
			LIMIT ?`, trArgs...)
		if queryErr != nil {
			return fmt.Errorf("list person transcripts: %w", queryErr)
		}
		defer func() { _ = trRows.Close() }()
		trCount := 0
		for trRows.Next() {
			var item TimelinePersonMeeting
			var occurred nullableTimestamp
			if scanErr := trRows.Scan(&item.MessageID, &item.Subject, &occurred, &item.LocalDate); scanErr != nil {
				return fmt.Errorf("scan person transcript: %w", scanErr)
			}
			if trCount == limit {
				result.Truncated = true
				continue
			}
			trCount++
			item.OccurredAt = occurred.Time.UTC()
			merged = append(merged, item)
		}
		return trRows.Err()
	}(); err != nil {
		return result, err
	}

	sortPersonMeetings(merged)
	if len(merged) > limit {
		result.Truncated = true
		merged = merged[:limit]
	}
	result.Meetings = merged
	return result, nil
}

// calendarOccurrenceDateBounds returns the inclusive [first, last] local dates
// occupied by occ, honoring exclusive all-day EndDate and half-open timed [Start, End).
func calendarOccurrenceDateBounds(occ calendarwindow.CalendarOccurrence, loc *time.Location) (string, string) {
	if occ.AllDay {
		first := occ.StartDate
		if first == "" {
			first = occ.Start.In(loc).Format(time.DateOnly)
		}
		last := first
		if occ.EndDate != "" && occ.EndDate > first {
			if endParsed, err := time.Parse(time.DateOnly, occ.EndDate); err == nil {
				last = endParsed.AddDate(0, 0, -1).Format(time.DateOnly)
			}
		}
		return first, last
	}
	first := occ.Start.In(loc).Format(time.DateOnly)
	last := first
	if !occ.End.IsZero() && occ.End.After(occ.Start) {
		last = occ.End.Add(-time.Nanosecond).In(loc).Format(time.DateOnly)
	}
	return first, last
}

func personCalendarExpansionWindow(fromDate, toDate string, loc *time.Location, now time.Time) (time.Time, time.Time) {
	if fromDate != "" && toDate != "" {
		startDay, _ := time.ParseInLocation(time.DateOnly, fromDate, loc)
		endDay, _ := time.ParseInLocation(time.DateOnly, toDate, loc)
		return startDay.Add(-24 * time.Hour).UTC(), endDay.AddDate(0, 0, 1).Add(24 * time.Hour).UTC()
	}
	if fromDate != "" {
		startDay, _ := time.ParseInLocation(time.DateOnly, fromDate, loc)
		end := now.AddDate(0, 0, 30)
		if !end.After(startDay) {
			end = startDay.AddDate(1, 0, 0)
		}
		return startDay.Add(-24 * time.Hour).UTC(), end.UTC()
	}
	if toDate != "" {
		endDay, _ := time.ParseInLocation(time.DateOnly, toDate, loc)
		return endDay.AddDate(-1, 0, 0).UTC(), endDay.AddDate(0, 0, 1).Add(24 * time.Hour).UTC()
	}
	return now.AddDate(-1, 0, 0).UTC(), now.AddDate(0, 0, 30).UTC()
}

func (s *Store) seriesOutsideWindow(ctx context.Context, row calendarwindow.Row, from, to, end time.Time, budget *int) (bool, error) {
	set, duration, _, err := calendarwindow.PrepareRecurrence(row.Event)
	if err != nil {
		return false, nil //nolint:nilerr // Expansion reports unsupported series separately from window truncation.
	}
	// Ignore originals of cancelled dates and meetings moved into the window.
	if row.Event.ProviderEventID != "" {
		edits, err := s.meetingEventRows(ctx, `m.source_id = ? AND e.series_provider_id = ? AND e.kind = ? AND (e.status = ? OR (e.start_at >= ? AND e.start_at < ?))`,
			[]any{row.SourceID, row.Event.ProviderEventID, calendarwindow.ExceptionKind, calendarwindow.CancelledStatus, from, to}, budget)
		if err != nil {
			return false, err
		}
		for _, ex := range edits {
			if original := ex.Event.Original; original != nil && original.AllDay == set.AllDay {
				set.ExDates = append(set.ExDates, *original)
			}
		}
	}
	found, used, err := calrecur.HasStartOutside(ctx, set, from.Add(-duration), to, end, min(*budget, calrecur.SeriesReadBudget))
	*budget -= used
	return found || err != nil, nil
}
