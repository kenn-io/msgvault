// Package personcard assembles bounded, deterministic person briefs with
// dated citations, ranked follow-ups, and explicit gaps.
// It performs no storage reads, writes, or model calls.
package personcard

import (
	"errors"
	"time"
)

type Format string

const (
	FormatJSON     Format = "json"
	FormatMarkdown Format = "markdown"

	RefKindPerson      = "person"
	RefKindParticipant = "participant"
	RefKindEmail       = "email"

	StatusUnknown = "unknown"

	DefaultMaxItems = 3
	MinMaxItems     = 1
	MaxItemsLimit   = 10

	DefaultMaxBytes = 16384
	MinMaxBytes     = 2048
	MaxMaxBytes     = 65536

	MeetingWindowDays = 365
)

var (
	ErrInvalidRef     = errors.New("invalid person reference")
	ErrBudgetTooSmall = errors.New("budget_too_small")
)

type Options struct {
	AsOf     time.Time
	MaxItems int
	MaxBytes int
	Format   Format
}

type Inputs struct {
	CollectedAt       time.Time
	Person            Person
	ContactState      *ContactState
	Brief             *BriefInput
	Loops             []OpenLoop
	LoopsTruncated    bool
	Actions           []Action
	ActionsTruncated  bool
	Facts             []FactChange
	Agenda            []AgendaItem
	AgendaTruncated   bool
	Meetings          []Meeting
	MeetingsTruncated bool
	LastMetAt         *time.Time
	LastInvitedAt     *time.Time
	Gaps              []string
}

type ContactState struct {
	LastContactAt    *time.Time
	Channel          string
	Ref              string
	LastInboundAt    *time.Time
	LastInboundRef   string
	LastOutboundAt   *time.Time
	LastOutboundRef  string
	InteractionCount int64
	CadenceStatus    string
	CadenceDueAt     *time.Time
	ComputedAt       time.Time
	Stale            bool
}

type BriefInput struct {
	Version     int
	GeneratedAt time.Time
	Text        string
	Citations   []string
	Evidence    []string
}

type OpenLoop struct {
	AnchorMessageID int64
	Kind            string
	Summary         string
	OwedSinceAt     time.Time
	LastActivityAt  time.Time
}

type Action struct {
	MessageID     int64
	Ordinal       int
	Status        string
	Text          string
	Assignee      string
	AssigneeEmail string
	DueDate       string
	OccurredAt    time.Time
}

type FactChange struct {
	ID          int64
	User        bool
	Sensitive   bool
	ChangedAt   time.Time
	Label       string
	Text        string
	EvidenceRef string
}

type AgendaItem struct {
	QualifiedRef string
	Title        string
	List         string
	WebURL       string
	Priority     *int
}

type Meeting struct {
	Ref          string
	Start        time.Time
	Title        string
	Invited      bool
	Participated bool
	Cancelled    bool
}

type PersonText struct {
	DisplayName      string   `json:"display_name"`
	OrganizationName string   `json:"organization_name"`
	Title            string   `json:"title"`
	Categories       []string `json:"categories"`
}

type Person struct {
	PersonID        int64      `json:"person_id"`
	VCardUID        string     `json:"vcard_uid"`
	Tracked         bool       `json:"tracked"`
	Emails          []string   `json:"emails"`
	PrimaryChannel  string     `json:"primary_channel"`
	InferredChannel string     `json:"inferred_channel"`
	ContentTrust    string     `json:"content_trust"`
	UntrustedText   PersonText `json:"untrusted_text"`
}

type LastInteraction struct {
	At                   *time.Time `json:"at"`
	Channel              string     `json:"channel"`
	Direction            string     `json:"direction"`
	Ref                  string     `json:"ref"`
	LastInboundAt        *time.Time `json:"last_inbound_at"`
	LastOutboundAt       *time.Time `json:"last_outbound_at"`
	InteractionCount     int64      `json:"interaction_count"`
	CadenceStatus        string     `json:"cadence_status"`
	CadenceDueAt         *time.Time `json:"cadence_due_at"`
	CadenceOverdueAtAsOf bool       `json:"cadence_overdue_at_as_of"`
	ProjectionComputedAt time.Time  `json:"projection_computed_at"`
	ProjectionStale      bool       `json:"projection_stale"`
}

type Cite struct {
	Kind        string     `json:"kind"`
	Ref         string     `json:"ref"`
	EvidenceRef string     `json:"evidence_ref,omitempty"`
	WebURL      string     `json:"web_url,omitempty"`
	At          *time.Time `json:"at"`
}

type ItemText struct {
	Text        string `json:"text"`
	Label       string `json:"label,omitempty"`
	Assignee    string `json:"assignee,omitempty"`
	StatusLabel string `json:"status_label,omitempty"`
	List        string `json:"list,omitempty"`
	WebURL      string `json:"web_url,omitempty"`
}

type Item struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	Subkind       string   `json:"subkind,omitempty"`
	Rank          int      `json:"rank"`
	Date          string   `json:"date"`
	DateRole      string   `json:"date_role"`
	Overdue       bool     `json:"overdue"`
	Stale         bool     `json:"stale"`
	ContentTrust  string   `json:"content_trust"`
	UntrustedText ItemText `json:"untrusted_text"`
	Cite          Cite     `json:"cite"`
	when          time.Time
	priority      *int
	kindOrder     int
}

type Coverage struct {
	ActionsTruncated  bool `json:"actions_truncated"`
	AgendaTruncated   bool `json:"agenda_truncated"`
	LoopsTruncated    bool `json:"loops_truncated"`
	MeetingsTruncated bool `json:"meetings_truncated"`
}

type RecentMeeting struct {
	Ref          string    `json:"ref"`
	Start        time.Time `json:"start"`
	Basis        string    `json:"basis"`
	ContentTrust string    `json:"content_trust"`
	Title        string    `json:"title"`
}

type Meetings struct {
	WindowDays    int             `json:"window_days"`
	Count         int             `json:"count"`
	LastMetAt     *time.Time      `json:"last_met_at"`
	LastInvitedAt *time.Time      `json:"last_invited_at"`
	Recent        []RecentMeeting `json:"recent"`
}

type Brief struct {
	Version        int       `json:"version"`
	GeneratedAt    time.Time `json:"generated_at"`
	ContentTrust   string    `json:"content_trust"`
	Text           string    `json:"text,omitempty"`
	Citations      []string  `json:"citations"`
	Evidence       []string  `json:"evidence"`
	CitationsCount int       `json:"citations_count"`
}

type Card struct {
	Person             Person           `json:"person"`
	LastInteraction    *LastInteraction `json:"last_interaction"`
	Items              []Item           `json:"items"`
	ItemsDroppedByRank int              `json:"items_dropped_by_rank"`
	Coverage           Coverage         `json:"coverage"`
	Meetings           Meetings         `json:"meetings"`
	Brief              *Brief           `json:"brief"`
	Excluded           []string         `json:"excluded"`
	Gaps               []string         `json:"-"`
	AsOf               time.Time        `json:"-"`
	CollectedAt        time.Time        `json:"-"`
}

type Omitted struct {
	Brief    bool `json:"brief"`
	Items    int  `json:"items"`
	Meetings int  `json:"meetings"`
}

func (o Omitted) Any() bool {
	return o.Brief || o.Items > 0 || o.Meetings > 0
}

type Candidate struct {
	PersonID      int64  `json:"person_id,omitempty"`
	ParticipantID int64  `json:"participant_id,omitempty"`
	DisplayName   string `json:"display_name"`
	ContentTrust  string `json:"content_trust"`
}

type PersonCardResult struct {
	SchemaVersion int         `json:"schema_version"`
	Status        string      `json:"status"`
	Ref           string      `json:"ref"`
	AsOf          time.Time   `json:"as_of"`
	CollectedAt   time.Time   `json:"collected_at"`
	Format        Format      `json:"format"`
	Card          *Card       `json:"card"`
	Content       *string     `json:"content"`
	ContentBytes  int         `json:"content_bytes"`
	Truncated     bool        `json:"truncated"`
	Omitted       Omitted     `json:"omitted"`
	Gaps          []string    `json:"gaps"`
	ParticipantID *int64      `json:"participant_id"`
	Candidates    []Candidate `json:"candidates"`
}
