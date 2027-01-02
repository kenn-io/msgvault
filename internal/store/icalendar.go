package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/textutil"
)

const rawFormatICS = "ics"

// ICalendarImportSummary counts revision decisions, not generated occurrences.
type ICalendarImportSummary struct {
	Changed, Unchanged int
	Skipped            []calevent.SkippedICSEvent
}

// icsInterpretationError distinguishes unreadable calendars from archive failures.
type icsInterpretationError struct{ err error }

func (e *icsInterpretationError) Error() string { return e.err.Error() }
func (e *icsInterpretationError) Unwrap() error { return e.err }

// PreparedICS holds an event ready to persist.
type PreparedICS struct {
	component calevent.ICSComponent
	meta      calevent.ICSMetadata
	fromEmail bool
	emailID   int64
	sender    string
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
	if p.component.Event.Kind != calendarwindow.ExceptionKind {
		return ""
	}
	return p.component.Event.SeriesProviderID
}

// CalendarSeriesGenerates reports whether series still generates the
// occurrence that edit changed. A calendar server that drops an edit but
// keeps generating its occurrence undid the edit; one that excludes the
// occurrence, or ends the series before it, cancelled it.
func CalendarSeriesGenerates(ctx context.Context, series, edit PreparedICS) bool {
	generated, known := calendarSeriesGenerates(ctx, series, edit)
	return known && generated
}

func calendarSeriesGenerates(ctx context.Context, series, edit PreparedICS) (generated, known bool) {
	original := edit.component.Event.Original
	if original == nil {
		return false, false
	}
	set, duration, days, err := calendarwindow.PrepareRecurrence(series.component.Event)
	if err != nil {
		return false, false
	}
	if set.AllDay != original.AllDay {
		return false, true
	}
	start, err := calendarwindow.OriginalStart(*original, series.component.Event)
	if err != nil || start.IsZero() {
		return false, false
	}
	occurrences, _, err := calrecur.Expand(ctx, set, duration, days, start.Add(-time.Minute), start.Add(time.Minute), calrecur.SeriesReadBudget)
	return slices.ContainsFunc(occurrences, func(o calrecur.Occurrence) bool {
		return o.Original.Key() == original.Key()
	}), err == nil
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

// PrepareICalendar parses a calendar strictly and checks retained event sizes.
func PrepareICalendar(raw []byte) ([]PreparedICS, error) {
	return prepareICalendar(raw, "", false)
}

// PrepareICalendarImport parses a local calendar export leniently, skipping
// individual unreadable or oversized VEVENTs while retaining valid ones.
func PrepareICalendarImport(raw []byte) ([]PreparedICS, []calevent.SkippedICSEvent, error) {
	return prepareICalendarLenient(raw, "", "", false)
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
	// One resource holds a whole series, so an edit under another organizer
	// still belongs to it. A file or email can't link to another organizer.
	masters := make(map[string]string)
	for _, item := range prepared {
		if c := item.component; c.Event.Kind != calendarwindow.ExceptionKind {
			if _, seen := masters[c.UID]; seen {
				masters[c.UID] = ""
			} else {
				masters[c.UID] = c.Event.ProviderEventID
			}
		}
	}
	for i, item := range prepared {
		if master := masters[item.component.UID]; master != "" && item.EditedSeries() != "" && master != item.EditedSeries() {
			prepared[i].meta.SeriesID = master
		}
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

func prepareICalendarLenient(raw []byte, method, calendarZone string, fromEmail bool) ([]PreparedICS, []calevent.SkippedICSEvent, error) {
	components, skipped, err := calevent.ParseICSLenient(raw, method, calendarZone)
	if err != nil {
		return nil, skipped, &icsInterpretationError{err}
	}
	if fromEmail && len(components) > maxEmailCalendarEvents {
		return nil, skipped, &icsInterpretationError{fmt.Errorf("invitation has %d events, more than %d", len(components), maxEmailCalendarEvents)}
	}
	out := make([]PreparedICS, 0, len(components))
	attendees := 0
	for i, c := range components {
		attendees += len(c.Event.Attendees)
		if fromEmail && attendees > maxEmailCalendarAttendees {
			return nil, skipped, &icsInterpretationError{fmt.Errorf("invitation has more than %d attendees in all its events", maxEmailCalendarAttendees)}
		}
		if len(c.Raw) > maxMeetingRawBytes {
			skipped = append(skipped, calevent.SkippedICSEvent{
				Index:   i + 1,
				UID:     c.UID,
				Summary: c.Summary,
				Reason:  errMeetingRawTooLarge.Error(),
			})
			continue
		}
		out = append(out, PreparedICS{component: c, fromEmail: fromEmail, meta: calevent.ICSMetadata{Sequence: c.Sequence, Stamp: c.Stamp, Status: c.Event.Status, AllDay: c.Event.AllDay}})
	}
	if len(out) == 0 && len(skipped) > 0 {
		return nil, skipped, &icsInterpretationError{fmt.Errorf("no valid VEVENT in calendar (%d skipped; first: %s: %s)", len(skipped), skipped[0].Label(), skipped[0].Reason)}
	}
	return out, skipped, nil
}

func prepareICalendarIn(raw []byte, method, calendarZone string, fromEmail bool) ([]PreparedICS, error) {
	components, err := parseICalendar(raw, method, calendarZone)
	if err != nil {
		return nil, err
	}
	if fromEmail && len(components) > maxEmailCalendarEvents {
		return nil, &icsInterpretationError{fmt.Errorf("invitation has %d events, more than %d", len(components), maxEmailCalendarEvents)}
	}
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
	}
	return out, nil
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

func icsMessageRow(q boundQuerier, sourceID int64, messageID string) *sql.Row {
	return q.QueryRow(`SELECT m.id,m.metadata,r.raw_format,m.source_message_id FROM messages m JOIN message_raw r ON r.message_id=m.id WHERE m.source_id=? AND m.id IN (SELECT id FROM messages WHERE source_id=? AND source_message_id=? UNION ALL SELECT message_id FROM source_merge_archive_only_messages WHERE original_source_message_id=?) ORDER BY CASE WHEN m.source_message_id=? THEN 0 ELSE 1 END, m.id LIMIT 1`, sourceID, sourceID, messageID, messageID, messageID)
}

func organizerlessICSID(c calevent.ICSComponent) string {
	var key string
	if c.Event.Original != nil {
		key = c.Event.Original.Key()
	}
	return calevent.ICSMessageID("", c.UID, key)
}

// savedICSSeries is what an import of one organizer and UID finds saved.
type savedICSSeries struct {
	id int64
	// gained means the organizer owns the event or series saved without one.
	gained bool
	// older means part of the imported series is earlier than the saved one and
	// nothing in it is newer, so it doesn't change who organizes it.
	older bool
}

// savedICSSeriesFor decides once for a whole series, so its edited dates never
// split from it.
func savedICSSeriesFor(q boundQuerier, sourceID int64, item PreparedICS, items []PreparedICS) (savedICSSeries, error) {
	var none savedICSSeries
	c := item.component
	seriesID := calevent.ICSMessageID(c.OrganizerEmail, c.UID, "")
	var series *PreparedICS
	otherOrganizer := false
	for i, p := range items {
		if p.component.UID != c.UID {
			continue
		}
		if p.EventID() == seriesID {
			series = &items[i]
		}
		if !strings.EqualFold(p.component.OrganizerEmail, c.OrganizerEmail) {
			if p.component.OrganizerEmail == "" {
				return none, nil
			}
			otherOrganizer = true
		}
	}
	var id int64
	var metadata sql.NullString
	var format, messageID string
	if c.OrganizerEmail != "" {
		err := icsMessageRow(q, sourceID, seriesID).Scan(&id, &metadata, &format, &messageID)
		if err == nil {
			return none, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return none, fmt.Errorf("read prior ICS series: %w", err)
		}
	}
	err := icsMessageRow(q, sourceID, calevent.ICSMessageID("", c.UID, "")).Scan(&id, &metadata, &format, &messageID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && format != rawFormatICS {
		return none, nil
	}
	if err != nil {
		return none, fmt.Errorf("read prior ICS series: %w", err)
	}
	var meta calevent.ICSMetadata
	if err := json.Unmarshal([]byte(metadata.String), &meta); err != nil {
		return none, fmt.Errorf("decode retained ICS metadata: %w", err)
	}
	saved := savedICSSeries{id: id}
	for _, p := range items {
		if series == nil || p.component.UID != c.UID || !strings.EqualFold(p.component.OrganizerEmail, c.OrganizerEmail) {
			continue
		}
		var partID int64
		err := icsMessageRow(q, sourceID, organizerlessICSID(p.component)).Scan(&partID, &metadata, &format, &messageID)
		if errors.Is(err, sql.ErrNoRows) {
			saved.older = false
			break
		}
		if err != nil {
			return none, fmt.Errorf("read prior ICS revision: %w", err)
		}
		var part calevent.ICSMetadata
		if err := json.Unmarshal([]byte(metadata.String), &part); err != nil {
			return none, fmt.Errorf("decode retained ICS metadata: %w", err)
		}
		if icsRevisionNewer(p.component, part) {
			saved.older = false
			break
		}
		if p.component.Sequence < part.Sequence || p.component.Stamp.Before(part.Stamp) {
			saved.older = true
		}
	}
	switch {
	case c.OrganizerEmail == "":
	case meta.Organizer != nil && *meta.Organizer != "":
		saved.gained = strings.EqualFold(*meta.Organizer, c.OrganizerEmail)
	default:
		saved.gained = series != nil && !otherOrganizer
	}
	return saved, nil
}

// The caller holds the participant directory lock before writing calendar events.
func (s *Store) persistICalendarWith(ctx context.Context, tx *loggedTx, sourceID int64, items []PreparedICS, summary *ICalendarImportSummary) error {
	q := boundQuerier{ctx: ctx, q: tx}
	families := map[string]bool{}
	// Decide before writing, since saving a series changes its organizer.
	saved := map[string]savedICSSeries{}
	for _, item := range items {
		id := calevent.ICSMessageID(item.component.OrganizerEmail, item.component.UID, "")
		if _, done := saved[id]; done || item.fromEmail || item.current {
			continue
		}
		var err error
		if saved[id], err = savedICSSeriesFor(q, sourceID, item, items); err != nil {
			return err
		}
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := item.component.Event
		sourceMessageID := e.ProviderEventID
		var id int64
		var metadata sql.NullString
		var format string
		err := icsMessageRow(q, sourceID, e.ProviderEventID).Scan(&id, &metadata, &format, &sourceMessageID)
		series := saved[calevent.ICSMessageID(item.component.OrganizerEmail, item.component.UID, "")]
		organizerAdded := false
		if errors.Is(err, sql.ErrNoRows) && series.gained {
			err = icsMessageRow(q, sourceID, organizerlessICSID(item.component)).Scan(&id, &metadata, &format, &sourceMessageID)
			if errors.Is(err, sql.ErrNoRows) {
				// A new edited date is saved like its series, so it still matches if the organizer goes away.
				sourceMessageID = organizerlessICSID(item.component)
			}
			organizerAdded = err == nil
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
		// Keep a series and its edited dates under one organizer, even when only some have a newer revision.
		organizer := old.Organizer
		if exists && !item.fromEmail && !item.current && !series.older && (organizerAdded || organizer != nil) {
			if organizerAdded || e.Original == nil || slices.ContainsFunc(items, func(p PreparedICS) bool { return p.EventID() == item.EditedSeries() }) {
				organizer = &item.component.OrganizerEmail
			}
		}
		if !exists && series.gained {
			organizer = &item.component.OrganizerEmail
		}
		item.meta.Organizer = organizer
		relink := exists && organizer != nil && (old.Organizer == nil || !strings.EqualFold(*old.Organizer, *organizer)) && (e.Original != nil || slices.ContainsFunc(items, func(p PreparedICS) bool { return p.EditedSeries() == e.ProviderEventID }))
		// Only the organizer's own email creates or changes an event under its ID.
		if item.fromEmail && (item.sender == "" || !strings.EqualFold(item.sender, item.component.OrganizerEmail)) {
			reason := "sender is not the organizer"
			if item.component.OrganizerEmail == "" {
				reason = "invitation has no organizer"
			}
			slog.Warn("calendar invite ignored", "message_id", item.emailID, "reason", reason)
			summary.Unchanged++
			continue
		}
		familyID := id
		if series.gained && !exists {
			familyID = series.id
		}
		familyKey, familyExists, err := s.icsFamily(ctx, tx, sourceID, familyID, cmp.Or(item.SeriesID(), calevent.ICSMessageID(item.component.OrganizerEmail, item.component.UID, "")))
		if err != nil {
			return err
		}
		// Forwarding can break the proof as well, so such an email can still add
		// an event. It cannot replace or cancel one, or one of its occurrences.
		if item.forged && (exists || familyExists || e.Original != nil || e.Status == SyncStatusCancelled) {
			if !exists || icsRevisionNewer(item.component, old) {
				slog.Warn("calendar invite ignored", "message_id", item.emailID, "reason", "email failed the sender check (DMARC)")
			}
			summary.Unchanged++
			continue
		}
		if item.fromEmail {
			families[familyKey] = true
		}
		apply := !exists || item.current || icsRevisionNewer(item.component, old)
		if apply && exists && e.Status == SyncStatusCancelled && !item.current {
			merged, ok, err := s.mergeICSCancellationWith(ctx, tx, id, item.component.Raw, false)
			if err != nil {
				return err
			}
			if ok {
				mergedItem := item
				mergedItem.component = merged
				mergedItem.meta.Status = SyncStatusCancelled
				mergedItem.meta.AllDay = merged.Event.AllDay
				mergedItem.meta.Superseded = false
				mergedItem.meta.Organizer = organizer
				if err := s.persistICSDetailsWith(ctx, tx, sourceID, sourceMessageID, familyKey, mergedItem); err != nil {
					return err
				}
			} else {
				old.Sequence, old.Stamp, old.Status = item.meta.Sequence, item.meta.Stamp, SyncStatusCancelled
				old.Superseded = false
				old.Organizer = organizer
				if err := s.setICSMetadataWith(ctx, tx, id, old); err != nil {
					return err
				}
			}
		} else if !apply && exists && old.Status == SyncStatusCancelled && !item.current {
			merged, ok, err := s.mergeICSCancellationWith(ctx, tx, id, item.component.Raw, true)
			if err != nil {
				return err
			}
			if ok {
				mergedItem := item
				mergedItem.component = merged
				mergedItem.meta = old
				mergedItem.meta.Status = SyncStatusCancelled
				mergedItem.meta.AllDay = merged.Event.AllDay
				if relink {
					mergedItem.meta.Organizer = organizer
				}
				if err := s.persistICSDetailsWith(ctx, tx, sourceID, sourceMessageID, familyKey, mergedItem); err != nil {
					return err
				}
				if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
					return err
				}
				summary.Changed++
				continue
			}
			if relink {
				old.Organizer = organizer
				if err := s.setICSMetadataWith(ctx, tx, id, old); err != nil {
					return err
				}
				if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
					return err
				}
			}
		} else if apply {
			if err := s.persistICSDetailsWith(ctx, tx, sourceID, sourceMessageID, familyKey, item); err != nil {
				return err
			}
		} else if relink {
			old.Organizer = organizer
			if err := s.setICSMetadataWith(ctx, tx, id, old); err != nil {
				return err
			}
			if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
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
	for family := range families {
		if err := s.reconcileEmailSeries(ctx, tx, sourceID, family, summary); err != nil {
			return err
		}
	}
	return nil
}

// Revisit the retained series even on replay: mail may arrive newest first.
func (s *Store) reconcileEmailSeries(ctx context.Context, tx *loggedTx, sourceID int64, family string, summary *ICalendarImportSummary) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.id,m.metadata,r.raw_data,r.compression
 FROM messages m JOIN conversations c ON c.id=m.conversation_id
 JOIN message_raw r ON r.message_id=m.id
 WHERE m.source_id=? AND c.source_id=? AND c.source_conversation_id=? AND r.raw_format=?`, sourceID, sourceID, family, rawFormatICS)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type retained struct {
		id   int64
		item PreparedICS
	}
	var series *PreparedICS
	var edits []retained
	for rows.Next() {
		var id int64
		var metadata, compression sql.NullString
		var raw []byte
		if err := rows.Scan(&id, &metadata, &raw, &compression); err != nil {
			return err
		}
		data, err := rawmessage.DecodeArchived(id, raw, compression)
		if err != nil {
			continue
		}
		items, err := PrepareCalendarResource(data, "")
		if err != nil || len(items) != 1 {
			continue
		}
		item := items[0]
		if json.Unmarshal([]byte(metadata.String), &item.meta) != nil {
			continue
		}
		if item.component.Event.Kind == calendarwindow.ExceptionKind {
			edits = append(edits, retained{id, item})
		} else {
			series = &item
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if series == nil || series.meta.Status == SyncStatusCancelled {
		return nil
	}
	for _, edit := range edits {
		meta := edit.item.meta
		// Only a new revision of the edit can restore a superseded move.
		if meta.Superseded || meta.Stamp.IsZero() || !series.meta.Stamp.After(meta.Stamp) {
			continue
		}
		if series.component.Event.Kind == calendarwindow.SeriesKind {
			if generated, known := calendarSeriesGenerates(ctx, *series, edit.item); !known || generated {
				continue
			}
		}
		meta.Superseded = true
		if err := s.setICSMetadataWith(ctx, tx, edit.id, meta); err != nil {
			return err
		}
		summary.Changed++
	}
	return ctx.Err()
}

const icsFamilyQuery = `SELECT COALESCE(
 (SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=? AND m.source_id=?),
 (SELECT source_conversation_id FROM conversations WHERE source_id=? AND source_conversation_id=?),
 (SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=(
  SELECT id FROM (
   SELECT id FROM (SELECT a.message_id AS id FROM source_merge_archive_only_messages a JOIN messages m ON m.id=a.message_id WHERE a.original_source_message_id=? AND m.source_id=? ORDER BY a.message_id LIMIT 1) original
   UNION ALL
   SELECT id FROM (SELECT e.message_id AS id FROM calendar_events e JOIN source_merge_archive_only_messages a ON a.message_id=e.message_id JOIN messages m ON m.id=e.message_id WHERE e.series_provider_id=? AND m.source_id=? ORDER BY e.message_id LIMIT 1) exception
  ) candidates ORDER BY id LIMIT 1)))`

func (s *Store) icsFamily(ctx context.Context, tx *loggedTx, sourceID, retainedID int64, familyKey string) (string, bool, error) {
	var existing sql.NullString
	q := boundQuerier{ctx: ctx, q: tx}
	if err := q.QueryRow(icsFamilyQuery, retainedID, sourceID, sourceID, familyKey, familyKey, sourceID, familyKey, sourceID).Scan(&existing); err != nil {
		return "", false, fmt.Errorf("resolve ICS family conversation: %w", err)
	}
	if existing.Valid {
		return existing.String, true, nil
	}
	return familyKey, false, nil
}

func (s *Store) mergeICSCancellationWith(ctx context.Context, tx *loggedTx, id int64, incomingRaw []byte, storedIsNewer bool) (calevent.ICSComponent, bool, error) {
	var raw []byte
	var compression sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT raw_data, compression FROM message_raw WHERE message_id = ?`, id).Scan(&raw, &compression)
	if err != nil {
		return calevent.ICSComponent{}, false, fmt.Errorf("read stored ICS for cancellation merge: %w", err)
	}
	storedRaw, err := rawmessage.DecodeArchived(id, raw, compression)
	if err != nil {
		slog.Warn("skipping ICS cancellation merge: cannot decode stored raw", "message_id", id, "error", err)
		return calevent.ICSComponent{}, false, nil
	}
	newerRaw, olderRaw := incomingRaw, storedRaw
	if storedIsNewer {
		newerRaw, olderRaw = storedRaw, incomingRaw
	}
	merged, changed, err := calevent.MergeICSCancellation(newerRaw, olderRaw, "", storedIsNewer)
	if err != nil {
		slog.Warn("skipping ICS cancellation merge: cannot merge components", "message_id", id, "error", err)
		return calevent.ICSComponent{}, false, nil
	}
	if !changed {
		return calevent.ICSComponent{}, false, nil
	}
	if len(merged.Raw) > maxMeetingRawBytes {
		slog.Warn("skipping ICS cancellation merge: merged event exceeds size limit", "message_id", id, "bytes", len(merged.Raw))
		return calevent.ICSComponent{}, false, nil
	}
	return merged, true, nil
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
	body := icsBody(c)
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
	if e.Kind == calendarwindow.ExceptionKind {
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

func icsBody(c calevent.ICSComponent) string {
	e := c.Event
	var start, end time.Time
	if e.AllDay {
		start, _ = time.Parse(time.DateOnly, e.StartDate)
		end, _ = time.Parse(time.DateOnly, e.EndDate)
	} else if e.Start != nil {
		start = *e.Start
		if loc, err := calevent.LoadZone(e.EventTimeZone); err == nil {
			start = start.In(loc)
		}
		if e.End != nil {
			end = e.End.In(start.Location())
		}
	}
	var names []string
	for _, a := range e.Attendees {
		if a.Role != "room" && a.DisplayName != "" {
			names = append(names, a.DisplayName)
		}
	}
	return calevent.BodyText(c.Summary, calevent.WhenLine(start, end, e.AllDay), c.Location, mime.VisibleTextWithLinks(c.Description), names)
}

// CalendarZoneContext returns the configured zone for floating event times.
func (s *Store) CalendarZoneContext(ctx context.Context, sourceID int64) (string, error) {
	src, err := s.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return "", err
	}
	return calendarConfigZone(src.SyncConfig), nil
}

// RepairICSTextContext rebuilds search text without replacing invitation metadata.
func (s *Store) RepairICSTextContext(ctx context.Context, item ArchivedRawMessage, zone string) (changed, unreadable bool, err error) {
	items, err := PrepareCalendarResource(item.RawData, zone)
	if item.RawDecodeError != nil || err != nil || len(items) != 1 {
		return false, true, nil //nolint:nilerr // Count unreadable invitations and continue repairing the archive.
	}
	body := icsBody(items[0].component)
	snippet := textutil.SnippetFromBody(body)
	if body == item.BodyText && snippet == item.Snippet {
		return false, false, nil
	}
	err = s.RepairMessageBodyContext(ctx, item.MessageID, sql.NullString{String: body, Valid: body != ""}, sql.NullString{String: snippet, Valid: snippet != ""})
	return err == nil, false, err
}
