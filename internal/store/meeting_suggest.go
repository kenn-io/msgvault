package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

type MeetingSuggestion struct {
	TitleMessageID  int64 `json:"-"`
	TitleOriginID   int64 `json:"-"`
	TitleWithheld   bool  `json:"-"`
	eventEndpoint   meetinglink.Endpoint
	rankOverlap     int
	allDay          bool
	Ref             string    `json:"ref" doc:"Calendar event reference; the suggestion when the seed is a note"`
	MemberMessageID int64     `json:"member_message_id" doc:"Meeting note ID; the suggestion when the seed is an event"`
	Title           string    `json:"title" doc:"Title of the suggested event or note"`
	Start           time.Time `json:"start" doc:"Start of the suggested event or note"`
	OverlapMinutes  int       `json:"overlap_minutes"`
	SharedAttendees int       `json:"shared_attendees"`
	TitleTokens     int       `json:"title_tokens"`
}

func (s *Store) suggestionIntervalExpressions() (start, duration string) {
	start = "COALESCE(m.sent_at, m.received_at, m.internal_date)"
	duration = "COALESCE(d.duration_seconds, 1800)"
	return start, duration
}

type MeetingSuggestionPage struct {
	Suggestions  []MeetingSuggestion                   `json:"suggestions"`
	Unexpandable []calendarwindow.CalendarUnexpandable `json:"unexpandable"`
}

type suggestMember struct {
	ID            int64
	Title         string
	Start, End    time.Time
	Emails        map[string]bool
	DurationKnown bool
}

func rankMeetingSuggestion(member suggestMember, event calendarwindow.CalendarOccurrence) (MeetingSuggestion, bool) {
	if event.Status == calendarwindow.CancelledStatus || event.Start.IsZero() || event.End.IsZero() || member.Start.IsZero() {
		return MeetingSuggestion{}, false
	}
	start, end := member.Start, member.End
	if event.Start.After(start) {
		start = event.Start
	}
	if event.End.Before(end) {
		end = event.End
	}
	if !end.After(start) {
		return MeetingSuggestion{}, false
	}
	result := MeetingSuggestion{Ref: event.Ref, allDay: event.AllDay, MemberMessageID: member.ID, OverlapMinutes: int((end.Sub(start)-1)/time.Minute) + 1}
	if member.DurationKnown {
		result.rankOverlap = result.OverlapMinutes
	}
	seen := map[string]bool{}
	for _, attendee := range event.Attendees {
		email := strings.ToLower(strings.TrimSpace(attendee.Email))
		if attendee.Role != "room" && !attendee.IsCopySelf && attendee.RSVP != "declined" && email != "" && member.Emails[email] && !seen[email] {
			seen[email] = true
			result.SharedAttendees++
		}
	}
	tokens := uniqueChatTokens(member.Title)
	for _, token := range uniqueChatTokens(event.Subject) {
		if slices.Contains(tokens, token) {
			result.TitleTokens++
		}
	}
	return result, true
}

func (s *Store) suggestionMembers(ctx context.Context, ids []int64) ([]suggestMember, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	r := s.db
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	args := appendInt64Args(nil, ids)
	args = append(args, scopeArgs...)
	start, duration := s.suggestionIntervalExpressions()
	rows, err := r.QueryContext(ctx, `SELECT m.id,COALESCE(m.subject,''),`+start+`,`+duration+`,d.duration_seconds FROM messages m LEFT JOIN meeting_details d ON d.message_id=m.id WHERE m.message_type='meeting_transcript' AND m.deleted_at IS NULL AND m.id IN (`+placeholders(len(ids))+`)`+scope+` ORDER BY m.id`, args...)
	if err != nil {
		return nil, err
	}
	var members []suggestMember
	for rows.Next() {
		var m suggestMember
		var start nullableTimestamp
		var duration float64
		var knownDuration sql.NullFloat64
		if err := rows.Scan(&m.ID, &m.Title, &start, &duration, &knownDuration); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if start.Valid {
			m.Start = start.Time
			m.End = m.Start.Add(time.Duration(duration * float64(time.Second)))
		}
		m.DurationKnown = knownDuration.Valid
		members = append(members, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	participants, err := loadMeetingContextParticipantsPage(ctx, r, ids)
	if err != nil {
		return nil, err
	}
	for i := range members {
		members[i].Emails = map[string]bool{}
		for _, p := range participants[members[i].ID] {
			if email := strings.ToLower(strings.TrimSpace(p.Email)); email != "" {
				members[i].Emails[email] = true
			}
		}
	}
	return members, nil
}

func (s *Store) SuggestMeetingLinksContext(ctx context.Context, ref meetinglink.Ref, limit int, withheld func(context.Context, []int64) (map[int64]bool, error)) (MeetingSuggestionPage, error) {
	return s.suggestMeetingLinksContext(ctx, ref, limit, withheld, calrecur.RequestReadBudget)
}

func (s *Store) suggestMeetingLinksContext(ctx context.Context, ref meetinglink.Ref, limit int, withheld func(context.Context, []int64) (map[int64]bool, error), budget int) (MeetingSuggestionPage, error) {
	page := MeetingSuggestionPage{Suggestions: []MeetingSuggestion{}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return page, err
	}
	defer release()
	id, found, err := s.resolveMeetingMessage(ctx, ref.MessageID)
	if err != nil {
		return page, err
	}
	if !found {
		return page, sql.ErrNoRows
	}
	ref.MessageID = id
	var candidates []MeetingSuggestion
	seedIDs := []int64{ref.MessageID}
	if ref.Kind == meetinglink.Message {
		members, err := s.suggestionMembers(ctx, []int64{ref.MessageID})
		if err != nil {
			return page, err
		}
		if len(members) == 0 {
			return page, sql.ErrNoRows
		}
		member := members[0]
		if member.Start.IsZero() || !member.End.After(member.Start) {
			return page, nil
		}
		events, err := s.listCalendarOccurrences(ctx, member.Start, member.End, false)
		if err != nil {
			return page, err
		}
		page.Unexpandable = events.Unexpandable
		for _, event := range events.Occurrences {
			if item, ok := rankMeetingSuggestion(member, event); ok {
				item.Title = event.Subject
				item.TitleMessageID = event.MessageID
				item.TitleOriginID = event.Row.SubjectOriginID
				item.Start = event.Start
				candidates = append(candidates, item)
			}
		}
	} else {
		record, err := s.MeetingRecordContext(ctx, ref)
		if err != nil {
			return page, err
		}
		page.Unexpandable = record.Unexpandable
		var seed *MeetingLink
		for i := range record.Links {
			occurrence := record.Links[i].occurrence
			if record.Links[i].Ref == meetinglink.FromRef(ref).Reference() || ref.Identity != (calrecur.Identity{}) && occurrence.SeriesMessageID == ref.MessageID && occurrence.Original.AllDay == ref.Identity.AllDay && (ref.Identity.AllDay && occurrence.Original.Date == ref.Identity.Date || !ref.Identity.AllDay && occurrence.Original.Instant.Equal(ref.Identity.Instant)) {
				seed = &record.Links[i]
				break
			}
			if seed == nil && record.Links[i].MessageID == ref.MessageID {
				seed = &record.Links[i]
			}
		}
		if seed == nil {
			return page, sql.ErrNoRows
		}
		if seed.Start == nil || seed.End == nil || seed.Status == calendarwindow.CancelledStatus {
			return page, nil
		}
		seedIDs = []int64{seed.MessageID}
		if seed.SubjectOriginID != 0 {
			seedIDs = append(seedIDs, seed.SubjectOriginID)
		}
		event := seed.occurrence
		r := s.db
		scope, args := sourceScopeClause(ctx, "m.source_id")
		startExpr, duration := s.suggestionIntervalExpressions()
		endExpr := startExpr + " + (" + duration + ") * interval '1 second'"
		startBound, endBound := "?", "?"
		if !s.IsPostgreSQL() {
			startExpr = "julianday(" + startExpr + ")"
			endExpr = startExpr + " + (" + duration + ") / 86400.0"
			startBound, endBound = "julianday(?) + 1.0 / 86400", "julianday(?) - 1.0 / 86400"
		}
		candidateCap := 2000
		if s.meetingSuggestionCandidateCapOverride > 0 {
			candidateCap = s.meetingSuggestionCandidateCapOverride
		}
		values := []any{*seed.End, *seed.Start}
		values = append(values, args...)
		values = append(values, candidateCap+1)
		rows, err := r.QueryContext(ctx, `SELECT m.id FROM messages m LEFT JOIN meeting_details d ON d.message_id=m.id WHERE m.message_type='meeting_transcript' AND m.deleted_at IS NULL AND `+duration+` > 0 AND `+startExpr+` < `+startBound+` AND `+endExpr+` > `+endBound+scope+` ORDER BY m.id LIMIT ?`, values...)
		if err != nil {
			return page, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return page, err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return page, err
		}
		if len(ids) > candidateCap {
			return page, calendarwindow.ErrQueryTooBroad
		}
		for i := 0; i < len(ids); i += 400 {
			members, err := s.suggestionMembers(ctx, ids[i:min(i+400, len(ids))])
			if err != nil {
				return page, err
			}
			for _, member := range members {
				if item, ok := rankMeetingSuggestion(member, event); ok {
					item.Title = member.Title
					item.TitleMessageID = member.ID
					item.Start = member.Start
					candidates = append(candidates, item)
				}
			}
		}
	}
	verdicts := map[int64]bool{}
	classify := func(ids []int64) error {
		var pending []int64
		queued := map[int64]bool{}
		for _, id := range ids {
			if _, found := verdicts[id]; id != 0 && !found && !queued[id] {
				queued[id] = true
				pending = append(pending, id)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		results, err := withheld(ctx, pending)
		if err != nil {
			return err
		}
		for _, id := range pending {
			verdicts[id] = results[id]
		}
		return nil
	}
	if withheld != nil {
		ids := append([]int64(nil), seedIDs...)
		for _, candidate := range candidates {
			if candidate.TitleTokens > 0 {
				ids = append(ids, candidate.TitleMessageID)
				if candidate.TitleOriginID != 0 {
					ids = append(ids, candidate.TitleOriginID)
				}
			}
		}
		if len(ids) > len(seedIDs) {
			if err := classify(ids); err != nil {
				return page, err
			}
			seedMasked := false
			for _, id := range seedIDs {
				seedMasked = seedMasked || verdicts[id]
			}
			for i := range candidates {
				if seedMasked || verdicts[candidates[i].TitleMessageID] || verdicts[candidates[i].TitleOriginID] {
					candidates[i].TitleTokens = 0
				}
			}
		}
	}
	for i := range candidates {
		ref, err := meetinglink.Parse(candidates[i].Ref)
		if err != nil {
			return page, err
		}
		candidates[i].eventEndpoint = meetinglink.FromRef(ref)
	}
	slices.SortFunc(candidates, func(a, b MeetingSuggestion) int {
		if a.SharedAttendees != b.SharedAttendees {
			return b.SharedAttendees - a.SharedAttendees
		}
		if a.allDay != b.allDay {
			if a.allDay {
				return 1
			}
			return -1
		}
		if a.rankOverlap != b.rankOverlap {
			return b.rankOverlap - a.rankOverlap
		}
		if a.TitleTokens != b.TitleTokens {
			return b.TitleTokens - a.TitleTokens
		}
		if c := meetinglink.Compare(a.eventEndpoint, b.eventEndpoint); c != 0 {
			return c
		}
		if a.MemberMessageID < b.MemberMessageID {
			return -1
		}
		if a.MemberMessageID > b.MemberMessageID {
			return 1
		}
		return 0
	})
	if limit <= 0 {
		limit = 10
	}
	limit = min(limit, 100)
	seen := map[string]bool{}
	for _, candidate := range candidates {
		note := meetinglink.Ref{Kind: meetinglink.Message, MessageID: candidate.MemberMessageID}
		a, b := meetinglink.FromRef(note), candidate.eventEndpoint
		a, err = s.meetingOccurrenceKey(ctx, a, &budget)
		if err == nil {
			b, err = s.meetingOccurrenceKey(ctx, b, &budget)
		}
		if err != nil {
			return page, err
		}
		partner := b
		if ref.Kind == meetinglink.Event {
			partner = a
		}
		if seen[partner.Reference()] {
			continue
		}
		graph, err := s.loadMeetingDecisionGraph(ctx, []meetinglink.Endpoint{a, b}, &budget, false)
		if err != nil {
			return page, err
		}
		root, links := graph.Reduce()
		if root(a.Reference()) == root(b.Reference()) {
			continue
		}
		var latest meetinglink.Edge
		for _, choice := range graph.Candidates {
			if choice.ID > latest.ID && (meetinglink.Compare(choice.Left, a) == 0 && meetinglink.Compare(choice.Right, b) == 0 || meetinglink.Compare(choice.Left, b) == 0 && meetinglink.Compare(choice.Right, a) == 0) {
				latest = choice
			}
		}
		if latest.Decision == "split" {
			continue
		}
		var active []meetinglink.Edge
		for _, link := range links {
			if root(link.Left.Reference()) == root(link.Right.Reference()) {
				active = append(active, link)
			}
		}
		graph.Candidates = append(graph.Candidates, meetinglink.Edge{ID: int64(^uint64(0) >> 1), Left: a, Right: b, Decision: "link"})
		_, conflict := graph.Conflict(a, b, true, active)
		if conflict {
			continue
		}
		key := root(partner.Reference())
		for ref := range graph.Nodes {
			if root(ref) == key {
				seen[ref] = true
			}
		}
		page.Suggestions = append(page.Suggestions, candidate)
		if len(page.Suggestions) == limit {
			break
		}
	}
	if withheld != nil {
		var ids []int64
		for _, item := range page.Suggestions {
			ids = append(ids, item.TitleMessageID, item.TitleOriginID)
		}
		if err := classify(ids); err != nil {
			return page, err
		}
		for i := range page.Suggestions {
			item := &page.Suggestions[i]
			item.TitleWithheld = verdicts[item.TitleMessageID] || verdicts[item.TitleOriginID]
		}
	}
	return page, nil
}
