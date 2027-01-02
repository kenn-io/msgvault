package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/store/activityrecord"
)

type personRecurringCalendarLink struct {
	messageID       int64
	localDate       string
	isDirect        bool
	recurrenceEndAt *time.Time
}

func (s *Store) listPersonRecurringCalendarLinksTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
) ([]personRecurringCalendarLink, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT aep.message_id,
		       aep.local_date,
		       CASE WHEN aep.evidence = 'direct' THEN 1 ELSE 0 END AS is_direct,
		       ce.recurrence_end_at
		FROM activity_event_persons aep
		JOIN calendar_events ce ON ce.message_id = aep.message_id
		WHERE aep.person_id = ?
		  AND ce.kind IN (?, ?)
		  AND `+FullActivityEventWhere("aep")+`
		ORDER BY aep.message_id`,
		personID, calendarwindow.SeriesKind, calendarwindow.ExceptionKind,
	)
	if err != nil {
		return nil, fmt.Errorf("list person recurring calendar links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var links []personRecurringCalendarLink
	for rows.Next() {
		var link personRecurringCalendarLink
		var isDirect int
		var recEnd nullableTimestamp
		if scanErr := rows.Scan(&link.messageID, &link.localDate, &isDirect, &recEnd); scanErr != nil {
			return nil, fmt.Errorf("scan person recurring calendar link: %w", scanErr)
		}
		link.isDirect = isDirect != 0
		if recEnd.Valid {
			t := recEnd.Time.UTC()
			link.recurrenceEndAt = &t
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person recurring calendar links: %w", err)
	}
	return links, nil
}

func (s *Store) listPersonNonRecurringDaysTx(
	ctx context.Context,
	tx *loggedTx,
	request PersonDaysRequest,
) (map[string]PersonDay, error) {
	eventWhere := []string{
		"aep.person_id = ?",
		FullActivityEventWhere("aep"),
		`NOT EXISTS (
			SELECT 1
			FROM calendar_events ce
			WHERE ce.message_id = aep.message_id
			  AND ce.kind IN (?, ?)
		)`,
	}
	eventArgs := []any{request.PersonID, calendarwindow.SeriesKind, calendarwindow.ExceptionKind}
	entryWhere := []string{"target.person_id = ?"}
	entryArgs := []any{request.PersonID}
	if request.From != "" {
		eventWhere = append(eventWhere, "aep.local_date >= ?")
		eventArgs = append(eventArgs, request.From)
		entryWhere = append(entryWhere, "e.local_date >= ?")
		entryArgs = append(entryArgs, request.From)
	}
	if request.To != "" {
		eventWhere = append(eventWhere, "aep.local_date <= ?")
		eventArgs = append(eventArgs, request.To)
		entryWhere = append(entryWhere, "e.local_date <= ?")
		entryArgs = append(entryArgs, request.To)
	}

	query := `
		WITH event_links AS (
			SELECT aep.local_date, aep.message_id,
			       MAX(CASE WHEN aep.evidence = 'direct' THEN 1 ELSE 0 END) AS is_direct
			FROM activity_event_persons aep
			WHERE ` + strings.Join(eventWhere, " AND ") + `
			GROUP BY aep.local_date, aep.message_id
		),
		event_days AS (
			SELECT local_date,
			       COUNT(*) AS event_count,
			       SUM(is_direct) AS direct_count
			FROM event_links
			GROUP BY local_date
		),
		entry_days AS (
			SELECT e.local_date, COUNT(*) AS entry_count
			FROM daily_note_entries e
			JOIN daily_note_entry_persons target ON target.entry_id = e.id
			WHERE ` + strings.Join(entryWhere, " AND ") + `
			GROUP BY e.local_date
		),
		days AS (
			SELECT local_date FROM event_days
			UNION
			SELECT local_date FROM entry_days
		)
		SELECT d.local_date,
		       COALESCE(ed.event_count, 0) AS event_count,
		       COALESCE(ed.direct_count, 0) AS direct_count,
		       COALESCE(nd.entry_count, 0) AS entry_count
		FROM days d
		LEFT JOIN event_days ed ON ed.local_date = d.local_date
		LEFT JOIN entry_days nd ON nd.local_date = d.local_date`
	args := make([]any, 0, len(eventArgs)+len(entryArgs))
	args = append(args, eventArgs...)
	args = append(args, entryArgs...)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list person non-recurring days: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byDate := make(map[string]PersonDay)
	for rows.Next() {
		var day PersonDay
		if scanErr := rows.Scan(&day.LocalDate, &day.EventCount, &day.DirectCount, &day.EntryCount); scanErr != nil {
			return nil, fmt.Errorf("scan person non-recurring day: %w", scanErr)
		}
		byDate[day.LocalDate] = day
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person non-recurring days: %w", err)
	}
	return byDate, nil
}

func (s *Store) activitySpineLocationTx(ctx context.Context, tx *loggedTx) (*time.Location, error) {
	transition, err := activityrecord.ReadTimezoneTransition(ctx, tx)
	if err != nil {
		return nil, err
	}
	if transition.Target == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(transition.Target)
	if err != nil {
		return nil, fmt.Errorf("load activity spine timezone %q: %w", transition.Target, err)
	}
	return loc, nil
}

func (s *Store) mergePersonRecurringCalendarDays(
	ctx context.Context,
	tx *loggedTx,
	request PersonDaysRequest,
	links []personRecurringCalendarLink,
	byDate map[string]PersonDay,
) error {
	loc, err := s.activitySpineLocationTx(ctx, tx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()

	linkByID := make(map[int64]personRecurringCalendarLink, len(links))
	calIDs := make([]int64, 0, len(links))
	for _, link := range links {
		linkByID[link.messageID] = link
		calIDs = append(calIDs, link.messageID)
	}

	budget := calrecur.RequestReadBudget
	seedRows := make([]calendarwindow.Row, 0, len(calIDs))
	for start := 0; start < len(calIDs); start += activityrecord.CandidateIDChunk {
		chunk := calIDs[start:min(start+activityrecord.CandidateIDChunk, len(calIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, loadErr := s.meetingEventRows(ctx, "e.message_id IN ("+placeholders(len(chunk))+")", args, &budget)
		if loadErr != nil {
			return loadErr
		}
		seedRows = append(seedRows, rows...)
	}
	if len(seedRows) == 0 {
		return nil
	}

	rowByID := make(map[int64]calendarwindow.Row, len(seedRows))
	for _, row := range seedRows {
		rowByID[row.MessageID] = row
	}

	var occurrences []calendarwindow.CalendarOccurrence
	var unexpandable []calendarwindow.CalendarUnexpandable

	if request.From != "" && request.To != "" {
		expandFrom, expandTo := personCalendarExpansionWindow(request.From, request.To, loc, now)
		relatedRows, loadErr := s.meetingRelatedRows(ctx, seedRows, expandFrom, expandTo, &budget)
		if loadErr != nil {
			return loadErr
		}
		sub, expandErr := s.calendarExpander().Expand(ctx, relatedRows, expandFrom, expandTo, false, &budget)
		if expandErr != nil {
			return expandErr
		}
		occurrences = append(occurrences, sub.Occurrences...)
		unexpandable = append(unexpandable, sub.Unexpandable...)
	} else {
		type seriesGroupKey struct {
			sourceID int64
			id       string
			orphanID int64
		}
		groupOrder := make([]seriesGroupKey, 0, len(seedRows))
		groups := make(map[seriesGroupKey][]calendarwindow.Row, len(seedRows))
		for _, row := range seedRows {
			groupID := row.Event.ProviderEventID
			if row.Event.Kind == calendarwindow.ExceptionKind {
				groupID = row.Event.SeriesProviderID
			}
			key := seriesGroupKey{sourceID: row.SourceID, id: groupID}
			if groupID == "" {
				key.orphanID = row.MessageID
			}
			if _, exists := groups[key]; !exists {
				groupOrder = append(groupOrder, key)
			}
			groups[key] = append(groups[key], row)
		}

		for _, key := range groupOrder {
			groupSeeds := groups[key]
			groupRows := groupSeeds
			if key.id != "" {
				related, loadErr := s.meetingEventRows(
					ctx,
					`m.source_id = ? AND (e.provider_event_id = ? OR e.series_provider_id = ?)`,
					[]any{key.sourceID, key.id, key.id},
					&budget,
				)
				if loadErr != nil {
					return loadErr
				}
				all := make(map[int64]calendarwindow.Row, len(groupSeeds)+len(related))
				for _, row := range groupSeeds {
					all[row.MessageID] = row
				}
				for _, row := range related {
					all[row.MessageID] = row
				}
				groupRows = make([]calendarwindow.Row, 0, len(all))
				for _, row := range all {
					groupRows = append(groupRows, row)
				}
				slices.SortFunc(groupRows, func(a, b calendarwindow.Row) int {
					return cmp.Compare(a.MessageID, b.MessageID)
				})
			}

			sFrom, sTo, ok := personDaysSeriesWindow(groupRows, linkByID, request.From, request.To, loc, now)
			if !ok {
				continue
			}
			sub, expandErr := s.calendarExpander().Expand(ctx, groupRows, sFrom, sTo, false, &budget)
			if expandErr != nil {
				return expandErr
			}
			occurrences = append(occurrences, sub.Occurrences...)
			unexpandable = append(unexpandable, sub.Unexpandable...)
		}
	}

	seenRefs := make(map[string]bool, len(occurrences))
	producedByID := make(map[int64]bool, len(links))
	for _, occ := range occurrences {
		producedByID[occ.MessageID] = true
		if occ.SeriesMessageID != 0 {
			producedByID[occ.SeriesMessageID] = true
		}
		if strings.EqualFold(occ.Status, calendarwindow.CancelledStatus) || occ.DeletedFromSource || occ.Start.IsZero() {
			continue
		}
		link, ok := linkByID[occ.MessageID]
		if !ok {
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

		localDate, _ := calendarOccurrenceDateBounds(occ, loc)
		if request.From != "" && localDate < request.From {
			continue
		}
		if request.To != "" && localDate > request.To {
			continue
		}
		day := byDate[localDate]
		day.LocalDate = localDate
		day.EventCount++
		if link.isDirect {
			day.DirectCount++
		}
		byDate[localDate] = day
	}

	for _, u := range unexpandable {
		if producedByID[u.MessageID] {
			continue
		}
		link, ok := linkByID[u.MessageID]
		if !ok {
			continue
		}
		if row, exists := rowByID[u.MessageID]; exists {
			if strings.EqualFold(row.Event.Status, calendarwindow.CancelledStatus) || row.DeletedFromSource {
				continue
			}
		}
		if request.From != "" && link.localDate < request.From {
			continue
		}
		if request.To != "" && link.localDate > request.To {
			continue
		}
		producedByID[u.MessageID] = true
		day := byDate[link.localDate]
		day.LocalDate = link.localDate
		day.EventCount++
		if link.isDirect {
			day.DirectCount++
		}
		byDate[link.localDate] = day
	}

	return nil
}

func personDaysSeriesWindow(
	groupRows []calendarwindow.Row,
	linkByID map[int64]personRecurringCalendarLink,
	fromDate, toDate string,
	loc *time.Location,
	now time.Time,
) (time.Time, time.Time, bool) {
	var minStart, maxEnd time.Time
	hasMaster := false
	hasUnboundedMaster := false

	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		u := t.UTC()
		if minStart.IsZero() || u.Before(minStart) {
			minStart = u
		}
		if maxEnd.IsZero() || u.After(maxEnd) {
			maxEnd = u
		}
	}

	for _, row := range groupRows {
		if row.Event.Start != nil {
			consider(*row.Event.Start)
		} else if row.Event.StartDate != "" {
			if d, err := time.ParseInLocation(time.DateOnly, row.Event.StartDate, loc); err == nil {
				consider(d)
			}
		}
		if row.Event.End != nil {
			consider(*row.Event.End)
		} else if row.Event.EndDate != "" {
			if d, err := time.ParseInLocation(time.DateOnly, row.Event.EndDate, loc); err == nil {
				consider(d)
			}
		}
		if row.Event.Original != nil {
			if at, err := meetingIdentityTime(*row.Event.Original); err == nil {
				consider(at)
			}
		}
		if row.Event.Kind == calendarwindow.SeriesKind {
			if link, ok := linkByID[row.MessageID]; ok {
				hasMaster = true
				if link.recurrenceEndAt != nil {
					consider(*link.recurrenceEndAt)
				} else {
					hasUnboundedMaster = true
				}
				if set, _, _, err := calendarwindow.PrepareRecurrence(row.Event); err == nil {
					for _, rdate := range set.RDates {
						if at, err := meetingIdentityTime(rdate); err == nil {
							consider(at)
						}
					}
				}
			}
		}
	}

	var sFrom, sTo time.Time
	if fromDate != "" {
		startDay, _ := time.ParseInLocation(time.DateOnly, fromDate, loc)
		sFrom = startDay.Add(-24 * time.Hour).UTC()
	} else if !minStart.IsZero() {
		sFrom = minStart.Add(-48 * time.Hour)
	} else {
		sFrom = now.AddDate(-1, 0, 0).UTC()
	}

	if toDate != "" {
		endDay, _ := time.ParseInLocation(time.DateOnly, toDate, loc)
		sTo = endDay.AddDate(0, 0, 1).Add(24 * time.Hour).UTC()
	} else if hasMaster && hasUnboundedMaster {
		sTo = now.AddDate(0, 0, 30).UTC()
		if !minStart.IsZero() {
			if future := minStart.AddDate(1, 0, 0); future.After(sTo) {
				sTo = future
			}
		}
		if !maxEnd.IsZero() && maxEnd.Add(48*time.Hour).After(sTo) {
			sTo = maxEnd.Add(48 * time.Hour)
		}
	} else if !maxEnd.IsZero() {
		sTo = maxEnd.Add(48 * time.Hour)
	} else {
		sTo = now.AddDate(0, 0, 30).UTC()
	}

	if sFrom.After(sTo) {
		return time.Time{}, time.Time{}, false
	}
	return sFrom, sTo, true
}

func paginatePersonDaysMap(byDate map[string]PersonDay, limit, offset int) ([]PersonDay, int64) {
	all := make([]PersonDay, 0, len(byDate))
	for _, day := range byDate {
		all = append(all, day)
	}
	slices.SortFunc(all, func(a, b PersonDay) int {
		return strings.Compare(b.LocalDate, a.LocalDate)
	})
	total := int64(len(all))
	if offset >= len(all) {
		return []PersonDay{}, total
	}
	end := min(offset+limit, len(all))
	return all[offset:end], total
}
