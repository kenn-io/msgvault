package teams

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"html"
	"net/url"
	"regexp"
	"strings"

	xhtml "golang.org/x/net/html"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// Teams stores the displayed character in the emoji tag's alt attribute.
// Preserve the rest of the markup, including hosted image references.
func expandEmoji(content string) string {
	if !strings.Contains(strings.ToLower(content), "<emoji") {
		return content
	}
	z := xhtml.NewTokenizer(strings.NewReader(content))
	var b strings.Builder
	start, end := 0, 0
	for {
		kind := z.Next()
		if kind == xhtml.ErrorToken {
			b.WriteString(content[start:])
			return b.String()
		}
		pos := end
		end += len(z.Raw())
		if kind != xhtml.StartTagToken && kind != xhtml.SelfClosingTagToken && kind != xhtml.EndTagToken {
			continue
		}
		name, more := z.TagName()
		if string(name) != "emoji" {
			continue
		}
		b.WriteString(content[start:pos])
		start = end
		for more {
			key, value, next := z.TagAttr()
			if string(key) == "alt" {
				b.WriteString(html.EscapeString(string(value)))
				break
			}
			more = next
		}
	}
}

func htmlToText(html string) string {
	return mime.HTMLBodyText(html)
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

type cardFact struct {
	Title string `json:"title"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

type cardElement struct {
	Title            string           `json:"title"`
	Subtitle         string           `json:"subtitle"`
	ActivityTitle    string           `json:"activityTitle"`
	ActivitySubtitle string           `json:"activitySubtitle"`
	ActivityText     string           `json:"activityText"`
	Sections         []cardElement    `json:"sections"`
	Facts            []cardFact       `json:"facts"`
	Inlines          []jsontext.Value `json:"inlines"`
	Rows             []cardElement    `json:"rows"`
	Cells            []cardElement    `json:"cells"`
	Type             string           `json:"type"`
	Text             string           `json:"text"`
	IsVisible        *bool            `json:"isVisible"`
	Body             []cardElement    `json:"body"`
	Items            []cardElement    `json:"items"`
	Columns          []cardElement    `json:"columns"`
}

// Markdown writes a bare link as <https://...> or <name@host>.
var autolinkRe = regexp.MustCompile(`(?i)<((?:https?://|mailto:|tel:)[^\s<>]+|[^\s<>@"'=/]+@[^\s<>"'=/]+)>`)

// connectorText converts a connector card's mixed Markdown and HTML to text,
// keeping links that would otherwise be stripped as tags.
func connectorText(content string) string {
	return htmlToText(autolinkRe.ReplaceAllStringFunc(content, func(link string) string {
		return html.EscapeString(link[1 : len(link)-1])
	}))
}

// unmarshalCard skips mistyped fields so the rest of the card stays readable.
func unmarshalCard(data []byte, card *cardElement) error {
	skipMistyped := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, field any) error {
		var want string
		switch field.(type) {
		case *string:
			want = `"`
		case **bool:
			want = "tf"
		case *cardElement, *cardFact:
			want = "{"
		case *[]cardElement, *[]cardFact, *[]jsontext.Value:
			want = "["
		default:
			return errors.ErrUnsupported
		}
		if strings.ContainsRune(want, rune(dec.PeekKind())) {
			return errors.ErrUnsupported
		}
		return dec.SkipValue()
	})
	return json.Unmarshal(data, card, json.WithUnmarshalers(skipMistyped), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
}

const forwardedMessageContentType = "forwardedMessageReference"

func attachmentText(att Attachment) string {
	const connector = "application/vnd.microsoft.teams.card.o365connector"
	switch att.ContentType {
	case forwardedMessageContentType, adaptiveCardContentType, "application/vnd.microsoft.card.hero", "application/vnd.microsoft.card.thumbnail", connector:
	default:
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
		if text := htmlToText(expandEmoji(forward.OriginalMessageContent)); text != "" {
			return msgsegment.ForwardedSeparator + "\n" + text
		}
		return msgsegment.ForwardedSeparator
	}
	var card cardElement
	if err := unmarshalCard(payload, &card); err != nil {
		return ""
	}
	var lines []string
	add := func(values ...string) {
		for _, value := range values {
			if t := strings.TrimSpace(value); t != "" {
				lines = append(lines, t)
			}
		}
	}
	addFacts := func(facts []cardFact) {
		for _, fact := range facts {
			label := fact.Title
			if label == "" {
				label = fact.Name
			}
			if label != "" && fact.Value != "" {
				add(strings.TrimSuffix(label, ":") + ": " + fact.Value)
			} else {
				add(label, fact.Value)
			}
		}
	}
	if att.ContentType != adaptiveCardContentType {
		convert := htmlToText
		if att.ContentType == connector {
			convert = connectorText
		}
		toText := func(s string) string { return convert(mime.PreserveTextLines(s)) }
		add(card.Title, card.Subtitle, toText(card.Text))
		if att.ContentType == connector {
			for _, section := range card.Sections {
				add(section.Title, section.ActivityTitle, section.ActivitySubtitle, toText(section.ActivityText), toText(section.Text))
				addFacts(section.Facts)
			}
		}
		return strings.Join(lines, "\n")
	}
	var walk func(els []cardElement, depth int)
	walk = func(els []cardElement, depth int) {
		if depth > maxCardDepth {
			return
		}
		for _, el := range els {
			if el.IsVisible != nil && !*el.IsVisible {
				continue
			}
			switch el.Type {
			case "TextBlock":
				add(el.Text)
			case "FactSet":
				addFacts(el.Facts)
			case "RichTextBlock":
				var line strings.Builder
				for _, inline := range el.Inlines {
					if inline.Kind() == '"' {
						var text string
						if json.Unmarshal(inline, &text) == nil {
							line.WriteString(text)
						}
					} else {
						var run cardElement
						if unmarshalCard(inline, &run) == nil && run.Type == "TextRun" && (run.IsVisible == nil || *run.IsVisible) {
							line.WriteString(run.Text)
						}
					}
				}
				add(line.String())
			}
			walk(el.Rows, depth+1)
			walk(el.Cells, depth+1)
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

// mapMessage converts a Graph API ChatMessage into a store.Message and the
// plain-text and HTML bodies. conversationID and sourceID are the internal DB IDs.
func mapMessage(gm *ChatMessage, conversationID, sourceID int64, sourceMessageID string) (store.Message, string, sql.NullString) {
	var markup sql.NullString
	text := gm.Body.Content

	if strings.EqualFold(gm.Body.ContentType, "html") {
		markup = sql.NullString{String: expandEmoji(text), Valid: true}
		text = htmlToText(markup.String)
	}
	lines := attachmentLines(gm.Attachments)
	attCount := 0
	for _, att := range gm.Attachments {
		if att.ContentURL != "" {
			attCount++
		}
	}
	// Drop attachment-only HTML so viewers fall back to the plain text.
	if len(lines) > 0 && text == "" && !strings.Contains(strings.ToLower(markup.String), "<img") {
		markup = sql.NullString{}
	}
	for _, line := range lines {
		if text != "" {
			text += "\n"
		}
		text += line
		if markup.Valid {
			markup.String += "<p>" + strings.ReplaceAll(html.EscapeString(line), "\n", "<br>") + "</p>"
		}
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
	msg := store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		MessageType:     "teams",
		SentAt:          sql.NullTime{Time: gm.CreatedDateTime, Valid: !gm.CreatedDateTime.IsZero()},
		ReceivedAt:      sql.NullTime{Time: gm.CreatedDateTime, Valid: !gm.CreatedDateTime.IsZero()},
		Snippet:         sql.NullString{String: textutil.PrefixRunes(text, 100), Valid: text != ""},
		SizeEstimate:    int64(len(text)),
		HasAttachments:  attCount > 0,
		AttachmentCount: attCount,
	}
	if gm.Subject != "" {
		msg.Subject = sql.NullString{String: gm.Subject, Valid: true}
	}
	return msg, text, markup
}

func chatReplyToID(msg *ChatMessage) string {
	if msg.ReplyToID != "" {
		return msg.ReplyToID
	}
	for _, att := range msg.Attachments {
		if att.ContentType == "messageReference" && att.ID != "" {
			return att.ID
		}
	}
	return ""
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
