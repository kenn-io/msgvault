package githubsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/messageimport"
)

type threadMessage struct {
	key, kind, body string
	sender          *github.User
	sent            time.Time
	raw             any
}

func archiveMessages(ctx context.Context, writer *messageimport.Writer, thread threadState, title string, messages []threadMessage) (int, error) {
	added := 0
	for _, message := range messages {
		login := message.sender.GetLogin()
		sender := messageimport.MessageImportSender{Name: login, ID: strings.ToLower(login)}
		if login == "" {
			if message.kind == "github_event" {
				sender = messageimport.MessageImportSender{Name: "GitHub"}
			} else {
				sender = messageimport.MessageImportSender{Name: "ghost", ID: "ghost"}
			}
		}
		raw, err := json.Marshal(message.raw)
		if err != nil {
			return added, err
		}
		var payload any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&payload); err != nil {
			return added, err
		}
		write, err := writer.Write(ctx, messageimport.ImportedMessage{
			ExternalID: message.key, MessageType: message.kind,
			Conversation: messageimport.MessageImportConversation{ExternalID: thread.key(), Title: title},
			Sender:       sender, Title: title, BodyMarkdown: message.body,
			SentAt: message.sent.Format(time.RFC3339Nano), Metadata: map[string]any{"github": payload},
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
