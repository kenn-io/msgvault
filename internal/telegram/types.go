// Package telegram imports Telegram Desktop JSON exports.
package telegram

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
)

const SourceType = "telegram"
const MessageType = "telegram"
const exportRawFormat = "telegram_export_json"

type Chat struct {
	ID       int64     `json:"id"`
	Type     string    `json:"type"`
	Name     string    `json:"name"`
	Messages []Message `json:"messages"`
}

var chatTypes = map[string]struct{ prefix, conversation string }{
	"personal_chat":      {"user", "direct_chat"},
	"bot_chat":           {"user", "direct_chat"},
	"saved_messages":     {"user", "direct_chat"},
	"replies":            {"user", "group_chat"},
	"verification_codes": {"user", "direct_chat"},
	"private_group":      {"chat", "group_chat"},
	"private_supergroup": {"channel", "group_chat"},
	"public_supergroup":  {"channel", "group_chat"},
	"private_channel":    {"channel", "channel"},
	"public_channel":     {"channel", "channel"},
}

func (c *Chat) PeerKey() string {
	kind, ok := chatTypes[c.Type]
	if !ok {
		return ""
	}
	return kind.prefix + strconv.FormatInt(c.ID, 10)
}

func (c *Chat) ConvType() string { return chatTypes[c.Type].conversation }

type PendingMedia struct {
	Slot       string
	MediaType  string
	Filename   string
	MIMEType   string
	State      attachmentpolicy.DownloadState
	SkipReason attachmentpolicy.SkipReason
}

type Message struct {
	ID                  int64          `json:"id"`
	Type                string         `json:"type"`
	DateUnixtime        string         `json:"date_unixtime"`
	Edited              string         `json:"edited"`
	EditedUnixtime      string         `json:"edited_unixtime"`
	ReplyTo             int64          `json:"reply_to_message_id"`
	ReplyToPeerID       string         `json:"reply_to_peer_id"`
	FromName            string         `json:"from"`
	FromID              string         `json:"from_id"`
	RawText             jsontext.Value `json:"text"`
	RichMessage         jsontext.Value `json:"rich_message,omitempty"`
	Poll                jsontext.Value `json:"poll,omitempty"`
	LocationInformation jsontext.Value `json:"location_information,omitempty"`
	ContactInformation  jsontext.Value `json:"contact_information,omitempty"`
	ForwardedFromID     string         `json:"forwarded_from_id"`
	ForwardedFrom       string         `json:"forwarded_from"`
	TextEntities        []textEntity   `json:"text_entities"`
	ContactVCard        string         `json:"contact_vcard"`
	Photo               string         `json:"photo"`
	File                string         `json:"file"`
	Thumbnail           string         `json:"thumbnail"`
	MediaType           string         `json:"media_type"`
	MimeType            string         `json:"mime_type"`
	FileName            string         `json:"file_name"`
	Text                string         `json:"-"`
	SentAt              time.Time      `json:"-"`
	PendingMedia        *PendingMedia  `json:"-"`
	RawPayload          []byte         `json:"-"`
	RawFormat           string         `json:"-"`
}

func (m *Message) UnmarshalJSON(data []byte) error {
	type exportMessage Message
	var decoded exportMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*m = Message(decoded)
	if m.ForwardedFrom == "" {
		m.ForwardedFrom = m.ForwardedFromID
	}
	m.RawPayload = bytes.Clone(data)
	m.RawFormat = exportRawFormat
	return nil
}

func (m *Message) edited() bool { return m.Edited != "" || m.EditedUnixtime != "" }

// Pick one Desktop edit per ID before deciding whether to insert or update.
// The first marked occurrence wins ties and edits without a usable Unix time.
func (c *Chat) exportEdits() map[int64]*Message {
	edits := make(map[int64]*Message)
	for i := range c.Messages {
		m := &c.Messages[i]
		if m.RawFormat != exportRawFormat || !m.edited() || !m.supported() {
			continue
		}
		if best := edits[m.ID]; best == nil || editTime(m.EditedUnixtime) > editTime(best.EditedUnixtime) {
			edits[m.ID] = m
		}
	}
	return edits
}

func editTime(value string) int64 {
	unix, err := strconv.ParseInt(value, 10, 64)
	if err != nil || unix <= 0 {
		return 0
	}
	return unix
}

// Only comparable Unix times prove an edit is older. Legacy rows lack raw JSON.
func (m *Message) olderThan(raw []byte) bool {
	if len(raw) == 0 || bytes.Equal(raw, m.RawPayload) {
		return false
	}
	var prior struct {
		EditedUnixtime string `json:"edited_unixtime"`
	}
	incoming := editTime(m.EditedUnixtime)
	return incoming > 0 && json.Unmarshal(raw, &prior) == nil && editTime(prior.EditedUnixtime) > incoming
}

type textEntity struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Href string `json:"href"`
}

// String keeps a text_link's target next to its label so the URL stays searchable.
func (e textEntity) String() string {
	if e.Type == "text_link" && e.Href != "" && e.Href != e.Text {
		return e.Text + " (" + e.Href + ")"
	}
	return e.Text
}

// isMessage reports an ordinary message; a JSON null rich_message counts as absent.
func (m *Message) isMessage() bool {
	return m.Type == "message" && (m.RichMessage.Kind() == 0 || m.RichMessage.Kind() == 'n')
}

func (m *Message) supported() bool {
	if !m.isMessage() {
		return false
	}
	structured := len(m.Poll) != 0 || len(m.LocationInformation) != 0 || len(m.ContactInformation) != 0
	return !structured || strings.TrimSpace(m.Text) != "" || m.Photo != "" || m.File != "" || m.Thumbnail != "" || m.ContactVCard != "" || m.PendingMedia != nil
}
