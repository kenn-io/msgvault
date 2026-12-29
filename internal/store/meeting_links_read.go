package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

var ErrMeetingOccurrenceRequired = errors.New("copy the full occurrence reference from calendar events")

type MeetingLink struct {
	occurrence        calendarwindow.CalendarOccurrence
	MessageID         int64      `json:"-"`
	SubjectOriginID   int64      `json:"-"`
	Ref               string     `json:"ref"`
	Subject           string     `json:"subject,omitempty"`
	Start             *time.Time `json:"start"`
	End               *time.Time `json:"end"`
	Status            string     `json:"status"`
	DeletedFromSource bool       `json:"deleted_from_source"`
}

type MeetingRecord struct {
	Links        []MeetingLink                         `json:"links"`
	MessageIDs   []int64                               `json:"message_ids"`
	Unexpandable []calendarwindow.CalendarUnexpandable `json:"unexpandable"`
}

// occurrenceKeys returns the aliases proved by the archived occurrence.
func occurrenceKeys(o calendarwindow.CalendarOccurrence) []meetinglink.Key {
	row := o.Row
	var keys []meetinglink.Key
	owner := strings.TrimSpace(row.CalendarID)
	if owner != "" && row.Event.ProviderEventID != "" {
		if row.Event.Kind != calendarwindow.SeriesKind {
			keys = append(keys, meetinglink.CanonicalKey("google_event_id", owner, row.Event.ProviderEventID, nil))
		}
		if o.SeriesMessageID != 0 && o.Original != (calrecur.Identity{}) && (o.Original.AllDay || o.Original.Instant.Nanosecond() == 0) {
			series := row.Event.SeriesProviderID
			if series == "" {
				series = row.Event.ProviderEventID
			}
			keys = append(keys, meetinglink.CanonicalKey("google_event_id", owner, series+"_"+o.Original.Key(), nil))
		}
	}
	if row.Event.ICalUID != "" {
		keys = append(keys, meetingUIDKeys(row.Event.ICalUID, o.Start)...)
		if o.AllDay && o.StartDate != "" {
			keys = append(keys, meetinglink.Key{"ical_date", "", row.Event.ICalUID, o.StartDate})
		}
		if o.Original != (calrecur.Identity{}) {
			original := o.OriginalStart
			// An all-day original needs the series zone, never the edit's zone.
			if original.IsZero() && !o.Original.AllDay {
				original, _ = calendarwindow.OriginalStart(o.Original, row.Event)
			}
			if o.Original.AllDay {
				keys = append(keys, meetinglink.Key{"ical_date", "", row.Event.ICalUID, o.Original.Date})
			}
			keys = append(keys, meetingUIDKeys(row.Event.ICalUID, original)...)
		}
	}
	return slices.Compact(keys)
}

// meetingUIDKeys returns no alias for an unavailable time.
func meetingUIDKeys(uid string, at time.Time) []meetinglink.Key {
	if at.IsZero() {
		return nil
	}
	return []meetinglink.Key{meetinglink.CanonicalKey("ical_uid", "", uid, &at)}
}

// meetingBound reports an unavailable time as nil.
func meetingBound(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

func untimedMeetingCopy(row calendarwindow.Row) (calendarwindow.CalendarOccurrence, calendarwindow.CalendarUnexpandable) {
	reason := calendarwindow.MissingBoundsReason(row.Event)
	if row.Event.Kind == calendarwindow.ExceptionKind {
		reason = "exception has no original start"
	}
	return calendarwindow.CalendarOccurrence{Row: row, Ref: meetinglink.FormatOccurrence(meetinglink.OccurrenceRef{MessageID: row.MessageID}), MessageID: row.MessageID, SourceID: row.SourceID, Subject: row.Subject, Status: row.Event.Status, DeletedFromSource: row.DeletedFromSource}, calendarwindow.CalendarUnexpandable{MessageID: row.MessageID, Reason: reason}
}

func (s *Store) meetingRowsForKey(ctx context.Context, key meetinglink.Key, budget *int) ([]calendarwindow.Row, error) {
	if key[0] == "google_event_id" {
		base, _, _ := calrecur.ParseInstanceID(key[2])
		return s.meetingEventRows(ctx, `e.provider_event_id IN (?, ?)`, []any{key[2], cmp.Or(base, key[2])}, budget)
	}
	layout := time.RFC3339Nano
	if key[0] == "ical_date" {
		layout = time.DateOnly
	}
	at, err := time.Parse(layout, key[3])
	if err != nil {
		// An older version could save a time past year 9999. No calendar event
		// matches it, and it must not fail the lookup of all other meetings.
		return nil, nil //nolint:nilerr // see above
	}
	window, args := calendarExceptionWindow(s.dialect, at.Add(-calendarwindow.CandidateMargin), at.Add(time.Second+calendarwindow.CandidateMargin))
	return s.meetingEventRows(ctx, `e.ical_uid = ? AND (e.kind <> 'exception' OR (`+window+`))`, append([]any{key[2]}, args...), budget)
}

func (s *Store) meetingRelatedEventRows(ctx context.Context, sourceID int64, id string, from, to time.Time, budget *int) ([]calendarwindow.Row, error) {
	window, args := calendarExceptionWindow(s.dialect, from.Add(-calendarwindow.CandidateMargin), to.Add(calendarwindow.CandidateMargin))
	predicate := `m.source_id = ? AND (e.provider_event_id = ? OR e.series_provider_id = ?) AND (e.kind <> 'exception' OR (` + window + `))`
	return s.meetingEventRows(ctx, predicate, append([]any{sourceID, id, id}, args...), budget)
}

// Include each candidate's series and exceptions in the shared expansion.
func (s *Store) meetingRelatedRows(ctx context.Context, seeds []calendarwindow.Row, from, to time.Time, budget *int) ([]calendarwindow.Row, error) {
	all := make(map[int64]calendarwindow.Row, len(seeds))
	seen := make(map[string]bool)
	for _, row := range seeds {
		all[row.MessageID] = row
	}
	for _, row := range seeds {
		id := row.Event.ProviderEventID
		if row.Event.Kind == calendarwindow.ExceptionKind {
			id = row.Event.SeriesProviderID
		}
		if id == "" {
			continue
		}
		group := fmt.Sprintf("%d:%s", row.SourceID, id)
		if seen[group] {
			continue
		}
		seen[group] = true
		rows, err := s.meetingRelatedEventRows(ctx, row.SourceID, id, from, to, budget)
		if err != nil {
			return nil, err
		}
		for _, related := range rows {
			all[related.MessageID] = related
		}
	}
	rows := make([]calendarwindow.Row, 0, len(all))
	for _, row := range all {
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *Store) meetingOccurrencesForKeys(ctx context.Context, keys []meetinglink.Key, budget *int, unexpandable *[]calendarwindow.CalendarUnexpandable) (map[meetinglink.Key][]calendarwindow.CalendarOccurrence, error) {
	groups := meetingSeriesWindows{}
	wanted := make(map[meetinglink.Key]bool, len(keys))
	matches := make(map[meetinglink.Key][]calendarwindow.CalendarOccurrence)
	for _, key := range keys {
		rows, err := s.meetingRowsForKey(ctx, key, budget)
		if err != nil {
			return nil, err
		}
		_, _, instance := calrecur.ParseInstanceID(key[2])
		if key[0] == "google_event_id" && !instance && slices.ContainsFunc(rows, func(row calendarwindow.Row) bool {
			return row.Event.Kind == calendarwindow.SeriesKind && meetinglink.CanonicalKey("google_event_id", row.CalendarID, row.Event.ProviderEventID, nil) == key
		}) {
			continue
		}
		wanted[key] = true
		for _, row := range rows {
			if row.Event.Kind != calendarwindow.SeriesKind && row.Event.Start == nil && row.Event.End == nil && row.Event.Original == nil {
				occurrence, diagnostic := untimedMeetingCopy(row)
				if key[0] == "google_event_id" && slices.Contains(occurrenceKeys(occurrence), key) {
					matches[key] = append(matches[key], occurrence)
					*unexpandable = append(*unexpandable, diagnostic)
				}
				continue
			}
			at := time.Time{}
			if key[0] == "ical_date" {
				at, err = time.Parse(time.DateOnly, key[3])
			} else if key[0] == "ical_uid" {
				at, err = time.Parse(time.RFC3339Nano, key[3])
			} else if _, instance, ok := calrecur.ParseInstanceID(key[2]); ok {
				if instance.AllDay {
					at, err = time.Parse(time.DateOnly, instance.Date)
				} else {
					at = instance.Instant
				}
			} else if row.Event.Start != nil {
				at = *row.Event.Start
			} else if row.Event.Original != nil {
				at, err = meetingIdentityTime(*row.Event.Original)
			} else if row.Event.End != nil {
				at = *row.Event.End
			}
			if err != nil {
				return nil, fmt.Errorf("parse meeting occurrence time: %w", err)
			}
			if at.IsZero() {
				continue
			}
			groups.add(row, at.UTC())
		}
	}
	err := groups.expand(ctx, s, budget, func(page calendarwindow.CalendarOccurrencePage) {
		*unexpandable = append(*unexpandable, page.Unexpandable...)
		for _, occurrence := range page.Occurrences {
			for _, key := range occurrenceKeys(occurrence) {
				if wanted[key] {
					matches[key] = append(matches[key], occurrence)
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

func meetingIdentityTime(identity calrecur.Identity) (time.Time, error) {
	if identity.AllDay {
		at, err := time.Parse(time.DateOnly, identity.Date)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse all-day date: %w", err)
		}
		return at, nil
	}
	return identity.Instant, nil
}

func (s *Store) meetingNoteKeys(ctx context.Context, keys []string, budget *int) (map[string][]int64, error) {
	out := make(map[string][]int64)
	if len(keys) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(keys)+1)
	for _, key := range keys {
		args = append(args, key)
	}
	scope, extra := sourceScopeClause(ctx, "m.source_id")
	args = append(args, extra...)
	args = append(args, *budget+1)
	rows, err := s.db.QueryContext(ctx, `SELECT k.link_key, m.id FROM meeting_details k JOIN messages m ON m.id = k.message_id WHERE k.link_key IN (`+placeholders(len(keys))+`) AND m.message_type = 'meeting_transcript' AND m.deleted_at IS NULL`+scope+` ORDER BY m.id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		var id int64
		if err := rows.Scan(&key, &id); err != nil {
			return nil, err
		}
		out[key] = append(out[key], id)
		*budget--
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if *budget < 0 {
		return nil, calendarwindow.BudgetError()
	}
	return out, nil
}

func (s *Store) MeetingNotesContext(ctx context.Context, ref meetinglink.Ref) (MeetingRecord, error) {
	return s.meetingRecordContext(ctx, ref, true)
}

func (s *Store) meetingAutomaticRecord(ctx context.Context, ref meetinglink.Ref, budget *int, notesOnly bool) (MeetingRecord, error) {
	record := MeetingRecord{Links: []MeetingLink{}, MessageIDs: []int64{}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return record, err
	}
	defer release()
	var keys []meetinglink.Key
	var seed calendarwindow.CalendarOccurrence
	if ref.Kind == meetinglink.Message {
		var raw sql.NullString
		scope, args := sourceScopeClause(ctx, "m.source_id")
		err = s.db.QueryRowContext(ctx, `SELECT k.link_key FROM messages m LEFT JOIN meeting_details k ON k.message_id=m.id WHERE m.id=? AND m.message_type='meeting_transcript' AND m.deleted_at IS NULL`+scope, append([]any{ref.MessageID}, args...)...).Scan(&raw)
		if err != nil {
			return record, err
		}
		record.MessageIDs = append(record.MessageIDs, ref.MessageID)
		if raw.Valid {
			var key meetinglink.Key
			if err := json.Unmarshal([]byte(raw.String), &key); err != nil {
				return record, err
			}
			keys = append(keys, key)
		}
	} else {
		rows, err := s.meetingEventRows(ctx, `e.message_id = ?`, []any{ref.MessageID}, budget)
		if err != nil {
			return record, err
		}
		if len(rows) == 0 {
			return record, sql.ErrNoRows
		}
		row := rows[0]
		if row.Event.Kind == calendarwindow.SeriesKind && ref.Identity == (calrecur.Identity{}) {
			return record, ErrMeetingOccurrenceRequired
		}
		at, err := meetingReferenceTime(row, ref.Identity)
		if err != nil {
			return record, fmt.Errorf("parse meeting occurrence reference: %w", err)
		}
		if at.IsZero() && row.Event.Kind != calendarwindow.SeriesKind {
			var diagnostic calendarwindow.CalendarUnexpandable
			seed, diagnostic = untimedMeetingCopy(row)
			record.Unexpandable = append(record.Unexpandable, diagnostic)
		} else {
			page, err := s.meetingExpand(ctx, rows, at, budget)
			if err != nil {
				return record, err
			}
			record.Unexpandable = append(record.Unexpandable, page.Unexpandable...)
			for _, o := range page.Occurrences {
				// A retained edit proves its original series occurrence.
				if o.Ref == meetinglink.FormatOccurrence(ref.OccurrenceRef) || ref.Identity == (calrecur.Identity{}) && o.MessageID == ref.MessageID ||
					ref.Identity != (calrecur.Identity{}) && o.SeriesMessageID == ref.MessageID && o.Original.AllDay == ref.Identity.AllDay &&
						(ref.Identity.AllDay && o.Original.Date == ref.Identity.Date || !ref.Identity.AllDay && o.Original.Instant.Equal(ref.Identity.Instant)) {
					seed = o
					break
				}
			}
		}
		if seed.Ref == "" && row.Event.Kind == calendarwindow.SeriesKind && len(record.Unexpandable) > 0 {
			edits, err := s.meetingEventRows(ctx, `m.source_id = ? AND e.series_provider_id = ? AND e.kind = 'exception'`, []any{row.SourceID, row.Event.ProviderEventID}, budget)
			if err != nil {
				return record, err
			}
			for _, edit := range edits {
				if edit.Event.Original == nil || edit.Event.Original.Key() != ref.Identity.Key() {
					continue
				}
				page, err := s.calendarExpander().Expand(ctx, []calendarwindow.Row{edit}, at, at.Add(time.Second), false, budget)
				if err != nil {
					return record, err
				}
				if len(page.Occurrences) > 0 {
					seed = page.Occurrences[0]
					break
				}
			}
		}
		if seed.Ref == "" {
			if row.Event.Kind != calendarwindow.SeriesKind || !slices.ContainsFunc(record.Unexpandable, func(item calendarwindow.CalendarUnexpandable) bool { return item.MessageID == ref.MessageID }) {
				return record, sql.ErrNoRows
			}
		} else {
			keys = occurrenceKeys(seed)
		}
	}
	if notesOnly {
		var texts []string
		for _, key := range keys {
			if key[0] != "google_event_id" || isMeetingInstanceKey(key) {
				texts = append(texts, key.Text())
			}
		}
		if len(texts) > 0 {
			notes, err := s.meetingNoteKeys(ctx, texts, budget)
			if err != nil {
				return record, err
			}
			for _, key := range texts {
				record.MessageIDs = append(record.MessageIDs, notes[key]...)
			}
			slices.Sort(record.MessageIDs)
			record.MessageIDs = slices.Compact(record.MessageIDs)
		}
		return MeetingRecord{Links: []MeetingLink{}, MessageIDs: record.MessageIDs, Unexpandable: []calendarwindow.CalendarUnexpandable{}}, nil
	}
	var copies []calendarwindow.CalendarOccurrence
	if seed.Ref != "" {
		copies = append(copies, seed)
	}
	visited := make(map[meetinglink.Key]bool)
	for len(keys) > 0 {
		var pending []meetinglink.Key
		var texts []string
		for _, key := range keys {
			if visited[key] {
				continue
			}
			visited[key] = true
			pending = append(pending, key)
			texts = append(texts, key.Text())
		}
		keys = nil
		if len(pending) == 0 {
			break
		}
		notes, err := s.meetingNoteKeys(ctx, texts, budget)
		if err != nil {
			return record, err
		}
		matches, err := s.meetingOccurrencesForKeys(ctx, pending, budget, &record.Unexpandable)
		if err != nil {
			return record, err
		}
		for _, key := range pending {
			matched := matches[key]
			identities := map[string]bool{}
			ends := map[string]map[string]bool{}
			endOnly := map[string]bool{}
			for _, o := range matched {
				end := ""
				if !o.End.IsZero() {
					if o.EndDate != "" {
						end = "end-date:" + o.EndDate
					} else {
						end = "end-time:" + o.End.UTC().Format(time.RFC3339Nano)
					}
				}
				if o.Original == (calrecur.Identity{}) && o.Start.IsZero() {
					if end != "" {
						endOnly[end] = true
					}
					continue
				}
				var identity string
				if o.Original.AllDay {
					identity = "date:" + o.Original.Date
				} else if o.Original == (calrecur.Identity{}) && o.AllDay {
					identity = "date:" + o.StartDate
				} else {
					original := o.Start
					if o.Original != (calrecur.Identity{}) {
						original = o.Original.Instant
					}
					identity = "time:" + original.UTC().Format(time.RFC3339Nano)
				}
				identities[identity] = true
				if end != "" {
					if ends[end] == nil {
						ends[end] = map[string]bool{}
					}
					ends[end][identity] = true
				}
			}
			// An end-only copy shares an identity only when its end identifies one occurrence.
			for end := range endOnly {
				if len(ends[end]) != 1 {
					identities[end] = true
				}
			}
			_, _, instance := calrecur.ParseInstanceID(key[2])
			if key[0] == "google_event_id" && !instance && len(identities) == 0 {
				// A bare ID without an occurrence time cannot identify a meeting.
				continue
			}
			allowNotes := key[0] != "google_event_id" || instance || len(identities) == 1
			if len(identities) > 1 {
				// Notes with exact keys remain peers even if calendar matches are ambiguous.
				if allowNotes && ref.Kind == meetinglink.Message && len(copies) == 0 {
					record.MessageIDs = append(record.MessageIDs, notes[key.Text()]...)
				}
				continue
			}
			if allowNotes {
				record.MessageIDs = append(record.MessageIDs, notes[key.Text()]...)
			}
			copies = append(copies, matched...)
			for _, occurrence := range matched {
				keys = append(keys, occurrenceKeys(occurrence)...)
			}
		}
	}
	for _, o := range calendarwindow.Unique(copies) {
		record.Links = append(record.Links, MeetingLink{occurrence: o, MessageID: o.MessageID, SubjectOriginID: o.Row.SubjectOriginID, Ref: o.Ref, Subject: o.Subject, Start: meetingBound(o.Start), End: meetingBound(o.End), Status: o.Status, DeletedFromSource: o.DeletedFromSource})
	}
	slices.Sort(record.MessageIDs)
	record.MessageIDs = slices.Compact(record.MessageIDs)
	slices.SortFunc(record.Unexpandable, func(a, b calendarwindow.CalendarUnexpandable) int {
		if c := cmp.Compare(a.MessageID, b.MessageID); c != 0 {
			return c
		}
		return cmp.Compare(a.Reason, b.Reason)
	})
	record.Unexpandable = slices.Compact(record.Unexpandable)
	return record, nil
}

func isMeetingInstanceKey(key meetinglink.Key) bool {
	_, _, instance := calrecur.ParseInstanceID(key[2])
	return instance
}
