package slack

import (
	"database/sql"
	"math"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// messageType is the msgvault message_type for all Slack-archived messages.
const messageType = "slack"

// sourceMessageID composes the archive identity of a Slack message. A ts is
// only unique within its channel, hence the composite key.
func sourceMessageID(channelID, ts string) string {
	return channelID + ":" + ts
}

// mentionRe matches user mentions in raw Slack message text: <@U123>,
// <@W123> (Enterprise Grid), optionally with a |label suffix.
var mentionRe = regexp.MustCompile(`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>`)

// tokenRe matches every <…> mrkdwn token for text rendering.
var tokenRe = regexp.MustCompile(`<([^<>]+)>`)

// MentionedUserIDs returns the user IDs mentioned in the message text and
// in the mrkdwn attachment/block text rendered into its body (deduped, in
// first-appearance order).
func (m *Message) MentionedUserIDs() []string {
	sources := []string{m.Text}
	noName := func(string) string { return "" }
	if m.rendersPayload(strings.TrimSpace(renderText(m.Text, noName))) {
		for _, src := range payloadSources(m) {
			// Slack shows <@U123> in plain_text literally, so it mentions no one.
			if src.Type == "mrkdwn" {
				sources = append(sources, src.Text)
			}
		}
	}
	var ids []string
	seen := map[string]bool{}
	for _, src := range sources {
		for _, match := range mentionRe.FindAllStringSubmatch(src, -1) {
			if id := match[1]; !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// rendersPayload reports whether the message body includes attachment and
// block text: always for bots, and for anyone whose rendered, trimmed message
// text is empty.
func (m *Message) rendersPayload(text string) bool {
	return m.BotID != "" || text == ""
}

// renderText converts raw Slack mrkdwn to plain text for FTS and display:
// mention/channel/link tokens are resolved to readable forms and HTML
// entities unescaped. lookupName resolves a user ID to a display name (may
// return "").
func renderText(raw string, lookupName func(userID string) string) string {
	text := tokenRe.ReplaceAllStringFunc(raw, func(tok string) string {
		inner := tok[1 : len(tok)-1]
		body, label, hasLabel := strings.Cut(inner, "|")
		switch {
		case strings.HasPrefix(body, "@"):
			if hasLabel && label != "" {
				return "@" + label
			}
			if name := lookupName(strings.TrimPrefix(body, "@")); name != "" {
				return "@" + name
			}
			return "@" + strings.TrimPrefix(body, "@")
		case strings.HasPrefix(body, "#"):
			if hasLabel && label != "" {
				return "#" + label
			}
			return body
		case strings.HasPrefix(body, "!"):
			// Special mentions: <!here>, <!channel>, <!everyone>, <!date^…|fallback>.
			if hasLabel && label != "" {
				return label
			}
			return "@" + strings.TrimPrefix(body, "!")
		default:
			// Link: <url> or <url|label>.
			if hasLabel && label != "" {
				return label + " (" + body + ")"
			}
			return body
		}
	})
	return unescapeEntities(text)
}

// unescapeEntities decodes the three HTML entities Slack uses in message text.
func unescapeEntities(text string) string {
	text = strings.ReplaceAll(text, "&lt;", "<")
	text = strings.ReplaceAll(text, "&gt;", ">")
	text = strings.ReplaceAll(text, "&amp;", "&")
	return text
}

// placeholderBody synthesizes a searchable body for text-less messages.
func placeholderBody(m *Message) string {
	if len(m.Files) > 0 {
		if m.Files[0].Name != "" {
			return "[file: " + m.Files[0].Name + "]"
		}
		return "[file]"
	}
	return ""
}

// payloadText extracts searchable text from legacy attachments and Block Kit
// blocks — where bots and integrations often carry their entire content
// while the message text stays empty.
func payloadText(m *Message, lookupName func(string) string) string {
	var parts []string
	for _, src := range payloadSources(m) {
		var s string
		if src.Type == "plain_text" {
			s = unescapeEntities(src.Text) // <…> is literal here, not a token
		} else {
			s = renderText(src.Text, lookupName)
		}
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// payloadSources returns the raw texts of a message's legacy attachments and
// Block Kit blocks, in body order, each with its Slack text type. Per
// attachment, the mandatory fallback summary replaces the individual parts,
// except fields it does not already state. rich_text blocks are skipped (they
// duplicate the message text field).
func payloadSources(m *Message) []BlockText {
	var src []BlockText
	mrkdwn := func(text string) { src = append(src, BlockText{Type: "mrkdwn", Text: text}) }
	for i := range m.Attachments {
		a := &m.Attachments[i]
		if a.Fallback != "" {
			mrkdwn(a.Fallback)
		} else {
			mrkdwn(a.Pretext)
			mrkdwn(a.Title)
			mrkdwn(a.Text)
		}
		for _, f := range a.Fields {
			field := f.Value
			if f.Title != "" {
				field = f.Title + ": " + f.Value
			}
			if !containsWords(a.Fallback, field) {
				mrkdwn(field)
			}
		}
		if a.Fallback == "" {
			mrkdwn(a.Footer)
		}
	}
	for i := range m.Blocks {
		b := &m.Blocks[i]
		switch b.Type {
		case "section", "header":
			if b.Text != nil {
				src = append(src, *b.Text)
			}
			src = append(src, b.Fields...)
		case "context":
			for _, e := range b.Elements {
				src = append(src, BlockText(e))
			}
		}
	}
	return src
}

// containsWords reports whether text contains phrase as a run of whole words,
// ignoring spacing and the punctuation around each word, so "Severity: 1" is
// not found in "Severity: 10".
func containsWords(text, phrase string) bool {
	normalize := func(s string) string {
		words := strings.Fields(s)
		for i, w := range words {
			words[i] = strings.TrimRight(strings.TrimLeft(w, "(["), ".,;)]")
		}
		return " " + strings.Join(words, " ") + " "
	}
	return strings.Contains(normalize(text), normalize(phrase))
}

// mapMessage converts a Slack Message into a store.Message plus its rendered
// plain-text body. isFromMe is decided by the caller (archiving user's ID).
//
// Legacy-attachment/block text is appended for bot-authored messages and
// used as the body for text-less ones. Message text that the payload already
// contains as whole lines is not repeated. User messages WITH text keep only
// that text: their attachments are link unfurls, and indexing page previews
// would pollute FTS with content the person never wrote.
func mapMessage(m *Message, channelID string, conversationID, storeSourceID int64, isFromMe bool, lookupName func(string) string) (store.Message, string) {
	text := strings.TrimSpace(renderText(m.Text, lookupName))
	if m.rendersPayload(text) {
		if extra := payloadText(m, lookupName); extra != "" {
			if text == "" || strings.Contains("\n"+extra+"\n", "\n"+text+"\n") {
				text = extra
			} else {
				text += "\n" + extra
			}
		}
	}
	if text == "" {
		text = placeholderBody(m)
	}
	t := tsTime(m.TS)
	msg := store.Message{
		ConversationID:  conversationID,
		SourceID:        storeSourceID,
		SourceMessageID: sourceMessageID(channelID, m.TS),
		MessageType:     messageType,
		SentAt:          sql.NullTime{Time: t, Valid: !t.IsZero()},
		ReceivedAt:      sql.NullTime{Time: t, Valid: !t.IsZero()},
		IsFromMe:        isFromMe,
		Snippet:         sql.NullString{String: textutil.PrefixRunes(text, 100), Valid: text != ""},
		SizeEstimate:    messageSizeEstimate(m, text),
		HasAttachments:  len(m.Files) > 0,
		AttachmentCount: len(m.Files),
	}
	return msg, text
}

func messageSizeEstimate(m *Message, body string) int64 {
	size := int64(len(body))
	for _, file := range m.Files {
		if file.Size > 0 && file.Size <= math.MaxInt64-size {
			size += file.Size
		}
	}
	return size
}

// conversationType maps a Slack conversation to the msgvault conversation
// type: channels (public/private) → "channel", group DMs → "group_chat",
// DMs → "direct_chat".
func conversationType(c *Conversation) string {
	switch {
	case c.IsIM:
		return "direct_chat"
	case c.IsMpim:
		return "group_chat"
	default:
		return "channel"
	}
}

// conversationTitle renders a display title: "#name" for channels, the peer's
// name for DMs, the member-list name Slack assigns for group DMs.
func conversationTitle(c *Conversation, lookupName func(string) string) string {
	switch {
	case c.IsIM:
		if name := lookupName(c.User); name != "" {
			return name
		}
		return c.User
	case c.IsMpim:
		return c.Name
	default:
		return "#" + c.Name
	}
}
