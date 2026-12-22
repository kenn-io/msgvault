// Package timeline composes bounded, read-only day, relationship, anchor, and reply
// views over archived activity, meetings, open loops, briefs, and daily notes.
package timeline

import (
	"errors"
	"time"
)

const (
	MaxDays            = 31
	DefaultDays        = 2
	DefaultNeighbors   = 5
	MaxAnchorNeighbors = 50

	maxBurstsPerDay   = 30
	maxMeetingsPerDay = 20
	maxNotesPerDay    = 15
	maxOpenLoops      = 15
	maxUpcoming       = 10
	maxHistoryBursts  = 40
	maxSnippetRunes   = 240
	maxBriefRunes     = 400
	anchorLookbackDay = 30
)

var (
	ErrInvalidRequest          = errors.New("invalid timeline request")
	ErrWindowTooLarge          = errors.New("timeline window exceeds 31 days")
	ErrUnknownReference        = errors.New("unknown timeline reference")
	ErrForbidden               = errors.New("permission denied for requested timeline scope")
	ErrVerificationUnavailable = errors.New("message content classification is unavailable")
	ErrActivityRebuildRequired = errors.New("activity index rebuild required")
)

// ErrAmbiguousReference carries bounded candidates when a --with name matches
// more than one saved person or participant.
//
//nolint:errname // Exported sentinel error type shared across API, CLI, and MCP.
type ErrAmbiguousReference struct {
	Candidates []Candidate `json:"candidates"`
}

func (e *ErrAmbiguousReference) Error() string { return "ambiguous_reference" }

// Mode selects the timeline view shape.
type Mode string

const (
	ModeDay          Mode = "day"
	ModeRelationship Mode = "relationship"
	ModeAnchor       Mode = "anchor"
	ModeReply        Mode = "reply"
)

// Request configures one timeline read across HTTP, CLI, and MCP transports.
type Request struct {
	Mode   Mode
	Date   string
	From   string
	To     string
	Days   int
	With   string
	Around string
	Before int
	After  int
	Format string // "markdown" | "json"
	Scope  Scope

	BeforeSet bool `json:"-"`
	AfterSet  bool `json:"-"`
}

// Scope encodes the caller's authorization boundaries.
type Scope struct {
	Owner         bool
	AllowCalendar bool
	OpenTools     []string // MCP tools the caller may call; nil when Owner is true
}

// Timeline is the bounded response envelope returned by Build.
type Timeline struct {
	Mode                    Mode              `json:"mode"`
	Timezone                string            `json:"timezone"`
	TimezoneIsDefault       bool              `json:"timezone_is_default"`
	Window                  Window            `json:"window"`
	Now                     time.Time         `json:"now"`
	Person                  *PersonHeader     `json:"person,omitempty"`
	Reply                   *ReplyContext     `json:"reply,omitempty"`
	Anchor                  *Anchor           `json:"anchor,omitempty"`
	OpenLoops               []Entry           `json:"open_loops,omitempty"`
	Upcoming                []Entry           `json:"upcoming,omitempty"`
	Days                    []Day             `json:"days,omitempty"`
	History                 []Entry           `json:"history,omitempty"`
	Truncated               bool              `json:"truncated,omitempty"`
	ActivityUninitialized   bool              `json:"activity_uninitialized,omitempty"`
	ActivityPending         bool              `json:"activity_pending,omitempty"`
	LoopsIncomplete         bool              `json:"loops_incomplete,omitempty"`
	LoopsSkippedUnparseable int               `json:"loops_skipped_unparseable,omitempty"`
	CalendarWarnings        []CalendarWarning `json:"calendar_warnings,omitempty"`
	OmittedSections         []string          `json:"omitted_sections,omitempty"`
}

// ReplyContext describes the audience and tone samples for a draft.
// The other conversations are in Timeline.History.
type ReplyContext struct {
	ConversationID int64          `json:"conversation_id"`
	Key            string         `json:"key,omitempty"`
	Channel        string         `json:"channel"`
	HistoryReason  string         `json:"history_reason,omitempty"`
	ExamplesReason string         `json:"examples_reason,omitempty"`
	Examples       []ReplyExample `json:"examples"`
}

// ReplyExample is the owner's text from one earlier exchange.
type ReplyExample struct {
	ConversationID int64         `json:"conversation_id"`
	Date           string        `json:"date"`
	Text           UntrustedText `json:"untrusted_text"`
}

// CalendarWarning reports an archived calendar series that could not be expanded.
type CalendarWarning struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

// Window gives the inclusive local date bounds of the view.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// UntrustedText marks sender- or archive-controlled text.
type UntrustedText struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Open names an existing MCP tool and arguments that open an entry's details.
type Open struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}

// Person carries display metadata for a burst or meeting participant.
type Person struct {
	PersonID      int64  `json:"person_id,omitempty"`
	ParticipantID int64  `json:"participant_id,omitempty"`
	Name          string `json:"name"`
	Address       string `json:"address,omitempty"`
}

// Candidate identifies one disambiguation option for an ambiguous --with query.
type Candidate struct {
	PersonID      int64  `json:"person_id,omitempty"`
	ParticipantID int64  `json:"participant_id,omitempty"`
	DisplayName   string `json:"display_name"`
	Address       string `json:"address"`
}

// PersonHeader summarizes relationship state from ContactStateContext, brief, and agenda.
type PersonHeader struct {
	PersonID         int64          `json:"person_id,omitempty"`
	ParticipantID    int64          `json:"participant_id,omitempty"`
	Name             string         `json:"name"`
	Address          string         `json:"address,omitempty"`
	FirstContactAt   *time.Time     `json:"first_contact_at,omitempty"`
	LastContactAt    *time.Time     `json:"last_contact_at,omitempty"`
	LastInboundAt    *time.Time     `json:"last_inbound_at,omitempty"`
	LastOutboundAt   *time.Time     `json:"last_outbound_at,omitempty"`
	InteractionCount int64          `json:"interaction_count,omitempty"`
	InferredChannel  string         `json:"inferred_channel,omitempty"`
	CadenceStatus    string         `json:"cadence_status,omitempty"`
	CadenceDueAt     *time.Time     `json:"cadence_due_at,omitempty"`
	Brief            *UntrustedText `json:"brief,omitempty"`
	Agenda           []string       `json:"agenda,omitempty"`
}

// Anchor describes the resolved center of an anchor view.
type Anchor struct {
	Ref  string    `json:"ref"`
	Kind string    `json:"kind"`
	Time time.Time `json:"time"`
}

// Day holds capped meetings, message bursts, and daily notes for one local date.
type Day struct {
	Date     string  `json:"date"`
	Meetings []Entry `json:"meetings,omitempty"`
	Bursts   []Entry `json:"bursts,omitempty"`
	Notes    []Entry `json:"notes,omitempty"`
}

// Entry is a tagged timeline item. Kind: "meeting" | "burst" | "message" | "loop" | "note".
type Entry struct {
	Kind       string        `json:"kind"`
	Ref        string        `json:"ref"`
	AnchorRef  string        `json:"anchor_ref"`
	Time       time.Time     `json:"time"`
	Open       []Open        `json:"open"`
	Anchor     bool          `json:"anchor,omitempty"`
	HiddenText bool          `json:"hidden_text,omitempty"`
	Meeting    *MeetingEntry `json:"meeting,omitempty"`
	Burst      *BurstEntry   `json:"burst,omitempty"`
	Message    *MessageEntry `json:"message,omitempty"`
	Loop       *LoopEntry    `json:"loop,omitempty"`
	Note       *NoteEntry    `json:"note,omitempty"`
}

// MeetingEntry describes one archived calendar occurrence and linked transcripts.
type MeetingEntry struct {
	Title               UntrustedText `json:"untrusted_text"`
	Start               time.Time     `json:"start"`
	End                 time.Time     `json:"end"`
	AllDay              bool          `json:"all_day,omitempty"`
	StartDate           string        `json:"start_date,omitempty"`
	EndDate             string        `json:"end_date,omitempty"`
	Status              string        `json:"status,omitempty"`
	Attendees           []Person      `json:"attendees,omitempty"`
	LinkedTranscriptIDs []int64       `json:"linked_transcript_ids,omitempty"`
}

// BurstEntry summarizes messages for one conversation on one local date.
type BurstEntry struct {
	Channel         string        `json:"channel"`
	People          []Person      `json:"people,omitempty"`
	Inbound         int           `json:"inbound"`
	Outbound        int           `json:"outbound"`
	MessageCount    int           `json:"message_count"`
	FirstAt         time.Time     `json:"first_at"`
	LastAt          time.Time     `json:"last_at"`
	Subject         string        `json:"subject,omitempty"`
	Snippet         UntrustedText `json:"untrusted_text"`
	AnchorMessageID int64         `json:"anchor_message_id"`
}

// MessageEntry describes a single anchor message.
type MessageEntry struct {
	Channel   string        `json:"channel"`
	Direction string        `json:"direction"`
	People    []Person      `json:"people,omitempty"`
	Subject   string        `json:"subject,omitempty"`
	Snippet   UntrustedText `json:"untrusted_text"`
}

// LoopEntry describes an open conversation waiting on a reply.
type LoopEntry struct {
	Kind      string        `json:"kind"`
	Channel   string        `json:"channel"`
	Person    Person        `json:"person"`
	OwedSince time.Time     `json:"owed_since"`
	Summary   UntrustedText `json:"untrusted_text"`
}

// NoteEntry describes a user daily note entry.
type NoteEntry struct {
	Author string        `json:"author,omitempty"`
	Body   UntrustedText `json:"untrusted_text"`
}
