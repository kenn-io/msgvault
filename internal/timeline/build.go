package timeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/verification"
)

// AgendaSource optionally loads curated person agenda items for relationship views.
type AgendaSource interface {
	List(ctx context.Context, personID int64) (personagenda.Result, error)
}

// Sources provides archive readers and runtime settings to Build.
type Sources struct {
	Store                   *store.Store
	Loops                   loops.Store
	LoopCache               *loops.Cache
	Agenda                  AgendaSource
	Location                *time.Location
	ZoneDefault             bool
	Clock                   func() time.Time
	MaskMessages            func(ctx context.Context, ids []int64) (map[int64]bool, error)
	MaskCalendarOccurrences func(ctx context.Context, occs []calendarwindow.CalendarOccurrence) error
}

func (s Sources) loopStore() loops.Store {
	if s.Loops != nil {
		return s.Loops
	}
	return s.Store
}

// NewStoreSources constructs timeline Sources from the daemon's Store and config.
func NewStoreSources(st *store.Store, cfg *config.Config) (Sources, error) {
	if st == nil || cfg == nil {
		return Sources{}, fmt.Errorf("%w: store and config are required", ErrInvalidRequest)
	}
	loc, err := activity.LoadZone(cfg.Activity.Timezone)
	if err != nil {
		return Sources{}, err
	}
	return Sources{
		Store:       st,
		Location:    loc,
		ZoneDefault: cfg.Activity.Timezone == "" || cfg.Activity.Timezone == "UTC",
		Clock:       time.Now,
	}, nil
}

// activityState refuses reads across a timezone rebuild and reports whether
// the index is unbuilt or behind the archive.
func activityState(ctx context.Context, st *store.Store, loc *time.Location) (uninitialized, pending bool, err error) {
	transition, err := activityrecord.ReadTimezoneTransition(ctx, st.Core())
	if err != nil {
		return false, false, err
	}
	// Only the first generation has no rows dated in a previous timezone.
	if transition.Active && transition.Generation > 1 {
		return false, false, fmt.Errorf("%w: activity timezone rebuild to %q is in progress", ErrActivityRebuildRequired, transition.Target)
	}
	if transition.Target != "" && transition.Target != loc.String() {
		return false, false, fmt.Errorf("%w: activity index timezone is %q, configured timezone is %q", ErrActivityRebuildRequired, transition.Target, loc.String())
	}
	if transition.Active {
		return true, true, nil
	}
	pending, err = st.ActivityProjectionPendingContext(ctx)
	return transition.Target == "", pending, err
}

// Build composes one bounded day, relationship, or anchor timeline view.
func Build(ctx context.Context, src Sources, req Request) (*Timeline, error) {
	if src.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidRequest)
	}
	loc := src.Location
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now().UTC()
	if src.Clock != nil {
		now = src.Clock().UTC()
	}
	mode, err := resolveMode(req)
	if err != nil {
		return nil, err
	}
	uninitialized, pending, err := activityState(ctx, src.Store, loc)
	if err != nil {
		return nil, err
	}
	out := &Timeline{
		Mode:                  mode,
		Timezone:              loc.String(),
		TimezoneIsDefault:     src.ZoneDefault,
		Now:                   now,
		ActivityUninitialized: uninitialized,
		ActivityPending:       pending,
	}

	switch mode {
	case ModeDay:
		if err := buildLatestDay(ctx, src, req, loc, now, out); err != nil {
			return nil, err
		}
	case ModeRelationship:
		if err := buildRelationship(ctx, src, req, loc, now, out); err != nil {
			return nil, err
		}
	case ModeAnchor:
		if err := buildAnchor(ctx, src, req, loc, now, out); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", ErrInvalidRequest, mode)
	}
	return out, nil
}

func resolveMode(req Request) (Mode, error) {
	if req.With != "" && req.Around != "" {
		return "", fmt.Errorf("%w: --with and --around are mutually exclusive", ErrInvalidRequest)
	}
	mode := req.Mode
	if mode == "" {
		switch {
		case req.With != "":
			mode = ModeRelationship
		case req.Around != "":
			mode = ModeAnchor
		default:
			mode = ModeDay
		}
	}
	switch mode {
	case ModeDay:
		if req.With != "" || req.Around != "" {
			return "", fmt.Errorf("%w: mode=day cannot be combined with --with or --around", ErrInvalidRequest)
		}
	case ModeRelationship:
		if req.With == "" {
			return "", fmt.Errorf("%w: mode=relationship requires --with", ErrInvalidRequest)
		}
	case ModeAnchor:
		if req.Around == "" {
			return "", fmt.Errorf("%w: mode=anchor requires --around", ErrInvalidRequest)
		}
	default:
		return "", fmt.Errorf("%w: unknown mode %q", ErrInvalidRequest, mode)
	}
	return mode, nil
}

func resolveDateWindow(req Request, loc *time.Location, now time.Time) (string, string, []string, error) {
	if req.Date != "" && (req.From != "" || req.To != "" || req.Days != 0) {
		return "", "", nil, fmt.Errorf("%w: --date cannot be combined with --from, --to, or --days", ErrInvalidRequest)
	}
	if (req.From != "") != (req.To != "") {
		return "", "", nil, fmt.Errorf("%w: --from and --to must be provided together", ErrInvalidRequest)
	}
	if req.From != "" && req.Days != 0 {
		return "", "", nil, fmt.Errorf("%w: --days cannot be combined with --from/--to", ErrInvalidRequest)
	}

	var start, end time.Time
	today := now.In(loc)
	todayDate := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	switch {
	case req.Date != "":
		if !store.IsValidLocalDate(req.Date) {
			return "", "", nil, fmt.Errorf("%w: invalid --date %q", ErrInvalidRequest, req.Date)
		}
		parsed, err := time.Parse(time.DateOnly, req.Date)
		if err != nil {
			return "", "", nil, fmt.Errorf("%w: invalid --date %q", ErrInvalidRequest, req.Date)
		}
		start, end = parsed, parsed
	case req.From != "":
		if !store.IsValidLocalDate(req.From) || !store.IsValidLocalDate(req.To) {
			return "", "", nil, fmt.Errorf("%w: invalid --from/--to date", ErrInvalidRequest)
		}
		var err error
		start, err = time.Parse(time.DateOnly, req.From)
		if err != nil {
			return "", "", nil, fmt.Errorf("%w: invalid --from date", ErrInvalidRequest)
		}
		end, err = time.Parse(time.DateOnly, req.To)
		if err != nil {
			return "", "", nil, fmt.Errorf("%w: invalid --to date", ErrInvalidRequest)
		}
		if start.After(end) {
			return "", "", nil, fmt.Errorf("%w: --from must not be after --to", ErrInvalidRequest)
		}
	default:
		days := req.Days
		if days == 0 {
			days = DefaultDays
		}
		if days < 1 || days > MaxDays {
			return "", "", nil, fmt.Errorf("%w: --days must be between 1 and %d", ErrInvalidRequest, MaxDays)
		}
		end = todayDate
		start = todayDate.AddDate(0, 0, -(days - 1))
	}

	dates := make([]string, 0, 4)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		dates = append(dates, d.Format(time.DateOnly))
		if len(dates) > MaxDays {
			return "", "", nil, ErrWindowTooLarge
		}
	}
	return start.Format(time.DateOnly), end.Format(time.DateOnly), dates, nil
}

// buildLatestDay adds older conversations when the default window has none.
func buildLatestDay(ctx context.Context, src Sources, req Request, loc *time.Location, now time.Time, out *Timeline) error {
	if err := buildDay(ctx, src, req, loc, now, out); err != nil {
		return err
	}
	if req.Date != "" || req.From != "" || req.To != "" || req.Days != 0 {
		return nil
	}
	for _, day := range out.Days {
		if len(day.Bursts) > 0 {
			return nil
		}
	}
	date, err := src.Store.LatestTimelineActivityDateContext(ctx, out.Window.To)
	if err != nil || date == "" || date >= out.Window.From {
		return err
	}
	page, err := src.Store.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{FromDate: date, ToDate: date, Descending: true, Limit: maxBurstsPerDay})
	if err != nil {
		return err
	}
	if err := maskBursts(ctx, src, page.Bursts); err != nil {
		return err
	}
	out.Truncated = out.Truncated || page.Truncated
	for _, burst := range page.Bursts {
		out.History = append(out.History, burstToEntry(burst, req.Scope))
	}
	return nil
}

func buildDay(ctx context.Context, src Sources, req Request, loc *time.Location, now time.Time, out *Timeline) error {
	fromDate, toDate, dates, err := resolveDateWindow(req, loc, now)
	if err != nil {
		return err
	}
	out.Window = Window{From: fromDate, To: toDate}

	allBursts := make([]store.TimelineBurst, 0, len(dates)*maxBurstsPerDay)
	for _, d := range dates {
		burstPage, err := src.Store.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{
			FromDate:   d,
			ToDate:     d,
			Descending: true,
			Limit:      maxBurstsPerDay,
		})
		if err != nil {
			return err
		}
		if burstPage.Truncated {
			out.Truncated = true
		}
		allBursts = append(allBursts, burstPage.Bursts...)
	}
	if err := maskBursts(ctx, src, allBursts); err != nil {
		return err
	}
	burstsByDay := make(map[string][]Entry, len(dates))
	for _, b := range allBursts {
		if len(burstsByDay[b.LocalDate]) >= maxBurstsPerDay {
			out.Truncated = true
			continue
		}
		burstsByDay[b.LocalDate] = append(burstsByDay[b.LocalDate], burstToEntry(b, req.Scope))
	}

	meetingsByDay := make(map[string][]Entry, len(dates))
	linkedTranscripts := make(map[int64]bool)
	if req.Scope.Owner || req.Scope.AllowCalendar {
		startTime, _, err := calrecur.CivilDateBoundary(fromDate, loc)
		if err != nil {
			return err
		}
		toCivil, err := time.Parse(time.DateOnly, toDate)
		if err != nil {
			return fmt.Errorf("parse timeline end date %q: %w", toDate, err)
		}
		nextDate := toCivil.AddDate(0, 0, 1).Format(time.DateOnly)
		windowEnd, _, err := calrecur.CivilDateBoundary(nextDate, loc)
		if err != nil {
			return err
		}
		todayStr := now.In(loc).Format(time.DateOnly)
		includeUpcoming := todayStr >= fromDate && todayStr <= toDate
		queryEnd := windowEnd
		if includeUpcoming {
			upcomingEnd := now.Add(48 * time.Hour)
			if upcomingEnd.After(queryEnd) {
				queryEnd = upcomingEnd
			}
		}
		occPage, err := src.Store.ListCalendarOccurrencesContext(ctx, startTime.UTC(), queryEnd.UTC())
		if err != nil {
			return err
		}
		appendCalendarWarnings(out, occPage.Unexpandable)
		slices.SortStableFunc(occPage.Occurrences, func(a, b calendarwindow.CalendarOccurrence) int {
			if c := occurrenceEffectiveTime(a, loc).Compare(occurrenceEffectiveTime(b, loc)); c != 0 {
				return c
			}
			return cmp.Compare(a.Ref, b.Ref)
		})
		visibleOccs := make([]calendarwindow.CalendarOccurrence, 0, len(occPage.Occurrences))
		visibleOccDays := make([][]string, 0, len(occPage.Occurrences))
		dayCounts := make(map[string]int, len(dates))
		upcomingCount := 0
		for _, occ := range occPage.Occurrences {
			if omittedOccurrence(occ) {
				continue
			}
			upcomingEligible := includeUpcoming && occurrenceEffectiveTime(occ, loc).After(now)
			inUpcoming := upcomingEligible && upcomingCount < maxUpcoming
			if upcomingEligible && !inUpcoming {
				out.Truncated = true
			}
			occDays := occurrenceDatesInWindow(occ, fromDate, toDate, loc)
			admittedDays := make([]string, 0, len(occDays))
			for _, dayKey := range occDays {
				if dayCounts[dayKey] >= maxMeetingsPerDay {
					out.Truncated = true
					continue
				}
				admittedDays = append(admittedDays, dayKey)
			}
			if !inUpcoming && len(admittedDays) == 0 {
				continue
			}
			if inUpcoming {
				upcomingCount++
			}
			for _, dayKey := range admittedDays {
				dayCounts[dayKey]++
			}
			visibleOccs = append(visibleOccs, occ)
			visibleOccDays = append(visibleOccDays, admittedDays)
		}
		if err := maskCalendarOccurrences(ctx, src, visibleOccs); err != nil {
			return err
		}
		linked, err := src.Store.ResolveTimelineMeetingsContext(ctx, visibleOccs)
		if err != nil {
			return err
		}
		for _, ids := range linked {
			for _, id := range ids {
				linkedTranscripts[id] = true
			}
		}
		for i, occ := range visibleOccs {
			entry := meetingToEntry(occ, linked[occ.Ref], req.Scope)
			if includeUpcoming && occurrenceEffectiveTime(occ, loc).After(now) && len(out.Upcoming) < maxUpcoming {
				out.Upcoming = append(out.Upcoming, entry)
			}
			for _, dayKey := range visibleOccDays[i] {
				if len(meetingsByDay[dayKey]) < maxMeetingsPerDay {
					meetingsByDay[dayKey] = append(meetingsByDay[dayKey], entry)
				}
			}
		}
	} else {
		out.OmittedSections = append(out.OmittedSections, "meetings", "upcoming")
	}

	// Standalone transcripts are source-scoped messages, readable under message.read
	// independently of calendar.event.read, excluding transcripts already linked to
	// a displayed calendar occurrence before applying per-day SQL limits.
	excludeTranscriptIDs := sortedMapKeys(linkedTranscripts)
	transcripts := make([]store.TimelinePersonMeeting, 0, len(dates)*maxMeetingsPerDay)
	for _, d := range dates {
		dayTranscripts, trTruncated, err := src.Store.ListTimelineTranscriptsContext(ctx, store.TimelineTranscriptQuery{
			FromDate:   d,
			ToDate:     d,
			ExcludeIDs: excludeTranscriptIDs,
			Limit:      maxMeetingsPerDay,
		})
		if err != nil {
			return err
		}
		if trTruncated {
			out.Truncated = true
		}
		transcripts = append(transcripts, dayTranscripts...)
	}
	if err := maskTranscripts(ctx, src, transcripts); err != nil {
		return err
	}
	for _, tr := range transcripts {
		if linkedTranscripts[tr.MessageID] {
			continue
		}
		dayKey := tr.OccurredAt.In(loc).Format(time.DateOnly)
		if dayKey < fromDate || dayKey > toDate {
			continue
		}
		if len(meetingsByDay[dayKey]) >= maxMeetingsPerDay {
			out.Truncated = true
			continue
		}
		meetingsByDay[dayKey] = append(meetingsByDay[dayKey], transcriptMeetingToEntry(tr, req.Scope))
	}
	for d := range meetingsByDay {
		slices.SortStableFunc(meetingsByDay[d], func(a, b Entry) int {
			if c := entryEffectiveTime(a, loc).Compare(entryEffectiveTime(b, loc)); c != 0 {
				return c
			}
			return cmp.Compare(a.Ref, b.Ref)
		})
	}

	notesByDay := make(map[string][]Entry, len(dates))
	if req.Scope.Owner {
		loopRes, err := loops.List(ctx, src.loopStore(), loops.Options{Limit: maxOpenLoops, Cache: src.LoopCache}, now)
		if err != nil {
			return err
		}
		for _, l := range loopRes.Loops {
			out.OpenLoops = append(out.OpenLoops, loopToEntry(l, req.Scope))
		}
		if loopRes.Truncated {
			out.Truncated = true
		}
		out.LoopsUnchecked = loopRes.Unchecked
		if loopRes.CoverageIncomplete {
			out.LoopsIncomplete = true
		}
		if loopRes.SkippedUnparseable > 0 {
			out.LoopsSkippedUnparseable = loopRes.SkippedUnparseable
		}
		for _, d := range dates {
			notes, err := dailyNoteEntries(ctx, src, d, loc, out)
			if err != nil {
				return err
			}
			notesByDay[d] = notes
		}
	} else {
		out.OmittedSections = append(out.OmittedSections, "open_loops", "notes")
	}

	// Render days newest-first; omit empty days unless a single date was explicitly requested.
	for _, d := range slices.Backward(dates) {
		m, b, n := meetingsByDay[d], burstsByDay[d], notesByDay[d]
		if len(m) == 0 && len(b) == 0 && len(n) == 0 && len(dates) > 1 {
			continue
		}
		out.Days = append(out.Days, Day{Date: d, Meetings: m, Bursts: b, Notes: n})
	}
	return nil
}

func dailyNoteEntries(ctx context.Context, src Sources, date string, loc *time.Location, out *Timeline) ([]Entry, error) {
	notes, err := src.Store.ListDailyNoteEntriesContext(ctx, date, maxNotesPerDay+1, 0)
	if err != nil {
		return nil, err
	}
	if len(notes) > maxNotesPerDay {
		out.Truncated = true
		notes = notes[:maxNotesPerDay]
	}
	var entries []Entry
	for _, n := range notes {
		entries = append(entries, noteToEntry(n, loc))
	}
	return entries, nil
}

func buildRelationship(ctx context.Context, src Sources, req Request, loc *time.Location, now time.Time, out *Timeline) error {
	if !req.Scope.Owner {
		return ErrForbidden
	}
	ref, err := parsePersonRef(req.With)
	if err != nil {
		return err
	}
	candidates, err := src.Store.ResolveTimelinePersonContext(ctx, ref.kind, ref.value, 11)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return ErrUnknownReference
	}
	if len(candidates) > 1 {
		converted := make([]Candidate, 0, min(len(candidates), 10))
		for _, c := range candidates[:min(len(candidates), 10)] {
			converted = append(converted, Candidate{
				PersonID:      c.PersonID,
				ParticipantID: c.ParticipantID,
				DisplayName:   c.DisplayName,
				Address:       c.Address,
			})
		}
		return &ErrAmbiguousReference{Candidates: converted}
	}

	target := candidates[0]
	header := &PersonHeader{
		PersonID:      target.PersonID,
		ParticipantID: target.ParticipantID,
		Name:          displayFallback(target.DisplayName, target.Address),
		Address:       target.Address,
	}

	if target.PersonID > 0 {
		if state, err := src.Store.ContactStateContext(ctx, target.PersonID, now); err == nil && !out.ActivityUninitialized {
			header.FirstContactAt = state.FirstContactAt
			header.LastContactAt = state.LastContactAt
			header.LastInboundAt = state.LastInboundAt
			header.LastOutboundAt = state.LastOutboundAt
			header.InteractionCount = state.InteractionCount
			header.InferredChannel = string(state.InferredChannel)
			header.CadenceStatus = state.CadenceStatus
			header.CadenceDueAt = state.CadenceDueAt
		}
		if brief, err := src.Store.GetPersonBriefContext(ctx, target.PersonID, 0); err == nil && brief != nil && strings.TrimSpace(brief.RenderedText) != "" {
			clipped := clipText(brief.RenderedText, maxBriefRunes)
			header.Brief = &clipped
		}
		if src.Agenda != nil {
			if agenda, err := src.Agenda.List(ctx, target.PersonID); err == nil {
				for _, item := range agenda.Items {
					title := strings.TrimSpace(item.Title)
					if title == "" {
						continue
					}
					if len(header.Agenda) >= maxAgendaItems {
						header.AgendaTruncated = true
						out.Truncated = true
						break
					}
					header.Agenda = append(header.Agenda, title)
				}
				if agenda.Truncated {
					header.AgendaTruncated = true
					out.Truncated = true
				}
			}
		}
		loopRes, err := loops.List(ctx, src.loopStore(), loops.Options{PersonID: target.PersonID, Limit: maxOpenLoops}, now)
		if err != nil {
			return err
		}
		for _, l := range loopRes.Loops {
			out.OpenLoops = append(out.OpenLoops, loopToEntry(l, req.Scope))
		}
		if loopRes.Truncated {
			out.Truncated = true
		}
		out.LoopsUnchecked = loopRes.Unchecked
		if loopRes.CoverageIncomplete {
			out.LoopsIncomplete = true
		}
		if loopRes.SkippedUnparseable > 0 {
			out.LoopsSkippedUnparseable = loopRes.SkippedUnparseable
		}
	}
	out.Person = header

	q := store.TimelineBurstQuery{
		PersonID:      target.PersonID,
		ParticipantID: target.ParticipantID,
		Descending:    true,
		Limit:         maxHistoryBursts,
	}
	if req.Date != "" || req.From != "" || req.To != "" || req.Days != 0 {
		fromDate, toDate, _, err := resolveDateWindow(req, loc, now)
		if err != nil {
			return err
		}
		q.FromDate, q.ToDate = fromDate, toDate
		out.Window = Window{From: fromDate, To: toDate}
	}
	page, err := src.Store.ListTimelineBurstsContext(ctx, q)
	if err != nil {
		return err
	}
	if page.Truncated {
		out.Truncated = true
	}
	for _, b := range page.Bursts {
		out.History = append(out.History, burstToEntry(b, req.Scope))
	}

	if target.PersonID > 0 || target.ParticipantID > 0 {
		pmPage, err := src.Store.ListTimelinePersonMeetingsContext(ctx, store.TimelinePersonMeetingQuery{
			PersonID:      target.PersonID,
			ParticipantID: target.ParticipantID,
			FromDate:      q.FromDate,
			ToDate:        q.ToDate,
			Location:      loc,
			Now:           now,
			Limit:         maxMeetingsPerDay,
		})
		if err != nil {
			return err
		}
		if pmPage.Truncated {
			out.Truncated = true
		}
		appendCalendarWarnings(out, pmPage.Unexpandable)
		for _, pm := range pmPage.Meetings {
			if pm.Occurrence != nil {
				out.History = append(out.History, meetingToEntry(*pm.Occurrence, pm.LinkedTranscriptIDs, req.Scope))
				continue
			}
			out.History = append(out.History, transcriptMeetingToEntry(pm, req.Scope))
		}
	}

	if target.PersonID > 0 {
		notes, err := src.Store.ListDailyNoteEntriesForPersonWindowContext(ctx, target.PersonID, q.FromDate, q.ToDate, maxNotesPerDay+1, 0)
		if err != nil {
			return err
		}
		if len(notes) > maxNotesPerDay {
			out.Truncated = true
			notes = notes[:maxNotesPerDay]
		}
		for _, n := range notes {
			out.History = append(out.History, noteToEntry(n, loc))
		}
	}

	slices.SortStableFunc(out.History, func(a, b Entry) int {
		if c := entryEffectiveTime(b, loc).Compare(entryEffectiveTime(a, loc)); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	if out.Window.From == "" && len(out.History) > 0 {
		out.Window = Window{
			From: EntryLocalDate(out.History[len(out.History)-1], loc),
			To:   EntryLocalDate(out.History[0], loc),
		}
	}
	return nil
}

func buildAnchor(ctx context.Context, src Sources, req Request, loc *time.Location, now time.Time, out *Timeline) error {
	if req.Date != "" || req.From != "" || req.To != "" || req.Days != 0 {
		return fmt.Errorf("%w: --around cannot be combined with --date, --from, --to, or --days", ErrInvalidRequest)
	}
	before := DefaultNeighbors
	if req.BeforeSet {
		before = req.Before
	}
	after := DefaultNeighbors
	if req.AfterSet {
		after = req.After
	}
	if before < 0 || before > MaxAnchorNeighbors || after < 0 || after > MaxAnchorNeighbors {
		return fmt.Errorf("%w: --before and --after must be between 0 and %d", ErrInvalidRequest, MaxAnchorNeighbors)
	}

	ref, err := parseAnchorRef(req.Around, loc)
	if err != nil {
		return err
	}

	var anchorTime time.Time
	var anchorEntry *Entry
	var anchorKind string
	var anchorMsgID int64
	switch ref.kind {
	case "msg":
		msg, err := src.Store.GetTimelineMessageContext(ctx, ref.id)
		if errors.Is(err, store.ErrMessageNotFound) {
			if out.ActivityUninitialized {
				return fmt.Errorf("%w: activity index has not been built yet", ErrActivityRebuildRequired)
			}
			return ErrUnknownReference
		}
		if err != nil {
			return err
		}
		if err := maskMessage(ctx, src, &msg); err != nil {
			return err
		}
		anchorTime = msg.OccurredAt
		anchorKind = "message"
		anchorMsgID = msg.ID
		e := messageToEntry(msg, req.Scope, true)
		anchorEntry = &e
	case "conv":
		latestID, err := src.Store.LatestTimelineMessageInConversationContext(ctx, ref.id)
		if errors.Is(err, store.ErrMessageNotFound) {
			if out.ActivityUninitialized {
				return fmt.Errorf("%w: activity index has not been built yet", ErrActivityRebuildRequired)
			}
			return ErrUnknownReference
		}
		if err != nil {
			return err
		}
		msg, err := src.Store.GetTimelineMessageContext(ctx, latestID)
		if errors.Is(err, store.ErrMessageNotFound) {
			if out.ActivityUninitialized {
				return fmt.Errorf("%w: activity index has not been built yet", ErrActivityRebuildRequired)
			}
			return ErrUnknownReference
		}
		if err != nil {
			return err
		}
		if err := maskMessage(ctx, src, &msg); err != nil {
			return err
		}
		anchorTime = msg.OccurredAt
		anchorKind = "conversation"
		anchorMsgID = msg.ID
		e := messageToEntry(msg, req.Scope, true)
		anchorEntry = &e
	case "evt":
		if !req.Scope.Owner && !req.Scope.AllowCalendar {
			return ErrForbidden
		}
		occ, err := src.Store.GetCalendarOccurrenceContext(ctx, ref.raw)
		if errors.Is(err, store.ErrCalendarOccurrenceNotFound) {
			return ErrUnknownReference
		}
		if errors.Is(err, store.ErrMeetingOccurrenceRequired) || errors.Is(err, store.ErrInvalidActivityRequest) {
			return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		if err != nil {
			return err
		}
		occSlice := []calendarwindow.CalendarOccurrence{occ}
		if err := maskCalendarOccurrences(ctx, src, occSlice); err != nil {
			return err
		}
		occ = occSlice[0]
		linked, err := src.Store.ResolveTimelineMeetingsContext(ctx, occSlice)
		if err != nil {
			return err
		}
		anchorTime = occurrenceEffectiveTime(occ, loc)
		anchorKind = "meeting"
		e := meetingToEntry(occ, linked[occ.Ref], req.Scope)
		e.Anchor = true
		anchorEntry = &e
	case "date", "datetime":
		anchorTime = ref.at
		anchorKind = ref.kind
	}
	if anchorTime.IsZero() {
		anchorTime = now
	}
	out.Anchor = &Anchor{Ref: ref.raw, Kind: anchorKind, Time: anchorTime}

	anchorLocal := anchorTime.In(loc)
	anchorCivil := time.Date(anchorLocal.Year(), anchorLocal.Month(), anchorLocal.Day(), 0, 0, 0, 0, time.UTC)
	fromBound := anchorCivil.AddDate(0, 0, -anchorLookbackDay).Format(time.DateOnly)
	toBound := anchorCivil.AddDate(0, 0, anchorLookbackDay).Format(time.DateOnly)
	anchorDate := anchorCivil.Format(time.DateOnly)
	beforeToDate := anchorCivil.AddDate(0, 0, 1).Format(time.DateOnly)
	afterFromDate := anchorCivil.AddDate(0, 0, -1).Format(time.DateOnly)

	entries := make([]Entry, 0, before+after+1)
	var prevBursts, nextBursts []store.TimelineBurst
	if before > 0 {
		prev, err := src.Store.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{
			FromDate:              fromBound,
			ToDate:                beforeToDate,
			OccurredBefore:        &anchorTime,
			OccurredBeforeID:      anchorMsgID,
			OccurredBeforeOrEqual: anchorMsgID == 0 && after == 0,
			Descending:            true,
			Limit:                 before,
		})
		if err != nil {
			return err
		}
		if err := maskBursts(ctx, src, prev.Bursts); err != nil {
			return err
		}
		prevBursts = prev.Bursts
	}
	if after > 0 {
		next, err := src.Store.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{
			FromDate:             afterFromDate,
			ToDate:               toBound,
			OccurredAfter:        &anchorTime,
			OccurredAfterID:      anchorMsgID,
			OccurredAfterOrEqual: anchorMsgID == 0,
			Descending:           false,
			Limit:                after,
		})
		if err != nil {
			return err
		}
		if err := maskBursts(ctx, src, next.Bursts); err != nil {
			return err
		}
		nextBursts = next.Bursts
	}
	for _, b := range slices.Backward(prevBursts) {
		entries = append(entries, burstToEntry(b, req.Scope))
	}
	if anchorEntry != nil {
		entries = append(entries, *anchorEntry)
	}
	for _, b := range nextBursts {
		entries = append(entries, burstToEntry(b, req.Scope))
	}

	if before > 0 || after > 0 {
		spanStart, spanEnd := anchorTime.Add(-24*time.Hour), anchorTime.Add(24*time.Hour)
		if len(entries) > 0 {
			firstTime := entryEffectiveTime(entries[0], loc)
			if firstTime.Before(spanStart) {
				spanStart = firstTime
			}
			lastTime := entryEffectiveTime(entries[len(entries)-1], loc)
			if lastTime.After(spanEnd) {
				spanEnd = lastTime
			}
		}
		linkedTranscripts := make(map[int64]bool)
		if anchorMsgID > 0 {
			linkedTranscripts[anchorMsgID] = true
		}
		if anchorEntry != nil && anchorEntry.Meeting != nil {
			for _, id := range anchorEntry.Meeting.LinkedTranscriptIDs {
				linkedTranscripts[id] = true
			}
		}
		meetingEntries := make([]Entry, 0, maxMeetingsPerDay)
		if req.Scope.Owner || req.Scope.AllowCalendar {
			occPage, err := src.Store.ListCalendarOccurrencesContext(ctx, spanStart, spanEnd)
			if err != nil {
				return err
			}
			appendCalendarWarnings(out, occPage.Unexpandable)
			filtered := make([]calendarwindow.CalendarOccurrence, 0, len(occPage.Occurrences))
			for _, occ := range occPage.Occurrences {
				if omittedOccurrence(occ) {
					continue
				}
				if anchorEntry != nil && anchorEntry.Kind == "meeting" && occ.Ref == anchorEntry.Ref {
					continue
				}
				filtered = append(filtered, occ)
			}
			// Keep the meetings closest to the anchor when capping to maxMeetingsPerDay.
			if len(filtered) > maxMeetingsPerDay {
				out.Truncated = true
				slices.SortStableFunc(filtered, func(a, b calendarwindow.CalendarOccurrence) int {
					at := occurrenceEffectiveTime(a, loc)
					bt := occurrenceEffectiveTime(b, loc)
					da := at.Sub(anchorTime)
					if da < 0 {
						da = -da
					}
					db := bt.Sub(anchorTime)
					if db < 0 {
						db = -db
					}
					if c := cmp.Compare(da, db); c != 0 {
						return c
					}
					return at.Compare(bt)
				})
				filtered = filtered[:maxMeetingsPerDay]
			}
			if err := maskCalendarOccurrences(ctx, src, filtered); err != nil {
				return err
			}
			linked, err := src.Store.ResolveTimelineMeetingsContext(ctx, filtered)
			if err != nil {
				return err
			}
			for _, ids := range linked {
				for _, id := range ids {
					linkedTranscripts[id] = true
				}
			}
			for _, occ := range filtered {
				meetingEntries = append(meetingEntries, meetingToEntry(occ, linked[occ.Ref], req.Scope))
			}
		} else {
			out.OmittedSections = append(out.OmittedSections, "meetings")
		}

		// Read source-scoped standalone transcripts independently of calendar
		// permission, excluding already-represented transcripts in SQL before LIMIT.
		excludeTranscriptIDs := sortedMapKeys(linkedTranscripts)
		transcripts := make([]store.TimelinePersonMeeting, 0, maxMeetingsPerDay*2)
		if before > 0 {
			beforeTr, trTrunc, err := src.Store.ListTimelineTranscriptsContext(ctx, store.TimelineTranscriptQuery{
				OccurredAfter:         &spanStart,
				OccurredAfterOrEqual:  true,
				OccurredBefore:        &anchorTime,
				OccurredBeforeID:      anchorMsgID,
				OccurredBeforeOrEqual: anchorMsgID == 0 && after == 0,
				ExcludeIDs:            excludeTranscriptIDs,
				Descending:            true,
				Limit:                 maxMeetingsPerDay,
			})
			if err != nil {
				return err
			}
			if trTrunc {
				out.Truncated = true
			}
			transcripts = append(transcripts, beforeTr...)
		}
		if after > 0 {
			afterTr, trTrunc, err := src.Store.ListTimelineTranscriptsContext(ctx, store.TimelineTranscriptQuery{
				OccurredAfter:         &anchorTime,
				OccurredAfterID:       anchorMsgID,
				OccurredAfterOrEqual:  anchorMsgID == 0,
				OccurredBefore:        &spanEnd,
				OccurredBeforeOrEqual: true,
				ExcludeIDs:            excludeTranscriptIDs,
				Descending:            false,
				Limit:                 maxMeetingsPerDay,
			})
			if err != nil {
				return err
			}
			if trTrunc {
				out.Truncated = true
			}
			transcripts = append(transcripts, afterTr...)
		}
		if err := maskTranscripts(ctx, src, transcripts); err != nil {
			return err
		}
		for _, tr := range transcripts {
			if linkedTranscripts[tr.MessageID] {
				continue
			}
			trRef := fmt.Sprintf("msg:%d", tr.MessageID)
			if anchorEntry != nil && anchorEntry.Ref == trRef {
				continue
			}
			meetingEntries = append(meetingEntries, transcriptMeetingToEntry(tr, req.Scope))
		}
		if len(meetingEntries) > maxMeetingsPerDay {
			out.Truncated = true
			slices.SortStableFunc(meetingEntries, func(a, b Entry) int {
				at := entryEffectiveTime(a, loc)
				bt := entryEffectiveTime(b, loc)
				da := at.Sub(anchorTime)
				if da < 0 {
					da = -da
				}
				db := bt.Sub(anchorTime)
				if db < 0 {
					db = -db
				}
				if c := cmp.Compare(da, db); c != 0 {
					return c
				}
				return at.Compare(bt)
			})
			meetingEntries = meetingEntries[:maxMeetingsPerDay]
		}
		entries = append(entries, meetingEntries...)
	}

	slices.SortStableFunc(entries, func(a, b Entry) int {
		if c := entryEffectiveTime(a, loc).Compare(entryEffectiveTime(b, loc)); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	if req.Scope.Owner {
		dates := map[string]bool{cmp.Or(ref.date, anchorDate): true}
		for _, e := range entries {
			dates[EntryLocalDate(e, loc)] = true
		}
		entries, err = appendNotesByTime(ctx, src, entries, dates, loc, out)
		if err != nil {
			return err
		}
	} else {
		out.OmittedSections = append(out.OmittedSections, "notes")
	}
	out.History = entries
	if len(entries) > 0 {
		out.Window = Window{
			From: EntryLocalDate(entries[0], loc),
			To:   EntryLocalDate(entries[len(entries)-1], loc),
		}
	} else {
		out.Window = Window{From: anchorDate, To: anchorDate}
	}
	return nil
}

// appendNotesByTime adds the daily notes for dates to entries and orders the
// result by time. The sort is stable, so entries at the same time keep their
// order and come before notes.
func appendNotesByTime(ctx context.Context, src Sources, entries []Entry, dates map[string]bool, loc *time.Location, out *Timeline) ([]Entry, error) {
	for _, date := range slices.Sorted(maps.Keys(dates)) {
		notes, err := dailyNoteEntries(ctx, src, date, loc, out)
		if err != nil {
			return nil, err
		}
		entries = append(entries, notes...)
	}
	slices.SortStableFunc(entries, func(a, b Entry) int {
		return entryEffectiveTime(a, loc).Compare(entryEffectiveTime(b, loc))
	})
	return entries, nil
}

func burstToEntry(b store.TimelineBurst, scope Scope) Entry {
	people := make([]Person, 0, len(b.Counterparts))
	for _, c := range b.Counterparts {
		people = append(people, Person{
			PersonID:      c.PersonID,
			ParticipantID: c.ParticipantID,
			Name:          displayFallback(c.DisplayName, c.Address),
			Address:       c.Address,
		})
	}
	open := make([]Open, 0, 2)
	if b.ConversationID > 0 {
		open = append(open, Open{Tool: "list_messages", Args: map[string]any{"conversation_id": b.ConversationID}})
	}
	if b.AnchorMessageID > 0 {
		open = append(open, Open{Tool: "get_message", Args: map[string]any{"id": b.AnchorMessageID}})
	}
	snippet := UntrustedText{}
	if !b.HiddenText {
		text := b.Snippet
		if strings.TrimSpace(text) == "" {
			text = b.Subject
		}
		snippet = clipText(text, maxSnippetRunes)
	}
	ref := fmt.Sprintf("msg:%d", b.AnchorMessageID)
	if b.ConversationID > 0 {
		ref = fmt.Sprintf("conv:%d", b.ConversationID)
	}
	return Entry{
		Kind:       "burst",
		Ref:        ref,
		AnchorRef:  fmt.Sprintf("msg:%d", b.AnchorMessageID),
		Time:       b.LastAt,
		Open:       filterOpenTargets(open, scope),
		HiddenText: b.HiddenText,
		Burst: &BurstEntry{
			Channel:           string(b.Channel),
			ConversationTitle: conversationTitle(b.ConversationType, b.ConversationTitle, people),
			People:            people,
			Inbound:           b.Inbound,
			Outbound:          b.Outbound,
			MessageCount:      b.MessageCount,
			FirstAt:           b.FirstAt,
			LastAt:            b.LastAt,
			Subject:           strings.TrimSpace(b.Subject),
			Snippet:           snippet,
			AnchorMessageID:   b.AnchorMessageID,
		},
	}
}

func messageToEntry(m store.TimelineMessage, scope Scope, anchor bool) Entry {
	people := make([]Person, 0, len(m.Counterparts))
	for _, c := range m.Counterparts {
		people = append(people, Person{
			PersonID:      c.PersonID,
			ParticipantID: c.ParticipantID,
			Name:          displayFallback(c.DisplayName, c.Address),
			Address:       c.Address,
		})
	}
	open := []Open{{Tool: "get_message", Args: map[string]any{"id": m.ID}}}
	if m.ConversationID > 0 {
		open = append(open, Open{Tool: "list_messages", Args: map[string]any{"conversation_id": m.ConversationID}})
	}
	snippet := UntrustedText{}
	if !m.HiddenText {
		text := m.Snippet
		if strings.TrimSpace(text) == "" {
			text = m.Subject
		}
		snippet = clipText(text, maxSnippetRunes)
	}
	ref := fmt.Sprintf("msg:%d", m.ID)
	return Entry{
		Kind:       "message",
		Ref:        ref,
		AnchorRef:  ref,
		Time:       m.OccurredAt,
		Open:       filterOpenTargets(open, scope),
		Anchor:     anchor,
		HiddenText: m.HiddenText,
		Message: &MessageEntry{
			Channel:           string(m.Channel),
			ConversationTitle: conversationTitle(m.ConversationType, m.ConversationTitle, people),
			Direction:         string(m.Direction),
			People:            people,
			Subject:           strings.TrimSpace(m.Subject),
			Snippet:           snippet,
		},
	}
}

func meetingToEntry(occ calendarwindow.CalendarOccurrence, transcriptIDs []int64, scope Scope) Entry {
	attendees := make([]Person, 0, len(occ.Attendees))
	for _, a := range occ.Attendees {
		attendees = append(attendees, Person{
			Name:    displayFallback(a.DisplayName, a.Email),
			Address: a.Email,
		})
	}
	open := make([]Open, 0, 1+len(transcriptIDs))
	if occ.Ref != "" && (scope.Owner || scope.AllowCalendar) {
		open = append(open, Open{Tool: "get_meeting_record", Args: map[string]any{"ref": occ.Ref}})
	}
	for _, id := range transcriptIDs {
		open = append(open, Open{Tool: "get_message", Args: map[string]any{"id": id}})
	}
	ref := occ.Ref
	if ref == "" {
		ref = fmt.Sprintf("evt:%d", occ.MessageID)
	}
	startDate, endDate := "", ""
	if occ.AllDay {
		startDate = occ.StartDate
		endDate = occ.EndDate
	}
	return Entry{
		Kind:      "meeting",
		Ref:       ref,
		AnchorRef: ref,
		Time:      occ.Start.UTC(),
		Open:      filterOpenTargets(open, scope),
		Meeting: &MeetingEntry{
			Title:               clipText(occ.Subject, maxSnippetRunes),
			Start:               occ.Start.UTC(),
			End:                 occ.End.UTC(),
			AllDay:              occ.AllDay,
			StartDate:           startDate,
			EndDate:             endDate,
			Status:              occ.Status,
			EventType:           occ.EventType,
			Attendees:           attendees,
			LinkedTranscriptIDs: transcriptIDs,
		},
	}
}

func loopToEntry(l loops.Loop, scope Scope) Entry {
	open := make([]Open, 0, 2)
	if l.ConversationID > 0 {
		open = append(open, Open{Tool: "list_messages", Args: map[string]any{"conversation_id": l.ConversationID}})
	}
	if l.Anchor.ID > 0 {
		open = append(open, Open{Tool: "get_message", Args: map[string]any{"id": l.Anchor.ID}})
	}
	ref := fmt.Sprintf("conv:%d", l.ConversationID)
	anchorRef := fmt.Sprintf("msg:%d", l.Anchor.ID)
	return Entry{
		Kind:      "loop",
		Ref:       ref,
		AnchorRef: anchorRef,
		Time:      l.OwedSince.UTC(),
		Open:      filterOpenTargets(open, scope),
		Loop: &LoopEntry{
			Kind:    l.Kind,
			Channel: string(l.Channel),
			Person: Person{
				PersonID:      l.Counterparty.PersonID,
				ParticipantID: l.Counterparty.ParticipantID,
				Name:          displayFallback(l.Counterparty.DisplayName, l.Counterparty.Address),
				Address:       l.Counterparty.Address,
			},
			OwedSince: l.OwedSince.UTC(),
			Summary:   clipText(l.Summary, maxSnippetRunes),
		},
	}
}

func noteToEntry(n store.DailyNoteEntry, loc *time.Location) Entry {
	ref := fmt.Sprintf("note:%d", n.ID)
	noteTime := n.CreatedAt.UTC()
	if loc == nil {
		loc = time.UTC
	}
	if n.LocalDate != "" && (noteTime.IsZero() || noteTime.In(loc).Format(time.DateOnly) != n.LocalDate) {
		if boundary, _, err := calrecur.CivilDateBoundary(n.LocalDate, loc); err == nil {
			noteTime = boundary.UTC()
		}
	}
	return Entry{
		Kind:      "note",
		Ref:       ref,
		AnchorRef: n.LocalDate,
		Time:      noteTime,
		Open:      []Open{},
		Note: &NoteEntry{
			Author: n.Author,
			Body:   clipText(n.Body, maxSnippetRunes),
		},
	}
}

func filterOpenTargets(targets []Open, scope Scope) []Open {
	if scope.Owner {
		if targets == nil {
			return []Open{}
		}
		return targets
	}
	allowed := make(map[string]bool, len(scope.OpenTools))
	for _, tool := range scope.OpenTools {
		allowed[tool] = true
	}
	filtered := make([]Open, 0, len(targets))
	for _, target := range targets {
		if target.Tool == "get_meeting_record" && !scope.AllowCalendar {
			continue
		}
		if allowed[target.Tool] {
			filtered = append(filtered, target)
		}
	}
	return filtered
}

func maskBursts(ctx context.Context, src Sources, bursts []store.TimelineBurst) error {
	if src.MaskMessages == nil || len(bursts) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(bursts))
	for _, b := range bursts {
		if b.AnchorMessageID > 0 {
			ids = append(ids, b.AnchorMessageID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	withheld, err := src.MaskMessages(ctx, ids)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationUnavailable, err)
	}
	for i := range bursts {
		if withheld[bursts[i].AnchorMessageID] {
			if bursts[i].ConversationTitle != "" {
				bursts[i].ConversationTitle = verification.Masked
			}
			bursts[i].Subject = verification.Masked
			bursts[i].Snippet = verification.Masked
		}
	}
	return nil
}

func maskMessage(ctx context.Context, src Sources, msg *store.TimelineMessage) error {
	if src.MaskMessages == nil || msg == nil || msg.ID <= 0 {
		return nil
	}
	withheld, err := src.MaskMessages(ctx, []int64{msg.ID})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationUnavailable, err)
	}
	if withheld[msg.ID] {
		if msg.ConversationTitle != "" {
			msg.ConversationTitle = verification.Masked
		}
		msg.Subject = verification.Masked
		msg.Snippet = verification.Masked
	}
	return nil
}

func maskCalendarOccurrences(ctx context.Context, src Sources, occs []calendarwindow.CalendarOccurrence) error {
	if src.MaskCalendarOccurrences == nil || len(occs) == 0 {
		return nil
	}
	if err := src.MaskCalendarOccurrences(ctx, occs); err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationUnavailable, err)
	}
	return nil
}

func maskTranscripts(ctx context.Context, src Sources, transcripts []store.TimelinePersonMeeting) error {
	if src.MaskMessages == nil || len(transcripts) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(transcripts))
	for _, tr := range transcripts {
		if tr.MessageID > 0 {
			ids = append(ids, tr.MessageID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	withheld, err := src.MaskMessages(ctx, ids)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationUnavailable, err)
	}
	for i := range transcripts {
		if withheld[transcripts[i].MessageID] {
			transcripts[i].Subject = verification.Masked
		}
	}
	return nil
}

func transcriptMeetingToEntry(pm store.TimelinePersonMeeting, scope Scope) Entry {
	ref := fmt.Sprintf("msg:%d", pm.MessageID)
	open := make([]Open, 0, 2)
	if scope.Owner || scope.AllowCalendar {
		open = append(open, Open{Tool: "get_meeting_record", Args: map[string]any{"ref": ref}})
	}
	open = append(open, Open{Tool: "get_message", Args: map[string]any{"id": pm.MessageID}})
	return Entry{
		Kind:      "meeting",
		Ref:       ref,
		AnchorRef: ref,
		Time:      pm.OccurredAt.UTC(),
		Open:      filterOpenTargets(open, scope),
		Meeting: &MeetingEntry{
			Title:               clipText(pm.Subject, maxSnippetRunes),
			Start:               pm.OccurredAt.UTC(),
			LinkedTranscriptIDs: []int64{pm.MessageID},
		},
	}
}

// occurrenceDatesInWindow returns every local date in [fromDate, toDate]
// occupied by occ, honoring exclusive all-day EndDate and half-open timed [Start, End).
// occurrenceEffectiveTime resolves an all-day event's civil StartDate at the
// activity timezone boundary so differing calendar and activity timezones do
// not shift it onto the previous or next day. Timed events keep occ.Start.UTC().
func occurrenceEffectiveTime(occ calendarwindow.CalendarOccurrence, loc *time.Location) time.Time {
	if occ.AllDay && occ.StartDate != "" {
		if boundary, _, err := calrecur.CivilDateBoundary(occ.StartDate, loc); err == nil {
			return boundary.UTC()
		}
	}
	return occ.Start.UTC()
}

func entryEffectiveTime(e Entry, loc *time.Location) time.Time {
	if e.Kind == "meeting" && e.Meeting != nil && e.Meeting.AllDay && e.Meeting.StartDate != "" {
		if boundary, _, err := calrecur.CivilDateBoundary(e.Meeting.StartDate, loc); err == nil {
			return boundary.UTC()
		}
	}
	return e.Time
}

// EntryLocalDate returns the local calendar date an entry belongs to. All-day
// meetings use their calendar start date, which has no time zone.
func EntryLocalDate(e Entry, loc *time.Location) string {
	if e.Kind == "meeting" && e.Meeting != nil && e.Meeting.AllDay && e.Meeting.StartDate != "" {
		return e.Meeting.StartDate
	}
	return e.Time.In(loc).Format(time.DateOnly)
}

func occurrenceDatesInWindow(occ calendarwindow.CalendarOccurrence, fromDate, toDate string, loc *time.Location) []string {
	var firstStr, lastStr string
	if occ.AllDay {
		firstStr = occ.StartDate
		if firstStr == "" {
			firstStr = occ.Start.In(loc).Format(time.DateOnly)
		}
		lastStr = firstStr
		if occ.EndDate != "" && occ.EndDate > firstStr {
			if endParsed, err := time.Parse(time.DateOnly, occ.EndDate); err == nil {
				lastStr = endParsed.AddDate(0, 0, -1).Format(time.DateOnly)
			}
		}
	} else {
		firstStr = occ.Start.In(loc).Format(time.DateOnly)
		lastStr = firstStr
		if !occ.End.IsZero() && occ.End.After(occ.Start) {
			lastStr = occ.End.Add(-time.Nanosecond).In(loc).Format(time.DateOnly)
		}
	}
	if lastStr < fromDate || firstStr > toDate {
		return nil
	}
	if firstStr < fromDate {
		firstStr = fromDate
	}
	if lastStr > toDate {
		lastStr = toDate
	}
	startDay, err := time.Parse(time.DateOnly, firstStr)
	if err != nil {
		return nil
	}
	endDay, err := time.Parse(time.DateOnly, lastStr)
	if err != nil {
		return nil
	}
	var out []string
	for d := startDay; !d.After(endDay); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format(time.DateOnly))
	}
	return out
}

func sortedMapKeys(m map[int64]bool) []int64 {
	if len(m) == 0 {
		return nil
	}
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func appendCalendarWarnings(out *Timeline, unexpandable []calendarwindow.CalendarUnexpandable) {
	if len(unexpandable) == 0 {
		return
	}
	seen := make(map[string]bool, len(out.CalendarWarnings))
	for _, existing := range out.CalendarWarnings {
		seen[existing.Ref] = true
	}
	for _, u := range unexpandable {
		ref := fmt.Sprintf("evt:%d", u.MessageID)
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out.CalendarWarnings = append(out.CalendarWarnings, CalendarWarning{
			Ref:    ref,
			Reason: u.Reason,
		})
	}
}

// conversationTitle returns the chat name that identifies an entry: a group's
// or channel's, or another chat's when no person is known. Email has none, and
// neither does a name that only repeats the listed people.
func conversationTitle(conversationType, title string, people []Person) string {
	switch strings.ToLower(conversationType) {
	case "group_chat", "channel":
	case "direct_chat", "chat":
		if len(people) > 0 {
			return ""
		}
	default:
		return ""
	}
	name := clipText(title, maxSnippetRunes).Text
	if len(people) > 0 && name == joinPeople(people) {
		return ""
	}
	return name
}

// omittedOccurrence reports whether a calendar occurrence is left out of
// timeline lists: it is off, or it records where the owner works.
func omittedOccurrence(occ calendarwindow.CalendarOccurrence) bool {
	return strings.EqualFold(occ.Status, "cancelled") || occ.DeletedFromSource ||
		occ.EventType == calendarwindow.CalendarEventTypeWorkingLocation
}

func displayFallback(name, address string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(address); trimmed != "" {
		return trimmed
	}
	return "Unknown"
}

func clipText(raw string, maxRunes int) UntrustedText {
	cleaned := strings.ToValidUTF8(raw, "\uFFFD")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if maxRunes <= 0 {
		return UntrustedText{Text: cleaned}
	}
	if short := textcut.PrefixRunes(cleaned, maxRunes); short != cleaned {
		return UntrustedText{Text: short + "…", Truncated: true}
	}
	return UntrustedText{Text: cleaned}
}
