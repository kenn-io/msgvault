package query

import (
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

// ExploreRequest is the canonical modality-neutral analytical request. The
// API layer validates the finite grouping/sort catalog before constructing it.
type ExploreRequest struct {
	// CollectScopeCounts requests the unpaged entry counts for a saved view.
	CollectScopeCounts func([]SavedViewScopeCount) `json:"-"`
	// PersonInteractionsOnly excludes owner-absent events and meetings from person timelines.
	PersonInteractionsOnly bool `json:"-"`
	// SentOnly excludes unsent messages before grouping for contact activity timelines.
	SentOnly     bool         `json:"-"`
	Context      Context      `json:"context"`
	Search       SearchSpec   `json:"search"`
	Grouping     []GroupSpec  `json:"grouping,omitempty"`
	Presentation Presentation `json:"presentation,omitempty"`
	Sort         []SortSpec   `json:"sort,omitempty"`
	Page         PageSpec     `json:"page"`
}

// IdentityDirection selects which exact address-header side an identity must match.
type IdentityDirection string

const (
	IdentityDirectionAny       IdentityDirection = "any"
	IdentityDirectionSender    IdentityDirection = "sender"
	IdentityDirectionRecipient IdentityDirection = "recipient"
)

// IdentityPredicate is a source-pinned, internal analytical filter resolved
// from confirmed account identities by the API layer.
type IdentityPredicate struct {
	SourceID       int64
	ParticipantIDs []int64
	// EmailIdentifier carries the confirmed address when it is email-shaped.
	// Non-empty, it switches recipient-row matching to the immutable
	// envelope snapshot (message_recipients.envelope_address, compared
	// case-insensitively like every email rule): participant merges repoint
	// recipient rows onto a survivor that may carry several aliases, so a
	// participant-only match would let one alias's filter select another
	// alias's mail. ParticipantIDs stay as the fallback for rows without a
	// snapshot (legacy ingests, direct chat senders). Empty means the
	// confirmed identifier has no envelope surface (phone, matrix, handle)
	// and matching uses ParticipantIDs alone, mirroring baked is_from_me
	// attribution.
	EmailIdentifier string
	// MatchNone represents a confirmed non-email identity that has not
	// appeared in message metadata yet. It is valid but must return an
	// empty result. Email identities never short-circuit this way: their
	// envelope snapshot can match even when no participant carries the
	// address any more.
	MatchNone bool
	Direction IdentityDirection
}

// Context narrows the archive before logical chat rows are aggregated.
type Context struct {
	InboxStates   []string              `json:"inbox_states,omitempty"`
	ReadStates    []string              `json:"read_states,omitempty"`
	AccountScopes []search.AccountScope `json:"account_scopes,omitempty"`

	// ConversationScope selects any listed source or conversation. Other
	// filters, including SourceIDs from a drill-down, narrow this union.
	ConversationScope search.ConversationScope `json:"conversation_scope,omitempty"`
	SourceIDs         []int64                  `json:"source_ids,omitempty"`
	ParticipantIDs    []int64                  `json:"participant_ids,omitempty"`
	Domains           []string                 `json:"domains,omitempty"`
	Identity          *IdentityPredicate       `json:"-"`
	// AdditionalParticipantGroups holds extra participant filters beyond the
	// primary ParticipantIDs group. Each inner slice is OR'd internally (any
	// member matches) but the groups themselves are AND'd together, and
	// AND'd with the primary ParticipantIDs group: an entry must involve at
	// least one participant from every group. This lets a drill-down narrow
	// an existing participant filter (A) by a second participant/group (B)
	// to A∩B instead of replacing A with B.
	AdditionalParticipantGroups [][]int64 `json:"additional_participant_groups,omitempty"`
	// AdditionalDomainGroups is the domain analogue of
	// AdditionalParticipantGroups: each inner slice is OR'd internally, the
	// groups are AND'd together and AND'd with the primary Domains group.
	AdditionalDomainGroups [][]string  `json:"additional_domain_groups,omitempty"`
	MessageTypes           []string    `json:"message_types,omitempty"`
	Kinds                  []EntryKind `json:"kinds,omitempty"`
	// MailingLists is an exact case-insensitive scalar membership group.
	// AdditionalMailingListGroups preserves repeated API filter conjunctions;
	// values within each group are OR'd, while groups are AND'd.
	MailingLists                []string       `json:"mailing_lists,omitempty"`
	AdditionalMailingListGroups [][]string     `json:"additional_mailing_list_groups,omitempty"`
	After                       *time.Time     `json:"after,omitempty"`
	Before                      *time.Time     `json:"before,omitempty"`
	Deletion                    DeletionFilter `json:"deletion,omitempty"`
	// Timezone is the viewer's IANA zone behind After and Before. When set,
	// all-day calendar events match those bounds by their own date.
	Timezone  string `json:"timezone,omitempty"`
	allDayIDs []int64
}

type DeletionFilter string

const (
	DeletionAny     DeletionFilter = ""
	DeletionActive  DeletionFilter = "active"
	DeletionDeleted DeletionFilter = "deleted"
)

type SearchMode string

const (
	// MaxExploreCandidateMessageIDs is the shared cross-engine transfer ceiling
	// for ranked search candidates projected by DuckDB.
	MaxExploreCandidateMessageIDs = store.MaxExploreCandidateMessageIDs

	SearchNone     SearchMode = ""
	SearchFullText SearchMode = "full_text"
	SearchSemantic SearchMode = "semantic"
	SearchHybrid   SearchMode = "hybrid"
)

// SearchSpec carries candidates and index provenance resolved by the
// authoritative lexical/vector backends. DuckDB projects those candidates
// into logical entry rows; it does not scan SQLite as a fallback.
type SearchSpec struct {
	Mode                SearchMode `json:"mode,omitempty"`
	Query               string     `json:"query,omitempty"`
	CandidateMessageIDs []int64    `json:"-"`
	// LexicalCandidateMessageIDs is the complete exact FTS membership for a
	// hybrid query. CandidateMessageIDs remains the bounded fused ranking pool.
	LexicalCandidateMessageIDs []int64 `json:"-"`
	LexicalIndexRevision       string  `json:"-"`
	VectorGeneration           *int64  `json:"-"`
	// CandidatePoolSaturated reports that the authoritative search backend
	// matched more messages than could be transferred into the analytical
	// engine. Consumers must not present counts over this set as exact.
	CandidatePoolSaturated bool `json:"-"`
}

type GroupSpec struct {
	Dimension string `json:"dimension"`
}

type Presentation string

const (
	PresentationDefault  Presentation = ""
	PresentationTable    Presentation = "table"
	PresentationTimeline Presentation = "timeline"
	PresentationFiles    Presentation = "files"
)

type SortSpec struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

type PageSpec struct {
	Limit  int `json:"limit,omitzero"`
	Offset int `json:"offset,omitzero"`
}

type EntryKind string

const (
	EntryEmail        EntryKind = "email"
	EntryConversation EntryKind = "conversation"
	EntryEvent        EntryKind = "event"
	EntryMeeting      EntryKind = "meeting"
	EntryItem         EntryKind = "item"
)

type MatchSummary struct {
	LexicalMatchCount *int64   `json:"lexical_match_count,omitzero" nullable:"false"`
	StrongestExcerpt  string   `json:"strongest_excerpt,omitempty"`
	SemanticScore     *float64 `json:"semantic_score,omitzero" nullable:"false"`
}

type SearchProvenance struct {
	LexicalIndexRevision string `json:"lexical_index_revision,omitempty"`
	VectorGeneration     *int64 `json:"vector_generation,omitzero" nullable:"false"`
}

// EntryRow is one logical archive row. Chat/text rows aggregate messages only
// after Context has been applied; other modalities retain durable item units.
type EntryRow struct {
	// The analytical cache doesn't have this message yet, so totals and selection actions leave it out.
	NotInCache                 bool         `json:"not_in_cache,omitzero"`
	IsDraft                    bool         `json:"is_draft,omitzero"`
	SenderParticipantID        *int64       `json:"sender_participant_id,omitzero" nullable:"false" doc:"Participant who sent the anchor message, when known."`
	SenderLabel                string       `json:"sender_label,omitempty"`
	InboxState                 string       `json:"inbox_state,omitempty" enum:"inbox,outside,unknown" doc:"Provider Inbox membership last observed by sync; missing observations are unknown."`
	ReadState                  string       `json:"read_state,omitempty" enum:"unread,read,unknown" doc:"Provider read status last observed by sync; separate from msgvault local read state."`
	Key                        string       `json:"key"`
	Kind                       EntryKind    `json:"kind"`
	AnchorMessageID            *int64       `json:"anchor_message_id,omitzero" nullable:"false"`
	ConversationID             *int64       `json:"conversation_id,omitzero" nullable:"false"`
	AllDayDate                 string       `json:"all_day_date,omitempty" doc:"Calendar start date (YYYY-MM-DD) for an all-day event."`
	OccurredAt                 time.Time    `json:"occurred_at"`
	Match                      MatchSummary `json:"match"`
	SourceID                   int64        `json:"source_id"`
	SourceType                 string       `json:"source_type"`
	SourceIdentifier           string       `json:"source_identifier"`
	MessageType                string       `json:"message_type"`
	ConversationType           string       `json:"conversation_type"`
	Title                      string       `json:"title"`
	Preview                    string       `json:"preview"`
	ParticipantIDs             []int64      `json:"participant_ids,omitempty"`
	ParticipantLabels          []string     `json:"participant_labels,omitempty"`
	MatchedSenderIdentities    []string     `json:"matched_sender_identities" nullable:"false"`
	MatchedRecipientIdentities []string     `json:"matched_recipient_identities" nullable:"false"`
	// StrongestMatchedMessageID is bounded internal semantic-ranking state.
	// It is never serialized and is nil for no-search and full-text rows.
	StrongestMatchedMessageID *int64 `json:"-"`
	MessageCount              int64  `json:"message_count"`
	HasAttachments            bool   `json:"has_attachments"`
	AttachmentCount           int64  `json:"attachment_count"`
	AttachmentSize            int64  `json:"attachment_size"`
	DeletedFromSource         bool   `json:"deleted_from_source"`
	// CounterpartParticipantID is the smallest participant ID on the entry
	// that is not the archive owner. Global owners use the same cluster-aware
	// canon as Relationships, and outbound entries additionally recognize the
	// message-relative sender cluster (see buildExploreSQL). It is nil when no
	// owner can be identified or every participant on the entry is the owner:
	// never guessed from participant_ids[0] alone.
	CounterpartParticipantID *int64 `json:"counterpart_participant_id,omitzero" nullable:"false"`
	// CounterpartLabel names CounterpartParticipantID with the label
	// participant_labels uses. It is empty when the counterpart is unknown.
	CounterpartLabel string `json:"counterpart_label,omitempty"`
}

type ExploreResponse struct {
	Rows             []EntryRow       `json:"rows"`
	TotalCount       int64            `json:"total_count"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}

// ExploreCoverageRequest selects the message-level population eligible for a
// semantic index. Coverage remains message-level because vector generations
// embed messages even when exploration later aggregates them into logical
// conversation rows.
type ExploreCoverageRequest struct {
	Context   Context `json:"context"`
	BatchSize int     `json:"batch_size,omitzero"`
}

// ExploreCoverageResult reports one full coverage scan: the set-wise
// eligible total and the committed cache revision the scan observed.
type ExploreCoverageResult struct {
	EligibleCount int64  `json:"eligible_count"`
	CacheRevision string `json:"cache_revision"`
}

type ExploreGroupRequest struct {
	Timezone  string         `json:"timezone,omitempty"`
	Explore   ExploreRequest `json:"explore"`
	Dimension string         `json:"dimension"`
	// GroupKey, when non-empty, restricts the response to the single group
	// whose rendered key equals it exactly — the same key ExploreGroupRow
	// reports for the dimension (canonical participant IDs and source IDs as
	// VARCHAR, domain strings, message types, year/month buckets). TotalCount
	// then reports the matched-row count (0 or 1), not the full group
	// population under the predicate.
	GroupKey string   `json:"group_key,omitempty"`
	Sort     SortSpec `json:"sort"`
	Page     PageSpec `json:"page"`
}

type ExploreGroupActivity struct {
	Bucket string `json:"bucket"`
	Count  int64  `json:"count"`
}

type ExploreGroupCoParticipant struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int64  `json:"count"`
}

type ExploreGroupOverview struct {
	FirstAt        time.Time                   `json:"first_at"`
	Activity       []ExploreGroupActivity      `json:"activity"`
	CoParticipants []ExploreGroupCoParticipant `json:"co_participants"`
}

type ExploreGroupRow struct {
	TotalItems     int64     `json:"total_items,omitempty,omitzero"`
	Key            string    `json:"key"`
	Label          string    `json:"label"`
	Count          int64     `json:"count"`
	EstimatedBytes int64     `json:"estimated_bytes"`
	LatestAt       time.Time `json:"latest_at"`
	// Level ranks a day row among the returned day rows; other dimensions omit it.
	Level identityindex.HeatLevel `json:"level,omitempty" enum:"NONE,FIRST_QUARTILE,SECOND_QUARTILE,THIRD_QUARTILE,FOURTH_QUARTILE"`
}

type ExploreGroupResponse struct {
	Overview         *ExploreGroupOverview `json:"overview,omitempty"`
	Rows             []ExploreGroupRow     `json:"rows"`
	TotalCount       int64                 `json:"total_count"`
	CacheRevision    string                `json:"cache_revision"`
	SearchProvenance SearchProvenance      `json:"search_provenance"`
}

type ExploreSelectionRequest struct {
	Explore                    ExploreRequest `json:"explore"`
	IncludedKeys               []string       `json:"included_keys,omitempty"`
	ExcludedKeys               []string       `json:"excluded_keys,omitempty"`
	IncludeDeletableMessageIDs bool           `json:"-"`
}

type ExploreSelectionStats struct {
	Count               int64            `json:"count"`
	EstimatedBytes      int64            `json:"estimated_bytes"`
	DeletableCount      int64            `json:"deletable_count"`
	FileCount           int64            `json:"file_count"`
	ExportableCount     int64            `json:"exportable_count"`
	OpenableCount       int64            `json:"openable_count"`
	CacheRevision       string           `json:"cache_revision"`
	SearchProvenance    SearchProvenance `json:"search_provenance"`
	DeletableMessageIDs []int64          `json:"-"`
	RawExportMessageID  *int64           `json:"-"`

	MixedDeletionAccounts string `json:"-"`
}

type ExploreFilesRequest struct {
	Explore ExploreRequest `json:"explore"`
	Page    PageSpec       `json:"page"`
}

type ExploreFileFact struct {
	ID               int64     `json:"id"`
	Key              string    `json:"key"`
	EntryKey         string    `json:"entry_key"`
	MessageID        int64     `json:"message_id"`
	ConversationID   int64     `json:"conversation_id"`
	OccurredAt       time.Time `json:"occurred_at"`
	SourceID         int64     `json:"source_id"`
	SourceIdentifier string    `json:"source_identifier"`
	Title            string    `json:"title"`
	Filename         string    `json:"filename"`
	MimeType         string    `json:"mime_type"`
	Size             int64     `json:"size"`
}

type ExploreFilesResponse struct {
	Files            []ExploreFileFact `json:"files"`
	TotalCount       int64             `json:"total_count"`
	CacheRevision    string            `json:"cache_revision"`
	SearchProvenance SearchProvenance  `json:"search_provenance"`
}

type ExploreMatchCountsRequest struct {
	Explore ExploreRequest `json:"explore"`
	RowKeys []string       `json:"row_keys"`
}

type ExploreMatchCountsResponse struct {
	Counts           map[string]int64 `json:"counts"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}
