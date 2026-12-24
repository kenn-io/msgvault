package beeper

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
)

// ---- Beeper Desktop API objects (see /v1/spec, "Beeper Client API") ----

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
func (c Chat) IsDirect() bool { return c.Type == chatTypeSingle }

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
	Links           []LinkPreview `json:"links"`
	ID              string        `json:"id"` // numeric string, unique per installation
	ChatID          string        `json:"chatID"`
	AccountID       string        `json:"accountID"`
	SenderID        string        `json:"senderID"`
	SenderName      string        `json:"senderName"`
	Timestamp       time.Time     `json:"timestamp"`
	SortKey         string        `json:"sortKey"`
	Type            string        `json:"type"`
	Text            string        `json:"text"`
	EditedTimestamp *time.Time    `json:"editedTimestamp"`
	SendStatus      struct {
		Status string `json:"status"`
	} `json:"sendStatus"`
	IsSender        bool         `json:"isSender"`
	IsHidden        bool         `json:"isHidden"`
	IsDeleted       bool         `json:"isDeleted"`
	Attachments     []Attachment `json:"attachments"`
	LinkedMessageID string       `json:"linkedMessageID"` // reply target (or reaction target for REACTION events)
	Mentions        []string     `json:"mentions"`        // mentioned user IDs or "@room"; null for legacy messages
	Reactions       []Reaction   `json:"reactions"`
	// Raw holds the exact original JSON for this message, captured during decode
	// (see UnmarshalJSON). It is archived verbatim so no API field is lost to
	// our partial struct modelling.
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

// ---- Importer options/summary ----

// ImportOptions configures one Import run for a single Beeper account
// (= one msgvault source).
type ImportOptions struct {
	// Route proof is obtained from the exact account endpoint during this run.
	// Neither a display label nor a user/account identifier can replace it.
	routeAccount              *Account
	rosterState               *rosterWork
	rosterDetailFetched       bool
	skipRoster                bool
	hasInvalidatedMessages    bool
	hasAnyInvalidatedMessages bool
	// AccountID is the Beeper account to sync (e.g. "whatsapp", "signal").
	// It doubles as the msgvault source identifier.
	AccountID string
	// Limit caps the number of messages processed per chat (0 = no limit).
	// A limited backfill leaves the chat resumable, not complete.
	Limit int
	// Full ignores the prior sync cursor and any interrupted checkpoint so
	// every chat is re-walked and every message re-persisted (repair path).
	Full bool
	// AttachmentsDir is the content-addressed attachment store root. Empty
	// disables media download (as does NoMedia).
	AttachmentsDir string
	// NoMedia skips attachment downloads and writes pending markers for a later
	// backfill or full run.
	NoMedia bool
	// MaxMediaBytes caps individual attachment downloads (0 = 100 MiB).
	// Over-cap attachments leave a typed size-cap exclusion marker.
	MaxMediaBytes int64
	// MediaPolicy is the effective provider/account collection policy.
	MediaPolicy attachmentpolicy.Policy
	// MediaConversation is populated per chat or from archived metadata.
	MediaConversation attachmentpolicy.Conversation
	// Progress, if non-nil, is called after each chat with a human-readable
	// status line. Safe to leave nil (silent mode).
	Progress func(msg string) `json:"-"`
	// ShouldStop, if non-nil, is polled during chat enumeration, between roster
	// member updates, and at message page boundaries in backfill, incremental,
	// reconciliation, and tail-probe walks. The run stops there, checkpoints
	// its cursors, keeps unvisited chats discoverable, and completes normally so
	// the next run resumes. Scheduled runs use it for their time budget and to
	// yield to queued work.
	ShouldStop func() bool `json:"-"`
	// StopAt bounds each provider request for scheduled imports. The parent
	// import context remains live so a spent budget completes as resumable work.
	StopAt time.Time `json:"-"`
	// Scheduled keeps a source's re-anchor marker in place after verification;
	// only a successful manual verification may clear that operator-visible
	// marker.
	Scheduled bool `json:"-"`
}

func (o ImportOptions) stopRequested() bool {
	return (!o.StopAt.IsZero() && !time.Now().Before(o.StopAt)) || (o.ShouldStop != nil && o.ShouldStop())
}

type ImportSummary struct {
	Duration time.Duration
	// Stopped reports that ShouldStop ended the run before every chat was
	// visited; the remaining work resumes on the next run.
	Stopped bool
	// ReanchorRequired reports that the source is paused awaiting explicit
	// re-anchor recovery and no sync work was retried.
	ReanchorRequired  bool
	SourceID          int64
	ChatsProcessed    int64
	MessagesProcessed int64
	// MessagesAdded counts messages archived for the first time this run.
	MessagesAdded int64
	// MessagesUpdated counts already-archived messages rewritten this run:
	// changes the reconcile pass found, reaction refreshes, and --full re-walks.
	MessagesUpdated int64
	// MessagesUnchanged counts messages the reconcile pass skipped because they
	// match their archived copy.
	MessagesUnchanged  int64
	ReactionsRefreshed int64
	// ChatsReopened counts completed chats whose backfill was resumed because
	// Beeper had since added older history behind them (see tailScanInterval).
	ChatsReopened int64
	// BodiesRepaired and AttachmentsRetagged report the one-time re-derivation
	// of rows written by an older build, run before this sync (see
	// rederive.RunIfStale). Both are zero once an archive has caught up.
	BodiesRepaired      int64
	AttachmentsRetagged int64
	// ObservationsRecorded counts participant contact observations created
	// this run. A re-observed address creates no row, so a steady-state
	// incremental sync reports zero.
	ObservationsRecorded int64
	// IdentityAutoResolved counts links a repeated stable provider/Beeper ID
	// resolved automatically this run. IdentityCandidates counts suggestions
	// left for review, and IdentityConflicts counts collisions recorded as
	// conflicts. A suggestion or conflict never changes an identity cluster.
	IdentityAutoResolved int64
	IdentityCandidates   int64
	IdentityConflicts    int64
	// IdentityReplayErrors counts accepted identity matches that could not be
	// re-applied because the participant-link store was unavailable. Contested
	// pairs are recorded as conflicts by the store and are not counted here.
	IdentityReplayErrors int64
	// RosterRepairErrors counts quiet-room membership repairs that failed with
	// a store error. They appear in the run's error count but, unlike Errors,
	// do not withhold source freshness, because message sync already finished.
	RosterRepairErrors int64
	// AttachmentsDownloaded counts media stored this run;
	// AttachmentsPending counts failed/deferred downloads that left a
	// retry marker (see backfill-beeper-media).
	AttachmentsDownloaded int64
	AttachmentsPending    int64
	AttachmentsSkipped    int64
	// AttachmentsUnavailable counts newly terminal media: definitive source
	// loss, or a not-found response that repeated on a separate, later run
	// for a message at least 30 days old.
	AttachmentsUnavailable int64
	// AttachmentsOverCap is the size-specific subset of AttachmentsSkipped.
	// AttachmentsOverCapBytes saturates while summing declared sizes or the
	// minimum observed streamed size. AttachmentsOverCapUnknownSize is nonzero
	// whenever that total is a lower bound rather than an exact value.
	AttachmentsOverCap            int64
	AttachmentsOverCapBytes       int64
	AttachmentsOverCapUnknownSize int64
	// FetchErrors counts Beeper API fetch failures (a subset of Errors). Any
	// fetch failure keeps the discovery watermark from advancing so the
	// affected chats are re-visited next run.
	FetchErrors            int64
	Errors                 int64
	mediaErrorsWithMarkers int64
	FailedChats            map[string]*ChatFailure
	// SkippedRetiredMatches lists live messages skipped during post-reanchor
	// retired-row reconnection because they matched retired archived row(s)
	// ambiguously or with changed/incomplete metadata.
	SkippedRetiredMatches []SkippedRetiredMatch
}

// SkippedRetiredMatch records one live message skipped during post-reanchor
// retired-row reconnection so CLI callers can warn the operator without
// failing the sync run.
type SkippedRetiredMatch struct {
	ChatID             string
	LiveMessageID      string
	ArchivedMessageIDs []int64
}

// ChatFailure counts a chat's fetch and attachment errors during one run.
type ChatFailure struct {
	FetchErrors, MediaErrors int64
	LastError                string
}

func (sum *ImportSummary) failChat(chatID string, media bool, err error) {
	if sum.FailedChats == nil {
		sum.FailedChats = make(map[string]*ChatFailure)
	}
	cf := sum.FailedChats[chatID]
	if cf == nil {
		cf = &ChatFailure{}
		sum.FailedChats[chatID] = cf
	}
	if media {
		cf.MediaErrors++
	} else {
		cf.FetchErrors++
	}
	cf.LastError = err.Error()
}

type LinkPreview struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}
