package query

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

var (
	// ErrMessageBodySearchUnavailable means the backend cannot execute exact
	// body-only search without violating the no-body-scan contract.
	ErrMessageBodySearchUnavailable = errors.New("exact message body search is unavailable")
	// ErrMessageBodySearchIndexStale means the backend has an FTS index, but
	// its field layout is not the version required for exact body scoping.
	ErrMessageBodySearchIndexStale = errors.New("message body search index layout is stale")
	// ErrMessageBodySearchInvalidQuery means exact body search rejected a
	// bounded-work query limit before touching the index.
	ErrMessageBodySearchInvalidQuery = errors.New("invalid message body search query")
	// ErrSemanticSearchRefused means a semantic search cannot run with this
	// query or scope; repeating it unchanged fails the same way.
	ErrSemanticSearchRefused = errors.New("semantic search refused")
)

// Engine provides query operations for msgvault data.
// This interface can be implemented by different backends:
// - SQLiteEngine: Direct SQLite queries (flexible, moderate performance)
// - ParquetEngine: Arrow/Parquet queries (fast aggregates, read-only).
type Engine interface {
	// Aggregate performs grouping based on the provided ViewType (Sender, Domain, etc.)
	Aggregate(ctx context.Context, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error)

	// SubAggregate performs aggregation on a filtered subset of messages.
	// This is used for sub-grouping after drill-down, e.g., drilling into
	// "Sender: foo@example.com" and then sub-grouping by Recipients or Labels.
	// The filter specifies the parent context (sender, domain, etc.) and
	// groupBy specifies what dimension to aggregate by.
	SubAggregate(ctx context.Context, filter MessageFilter, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error)

	// Message queries
	ListMessages(ctx context.Context, filter MessageFilter) ([]MessageSummary, error)

	// GetMessage returns (nil, nil) if no message matches the ID in the current scope.
	// It returns a non-nil error for operational failures.
	GetMessage(ctx context.Context, id int64) (*MessageDetail, error)
	GetMessageBySourceID(ctx context.Context, sourceMessageID string, sourceIDs []int64) (*MessageDetail, error)
	GetAttachment(ctx context.Context, id int64) (*AttachmentInfo, error)

	// GetAttachmentsByHash returns every attachment matching the given content
	// hash in stable ID order. Multiple rows may refer to the same bytes while
	// retaining different filenames, MIME types, and legacy storage paths.
	GetAttachmentsByHash(ctx context.Context, contentHash string) ([]AttachmentInfo, error)

	// GetMessageRaw returns the decompressed raw MIME data for a message.
	// Returns nil, nil if no original MIME is stored for the given ID.
	GetMessageRaw(ctx context.Context, id int64) ([]byte, error)

	// GetMessageSummariesByIDs returns summary-level rows (no body, no
	// raw MIME) for the supplied IDs in the same order as ids. Missing
	// IDs are silently dropped — callers loop over IDs from a search
	// hit list and treat absent rows as "deleted/retired, skip". This
	// is the bulk hydration path search handlers should use to avoid
	// the per-hit GetMessage N+1 (body + recipients + labels +
	// attachments per message).
	GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]MessageSummary, error)

	// Search - full-text search using FTS5 (includes message body)
	Search(ctx context.Context, query *search.Query, limit, offset int) ([]MessageSummary, error)

	// SearchDeep runs body-aware search within a complete view filter.
	SearchDeep(ctx context.Context, query *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error)

	// SearchDeepWithStats returns deep-search messages, total count, and stats
	// from the same complete view filter.
	SearchDeepWithStats(ctx context.Context, query *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error)

	// SearchFast searches message metadata only (no body text).
	// This is much faster for large archives as it queries Parquet files directly.
	// Free text searches subject, snippet, and sender/recipient metadata
	// (case-insensitive).
	// The filter parameter allows contextual search within a drill-down.
	SearchFast(ctx context.Context, query *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error)

	// SearchFastCount returns the total count of messages matching a search query.
	// This is used for pagination UI to show "N of M results".
	SearchFastCount(ctx context.Context, query *search.Query, filter MessageFilter) (int64, error)

	// SearchFastWithStats performs a fast metadata search and returns paginated
	// results, total count, and aggregate stats in a single operation. The DuckDB
	// implementation materializes matching IDs into a temp table with one Parquet
	// scan, then reuses it for count, pagination, and stats — replacing 3-4
	// separate scans with one.
	//
	// queryStr is the raw search string (needed for stats; search.Query doesn't store it).
	// statsGroupBy controls which view's key columns are used for stats search filtering.
	// ViewNoStats omits aggregates; limit=0 returns the count without a page.
	SearchFastWithStats(ctx context.Context, query *search.Query, queryStr string,
		filter MessageFilter, statsGroupBy ViewType, limit, offset int) (*SearchFastResult, error)

	// GetDeletionTargetsByFilter returns deletion candidates without losing
	// their source provenance.
	GetDeletionTargetsByFilter(ctx context.Context, filter MessageFilter) ([]DeletionTarget, error)

	// SearchByDomains returns messages where any participant (from, to, cc, or bcc)
	// belongs to one of the given domains. Non-empty sourceIDs limit results to those accounts.
	// HasMore reports whether another page follows the returned messages.
	SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (DomainSearchResult, error)

	// Account queries
	ListAccounts(ctx context.Context) ([]AccountInfo, error)

	// Stats
	GetTotalStats(ctx context.Context, opts StatsOptions) (*TotalStats, error)

	// Close releases any resources held by the engine.
	Close() error
}

// VirtualAccountLister reads the virtual account catalog: per source, its
// confirmed identities and its unattributed rows, with live counts.
type VirtualAccountLister interface {
	ListVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error)
}

// DeletionSearchMode selects the search predicate used while resolving an
// exact, source-bound deletion target set.
type DeletionSearchMode string

const (
	DeletionSearchFast      DeletionSearchMode = "fast"
	DeletionSearchDeep      DeletionSearchMode = "deep"
	DeletionSearchAggregate DeletionSearchMode = "aggregate"
)

// MaxDeletionTargetSearchResults is the largest permitted bounded search
// result set. Callers use the extra row as an overflow sentinel for the
// 100,000-match staging limit.
const MaxDeletionTargetSearchResults = 100_001

// DeletionTargetSearchResolver resolves a filtered search and source deletion
// eligibility in one backend query. Keeping this capability separate from
// Engine lets callers fail closed when a backend cannot provide a stable
// all-match snapshot.
type DeletionTargetSearchResolver interface {
	GetDeletionTargetsBySearch(
		ctx context.Context,
		searchQuery *search.Query,
		filter MessageFilter,
		mode DeletionSearchMode,
	) ([]DeletionTarget, error)
}

// BoundedDeletionTargetSearchResolver resolves at most maxResults exact
// search matches for one-shot staging and reports the count before eligibility
// filtering. The existing unbounded resolver stays
// available to callers such as the TUI that intentionally stage every match.
type BoundedDeletionTargetSearchResolver interface {
	GetDeletionTargetsBySearchBounded(
		ctx context.Context,
		searchQuery *search.Query,
		filter MessageFilter,
		mode DeletionSearchMode,
		maxResults int,
	) ([]DeletionTarget, int, error)
}

// DeletionTargetAggregateSearchResolver resolves the exact message population
// that contributed to one displayed aggregate row.
type DeletionTargetAggregateSearchResolver interface {
	GetDeletionTargetsByAggregateSearch(
		ctx context.Context,
		searchQuery string,
		filter MessageFilter,
		groupBy ViewType,
		key string,
	) ([]DeletionTarget, error)
}

// SemanticMessageSearcher is an optional engine capability for ranked
// natural-language message search. It stays separate from Engine so local and
// test engines that do not have a configured vector backend keep working.
type SemanticMessageSearcher interface {
	SearchSemanticMessages(ctx context.Context, request SemanticMessageSearchRequest) (*SemanticMessageSearchResult, error)
}

// SemanticMessageSearchSupportsFilter reports whether semantic message search
// can preserve every structured scope in filter.
func SemanticMessageSearchSupportsFilter(filter MessageFilter) bool {
	return filter.SourceIDs == nil &&
		filter.SenderName == "" &&
		filter.RecipientName == "" &&
		filter.ListID == "" &&
		!filter.HasEmptyTargets()
}

// SemanticMessageSearchRequest carries the current TUI scope into hybrid
// search. Filter retains the exact source ID and every representable
// drill-down, date, message-type, and attachment constraint.
type SemanticMessageSearchRequest struct {
	Query  string
	Filter MessageFilter
	Limit  int
	Offset int
}

// SemanticMessageSearchResult preserves ranking order and reports whether the
// bounded vector ranking window contains another page.
type SemanticMessageSearchResult struct {
	Messages []MessageSummary
	HasMore  bool
}

// EntryExplorer lists message and conversation rows. Auto mode may serve
// live SQLite rows during or after a full analytical cache rebuild.
type EntryExplorer interface {
	Explore(ctx context.Context, request ExploreRequest) (*ExploreResponse, error)
}

// Explorer adds operations that require the committed analytical cache.
type Explorer interface {
	EntryExplorer
	ExploreCoverage(ctx context.Context, request ExploreCoverageRequest, visit func(messageIDs []int64) error) (*ExploreCoverageResult, error)
	ExploreGroups(ctx context.Context, request ExploreGroupRequest) (*ExploreGroupResponse, error)
	ExploreSelectionStats(ctx context.Context, request ExploreSelectionRequest) (*ExploreSelectionStats, error)
	ExploreFiles(ctx context.Context, request ExploreFilesRequest) (*ExploreFilesResponse, error)
	ExploreMatchCounts(ctx context.Context, request ExploreMatchCountsRequest) (*ExploreMatchCountsResponse, error)
}

// FileSearcher is separate from Engine so Files can only be backed by the
// committed analytical cache; transactional engines never become a fallback.
type FileSearcher interface {
	SearchFiles(ctx context.Context, request FileSearchRequest) (*FileSearchResponse, error)
}

// FileGrouper is separate from Explorer so grouped Files cannot silently fall
// back to message-level analytical groups.
type FileGrouper interface {
	GroupFiles(ctx context.Context, request FileGroupRequest) (*ExploreGroupResponse, error)
}

// PeopleAnalyzer is separate from Engine so identity analytics can only be
// served from a committed canonical cache snapshot.
type PeopleAnalyzer interface {
	SearchPeople(ctx context.Context, request PersonSearchRequest) (*PersonSearchResponse, error)
	GetPerson(ctx context.Context, id int64, analyticalContext Context, clusterMemberIDs []int64) (*PersonSummary, error)
	GetPersonSummary(ctx context.Context, id int64, explore ExploreRequest, clusterMemberIDs []int64) (*PersonSearchResponse, error)
	SearchDomains(ctx context.Context, request DomainSearchRequest) (*DomainSearchResponse, error)
	GetDomain(ctx context.Context, domain string, analyticalContext Context) (*DomainSummary, error)
	GetDomainSummary(ctx context.Context, domain string, explore ExploreRequest) (*DomainSearchResponse, error)
}

// PeopleInboxAnalyzer is separate from Engine so participant inbox rollups
// can only be served from the committed canonical relationship cache.
type PeopleInboxAnalyzer interface {
	ListPersonInboxes(ctx context.Context, request PersonInboxRequest) (*PersonInboxResponse, error)
	ResolveCanonicalParticipant(ctx context.Context, participantID int64) (int64, error)
}

// MessageBodySearcher is an optional capability for exact full-text search of
// message bodies. It is deliberately separate from Engine so generic Search
// retains its composite subject/body/participant semantics.
type MessageBodySearcher interface {
	SearchMessageBodies(ctx context.Context, query *search.Query, limit, offset int) (*SearchFastResult, error)
}

// DomainSearchResult is one page of SearchByDomains matches. HasMore reports
// whether a match remains beyond the page.
type DomainSearchResult struct {
	Messages []MessageSummary
	HasMore  bool
}

// SearchHint suggests a retry when a search returns no matches.
type SearchHint struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RetryWith struct {
		Query string `json:"query"`
	} `json:"retry_with"`
}

// SearchFastResult carries messages and index status, with optional totals and aggregate stats.
type SearchFastResult struct {
	Conversations []ConversationHit
	HasMore       bool
	IndexState    string
	Messages      []MessageSummary
	TotalCount    int64
	Stats         *TotalStats
	Hints         []SearchHint
}

// TotalStats provides overall database statistics.
//
// MessageCount is the total count over the filtered population and, unless
// HideDeletedFromSource is set, includes messages deleted from their source
// account (the archive retains them). ActiveMessageCount and
// SourceDeletedMessageCount break MessageCount into its two populations so
// callers can label a total instead of silently picking one semantic.
type TotalStats struct {
	MessageCount              int64
	ActiveMessageCount        int64
	SourceDeletedMessageCount int64
	TotalSize                 int64
	AttachmentCount           int64
	AttachmentSize            int64
	LabelCount                int64
	AccountCount              int64
}
