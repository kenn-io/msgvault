package beeper

import (
	"database/sql"
	"html"
	"math"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	xhtml "golang.org/x/net/html"
)

// messageType is the msgvault message_type for all Beeper-archived messages.
// The originating network (WhatsApp, Signal, …) is distinguished by the
// per-account source, not by message_type: Beeper's network set is open-ended,
// while message_type values live in fixed lists across the query layer.
const messageType = "beeper"

// mxReplyFallbackRe removes Matrix's quoted reply fallback before generic HTML
// conversion. The block repeats the parent message for clients that do not
// understand reply relations; keeping it would index the parent as new text.
var mxReplyFallbackRe = regexp.MustCompile(`(?is)<mx-reply(?:\s[^<>]*)?>.*?</mx-reply\s*>`)

func previewLines(m *wire.Message) []string {
	var lines []string
	for _, link := range m.Links {
		title := strings.Join(strings.Fields(textutil.SanitizeTerminalMultiline(link.Title)), " ")
		summary := strings.Join(strings.Fields(textutil.SanitizeTerminalMultiline(link.Summary)), " ")
		if title == "" {
			title, summary = summary, ""
		}
		if title != "" {
			lines = append(lines, "Link preview: "+title)
		}
		if summary != "" {
			lines = append(lines, summary)
		}
	}
	return lines
}

// optionalEndTags lists elements whose end tag HTML lets a writer leave out,
// each with the elements that can hold it. A paragraph can stand anywhere.
var optionalEndTags = map[string][]string{
	"p":  nil,
	"li": {"ul", "ol"}, "dt": {"dl"}, "dd": {"dl"},
	"caption": {"table"}, "thead": {"table"}, "tbody": {"table"}, "tfoot": {"table"},
	"tr": {"table"}, "td": {"table"}, "th": {"table"},
}

// isHTML reports whether text is HTML, as opposed to typed text that mentions
// tags. HTML escapes a typed "<", so a tag without its partner, such as the
// ones in "a <div> and a <span>" or "a <b and c> d", was typed by a person.
// The exceptions are end tags that HTML makes optional, as in "<p>one<p>two".
func isHTML(text string) bool {
	if !mime.HasHTMLTag(text) {
		return false
	}
	// open records, for each open tag, whether it needs an end tag.
	open, unclosed := map[string][]bool{}, 0
	// structured is set by markup that a lone "<p>" does not have: a closed
	// element, an attribute value, or a second paragraph.
	structured := false
	// inParagraph is set while the text is in a paragraph whose "<p>" cannot be
	// a word in a sentence.
	inParagraph := false
	// lastTag is the tag that the current text follows.
	lastTag, textFollows := "", false
	z := xhtml.NewTokenizer(strings.NewReader(text))
	for end := 0; ; {
		kind := z.Next()
		start := end
		end += len(z.Raw())
		if kind == xhtml.ErrorToken {
			// A tag that never reaches its ">" is left over at the end.
			return unclosed == 0 && start == end && (len(open["p"]) == 0 || structured)
		}
		if kind == xhtml.TextToken {
			textFollows = strings.TrimSpace(text[start:end]) != ""
			continue
		}
		tag, hasAttr := z.TagName()
		name := string(tag)
		hasValue := false
		for more := hasAttr; more; {
			var value []byte
			_, value, more = z.TagAttr()
			hasValue = hasValue || len(value) > 0
		}
		structured = structured || hasValue
		switch {
		case name == "" || name == "br" || name == "wbr" || name == "hr":
		case name == "img":
			// An image without a source shows nothing, so only prose has one.
			if !hasAttr {
				return false
			}
		case kind == xhtml.EndTagToken:
			last := len(open[name]) - 1
			if last < 0 {
				return false
			}
			if open[name][last] {
				unclosed--
			}
			open[name] = open[name][:last]
			structured = true
			inParagraph = inParagraph && name != "p"
		default:
			// This includes "<div/>": HTML ignores the slash.
			parents, optional := optionalEndTags[name]
			if name == "p" {
				structured = structured || len(open["p"]) > 0
				optional = hasAttr == hasValue && !usedAsWord(text[:start], text[end:], inParagraph)
				// "<p>one" starts a paragraph, but "<p> one" can be about the tag.
				inParagraph = optional && (inParagraph || hasValue || !endsWord(text[end:]))
			} else if optional {
				// Lists and tables hold only items, so text right after
				// "<ul>" means that a person is writing about the tag.
				optional = slices.ContainsFunc(parents, func(parent string) bool { return len(open[parent]) > 0 }) &&
					(!textFollows || !slices.Contains(parents, lastTag))
			}
			open[name] = append(open[name], !optional)
			if !optional {
				unclosed++
			}
		}
		lastTag, textFollows = name, false
	}
}

// usedAsWord reports whether a tag between before and after stands in a
// sentence, as in "not a <p> tag", instead of starting the text that follows.
// Inside a paragraph, spaces around the tag do not count: "<p>one <p> two".
func usedAsWord(before, after string, inParagraph bool) bool {
	word := strings.TrimRight(before, " \t")
	if word == "" || strings.HasSuffix(word, "\n") || strings.HasSuffix(word, ">") {
		return false
	}
	spaced := len(word) < len(before)
	if inParagraph && spaced && after != "" && strings.ContainsAny(after[:1], " \t\r\n") {
		return false
	}
	return (spaced || strings.ContainsAny(word[len(word)-1:], "(\"'`")) && endsWord(after)
}

// endsWord reports whether a word can end where after begins.
func endsWord(after string) bool {
	return after == "" || strings.ContainsAny(after[:1], " \t\r\n.,;:!?)\"'`")
}

// MessageHTML retains message links and escaped transcripts outside quoted replies.
func MessageHTML(m *wire.Message) string {
	text := mxReplyFallbackRe.ReplaceAllString(m.Text, "")
	if !isHTML(text) {
		return ""
	}
	var body strings.Builder
	body.WriteString(text)
	for _, att := range m.Attachments {
		if transcript := wire.SourceTranscript(&att); transcript != "" {
			body.WriteString("<br>🎤 transcript: ")
			body.WriteString(strings.ReplaceAll(html.EscapeString(transcript), "\n", "<br>"))
		}
	}
	if lines := previewLines(m); len(lines) > 0 {
		body.WriteString("<blockquote>" + strings.ReplaceAll(html.EscapeString(strings.Join(lines, "\n")), "\n", "<br>") + "</blockquote>")
	}
	return body.String()
}

// plainText renders a Beeper message's text as plain text.
//
// The API's `text` field is HTML for a large minority of messages (formatted
// Matrix messages, Telegram custom emoji, link previews) and genuinely plain
// for the rest, with no field distinguishing the two — so the shape of the
// value has to be detected before converting. Storing it verbatim puts markup
// into message bodies, snippets and the FTS index, where `target="_blank"`
// swamps searches for the ordinary word "target".
//
// The archived raw JSON (raw_format = beeper_json) keeps the original HTML, so
// this conversion is never lossy for the archive itself.
func plainText(s string) string {
	if text := mxReplyFallbackRe.ReplaceAllString(s, ""); mime.HasHTMLTag(text) && !isHTML(text) {
		// The text was not escaped, so its entities were typed as well.
		return textutil.StripImportControls(text)
	}
	return textWithoutTags(s)
}

// textWithoutTags renders a message's text without any HTML tag, even one that
// isHTML takes for typed text. Use it to look for a link in a message: isHTML
// can only guess, and a wrong guess must not hide the link.
func textWithoutTags(s string) string {
	s = mxReplyFallbackRe.ReplaceAllString(s, "")
	if mime.HasHTMLTag(s) {
		s = mime.HTMLBodyText(mime.PreserveTextLines(s))
	} else {
		s = mime.DecodeEntities(s)
	}
	return textutil.StripImportControls(s)
}

// typeImage is the Beeper message type for a photo — including the link
// previews that arrive typed as images rather than as the media they preview.
const typeImage = "IMAGE"

// placeholderBody synthesizes a searchable body line for messages that carry
// no text (media, stickers, locations).
func placeholderBody(m *wire.Message) string {
	switch m.Type {
	case typeImage:
		return "[image]"
	case "VIDEO":
		return "[video]"
	case "VOICE":
		return "[voice message]"
	case "AUDIO":
		return "[audio]"
	case "STICKER":
		return "[sticker]"
	case "LOCATION":
		return "[location]"
	case "FILE":
		for _, att := range m.Attachments {
			if att.FileName != "" {
				return "[file: " + att.FileName + "]"
			}
		}
		return "[file]"
	default:
		return ""
	}
}

// bodyText renders the plain-text body: the message text (or a placeholder
// for text-less media), plus any voice-note transcriptions so they are
// visible to FTS and embeddings.
func bodyText(m *wire.Message) string {
	var parts []string
	if text := strings.TrimSpace(plainText(m.Text)); text != "" {
		parts = append(parts, text)
	} else if ph := placeholderBody(m); ph != "" {
		parts = append(parts, ph)
	}
	for _, att := range m.Attachments {
		if transcript := wire.SourceTranscript(&att); transcript != "" {
			parts = append(parts, "🎤 transcript: "+transcript)
		}
	}
	return strings.Join(parts, "\n")
}

// urlOnlyRe matches a body consisting of exactly one URL and nothing else.
var urlOnlyRe = regexp.MustCompile(`^https?://\S+$`)

// sharedLink reports the URL a message is forwarding, when the message is a
// link share rather than something the sender composed: its whole body is a
// single URL and it carries an attachment, which is the shape every network
// uses for a link preview (an Instagram reel, an x.com post, a GitHub link).
//
// The distinction matters for storage accounting. A forwarded reel and a photo
// a friend took are both media rows, but the reel's bytes are a preview of
// somebody else's public post — recoverable from the URL — while the photo is
// not. Recording the share URL lets those be told apart after the fact without
// re-reading every archived blob.
func sharedLink(m *wire.Message) string {
	if len(m.Attachments) == 0 {
		return ""
	}
	text := strings.TrimSpace(textWithoutTags(m.Text))
	if !urlOnlyRe.MatchString(text) {
		return ""
	}
	return text
}

// mapMessage converts a Beeper API Message into a store.Message plus the
// plain-text body. conversationID and sourceID are internal DB IDs. The
// message's own numeric id is the source_message_id (unique per installation;
// guarded by the SyncState anchor probe).
func mapMessage(m *wire.Message, conversationID, sourceID int64) (store.Message, string) {
	text := bodyText(m)
	if lines := previewLines(m); len(lines) > 0 {
		text += "\n> " + strings.Join(lines, "\n> ")
	}
	msg := store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: m.ID,
		MessageType:     messageType,
		SentAt:          sql.NullTime{Time: m.Timestamp, Valid: !m.Timestamp.IsZero()},
		ReceivedAt:      sql.NullTime{Time: m.Timestamp, Valid: !m.Timestamp.IsZero()},
		IsFromMe:        m.IsSender,
		Snippet:         sql.NullString{String: textcut.PrefixRunes(text, 100), Valid: text != ""},
		SizeEstimate:    messageSizeEstimate(m, text),
		// Attachment replacement counts the rows that survive the import.
		PreserveAttachmentStats: true,
	}
	if m.IsSender {
		switch m.SendStatus.Status {
		case "SUCCESS":
			msg.IsSent = sql.NullBool{Bool: true, Valid: true}
		case "FAIL_RETRIABLE", "FAIL_PERMANENT":
			msg.IsSent = sql.NullBool{Valid: true}
		}
	}
	return msg, text
}

func messageSizeEstimate(m *wire.Message, body string) int64 {
	size := int64(len(body))
	for i := range m.Attachments {
		n := int64(declaredSize(&m.Attachments[i]))
		if n > 0 && n <= math.MaxInt64-size {
			size += n
		}
	}
	return size
}

// conversationType maps Beeper's explicit room-like types to channels while
// retaining backward-compatible group handling for unknown non-single types.
func conversationType(chatType string) string {
	switch strings.ToLower(strings.TrimSpace(chatType)) {
	case wire.ChatTypeSingle:
		return "direct_chat"
	case "room", "space", "channel":
		return "channel"
	default:
		return "group_chat"
	}
}
