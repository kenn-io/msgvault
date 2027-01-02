// Package query provides a reusable query layer for msgvault.
// It supports aggregation queries for TUI views and message retrieval for detail views.
// The package is designed with a backend-agnostic interface to support both
// SQLite (for flexibility) and Parquet (for performance) data sources.
package query

import (
	"maps"
	"time"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
)

// AggregateRow represents a single row in an aggregate view.
// Used for Senders, Recipients, Domains, Labels, and Time views.
type AggregateRow struct {
	Key             string // email, domain, label name, or time period
	Count           int64  // number of messages
	TotalSize       int64  // sum of size_estimate in bytes
	AttachmentSize  int64  // sum of attachment sizes in bytes
	AttachmentCount int64  // number of attachments
	TotalUnique     int64  // total unique keys (same for all rows, computed via COUNT(*) OVER())
}

// MessageSummary represents a message in list views.
// Contains enough information for display without fetching the full body.
type MessageSummary struct {
	IsDraft          bool                    `json:"is_draft,omitzero"`
	IsEdited         bool                    `json:"is_edited,omitzero"`
	Reactions        []store.MessageReaction `json:"reactions,omitempty"`
	ReplyToMessageID *int64                  `json:"reply_to_message_id,omitempty"`

	AttachmentNames   []string `json:"attachment_names,omitzero"`
	MatchSnippet      string   `json:"match_snippet,omitempty"`
	HiddenTextPresent bool     `json:"hidden_text_present"`
	// WebURL is derived by the daemon client for browser navigation.
	WebURL                       string     `json:"web_url,omitempty"`
	ID                           int64      `json:"id"`
	SourceID                     int64      `json:"source_id,omitzero"`
	SourceMessageID              string     `json:"source_message_id"`
	ConversationID               int64      `json:"conversation_id"`
	SourceConversationID         string     `json:"source_conversation_id"` // Gmail Thread ID
	Subject                      string     `json:"subject"`
	Snippet                      string     `json:"snippet"`
	FromEmail                    string     `json:"from_email"`
	FromName                     string     `json:"from_name"`
	FromPhone                    string     `json:"from_phone,omitempty"` // Phone number (for WhatsApp/chat sources)
	To                           []Address  `json:"to,omitempty"`
	Cc                           []Address  `json:"cc,omitempty"`
	Bcc                          []Address  `json:"bcc,omitempty"`
	SentAt                       time.Time  `json:"sent_at"`
	SizeEstimate                 int64      `json:"size_estimate"`
	HasAttachments               bool       `json:"has_attachments"`
	AttachmentCount              int        `json:"attachment_count"`
	Labels                       []string   `json:"labels"`
	DeletedAt                    *time.Time `json:"deleted_at,omitempty"`         // When message was deleted from server (nil if not deleted)
	MessageType                  string     `json:"message_type,omitempty"`       // e.g., "email", "whatsapp" — from messages.message_type
	ConversationTitle            string     `json:"conversation_title,omitempty"` // Group/chat name from conversations.title
	BodyText                     string     `json:"body_text,omitempty"`          // Full body text (only populated for timeline views)
	BodyContextSnippets          []string   `json:"-"`
	BodyContextSnippetsTruncated bool       `json:"-"`
}

// DeletionTarget preserves the source provenance of a message selected for
// remote deletion. SourceMessageID is unique only within SourceID.
type DeletionTarget struct {
	MessageID        int64  `json:"message_id"`
	SourceID         int64  `json:"source_id"`
	SourceType       string `json:"source_type"`
	SourceIdentifier string `json:"source_identifier"`
	SourceMessageID  string `json:"source_message_id"`
}

// MessageDetail represents a full message with body and attachments.
type MessageDetail struct {
	senderclass.Readout

	IsDraft   bool                    `json:"is_draft,omitzero"`
	IsEdited  bool                    `json:"is_edited,omitzero"`
	Reactions []store.MessageReaction `json:"reactions,omitempty"`

	ImportedRecords  []mailrecords.ImportedRecord `json:"imported_records,omitempty"`
	LinkedMessageIDs []int64                      `json:"linked_message_ids,omitempty"`
	RawVersions      []store.MessageRawVersion    `json:"raw_versions,omitempty"`

	SenderAuth        *senderauth.Verdict       `json:"sender_auth,omitempty"`
	ReplyToMessageID  *int64                    `json:"reply_to_message_id,omitempty"`
	RelatedMessageID  *int64                    `json:"related_message_id,omitempty"`
	ConversationTitle string                    `json:"conversation_title,omitempty"`
	ConversationType  string                    `json:"-"`
	Calendar          *store.CalendarProjection `json:"calendar,omitempty"`
	// WebURL is derived by the daemon client for browser navigation.
	WebURL               string     `json:"web_url,omitempty"`
	ID                   int64      `json:"id"`
	SourceID             int64      `json:"source_id,omitzero"`
	SourceMessageID      string     `json:"source_message_id"`
	RFC822MessageID      string     `json:"rfc822_message_id"`
	ConversationID       int64      `json:"conversation_id"`
	SourceConversationID string     `json:"source_conversation_id"` // Gmail Thread ID
	Subject              string     `json:"subject"`
	MessageType          string     `json:"message_type,omitempty"`
	Snippet              string     `json:"snippet"`
	SentAt               time.Time  `json:"sent_at"`
	ReceivedAt           *time.Time `json:"received_at,omitempty"`
	DeletedAt            *time.Time `json:"deleted_at,omitempty"` // When message was deleted from source (nil if not deleted)
	SizeEstimate         int64      `json:"size_estimate"`
	HasAttachments       bool       `json:"has_attachments"`
	IsFromMe             bool       `json:"is_from_me"`
	HiddenTextPresent    bool       `json:"hidden_text_present"`

	// Participants
	From []Address `json:"from"`
	To   []Address `json:"to"`
	Cc   []Address `json:"cc"`
	Bcc  []Address `json:"bcc"`

	// Content
	BodyText string `json:"body_text"`
	BodyHTML string `json:"body_html"`

	// Metadata
	Labels      []string         `json:"labels"`
	Attachments []AttachmentInfo `json:"attachments"`
}

// Address represents an email address with optional display name.
type Address struct {
	Email string `json:"Email"`
	Name  string `json:"Name"`
}

// AttachmentInfo represents attachment metadata.
type AttachmentInfo struct {
	MessageID   int64                         `json:"-"`
	Docbank     []ledger.DocbankAttachmentRef `json:"docbank,omitempty"`
	ID          int64
	SourceID    int64 `json:"-"`
	Filename    string
	MimeType    string
	Size        int64
	ContentHash string
	URL         string
	StoragePath string
}

// ViewType represents the type of aggregate view.
type ViewType int

// ViewNoStats suppresses optional aggregates in SearchFastWithStats. It is not
// an aggregate view and does not change the numeric values of existing views.
const ViewNoStats ViewType = -1

const (
	ViewSenders ViewType = iota
	ViewSenderNames
	ViewRecipients
	ViewRecipientNames
	ViewDomains
	ViewLabels
	ViewLists
	ViewTime

	// ViewTypeCount is the total number of view types. Must be last.
	ViewTypeCount
)

func (v ViewType) String() string {
	switch v {
	case ViewSenders:
		return "Senders"
	case ViewSenderNames:
		return "Sender Names"
	case ViewRecipients:
		return "Recipients"
	case ViewRecipientNames:
		return "Recipient Names"
	case ViewDomains:
		return "Domains"
	case ViewLabels:
		return "Labels"
	case ViewLists:
		return "Lists"
	case ViewTime:
		return "Time"
	default:
		return "Unknown"
	}
}

// TimeGranularity represents the time grouping level.
type TimeGranularity int

const (
	TimeYear TimeGranularity = iota
	TimeMonth
	TimeDay

	// TimeGranularityCount is the total number of time granularity options. Must be last.
	TimeGranularityCount
)

func (g TimeGranularity) String() string {
	switch g {
	case TimeYear:
		return "Year"
	case TimeMonth:
		return "Month"
	case TimeDay:
		return "Day"
	default:
		return "Unknown"
	}
}

// SortField represents the field to sort aggregates by.
type SortField int

const (
	SortByCount SortField = iota
	SortBySize
	SortByAttachmentSize
	SortByName
)

func (f SortField) String() string {
	switch f {
	case SortByCount:
		return "Count"
	case SortBySize:
		return "Size"
	case SortByAttachmentSize:
		return "Attachments"
	case SortByName:
		return "Name"
	default:
		return "Unknown"
	}
}

// SortDirection represents ascending or descending sort order.
type SortDirection int

const (
	SortDesc SortDirection = iota
	SortAsc
)

// MessageSortField represents the field to sort messages by.
type MessageSortField int

const (
	MessageSortByDate MessageSortField = iota
	MessageSortBySize
	MessageSortBySubject
)

// MessageFilter specifies which messages to retrieve.
type MessageFilter struct {
	includeCold bool // set only by lexical builders from search.Query

	AccountScopes []search.AccountScope // picker account selections; intersect with source filters

	// Filter by aggregate key
	Sender        string // filter by sender email
	SenderName    string // filter by sender display name (COALESCE(display_name, email))
	Recipient     string // filter by recipient email
	RecipientName string // filter by recipient display name (COALESCE(display_name, email))
	Domain        string // filter by sender domain
	Label         string // filter by label name
	ListID        string // filter by exact RFC 2919 List-Id (case-insensitive)
	MessageType   string // filter by messages.message_type

	// Filter by conversation (thread)
	ConversationID *int64 // filter by conversation/thread ID

	// EmptyValueTargets specifies which dimensions to filter for NULL/empty values.
	// When empty (default): empty filter strings mean "no filter" (return all).
	// When a ViewType is present in the map: that dimension filters for NULL/empty values,
	// enabling drilldown into empty-bucket aggregates (e.g., messages with no sender).
	// Multiple dimensions can be set when drilling from one empty bucket into another.
	EmptyValueTargets map[ViewType]bool

	// Time range
	TimeRange TimeRange

	// Account filter
	SourceID  *int64  // nil means all accounts
	SourceIDs []int64 // multi-source filter (collections); overrides SourceID

	// Date range
	After  *time.Time
	Before *time.Time

	// Content filter
	WithAttachmentsOnly   bool // only return messages with attachments
	HideDeletedFromSource bool // exclude messages where deleted_from_source_at IS NOT NULL

	// Pagination
	Pagination Pagination

	// Sorting
	Sorting MessageSorting
}

// Pagination specifies limit and offset for paginated queries.
type Pagination struct {
	Limit  int
	Offset int
}

// MessageSorting specifies how to sort message results.
type MessageSorting struct {
	Field     MessageSortField
	Direction SortDirection
}

// TimeRange groups time-related filter fields.
type TimeRange struct {
	Period      string // e.g., "2024", "2024-01", "2024-01-15"
	Granularity TimeGranularity
}

// MatchesEmpty returns true if the given ViewType is in EmptyValueTargets.
func (f *MessageFilter) MatchesEmpty(v ViewType) bool {
	return f.EmptyValueTargets != nil && f.EmptyValueTargets[v]
}

// SetEmptyTarget adds the given ViewType to EmptyValueTargets.
// Initializes the map if nil.
func (f *MessageFilter) SetEmptyTarget(v ViewType) {
	if f.EmptyValueTargets == nil {
		f.EmptyValueTargets = make(map[ViewType]bool)
	}
	f.EmptyValueTargets[v] = true
}

// HasEmptyTargets returns true if any empty targets are active (set to true).
func (f *MessageFilter) HasEmptyTargets() bool {
	for _, active := range f.EmptyValueTargets {
		if active {
			return true
		}
	}
	return false
}

// Clone returns a deep copy of the MessageFilter.
// This is necessary because EmptyValueTargets is a map, and a simple struct
// copy would share the underlying map between the original and copy.
func (f *MessageFilter) Clone() MessageFilter {
	clone := *f
	clone.AccountScopes = search.CloneAccountScopes(f.AccountScopes)
	if f.EmptyValueTargets != nil {
		clone.EmptyValueTargets = make(map[ViewType]bool, len(f.EmptyValueTargets))
		maps.Copy(clone.EmptyValueTargets, f.EmptyValueTargets)
	}
	if f.SourceIDs != nil {
		clone.SourceIDs = make([]int64, len(f.SourceIDs))
		copy(clone.SourceIDs, f.SourceIDs)
	}
	return clone
}

// AggregateOptions configures an aggregate query.
type AggregateOptions struct {
	AccountScopes []search.AccountScope

	// Account filter
	SourceID  *int64  // nil means all accounts
	SourceIDs []int64 // multi-source filter (collections)

	// Date range
	After  *time.Time
	Before *time.Time

	// Sorting
	SortField     SortField
	SortDirection SortDirection

	// Limit results (0 means default, typically 100)
	Limit int

	// Time-specific options
	TimeGranularity TimeGranularity

	// Filter options
	WithAttachmentsOnly   bool
	HideDeletedFromSource bool

	// Text search filter (filters aggregates to only include messages matching search)
	SearchQuery    string
	SearchLocation *time.Location
}

// DefaultAggregateOptions returns sensible defaults.
func DefaultAggregateOptions() AggregateOptions {
	return AggregateOptions{
		SortField:       SortByCount,
		SortDirection:   SortDesc,
		Limit:           100,
		TimeGranularity: TimeMonth,
	}
}

// AccountInfo represents a source account.
type AccountInfo struct {
	// VirtualAccounts lists the source's identity and unattributed children,
	// filled only by callers that load the catalog.
	VirtualAccounts []store.VirtualAccount `json:"virtual_accounts,omitempty"`

	ID          int64
	SourceType  string
	Identifier  string // email address
	DisplayName string
	// LastSyncAt is the source's most recent sync activity. Provider
	// messages newer than this may not be archived yet. Nil when the
	// source has never synced.
	LastSyncAt *time.Time `json:",omitzero"`
}

// StatsOptions configures a stats query.
type StatsOptions struct {
	Filter                *MessageFilter // complete message scope; nil preserves legacy top-level filtering
	SourceID              *int64         // nil means all accounts
	SourceIDs             []int64        // multi-source filter (collections)
	WithAttachmentsOnly   bool           // only count messages with attachments
	HideDeletedFromSource bool           // exclude messages where deleted_from_source_at IS NOT NULL
	SearchQuery           string         // when set, stats reflect only messages matching this search
	SearchLocation        *time.Location // zone for date-only before:/after: bounds in SearchQuery (nil defaults to UTC)
	SearchScope           bool           // include all message types when SearchQuery has no explicit message_type
	GroupBy               ViewType       // when set, search filters on this view's key columns instead of subject+sender
}
