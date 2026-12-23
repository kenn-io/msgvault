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

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/textutil"
)

const calendarExceptionKind = "exception"
const rawFormatICS = "ics"

// ICalendarImportSummary counts revision decisions, not generated occurrences.
type ICalendarImportSummary struct {
	Changed, Unchanged int
}

// icsInterpretationError distinguishes unreadable calendars from archive failures.
type icsInterpretationError struct{ err error }

func (e *icsInterpretationError) Error() string { return e.err.Error() }
func (e *icsInterpretationError) Unwrap() error { return e.err }

// PreparedICS holds an event ready to persist.
type PreparedICS struct {
	component       calevent.ICSComponent
	meta            calevent.ICSMetadata
	fromEmail       bool
	multipleMasters bool
	sender          string
	// forged marks an email that failed the sender check of its receiver.
	forged bool
	// current marks the copy a calendar server holds, which replaces the
	// archived revision even when SEQUENCE and DTSTAMP did not advance.
	current bool
}

// EventID is the source message ID the event is archived under.
func (p PreparedICS) EventID() string { return p.component.Event.ProviderEventID }

// Raw is the iCalendar text retained for the event.
func (p PreparedICS) Raw() []byte { return p.component.Raw }

// SeriesID returns the explicit series link retained with the raw event.
func (p PreparedICS) SeriesID() string { return p.meta.SeriesID }

// EditedSeries is the series ID of an edit of one occurrence, or "" for any
// other event.
func (p PreparedICS) EditedSeries() string {
	if p.component.Event.Kind != calendarExceptionKind {
		return ""
	}
	if p.meta.SeriesID != "" {
		return p.meta.SeriesID
	}
	return p.component.Event.SeriesProviderID
}

// CalendarSeriesGenerates reports whether series still generates the
// occurrence that edit changed. A calendar server that drops an edit but
// keeps generating its occurrence undid the edit; one that excludes the
// occurrence, or ends the series before it, cancelled it.
func CalendarSeriesGenerates(ctx context.Context, series, edit PreparedICS) bool {
	original := edit.component.Event.Original
	if original == nil {
		return false
	}
	set, duration, days, err := prepareCalendarRecurrence(series.component.Event)
	if err != nil || set.AllDay != original.AllDay {
		return false
	}
	start, err := calendarOriginalStart(*original, series.component.Event)
	if err != nil || start.IsZero() {
		return false
	}
	occurrences, _, err := calrecur.Expand(ctx, set, duration, days, start.Add(-time.Minute), start.Add(time.Minute), calrecur.SeriesReadBudget)
	return err == nil && slices.ContainsFunc(occurrences, func(o calrecur.Occurrence) bool {
		return o.Original.Key() == original.Key()
	})
}

// SupersedeICalendarEditContext keeps an archived occurrence edit that its
// calendar server undid while keeping the series. The edit stays archived and
// current, but no longer overrides the occurrence its series generates.
// Persisting the edit again from the server restores it.
func (s *Store) SupersedeICalendarEditContext(ctx context.Context, sourceID int64, sourceMessageID string) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	return s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		var id int64
		var metadata sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT m.id, m.metadata FROM messages m JOIN message_raw r ON r.message_id = m.id WHERE m.source_id = ? AND m.source_message_id = ? AND r.raw_format = ?`, sourceID, sourceMessageID, rawFormatICS).Scan(&id, &metadata)
		if err != nil {
			return fmt.Errorf("read archived calendar edit: %w", err)
		}
		var meta calevent.ICSMetadata
		if err := json.Unmarshal([]byte(metadata.String), &meta); err != nil {
			return fmt.Errorf("decode archived calendar edit metadata: %w", err)
		}
		if meta.Superseded {
			return nil
		}
		meta.Superseded = true
		if err := s.setICSMetadataWith(ctx, tx, id, meta); err != nil {
			return err
		}
		return s.bumpDerivedDataRevisionContext(ctx, tx)
	})
}

// PrepareICalendar parses a calendar and checks retained event sizes.
func PrepareICalendar(raw []byte) ([]PreparedICS, error) {
	return prepareICalendar(raw, "", false)
}

// PersistICalendarContext imports prepared events atomically under the same
// source lock as email/calendar ingestion.
func (s *Store) PersistICalendarContext(ctx context.Context, sourceID int64, prepared []PreparedICS) (ICalendarImportSummary, error) {
	var summary ICalendarImportSummary
	if err := s.requireSyncSource(sourceID); err != nil {
		return summary, err
	}
	err := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		if len(prepared) > 0 {
			if err := s.lockParticipantDirectoryMutationTxContext(ctx, tx); err != nil {
				return fmt.Errorf("lock ICS participant directory: %w", err)
			}
		}
		return s.persistICalendarWith(ctx, tx, sourceID, prepared, &summary)
	})
	if err != nil {
		return ICalendarImportSummary{}, err
	}
	return summary, nil
}

// PrepareCalendarResource parses one calendar object resource read from a
// calendar server. Floating times read in calendarZone, as the source's
// events do when they are projected.
func PrepareCalendarResource(raw []byte, calendarZone string) ([]PreparedICS, error) {
	prepared, err := prepareICalendarIn(raw, "", calendarZone, false)
	for i := range prepared {
		prepared[i].current = true
	}
	return prepared, err
}

func parseICalendar(raw []byte, method, calendarZone string) ([]calevent.ICSComponent, error) {
	components, err := calevent.ParseICS(raw, method, calendarZone)
	if err != nil {
		return nil, &icsInterpretationError{err}
	}
	return components, nil
}

// An invitation is one series with its changed dates, so these limits are far
// above any real one. The email itself is kept when a calendar passes them.
var (
	maxEmailCalendarEvents    = 500
	maxEmailCalendarAttendees = 5000
)

func prepareICalendar(raw []byte, method string, fromEmail bool) ([]PreparedICS, error) {
	return prepareICalendarIn(raw, method, "", fromEmail)
}

func prepareICalendarIn(raw []byte, method, calendarZone string, fromEmail bool) ([]PreparedICS, error) {
	components, err := parseICalendar(raw, method, calendarZone)
	if err != nil {
		return nil, err
	}
	if fromEmail && len(components) > maxEmailCalendarEvents {
		return nil, &icsInterpretationError{fmt.Errorf("invitation has %d events, more than %d", len(components), maxEmailCalendarEvents)}
	}
	masters := make(map[string]string)
	out := make([]PreparedICS, 0, len(components))
	attendees := 0
	for _, c := range components {
		attendees += len(c.Event.Attendees)
		if fromEmail && attendees > maxEmailCalendarAttendees {
			return nil, &icsInterpretationError{fmt.Errorf("invitation has more than %d attendees in all its events", maxEmailCalendarAttendees)}
		}
		if len(c.Raw) > maxMeetingRawBytes {
			return nil, &icsInterpretationError{errMeetingRawTooLarge}
		}
		out = append(out, PreparedICS{component: c, fromEmail: fromEmail, meta: calevent.ICSMetadata{Sequence: c.Sequence, Stamp: c.Stamp, Status: c.Event.Status, AllDay: c.Event.AllDay}})
		if !fromEmail && c.Event.Kind != calendarExceptionKind {
			if _, seen := masters[c.UID]; seen {
				masters[c.UID] = ""
			} else {
				masters[c.UID] = c.Event.ProviderEventID
			}
		}
	}
	// Only a complete file or server resource can link an edit to its series across organizers.
	if !fromEmail {
		for i, item := range out {
			master, seen := masters[item.component.UID]
			out[i].multipleMasters = seen && master == ""
			if master != "" && item.EditedSeries() != "" {
				out[i].meta.SeriesID = master
			}
		}
	}
	return out, nil
}

// Only a complete file may match an event archived before it named an organizer.
func (p PreparedICS) matchesFirstGuest() bool {
	return !p.fromEmail && !p.current && !p.multipleMasters && p.component.OrganizerEmail != ""
}

// The highest SEQUENCE wins, then the latest DTSTAMP; a cancellation wins a tie.
func icsRevisionNewer(c calevent.ICSComponent, old calevent.ICSMetadata) bool {
	if c.Sequence != old.Sequence {
		return c.Sequence > old.Sequence
	}
	if !c.Stamp.Equal(old.Stamp) {
		return c.Stamp.After(old.Stamp)
	}
	return c.Event.Status == SyncStatusCancelled && old.Status != SyncStatusCancelled
}

// The caller holds the participant directory lock before writing calendar events.
func (s *Store) persistICalendarWith(ctx context.Context, tx *loggedTx, sourceID int64, items []PreparedICS, summary *ICalendarImportSummary) error {
	q := boundQuerier{ctx: ctx, q: tx}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := item.component.Event
		sourceMessageID := e.ProviderEventID
		var id int64
		var metadata sql.NullString
		var format string
		var sender sql.NullInt64
		lookup := func(key, organizer string) error {
			return q.QueryRow(`SELECT m.id,m.metadata,m.sender_id,r.raw_format,m.source_message_id FROM messages m JOIN message_raw r ON r.message_id=m.id WHERE `+icsMessageMatch, sourceID, sourceID, key, key, organizer, organizer, key).Scan(&id, &metadata, &sender, &format, &sourceMessageID)
		}
		err := lookup(e.ProviderEventID, "")
		firstGuest := false
		if errors.Is(err, sql.ErrNoRows) && item.matchesFirstGuest() {
			occurrence := ""
			if e.Original != nil {
				occurrence = e.Original.Key()
			}
			err = lookup(calevent.ICSMessageID("", item.component.UID, occurrence), item.component.OrganizerEmail)
			firstGuest = err == nil && !sender.Valid
		}
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read prior ICS identity: %w", err)
		}
		var old calevent.ICSMetadata
		if exists {
			if format != rawFormatICS {
				return errors.New("calendar invitation identity conflicts with another raw format")
			}
			if err := json.Unmarshal([]byte(metadata.String), &old); err != nil {
				return fmt.Errorf("decode retained ICS metadata: %w", err)
			}
		}
		// Only the organizer's own email creates or changes an event under its ID.
		if item.fromEmail && (item.sender == "" || !strings.EqualFold(item.sender, item.component.OrganizerEmail)) {
			summary.Unchanged++
			continue
		}
		// Forwarding can break the proof as well, so such an email can still add
		// an event. It cannot replace or cancel one, or one of its occurrences.
		if item.forged && (exists || e.Original != nil || e.Status == SyncStatusCancelled) {
			summary.Unchanged++
			continue
		}
		familyKey, err := s.icsFamily(ctx, tx, sourceID, id, item, calevent.ICSMessageID(item.component.OrganizerEmail, item.component.UID, ""))
		if err != nil {
			return err
		}
		sameRevision := item.meta.Sequence == old.Sequence && item.meta.Stamp.Equal(old.Stamp)
		apply := !exists || item.current || icsRevisionNewer(item.component, old) || (firstGuest && sameRevision && old.Status != SyncStatusCancelled)
		if !apply && sameRevision && item.SeriesID() != "" && item.SeriesID() != old.SeriesID {
			old.SeriesID = item.SeriesID()
			if err := s.setICSMetadataWith(ctx, tx, id, old); err != nil {
				return err
			}
			apply = true
		} else if apply && exists && e.Status == SyncStatusCancelled && !item.current && (!firstGuest || e.SeriesProviderID == "") {
			old.Sequence, old.Stamp, old.Status = item.meta.Sequence, item.meta.Stamp, SyncStatusCancelled
			old.SeriesID = cmp.Or(item.SeriesID(), old.SeriesID)
			if err := s.setICSMetadataWith(ctx, tx, id, old); err != nil {
				return err
			}
		} else if apply {
			if err := s.persistICSDetailsWith(ctx, tx, sourceID, sourceMessageID, familyKey, item); err != nil {
				return err
			}
		}
		if apply {
			if exists {
				if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
					return err
				}
			}
			summary.Changed++
		} else {
			summary.Unchanged++
		}
	}
	return nil
}

// icsMessageMatch selects the message archived under a source message ID whose
// sender, if any, is the given organizer.
const icsMessageMatch = `m.source_id=? AND m.id IN (SELECT id FROM messages WHERE source_id=? AND source_message_id=? UNION ALL SELECT message_id FROM source_merge_archive_only_messages WHERE original_source_message_id=?) AND (?='' OR m.sender_id IS NULL OR EXISTS (SELECT 1 FROM participants p WHERE p.id=m.sender_id AND LOWER(p.email_address)=LOWER(?))) ORDER BY CASE WHEN m.source_message_id=? THEN 0 ELSE 1 END, m.id LIMIT 1`

// A new occurrence of a series gaining its first guest joins that series.
const icsFamilyQuery = `SELECT COALESCE(
 (SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=? AND m.source_id=?),
 (SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE ? AND ` + icsMessageMatch + `),
 (SELECT source_conversation_id FROM conversations WHERE source_id=? AND source_conversation_id=?),
 (SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=(
  SELECT id FROM (
   SELECT id FROM (SELECT a.message_id AS id FROM source_merge_archive_only_messages a JOIN messages m ON m.id=a.message_id WHERE a.original_source_message_id=? AND m.source_id=? ORDER BY a.message_id LIMIT 1) original
   UNION ALL
   SELECT id FROM (SELECT e.message_id AS id FROM calendar_events e JOIN source_merge_archive_only_messages a ON a.message_id=e.message_id JOIN messages m ON m.id=e.message_id WHERE e.series_provider_id=? AND m.source_id=? ORDER BY e.message_id LIMIT 1) exception
  ) candidates ORDER BY id LIMIT 1)), ?)`

func (s *Store) icsFamily(ctx context.Context, tx *loggedTx, sourceID, retainedID int64, item PreparedICS, familyKey string) (string, error) {
	q := boundQuerier{ctx: ctx, q: tx}
	if err := q.QueryRow(icsFamilyQuery, retainedID, sourceID, item.matchesFirstGuest(), sourceID, sourceID, calevent.ICSMessageID("", item.component.UID, ""), calevent.ICSMessageID("", item.component.UID, ""), item.component.OrganizerEmail, item.component.OrganizerEmail, calevent.ICSMessageID("", item.component.UID, ""), sourceID, familyKey, familyKey, sourceID, familyKey, sourceID, familyKey).Scan(&familyKey); err != nil {
		return "", fmt.Errorf("resolve ICS family conversation: %w", err)
	}
	return familyKey, nil
}

func (s *Store) setICSMetadataWith(ctx context.Context, tx *loggedTx, id int64, meta calevent.ICSMetadata) error {
	encoded, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := setMessageMetadataWith(boundQuerier{ctx: ctx, q: tx}, s.dialect, id, sql.NullString{String: string(encoded), Valid: true}); err != nil {
		return err
	}
	return s.refreshCalendarEventProjectionWith(ctx, tx, id)
}

func icsEventSentAt(e calevent.Event) (sql.NullTime, error) {
	date := ""
	switch {
	case e.AllDay && e.StartDate != "":
		date = e.StartDate
	case e.Start != nil:
		return sql.NullTime{Time: *e.Start, Valid: true}, nil
	case e.Original != nil:
		if !e.Original.AllDay {
			return sql.NullTime{Time: e.Original.Instant, Valid: true}, nil
		}
		date = e.Original.Date
	}
	if date == "" {
		return sql.NullTime{}, nil
	}
	sent, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return sql.NullTime{}, fmt.Errorf("parse ICS message date: %w", err)
	}
	return sql.NullTime{Time: sent, Valid: true}, nil
}

func (s *Store) persistICSDetailsWith(ctx context.Context, tx *loggedTx, sourceID int64, sourceMessageID, familyKey string, item PreparedICS) error {
	c := item.component
	e := c.Event
	item.meta.ICalUID = c.UID
	item.meta.TimeZone = e.EventTimeZone
	item.meta.Start, item.meta.End = e.StartDate, e.EndDate
	if !e.AllDay {
		if e.Start != nil {
			item.meta.Start = e.Start.Format(time.RFC3339)
		}
		if e.End != nil {
			item.meta.End = e.End.Format(time.RFC3339)
		}
	}
	encoded, err := json.Marshal(item.meta)
	if err != nil {
		return err
	}
	body := c.Description
	if c.Location != "" {
		body = strings.TrimSpace(body + "\nLocation: " + c.Location)
	}
	participants := make([]ParticipantPersistData, 0, len(e.Attendees))
	organizer := -1
	for _, attendee := range e.Attendees {
		if attendee.Email == "" || attendee.Role == "room" {
			continue
		}
		if attendee.Role == "organizer" {
			organizer = len(participants)
		}
		_, domain, _ := strings.Cut(attendee.Email, "@")
		participants = append(participants, ParticipantPersistData{EmailAddress: attendee.Email, DisplayName: attendee.DisplayName, Domain: domain})
	}
	sent, err := icsEventSentAt(e)
	if err != nil {
		return err
	}
	title := c.Summary
	if e.Kind == calendarExceptionKind {
		title = ""
	}
	id, err := s.persistMessageWithParticipantsTx(ctx, tx, nil, participants, func(ids []int64) *MessagePersistData {
		from, to := RecipientSet{Type: meetingSenderRole}, RecipientSet{Type: "to"}
		var sender sql.NullInt64
		var emails []string
		for i, p := range participants {
			target := &to
			if i == organizer {
				target = &from
				sender = sql.NullInt64{Int64: ids[i], Valid: true}
			} else {
				emails = append(emails, p.EmailAddress)
			}
			target.ParticipantIDs = append(target.ParticipantIDs, ids[i])
			target.DisplayNames = append(target.DisplayNames, p.DisplayName)
			target.EmailAddresses = append(target.EmailAddresses, p.EmailAddress)
		}
		return &MessagePersistData{
			Message:      &Message{SourceID: sourceID, SourceMessageID: sourceMessageID, MessageType: "calendar_event", Subject: sql.NullString{String: c.Summary, Valid: c.Summary != ""}, SentAt: sent, SenderID: sender, Snippet: sql.NullString{String: textutil.SnippetFromBody(body), Valid: body != ""}, SizeEstimate: int64(len(c.Raw))},
			Conversation: &ConversationPersistData{SourceConversationID: familyKey, ConversationType: "calendar", Title: title},
			BodyText:     sql.NullString{String: body, Valid: body != ""}, RawMIME: c.Raw, RawFormat: rawFormatICS, Metadata: &sql.NullString{String: string(encoded), Valid: true}, PreserveLabels: true,
			Recipients: []RecipientSet{from, to}, FTS: &FTSDoc{Subject: c.Summary, Body: body, FromAddr: c.OrganizerEmail, ToAddrs: strings.Join(emails, " ")},
		}
	}, nil, nil)
	if err != nil {
		return fmt.Errorf("persist ICS event: %w", err)
	}
	q := boundQuerier{ctx: ctx, q: tx}
	if item.fromEmail {
		if _, err := q.Exec(`INSERT INTO source_merge_archive_only_messages (message_id) VALUES (?) ON CONFLICT DO NOTHING`, id); err != nil {
			return fmt.Errorf("mark email-derived calendar event: %w", err)
		}
	}
	return s.recomputeConversationStatsWith(q, "id = (SELECT conversation_id FROM messages WHERE id = ?)", id)
}
