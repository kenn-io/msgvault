package githubsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

type threadMessage struct {
	key, kind, body string
	sender          *github.User
	sent            time.Time
	raw             any
}

func archiveMessages(ctx context.Context, st *store.Store, sourceID int64, owner int64, participants map[string]int64, thread threadState, title string, messages []threadMessage) (int, error) {
	keys := make([]string, 0, len(messages))
	for _, message := range messages {
		keys = append(keys, message.key)
	}
	known, err := st.MessageExistsBatchContext(ctx, sourceID, keys)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, message := range messages {
		if _, ok := known[message.key]; ok {
			continue
		}
		login := message.sender.GetLogin()
		var senderID int64
		var members []store.ConversationParticipantRef
		var recipients []store.RecipientSet
		if login != "" {
			key := strings.ToLower(login)
			senderID = participants[key]
			if senderID == 0 {
				senderID, err = st.EnsureParticipantByIdentifierContext(ctx, "github", key, login)
				if err == nil {
					participants[key] = senderID
				}
			}
			if err != nil {
				return added, err
			}
			members = append(members, store.ConversationParticipantRef{ParticipantID: senderID, Role: "member"})
			recipients = append(recipients, store.RecipientSet{Type: "from", ParticipantIDs: []int64{senderID}, DisplayNames: []string{login}})
		}
		raw, err := json.Marshal(message.raw)
		if err != nil {
			return added, err
		}
		_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: message.key, MessageType: message.kind, SentAt: sql.NullTime{Time: message.sent, Valid: !message.sent.IsZero()}, SenderID: sql.NullInt64{Int64: senderID, Valid: senderID != 0}, IsFromMe: message.sender.GetID() != 0 && message.sender.GetID() == owner, Subject: sql.NullString{String: title, Valid: title != ""}, Snippet: sql.NullString{String: textutil.PrefixRunes(message.body, 200), Valid: message.body != ""}, SizeEstimate: int64(len(message.body))},
			Conversation: &store.ConversationPersistData{SourceConversationID: thread.key(), ConversationType: "github_thread", Title: title, Participants: members, PreserveExistingParticipants: true},
			BodyText:     sql.NullString{String: message.body, Valid: message.body != ""}, RawMIME: raw, RawFormat: "github_json", Recipients: recipients, FTS: &store.FTSDoc{Body: message.body, Subject: title},
		})
		if err != nil {
			return added, fmt.Errorf("archive %s: %w", message.key, err)
		}
		known[message.key] = 1
		added++
	}
	return added, nil
}
