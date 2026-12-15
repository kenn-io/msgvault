package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
)

var (
	personCardCalendarSeriesBudget    = maxCalendarSeries
	personCardCalendarReadBudget      = calrecur.RequestReadBudget
	personCardCalendarExceptionBudget = maxCalendarExceptions
)

// PersonMeetingSummary is one bounded meeting or calendar occurrence linked to a person.
type PersonMeetingSummary struct {
	Ref            string
	Start          time.Time
	Title          string
	Invited        bool
	Participated   bool
	Cancelled      bool
	eventMessageID int64
}

// PersonRecentMeetings holds bounded recent meetings for a person plus exact
// latest participated and invited timestamps computed before capping.
type PersonRecentMeetings struct {
	Items         []PersonMeetingSummary
	Truncated     bool
	LastMetAt     *time.Time
	LastInvitedAt *time.Time
}

// PersonEmailMatchCandidate is a saved person or unbound participant cluster
// matching an email address.
type PersonEmailMatchCandidate struct {
	PersonID      int64
	ParticipantID int64
	DisplayName   string
}

// PersonEmailMatches holds deduplicated saved people and unbound participant
// cluster representatives matching an email across curated contact points,
// service-formatted contacts, participant addresses, identifiers, and current
// contact observations.
type PersonEmailMatches struct {
	PersonIDs      []int64
	ParticipantIDs []int64
	Candidates     []PersonEmailMatchCandidate
}

// ResolveEmailMatchesContext resolves an email address across all stored
// curated and observed representations without creating or modifying profiles.
func (s *Store) ResolveEmailMatchesContext(ctx context.Context, email string) (PersonEmailMatches, error) {
	if strings.TrimSpace(email) == "" {
		return PersonEmailMatches{}, nil
	}
	normalized, err := NormalizeServiceValue(nil, ContactAddressEmail, email)
	if err != nil {
		return PersonEmailMatches{}, fmt.Errorf("normalize email: %w", err)
	}
	point := personCreateContactPoint{kind: ContactAddressEmail, value: email, normalized: normalized}
	var result PersonEmailMatches
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		result.PersonIDs, result.ParticipantIDs, err = s.resolveContactMatchesTx(ctx, tx, point)
		if err != nil {
			return err
		}
		if len(result.PersonIDs)+len(result.ParticipantIDs) <= 1 {
			return nil
		}
		for _, id := range result.PersonIDs {
			if len(result.Candidates) == 6 {
				break
			}
			var name string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(display_name, '') FROM persons WHERE id = ?`, id).Scan(&name); err != nil {
				return fmt.Errorf("load matched person name %d: %w", id, err)
			}
			result.Candidates = append(result.Candidates, PersonEmailMatchCandidate{
				PersonID:    id,
				DisplayName: name,
			})
		}
		for _, id := range result.ParticipantIDs {
			if len(result.Candidates) == 6 {
				break
			}
			var name string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(display_name, '') FROM participants WHERE id = ?`, id).Scan(&name); err != nil {
				return fmt.Errorf("load matched participant name %d: %w", id, err)
			}
			result.Candidates = append(result.Candidates, PersonEmailMatchCandidate{
				ParticipantID: id,
				DisplayName:   name,
			})
		}
		return nil
	})
	if err != nil {
		return PersonEmailMatches{}, err
	}
	return result, nil
}

// resolveContactMatchesTx returns saved people and unbound clusters separately
// so callers can preserve ambiguity without loading candidate display names.
func (s *Store) resolveContactMatchesTx(ctx context.Context, tx *loggedTx, point personCreateContactPoint) ([]int64, []int64, error) {
	points := []personCreateContactPoint{point}
	formatted, err := s.loadServiceFormattedContactOwnersTx(ctx, tx, points)
	if err != nil {
		return nil, nil, err
	}
	matches, err := s.collectPersonContactMatchesTx(ctx, tx, points, formatted)
	if err != nil {
		return nil, nil, err
	}
	return slices.Sorted(maps.Keys(matches.people)), slices.Sorted(maps.Keys(matches.participants)), nil
}

// ListPersonRecentMeetingsContext returns bounded participated meeting transcripts
// and invited calendar occurrences (including expanded recurring series) for a
// person within [from, to], newest first. It uses raw indexed start_at /
// recurrence_end_at bounds, EXISTS subqueries, and never joins message_bodies.
func (s *Store) ListPersonRecentMeetingsContext(
	ctx context.Context,
	participantIDs []int64,
	emails []string,
	from, to time.Time,
	limit int,
) (PersonRecentMeetings, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	var out []PersonMeetingSummary
	truncated := false

	if len(participantIDs) > 0 {
		after := from.UTC()
		before := to.UTC().Add(time.Nanosecond)
		stmt, err := s.buildMeetingScopeStatement(MeetingQueryScope{
			ParticipantIDs: participantIDs,
			After:          &after,
			Before:         &before,
		})
		if err != nil {
			return PersonRecentMeetings{}, fmt.Errorf("build person meetings scope: %w", err)
		}
		query := stmt.cte + `
			SELECT message_id, title, occurred_at
			FROM scoped_meetings
			ORDER BY occurred_key DESC, message_id DESC
			LIMIT ?`
		args := append(slices.Clone(stmt.args), limit+1)
		rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(query), args...)
		if err != nil {
			return PersonRecentMeetings{}, fmt.Errorf("list person participated meetings: %w", err)
		}
		count := 0
		for rows.Next() {
			var msgID int64
			var title string
			var occurred nullableTimestamp
			if err := rows.Scan(&msgID, &title, &occurred); err != nil {
				_ = rows.Close()
				return PersonRecentMeetings{}, fmt.Errorf("scan person participated meeting: %w", err)
			}
			count++
			if count > limit {
				truncated = true
				continue
			}
			out = append(out, PersonMeetingSummary{
				Ref:          fmt.Sprintf("meeting:%d", msgID),
				Start:        occurred.Time.UTC(),
				Title:        title,
				Participated: true,
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return PersonRecentMeetings{}, fmt.Errorf("iterate person participated meetings: %w", err)
		}
		if err := rows.Close(); err != nil {
			return PersonRecentMeetings{}, fmt.Errorf("close person participated meetings: %w", err)
		}
	}

	emailSet := make(map[string]struct{}, len(emails))
	normalizedEmails := make([]string, 0, len(emails))
	for _, raw := range emails {
		if e := strings.ToLower(strings.TrimSpace(raw)); e != "" {
			if _, seen := emailSet[e]; !seen {
				emailSet[e] = struct{}{}
				normalizedEmails = append(normalizedEmails, e)
			}
		}
	}
	if len(normalizedEmails) > 0 {
		invited, invTruncated, err := s.listPersonInvitedOccurrences(ctx, normalizedEmails, emailSet, from.UTC(), to.UTC())
		if err != nil {
			return PersonRecentMeetings{}, err
		}
		truncated = truncated || invTruncated
		out = append(out, invited...)
	}

	var lastMetAt, lastInvitedAt *time.Time
	for _, m := range out {
		if m.Cancelled || m.Start.IsZero() {
			continue
		}
		start := m.Start.UTC()
		if m.Participated && (lastMetAt == nil || start.After(*lastMetAt)) {
			t := start
			lastMetAt = &t
		}
		if m.Invited && (lastInvitedAt == nil || start.After(*lastInvitedAt)) {
			t := start
			lastInvitedAt = &t
		}
	}
	coalesced, coalesceTruncated, err := s.coalescePersonMeetings(ctx, out)
	if err != nil {
		return PersonRecentMeetings{}, err
	}
	out = coalesced
	truncated = truncated || coalesceTruncated

	slices.SortStableFunc(out, func(a, b PersonMeetingSummary) int {
		if !a.Start.Equal(b.Start) {
			if a.Start.After(b.Start) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	if len(out) > limit {
		truncated = true
		out = out[:limit]
	}
	return PersonRecentMeetings{
		Items:         out,
		Truncated:     truncated,
		LastMetAt:     lastMetAt,
		LastInvitedAt: lastInvitedAt,
	}, nil
}

func (s *Store) coalescePersonMeetings(ctx context.Context, out []PersonMeetingSummary) ([]PersonMeetingSummary, bool, error) {
	if len(out) <= 1 {
		return out, false, nil
	}
	var seeds []meetingDecisionEndpoint
	for _, m := range out {
		if !m.Participated {
			continue
		}
		if idStr, ok := strings.CutPrefix(m.Ref, "meeting:"); ok {
			if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
				seeds = append(seeds, meetingDecisionEndpoint{ID: id, Kind: meetingRefMessage})
			}
		}
	}
	if len(seeds) == 0 {
		return out, false, nil
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()

	budget := max(len(seeds)*calrecur.SeriesReadBudget, calrecur.RequestReadBudget)
	graph, err := s.loadMeetingDecisionGraph(ctx, seeds, &budget, false)
	if errors.Is(err, ErrQueryTooBroad) || errors.Is(err, calrecur.ErrBudgetExceeded) {
		return out, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("resolve person meeting links: %w", err)
	}
	truncated := false
	for _, warning := range graph.warnings {
		if warning.warning.Reason == calendarSeriesWorkLimitReason || warning.warning.Reason == calrecur.ErrBudgetExceeded.Error() {
			truncated = true
		}
	}
	root, _ := graph.reduce()

	// Standalone single and exception calendar rows are emitted by
	// expandCalendarRows as bare evt:<id>, while loadMeetingDecisionGraph keys
	// them as evt:<id>@<occurrenceKey>. Map bare event message IDs to their
	// reduced root (only when unambiguous) so bare evt:<id> entries match
	// without extra queries, while recurring evt:<seriesID>@<key> entries always
	// match their exact occurrence key.
	bareEventRoot := make(map[int64]string, len(graph.nodes))
	bareEventAmbiguous := make(map[int64]bool)
	for nodeKey := range graph.nodes {
		ref, err := ParseMeetingLinkRef(nodeKey)
		if err != nil || ref.Kind != meetingRefEvent {
			continue
		}
		r := root(nodeKey)
		if prev, exists := bareEventRoot[ref.MessageID]; exists && prev != r {
			bareEventAmbiguous[ref.MessageID] = true
			continue
		}
		bareEventRoot[ref.MessageID] = r
	}

	groupKey := func(m PersonMeetingSummary) (string, bool) {
		if m.Participated {
			if idStr, ok := strings.CutPrefix(m.Ref, "meeting:"); ok {
				if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
					ep := meetingDecisionEndpoint{ID: id, Kind: meetingRefMessage}
					if _, ok := graph.nodes[ep.ref()]; ok {
						return root(ep.ref()), true
					}
				}
			}
			return "", false
		}
		ref, err := ParseMeetingLinkRef(m.Ref)
		if err != nil {
			return "", false
		}
		ep := endpointFromRef(ref)
		if _, ok := graph.nodes[ep.ref()]; ok {
			return root(ep.ref()), true
		}
		if m.eventMessageID > 0 && m.eventMessageID != ref.MessageID {
			excEP := meetingDecisionEndpoint{ID: m.eventMessageID, Kind: meetingRefEvent, Key: ep.Key}
			if _, ok := graph.nodes[excEP.ref()]; ok {
				return root(excEP.ref()), true
			}
		}
		if ref.Kind == meetingRefEvent && ref.Identity == (calrecur.Identity{}) && !bareEventAmbiguous[ref.MessageID] {
			if r, ok := bareEventRoot[ref.MessageID]; ok {
				return r, true
			}
		}
		return "", false
	}

	merged := make([]PersonMeetingSummary, 0, len(out))
	byRoot := make(map[string]int, len(seeds))
	for _, m := range out {
		key, linked := groupKey(m)
		if !linked {
			merged = append(merged, m)
			continue
		}
		if idx, exists := byRoot[key]; exists {
			existing := &merged[idx]
			if !existing.Participated && m.Participated {
				wasInvited := existing.Invited
				*existing = m
				existing.Invited = existing.Invited || wasInvited
			} else {
				existing.Participated = existing.Participated || m.Participated
				existing.Invited = existing.Invited || m.Invited
				if existing.Title == "" && m.Title != "" {
					existing.Title = m.Title
				}
			}
			continue
		}
		byRoot[key] = len(merged)
		merged = append(merged, m)
	}
	return merged, truncated, nil
}

func (s *Store) listPersonInvitedOccurrences(
	ctx context.Context,
	emails []string,
	emailSet map[string]struct{},
	from, to time.Time,
) ([]PersonMeetingSummary, bool, error) {
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()

	r := s.meetingSQLReader(ctx)
	lower, upper := from.Add(-calendarCandidateMargin), to.Add(calendarCandidateMargin)
	ph := meetingPlaceholders(len(emails))
	emailArgs := make([]any, len(emails))
	for i, email := range emails {
		emailArgs[i] = email
	}
	attendeeMatch := `EXISTS (
		SELECT 1 FROM calendar_event_attendees a
		WHERE a.message_id = e.message_id
		  AND LOWER(TRIM(a.email)) IN (` + ph + `)
	)`

	// Match recurring masters, single events, and exceptions using raw indexed
	// start_at and recurrence_end_at columns (mirroring calendarEventRowsInWindow),
	// probing budgets before loading so cancellations and newer events are never
	// silently dropped by message-ID limits.
	seriesPred := `e.kind = 'series' AND m.deleted_from_source_at IS NULL AND e.status <> 'cancelled'
		AND (e.start_at IS NULL OR e.start_at < ? OR e.recurrence_json LIKE '%RDATE%')
		AND (e.recurrence_end_at IS NULL OR e.recurrence_end_at >= ?)
		AND ` + attendeeMatch
	seriesArgs := append([]any{upper, lower}, emailArgs...)
	seriesRows, err := queryCalendarEventRowsWithinBudget(ctx, r, seriesPred, seriesArgs, personCardCalendarSeriesBudget)
	if errors.Is(err, ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person recurring calendar series: %w", err)
	}

	singlePred := `e.kind = 'single' AND ((e.start_at < ? AND e.end_at >= ?) OR (e.status <> 'cancelled' AND (e.start_at IS NULL OR e.end_at IS NULL))) AND ` + attendeeMatch
	singleArgs := append([]any{upper, lower}, emailArgs...)
	singleRows, err := queryCalendarEventRowsWithinBudget(ctx, r, singlePred, singleArgs, personCardCalendarReadBudget)
	if errors.Is(err, ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person single calendar events: %w", err)
	}

	excWindow, excWindowArgs := calendarExceptionWindow(s.dialect, lower, upper)
	excPred := `e.kind = 'exception' AND (` + excWindow + `) AND ` + attendeeMatch
	excArgs := append(slices.Clone(excWindowArgs), emailArgs...)
	excRows, err := queryCalendarEventRowsWithinBudget(ctx, r, excPred, excArgs, personCardCalendarExceptionBudget)
	if errors.Is(err, ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person calendar exceptions: %w", err)
	}

	byID := make(map[int64]CalendarEventRow, len(seriesRows)+len(singleRows)+len(excRows))
	for _, batch := range [][]CalendarEventRow{seriesRows, singleRows, excRows} {
		for _, row := range batch {
			byID[row.MessageID] = row
		}
	}
	if len(byID) == 0 {
		return nil, false, nil
	}

	// Bring in parent series/single rows for matched exceptions (including
	// cancelled or source-deleted parents) so inherited cancellations apply
	// during expansion.
	seriesCount := len(seriesRows)
	for start := 0; start < len(excRows); start += 500 {
		end := min(start+500, len(excRows))
		excIDs := make([]any, 0, end-start)
		parentIDs := make([]any, 0, end-start)
		seenParents := make(map[string]struct{}, end-start)
		for _, row := range excRows[start:end] {
			excIDs = append(excIDs, row.MessageID)
			if sid := row.Event.SeriesProviderID; sid != "" {
				if _, ok := seenParents[sid]; !ok {
					seenParents[sid] = struct{}{}
					parentIDs = append(parentIDs, sid)
				}
			}
		}
		if len(parentIDs) == 0 {
			continue
		}
		parentPred := `e.kind IN ('series', 'single') AND e.provider_event_id IN (` + placeholders(len(parentIDs)) + `)
			AND EXISTS (SELECT 1 FROM calendar_events x JOIN messages mx ON mx.id = x.message_id
				WHERE x.message_id IN (` + placeholders(len(excIDs)) + `)
				  AND x.series_provider_id = e.provider_event_id AND mx.source_id = m.source_id)`
		parents, err := queryCalendarEventRowsWithinBudget(ctx, r, parentPred, append(parentIDs, excIDs...), personCardCalendarSeriesBudget)
		if errors.Is(err, ErrQueryTooBroad) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list person exception parents: %w", err)
		}
		for _, row := range parents {
			if _, exists := byID[row.MessageID]; !exists {
				byID[row.MessageID] = row
				if row.Event.Kind == calendarSeriesKind && !row.DeletedFromSource && row.Event.Status != calendarCancelledStatus {
					seriesCount++
					if seriesCount > personCardCalendarSeriesBudget {
						return nil, true, nil
					}
				}
			}
		}
	}

	// Bring in archived exceptions for matched series so cancelled/moved
	// instances override the master properly during expansion.
	for start := 0; start < len(seriesRows); start += 500 {
		end := min(start+500, len(seriesRows))
		masterIDs := make([]any, 0, end-start)
		seriesIDs := make([]any, 0, end-start)
		seenSeries := make(map[string]struct{}, end-start)
		for _, row := range seriesRows[start:end] {
			masterIDs = append(masterIDs, row.MessageID)
			if row.Event.ProviderEventID != "" {
				if _, ok := seenSeries[row.Event.ProviderEventID]; !ok {
					seenSeries[row.Event.ProviderEventID] = struct{}{}
					seriesIDs = append(seriesIDs, row.Event.ProviderEventID)
				}
			}
		}
		if len(seriesIDs) == 0 {
			continue
		}
		childPred := `e.kind = 'exception' AND e.series_provider_id IN (` + placeholders(len(seriesIDs)) + `)
			AND (` + excWindow + `)
			AND EXISTS (SELECT 1 FROM calendar_events p JOIN messages mp ON mp.id = p.message_id
				WHERE p.message_id IN (` + placeholders(len(masterIDs)) + `)
				  AND p.provider_event_id = e.series_provider_id AND mp.source_id = m.source_id)`
		childArgs := append(slices.Clone(seriesIDs), excWindowArgs...)
		childArgs = append(childArgs, masterIDs...)
		children, err := queryCalendarEventRowsWithinBudget(ctx, r, childPred, childArgs, personCardCalendarExceptionBudget)
		if errors.Is(err, ErrQueryTooBroad) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list person series exceptions: %w", err)
		}
		for _, row := range children {
			byID[row.MessageID] = row
		}
	}

	candidates := make([]CalendarEventRow, 0, len(byID))
	for _, row := range byID {
		candidates = append(candidates, row)
	}
	slices.SortFunc(candidates, func(a, b CalendarEventRow) int {
		return cmp.Compare(a.MessageID, b.MessageID)
	})
	remaining := personCardCalendarReadBudget - len(candidates)
	page, err := s.expandCalendarRows(ctx, candidates, from, to.Add(time.Nanosecond), true, &remaining)
	if errors.Is(err, ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("expand person calendar occurrences: %w", err)
	}

	out := make([]PersonMeetingSummary, 0, len(page.Occurrences))
	for _, occ := range page.Occurrences {
		if strings.EqualFold(occ.Status, calendarCancelledStatus) {
			continue
		}
		if !occurrenceHasAttendeeEmail(occ, emailSet) {
			continue
		}
		ref := occ.Ref
		if ref == "" {
			ref = fmt.Sprintf("evt:%d", occ.MessageID)
		}
		out = append(out, PersonMeetingSummary{
			Ref:            ref,
			Start:          occ.Start.UTC(),
			Title:          occ.Subject,
			Invited:        true,
			eventMessageID: occ.MessageID,
		})
	}
	return out, len(page.Unexpandable) > 0, nil
}

func occurrenceHasAttendeeEmail(occ CalendarOccurrence, emails map[string]struct{}) bool {
	for _, attendee := range occ.Attendees {
		if _, ok := emails[strings.ToLower(strings.TrimSpace(attendee.Email))]; ok {
			return true
		}
	}
	return false
}
