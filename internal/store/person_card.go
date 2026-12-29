package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

var (
	personCardCalendarSeriesBudget    = calendarSeriesCap
	personCardCalendarReadBudget      = calrecur.RequestReadBudget
	personCardCalendarExceptionBudget = maxCalendarExceptions
)

// PersonMeetingSummary is one bounded meeting or calendar occurrence linked to a person.
type PersonMeetingSummary struct {
	Ref          string
	Start        time.Time
	Title        string
	Invited      bool
	Participated bool
	Cancelled    bool
	endpoint     meetinglink.Endpoint
	// sharesID marks an invitation with an automatic identifier another one has.
	sharesID bool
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
	points := []personCreateContactPoint{{
		kind:       ContactAddressEmail,
		value:      email,
		normalized: normalized,
	}}
	var result PersonEmailMatches
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		formatted, err := s.loadServiceFormattedContactOwnersTx(ctx, tx, points)
		if err != nil {
			return err
		}
		matches, err := s.collectPersonContactMatchesTx(ctx, tx, points, formatted, false)
		if err != nil {
			return err
		}
		result.PersonIDs = slices.Sorted(maps.Keys(matches.people))
		result.ParticipantIDs = slices.Sorted(maps.Keys(matches.participants))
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
	return s.listPersonRecentMeetings(ctx, participantIDs, emails, from, to, limit, maxTimelineBurstLimit, s.coalescePersonMeetings)
}

func (s *Store) listPersonRecentMeetings(
	ctx context.Context,
	participantIDs []int64,
	emails []string,
	from, to time.Time,
	limit, candidateLimit int,
	coalesce func(context.Context, []PersonMeetingSummary) ([]PersonMeetingSummary, bool, error),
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
		args := append(slices.Clone(stmt.args), maxTimelineBurstLimit+1)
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
			if count > maxTimelineBurstLimit {
				truncated = true
				continue
			}
			out = append(out, PersonMeetingSummary{
				Ref:          fmt.Sprintf("meeting:%d", msgID),
				Start:        occurred.Time.UTC(),
				Title:        title,
				Participated: true,
				endpoint:     meetinglink.Endpoint{Kind: meetinglink.Message, ID: msgID},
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
	// Bound link lookups without losing either source's latest date.
	slices.SortStableFunc(out, func(a, b PersonMeetingSummary) int {
		return b.Start.Compare(a.Start)
	})
	if len(out) > candidateLimit {
		out = out[:candidateLimit]
		truncated = true
	}
	coalesced, coalesceTruncated, err := coalesce(ctx, out)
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
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()

	budget := calrecur.RequestReadBudget
	seeds, err := s.personMeetingSeeds(ctx, out)
	if err != nil {
		return nil, false, fmt.Errorf("select person meetings to link: %w", err)
	}
	graph, err := s.loadMeetingDecisionGraph(ctx, seeds, &budget, false)
	if errors.Is(err, calendarwindow.ErrQueryTooBroad) || errors.Is(err, calrecur.ErrBudgetExceeded) {
		return out, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("resolve person meeting links: %w", err)
	}
	truncated := false
	for _, warning := range graph.warnings {
		if warning.warning.Reason == calendarwindow.WorkLimitReason || warning.warning.Reason == calrecur.ErrBudgetExceeded.Error() {
			truncated = true
		}
	}
	root, _ := graph.Reduce()

	merged := make([]PersonMeetingSummary, 0, len(out))
	byRoot := make(map[string]int, len(out))
	for _, m := range out {
		key := m.endpoint.Reference()
		if _, linked := graph.Nodes[key]; !linked {
			merged = append(merged, m)
			continue
		}
		key = root(key)
		if idx, exists := byRoot[key]; exists {
			existing := &merged[idx]
			if !existing.Participated && m.Participated {
				wasInvited, newest := existing.Invited, existing.Start // out is newest first
				*existing = m
				existing.Invited, existing.Start = existing.Invited || wasInvited, newest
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
	lower, upper := from.Add(-calendarwindow.CandidateMargin), to.Add(calendarwindow.CandidateMargin)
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
	if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person recurring calendar series: %w", err)
	}

	singlePred := `e.kind = 'single' AND ((e.start_at < ? AND e.end_at >= ?) OR (e.status <> 'cancelled' AND (e.start_at IS NULL OR e.end_at IS NULL))) AND ` + attendeeMatch
	singleArgs := append([]any{upper, lower}, emailArgs...)
	singleRows, err := queryCalendarEventRowsWithinBudget(ctx, r, singlePred, singleArgs, personCardCalendarReadBudget)
	if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person single calendar events: %w", err)
	}

	excWindow, excWindowArgs := calendarExceptionWindow(s.dialect, lower, upper)
	excPred := `e.kind = 'exception' AND (` + excWindow + `) AND ` + attendeeMatch
	excArgs := append(slices.Clone(excWindowArgs), emailArgs...)
	excRows, err := queryCalendarEventRowsWithinBudget(ctx, r, excPred, excArgs, personCardCalendarExceptionBudget)
	if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list person calendar exceptions: %w", err)
	}

	byID := make(map[int64]calendarwindow.Row, len(seriesRows)+len(singleRows)+len(excRows))
	for _, batch := range [][]calendarwindow.Row{seriesRows, singleRows, excRows} {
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
		if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list person exception parents: %w", err)
		}
		for _, row := range parents {
			if _, exists := byID[row.MessageID]; !exists {
				byID[row.MessageID] = row
				if row.Event.Kind == calendarwindow.SeriesKind && !row.DeletedFromSource && row.Event.Status != calendarwindow.CancelledStatus {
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
		if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("list person series exceptions: %w", err)
		}
		for _, row := range children {
			byID[row.MessageID] = row
		}
	}

	candidates := make([]calendarwindow.Row, 0, len(byID))
	for _, row := range byID {
		candidates = append(candidates, row)
	}
	slices.SortFunc(candidates, func(a, b calendarwindow.Row) int {
		return cmp.Compare(a.MessageID, b.MessageID)
	})
	remaining := personCardCalendarReadBudget - len(candidates)
	page, err := s.calendarExpander().Expand(ctx, candidates, from, to.Add(time.Nanosecond), true, &remaining)
	if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("expand person calendar occurrences: %w", err)
	}

	return personInvitations(page.Occurrences, emailSet), len(page.Unexpandable) > 0, nil
}

// personInvitations summarizes the live occurrences that invite the person.
func personInvitations(occurrences []calendarwindow.CalendarOccurrence, emailSet map[string]struct{}) []PersonMeetingSummary {
	out := make([]PersonMeetingSummary, 0, len(occurrences))
	firstWithKey := map[meetinglink.Key]int{}
	for _, occ := range occurrences {
		if strings.EqualFold(occ.Status, calendarwindow.CancelledStatus) {
			continue
		}
		if !occurrenceHasAttendeeEmail(occ, emailSet) {
			continue
		}
		summary := personInvitation(occ)
		// Ignore which calendar owns an ID: a false match only costs a lookup.
		occ.Row.CalendarID = "any"
		for _, key := range occurrenceKeys(occ) {
			if first, seen := firstWithKey[key]; !seen {
				firstWithKey[key] = len(out)
			} else if first != len(out) {
				out[first].sharesID, summary.sharesID = true, true
			}
		}
		out = append(out, summary)
	}
	return out
}

func personInvitation(occ calendarwindow.CalendarOccurrence) PersonMeetingSummary {
	ref := occ.Ref
	if ref == "" {
		ref = fmt.Sprintf("evt:%d", occ.MessageID)
	}
	current := calrecur.Identity{Instant: occ.Start.UTC(), Date: occ.StartDate, AllDay: occ.AllDay}
	start, err := meetingIdentityTime(current)
	if err != nil {
		start = current.Instant
	}
	// Link decisions use the original occurrence, even when an edit moved it.
	identity := occ.Original
	if occ.Row.Event.Kind == calendarwindow.SingleKind {
		identity = current
	}
	return PersonMeetingSummary{
		Ref:      ref,
		Start:    start,
		Title:    occ.Subject,
		Invited:  true,
		endpoint: meetinglink.FromRef(meetinglink.Ref{Kind: meetinglink.Event, MessageID: occ.MessageID, Identity: identity}),
	}
}

// personMeetingSeeds picks the meetings that might combine, since resolving each
// one walks the link graph: transcripts, and invitations that share an
// identifier, have a saved choice on their occurrence, or have merged copies.
func (s *Store) personMeetingSeeds(ctx context.Context, meetings []PersonMeetingSummary) ([]meetinglink.Endpoint, error) {
	chosen, err := s.meetingChoiceOccurrenceKeys(ctx)
	if err != nil {
		return nil, err
	}
	var seeds, rest []meetinglink.Endpoint
	for _, m := range meetings {
		// A choice with an empty key can apply to any occurrence.
		if m.endpoint.Kind == meetinglink.Message || m.sharesID || chosen[""] || chosen[m.endpoint.Key] {
			seeds = append(seeds, m.endpoint)
		} else {
			rest = append(rest, m.endpoint)
		}
	}
	if len(rest) == 0 {
		return seeds, nil
	}
	_, copied, err := s.partitionMeetingNotesByCopies(ctx, rest)
	return append(seeds, copied...), err
}

// meetingChoiceOccurrenceKeys lists the event occurrences named by saved choices.
func (s *Store) meetingChoiceOccurrenceKeys(ctx context.Context) (map[string]bool, error) {
	rows, err := s.meetingSQLReader(ctx).QueryContext(ctx, `SELECT left_key FROM meeting_link_decisions WHERE left_kind='evt' UNION SELECT right_key FROM meeting_link_decisions WHERE right_kind='evt'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	keys := map[string]bool{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys[key] = true
	}
	return keys, errors.Join(rows.Err(), rows.Close())
}

func occurrenceHasAttendeeEmail(occ calendarwindow.CalendarOccurrence, emails map[string]struct{}) bool {
	for _, attendee := range occ.Attendees {
		if _, ok := emails[strings.ToLower(strings.TrimSpace(attendee.Email))]; ok {
			return true
		}
	}
	return false
}
