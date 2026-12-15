package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/sourcescope"
)

// DraftThreadFacts describes the visible thread and the message being answered.
// No message content or identifiers leave the store.
type DraftThreadFacts struct {
	MissingThread, MissingLatest  bool
	LatestMine, OnTo, OnCc        bool
	Group, Mentioned, ReplyToMine bool
}

// DraftThreadFactsContext selects and classifies messages in one snapshot so
// the sender scope cannot change between checking visibility and reading a row.
func (s *Store) DraftThreadFactsContext(ctx context.Context, sourceID, conversationID, targetID int64) (DraftThreadFacts, error) {
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return DraftThreadFacts{}, err
	}
	defer release()

	scope, args := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	parentScope, parentArgs := s.incomingScopeClause(ctx, "p.id", "p.source_id")
	parentArgs = append(parentArgs, sourceID, conversationID, targetID)
	var kind, sourceType, identifier string
	var parentID int64
	err = s.db.QueryRowContext(ctx, `
		SELECT c.conversation_type, src.source_type, src.identifier, COALESCE(p.id, 0)
		FROM messages m JOIN sources src ON src.id = m.source_id
		JOIN conversations c ON c.id = m.conversation_id AND c.source_id = m.source_id
		LEFT JOIN messages p ON p.id = m.reply_to_message_id AND p.conversation_id = m.conversation_id
			AND p.source_id = m.source_id`+parentScope+`
		WHERE m.source_id = ? AND m.conversation_id = ? AND m.id = ?`+scope,
		append(parentArgs, args...)...).Scan(&kind, &sourceType, &identifier, &parentID)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftThreadFacts{MissingThread: true}, nil
	}
	if err != nil {
		return DraftThreadFacts{}, fmt.Errorf("read reply target: %w", err)
	}

	latestID, err := s.latestDraftThreadMessage(ctx, sourceID, conversationID, targetID, kind == "channel")
	if err != nil {
		return DraftThreadFacts{}, err
	}
	facts := DraftThreadFacts{MissingLatest: latestID == 0, Group: kind == "group_chat" || kind == "channel"}
	ids := []int64{targetID}
	if latestID != 0 && latestID != targetID {
		ids = append(ids, latestID)
	}
	if facts.Group && parentID != 0 && parentID != latestID && parentID != targetID {
		ids = append(ids, parentID)
	}

	// A delegated check must not reveal identities belonging to other sources.
	// Chat also needs the source's own handles, including Slack's workspace owner.
	var owners loopOwners
	if kind == "email_thread" && !sourcescope.IncomingRestricted(ctx) {
		owners, err = s.loopOwnerIdentities(ctx)
		if err != nil {
			return DraftThreadFacts{}, err
		}
	} else {
		self, err := resolveConversationPolicySourceSelfWith(ctx, s.db, sourceID, sourceType, identifier)
		if err != nil {
			return DraftThreadFacts{}, err
		}
		owners.participants = make(map[int64]struct{}, len(self.selfIDs))
		for _, id := range self.selfIDs {
			owners.participants[id] = struct{}{}
		}
	}
	messages, err := s.loopMessages(ctx, ids, owners)
	if err != nil {
		return DraftThreadFacts{}, err
	}
	for _, m := range messages {
		if m.ID == latestID {
			facts.LatestMine = m.Direction == DirectionOutbound
		}
		if facts.Group && m.ID == parentID {
			facts.ReplyToMine = m.Direction == DirectionOutbound
		}
		if m.ID != targetID {
			continue
		}
		for _, r := range m.Recipients {
			if !r.IsOwner {
				continue
			}
			switch r.Type {
			case "to":
				facts.OnTo = kind == "email_thread"
			case "cc":
				facts.OnCc = kind == "email_thread"
			case "mention":
				facts.Mentioned = true
			}
		}
	}
	return facts, nil
}

func (s *Store) latestDraftThreadMessage(ctx context.Context, sourceID, conversationID, targetID int64, channel bool) (int64, error) {
	scope, senderArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	where := "m.source_id = ? AND m.conversation_id = ?" + scope
	args := append([]any{sourceID, conversationID}, senderArgs...)
	var prefix string
	if channel {
		// Follow visible reply links both ways from the target. UNION terminates
		// even on cycles, and an unrelated channel post cannot settle a thread.
		prefix = `WITH RECURSIVE thread(id, parent) AS (
			SELECT id, reply_to_message_id FROM messages WHERE id = ?
			UNION
			SELECT m.id, m.reply_to_message_id FROM messages m
			JOIN thread t ON m.id = t.parent OR m.reply_to_message_id = t.id
			WHERE ` + where + `
		) `
		args = append([]any{targetID}, args...)
		where = "m.id IN (SELECT id FROM thread)"
	}
	var id int64
	err := s.db.QueryRowContext(ctx, prefix+`SELECT m.id FROM messages m JOIN sources src ON src.id = m.source_id
		WHERE `+where+` AND `+s.loopLiveMessageSQL("m", "src")+`
		ORDER BY `+s.loopTimeKey("m.sent_at")+` DESC, m.id DESC LIMIT 1`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read newest reply thread message: %w", err)
	}
	return id, nil
}
