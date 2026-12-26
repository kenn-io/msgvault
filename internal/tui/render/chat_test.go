package render

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/query"
)

func TestChatContextLinesDistinguishThreadsFromDirectReplies(t *testing.T) {
	first := int64(1)
	messages := map[int64]query.MessageSummary{first: {FromName: "Ann", Snippet: "Dinner on Friday?"}}
	for _, tt := range []struct {
		source, id, loaded, missing string
	}{
		{"slack", "123.456", "↳ in thread Ann: Dinner on Friday?", "↳ in thread"},
		{"imessage", "abc", "↳ in thread Ann: Dinner on Friday?", "↳ in thread"},
		{"teams", "channel:team1:chanA:c2", "↳ in thread Ann: Dinner on Friday?", "↳ in thread"},
		{"teams", "chat:chat1:m2", "↳ replying to Ann: Dinner on Friday?", "↳ replying to an earlier message"},
	} {
		t.Run(tt.source+"/"+tt.id, func(t *testing.T) {
			msg := query.MessageSummary{MessageType: tt.source, SourceMessageID: tt.id, ReplyToMessageID: &first}
			assert.Equal(t, []string{tt.loaded}, ChatContextLines(messages, msg, "", 80))
			assert.Equal(t, []string{tt.missing}, ChatContextLines(nil, msg, "", 80))
		})
	}
}

func TestChatContextLinesKeepQuoteAfterLongSender(t *testing.T) {
	first := int64(1)
	messages := map[int64]query.MessageSummary{first: {FromName: strings.Repeat("李", 60), Snippet: "Dinner?"}}
	lines := ChatContextLines(messages, query.MessageSummary{ReplyToMessageID: &first}, "", 40)
	assert.Contains(t, lines[0], "李")
	assert.Contains(t, lines[0], ": Dinner?")
}
