package slack

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
)

// apiResponse is the envelope every Slack Web API method returns.
type apiResponse struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error"`
	Needed   string `json:"needed"`   // set on missing_scope errors
	Provided string `json:"provided"` // set on missing_scope errors
	Metadata struct {
		NextCursor string `json:"next_cursor"`
	} `json:"response_metadata"`
}

// repairJSONText replaces invalid UTF-8 and unpaired surrogate escapes, such as
// half an emoji, which would make every other value in the text unreadable.
// Valid text is returned unchanged.
func repairJSONText(data []byte) []byte {
	if jsontext.Value(data).IsValid() {
		return data
	}
	repaired := jsontext.Value(bytes.Clone(data))
	if err := repaired.Format(jsontext.AllowInvalidUTF8(true)); err != nil {
		return data // not JSON; the caller reports the decoding error
	}
	return repaired
}

// decodeMembers decodes a JSON object into out. When a member does not have the
// type out expects, it decodes the other members and returns the error, so the
// caller can keep a record that still has its identity.
func decodeMembers[T any](b []byte, out *T) error {
	var decoded T
	decodeErr := json.Unmarshal(b, &decoded)
	if decodeErr == nil {
		*out = decoded
		return nil
	}
	var members map[string]jsontext.Value
	if err := json.Unmarshal(b, &members); err != nil {
		return err
	}
	decoded = *new(T)
	for name, value := range members {
		member, err := json.Marshal(map[string]jsontext.Value{name: value})
		if err != nil {
			return err
		}
		next := decoded
		if json.Unmarshal(member, &next) == nil {
			decoded = next
		}
	}
	*out = decoded
	return decodeErr
}

// AuthTestResult identifies the token's workspace and user.
type AuthTestResult struct {
	URL    string `json:"url"`
	Team   string `json:"team"`
	User   string `json:"user"`
	TeamID string `json:"team_id"`
	UserID string `json:"user_id"`
}

// Conversation is one channel/group DM/DM from conversations.list or
// users.conversations.
type Conversation struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	IsChannel  bool     `json:"is_channel"`
	IsGroup    bool     `json:"is_group"`
	IsIM       bool     `json:"is_im"`
	IsMpim     bool     `json:"is_mpim"`
	IsPrivate  bool     `json:"is_private"`
	IsArchived bool     `json:"is_archived"`
	IsMember   bool     `json:"is_member"`
	User       string   `json:"user"` // IM peer user ID (im only)
	NumMembers int      `json:"num_members"`
	Members    []string `json:"members"`
}

// UnmarshalJSON keeps a conversation whose other fields have unexpected types.
func (c *Conversation) UnmarshalJSON(b []byte) error {
	type alias Conversation // avoid recursion into this method
	if err := decodeMembers(b, (*alias)(c)); err != nil && c.ID == "" {
		return err
	}
	return nil
}

// User is one workspace member from users.list.
type User struct {
	ID      string `json:"id"`
	TeamID  string `json:"team_id"`
	Name    string `json:"name"` // legacy handle
	Deleted bool   `json:"deleted"`
	IsBot   bool   `json:"is_bot"`
	// TZ (IANA name) and TZOffset (current seconds from UTC) drive
	// sweep-day arithmetic: search date modifiers evaluate in the user's
	// IANA zone WITH historical DST rules (probed live against a corpus
	// spanning DST transitions), so the zone is authoritative and the
	// offset is the fallback for unloadable zone names.
	TZ       string `json:"tz"`
	TZOffset int    `json:"tz_offset"`
	Profile  UserProfile
	RealName string `json:"real_name"`
}

// UserProfile carries the displayable identity fields of a User.
type UserProfile struct {
	Email       string `json:"email"` // requires users:read.email; empty otherwise
	RealName    string `json:"real_name"`
	DisplayName string `json:"display_name"`
	BotID       string `json:"bot_id"`
}

// UnmarshalJSON keeps the name and address of a profile with unexpected fields.
func (p *UserProfile) UnmarshalJSON(b []byte) error {
	type alias UserProfile // avoid recursion into this method
	_ = decodeMembers(b, (*alias)(p))
	return nil
}

// UnmarshalJSON flattens the nested profile object into User.
func (u *User) UnmarshalJSON(b []byte) error {
	type alias User // avoid recursion into this method
	var a struct {
		alias

		Profile UserProfile `json:"profile"`
	}
	if err := decodeMembers(b, &a); err != nil && a.ID == "" {
		return err
	}
	*u = User(a.alias)
	u.Profile = a.Profile
	return nil
}

// DisplayName returns the best human-readable name for the user.
func (u *User) DisplayName() string {
	for _, s := range []string{u.Profile.DisplayName, u.Profile.RealName, u.RealName, u.Name} {
		if s != "" {
			return s
		}
	}
	return u.ID
}

// Reaction is one emoji reaction aggregate on a message.
type Reaction struct {
	Name  string   `json:"name"`  // emoji name, e.g. "thumbsup"
	Users []string `json:"users"` // reacting user IDs (may be truncated by the API)
	Count int      `json:"count"`
}

// File is a file shared into a conversation. URLPrivate is only fetched when
// its host is files.slack.com (see media.go); everything else is recorded as
// metadata.
type File struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Mimetype           string `json:"mimetype"`
	Size               int64  `json:"size"`
	URLPrivate         string `json:"url_private"`
	URLPrivateDownload string `json:"url_private_download"`
	Permalink          string `json:"permalink"`
	Mode               string `json:"mode"` // "tombstone" when deleted, "external", …
	IsExternal         bool   `json:"is_external"`
}

// UnmarshalJSON keeps a file that has unexpected fields. One without a readable
// ID is skipped later; an error here would drop the message's other files too.
func (f *File) UnmarshalJSON(b []byte) error {
	type alias File // avoid recursion into this method
	_ = decodeMembers(b, (*alias)(f))
	return nil
}

// Edited marks a message as edited.
type Edited struct {
	User string `json:"user"`
	TS   string `json:"ts"`
}

// LegacyAttachment is Slack's pre-Block-Kit rich payload ("secondary
// attachment"). Bots and integrations often carry their entire content here
// with an empty message text; user messages get them as link unfurls.
type LegacyAttachment struct {
	Blocks   []Block `json:"blocks"`
	Fallback string  `json:"fallback"` // required plain-text summary
	Pretext  string  `json:"pretext"`
	Title    string  `json:"title"`
	Text     string  `json:"text"`
	Fields   []struct {
		Title string `json:"title"`
		Value string `json:"value"`
	} `json:"fields"`
	Footer string `json:"footer"`
	// MrkdwnIn names the parts Slack formats as mrkdwn, such as "fields".
	MrkdwnIn []string `json:"mrkdwn_in"`
}

// UnmarshalJSON keeps the text of an attachment that has unexpected fields.
func (a *LegacyAttachment) UnmarshalJSON(b []byte) error {
	type alias LegacyAttachment // avoid recursion into this method
	_ = decodeMembers(b, (*alias)(a))
	return nil
}

// Block holds the searchable parts of a Block Kit layout block.
type Block struct {
	Type     string         `json:"type"`
	Text     *BlockText     `json:"text"`
	Title    *BlockText     `json:"title"` // image
	Fields   []BlockText    `json:"fields"`
	Elements []BlockElement `json:"elements"`

	Rows [][]BlockElement `json:"rows"` // table
}

// UnmarshalJSON keeps the text of a block that has unexpected fields.
func (k *Block) UnmarshalJSON(b []byte) error {
	type alias Block // avoid recursion into this method
	_ = decodeMembers(b, (*alias)(k))
	return nil
}

// BlockText is a Block Kit text object (plain_text or mrkdwn).
type BlockText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// UnmarshalJSON also accepts the string used by markdown blocks.
func (t *BlockText) UnmarshalJSON(b []byte) error {
	if jsontext.Value(b).Kind() == '"' {
		t.Type = "plain_text"
		return json.Unmarshal(b, &t.Text)
	}
	type object BlockText
	return json.Unmarshal(b, (*object)(t))
}

// BlockElement holds inline rich text (text, links, mentions, emoji, dates) or
// nested elements.
type BlockElement struct {
	Type        string         `json:"type"`
	Text        string         `json:"-"`
	URL         string         `json:"url"`
	Elements    []BlockElement `json:"elements"`
	UserID      string         `json:"user_id"`
	ChannelID   string         `json:"channel_id"`
	UsergroupID string         `json:"usergroup_id"`
	Range       string         `json:"range"`     // broadcast
	Name        string         `json:"name"`      // emoji
	Fallback    string         `json:"fallback"`  // date
	Timestamp   int64          `json:"timestamp"` // date
}

// UnmarshalJSON accepts strings, button text objects, and elements without text.
func (e *BlockElement) UnmarshalJSON(b []byte) error {
	type alias BlockElement // avoid recursion into this method
	var probe struct {
		alias

		Text jsontext.Value `json:"text"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return err
	}
	*e = BlockElement(probe.alias)
	var bt BlockText
	if len(probe.Text) != 0 && json.Unmarshal(probe.Text, &bt) == nil {
		e.Text = bt.Text
	}
	return nil
}

// Message is one message from conversations.history / conversations.replies.
type Message struct {
	Type        string     `json:"type"`    // "message"
	Subtype     string     `json:"subtype"` // "", "bot_message", "channel_join", "thread_broadcast", …
	TS          string     `json:"ts"`      // message identity within its channel
	ThreadTS    string     `json:"thread_ts"`
	User        string     `json:"user"`
	BotID       string     `json:"bot_id"`
	Username    string     `json:"username"` // bot display name
	Text        string     `json:"text"`
	Edited      *Edited    `json:"edited"`
	ReplyCount  int        `json:"reply_count"`
	LatestReply string     `json:"latest_reply"`
	Reactions   []Reaction `json:"reactions"`
	Files       []File     `json:"files"`
	// Attachments are legacy rich payloads; Blocks are Block Kit layout
	// blocks. Both feed FTS via payloadText (see mapping.go).
	Attachments []LegacyAttachment `json:"attachments"`
	Blocks      []Block            `json:"blocks"`
	// Raw holds the exact original JSON for this message, captured during
	// decode (see UnmarshalJSON) and archived verbatim so no API field is
	// lost to our partial struct modelling.
	Raw jsontext.Value `json:"-"`
}

// UnmarshalJSON decodes a Message while retaining the original bytes in Raw.
func (m *Message) UnmarshalJSON(b []byte) error {
	type alias Message // avoid recursion into this method
	var a alias
	// Raw keeps any member the types here cannot hold.
	if err := decodeMembers(b, &a); err != nil {
		if a.TS == "" {
			return err
		}
		if a.Type == "" {
			a.Type = "message" // an unreadable type must not hide the message
		}
	}
	*m = Message(a)
	m.Raw = jsontext.Value(strings.Clone(string(b)))
	return nil
}

// IsThreadRoot reports whether m is the root of a thread with replies.
func (m *Message) IsThreadRoot() bool {
	return m.ThreadTS != "" && m.ThreadTS == m.TS && m.ReplyCount > 0
}

// IsThreadReply reports whether m is a reply inside a thread (not the root).
// Broadcast replies ("thread_broadcast") also satisfy this.
func (m *Message) IsThreadReply() bool {
	return m.ThreadTS != "" && m.ThreadTS != m.TS
}

// Time converts a Slack ts string ("1734567890.123456") to UTC time.
// The zero time is returned for unparseable input.
func tsTime(ts string) time.Time {
	if ts == "" {
		return time.Time{}
	}
	sec, frac, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}
	}
	var ns int64
	if frac != "" {
		// Fractional part is microseconds, zero-padded to 6 digits.
		padded := (frac + "000000")[:6]
		if us, perr := strconv.ParseInt(padded, 10, 64); perr == nil {
			ns = us * int64(time.Microsecond)
		}
	}
	return time.Unix(s, ns).UTC()
}

// tsLess compares two Slack ts strings numerically (seconds, then fraction).
// String comparison is not safe: second counts can differ in digit length.
func tsLess(a, b string) bool {
	at, bt := tsTime(a), tsTime(b)
	if at.Equal(bt) {
		return a < b // fall back to lexical for stability
	}
	return at.Before(bt)
}

// ImportOptions configures one Import run.
type ImportOptions struct {
	// SourceID pins an existing source. Zero keeps standalone source discovery;
	// a supplied ID must match the authenticated workspace and is never
	// recreated if removed while a run is waiting to start.
	SourceID int64
	// TeamID is the workspace to sync; with UserID it forms the msgvault
	// source identifier ("<team_id>:<user_id>").
	TeamID string
	// UserID is the archiving user (from auth.test at add-slack time).
	UserID string
	// RevalidatePrincipal restarts scoped history/reply discovery when the
	// credential user differs from the checkpoint's principal. Message IDs
	// remain stable; this is used by archives that can replace a credential.
	RevalidatePrincipal bool
	// Limit caps messages processed per conversation this run (0 = no
	// limit). A limited backfill leaves the conversation resumable.
	Limit int
	// Full ignores stored cursors: every conversation is re-walked and every
	// message re-upserted in place (repair path).
	Full bool
	// NoThreads skips the reply sweep (and backfill's inline thread
	// fetching) for scoped first runs.
	NoThreads bool
	// Maintenance runs the explicit edits/reactions rescan. Archives ignore
	// post-capture mutations by default.
	Maintenance bool
	// AttachmentsDir is the content-addressed attachment store root. Empty
	// disables media download (as does NoMedia).
	AttachmentsDir string
	// NoMedia skips file downloads entirely.
	NoMedia bool
	// MaxMediaBytes caps individual file downloads (0 = 100 MB).
	MaxMediaBytes     int64
	MediaPolicy       attachmentpolicy.Policy
	MediaConversation attachmentpolicy.Conversation
	// IncludeChannels/ExcludeChannels filter channels by name (no "#").
	// Include empty = all channel memberships. Name filters never apply to
	// DMs or group DMs; ExcludeDMs/ExcludeGroupDMs select those.
	IncludeChannels []string
	ExcludeChannels []string
	// ChannelIDs adds an exact ID selection before all other filters. Nil
	// retains normal selection; a non-nil empty slice selects nothing. Reply
	// searches stay within each selected channel (C-prefixed IDs, public or
	// private) instead of the workspace; selected DMs and group DMs audit
	// their threads directly.
	ChannelIDs []string
	// ExcludePrivateChannels skips private channels without affecting DMs.
	ExcludePrivateChannels bool
	// ExcludeDMs skips one-to-one DMs and ExcludeGroupDMs skips group DMs.
	// A skipped conversation keeps its resume state and thread debt until it
	// is selected again. The zero value syncs both.
	ExcludeDMs      bool
	ExcludeGroupDMs bool
	// Progress, if non-nil, is called after each conversation with a
	// human-readable status line.
	Progress func(msg string) `json:"-"`
}

// ImportSummary reports the outcome of one Import run.
type ImportSummary struct {
	SourceID               int64
	ConversationsProcessed int
	MessagesProcessed      int
	MessagesAdded          int
	MessagesUpdated        int
	RepliesFetched         int
	AttachmentsDownloaded  int
	AttachmentsPending     int
	AttachmentsSkipped     int
	FetchErrors            int
	Errors                 int
	FirstMediaError        string
	// UnavailableChannels lists selected ChannelIDs the credential user's
	// conversation listing did not return. The run skips them without
	// failing; their archived history is unchanged.
	UnavailableChannels []string
	Duration            time.Duration
	processedMessageIDs map[string]struct{}
	RefusedChannels     []string
	refusedFetches      int
	refusedRecorded     map[string]bool
}
