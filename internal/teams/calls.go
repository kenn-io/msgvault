package teams

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/meetingarchive"
)

// persistCall archives a call that ended in a meeting chat as a meeting note,
// keyed by the chat message, so a deleted call event deletes its note too.
// The note carries the call's start, duration and participants, so the
// meeting suggestions can match it to its calendar occurrence, and the call
// counts as attendance.
func (imp *Importer) persistCall(ctx context.Context, sourceID int64, opts ImportOptions, ch Chat, gm *ChatMessage, chatMessageID int64) error {
	sourceMessageID := "call:" + escapeSourceIDPart(ch.ID) + ":" + escapeSourceIDPart(gm.ID)
	if gm.DeletedDateTime != nil {
		return imp.store.MarkMessageDeletedContext(ctx, sourceID, sourceMessageID)
	}
	if chatMessageID == 0 {
		return nil
	}
	call, ok := gm.callEnded()
	seconds, timed := isoDurationSeconds(call.CallDuration)
	// A call without a length never connected, so nobody attended it.
	if !ok || !timed || seconds <= 0 {
		return nil
	}
	person := func(set *IdentitySet) (meetingarchive.Person, error) {
		id := identityOf(set)
		if id == nil {
			return meetingarchive.Person{}, nil
		}
		pid, err := imp.res.resolve(ctx, id)
		return meetingarchive.Person{ParticipantID: pid, Name: id.DisplayName}, err
	}
	organizer, err := person(call.Initiator)
	if err != nil {
		return err
	}
	var attendees []meetingarchive.Person
	for _, p := range call.CallParticipants {
		attendee, err := person(p.Participant)
		if err != nil {
			return err
		}
		if attendee.ParticipantID != 0 && attendee.ParticipantID != organizer.ParticipantID {
			attendees = append(attendees, attendee)
		}
	}
	var owner *meetingarchive.Person
	if organizer.ParticipantID != 0 {
		owner = &organizer
	}

	title := strings.TrimSpace(ch.Topic)
	if title == "" {
		title = "Teams call"
	}
	ended := gm.CreatedDateTime.UTC()
	started := ended.Add(-time.Duration(seconds * float64(time.Second)))
	normalized := map[string]any{
		"title": title, "call_id": call.CallID,
		"started_at": started, "ended_at": ended, "duration_seconds": seconds, "teams": gm.EventDetail,
	}
	if ch.OnlineInfo != nil && ch.OnlineInfo.JoinWebURL != "" {
		normalized["join_url"] = ch.OnlineInfo.JoinWebURL
	}
	raw, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return err
	}
	canonical := jsontext.Value(raw)
	if err := canonical.Canonicalize(); err != nil {
		return err
	}
	metadata, err := json.Marshal(map[string]any{"provider": sourceTypeTeams, "chat_message_id": chatMessageID}, json.Deterministic(true))
	if err != nil {
		return err
	}
	_, err = meetingarchive.New(imp.store).Upsert(ctx, meetingarchive.Snapshot{
		SourceID: sourceID, AccountEmail: opts.Email, SourceMessageID: sourceMessageID, SourceConversationID: sourceMessageID,
		Title: title, StartedAt: started, Raw: canonical, RawFormat: "meeting_json", Metadata: metadata,
		Organizer: owner, Attendees: attendees,
	}, meetingarchive.UpsertOptions{})
	if err != nil {
		return err
	}
	// A call event that comes back after a deletion restores its note.
	return imp.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, sourceMessageID)
}
