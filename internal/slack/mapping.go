package slack

import (
	"database/sql"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/store"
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
// first-appearance order), excluding forwards under user comments.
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
// entities unescaped. lookupName returns a user or channel name, or "" if unknown.
func renderText(raw string, lookupName func(mention string) string) string {
	text := tokenRe.ReplaceAllStringFunc(raw, func(tok string) string {
		inner := tok[1 : len(tok)-1]
		body, label, hasLabel := strings.Cut(inner, "|")
		switch {
		case strings.HasPrefix(body, "@"), strings.HasPrefix(body, "#"):
			if label != "" {
				return body[:1] + label
			}
			if name := lookupName(body); name != "" {
				return body[:1] + name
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
// while the message text stays empty. Skip details already in the summary.
func payloadText(m *Message, lookupName func(string) string) string {
	var parts []string
	for _, src := range payloadSources(m) {
		var s string
		if src.Type == "plain_text" {
			s = unescapeEntities(src.Text) // <…> is literal here, not a token
		} else {
			s = renderText(src.Text, lookupName)
		}
		if src.label != "" {
			s = unescapeEntities(src.label) + ": " + s
		}
		s = strings.TrimSpace(s)
		if s == "" || containsWords(unescapeEntities(src.fallback), s) {
			continue
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n")
}

// payloadSource is one raw text of a message's payload with its Slack text
// type. Attachment details carry the fallback summary that may already
// state them, and fields carry their title as a literal label.
type payloadSource struct {
	BlockText

	label    string
	fallback string
}

// richTextLines converts rich text to mrkdwn, keeping sections and list items
// on separate lines.
func richTextLines(elements []BlockElement) string {
	var lines []string
	var line strings.Builder
	flush := func() {
		if line.Len() > 0 {
			lines = append(lines, line.String())
			line.Reset()
		}
	}
	for _, e := range elements {
		if len(e.Elements) > 0 {
			flush()
			lines = append(lines, richTextLines(e.Elements))
			continue
		}
		line.WriteString(richTextInline(&e))
	}
	flush()
	return strings.Join(lines, "\n")
}

// mrkdwnEscaper keeps literal text from being read as Slack tokens.
var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// richTextInline converts one inline rich text element to mrkdwn.
func richTextInline(e *BlockElement) string {
	switch e.Type {
	case "text":
		return mrkdwnEscaper.Replace(e.Text)
	case "link":
		url := mrkdwnEscaper.Replace(e.URL)
		if e.Text == "" {
			return url
		}
		// A bare "|" would end the URL part of the token.
		return "<" + strings.ReplaceAll(url, "|", "%7C") + "|" + mrkdwnEscaper.Replace(e.Text) + ">"
	case "user":
		return "<@" + e.UserID + ">"
	case "channel":
		return "<#" + e.ChannelID + ">"
	case "broadcast":
		return "<!" + e.Range + ">"
	case "usergroup":
		return "<!subteam^" + e.UsergroupID + ">"
	case "emoji":
		return ":" + e.Name + ":"
	case "date":
		return mrkdwnEscaper.Replace(dateText(e))
	default:
		return ""
	}
}

// dateText is a date element's fallback, or its timestamp in UTC without one.
func dateText(e *BlockElement) string {
	if e.Fallback != "" || e.Timestamp == 0 {
		return e.Fallback
	}
	return time.Unix(e.Timestamp, 0).UTC().Format("2006-01-02 15:04 UTC")
}

// payloadSources includes the full payload for bots and messages without
// rendered text. With a user comment, keep only forwards so link previews
// and top-level blocks stay out of the body and mention list.
// A plain-text separator starts each nonempty forward under a user's comment.
func payloadSources(m *Message) []payloadSource {
	noName := func(string) string { return "" }
	full := m.rendersPayload(strings.TrimSpace(renderText(m.Text, noName)))
	var src []payloadSource
	for i := range m.Attachments {
		a := &m.Attachments[i]
		if full || a.IsShare {
			parts := attachmentSources(a)
			if !full && len(parts) > 0 {
				src = appendSource(src, "plain_text", msgsegment.ForwardedSeparator)
			}
			src = append(src, parts...)
		}
	}
	if full {
		src = append(src, blockSources(m.Blocks, false)...)
	}
	return src
}

// attachmentSources returns one attachment's text in display order.
func attachmentSources(a *LegacyAttachment) []payloadSource {
	src := blockSources(a.Blocks, true)
	add := func(textType, text string) {
		src = appendSource(src, textType, text)
	}
	fallback := a.Fallback
	placeholder := fallback == "[no preview available]"
	if placeholder {
		fallback = ""
	}
	for i := range src {
		src[i].fallback = fallback
	}
	if fallback == "" {
		add("mrkdwn", a.Pretext)
		add("mrkdwn", a.Title)
		add("mrkdwn", a.Text)
	} else {
		add("plain_text", fallback)
		start := len(src)
		add("plain_text", a.Title)
		if slices.Contains(a.MrkdwnIn, "text") {
			add("mrkdwn", a.Text)
		} else {
			add("plain_text", a.Text)
		}
		for i := start; i < len(src); i++ {
			src[i].fallback = fallback
		}
	}
	valueType := "plain_text"
	if slices.Contains(a.MrkdwnIn, "fields") {
		valueType = "mrkdwn"
	}
	for _, f := range a.Fields {
		if strings.TrimSpace(f.Title) == "" && strings.TrimSpace(f.Value) == "" {
			continue
		}
		src = append(src, payloadSource{
			Type:     valueType,
			Text:     f.Value,
			label:    f.Title,
			fallback: fallback,
		})
	}
	if fallback == "" {
		add("mrkdwn", a.Footer)
	}
	if placeholder && len(src) == 0 {
		add("plain_text", a.Fallback)
	}
	return src
}

// blockSources returns the texts of Block Kit blocks. Rich text, markdown,
// image, and table blocks are read only inside attachments.
func blockSources(blocks []Block, attachment bool) []payloadSource {
	var src []payloadSource
	add := func(textType, text string) {
		src = appendSource(src, textType, text)
	}
	for i := range blocks {
		b := &blocks[i]
		switch b.Type {
		case "rich_text", "markdown", "image", "table":
			if attachment {
				src = appendCardSource(src, b)
			}
		case "section", "header":
			if b.Text != nil {
				add(b.Text.Type, b.Text.Text)
			}
			for _, f := range b.Fields {
				add(f.Type, f.Text)
			}
		case "context":
			for _, e := range b.Elements {
				add(e.Type, e.Text)
			}
		}
	}
	return src
}

// appendCardSource adds the text of a block read only inside attachments.
func appendCardSource(src []payloadSource, b *Block) []payloadSource {
	switch {
	case b.Type == "rich_text":
		return appendSource(src, "mrkdwn", richTextLines(b.Elements))
	case b.Type == "markdown" && b.Text != nil:
		return appendSource(src, "plain_text", b.Text.Text)
	case b.Type == "image" && b.Title != nil:
		return appendSource(src, b.Title.Type, b.Title.Text)
	case b.Type == "table":
		for _, row := range b.Rows {
			src = appendSource(src, "mrkdwn", tableRowText(row))
		}
	}
	return src
}

// tableRowText joins a table row's cells, which are raw or rich text. Blank
// cells keep their place unless the whole row is blank.
func tableRowText(row []BlockElement) string {
	cells := make([]string, len(row))
	for i := range row {
		cells[i] = mrkdwnEscaper.Replace(row[i].Text)
		if row[i].Type == "rich_text" {
			cells[i] = richTextLines(row[i].Elements)
		}
	}
	if strings.TrimSpace(strings.Join(cells, "")) == "" {
		return ""
	}
	return strings.Join(cells, " | ")
}

// appendSource adds a text to src unless it is blank.
func appendSource(src []payloadSource, textType, text string) []payloadSource {
	if strings.TrimSpace(text) == "" {
		return src
	}
	return append(src, payloadSource{Type: textType, Text: text})
}

// containsWords reports whether text contains the non-blank phrase as a run of
// whole words, ignoring spacing. The phrase must match exactly, so "[1, 5]" is
// not found in "[1, 5)", but text may put brackets or sentence punctuation
// around it, so "Severity: 1" is found in "Outage (Severity: 1).".
func containsWords(text, phrase string) bool {
	text = " " + strings.Join(strings.Fields(text), " ") + " "
	phrase = strings.Join(strings.Fields(phrase), " ")
	// wordStart reports whether only opening brackets separate text[scanned]
	// from the space before it. It moves forward with start, so a long run of
	// brackets is read once.
	wordStart, scanned := false, 0
	for start := 0; ; start++ {
		i := strings.Index(text[start:], phrase)
		if i < 0 {
			return false
		}
		start += i
		for ; scanned < start; scanned++ {
			switch text[scanned] {
			case ' ':
				wordStart = true
			case '(', '[':
			default:
				wordStart = false
			}
		}
		if wordStart && strings.HasPrefix(strings.TrimLeft(text[start+len(phrase):], ".,;)]"), " ") {
			return true
		}
	}
}

// mapMessage converts a Slack Message into a store.Message plus its rendered
// plain-text body. isFromMe is decided by the caller (archiving user's ID).
//
// A user comment always comes first. Bot text already present as whole lines
// in the payload is not repeated.
func mapMessage(m *Message, channelID string, conversationID, storeSourceID int64, isFromMe bool, lookupName func(string) string) (store.Message, string) {
	text := strings.TrimSpace(renderText(m.Text, lookupName))
	if extra := payloadText(m, lookupName); extra != "" {
		if text == "" || m.BotID != "" && strings.Contains("\n"+extra+"\n", "\n"+text+"\n") {
			text = extra
		} else {
			text += "\n" + extra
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
		Snippet:         sql.NullString{String: textcut.PrefixRunes(text, 100), Valid: text != ""},
		SizeEstimate:    messageSizeEstimate(m, text),
		// Attachment replacement counts the rows that survive the import.
		PreserveAttachmentStats: true,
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
