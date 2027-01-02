package calsync

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/gcal/gcalmodel"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// sourceConfig is the JSON persisted in sources.sync_config for a calendar.
type sourceConfig struct {
	AccountEmail    string `json:"account_email"`
	CalendarID      string `json:"calendar_id"`
	CalendarSummary string `json:"calendar_summary,omitempty"`
	AccessRole      string `json:"access_role,omitempty"`
	Primary         bool   `json:"primary,omitzero"`
	TimeZone        string `json:"time_zone,omitempty"`
}

func buildSourceConfigJSON(c sourceConfig) string {
	b, err := json.Marshal(c, json.Deterministic(true))
	if err != nil {
		return "{}"
	}
	return string(b)
}

// eventMetadata is the structured JSON stored in messages.metadata. It carries
// the event facts that don't fit the messages columns (the interval end, all-day
// flag, status, recurrence rules, series linkage, and source links).
type eventMetadata struct {
	Status            string   `json:"status,omitempty"`
	AllDay            bool     `json:"all_day"`
	Start             string   `json:"start,omitempty"`
	End               string   `json:"end,omitempty"`
	TimeZone          string   `json:"time_zone,omitempty"`
	Recurrence        []string `json:"recurrence,omitempty"`
	RecurringEventID  string   `json:"recurring_event_id,omitempty"`
	OriginalStartTime string   `json:"original_start_time,omitempty"`
	ICalUID           string   `json:"ical_uid,omitempty"`
	Sequence          int      `json:"sequence,omitzero"`
	HTMLLink          string   `json:"html_link,omitempty"`
	HangoutLink       string   `json:"hangout_link,omitempty"`
	Transparency      string   `json:"transparency,omitempty"`
	Visibility        string   `json:"visibility,omitempty"`
	EventType         string   `json:"event_type,omitempty"`
	OrganizerEmail    string   `json:"organizer_email,omitempty"`
	CalendarID        string   `json:"calendar_id,omitempty"`
	AccountEmail      string   `json:"account_email,omitempty"`
}

func eventRaw(ev gcal.Event) ([]byte, error) {
	if len(ev.Raw) != 0 {
		return ev.Raw, nil
	}
	raw, err := json.Marshal(ev, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal raw event: %w", err)
	}
	return raw, nil
}

// ingestEvent persists a non-cancelled event through the canonical write path
// plus the metadata helper, and indexes it for FTS/embeddings. It is idempotent
// via UpsertMessage's ON CONFLICT(source_id, source_message_id).
func (s *Syncer) ingestEvent(ctx context.Context, sourceID int64, cal gcal.Calendar, ev gcal.Event) (int64, error) {
	smid := deriveSourceMessageID(ev)
	ev.Organizer.Email = gcalmodel.NormalizeParticipantEmail(ev.Organizer.Email)
	for i := range ev.Attendees {
		ev.Attendees[i].Email = gcalmodel.NormalizeParticipantEmail(ev.Attendees[i].Email)
	}

	// Organizer → sender, resolved through the email-keyed participant path so
	// calendar people dedupe with email contacts.
	var senderID int64
	if ev.Organizer.Email != "" {
		id, err := s.store.EnsureParticipantContext(ctx, ev.Organizer.Email, ev.Organizer.DisplayName, emailDomain(ev.Organizer.Email))
		if err != nil {
			return 0, fmt.Errorf("organizer participant: %w", err)
		}
		senderID = id
	}

	// Attendees → 'to' recipients + FTS toAddrs.
	var attendeeIDs []int64
	var attendeeNames []string
	var attendeeEmails []string
	for _, a := range ev.Attendees {
		if a.Email == "" {
			continue
		}
		pid, err := s.store.EnsureParticipantContext(ctx, a.Email, a.DisplayName, emailDomain(a.Email))
		if err != nil {
			return 0, fmt.Errorf("attendee participant: %w", err)
		}
		attendeeIDs = append(attendeeIDs, pid)
		attendeeNames = append(attendeeNames, a.DisplayName)
		attendeeEmails = append(attendeeEmails, a.Email)
	}

	// Only the series master (or a standalone event) sets the conversation
	// title. A per-instance exception keeps its edited summary on its own message
	// row, but must not overwrite the shared series title — otherwise the
	// conversation label flaps as the master and edited instances re-deliver
	// across syncs. Passing "" preserves the existing title (EnsureConversation
	// only overwrites with a non-empty title).
	convTitle := ev.Summary
	if ev.RecurringEventID != "" {
		convTitle = ""
	}
	convID, err := s.store.EnsureConversationWithTypeContext(ctx, sourceID, conversationKey(ev), gcal.ConversationType, convTitle)
	if err != nil {
		return 0, fmt.Errorf("ensure conversation: %w", err)
	}

	body := serializeBody(ev)
	subject := ev.Summary
	identityFromMe := !ev.Organizer.Self &&
		ev.Organizer.Email != "" &&
		strings.EqualFold(ev.Organizer.Email, s.opts.AccountEmail)
	fromMe := ev.Organizer.Self || identityFromMe

	msgID, err := s.store.UpsertMessageContext(ctx, &store.Message{
		ConversationID:          convID,
		SourceID:                sourceID,
		SourceMessageID:         smid,
		MessageType:             gcal.MessageTypeCalendarEvent,
		SentAt:                  eventSentAt(ev),
		SenderID:                sql.NullInt64{Int64: senderID, Valid: senderID != 0},
		IsFromMe:                fromMe,
		IdentityDerivedIsFromMe: identityFromMe,
		Subject:                 sql.NullString{String: subject, Valid: subject != ""},
		Snippet:                 sql.NullString{String: Snippet(body), Valid: body != ""},
		SizeEstimate:            int64(len(body)),
	})
	if err != nil {
		return 0, fmt.Errorf("upsert message: %w", err)
	}

	metaJSON, err := json.Marshal(buildMetadata(ev, cal, s.opts.AccountEmail), json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("marshal metadata: %w", err)
	}
	if err := s.store.SetMessageMetadataContext(ctx, msgID, sql.NullString{String: string(metaJSON), Valid: true}); err != nil {
		return 0, fmt.Errorf("set metadata: %w", err)
	}

	if err := s.store.UpsertMessageBodyContext(ctx, msgID, sql.NullString{String: body, Valid: body != ""}, sql.NullString{}); err != nil {
		return 0, fmt.Errorf("upsert body: %w", err)
	}

	raw, err := eventRaw(ev)
	if err != nil {
		return 0, err
	}
	if err := s.store.UpsertMessageRawWithFormatContext(ctx, msgID, raw, gcal.RawFormat); err != nil {
		return 0, fmt.Errorf("upsert raw: %w", err)
	}

	// Replace recipients UNCONDITIONALLY (even with empty sets) so re-syncing an
	// event that lost its organizer or all attendees clears the stale rows.
	// ReplaceMessageRecipients DELETEs the existing rows of that type first, then
	// no-ops the insert on an empty slice — a guarded call would skip the DELETE
	// and leave stale 'from'/'to' rows that desync from the (always-rewritten)
	// FTS to_addr column.
	var fromIDs []int64
	var fromNames []string
	if senderID != 0 {
		fromIDs = []int64{senderID}
		fromNames = []string{ev.Organizer.DisplayName}
	}
	if err := s.store.ReplaceMessageRecipientsContext(ctx, msgID, "from", fromIDs, fromNames); err != nil {
		return 0, fmt.Errorf("replace from recipient: %w", err)
	}
	if err := s.store.ReplaceMessageRecipientsContext(ctx, msgID, "to", attendeeIDs, attendeeNames); err != nil {
		return 0, fmt.Errorf("replace to recipients: %w", err)
	}

	// FTS: raw attendee emails go ONLY through the toAddrs column, never the
	// body, so BM25/ts_rank doesn't double-count them and embeddings see only
	// semantic prose.
	if err := s.store.UpsertFTSContext(ctx, msgID, subject, body, ev.Organizer.Email, strings.Join(attendeeEmails, " "), ""); err != nil {
		s.logger.Warn("upsert calendar event fts failed", "message_id", msgID, "event_id", smid, "error", err)
	}

	// A live event saved after a complete full sync marked it deleted is current
	// again, whether a later sync returned it or msgvault wrote it through.
	if !ev.IsCancelled() {
		if err := s.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, smid); err != nil {
			return 0, fmt.Errorf("clear deletion mark: %w", err)
		}
	}
	return msgID, nil
}

// flagCancelled retains a cancelled event rather than soft-deleting it. If the
// row already exists, it flips metadata.status to "cancelled" while preserving
// every other stored field (a cancellation delta usually arrives with empty
// summary/start, so re-upserting would wipe the archived event). If the row was
// never seen, it inserts a minimal tombstone whose metadata records the
// cancellation. The bool reports a new tombstone or a status change.
func (s *Syncer) flagCancelled(ctx context.Context, sourceID int64, cal gcal.Calendar, ev gcal.Event) (int64, bool, error) {
	smid := deriveSourceMessageID(ev)
	existing, err := s.store.MessageExistsBatchContext(ctx, sourceID, []string{smid})
	if err != nil {
		return 0, false, fmt.Errorf("lookup existing event: %w", err)
	}
	if id, ok := existing[smid]; ok {
		existing, err := s.store.GetMessageMetadataContext(ctx, id)
		if err != nil {
			return 0, false, fmt.Errorf("read metadata: %w", err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(existing.String), &m); err != nil || m == nil {
			m = map[string]any{}
		}
		if m["status"] == gcal.StatusCancelled {
			return id, false, nil
		}
		m["status"] = gcal.StatusCancelled
		b, err := json.Marshal(m, json.Deterministic(true))
		if err != nil {
			return 0, false, fmt.Errorf("marshal merged metadata: %w", err)
		}
		if err := s.store.SetMessageMetadataContext(ctx, id, sql.NullString{String: string(b), Valid: true}); err != nil {
			return 0, false, fmt.Errorf("flag cancelled metadata: %w", err)
		}
		return id, true, nil
	}
	// Never-seen cancellation: record it as a tombstone via the normal path.
	// ev.Status == "cancelled" flows into metadata.status.
	id, err := s.ingestEvent(ctx, sourceID, cal, ev)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// redactsPrivateEvents reports whether Google redacts private event details on
// cal for the syncing account. Owners and full writers see private details, so
// empty fields on those roles represent real edits rather than redaction.
func redactsPrivateEvents(cal gcal.Calendar) bool {
	switch cal.AccessRole {
	case accessRoleReader, "freeBusyReader", "writerWithoutPrivateAccess":
		return true
	default:
		return false
	}
}

// isRedactedPrivate reports whether Google returned a shared-calendar event
// marked private whose details have been stripped for a read-only viewer.
func isRedactedPrivate(ev gcal.Event) bool {
	return ev.Visibility == "private" &&
		strings.TrimSpace(ev.Summary) == "" &&
		strings.TrimSpace(ev.Description) == "" &&
		strings.TrimSpace(ev.Location) == "" &&
		len(ev.Attendees) == 0
}

// mergeRedactedPrivate overlays previously archived descriptive fields onto an
// incoming redacted private event while keeping the incoming event's current
// schedule, status, and visibility. Both the Go struct and stored raw JSON are
// updated so search text and calendar projections stay aligned.
func mergeRedactedPrivate(priorRaw []byte, ev *gcal.Event) error {
	if len(priorRaw) == 0 {
		return nil
	}
	oldEv, err := gcalmodel.DecodeEvent(priorRaw)
	if err != nil {
		return fmt.Errorf("decode archived private event: %w", err)
	}
	if strings.TrimSpace(oldEv.Summary) == "" &&
		strings.TrimSpace(oldEv.Description) == "" &&
		strings.TrimSpace(oldEv.Location) == "" &&
		len(oldEv.Attendees) == 0 {
		return nil
	}
	ev.Summary = oldEv.Summary
	ev.Description = oldEv.Description
	ev.Location = oldEv.Location
	ev.Attendees = oldEv.Attendees
	if ev.Organizer.Email == "" {
		ev.Organizer = oldEv.Organizer
	}
	if ev.HangoutLink == "" {
		ev.HangoutLink = oldEv.HangoutLink
	}
	if ev.HTMLLink == "" {
		ev.HTMLLink = oldEv.HTMLLink
	}
	if ev.ICalUID == "" {
		ev.ICalUID = oldEv.ICalUID
	}

	incomingRaw, err := eventRaw(*ev)
	if err != nil {
		return err
	}
	var priorFields, incomingFields map[string]jsontext.Value
	if err := json.Unmarshal(priorRaw, &priorFields); err != nil {
		return fmt.Errorf("decode archived private event raw: %w", err)
	}
	if err := json.Unmarshal(incomingRaw, &incomingFields); err != nil {
		return fmt.Errorf("decode incoming private event raw: %w", err)
	}
	if incomingFields == nil {
		incomingFields = make(map[string]jsontext.Value)
	}
	for _, key := range []string{"summary", "description", "location", "attendees"} {
		if val, ok := priorFields[key]; ok {
			incomingFields[key] = val
		}
	}
	for _, key := range []string{"organizer", "hangoutLink", "htmlLink", "iCalUID", "conferenceData", "attachments"} {
		if _, hasNew := incomingFields[key]; !hasNew {
			if val, ok := priorFields[key]; ok {
				incomingFields[key] = val
			}
		}
	}
	merged, err := json.Marshal(incomingFields, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal merged private event raw: %w", err)
	}
	ev.Raw = merged
	return nil
}

// deriveSourceMessageID is the idempotency key: a standalone event or series
// master uses event.id; a recurring instance/exception/cancellation uses
// recurringEventId|originalStartTime so each occurrence upserts independently
// and a single cancelled occurrence flags only its own row. An original start
// that was only resolved from an offset-free dateTime plus timeZone keeps
// event.id, the key archives held before such values decoded to an instant.
// Google keeps one original-start representation per occurrence, so this key
// stays stable across syncs.
func deriveSourceMessageID(ev gcal.Event) string {
	if ev.RecurringEventID != "" {
		if orig := ev.OriginalStartTime; orig.Date == "" && !orig.DateTime.IsZero() && orig.ResolvedFromTimeZone {
			return ev.ID
		}
		if key := originalStartKey(ev.OriginalStartTime); key != "" {
			return ev.RecurringEventID + "|" + key
		}
	}
	return ev.ID
}

func originalStartKey(dt gcal.EventDateTime) string {
	if dt.Date != "" {
		return dt.Date
	}
	if !dt.DateTime.IsZero() {
		return dt.DateTime.UTC().Format(time.RFC3339)
	}
	return ""
}

// conversationKey groups a recurring series under one conversation; standalone
// events each get their own.
func conversationKey(ev gcal.Event) string {
	if ev.RecurringEventID != "" {
		return "event:" + ev.RecurringEventID
	}
	return "event:" + ev.ID
}

// eventSentAt is the universal time axis: the event start, falling back to the
// occurrence's original start (for cancellation tombstones that omit start).
// Normalize to UTC so SQLite stores UTC timestamps matching email messages
// rather than offset-bearing text.
func eventSentAt(ev gcal.Event) sql.NullTime {
	if t, ok := ev.Start.Instant(); ok {
		return sql.NullTime{Time: t.UTC(), Valid: true}
	}
	if t, ok := ev.OriginalStartTime.Instant(); ok {
		return sql.NullTime{Time: t.UTC(), Valid: true}
	}
	return sql.NullTime{}
}

// buildMetadata projects an event into the metadata payload.
func buildMetadata(ev gcal.Event, cal gcal.Calendar, accountEmail string) eventMetadata {
	return eventMetadata{
		Status:            ev.Status,
		AllDay:            ev.Start.IsAllDay(),
		Start:             dateTimeString(ev.Start),
		End:               dateTimeString(ev.End),
		TimeZone:          ev.Start.TimeZone,
		Recurrence:        ev.Recurrence,
		RecurringEventID:  ev.RecurringEventID,
		OriginalStartTime: originalStartKey(ev.OriginalStartTime),
		ICalUID:           ev.ICalUID,
		Sequence:          ev.Sequence,
		HTMLLink:          ev.HTMLLink,
		HangoutLink:       ev.HangoutLink,
		Transparency:      ev.Transparency,
		Visibility:        ev.Visibility,
		EventType:         ev.EventType,
		OrganizerEmail:    ev.Organizer.Email,
		CalendarID:        cal.ID,
		AccountEmail:      accountEmail,
	}
}

func dateTimeString(dt gcal.EventDateTime) string {
	if dt.Date != "" {
		return dt.Date
	}
	if !dt.DateTime.IsZero() {
		return dt.DateTime.Format(time.RFC3339)
	}
	return ""
}

// serializeBody is the single body_text shared by FTS body and embeddings:
// title, time range, location, description, and attendee DISPLAY NAMES. Raw
// attendee email addresses are deliberately excluded (they reach FTS via the
// toAddrs column only).
func serializeBody(ev gcal.Event) string {
	var names []string
	for _, a := range ev.Attendees {
		if a.DisplayName != "" {
			names = append(names, a.DisplayName)
		}
	}
	return calevent.BodyText(ev.Summary, whenLine(ev), ev.Location, mime.VisibleTextWithLinks(ev.Description), names)
}

// whenLine renders a human/searchable time range.
func whenLine(ev gcal.Event) string {
	start, ok := ev.Start.Instant()
	if !ok {
		return ""
	}
	end, _ := ev.End.Instant()
	if ev.Start.IsAllDay() && !ev.End.IsAllDay() {
		end = time.Time{}
	}
	return calevent.WhenLine(start, end, ev.Start.IsAllDay())
}

// Snippet returns a trimmed calendar-event preview of at most 200 bytes without splitting valid UTF-8.
func Snippet(body string) string {
	const maxSnippetBytes = 200
	return textcut.PrefixBytes(strings.TrimSpace(body), maxSnippetBytes)
}
