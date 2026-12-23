package teams

import (
	"database/sql"
	"encoding/json/v2"
	"html"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// htmlToText converts an HTML string to plain text by delegating to
// mime.StripHTML, which strips tags, decodes entities, and normalises
// whitespace. It is a thin wrapper so tests can target it directly.
func htmlToText(html string) string {
	return mime.StripHTML(html)
}

// recordingLine renders a call-recording pointer for inclusion in the message
// body/snippet/FTS so the URL is visible and searchable.
func recordingLine(name, url string) string {
	if name != "" {
		return "📹 recording: " + name + " " + url
	}
	return "📹 recording: " + url
}

const adaptiveCardContentType = "application/vnd.microsoft.card.adaptive"

// maxCardDepth bounds how deeply nested card containers are walked.
const maxCardDepth = 16

// cardElement is the subset of an Adaptive Card element needed to read its
// visible text: TextBlocks and the containers that hold them.
type cardElement struct {
	Type      string        `json:"type"`
	Text      string        `json:"text"`
	IsVisible *bool         `json:"isVisible"`
	Body      []cardElement `json:"body"`
	Items     []cardElement `json:"items"`
	Columns   []cardElement `json:"columns"`
}

const forwardedMessageContentType = "forwardedMessageReference"

func attachmentText(att Attachment) string {
	if (att.ContentType != adaptiveCardContentType && att.ContentType != forwardedMessageContentType) || len(att.Content) == 0 {
		return ""
	}
	payload := []byte(att.Content)
	if att.Content.Kind() == '"' {
		var s string
		if err := json.Unmarshal(att.Content, &s); err != nil {
			return ""
		}
		payload = []byte(s)
	}
	if att.ContentType == forwardedMessageContentType {
		var forward struct {
			OriginalMessageContent string `json:"originalMessageContent"`
		}
		if err := json.Unmarshal(payload, &forward); err != nil {
			return ""
		}
		if text := htmlToText(forward.OriginalMessageContent); text != "" {
			return msgsegment.ForwardedSeparator + "\n" + text
		}
		return msgsegment.ForwardedSeparator
	}
	var card cardElement
	if err := json.Unmarshal(payload, &card); err != nil {
		return ""
	}
	var lines []string
	var walk func(els []cardElement, depth int)
	walk = func(els []cardElement, depth int) {
		if depth > maxCardDepth {
			return
		}
		for _, el := range els {
			if el.IsVisible != nil && !*el.IsVisible {
				continue
			}
			if el.Type == "TextBlock" {
				if t := strings.TrimSpace(el.Text); t != "" {
					lines = append(lines, t)
				}
			}
			walk(el.Items, depth+1)
			walk(el.Columns, depth+1)
		}
	}
	walk(card.Body, 0)
	return strings.Join(lines, "\n")
}

// Keep authored cards above the separator even when a forward arrives first.
func attachmentLines(attachments []Attachment) []string {
	var cards, forwards []string
	for _, att := range attachments {
		line := attachmentText(att)
		if line == "" {
			continue
		}
		if att.ContentType == forwardedMessageContentType {
			forwards = append(forwards, line)
		} else {
			cards = append(cards, line)
		}
	}
	return append(cards, forwards...)
}

// bodyHTML returns the HTML body to store for gm. Card and forward text lives in
// attachments, not in the HTML, which holds only an <attachment> placeholder:
// when the HTML has no other content it is dropped so viewers show the text
// body, and otherwise the escaped attachment text is appended to it.
func bodyHTML(gm *ChatMessage) sql.NullString {
	if gm.Body.ContentType != "html" {
		return sql.NullString{}
	}
	content := gm.Body.Content
	lines := attachmentLines(gm.Attachments)
	if len(lines) == 0 {
		return sql.NullString{String: content, Valid: true}
	}
	if htmlToText(content) == "" && !strings.Contains(strings.ToLower(content), "<img") {
		return sql.NullString{}
	}
	var b strings.Builder
	b.WriteString(content)
	for _, t := range lines {
		b.WriteString("<p>")
		b.WriteString(strings.ReplaceAll(html.EscapeString(t), "\n", "<br>"))
		b.WriteString("</p>")
	}
	return sql.NullString{String: b.String(), Valid: true}
}

// mapMessage converts a Graph API ChatMessage into a store.Message and the
// plain-text body. conversationID and sourceID are the internal DB IDs.
func mapMessage(gm *ChatMessage, conversationID, sourceID int64, sourceMessageID string) (store.Message, string) {
	text := gm.Body.Content
	if strings.EqualFold(gm.Body.ContentType, "html") {
		text = htmlToText(gm.Body.Content)
	}
	attCount := 0
	for _, att := range gm.Attachments {
		if att.ContentURL != "" {
			attCount++
		}
	}
	for _, line := range attachmentLines(gm.Attachments) {
		if text != "" {
			text += "\n"
		}
		text += line
	}
	attCount += len(hostedRe.FindAllString(gm.Body.Content, -1))
	if url, name, ok := gm.callRecording(); ok {
		line := recordingLine(name, url)
		if text != "" {
			text += "\n" + line
		} else {
			text = line
		}
		attCount++
	}
	preview := msgsegment.WithoutForwardedSeparators(text)
	msg := store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		MessageType:     "teams",
		SentAt:          sql.NullTime{Time: gm.CreatedDateTime, Valid: !gm.CreatedDateTime.IsZero()},
		ReceivedAt:      sql.NullTime{Time: gm.CreatedDateTime, Valid: !gm.CreatedDateTime.IsZero()},
		Snippet:         sql.NullString{String: textutil.PrefixRunes(preview, 100), Valid: preview != ""},
		SizeEstimate:    int64(len(text)),
		HasAttachments:  attCount > 0,
		AttachmentCount: attCount,
	}
	if gm.Subject != "" {
		msg.Subject = sql.NullString{String: gm.Subject, Valid: true}
	}
	return msg, text
}

func chatSourceMessageID(chatID, messageID string) string {
	return "chat:" + escapeSourceIDPart(chatID) + ":" + escapeSourceIDPart(messageID)
}

func channelSourceMessageID(teamID, channelID, messageID string) string {
	return "channel:" + escapeSourceIDPart(teamID) + ":" + escapeSourceIDPart(channelID) + ":" + escapeSourceIDPart(messageID)
}

func escapeSourceIDPart(part string) string {
	return url.QueryEscape(part)
}

// conversationType maps a Graph API chatType string to the msgvault
// conversation type. "oneOnOne" becomes "direct_chat"; everything else
// (group, meeting, unknownFutureValue, …) becomes "group_chat".
func conversationType(chatType string) string {
	if chatType == "oneOnOne" {
		return "direct_chat"
	}
	return "group_chat"
}
