package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/store/activityrecord"
)

type personRecurringCalendarLink struct {
	ref             ActivityRef
	recurrenceEndAt *time.Time
}

func (s *Store) listPersonRecurringCalendarLinksTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
) ([]personRecurringCalendarLink, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH links AS (
			SELECT aep.message_id,
			       MIN(aep.role) AS role,
			       CASE WHEN MAX(CASE WHEN aep.evidence = 'direct' THEN 1 ELSE 0 END) = 1
			            THEN 'direct' ELSE 'co_presence' END AS evidence
			FROM activity_event_persons aep
			JOIN calendar_events ce ON ce.message_id = aep.message_id
			WHERE aep.person_id = ?
			  AND ce.kind IN (?, ?)
			  AND `+FullActivityEventWhere("aep")+`
			GROUP BY aep.message_id
		)
		SELECT `+activityRefEventColumns+`, links.role, links.evidence, ce.recurrence_end_at
		FROM links
		JOIN activity_events ae ON ae.message_id = links.message_id
		JOIN calendar_events ce ON ce.message_id = links.message_id
		ORDER BY ae.message_id`,
		personID, calendarwindow.SeriesKind, calendarwindow.ExceptionKind,
	)
	if err != nil {
		return nil, fmt.Errorf("list person recurring calendar links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var links []personRecurringCalendarLink
	for rows.Next() {
		var recEnd nullableTimestamp
		ref, present, scanErr := scanActivityRefRow(rows, nil, &recEnd)
		if scanErr != nil {
			return nil, fmt.Errorf("scan person recurring calendar link: %w", scanErr)
		}
		if !present {
			continue
		}
		link := personRecurringCalendarLink{ref: ref}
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

func (s *Store) listPersonDayNonRecurringActivityTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	localDate string,
) ([]ActivityRef, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH links AS (
			SELECT aep.message_id,
			       MIN(aep.role) AS role,
			       CASE WHEN MAX(CASE WHEN aep.evidence = 'direct' THEN 1 ELSE 0 END) = 1
			            THEN 'direct' ELSE 'co_presence' END AS evidence
			FROM activity_event_persons aep
			WHERE aep.person_id = ?
			  AND aep.local_date = ?
			  AND `+FullActivityEventWhere("aep")+`
			  AND NOT EXISTS (
				SELECT 1
				FROM calendar_events ce
				WHERE ce.message_id = aep.message_id
				  AND ce.kind IN (?, ?)
			  )
			GROUP BY aep.message_id
		)
		SELECT `+activityRefEventColumns+`, links.role, links.evidence
		FROM links
		JOIN activity_events ae ON ae.message_id = links.message_id
		ORDER BY ae.occurred_at DESC, ae.message_id DESC`,
		personID, localDate, calendarwindow.SeriesKind, calendarwindow.ExceptionKind,
	)
	if err != nil {
		return nil, fmt.Errorf("list person day non-recurring activity: %w", err)
	}
	defer func() { _ = rows.Close() }()

	refs := make([]ActivityRef, 0)
	for rows.Next() {
		ref, present, scanErr := scanActivityRefRow(rows, nil)
		if scanErr != nil {
			return nil, scanErr
		}
		if present {
			refs = append(refs, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person day non-recurring activity: %w", err)
	}
	return refs, nil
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
	refs, err := s.expandPersonRecurringCalendarActivityTx(ctx, tx, links, request.From, request.To)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		day := byDate[ref.LocalDate]
		day.LocalDate = ref.LocalDate
		day.EventCount++
		if ref.Evidence == activityrecord.EvidenceDirect {
			day.DirectCount++
		}
		byDate[ref.LocalDate] = day
	}
	return nil
}

func (s *Store) expandPersonRecurringCalendarActivityTx(
	ctx context.Context,
	tx *loggedTx,
	links []personRecurringCalendarLink,
	fromDate string,
	toDate string,
) ([]ActivityRef, error) {
	loc, err := s.activitySpineLocationTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	linkByID := make(map[int64]personRecurringCalendarLink, len(links))
	calIDs := make([]int64, 0, len(links))
	for _, link := range links {
		linkByID[link.ref.MessageID] = link
		calIDs = append(calIDs, link.ref.MessageID)
	}

	rowBudget := calrecur.RequestReadBudget
	seedRows := make([]calendarwindow.Row, 0, len(calIDs))
	for start := 0; start < len(calIDs); start += activityrecord.CandidateIDChunk {
		chunk := calIDs[start:min(start+activityrecord.CandidateIDChunk, len(calIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, loadErr := s.meetingEventRows(ctx, "e.message_id IN ("+placeholders(len(chunk))+")", args, &rowBudget)
		if loadErr != nil {
			return nil, loadErr
		}
		seedRows = append(seedRows, rows...)
	}
	if len(seedRows) == 0 {
		return nil, nil
	}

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

	expandBudget := calrecur.RequestReadBudget
	seenRefs := make(map[string]bool)
	var result []ActivityRef

	for _, key := range groupOrder {
		groupSeeds := groups[key]
		groupRows := groupSeeds

		var sFrom, sTo time.Time
		var maxReturnedDate string
		var ok bool

		if fromDate != "" && toDate != "" {
			sFrom, sTo = personCalendarExpansionWindow(fromDate, toDate, loc, now)
			maxReturnedDate = toDate
			ok = true
			if key.id != "" {
				related, loadErr := s.meetingRelatedEventRows(ctx, key.sourceID, key.id, sFrom, sTo, &rowBudget)
				if loadErr != nil {
					return nil, loadErr
				}
				groupRows = mergeCalendarGroupRows(groupSeeds, related)
			}
		} else {
			if key.id != "" {
				related, loadErr := s.meetingEventRows(
					ctx,
					`m.source_id = ? AND (e.provider_event_id = ? OR e.series_provider_id = ?)`,
					[]any{key.sourceID, key.id, key.id},
					&rowBudget,
				)
				if loadErr != nil {
					return nil, loadErr
				}
				groupRows = mergeCalendarGroupRows(groupSeeds, related)
			}
			sFrom, sTo, maxReturnedDate, ok = personDaysSeriesWindow(groupRows, linkByID, fromDate, toDate, loc, now)
		}
		if !ok {
			continue
		}

		// Clamp the shared expansion budget at zero so one long-running series
		// hitting the work limit still allows subsequent series to emit valid
		// explicit edits and report work-limit status without failing the call.
		if expandBudget < 0 {
			expandBudget = 0
		}
		sub, expandErr := s.calendarExpander().Expand(ctx, groupRows, sFrom, sTo, false, &expandBudget)
		if expandErr != nil {
			return nil, expandErr
		}

		groupRowByID := make(map[int64]calendarwindow.Row, len(groupRows))
		for _, row := range groupRows {
			groupRowByID[row.MessageID] = row
		}

		emittedOriginals := make(map[int64]map[string]bool)
		recordOriginal := func(seriesID int64, key string) {
			if seriesID == 0 || key == "" {
				return
			}
			if emittedOriginals[seriesID] == nil {
				emittedOriginals[seriesID] = make(map[string]bool)
			}
			emittedOriginals[seriesID][key] = true
		}

		for _, occ := range sub.Occurrences {
			if occ.SeriesMessageID != 0 {
				if occ.Original != (calrecur.Identity{}) {
					recordOriginal(occ.SeriesMessageID, occ.Original.Key())
				} else if occ.MessageID == occ.SeriesMessageID && !occ.Start.IsZero() {
					if occ.AllDay && occ.StartDate != "" {
						recordOriginal(occ.SeriesMessageID, (calrecur.Identity{AllDay: true, Date: occ.StartDate}).Key())
					} else {
						recordOriginal(occ.SeriesMessageID, (calrecur.Identity{Instant: occ.Start.UTC()}).Key())
					}
				}
			}
			if strings.EqualFold(occ.Status, calendarwindow.CancelledStatus) || occ.DeletedFromSource || occ.Start.IsZero() {
				continue
			}
			link, exists := linkByID[occ.MessageID]
			if !exists {
				continue
			}
			refKey := occ.Ref
			if refKey == "" {
				refKey = fmt.Sprintf("evt:%d@%s", occ.MessageID, occ.Start.UTC().Format(time.RFC3339))
			}
			if seenRefs[refKey] {
				continue
			}

			localDate, _ := calendarOccurrenceDateBounds(occ, loc)
			if fromDate != "" && localDate < fromDate {
				continue
			}
			if maxReturnedDate != "" && localDate > maxReturnedDate {
				continue
			}
			seenRefs[refKey] = true
			result = append(result, recurringOccurrenceActivityRef(link.ref, occ, localDate, loc))
		}

		for _, u := range sub.Unexpandable {
			row, exists := groupRowByID[u.MessageID]
			if !exists || row.Event.Kind != calendarwindow.SeriesKind {
				continue
			}
			link, linked := linkByID[u.MessageID]
			if !linked {
				continue
			}
			firstID, verified := verifyUnexpandableMasterFirstDate(row, groupRows)
			if !verified {
				continue
			}
			if emittedOriginals[row.MessageID][firstID.Key()] {
				continue
			}

			firstOcc := calendarwindow.CalendarOccurrence{
				MessageID:       row.MessageID,
				SeriesMessageID: row.MessageID,
				Start:           *row.Event.Start,
				End:             *row.Event.End,
				AllDay:          row.Event.AllDay,
				StartDate:       row.Event.StartDate,
				EndDate:         row.Event.EndDate,
				Status:          row.Event.Status,
			}
			localDate, _ := calendarOccurrenceDateBounds(firstOcc, loc)
			if fromDate != "" && localDate < fromDate {
				continue
			}
			if maxReturnedDate != "" && localDate > maxReturnedDate {
				continue
			}
			refKey := fmt.Sprintf("evt:%d@%s", row.MessageID, firstID.Key())
			if seenRefs[refKey] {
				continue
			}
			seenRefs[refKey] = true
			recordOriginal(row.MessageID, firstID.Key())
			result = append(result, recurringOccurrenceActivityRef(link.ref, firstOcc, localDate, loc))
		}
	}

	return result, nil
}

func mergeCalendarGroupRows(seeds, related []calendarwindow.Row) []calendarwindow.Row {
	all := make(map[int64]calendarwindow.Row, len(seeds)+len(related))
	for _, row := range seeds {
		all[row.MessageID] = row
	}
	for _, row := range related {
		all[row.MessageID] = row
	}
	merged := make([]calendarwindow.Row, 0, len(all))
	for _, row := range all {
		merged = append(merged, row)
	}
	slices.SortFunc(merged, func(a, b calendarwindow.Row) int {
		return cmp.Compare(a.MessageID, b.MessageID)
	})
	return merged
}

func recurringOccurrenceActivityRef(
	base ActivityRef,
	occ calendarwindow.CalendarOccurrence,
	localDate string,
	loc *time.Location,
) ActivityRef {
	occurredAt := occ.Start.UTC()
	_, offsetSeconds := occurredAt.In(loc).Zone()
	if occ.AllDay && occ.StartDate != "" {
		if d, err := time.ParseInLocation(time.DateOnly, occ.StartDate, loc); err == nil {
			_, offsetSeconds = d.Zone()
		}
	}
	ref := base
	ref.OccurredAt = occurredAt
	ref.LocalDate = localDate
	ref.Timezone = loc.String()
	ref.UTCOffsetMinutes = offsetSeconds / 60
	return ref
}

// verifyUnexpandableMasterFirstDate checks whether an unexpandable series
// master's stored first date can be positively verified as active after
// EXDATE exclusions and exception overrides. Any unparseable exclusion,
// unidentified override, or RANGE=THISANDFUTURE edit returns false.
func verifyUnexpandableMasterFirstDate(
	master calendarwindow.Row,
	groupRows []calendarwindow.Row,
) (calrecur.Identity, bool) {
	e := master.Event
	if strings.EqualFold(e.Status, calendarwindow.CancelledStatus) || master.DeletedFromSource {
		return calrecur.Identity{}, false
	}
	if e.Start == nil || e.End == nil {
		return calrecur.Identity{}, false
	}
	var firstID calrecur.Identity
	if e.AllDay {
		if e.StartDate == "" {
			return calrecur.Identity{}, false
		}
		firstID = calrecur.Identity{AllDay: true, Date: e.StartDate}
	} else {
		firstID = calrecur.Identity{Instant: e.Start.UTC()}
	}
	firstKey := firstID.Key()
	if firstKey == "" {
		return calrecur.Identity{}, false
	}

	for _, row := range groupRows {
		if row.Event.Kind != calendarwindow.ExceptionKind {
			continue
		}
		if slices.ContainsFunc(row.Event.Recurrence, func(line string) bool {
			return strings.HasPrefix(line, "RECURRENCE-ID;RANGE=THISANDFUTURE:")
		}) {
			return calrecur.Identity{}, false
		}
		if row.Event.Original == nil {
			return calrecur.Identity{}, false
		}
		if row.Event.Original.Key() == firstKey {
			return calrecur.Identity{}, false
		}
	}

	zoneName := e.EventTimeZone
	if zoneName == "" {
		zoneName = e.CalendarTimeZone
	}
	zone := time.UTC
	if zoneName != "" {
		var err error
		zone, err = calevent.LoadZone(zoneName)
		if err != nil {
			return calrecur.Identity{}, false
		}
	}
	nonRuleLines := make([]string, 0, len(e.Recurrence))
	for _, line := range e.Recurrence {
		if strings.HasPrefix(line, "RRULE:") {
			continue
		}
		nonRuleLines = append(nonRuleLines, line)
	}
	set, err := calrecur.ParseSet(*e.Start, e.AllDay, e.StartDate, zone, nonRuleLines)
	if err != nil {
		return calrecur.Identity{}, false
	}
	for _, ex := range set.ExDates {
		if ex.Key() == firstKey {
			return calrecur.Identity{}, false
		}
	}
	return firstID, true
}

func personDaysSeriesWindow(
	groupRows []calendarwindow.Row,
	linkByID map[int64]personRecurringCalendarLink,
	fromDate, toDate string,
	loc *time.Location,
	now time.Time,
) (time.Time, time.Time, string, bool) {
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
	var maxReturnedDate string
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
		maxReturnedDate = toDate
	} else if hasMaster && hasUnboundedMaster {
		maxReturnedDate = now.In(loc).AddDate(0, 0, 30).Format(time.DateOnly)
		capEndDay, _ := time.ParseInLocation(time.DateOnly, maxReturnedDate, loc)
		sTo = capEndDay.AddDate(0, 0, 1).Add(24 * time.Hour).UTC()
		if !maxEnd.IsZero() && maxEnd.Add(48*time.Hour).After(sTo) {
			sTo = maxEnd.Add(48 * time.Hour)
		}
	} else if !maxEnd.IsZero() {
		sTo = maxEnd.Add(48 * time.Hour)
	} else {
		maxReturnedDate = now.In(loc).AddDate(0, 0, 30).Format(time.DateOnly)
		capEndDay, _ := time.ParseInLocation(time.DateOnly, maxReturnedDate, loc)
		sTo = capEndDay.AddDate(0, 0, 1).Add(24 * time.Hour).UTC()
	}

	if sFrom.After(sTo) {
		return time.Time{}, time.Time{}, "", false
	}
	return sFrom, sTo, maxReturnedDate, true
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
