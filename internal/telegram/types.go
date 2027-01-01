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

type ExportReaction struct {
	Type       string                 `json:"type"`
	Emoji      string                 `json:"emoji"`
	DocumentID string                 `json:"document_id"`
	Count      int                    `json:"count"`
	Recent     []ExportReactionRecent `json:"recent"`
}

type ExportReactionRecent struct {
	From         string `json:"from"`
	FromID       string `json:"from_id"`
	Date         string `json:"date"`
	DateUnixtime string `json:"date_unixtime"`
}

type Message struct {
	ID                  int64            `json:"id"`
	Type                string           `json:"type"`
	Date                string           `json:"date"`
	DateUnixtime        string           `json:"date_unixtime"`
	Edited              string           `json:"edited"`
	EditedUnixtime      string           `json:"edited_unixtime"`
	ReplyTo             int64            `json:"reply_to_message_id"`
	ReplyToPeerID       string           `json:"reply_to_peer_id"`
	FromName            string           `json:"from"`
	FromID              string           `json:"from_id"`
	RawText             jsontext.Value   `json:"text"`
	RichMessage         jsontext.Value   `json:"rich_message,omitempty"`
	Poll                jsontext.Value   `json:"poll,omitempty"`
	LocationInformation jsontext.Value   `json:"location_information,omitempty"`
	ContactInformation  jsontext.Value   `json:"contact_information,omitempty"`
	TodoList            jsontext.Value   `json:"todo_list,omitempty"`
	InvoiceInformation  jsontext.Value   `json:"invoice_information,omitempty"`
	GiveawayInformation jsontext.Value   `json:"giveaway_information,omitempty"`
	GiveawayResults     jsontext.Value   `json:"giveaway_results,omitempty"`
	GameTitle           string           `json:"game_title,omitempty"`
	GameDescription     string           `json:"game_description,omitempty"`
	GameMessageID       int64            `json:"game_message_id,omitempty"`
	Reactions           []ExportReaction `json:"reactions,omitempty"`
	ForwardedFromID     string           `json:"forwarded_from_id"`
	ForwardedFrom       string           `json:"forwarded_from"`
	TextEntities        []textEntity     `json:"text_entities"`
	ContactVCard        string           `json:"contact_vcard"`
	Photo               string           `json:"photo"`
	File                string           `json:"file"`
	Thumbnail           string           `json:"thumbnail"`
	MediaType           string           `json:"media_type"`
	MimeType            string           `json:"mime_type"`
	FileName            string           `json:"file_name"`
	Text                string           `json:"-"`
	SentAt              time.Time        `json:"-"`
	Out                 bool             `json:"-"`
	PendingMedia        *PendingMedia    `json:"-"`
	RawPayload          []byte           `json:"-"`
	RawFormat           string           `json:"-"`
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

type priorMessageMeta struct {
	Date           string `json:"date"`
	DateUnixtime   string `json:"date_unixtime"`
	Edited         string `json:"edited"`
	EditedUnixtime string `json:"edited_unixtime"`
	Photo          string `json:"photo"`
	File           string `json:"file"`
	Thumbnail      string `json:"thumbnail"`
	ContactVCard   string `json:"contact_vcard"`
}

func (p priorMessageMeta) edited() bool {
	return p.Edited != "" || editTime(p.EditedUnixtime) > 0
}

func (p priorMessageMeta) effectiveEditTime() int64 {
	return resolveEditTime(p.Date, p.DateUnixtime, p.Edited, p.EditedUnixtime)
}

func (m *Message) effectiveEditTime() int64 {
	return resolveEditTime(m.Date, m.DateUnixtime, m.Edited, m.EditedUnixtime)
}

// resolveEditTime returns a comparable UTC Unix edit timestamp when available:
// explicit edited_unixtime first, otherwise local "edited" shifted by the
// message's own local "date" vs UTC "date_unixtime" offset.
func resolveEditTime(date, dateUnix, edited, editedUnix string) int64 {
	if unix := editTime(editedUnix); unix > 0 {
		return unix
	}
	if edited == "" || date == "" {
		return 0
	}
	sentUnix := editTime(dateUnix)
	if sentUnix <= 0 {
		return 0
	}
	localDate, err := time.ParseInLocation("2006-01-02T15:04:05", date, time.UTC)
	if err != nil {
		return 0
	}
	localEdited, err := time.ParseInLocation("2006-01-02T15:04:05", edited, time.UTC)
	if err != nil {
		return 0
	}
	offset := localDate.Sub(time.Unix(sentUnix, 0).UTC())
	if unix := localEdited.Add(-offset).Unix(); unix > 0 {
		return unix
	}
	return 0
}

func (p priorMessageMeta) slotPath(slot string) string {
	switch slot {
	case "photo":
		return p.Photo
	case "file":
		return p.File
	case "thumbnail":
		return p.Thumbnail
	case "contact_vcard":
		return p.ContactVCard
	default:
		return ""
	}
}

// olderThan reports whether m is strictly older than the archived raw JSON:
// an unedited message is older than an archived edit, and a smaller positive
// effective edit timestamp is older than a larger archived edit timestamp.
func (m *Message) olderThan(raw []byte) bool {
	if len(raw) == 0 || bytes.Equal(raw, m.RawPayload) {
		return false
	}
	var prior priorMessageMeta
	if err := json.Unmarshal(raw, &prior); err != nil {
		return false
	}
	if prior.edited() && !m.edited() {
		return true
	}
	incoming := m.effectiveEditTime()
	return incoming > 0 && prior.effectiveEditTime() > incoming
}

// newerThan reports whether m is strictly newer than the archived raw JSON.
func (m *Message) newerThan(raw []byte) bool {
	if len(raw) == 0 || bytes.Equal(raw, m.RawPayload) || !m.edited() {
		return false
	}
	var prior priorMessageMeta
	if err := json.Unmarshal(raw, &prior); err != nil {
		return false
	}
	if !prior.edited() {
		return true
	}
	incoming := m.effectiveEditTime()
	priorTime := prior.effectiveEditTime()
	return incoming > 0 && priorTime > 0 && incoming > priorTime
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
	hasValue := func(v jsontext.Value) bool { return v.Kind() != 0 && v.Kind() != 'n' }
	structured := hasValue(m.Poll) || hasValue(m.LocationInformation) || hasValue(m.ContactInformation) ||
		hasValue(m.TodoList) || hasValue(m.InvoiceInformation) ||
		hasValue(m.GiveawayInformation) || hasValue(m.GiveawayResults) || m.GameMessageID != 0
	return !structured || strings.TrimSpace(m.Text) != "" || m.Photo != "" || m.File != "" || m.Thumbnail != "" || m.ContactVCard != "" || m.PendingMedia != nil
}
