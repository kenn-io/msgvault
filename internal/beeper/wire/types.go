// Package wire defines Beeper Desktop API messages and their attachment metadata.
package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"
)

// ChatTypeSingle is the Beeper chat type for direct messages (vs "group").
const ChatTypeSingle = "single"

// AccountBridge carries the provider's authoritative service identity.
type AccountBridge struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Type     string `json:"type"`
}

// Account is a chat account connected to Beeper Desktop (one per network login).
type Account struct {
	Bridge    *AccountBridge `json:"bridge"`
	Status    string         `json:"status"`
	AccountID string         `json:"accountID"`
	Network   string         `json:"network"` // human-friendly name; may be empty
	User      User           `json:"user"`
	// Discovered marks an account assembled from chat data because the
	// accounts endpoint did not report it (see DiscoverAccounts). It is never
	// decoded from the API.
	Discovered bool `json:"-"`
}

// User identifies a person on a network. Only fields the importer consumes
// are modelled; Raw preserves everything else.
type User struct {
	ID          string `json:"id"` // Matrix-style user ID, e.g. "@signal_<uuid>:beeper.local"
	Username    string `json:"username"`
	PhoneNumber string `json:"phoneNumber"` // E.164 when present
	Email       string `json:"email"`
	FullName    string `json:"fullName"`
	IsSelf      bool   `json:"isSelf"`
	// Raw holds the exact original JSON for this user object, captured during
	// decode (see UnmarshalJSON). The documented providerID field is read from
	// it (providerNativeUserID) without modelling every network's extra field.
	Raw jsontext.Value `json:"-"`
}

// UnmarshalJSON decodes a User while retaining the exact original bytes in
// Raw.
func (u *User) UnmarshalJSON(b []byte) error {
	type alias User // avoid recursion into this method
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*u = User(a)
	u.Raw = append(jsontext.Value(nil), b...)
	return nil
}

// Participant is a chat member: a User plus membership metadata.
type Participant struct {
	User

	IsAdmin bool `json:"isAdmin"`
}

// UnmarshalJSON decodes a Participant explicitly. It cannot delegate to a
// `type alias Participant` shim the way User and Message do: method promotion
// from the embedded User means the alias ALSO carries User.UnmarshalJSON, so
// json would decode only the User fields and silently drop isAdmin. Decoding
// the membership fields separately and handing the same bytes to the User
// decoder keeps both halves, and leaves Raw holding the whole participant
// object (isAdmin and any unmodelled provider key included).
func (p *Participant) UnmarshalJSON(b []byte) error {
	var membership struct {
		IsAdmin bool `json:"isAdmin"`
	}
	if err := json.Unmarshal(b, &membership); err != nil {
		return err
	}
	if err := p.User.UnmarshalJSON(b); err != nil {
		return err
	}
	p.IsAdmin = membership.IsAdmin
	return nil
}

// ChatParticipants wraps the (possibly truncated) participant list of a chat.
type ChatParticipants struct {
	Items   []Participant `json:"items"`
	HasMore bool          `json:"hasMore"`
	Total   int           `json:"total"`
}

// ChatMerge lists a merged container's underlying network chats.
type ChatMerge struct {
	ChatIDs       []string `json:"chatIDs"`
	DefaultChatID string   `json:"defaultChatID"`
}

// Chat is a conversation on one account.
type Chat struct {
	IsArchived       *bool            `json:"isArchived"`
	Merge            *ChatMerge       `json:"merge"`
	MergedIntoChatID string           `json:"mergedIntoChatID"`
	ID               string           `json:"id"` // Matrix room ID, globally unique
	AccountID        string           `json:"accountID"`
	Network          string           `json:"network"`
	Title            string           `json:"title"`
	Type             string           `json:"type"` // "single" | "group"
	Participants     ChatParticipants `json:"participants"`
	LastActivity     time.Time        `json:"lastActivity"`
	// Draft is the composer draft as sent: absent, null, or an object.
	Draft jsontext.Value `json:"draft"`
}

// IsDirect reports whether Beeper currently reports the chat as a direct
// (single) chat rather than a group.
func (c Chat) IsDirect() bool { return c.Type == ChatTypeSingle }

// Reaction is one participant's reaction to a message.
type Reaction struct {
	ID            string `json:"id"`
	ReactionKey   string `json:"reactionKey"`
	ParticipantID string `json:"participantID"`
	Emoji         bool   `json:"emoji"`
}

// Transcription is an attachment transcription (voice notes).
type Transcription struct {
	Transcription string `json:"transcription"`
	Language      string `json:"language"`
}

// Attachment is a media attachment on a message. The id is typically an
// mxc:// URL fetchable via GET /v1/assets/serve?url=.
type Attachment struct {
	ID            string         `json:"id"`
	Type          string         `json:"type"` // unknown | img | video | audio
	SrcURL        string         `json:"srcURL"`
	MimeType      string         `json:"mimeType"`
	FileName      string         `json:"fileName"`
	FileSize      float64        `json:"fileSize"`
	IsGif         bool           `json:"isGif"`
	IsSticker     bool           `json:"isSticker"`
	IsVoiceNote   bool           `json:"isVoiceNote"`
	Duration      float64        `json:"duration"` // seconds
	Transcription *Transcription `json:"transcription"`
	Size          *struct {
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	} `json:"size"`
}

// Message is one message event. type distinguishes regular content
// (TEXT/NOTICE/media types/LOCATION) from REACTION events.
type Message struct {
	ID              string       `json:"id"` // numeric string, unique per installation
	ChatID          string       `json:"chatID"`
	AccountID       string       `json:"accountID"`
	SenderID        string       `json:"senderID"`
	SenderName      string       `json:"senderName"`
	Timestamp       time.Time    `json:"timestamp"`
	SortKey         string       `json:"sortKey"`
	Type            string       `json:"type"`
	Text            string       `json:"text"`
	EditedTimestamp *time.Time   `json:"editedTimestamp"`
	IsSender        bool         `json:"isSender"`
	IsHidden        bool         `json:"isHidden"`
	IsDeleted       bool         `json:"isDeleted"`
	Attachments     []Attachment `json:"attachments"`
	LinkedMessageID string       `json:"linkedMessageID"` // reply target (or reaction target for REACTION events)
	Mentions        []string     `json:"mentions"`        // mentioned user IDs or "@room"; null for legacy messages
	Reactions       []Reaction   `json:"reactions"`
	SendStatus      struct {
		Status string `json:"status"`
	} `json:"sendStatus"`
	Links []LinkPreview `json:"links"`
	// Raw holds the exact original JSON for this message, captured during decode
	// (see UnmarshalJSON), unless the client had to repair the reply. It is
	// archived verbatim so no API field is lost to our partial struct modelling.
	Raw jsontext.Value `json:"-"`
}

// UnmarshalJSON decodes a Message while retaining the exact original bytes in
// Raw, so the archived raw blob is lossless even for fields we do not model.
func (m *Message) UnmarshalJSON(b []byte) error {
	type alias Message // avoid recursion into this method
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*m = Message(a)
	m.Raw = append(jsontext.Value(nil), b...)
	return nil
}

// ListMessagesOutput is the page envelope of GET /v1/chats/{chatID}/messages.
// Cursors are opaque; direction=before pages older, direction=after newer.
type ListMessagesOutput struct {
	Items        []Message `json:"items"`
	HasMore      bool      `json:"hasMore"`
	OldestCursor string    `json:"oldestCursor"`
	NewestCursor string    `json:"newestCursor"`
}

// SearchChatsOutput is the page envelope of GET /v1/chats/search.
type SearchChatsOutput struct {
	Items        []Chat `json:"items"`
	HasMore      bool   `json:"hasMore"`
	OldestCursor string `json:"oldestCursor"`
	NewestCursor string `json:"newestCursor"`
}

const AttachmentTypeImage = "img"

// AttachmentID namespaces Beeper-managed attachment rows in
// attachments.source_attachment_id.
func AttachmentID(assetURL string) string {
	return "beeper:" + assetURL
}

// MediaTypeOf maps a Beeper attachment to msgvault's attachments.media_type.
func MediaTypeOf(att *Attachment) string {
	switch {
	case att.IsSticker:
		return "sticker"
	case att.IsGif:
		return "gif"
	case att.IsVoiceNote:
		return "voice_note"
	}
	switch att.Type {
	case AttachmentTypeImage:
		return "image"
	case "video":
		return "video"
	case "audio":
		return "audio"
	default:
		return "document"
	}
}

// AssetRef returns the fetchable reference of an attachment (the mxc:// style
// asset ID, falling back to srcURL), or "" when there is nothing to fetch.
func AssetRef(att *Attachment) string {
	if att.ID != "" {
		return att.ID
	}
	return att.SrcURL
}

func SourceTranscript(att *Attachment) string {
	if att == nil || att.Transcription == nil {
		return ""
	}
	return strings.TrimSpace(att.Transcription.Transcription)
}

type LinkPreview struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}
