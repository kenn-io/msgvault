package githubsync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
)

type threadMessage struct {
	key, kind, body string
	sender          *github.User
	sent            time.Time
	raw             any
	// updateOnly replaces an archived copy but never creates one.
	updateOnly bool
}

func archiveMessages(ctx context.Context, st *store.Store, sourceID int64, writer *messageimport.Writer, thread threadState, title string, messages []threadMessage) (int, error) {
	var updateOnly []string
	for _, message := range messages {
		if message.updateOnly {
			updateOnly = append(updateOnly, message.key)
		}
	}
	archived, err := st.MessageExistsBatchContext(ctx, sourceID, updateOnly)
	if err != nil {
		return 0, fmt.Errorf("look up archived messages: %w", err)
	}
	added := 0
	for _, message := range messages {
		if _, ok := archived[message.key]; message.updateOnly && !ok {
			continue
		}
		login := message.sender.GetLogin()
		sender := messageimport.MessageImportSender{Name: login, ID: strings.ToLower(login)}
		if login == "" {
			if message.kind == "github_event" {
				sender = messageimport.MessageImportSender{Name: "GitHub"}
			} else {
				sender = messageimport.MessageImportSender{Name: "ghost", ID: "ghost"}
			}
		}
		write, err := writer.Write(ctx, messageimport.ImportedMessage{
			ExternalID: message.key, MessageType: message.kind,
			Conversation: messageimport.MessageImportConversation{ExternalID: thread.key(), Title: title},
			Sender:       sender, Title: title, BodyMarkdown: message.body,
			SentAt: message.sent.Format(time.RFC3339Nano), Metadata: map[string]any{"github": message.raw},
		})
		if err != nil {
			return added, fmt.Errorf("archive %s: %w", message.key, err)
		}
		if write.Created {
			added++
		}
	}
	return added, nil
}
