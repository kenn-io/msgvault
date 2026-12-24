package beeper

import (
	"database/sql"
	"html"
	"math"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// messageType is the msgvault message_type for all Beeper-archived messages.
// The originating network (WhatsApp, Signal, …) is distinguished by the
// per-account source, not by message_type: Beeper's network set is open-ended,
// while message_type values live in fixed lists across the query layer.
const messageType = "beeper"

// htmlElementRe matches an opening or closing tag of an HTML element Beeper
// actually emits in message text. Matching a known element name (rather than
// any "<...>") keeps ordinary prose containing angle brackets — "a < b", "<3",
// "see <name> below" — from being mistaken for markup and mangled.
var htmlElementRe = regexp.MustCompile(`(?i)</?(a|b|i|u|s|p|br|em|strong|del|code|pre|span|div|img|ul|ol|li|h[1-6]|blockquote|font|table|tr|td|th|mx-reply)(\s[^<>]*)?/?>`)

// mxReplyFallbackRe removes Matrix's quoted reply fallback before generic HTML
// conversion. The block repeats the parent message for clients that do not
// understand reply relations; keeping it would index the parent as new text.
var mxReplyFallbackRe = regexp.MustCompile(`(?is)<mx-reply(?:\s[^<>]*)?>.*?</mx-reply\s*>`)

// htmlEntityRe matches the named and numeric entities that show up in
// otherwise tag-free text (e.g. "at 2:15&amp;k?"). A bare "&" is left alone,
// so plain messages like "Help & About" are never rewritten.
var htmlEntityRe = regexp.MustCompile(`&(amp|lt|gt|quot|apos|nbsp|#\d+|#x[0-9a-fA-F]+);`)

func previewLines(m *Message) []string {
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

// MessageHTML retains message links and escaped transcripts outside quoted replies.
func MessageHTML(m *Message) string {
	text := mxReplyFallbackRe.ReplaceAllString(m.Text, "")
	if !htmlElementRe.MatchString(text) {
		return ""
	}
	var body strings.Builder
	body.WriteString(text)
	for _, att := range m.Attachments {
		if transcript := sourceTranscript(&att); transcript != "" {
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
	s = mxReplyFallbackRe.ReplaceAllString(s, "")
	var text string
	switch {
	case htmlElementRe.MatchString(s):
		text = mime.HTMLBodyText(mime.PreserveTextLines(s))
	case htmlEntityRe.MatchString(s):
		text = html.UnescapeString(s)
	default:
		text = s
	}
	return textutil.SanitizeTerminalMultiline(text)
}

// typeImage is the Beeper message type for a photo — including the link
// previews that arrive typed as images rather than as the media they preview.
const typeImage = "IMAGE"

// placeholderBody synthesizes a searchable body line for messages that carry
// no text (media, stickers, locations).
func placeholderBody(m *Message) string {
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

func sourceTranscript(att *Attachment) string {
	if att == nil || att.Transcription == nil {
		return ""
	}
	return strings.TrimSpace(att.Transcription.Transcription)
}

// bodyText renders the plain-text body: the message text (or a placeholder
// for text-less media), plus any voice-note transcriptions so they are
// visible to FTS and embeddings.
func bodyText(m *Message) string {
	var parts []string
	if text := strings.TrimSpace(plainText(m.Text)); text != "" {
		parts = append(parts, text)
	} else if ph := placeholderBody(m); ph != "" {
		parts = append(parts, ph)
	}
	for _, att := range m.Attachments {
		if transcript := sourceTranscript(&att); transcript != "" {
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
func sharedLink(m *Message) string {
	if len(m.Attachments) == 0 {
		return ""
	}
	text := strings.TrimSpace(plainText(m.Text))
	if !urlOnlyRe.MatchString(text) {
		return ""
	}
	return text
}

// mapMessage converts a Beeper API Message into a store.Message plus the
// plain-text body. conversationID and sourceID are internal DB IDs. The
// message's own numeric id is the source_message_id (unique per installation;
// guarded by the SyncState anchor probe).
func mapMessage(m *Message, conversationID, sourceID int64) (store.Message, string) {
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
		Snippet:         sql.NullString{String: textutil.PrefixRunes(text, 100), Valid: text != ""},
		SizeEstimate:    messageSizeEstimate(m, text),
		HasAttachments:  len(m.Attachments) > 0,
		AttachmentCount: len(m.Attachments),
	}
	if m.IsSender {
		switch m.SendStatus.Status {
		case "SUCCESS":
			msg.IsSent = sql.NullBool{Bool: true, Valid: true}
		case "PENDING", "FAIL_RETRIABLE", "FAIL_PERMANENT":
			msg.IsSent = sql.NullBool{Valid: true}
		}
	}
	return msg, text
}

func messageSizeEstimate(m *Message, body string) int64 {
	size := int64(len(body))
	for i := range m.Attachments {
		n := int64(declaredSize(&m.Attachments[i]))
		if n > 0 && n <= math.MaxInt64-size {
			size += n
		}
	}
	return size
}

// chatTypeSingle is the Beeper chat type for direct messages (vs "group").
const chatTypeSingle = "single"

// conversationType maps Beeper's explicit room-like types to channels while
// retaining backward-compatible group handling for unknown non-single types.
func conversationType(chatType string) string {
	switch strings.ToLower(strings.TrimSpace(chatType)) {
	case chatTypeSingle:
		return "direct_chat"
	case "room", "space", "channel":
		return "channel"
	default:
		return "group_chat"
	}
}
