package teams

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/meetingarchive"
)

// persistCall archives a call that ended in a meeting chat as a meeting note,
// keyed by the chat message, so a deleted call event deletes its note too.
// The note carries the call's start, duration and participants, so the
// meeting suggestions can match it to its calendar occurrence, and the call
// counts as attendance.
func (imp *Importer) persistCall(ctx context.Context, sourceID, convID int64, opts ImportOptions, ch Chat, gm *ChatMessage, chatMessageID int64, sum *ImportSummary, chatComplete *bool) error {
	sourceMessageID := "call:" + escapeSourceIDPart(ch.ID) + ":" + escapeSourceIDPart(gm.ID)
	call, ok := gm.callEnded()
	seconds, timed := isoDurationSeconds(call.CallDuration)
	// A call without a length never connected, so nobody attended it.
	if gm.DeletedDateTime == nil && (chatMessageID == 0 || !ok || !timed || seconds <= 0) {
		return nil
	}

	noteID, found, err := imp.store.LookupConversationIDContext(ctx, sourceID, sourceMessageID)
	if err != nil {
		return err
	}
	if found {
		tier, err := imp.store.ConversationTier(ctx, noteID)
		if err != nil {
			return err
		}
		if tier == conversationpolicy.Skip {
			return nil
		}
	}
	if gm.DeletedDateTime != nil {
		if err := imp.store.MarkMessageDeletedContext(ctx, sourceID, sourceMessageID); err != nil {
			*chatComplete = false
			if reportErr := imp.recordDeletionFailure(ctx, sum, sourceMessageID, err); reportErr != nil {
				return fmt.Errorf("save deletion of Teams post %s: %w; record failure: %w", sourceMessageID, err, reportErr)
			}
		}
		return nil
	}
	person := func(set *IdentitySet) (meetingarchive.Person, error) {
		id := identityOf(set)
		if id == nil {
			return meetingarchive.Person{}, nil
		}
		resolved, err := imp.res.resolveContact(ctx, id, convID)
		return meetingarchive.Person{
			ParticipantID: resolved.id,
			Name:          id.DisplayName,
			Email:         resolved.email,
			Phone:         resolved.phone,
		}, err
	}
	organizer, err := person(call.Initiator)
	if err != nil {
		return err
	}
	var attendees []meetingarchive.Person
	seen := make(map[int64]bool, len(call.CallParticipants)+1)
	if organizer.ParticipantID != 0 {
		seen[organizer.ParticipantID] = true
	}
	for _, p := range call.CallParticipants {
		attendee, err := person(p.Participant)
		if err != nil {
			return err
		}
		if attendee.ParticipantID != 0 && !seen[attendee.ParticipantID] {
			seen[attendee.ParticipantID] = true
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
	result, err := meetingarchive.New(imp.store).Upsert(ctx, meetingarchive.Snapshot{
		SourceID: sourceID, AccountEmail: opts.Email, SourceMessageID: sourceMessageID, SourceConversationID: sourceMessageID,
		Title: title, StartedAt: started, Raw: canonical, RawFormat: "meeting_json", Metadata: metadata,
		Organizer: owner, Attendees: attendees,
	}, meetingarchive.UpsertOptions{})
	if err != nil {
		return err
	}
	// A call event that comes back after a deletion restores its note.
	if err := imp.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, sourceMessageID); err != nil {
		return err
	}
	// Teams is a conversation-policy-managed source: classify the note's
	// conversation with its known call participant count so the note is visible
	// immediately to policy-gated search, API, and attendance queries.
	ref, err := imp.store.MessageConversation(ctx, result.MessageID)
	if err != nil {
		return err
	}
	if err := imp.store.SetConversationMemberCountContext(ctx, ref.ConversationID, len(seen)); err != nil {
		return err
	}
	if err := imp.store.SetConversationParentConversationIDContext(ctx, ref.ConversationID, ch.ID); err != nil {
		return err
	}
	_, err = imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{ref.ConversationID}, time.Now())
	return err
}
