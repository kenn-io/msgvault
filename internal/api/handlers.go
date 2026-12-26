package api

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/inlinecache"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	msgexport "go.kenn.io/msgvault/internal/export"
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/readonly"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/chunkmatch"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/verification"
	"golang.org/x/oauth2"
)

const textViewConversationsValue = "conversations"

// maxPageSize is the hard upper bound for any paginated endpoint.
const maxPageSize = 500

// StatsResponse represents the archive statistics.
//
// TotalMessages counts active messages only (present in the source account);
// it retains this pre-existing semantic for backward compatibility. The
// archive is the system of record and also retains messages deleted from the
// source, so the canonical archived total is ActiveMessages +
// SourceDeletedMessages. Clients should prefer the explicit fields when
// presenting a total.
type StatsResponse struct {
	TotalMessages         int64             `json:"total_messages"`
	ActiveMessages        int64             `json:"active_messages"`
	SourceDeletedMessages int64             `json:"source_deleted_messages"`
	TotalThreads          int64             `json:"total_threads"`
	TotalAccounts         int64             `json:"total_accounts"`
	TotalLabels           int64             `json:"total_labels"`
	TotalAttach           int64             `json:"total_attachments"`
	DatabaseSize          *int64            `json:"database_size_bytes,omitempty" nullable:"false"`
	VectorSearch          *vector.StatsView `json:"vector_search,omitzero" nullable:"false"`
	VectorStatus          string            `json:"vector_status,omitempty"`
	// VectorTextStatus reports the TEXT vector lane specifically. A
	// multimodal-only daemon is vector-"ready" without serving semantic
	// message search, so text-tool registration must consult this field,
	// not the shared subsystem status.
	VectorTextStatus string `json:"vector_text_status,omitempty"`
	// VectorTextMessageTypes reports the configured message-type scope of the
	// text vector index. An empty list means the index is not restricted by
	// message type.
	VectorTextMessageTypes []string `json:"vector_text_message_types,omitempty"`
	// VectorVisualStatus reports the multimodal lane the same way, so a
	// one-time capability probe during asynchronous init can distinguish
	// "still initializing" from "not configured" instead of permanently
	// omitting the visual tool after a transient 503.
	VectorVisualStatus string `json:"vector_visual_status,omitempty"`
	// Stale reports that the archive counts come from an earlier snapshot
	// because a fresh count did not finish in time; AsOf says when that
	// snapshot was taken.
	Stale bool      `json:"stale,omitempty"`
	AsOf  time.Time `json:"as_of,omitzero"`
	// VectorStatsUnavailable reports that vector statistics did not answer
	// within their deadline; vector_search is then partial or absent.
	VectorStatsUnavailable bool `json:"vector_stats_unavailable,omitempty"`
}

// Stats latency bounds: how long a request waits for fresh archive counts
// before serving the previous snapshot, and how long vector statistics may
// take before the response omits them.
const (
	statsSnapshotWait  = 2 * time.Second
	vectorStatsTimeout = 3 * time.Second
)

// APIMessage is an alias for store.APIMessage — single source of truth for
// the message DTO shared between the store and API layers.
type APIMessage = store.APIMessage

// APIAttachment is an alias for store.APIAttachment.
type APIAttachment = store.APIAttachment

// AccountInfo represents an account in list responses.
type AccountInfo struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name,omitempty"`
	LastSyncAt  string `json:"last_sync_at,omitempty"`
	NextSyncAt  string `json:"next_sync_at,omitempty"`
	Schedule    string `json:"schedule,omitempty"`
	Enabled     bool   `json:"enabled"`
}

// SourceStatusResponse represents source sync status for all matching sources.
type SourceStatusResponse struct {
	Sources []SourceStatus `json:"sources"`
}

// SourceStatus represents one source and its read-only sync status.
type SourceStatus struct {
	ID                    int64          `json:"id"`
	SourceType            string         `json:"source_type"`
	Identifier            string         `json:"identifier"`
	DisplayName           *string        `json:"display_name"`
	Retired               bool           `json:"retired,omitzero" doc:"This source was merged into another source."`
	LastSyncAt            *string        `json:"last_sync_at"`
	UpdatedAt             string         `json:"updated_at"`
	ActiveSync            *SyncRunStatus `json:"active_sync"`
	LatestSync            *SyncRunStatus `json:"latest_sync"`
	LastSuccessfulSync    *SyncRunStatus `json:"last_successful_sync"`
	CanSync               bool           `json:"can_sync"`
	SyncUnavailableReason string         `json:"sync_unavailable_reason,omitempty"`
	SyncUnavailableHint   string         `json:"sync_unavailable_hint,omitempty"`
	Scheduled             bool           `json:"scheduled"`
	Schedule              string         `json:"schedule,omitempty"`
	NextSyncAt            *string        `json:"next_sync_at"`
	SchedulerLastError    string         `json:"scheduler_last_error,omitempty"`
	// SchedulerQueued reports a scheduled run waiting for another job to
	// finish; SchedulerQueuedAt gives when the wait began.
	// SchedulerPending reports a follow-up run requested while one executes;
	// SchedulerStartedAt when the executing run began.
	SchedulerQueuedAt  *string `json:"scheduler_queued_at,omitempty"`
	SchedulerQueued    bool    `json:"scheduler_queued,omitempty"`
	SchedulerPending   bool    `json:"scheduler_pending,omitempty"`
	SchedulerStartedAt *string `json:"scheduler_started_at,omitempty"`
	// ConsecutiveFailures counts the source's sync attempts that failed in a
	// row. It is set, with FailingSince, only once the source counts as
	// failing, which takes several failures in a row.
	ConsecutiveFailures int     `json:"consecutive_failures,omitzero"`
	FailingSince        *string `json:"failing_since,omitempty"`
	// NeedsSignIn reports a Gmail source whose latest sync failed because its
	// Google sign-in expired, was revoked, or is missing.
	NeedsSignIn bool `json:"needs_sign_in,omitzero"`
	// Unresolved summarizes the messages a source's syncs or imports
	// left out until a later run brings them in.
	Unresolved *UnresolvedSummary `json:"unresolved,omitempty"`
}

// UnresolvedSummary counts a source's unresolved messages by cause.
type UnresolvedSummary struct {
	Total           int64             `json:"total"`
	Groups          []UnresolvedGroup `json:"groups"`
	AttachmentsDir  string            `json:"attachments_dir,omitempty"`
	RemoteImagesOff bool              `json:"remote_images_off,omitempty"`
	// FromImports, FromPst, and FromSyncs say whether the remaining failures
	// came from MBOX, EML, or Maildir imports, which a re-import retries; from
	// PST imports, which a re-import settles only when it starts over and skips
	// no folders; or from syncs.
	FromImports bool `json:"from_imports,omitempty"`
	FromPst     bool `json:"from_pst,omitempty"`
	FromSyncs   bool `json:"from_syncs,omitempty"`
	// ImportsNeedAttachments says some import failures miss attachments or
	// images, which a re-import saves only with attachment storage on.
	ImportsNeedAttachments bool `json:"imports_need_attachments,omitempty"`
}

// UnresolvedGroup counts unresolved messages with one cause, with up to three examples.
type UnresolvedGroup struct {
	Cause    string   `json:"cause"`
	Count    int64    `json:"count"`
	Examples []string `json:"examples"`
}

// SyncRunStatus represents the API-visible details for a sync run.
type SyncRunStatus struct {
	ID                int64               `json:"id"`
	SourceID          int64               `json:"source_id"`
	StartedAt         string              `json:"started_at"`
	CompletedAt       *string             `json:"completed_at"`
	Status            string              `json:"status"`
	MessagesProcessed int64               `json:"messages_processed"`
	MessagesAdded     int64               `json:"messages_added"`
	MessagesUpdated   int64               `json:"messages_updated"`
	ErrorsCount       int64               `json:"errors_count"`
	ErrorMessage      *string             `json:"error_message"`
	SkippedCount      int64               `json:"skipped_count,omitzero"`
	ItemErrors        []SyncRunItemStatus `json:"item_errors,omitempty"`
}

// SyncRunItemStatus represents one recent per-item sync error.
type SyncRunItemStatus struct {
	SourceMessageID string `json:"source_message_id"`
	Phase           string `json:"phase"`
	ErrorKind       string `json:"error_kind"`
	ErrorMessage    string `json:"error_message"`
	CreatedAt       string `json:"created_at"`
}

// SchedulerStatusResponse represents scheduler status.
type SchedulerStatusResponse struct {
	Running  bool            `json:"running"`
	Accounts []AccountStatus `json:"accounts"`
}

// ErrorResponse represents an API error.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

// VectorHealth reports the vector subsystem state in health responses so
// daemon status is visible while background init runs (or after it fails).
type VectorHealth struct {
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
	TextEnabled   *bool  `json:"text_enabled,omitzero" nullable:"false"`
	VisualEnabled *bool  `json:"visual_enabled,omitzero" nullable:"false"`
}

// OperationHealth reports the archive operation currently holding the
// daemon's operation gate. Public health only reports Busy; authenticated
// health may include Label and StartedAt.
type OperationHealth struct {
	Busy      bool       `json:"busy"`
	Label     string     `json:"label,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
}

// Analytics engine modes reported by /health. The daemon can transition from
// its startup engine when background cache initialization completes, so this
// reflects the engine that aggregate endpoints use now.
// AnalyticsModeSQLFallback distinguishes live SQL forced by a missing or
// unusable cache from live SQL chosen deliberately (engine = "sql",
// PostgreSQL backends).
const (
	AnalyticsModeDuckDB      = "duckdb"
	AnalyticsModeSQL         = "sql"
	AnalyticsModeSQLFallback = "sql-fallback"
	AnalyticsModePostgres    = "postgres"
	// AnalyticsModeInitializing reports that a required DuckDB cache is being
	// built or opened in the background. Analytics routes remain unavailable
	// until the initializer installs the engine.
	AnalyticsModeInitializing = "initializing"
)

const (
	maxHybridMatches      = 5
	hybridMatchSnippetLen = 300
)

type HealthResponse struct {
	Status    string           `json:"status"`
	Vector    *VectorHealth    `json:"vector,omitzero" nullable:"false"`
	Operation *OperationHealth `json:"operation,omitzero" nullable:"false"`
	// AnalyticsEngine is the current analytics mode (one of the AnalyticsMode
	// constants). It can change when background cache initialization installs a
	// new engine. Empty when the server was built without one (tests, embedded
	// uses).
	AnalyticsEngine string `json:"analytics_engine,omitempty"`
	// APISchemaVersion reports the daemon's APISchemaVersion on authenticated
	// /api/v1/health so remote CLI clients can refuse a major-version mismatch
	// before issuing commands. Omitted on the public unauthenticated /health.
	APISchemaVersion string `json:"api_schema_version,omitempty"`
	// FailingSources lists scheduled sources whose last syncs all failed, with
	// the last error. Only full API-key callers on /api/v1/health receive it;
	// everyone else sees status "degraded" without source identifiers.
	FailingSources []FailingSourceHealth `json:"failing_sources,omitempty"`
	// AttentionSources lists active sources that cannot be scheduled and need
	// operator action (such as re-anchoring or marking history-only). Only full
	// API-key callers on /api/v1/health receive it; everyone else sees status
	// "needs_attention" (or "degraded" when another source is failing) without
	// source identifiers.
	AttentionSources []AttentionSourceHealth `json:"attention_sources,omitempty"`
}

// FailingSourceHealth is one source that has failed its recent syncs in a row.
type FailingSourceHealth struct {
	SourceType          string     `json:"source_type"`
	Identifier          string     `json:"identifier"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	FailingSince        time.Time  `json:"failing_since"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	LastError           string     `json:"last_error"`
}

// AttentionSourceHealth is one active source that cannot be scheduled and
// requires operator action.
type AttentionSourceHealth struct {
	SourceID            int64      `json:"source_id"`
	SourceType          string     `json:"source_type"`
	Identifier          string     `json:"identifier"`
	Reason              string     `json:"reason"`
	Hint                string     `json:"hint,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures,omitzero"`
	FailingSince        *time.Time `json:"failing_since,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
}

type MessageListResponse struct {
	Total    int64            `json:"total"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
	Messages []MessageSummary `json:"messages"`
}

type AccountListResponse struct {
	Accounts []AccountInfo `json:"accounts"`
}

type StatusMessageResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// TriggerSyncResponse is the 202 body of the sync trigger route, published in
// OpenAPI so generated clients expose Disposition. Disposition says what a
// generic-source trigger did: "started", "pending" (one follow-up run recorded
// behind the active run) or "coalesced" (merged into a run that is still
// waiting to start or a follow-up already pending; no additional run). It is
// optional by design: the account sync path keeps its {status, message} body
// and omits it.
type TriggerSyncResponse struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	Disposition string `json:"disposition,omitempty"`
}

type FilteredMessagesResponse struct {
	IndexState       string           `json:"index_state,omitempty"`
	Count            int              `json:"count"`
	HasMore          bool             `json:"has_more"`
	Offset           int              `json:"offset"`
	Limit            int              `json:"limit"`
	Messages         []MessageSummary `json:"messages"`
	AppliedSourceIDs []int64          `json:"applied_source_ids,omitempty"`
}

type GmailIDsResponse struct {
	GmailIDs         []string               `json:"gmail_ids"`
	Targets          []query.DeletionTarget `json:"targets,omitempty"`
	SearchQuery      string                 `json:"search_query,omitempty"`
	SearchMode       string                 `json:"search_mode,omitempty"`
	MatchedCount     *int64                 `json:"matched_count,omitempty"`
	AppliedSourceIDs []int64                `json:"applied_source_ids,omitempty"`
}

// ConversationHit keeps all message-level fields on the same representative.
type ConversationHit struct {
	Message      query.MessageSummary `json:"message"`
	NewestAt     time.Time            `json:"newest_at"`
	MessageCount int64                `json:"message_count"`
	Participants []string             `json:"participants"`
}

type DeepSearchResponse struct {
	Conversations []ConversationHit   `json:"conversations,omitzero"`
	Warnings      []string            `json:"warnings,omitempty"`
	IndexState    string              `json:"index_state,omitempty"`
	Query         string              `json:"query"`
	Scope         string              `json:"scope,omitempty"`
	Messages      []MessageSummary    `json:"messages"`
	BodyContexts  []BodySearchContext `json:"body_contexts,omitempty"`
	Count         int                 `json:"count"`
	TotalCount    int64               `json:"total_count"`
	Stats         *TotalStatsResponse `json:"stats,omitzero" nullable:"false"`
	HasMore       bool                `json:"has_more"`
	Offset        int                 `json:"offset"`
	Limit         int                 `json:"limit"`
}

// BodySearchContext carries exact body-match excerpts separately from the
// stable MessageSummary schema used across existing client surfaces.
type BodySearchContext struct {
	MessageID       int64    `json:"message_id"`
	ContextSnippets []string `json:"context_snippets,omitempty"`
	// ContextSnippetsTruncated reports contexts omitted by response or work caps.
	ContextSnippetsTruncated bool `json:"context_snippets_truncated,omitzero"`
}

// MessageRecipients keeps display names separate from addresses.
type MessageRecipients struct {
	To  []query.Address `json:"to,omitempty"`
	Cc  []query.Address `json:"cc,omitempty"`
	Bcc []query.Address `json:"bcc,omitempty"`
}

// MessageSummary represents a message in list responses.
type MessageSummary struct {
	AttachmentNames  []string                `json:"attachment_names,omitzero"`
	IsDraft          bool                    `json:"is_draft,omitzero"`
	IsEdited         bool                    `json:"is_edited,omitzero"`
	Reactions        []store.MessageReaction `json:"reactions,omitempty"`
	ReplyToMessageID *int64                  `json:"reply_to_message_id,omitempty"`

	Recipients *MessageRecipients `json:"recipients,omitempty" doc:"Recipient names and addresses from query engine responses for GET /messages/filter, /messages/{id}, /search/domains, /search/fast, and /search/deep."`

	ID                int64    `json:"id"`
	SourceID          int64    `json:"source_id,omitzero"`
	SourceMessageID   string   `json:"source_message_id,omitempty"`
	ConversationID    int64    `json:"conversation_id,omitzero"`
	Subject           string   `json:"subject"`
	MessageType       string   `json:"message_type,omitempty"`
	From              string   `json:"from"`
	FromEmail         string   `json:"from_email,omitempty"`
	FromName          string   `json:"from_name,omitempty"`
	FromPhone         string   `json:"from_phone,omitempty"`
	To                []string `json:"to"`
	Cc                []string `json:"cc,omitempty"`
	Bcc               []string `json:"bcc,omitempty"`
	SentAt            string   `json:"sent_at"`
	DeletedAt         string   `json:"deleted_at,omitempty"`
	Snippet           string   `json:"snippet"`
	Labels            []string `json:"labels"`
	HasAttach         bool     `json:"has_attachments"`
	AttachmentCount   *int     `json:"attachment_count,omitzero" nullable:"false"`
	HiddenTextPresent bool     `json:"hidden_text_present"`
	SizeBytes         int64    `json:"size_bytes"`
}

// MessageDetail represents a full message response.
type MessageDetail struct {
	MessageSummary
	senderclass.Readout

	SourceConversationID string `json:"source_conversation_id,omitempty"`

	ImportedRecords  []mailrecords.ImportedRecord `json:"imported_records,omitempty" doc:"Explicit transactional claims supplied with an imported message"`
	LinkedMessageIDs []int64                      `json:"linked_message_ids,omitempty" doc:"Visible messages explicitly linked from either side of an import"`
	RawVersions      []store.MessageRawVersion    `json:"raw_versions,omitempty" doc:"Earlier raw payloads replaced by later writes, oldest first"`

	FromParticipantID int64                     `json:"from_participant_id,omitzero" doc:"Sender participant ID, populated for conversation windows."`
	ToParticipants    []ConversationParticipant `json:"to_participants,omitempty" doc:"Recipient participants, populated for conversation windows."`

	RelatedMessageID  *int64                    `json:"related_message_id,omitempty"`
	ConversationTitle string                    `json:"conversation_title,omitempty" doc:"Conversation title, when available."`
	TabTitle          string                    `json:"tab_title" doc:"Title suitable for a browser tab; empty when unavailable."`
	SenderAuth        *senderauth.Verdict       `json:"sender_auth,omitempty"`
	Calendar          *store.CalendarProjection `json:"calendar,omitempty" doc:"Calendar state for calendar events: status, sequence, start, end, all-day, time zone, and iCal UID. A field is null when the stored event does not carry it; calendar sync does not store a sequence of 0."`

	Body     string  `json:"body"`
	BodyText *string `json:"body_text,omitzero" nullable:"false" doc:"Stored plain-text body of a single message, which can be generated from HTML and is empty when no plain text is stored; conversation windows leave it unset. Older servers omit this field; body keeps its HTML fallback."`
	BodyHTML string  `json:"body_html,omitempty"`
	IsFromMe bool    `json:"is_from_me,omitzero"`
	// BodyOmitted marks a conversation-window message whose body was left
	// out to keep the response within the cumulative inline-body budget.
	// The snippet is still present; fetch the full body via
	// GET /api/v1/messages/{id}.
	BodyOmitted bool             `json:"body_omitted,omitzero"`
	Attachments []AttachmentInfo `json:"attachments"`
}

// AttachmentInfo represents attachment metadata in API responses.
type AttachmentInfo struct {
	Docbank     []store.DocbankAttachmentRef `json:"docbank,omitempty"`
	ID          int64                        `json:"id"`
	Filename    string                       `json:"filename"`
	MimeType    string                       `json:"mime_type"`
	Size        int64                        `json:"size_bytes"`
	ContentHash string                       `json:"content_hash,omitempty"`
	URL         string                       `json:"url,omitempty"`
}

func attachmentInfoFromStore(att store.APIAttachment) AttachmentInfo {
	return AttachmentInfo{
		ID:          att.ID,
		Filename:    att.Filename,
		MimeType:    att.MimeType,
		Size:        att.Size,
		ContentHash: att.ContentHash,
		Docbank:     att.Docbank,
		URL:         att.URL,
	}
}

const (
	searchModeFTS    = "fts"
	searchModeVector = "vector"
	searchModeAuto   = "auto"
)

// SearchResult represents search results.
type SearchResult struct {
	Warnings       []string         `json:"warnings,omitempty"`
	IndexState     string           `json:"index_state,omitempty"`
	Mode           string           `json:"mode,omitempty"`
	FallbackReason string           `json:"fallback_reason,omitempty"`
	Query          string           `json:"query"`
	Total          int64            `json:"total"`
	Page           int              `json:"page"`
	PageSize       int              `json:"page_size"`
	Messages       []MessageSummary `json:"messages"`
}

// hybridSearchResponse represents results from vector or hybrid search.
// PoolSaturated is always emitted so clients can read "pool not
// saturated" as a positive signal rather than an absent field.
type hybridSearchResponse struct {
	Query                 string                  `json:"query"`
	Mode                  string                  `json:"mode"`
	Returned              int                     `json:"returned"`
	PoolSaturated         bool                    `json:"pool_saturated"`
	Accelerator           string                  `json:"accelerator,omitempty"`
	HasMore               bool                    `json:"has_more"`
	RankingLimitReached   int                     `json:"ranking_limit_reached,omitzero"`
	CandidateLimitReached int                     `json:"candidate_limit_reached,omitzero"`
	Generation            hybridGenerationSummary `json:"generation"`
	TookMS                int64                   `json:"took_ms"`
	Timings               hybridSearchTimings     `json:"timings"`
	ScopeLabel            string                  `json:"scope_label,omitempty"`
	ScopeSourceCount      int                     `json:"scope_source_count,omitzero"`
	Results               []hybridSearchItem      `json:"results"`
	Warnings              []string                `json:"warnings,omitempty"`
}

type hybridSearchTimings struct {
	QueryEmbeddingMS int64 `json:"query_embedding_ms"`
	RetrievalMS      int64 `json:"retrieval_ms"`
	HydrationMS      int64 `json:"hydration_ms"`
}

type similarSearchResponse struct {
	SeedMessageID int64                   `json:"seed_message_id"`
	Returned      int                     `json:"returned"`
	Accelerator   string                  `json:"accelerator,omitempty"`
	Generation    hybridGenerationSummary `json:"generation"`
	TookMS        int64                   `json:"took_ms"`
	Timings       similarSearchTimings    `json:"timings"`
	Messages      []MessageSummary        `json:"messages"`
}

type similarSearchTimings struct {
	SeedLookupMS int64 `json:"seed_lookup_ms"`
	RetrievalMS  int64 `json:"retrieval_ms"`
	HydrationMS  int64 `json:"hydration_ms"`
}

// generationSummary describes the active vector-index generation used to
// answer a hybrid/vector query.
type hybridGenerationSummary struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Dimension   int    `json:"dimension"`
	Fingerprint string `json:"fingerprint"`
	State       string `json:"state"`
}

// hybridSearchItem is a single hit in a vector/hybrid response. It
// embeds MessageSummary (not APIMessage) so the JSON schema matches
// /api/v1/search's summary surface — callers get the same snake-case
// fields. Full bodies and headers are excluded; attachment names and counts
// are included intentionally. Score is present only when explain=1 was requested.
type hybridSearchItem struct {
	MessageSummary

	Score            *scoreBreakdown     `json:"score,omitzero" nullable:"false"`
	Matches          []hybridSearchMatch `json:"matches,omitempty"`
	MatchesTruncated bool                `json:"matches_truncated,omitzero"`
}

type hybridSearchMatch struct {
	CharOffset *int    `json:"char_offset,omitzero" nullable:"false"`
	Snippet    string  `json:"snippet"`
	Line       *int    `json:"line,omitzero" nullable:"false"`
	Score      float64 `json:"score"`
}

// scoreBreakdown exposes fused-score components for debugging. BM25,
// Vector, and RRF are pointer-typed so that "not present in this
// signal" can be distinguished from a legitimate 0.0 score in JSON.
// In particular, mode=vector reports vector with no rrf (RRF requires
// two signals to fuse), and mode=fts reports bm25 with no rrf or vector.
type scoreBreakdown struct {
	RRF            *float64 `json:"rrf,omitzero" nullable:"false"`
	BM25           *float64 `json:"bm25,omitzero" nullable:"false"`
	Vector         *float64 `json:"vector,omitzero" nullable:"false"`
	SubjectBoosted bool     `json:"subject_boosted,omitzero"`
}

// encodeFailureBody is written when a response value cannot be encoded. It
// is a literal so it cannot fail the same way.
const encodeFailureBody = `{"error":"internal_error","message":"Failed to encode response"}`

// writeJSON writes a JSON response. The body is encoded before the status
// line so an encoding failure becomes a 500 with an error body instead of a
// success status followed by a truncated or empty body.
func writeJSON(w http.ResponseWriter, status int, data any) {
	body, err := marshalAPIJSONBytes(data)
	w.Header().Set("Content-Type", applicationJSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err != nil {
		slog.Error("encode API response", "status", status, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, encodeFailureBody)
		return
	}
	w.WriteHeader(status)
	// A write error here means the client went away; nothing to recover.
	// #nosec G705 -- The body is JSON-encoded, served as application/json, and marked nosniff.
	_, _ = w.Write(body)
}

// writeError writes an error response.
func writeError(w http.ResponseWriter, status int, err string, message string) {
	writeJSON(w, status, ErrorResponse{Error: err, Message: message})
}

// writeIfContextError converts context and cache-unavailable errors into a
// structured 503 response and returns true. A request that overran its
// server-side query budget (see requestTimeoutForPath) or was abandoned by
// the client surfaces here as context.DeadlineExceeded/Canceled; without this
// mapping those bubble up as a misleading 400/500 with a raw driver message.
func (s *Server) writeIfContextError(w http.ResponseWriter, err error) bool {
	if apiErr := contextAPIHTTPError(err); apiErr != nil {
		writeAPIHTTPError(w, apiErr)
		return true
	}
	return false
}

func contextAPIHTTPError(err error) *apiHTTPError {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return newAPIHTTPError(http.StatusServiceUnavailable, "query_timeout", "the query exceeded the server time limit; narrow the query and retry")
	case errors.Is(err, context.Canceled):
		return newAPIHTTPError(http.StatusServiceUnavailable, "query_canceled", "the query was canceled before it completed")
	case errors.Is(err, cachepub.ErrCacheUnavailable):
		return newAPIHTTPError(http.StatusServiceUnavailable, "analytical_cache_unavailable", "The committed analytical cache is unavailable")
	default:
		return nil
	}
}

func writeAPIHTTPError(w http.ResponseWriter, err *apiHTTPError) {
	resp := err.ErrorResponse
	writeError(w, err.GetStatus(), resp.Error, resp.Message)
}

func nullableTimePtr(value time.Time) *string {
	formatted := value.UTC().Format(time.RFC3339)
	return &formatted
}

func messageTabTitle(conversationType, messageType string, content verification.Content) string {
	// Classify a bounded prefix without the fail-closed agent-access policy.
	if len(content.Text) >= verification.MaxFieldBytes {
		content.Text = content.Text[:verification.MaxFieldBytes-1]
	}
	if len(content.HTML) >= verification.MaxFieldBytes {
		content.HTML = content.HTML[:verification.MaxFieldBytes-1]
	}
	if verification.Is(content) {
		return "Verification message"
	}
	if content.Subject != "" || conversationType == "public_comments" && messageType != "tiktok_export" {
		return content.Subject
	}
	return content.Title
}

// messageDetailFromQuery builds a MessageDetail response from a query-engine
// MessageDetail, formatting addresses the same way the store path does and
// emitting body_html alongside body when both are present.
func messageDetailFromQuery(qMsg *query.MessageDetail) MessageDetail {
	from := ""
	fromEmail := ""
	fromName := ""
	if len(qMsg.From) > 0 {
		from = formatQueryAddress(qMsg.From[0])
		fromEmail = qMsg.From[0].Email
		fromName = qMsg.From[0].Name
	}

	toAddrs := make([]string, 0, len(qMsg.To))
	for _, a := range qMsg.To {
		toAddrs = append(toAddrs, a.Email)
	}
	ccAddrs := make([]string, 0, len(qMsg.Cc))
	for _, a := range qMsg.Cc {
		ccAddrs = append(ccAddrs, a.Email)
	}
	bccAddrs := make([]string, 0, len(qMsg.Bcc))
	for _, a := range qMsg.Bcc {
		bccAddrs = append(bccAddrs, a.Email)
	}

	labels := qMsg.Labels
	if labels == nil {
		labels = []string{}
	}

	body := qMsg.BodyText
	if body == "" {
		body = qMsg.BodyHTML
	}

	attachments := make([]AttachmentInfo, 0, len(qMsg.Attachments))
	for _, att := range qMsg.Attachments {
		attachments = append(attachments, AttachmentInfo{
			ID:          att.ID,
			Filename:    att.Filename,
			MimeType:    att.MimeType,
			Size:        att.Size,
			ContentHash: att.ContentHash,
			Docbank:     att.Docbank,
			URL:         att.URL,
		})
	}

	return MessageDetail{
		ImportedRecords:      qMsg.ImportedRecords,
		LinkedMessageIDs:     qMsg.LinkedMessageIDs,
		IsDraft:              qMsg.IsDraft,
		IsEdited:             qMsg.IsEdited,
		Reactions:            qMsg.Reactions,
		ReplyToMessageID:     qMsg.ReplyToMessageID,
		RawVersions:          qMsg.RawVersions,
		RelatedMessageID:     qMsg.RelatedMessageID,
		SourceConversationID: qMsg.SourceConversationID,
		ConversationTitle:    qMsg.ConversationTitle,
		TabTitle:             messageTabTitle(qMsg.ConversationType, qMsg.MessageType, messageVerificationContent(qMsg.Subject, qMsg.Snippet, qMsg.ConversationTitle, qMsg.BodyText, qMsg.BodyHTML, len(qMsg.Attachments), func(i int) string { return qMsg.Attachments[i].Filename })),

		ID:                qMsg.ID,
		SourceID:          qMsg.SourceID,
		SourceMessageID:   qMsg.SourceMessageID,
		ConversationID:    qMsg.ConversationID,
		Subject:           qMsg.Subject,
		MessageType:       qMsg.MessageType,
		From:              from,
		FromEmail:         fromEmail,
		FromName:          fromName,
		Recipients:        &MessageRecipients{To: qMsg.To, Cc: qMsg.Cc, Bcc: qMsg.Bcc},
		To:                toAddrs,
		Cc:                ccAddrs,
		Bcc:               bccAddrs,
		SentAt:            qMsg.SentAt.UTC().Format(time.RFC3339Nano),
		DeletedAt:         formatDeletedAt(qMsg.DeletedAt),
		Snippet:           qMsg.Snippet,
		Labels:            labels,
		HasAttach:         qMsg.HasAttachments,
		HiddenTextPresent: qMsg.HiddenTextPresent,
		SizeBytes:         qMsg.SizeEstimate,
		IsFromMe:          qMsg.IsFromMe,
		Calendar:          qMsg.Calendar,
		Body:              body,
		BodyText:          new(qMsg.BodyText),
		BodyHTML:          qMsg.BodyHTML,
		Attachments:       attachments,
	}
}

// toMessageSummary converts an APIMessage to a MessageSummary for API responses.
func toMessageSummary(m APIMessage) MessageSummary {
	to := m.To
	if to == nil {
		to = []string{}
	}
	labels := m.Labels
	if labels == nil {
		labels = []string{}
	}
	return MessageSummary{
		IsDraft:           m.IsDraft,
		IsEdited:          m.IsEdited,
		Reactions:         m.Reactions,
		ReplyToMessageID:  m.ReplyToMessageID,
		ID:                m.ID,
		SourceID:          m.SourceID,
		SourceMessageID:   m.SourceMessageID,
		ConversationID:    m.ConversationID,
		Subject:           m.Subject,
		MessageType:       m.MessageType,
		From:              m.From,
		FromEmail:         m.FromEmail,
		FromName:          m.FromName,
		FromPhone:         m.FromPhone,
		To:                to,
		Cc:                m.Cc,
		Bcc:               m.Bcc,
		SentAt:            m.SentAt.UTC().Format(time.RFC3339Nano),
		DeletedAt:         formatDeletedAt(m.DeletedAt),
		Snippet:           m.Snippet,
		Labels:            labels,
		HasAttach:         m.HasAttachments,
		HiddenTextPresent: m.HiddenTextPresent,
		SizeBytes:         m.SizeEstimate,
	}
}

// handleStats returns archive statistics.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if s.requestAuthentication(r).Grant != nil {
		s.agentScopedStats(w, r, false)
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	// Vector stats are best-effort and bounded: log errors but still
	// include whatever partial stats came back. They live in a separate
	// database, so they are collected while the archive stats load.
	_, backend, _ := s.vectorComponents()
	vectorCtx, cancelVector := context.WithTimeout(r.Context(), s.vectorStatsTimeout)
	var (
		vs             *vector.StatsView
		vsErr          error
		vectorTimedOut bool
		vectorDone     sync.WaitGroup
	)
	vectorDone.Go(func() {
		vs, vsErr = vector.CollectStats(vectorCtx, backend)
		vectorTimedOut = errors.Is(vectorCtx.Err(), context.DeadlineExceeded)
	})

	stats, asOf, stale, err := s.statsSnapshots.Get(
		r.Context(), s.importContext, "", s.statsSnapshotWait, s.getStats,
	)
	if err != nil {
		cancelVector()
		vectorDone.Wait()
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to get stats", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve statistics")
		return
	}
	vectorDone.Wait()
	cancelVector()
	if vsErr != nil {
		s.logger.Warn("vector stats", "error", vsErr)
	}

	resp := statsResponseFromStore(stats)
	resp.Stale = stale
	resp.AsOf = asOf
	resp.VectorStatsUnavailable = vectorTimedOut
	resp.VectorSearch = vs
	s.refreshVectorStatus(r.Context())
	if status, _ := s.VectorStatus(); status != VectorStatusDisabled {
		resp.VectorStatus = string(status)
		_, _, vectorCfg := s.vectorComponents()
		lanes := vectorLaneCapabilitiesForConfig(vectorCfg)
		resp.VectorTextStatus = string(VectorStatusDisabled)
		if lanes.TextEnabled {
			resp.VectorTextStatus = string(status)
			resp.VectorTextMessageTypes = slices.Clone(vectorCfg.Embed.Scope.BuildScope().MessageTypes)
		}
		resp.VectorVisualStatus = string(VectorStatusDisabled)
		if lanes.VisualEnabled {
			resp.VectorVisualStatus = string(status)
			// Visual init can fail while text search stays healthy: the
			// shared status settles ready with no visual runtime installed.
			// Report the lane's own failure instead of mirroring ready.
			s.vectorMu.RLock()
			visualInstalled := s.visualSearch != nil
			s.vectorMu.RUnlock()
			if !visualInstalled &&
				(status == VectorStatusReady || status == VectorStatusStale) {
				resp.VectorVisualStatus = string(VectorStatusError)
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleListMessages returns a paginated list of messages.
func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	page, _, err := queryInt(r, "page")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if page < 1 {
		page = 1
	}
	pageSize, ok, err := queryInt(r, "page_size")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if !ok || pageSize < 1 {
		pageSize = 20
	} else if pageSize > 100 {
		pageSize = 100
	}

	offset := (page - 1) * pageSize

	messages, total, err := s.listMessages(r.Context(), offset, pageSize, agentReadSourceIDs(r))
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to list messages", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve messages")
		return
	}

	summaries := make([]MessageSummary, len(messages))
	for i, m := range messages {
		summaries[i] = toMessageSummary(m)
	}
	if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	writeJSON(w, http.StatusOK, MessageListResponse{
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Messages: summaries,
	})
}

// handleGetMessage returns a single message by ID.
// When the query engine is available, it returns separate body_html for rich
// rendering; otherwise it falls back to the store layer (plain Body only).
func (s *Server) handleGetMessage(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "Message ID must be a number")
		return
	}

	if engine := s.queryEngineForContext(r.Context()); engine != nil {
		qMsg, err := engine.GetMessage(r.Context(), id)
		switch {
		case err != nil && !isEngineUnsupported(err):
			s.logger.Error("failed to get message via engine", "id", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
			return
		case err == nil && qMsg == nil:
			writeError(w, http.StatusNotFound, "not_found", "Message not found")
			return
		case err == nil:
			if !s.agentObjectSourceAllowed(r, qMsg.SourceID) {
				writeError(w, http.StatusNotFound, "not_found", "Message not found")
				return
			}
			if s.refuseCalendarEvent(w, r, qMsg.MessageType) {
				return
			}
			if !s.maskMessageDetail(w, r, qMsg) {
				return
			}
			detail := messageDetailFromQuery(qMsg)
			detail.SenderAuth = s.senderAuth(r.Context(), id, qMsg.SourceID, qMsg.MessageType, detail.FromEmail)
			detail.Readout = s.senderClass(r.Context(), id, detail.FromEmail, detail.SenderAuth)
			detail.BodyHTML = s.archivedRemoteImageHTML(r.Context(), id, detail.BodyHTML)
			writeJSON(w, http.StatusOK, detail)
			return
		}
		// err is unsupported sentinel — fall through to store path so
		// engines that don't implement GetMessage still serve detail
		// requests via the underlying SQLite store.
	}

	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	msg, err := s.getMessage(r.Context(), id)
	if errors.Is(err, store.ErrMessageNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "Message not found")
		return
	}
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to get message", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
		return
	}

	if !s.agentObjectSourceAllowed(r, msg.SourceID) {
		writeError(w, http.StatusNotFound, "not_found", "Message not found")
		return
	}
	if s.refuseCalendarEvent(w, r, msg.MessageType) {
		return
	}
	if !s.maskStoreMessage(w, r, msg) {
		return
	}
	detail := MessageDetail{
		ImportedRecords:      msg.ImportedRecords,
		LinkedMessageIDs:     msg.LinkedMessageIDs,
		RawVersions:          msg.RawVersions,
		RelatedMessageID:     msg.RelatedMessageID,
		MessageSummary:       toMessageSummary(*msg),
		SourceConversationID: msg.SourceConversationID,
		ConversationTitle:    msg.ConversationTitle,
		TabTitle:             messageTabTitle(msg.ConversationType, msg.MessageType, messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML, len(msg.Attachments), func(i int) string { return msg.Attachments[i].Filename })),
		Body:                 msg.Body,
		BodyText:             new(msg.BodyText),
		BodyHTML:             msg.BodyHTML,
		IsFromMe:             msg.IsFromMe,
		Calendar:             msg.Calendar,
	}

	attachments := make([]AttachmentInfo, 0, len(msg.Attachments))
	for _, att := range msg.Attachments {
		attachments = append(attachments, attachmentInfoFromStore(att))
	}
	detail.SenderAuth = s.senderAuth(r.Context(), id, msg.SourceID, msg.MessageType, msg.FromEmail)
	detail.Readout = s.senderClass(r.Context(), id, msg.FromEmail, detail.SenderAuth)
	detail.Attachments = attachments
	detail.BodyHTML = s.archivedRemoteImageHTML(r.Context(), id, detail.BodyHTML)

	writeJSON(w, http.StatusOK, detail)
}

// handleSearch searches messages.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	searchText := r.URL.Query().Get("q")
	if searchText == "" {
		writeError(w, http.StatusBadRequest, "missing_query", "Query parameter 'q' is required")
		return
	}

	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = searchModeFTS
	}
	explain := false
	if rawExplain := r.URL.Query().Get("explain"); rawExplain != "" {
		var err error
		explain, err = strconv.ParseBool(rawExplain)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_explain",
				"Query parameter 'explain' must be a boolean")
			return
		}
	}
	if mode != searchModeFTS && mode != searchModeVector && mode != exploreSearchModeHybrid && mode != searchModeAuto {
		writeError(w, http.StatusBadRequest, "invalid_mode",
			fmt.Sprintf("mode must be one of fts|vector|hybrid|auto, got %q", mode))
		return
	}
	parsedQuery := parseSearchQueryRequest(r, searchText)
	if err := parsedQuery.Err(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if parsedQuery.IncludeCold && (mode == searchModeVector || mode == exploreSearchModeHybrid) {
		writeError(w, http.StatusBadRequest, "include_cold_lexical_only", "include:cold is available only for lexical search; use mode=fts and remove semantic or rerank options")
		return
	}
	parsedQuery.HideDeleted = true
	var baseAccountIDs []int64
	if s.requestAuthentication(r).Grant != nil {
		baseAccountIDs = append(baseAccountIDs, agentReadSourceIDs(r)...)
	}

	account := r.URL.Query().Get("account")
	collection := r.URL.Query().Get("collection")
	scope := cliScope{}
	if account != "" || collection != "" {
		cliStore, apiErr := s.cliStore()
		if apiErr != nil {
			writeAPIHTTPError(w, apiErr)
			return
		}
		var err error
		scope, err = resolveCLIStatsScope(r.Context(), bindCLIStoreContext(r.Context(), cliStore), account, collection)
		if err != nil {
			writeAPIHTTPError(w, s.cliScopeError(err))
			return
		}
		sourceIDs := scope.sourceIDs()
		if len(sourceIDs) == 0 {
			if collection == "" || (mode != "vector" && mode != exploreSearchModeHybrid) {
				writeError(w, http.StatusBadRequest, "empty_scope", cliEmptyScopeMessage(account, collection))
				return
			}
			parsedQuery.ConversationIDs = []int64{} // An empty scope matches no conversations.
		}
		baseAccountIDs = append(baseAccountIDs, sourceIDs...)
	}
	parsedQuery.AccountIDs = slices.Clone(baseAccountIDs)

	if mode == searchModeVector || mode == exploreSearchModeHybrid {
		structuredFilter, err := parseMessageFilter(requestWithoutParams(r, "message_type", "offset"))
		if err != nil {
			s.rejectBadParam(w, err)
			return
		}
		if id := structuredFilter.SourceID; id != nil {
			st, apiErr := s.cliStore()
			if apiErr != nil {
				writeAPIHTTPError(w, apiErr)
				return
			}
			if _, err := sourceops.ResolveExactOneContext(r.Context(), st, sourceops.Selector{SourceID: *id, SourceIDSet: true}); err != nil {
				writeAPIHTTPError(w, s.cliScopeError(err))
				return
			}
		}
		page, _, err := queryInt(r, "page")
		if err != nil {
			s.rejectBadParam(w, err)
			return
		}
		if page > 1 {
			writeError(w, http.StatusBadRequest, "pagination_unsupported",
				"mode=vector|hybrid only supports page=1")
			return
		}
		params, err := parseHybridParams(r)
		if err != nil {
			s.rejectBadParam(w, err)
			return
		}
		_, _, vectorCfg := s.vectorComponents()
		pageSize, ok := s.clampHybridWindow(w, vectorCfg, params.offset, params.pageSize)
		if !ok {
			return
		}
		s.handleHybridSearch(
			w, r, searchText, parsedQuery, structuredFilter,
			mode, explain, params.offset, pageSize, params.includeMatches, params.minScore, scope,
		)
		return
	}

	if mode == searchModeAuto {
		s.handleAutoSearch(w, r, searchText, parsedQuery, baseAccountIDs, explain, scope)
		return
	}

	if conversationID, ok, err := queryInt64(r, "conversation_id"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		parsedQuery = query.MergeFilterIntoQuery(parsedQuery, query.MessageFilter{
			ConversationID: &conversationID,
		})
	}
	if param, ok := firstPresentQueryParam(r, semanticSearchStructuredFilterParamNames); ok {
		writeError(w, http.StatusBadRequest, "unsupported_filter_mode",
			fmt.Sprintf("query parameter %q is only supported when mode=vector or mode=hybrid", param))
		return
	}

	page, _, err := queryInt(r, "page")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if page < 1 {
		page = 1
	}
	pageSize, ok, err := queryInt(r, "page_size")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if !ok || pageSize < 1 {
		pageSize = 20
	} else if pageSize > 100 {
		pageSize = 100
	}

	offset, err := pageOffset(page, pageSize)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	s.executeFTSSearch(w, r, searchText, parsedQuery, offset, page, pageSize, "", "")
}

// pageOffset converts a one-based page to a zero-based offset and rejects a
// page whose offset would overflow.
func pageOffset(page, pageSize int) (int, error) {
	if page <= 1 {
		return 0, nil
	}
	if pageSize <= 0 || page-1 > math.MaxInt/pageSize {
		return 0, newParamError("page", "page is too large; use a smaller page or page_size")
	}
	return (page - 1) * pageSize, nil
}

// hybridParams holds the vector and hybrid search parameters that explicit
// modes and mode=auto parse the same way.
type hybridParams struct {
	offset, pageSize int
	includeMatches   bool
	minScore         float64
}

func parseHybridParams(r *http.Request) (hybridParams, error) {
	var params hybridParams
	var err error
	if params.offset, _, err = queryInt(r, "offset"); err != nil {
		return params, err
	}
	if params.offset < 0 {
		return params, newParamError("offset", "query parameter \"offset\" must be non-negative")
	}
	if params.includeMatches, _, err = queryBool(r, "include_matches"); err != nil {
		return params, err
	}
	if params.minScore, err = queryFloat(r, "min_score"); err != nil {
		return params, err
	}
	pageSize, ok, err := queryInt(r, "page_size")
	if err != nil {
		return params, err
	}
	if !ok || pageSize < 1 {
		pageSize = 20
	}
	params.pageSize = pageSize
	return params, nil
}

// clampHybridWindow trims pageSize to the hybrid ranking window. It writes the
// error response and returns false when offset is outside the window or
// offset+pageSize overflows.
func (s *Server) clampHybridWindow(w http.ResponseWriter, vectorCfg vector.Config, offset, pageSize int) (int, bool) {
	if maxPage := vectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 {
		if offset >= maxPage {
			writeError(w, http.StatusBadRequest, "pagination_limit",
				fmt.Sprintf("offset %d exceeds hybrid ranking window (max %d)", offset, maxPage))
			return 0, false
		}
		pageSize = min(pageSize, maxPage-offset)
	}
	if offset > math.MaxInt-1 || pageSize > math.MaxInt-1-offset {
		s.rejectBadParam(w, newParamError("offset", "offset + page_size is too large; lower offset or page_size"))
		return 0, false
	}
	return pageSize, true
}

func autoHybridContext(ctx context.Context, embedTimeout time.Duration) (context.Context, context.CancelFunc) {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		if embedTimeout > 0 {
			return context.WithTimeout(ctx, embedTimeout)
		}
		return ctx, func() {}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ctx, func() {}
	}
	// Reserve half of the remaining request deadline for FTS fallback so a slow
	// or cold embedding endpoint cannot exhaust the entire HTTP timeout budget.
	budget := remaining / 2
	if embedTimeout > 0 && embedTimeout < budget {
		budget = embedTimeout
	}
	return context.WithTimeout(ctx, budget)
}

func (s *Server) handleAutoSearch(
	w http.ResponseWriter, r *http.Request,
	searchText string, parsedQuery *search.Query, baseAccountIDs []int64,
	explain bool, scope cliScope,
) {
	page, _, err := queryInt(r, "page")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if page < 1 {
		page = 1
	}
	params, err := parseHybridParams(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	offset, pageSize := params.offset, params.pageSize

	ctx := r.Context()
	s.refreshVectorStatus(ctx)
	start := time.Now()
	hybridEngine, backend, vectorCfg, status := s.vectorSearchState()

	var fallbackReason string
	switch {
	case hybridEngine == nil || status != VectorStatusReady:
		fallbackReason = vectorUnavailableFallbackReason(status)
	case parsedQuery.IncludeCold:
		fallbackReason = "include_cold_lexical_only"
	case search.ParseWithOR(searchText, true).HasOR():
		// Hybrid parsing has no OR and would treat "|" as a search word, so the
		// same query would mean different things depending on index state.
		fallbackReason = "or_query_lexical_only"
	case strings.Join(parsedQuery.TextTerms, " ") == "":
		fallbackReason = "missing_free_text"
	}

	// Verify active generation availability before enforcing the hybrid ranking
	// window cap so building, absent, or newly stale generations fall back to
	// FTS consistently across all pages.
	if fallbackReason == "" && backend != nil {
		if _, genErr := vector.ResolveActiveForFingerprint(ctx, backend, vectorCfg.GenerationFingerprint()); genErr != nil {
			fallbackReason = s.generationFallbackReason(ctx, genErr)
			if fallbackReason == "" {
				if s.writeSearchDeadlineOrCancelError(ctx, w, genErr, "auto_search", searchModeAuto, len(baseAccountIDs) > 0, pageSize, SearchPhaseDiagnostics{
					Phase:  "generation",
					TookMS: time.Since(start).Milliseconds(),
				}) {
					return
				}
				s.logger.Error("resolve vector generation failed", "mode", searchModeAuto, "error", genErr)
				writeError(w, http.StatusInternalServerError, "internal_error", "search failed")
				return
			}
		}
	}

	var hybridFilter vector.Filter
	var scopeErr error
	if fallbackReason == "" {
		structuredFilter, err := parseMessageFilter(requestWithoutParams(r, "message_type", "offset"))
		if err != nil {
			s.rejectBadParam(w, err)
			return
		}
		var ok bool
		hybridFilter, ok = s.buildHybridFilter(w, r, hybridEngine, parsedQuery, structuredFilter, searchModeAuto, pageSize, start)
		if !ok {
			return
		}
		// A message-type-scoped index cannot answer this query; word search
		// covers every message type. Checked before the ranking window so every
		// page falls back the same way.
		if scopeErr = hybrid.ValidateBuildScope(vectorCfg.Embed.Scope.BuildScope(), hybridFilter); scopeErr != nil {
			fallbackReason = "index_scope_mismatch"
		}
	}

	if fallbackReason == "" {
		hybridOffset := offset
		if hybridOffset == 0 && page > 1 {
			if hybridOffset, err = pageOffset(page, pageSize); err != nil {
				s.rejectBadParam(w, err)
				return
			}
		}
		hybridPageSize, ok := s.clampHybridWindow(w, vectorCfg, hybridOffset, pageSize)
		if !ok {
			return
		}
		hybridCtx, cancelHybrid := autoHybridContext(ctx, vectorCfg.Embeddings.Timeout)
		var handled bool
		fallbackReason, handled = s.executeHybridSearch(
			hybridCtx, w, r, hybridEngine, backend, vectorCfg,
			searchText, parsedQuery, hybridFilter,
			exploreSearchModeHybrid, explain,
			hybridOffset, hybridPageSize, params.includeMatches, params.minScore,
			scope, start, true,
		)
		cancelHybrid()
		if handled {
			return
		}
	}

	if param, ok := firstPresentQueryParam(r, autoFallbackRejectedFilterParamNames); ok {
		writeError(w, http.StatusBadRequest, "unsupported_filter_mode", autoFallbackFilterMessage(param, fallbackReason, scopeErr))
		return
	}

	ftsQuery := parseSearchQueryWithOR(r, searchText, true)
	if err := ftsQuery.Err(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	ftsQuery.HideDeleted = true
	ftsQuery.AccountIDs = slices.Clone(baseAccountIDs)
	if conversationID, ok, err := queryInt64(r, "conversation_id"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		ftsQuery = query.MergeFilterIntoQuery(ftsQuery, query.MessageFilter{
			ConversationID: &conversationID,
		})
	}

	ftsPageSize := min(pageSize, 100)
	ftsPage := page
	var ftsOffset int
	if offset > 0 {
		ftsOffset = offset
		ftsPage = offset/ftsPageSize + 1
	} else if ftsOffset, err = pageOffset(page, ftsPageSize); err != nil {
		s.rejectBadParam(w, err)
		return
	}
	s.executeFTSSearch(w, r, searchText, ftsQuery, ftsOffset, ftsPage, ftsPageSize, searchModeFTS, fallbackReason)
}

func (s *Server) executeFTSSearch(
	w http.ResponseWriter, r *http.Request,
	searchText string, parsedQuery *search.Query,
	offset, page, pageSize int,
	responseMode, fallbackReason string,
) {
	var (
		messages []store.APIMessage
		total    int64
		err      error
	)
	if !parsedQuery.IsEmpty() || parsedQuery.HasOperators() {
		messages, total, err = s.searchMessages(r.Context(), parsedQuery, offset, pageSize)
	}
	if err != nil {
		s.writeSearchFailure(w, searchText, err)
		return
	}

	summaries := make([]MessageSummary, len(messages))
	for i, m := range messages {
		summaries[i] = toMessageSummary(m)
	}

	if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	writeJSON(w, http.StatusOK, SearchResult{
		Warnings:       search.LiteralORWarnings(searchText),
		IndexState:     agentIndexState(r),
		Mode:           responseMode,
		FallbackReason: fallbackReason,
		Query:          searchText,
		Total:          total,
		Page:           page,
		PageSize:       pageSize,
		Messages:       summaries,
	})
}

func (s *Server) searchMessages(
	ctx context.Context, parsed *search.Query, offset, limit int,
) ([]store.APIMessage, int64, error) {
	if searcher, ok := s.store.(ctxMessageSearcher); ok {
		return searcher.SearchMessagesQueryContext(ctx, parsed, offset, limit)
	}
	return s.store.SearchMessagesQuery(parsed, offset, limit)
}

func (s *Server) writeSearchFailure(w http.ResponseWriter, searchText string, err error) {
	if s.writeIfContextError(w, err) {
		return
	}
	s.logger.Error("search failed", "query", searchText, "error", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "Search failed")
}

func parseSearchQueryRequest(r *http.Request, queryText string) *search.Query {
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	allowOR := mode != searchModeVector && mode != exploreSearchModeHybrid && mode != searchModeAuto
	return parseSearchQueryWithOR(r, queryText, allowOR)
}

func parseSearchQueryWithOR(r *http.Request, queryText string, allowOR bool) *search.Query {
	parsed := search.ParseWithOR(queryText, allowOR)
	for _, raw := range r.URL.Query()["message_type"] {
		for typ := range strings.SplitSeq(raw, ",") {
			typ = strings.TrimSpace(strings.ToLower(typ))
			if typ != "" {
				parsed.MessageTypes = append(parsed.MessageTypes, typ)
			}
		}
	}
	return parsed
}

var semanticSearchStructuredFilterParamNames = []string{
	"account_scopes",
	"sender",
	recipientParam,
	"domain",
	"label",
	"list_id",
	"time_period",
	"time_granularity",
	"source_id",
	"attachments_only",
	"after",
	"before",
}

func firstPresentQueryParam(r *http.Request, names []string) (string, bool) {
	values := r.URL.Query()
	for _, name := range names {
		if _, ok := values[name]; ok {
			return name, true
		}
	}
	return "", false
}

// autoFallbackFilterMessage tells a mode=auto caller why a filter that only
// hybrid search applies cannot run, and what change lets the request succeed.
func autoFallbackFilterMessage(param, fallbackReason string, scopeErr error) string {
	prefix := fmt.Sprintf("query parameter %q needs hybrid search, but mode=auto fell back to word search (%s)", param, fallbackReason)
	switch fallbackReason {
	case "index_scope_mismatch":
		return fmt.Sprintf("%s: %v; or remove the parameter to use word search", prefix, scopeErr)
	case "or_query_lexical_only":
		return prefix + `; remove "|" from q or remove the parameter`
	case "missing_free_text":
		return prefix + "; add free-text search terms to q or remove the parameter"
	case "include_cold_lexical_only":
		return prefix + "; remove include:cold from q or remove the parameter"
	case "vector_not_enabled":
		return prefix + "; remove the parameter (vector search is not configured on this server)"
	case "vector_init_failed", "index_stale":
		return prefix + "; remove the parameter, or ask the server operator to repair vector search"
	case "embedding_unavailable":
		return prefix + "; remove the parameter, or ask the server operator to check the embedding endpoint"
	default:
		return prefix + "; retry shortly or remove the parameter"
	}
}

// autoFallbackRejectedFilterParamNames lists filters that mode=auto honors when
// hybrid runs but the FTS fallback cannot apply. Rejecting them keeps a fallback
// from silently widening the result set. Agent grants never reach mode=auto.
var autoFallbackRejectedFilterParamNames = append(slices.Clone(semanticSearchStructuredFilterParamNames), "source_ids")

func writeLocalModelUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "embedding_unavailable", "the local search model is unavailable and being restored")
}

// handleHybridSearch runs vector or hybrid search via the configured
// hybrid engine. Returns 503 when the engine is not configured or the
// index is stale/building; otherwise returns RRF-ranked hits hydrated
// through the message store.
func (s *Server) handleHybridSearch(
	w http.ResponseWriter, r *http.Request,
	q string, parsed *search.Query, structuredFilter query.MessageFilter,
	mode string, explain bool,
	offset, pageSize int, includeMatches bool, minScore float64,
	scope cliScope,
) {
	hybridEngine, backend, vectorCfg := s.vectorComponents()
	if hybridEngine == nil {
		s.answerWithoutTextSearch(w, r, q, parsed, structuredFilter.ConversationID, mode, offset, pageSize, scope)
		return
	}
	ctx := r.Context()
	if !s.vectorSearchPreflight(ctx, w) {
		return
	}
	start := time.Now()
	if strings.Join(parsed.TextTerms, " ") == "" {
		// Vector/hybrid search requires text to embed; filter-only
		// queries have no query vector to rank by. Callers that want
		// pure structured filtering should use mode=fts instead of
		// falling through to a 500 from the engine's "empty query"
		// rejection.
		writeError(w, http.StatusBadRequest, "missing_free_text",
			"mode=vector|hybrid requires at least one free-text term; use mode=fts for filter-only queries")
		return
	}
	filter, ok := s.buildHybridFilter(w, r, hybridEngine, parsed, structuredFilter, mode, pageSize, start)
	if !ok {
		return
	}
	_, _ = s.executeHybridSearch(
		ctx, w, r, hybridEngine, backend, vectorCfg,
		q, parsed, filter,
		mode, explain, offset, pageSize, includeMatches, minScore,
		scope, start, false,
	)
}

// answerWithoutTextSearch answers a hybrid search with keyword matches while
// the local model downloads. It reports vector search unavailable for any other
// request, including one with a filter that word search cannot apply.
func (s *Server) answerWithoutTextSearch(
	w http.ResponseWriter, r *http.Request, q string, parsed *search.Query,
	conversationID *int64, mode string, offset, pageSize int, scope cliScope,
) {
	_, filtered := firstPresentQueryParam(r, autoFallbackRejectedFilterParamNames)
	if mode != exploreSearchModeHybrid || filtered || len(parsed.TextTerms) == 0 || !s.downloadingTextModel() {
		s.writeVectorUnavailable(w)
		return
	}
	start := time.Now()
	parsed = query.MergeFilterIntoQuery(parsed, query.MessageFilter{ConversationID: conversationID})
	messages, total, err := s.searchMessages(r.Context(), parsed, offset, pageSize)
	if err != nil {
		s.writeSearchFailure(w, q, err)
		return
	}
	summaries := make([]MessageSummary, len(messages))
	for i, m := range messages {
		summaries[i] = toMessageSummary(m)
	}
	if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	items := make([]hybridSearchItem, len(summaries))
	for i, summary := range summaries {
		items[i] = hybridSearchItem{MessageSummary: summary}
	}
	writeJSON(w, http.StatusOK, hybridSearchResponse{
		Query:            q,
		Mode:             mode,
		Returned:         len(items),
		HasMore:          int64(offset+len(items)) < total,
		ScopeLabel:       scope.displayName(),
		ScopeSourceCount: len(scope.sourceIDs()),
		TookMS:           time.Since(start).Milliseconds(),
		Results:          items,
		Warnings:         []string{"The local search model is downloading and being restored; showing keyword matches only."},
	})
}

// buildHybridFilter resolves the vector filter for a hybrid query and writes an
// error response when resolution fails.
func (s *Server) buildHybridFilter(
	w http.ResponseWriter, r *http.Request, hybridEngine *hybrid.Engine,
	parsed *search.Query, structuredFilter query.MessageFilter,
	mode string, limit int, start time.Time,
) (vector.Filter, bool) {
	filter, err := hybridEngine.BuildFilter(r.Context(), parsed, structuredFilter)
	if err != nil {
		if !s.writeSearchDeadlineOrCancelError(r.Context(), w, err, "hybrid_search", mode, len(parsed.AccountIDs) > 0, limit, SearchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(start).Milliseconds(),
		}) {
			s.logger.Error("build hybrid filter failed", "mode", mode, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "filter resolution failed")
		}
		return vector.Filter{}, false
	}
	return filter, true
}

// generationFallbackReason maps an active-generation error to the mode=auto
// fallback reason, marking the server stale on a fingerprint mismatch. It
// returns "" for errors that word search cannot work around.
func (s *Server) generationFallbackReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, vector.ErrNotEnabled):
		return "vector_not_enabled"
	case errors.Is(err, vector.ErrIndexBuilding):
		return "index_building"
	case errors.Is(err, vector.ErrIndexStale):
		s.MarkVectorIndexStale(ctx, err)
		return "index_stale"
	default:
		return ""
	}
}

// hybridFallbackReason maps a failed mode=auto hybrid attempt to a fallback
// reason. searchCtx carries the shortened hybrid budget from
// autoHybridContext: when it expired and the request did not, word search
// still has time to run. It returns "" for errors that should stay error
// responses, such as database failures.
func (s *Server) hybridFallbackReason(reqCtx, searchCtx context.Context, err error) string {
	if reason := s.generationFallbackReason(reqCtx, err); reason != "" {
		return reason
	}
	switch {
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		return "embedding_timeout"
	case errors.Is(err, vector.ErrEmbeddingUnavailable):
		return "embedding_unavailable"
	case errors.Is(searchCtx.Err(), context.DeadlineExceeded):
		return "hybrid_timeout"
	default:
		return ""
	}
}

func (s *Server) executeHybridSearch(
	searchCtx context.Context, w http.ResponseWriter, r *http.Request,
	hybridEngine *hybrid.Engine, backend vector.Backend, vectorCfg vector.Config,
	q string, parsed *search.Query, filter vector.Filter,
	mode string, explain bool,
	offset, pageSize int, includeMatches bool, minScore float64,
	scope cliScope, start time.Time,
	allowFallback bool,
) (string, bool) {
	reqCtx := r.Context()
	freeText := strings.Join(parsed.TextTerms, " ")

	fetchLimit := offset + pageSize + 1
	maxPage := vectorCfg.Search.MaxPageSizeHybridClamp()
	req := hybrid.SearchRequest{
		Mode:     hybrid.Mode(mode),
		FreeText: freeText,
		Filter:   filter,
		Limit:    fetchLimit,
		Terms:    parsed.TextTerms,
		Explain:  explain,
	}

	scoped := !filter.IsEmpty()
	hits, meta, err := hybridEngine.Search(searchCtx, req)
	if err == nil && allowFallback && len(meta.Warnings) > 0 {
		return "embedding_unavailable", false
	}
	if err != nil {
		diag := SearchPhaseDiagnostics{
			Phase:            cmp.Or(meta.FailedPhase, "retrieval"),
			Accelerator:      meta.Accelerator,
			TookMS:           time.Since(start).Milliseconds(),
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
		}
		if allowFallback {
			// A canceled or expired request has no time left for word search.
			if reqCtx.Err() != nil && s.writeSearchDeadlineOrCancelError(reqCtx, w, reqCtx.Err(), "auto_search", mode, scoped, pageSize, diag) {
				return "", true
			}
			if reason := s.hybridFallbackReason(reqCtx, searchCtx, err); reason != "" {
				// The caller sees only the reason, so keep the cause for operators.
				s.logger.Warn("hybrid search failed; using word search",
					"mode", mode, "scoped", scoped, "limit", pageSize,
					"reason", reason, "phase", diag.Phase, "accelerator", diag.Accelerator,
					"took_ms", diag.TookMS, "query_embedding_ms", diag.QueryEmbeddingMS,
					"retrieval_ms", diag.RetrievalMS, "error", err)
				return reason, false
			}
		}
		switch {
		case errors.Is(err, vector.ErrNotEnabled):
			writeError(w, http.StatusServiceUnavailable, "vector_not_enabled",
				"vector search is not configured")
		case vectorCfg.Embeddings.LocalOnly && errors.Is(err, vector.ErrEmbeddingUnavailable):
			writeLocalModelUnavailable(w)
		case errors.Is(err, vector.ErrIndexStale):
			s.writeIndexStale(reqCtx, w, err)
		case errors.Is(err, vector.ErrIndexBuilding):
			writeError(w, http.StatusServiceUnavailable, "index_building",
				"the initial vector index is still being built")
		case errors.Is(err, vector.ErrIndexScopeMismatch):
			writeError(w, http.StatusBadRequest, "index_scope_mismatch", err.Error())
		default:
			if s.writeSearchDeadlineOrCancelError(reqCtx, w, err, "hybrid_search", mode, scoped, pageSize, diag) {
				return "", true
			}
			s.logger.Error("hybrid search failed",
				"mode", mode, "scoped", scoped, "limit", pageSize,
				"phase", diag.Phase, "accelerator", diag.Accelerator,
				"took_ms", diag.TookMS, "query_embedding_ms", diag.QueryEmbeddingMS,
				"retrieval_ms", diag.RetrievalMS, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "search failed")
		}
		return "", true
	}

	hydrationStarted := time.Now()
	pageStart := min(offset, len(hits))
	pageEnd := min(pageStart+pageSize, len(hits))
	rankingLimitReached := 0
	candidateLimitReached := 0
	if meta.CandidatePoolOmitted {
		candidateLimitReached = vectorCfg.Search.KPerSignal
	}
	hasMore := pageEnd < len(hits)
	if maxPage > 0 && pageEnd >= maxPage {
		if hasMore || candidateLimitReached > 0 {
			rankingLimitReached = maxPage
		}
		hasMore = false
	}
	pageHits := hits[pageStart:pageEnd]

	// Bulk-hydrate to avoid the per-hit GetMessage N+1: a single
	// summary lookup pulls the base fields + recipients + labels for
	// the whole hit set in 5 SQL round-trips, regardless of len(hits).
	// Body and attachments are skipped on the default summary-only path.
	// Opt-in match enrichment below fetches bodies only for the returned page.
	hitIDs := make([]int64, len(pageHits))
	for i, h := range pageHits {
		hitIDs[i] = h.MessageID
	}
	writeHydrationError := func(w http.ResponseWriter, err error) bool {
		hydrationDiag := SearchPhaseDiagnostics{
			Phase:            "hydration",
			Accelerator:      meta.Accelerator,
			TookMS:           time.Since(start).Milliseconds(),
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      time.Since(hydrationStarted).Milliseconds(),
		}
		return s.writeSearchDeadlineOrCancelError(reqCtx, w, err, "hybrid_search", mode, scoped, pageSize, hydrationDiag)
	}
	summaries, err := s.getMessagesSummariesByIDs(reqCtx, hitIDs)
	if err != nil {
		if writeHydrationError(w, err) {
			return "", true
		}
		s.logger.Error("hydrate hybrid hits failed", "ids", len(hitIDs), "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "search failed")
		return "", true
	}
	marked := make([]MessageSummary, len(summaries))
	for i, m := range summaries {
		marked[i] = toMessageSummary(m)
	}
	if !s.maskMessageSummariesWithHandler(w, r.WithContext(reqCtx), marked, nil, writeHydrationError) {
		return "", true
	}
	byID := make(map[int64]MessageSummary, len(marked))
	for _, m := range marked {
		byID[m.ID] = m
	}
	items := make([]hybridSearchItem, 0, len(pageHits))
	for _, h := range pageHits {
		msg, ok := byID[h.MessageID]
		if !ok {
			// Hit referred to a row that disappeared between Search
			// and hydration (just-deleted, retired generation, etc.).
			// Drop it silently — same effect as the old per-hit
			// GetMessage returning nil.
			continue
		}
		item := hybridSearchItem{MessageSummary: msg}
		if explain {
			sb := &scoreBreakdown{SubjectBoosted: h.SubjectBoosted}
			if !math.IsNaN(h.RRFScore) {
				v := h.RRFScore
				sb.RRF = &v
			}
			if !math.IsNaN(h.BM25Score) {
				v := h.BM25Score
				sb.BM25 = &v
			}
			if !math.IsNaN(h.VectorScore) {
				v := h.VectorScore
				sb.Vector = &v
			}
			item.Score = sb
		}
		items = append(items, item)
	}
	if includeMatches {
		if err := s.enrichHybridMatches(reqCtx, backend, vectorCfg, meta.Generation.ID, meta.QueryVector, items, minScore); err != nil {
			if writeHydrationError(w, err) {
				return "", true
			}
		}
	}
	hydrationDuration := time.Since(hydrationStarted)

	writeJSON(w, http.StatusOK, hybridSearchResponse{
		Query:                 q,
		Mode:                  mode,
		Returned:              len(items),
		PoolSaturated:         meta.PoolSaturated,
		Accelerator:           meta.Accelerator,
		HasMore:               hasMore,
		RankingLimitReached:   rankingLimitReached,
		CandidateLimitReached: candidateLimitReached,
		ScopeLabel:            scope.displayName(),
		ScopeSourceCount:      len(scope.sourceIDs()),
		Generation: hybridGenerationSummary{
			ID:          int64(meta.Generation.ID),
			Model:       meta.Generation.Model,
			Dimension:   meta.Generation.Dimension,
			Fingerprint: meta.Generation.Fingerprint,
			State:       string(meta.Generation.State),
		},
		TookMS: time.Since(start).Milliseconds(),
		Timings: hybridSearchTimings{
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      hydrationDuration.Milliseconds(),
		},
		Results: items, Warnings: meta.Warnings,
	})
	return "", true
}

func (s *Server) enrichHybridMatches(
	ctx context.Context,
	backend vector.Backend,
	cfg vector.Config,
	genID vector.GenerationID,
	queryVec []float32,
	items []hybridSearchItem,
	minScore float64,
) error {
	scorer, ok := backend.(vector.ChunkScoringBackend)
	if !ok || len(queryVec) == 0 {
		return nil
	}
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := s.getMessage(ctx, items[i].ID)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			s.logger.Warn("hydrate hybrid match body failed", "error", err)
			continue
		}
		if msg == nil {
			continue
		}
		hits, err := scorer.ScoreMessageChunks(ctx, genID, msg.ID, queryVec)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			s.logger.Warn("score hybrid match chunks failed", "error", err)
			continue
		}
		matches, truncated := chunkmatch.Build(
			msg.Subject, embeddingBodyText(msg), cfg, hits, minScore,
			maxHybridMatches, hybridMatchSnippetLen,
		)
		items[i].Matches = make([]hybridSearchMatch, len(matches))
		for j, match := range matches {
			items[i].Matches[j] = hybridSearchMatch{
				CharOffset: match.CharOffset,
				Snippet:    match.Snippet,
				Line:       match.Line,
				Score:      match.Score,
			}
		}
		items[i].MatchesTruncated = truncated
	}
	return nil
}

func embeddingBodyText(msg *APIMessage) string {
	body := embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML)
	if body == "" {
		// Preserve compatibility with MessageStore implementations that only
		// populate the legacy selected Body field.
		return msg.Body
	}
	return body
}

func (s *Server) handleSimilarSearch(w http.ResponseWriter, r *http.Request) {
	_, backend, vectorCfg := s.vectorComponents()
	if backend == nil {
		s.writeVectorUnavailable(w)
		return
	}
	if !s.vectorSearchPreflight(r.Context(), w) {
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}
	start := time.Now()

	seedID, err := parseRequiredInt64Query(r, "message_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_message_id", err.Error())
		return
	}

	limit, _, err := queryInt(r, "limit")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if limit < 1 {
		limit = 20
	}
	if maxPage := vectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 && limit > maxPage {
		limit = maxPage
	}

	ctx := r.Context()
	filter, apiErr := s.similarSearchFilter(r)
	if apiErr != nil {
		if ctx.Err() != nil && s.writeSearchDeadlineOrCancelError(ctx, w, ctx.Err(), "similar_search", "similar", r.URL.Query().Get("account") != "", limit, SearchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(start).Milliseconds(),
		}) {
			return
		}
		writeAPIHTTPError(w, apiErr)
		return
	}
	scoped := !filter.IsEmpty()

	seedLookupStarted := time.Now()
	active, err := vector.ResolveActiveForFingerprint(ctx, backend, vectorCfg.GenerationFingerprint())
	if err != nil {
		diag := SearchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(start).Milliseconds(),
			SeedLookupMS: time.Since(seedLookupStarted).Milliseconds(),
		}
		if s.writeSearchDeadlineOrCancelError(ctx, w, err, "similar_search", "similar", scoped, limit, diag) {
			return
		}
		s.writeVectorSearchError(ctx, w, err, "active generation")
		return
	}
	if err := hybrid.ValidateBuildScope(vectorCfg.Embed.Scope.BuildScope(), filter); err != nil {
		s.writeVectorSearchError(ctx, w, err, "scope validation")
		return
	}

	seed, err := backend.LoadVector(ctx, seedID)
	seedLookupDuration := time.Since(seedLookupStarted)
	if err != nil {
		diag := SearchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(start).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
		}
		if s.writeSearchDeadlineOrCancelError(ctx, w, err, "similar_search", "similar", scoped, limit, diag) {
			return
		}
		s.writeVectorSearchError(ctx, w, err, "load seed vector")
		return
	}

	retrievalStarted := time.Now()
	var hits []vector.Hit
	var searchMeta vector.SearchMetadata
	if metaBackend, ok := backend.(vector.MetadataSearchingBackend); ok {
		hits, searchMeta, err = metaBackend.SearchWithMetadata(ctx, active.ID, seed, limit+1, filter)
	} else {
		hits, err = backend.Search(ctx, active.ID, seed, limit+1, filter)
	}
	retrievalDuration := time.Since(retrievalStarted)
	if err != nil {
		diag := SearchPhaseDiagnostics{
			Phase:        "retrieval",
			Accelerator:  searchMeta.Accelerator,
			TookMS:       time.Since(start).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
		}
		if s.writeSearchDeadlineOrCancelError(ctx, w, err, "similar_search", "similar", scoped, limit, diag) {
			return
		}
		s.writeVectorSearchError(ctx, w, err, "similar search")
		return
	}

	hydrationStarted := time.Now()
	wantIDs := make([]int64, 0, limit)
	for _, hit := range hits {
		if hit.MessageID == seedID {
			continue
		}
		if len(wantIDs) >= limit {
			break
		}
		wantIDs = append(wantIDs, hit.MessageID)
	}

	summaries, err := s.getMessagesSummariesByIDs(ctx, wantIDs)
	if err != nil {
		diag := SearchPhaseDiagnostics{
			Phase:        "hydration",
			Accelerator:  searchMeta.Accelerator,
			TookMS:       time.Since(start).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
			HydrationMS:  time.Since(hydrationStarted).Milliseconds(),
		}
		if s.writeSearchDeadlineOrCancelError(ctx, w, err, "similar_search", "similar", scoped, limit, diag) {
			return
		}
		s.logger.Error("hydrate similar hits failed", "ids", len(wantIDs), "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "similar search failed")
		return
	}
	byID := make(map[int64]APIMessage, len(summaries))
	for _, msg := range summaries {
		byID[msg.ID] = msg
	}
	messages := make([]MessageSummary, 0, len(wantIDs))
	for _, id := range wantIDs {
		msg, ok := byID[id]
		if !ok {
			continue
		}
		messages = append(messages, toMessageSummary(msg))
	}
	if !s.maskMessageSummaries(w, r, messages, nil) {
		return
	}
	hydrationDuration := time.Since(hydrationStarted)

	writeJSON(w, http.StatusOK, similarSearchResponse{
		SeedMessageID: seedID,
		Returned:      len(messages),
		Accelerator:   searchMeta.Accelerator,
		Generation: hybridGenerationSummary{
			ID:          int64(active.ID),
			Model:       active.Model,
			Dimension:   active.Dimension,
			Fingerprint: active.Fingerprint,
			State:       string(active.State),
		},
		TookMS: time.Since(start).Milliseconds(),
		Timings: similarSearchTimings{
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
			HydrationMS:  hydrationDuration.Milliseconds(),
		},
		Messages: messages,
	})
}

func parseRequiredInt64Query(r *http.Request, name string) (int64, error) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return id, nil
}

func (s *Server) similarSearchFilter(r *http.Request) (vector.Filter, *apiHTTPError) {
	var filter vector.Filter
	scopes, err := parseAccountScopes(r)
	if err != nil {
		return filter, apiHTTPErrorFromParam(err)
	}
	filter.AccountScopes = scopes
	if account := r.URL.Query().Get("account"); account != "" || r.URL.Query().Has("source_id") {
		cliStore, apiErr := s.cliStore()
		if apiErr != nil {
			return filter, apiErr
		}
		scope, err := resolveCLIReadScope(r, cliStore, account, "")
		if err != nil {
			return filter, s.cliScopeError(err)
		}
		filter.SourceIDs = scope.sourceIDs()
	}
	if messageType := strings.TrimSpace(r.URL.Query().Get("message_type")); messageType != "" {
		filter.MessageTypes = []string{strings.ToLower(messageType)}
	}
	if after, ok, err := queryDate(r, "after"); err != nil {
		return filter, apiHTTPErrorFromParam(err)
	} else if ok {
		filter.After = &after
	}
	if before, ok, err := queryDate(r, "before"); err != nil {
		return filter, apiHTTPErrorFromParam(err)
	} else if ok {
		filter.Before = &before
	}
	if hasAttachment, ok, err := queryBool(r, "has_attachment"); err != nil {
		return filter, apiHTTPErrorFromParam(err)
	} else if ok && hasAttachment {
		filter.HasAttachment = &hasAttachment
	}
	return filter, nil
}

func parseAPITime(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse API time %q: %w", value, err)
	}
	return t.UTC(), nil
}

func (s *Server) writeVectorSearchError(ctx context.Context, w http.ResponseWriter, err error, operation string) {
	switch {
	case errors.Is(err, vector.ErrNotEnabled):
		writeError(w, http.StatusServiceUnavailable, "vector_not_enabled",
			"vector search is not configured")
	case errors.Is(err, vector.ErrIndexStale):
		s.writeIndexStale(ctx, w, err)
	case errors.Is(err, vector.ErrIndexBuilding):
		writeError(w, http.StatusServiceUnavailable, "index_building",
			"the initial vector index is still being built")
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		writeError(w, http.StatusServiceUnavailable, "embedding_timeout",
			"the embedding endpoint did not respond in time; retry, or raise [vector.embeddings].timeout")
	case errors.Is(err, vector.ErrIndexScopeMismatch):
		writeError(w, http.StatusBadRequest, "index_scope_mismatch", err.Error())
	default:
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("vector search failed", "operation", operation, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", operation+" failed")
	}
}

// handleListAccounts returns all configured accounts.
func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler_unavailable", "Scheduler not available")
		return
	}

	s.cfgMu.RLock()
	cfgAccounts := make([]config.AccountSchedule, len(s.cfg.Accounts))
	copy(cfgAccounts, s.cfg.Accounts)
	s.cfgMu.RUnlock()

	// Build source ID lookup from the engine (database sources table).
	sourceIDs := make(map[string]int64)
	if engine := s.queryEngineForContext(r.Context()); engine != nil {
		if engineAccounts, err := engine.ListAccounts(r.Context()); err == nil {
			for _, ea := range engineAccounts {
				sourceIDs[ea.Identifier] = ea.ID
			}
		}
	}

	var accounts []AccountInfo

	// Get schedule info from config
	for _, acc := range cfgAccounts {
		info := AccountInfo{
			ID:       sourceIDs[acc.Email],
			Email:    acc.Email,
			Schedule: acc.Schedule,
			Enabled:  acc.Enabled,
		}

		// Add scheduler status
		for _, status := range s.scheduler.Status() {
			if status.Email == acc.Email {
				if !status.LastRun.IsZero() {
					info.LastSyncAt = status.LastRun.UTC().Format(time.RFC3339)
				}
				if !status.NextRun.IsZero() {
					info.NextSyncAt = status.NextRun.UTC().Format(time.RFC3339)
				}
				break
			}
		}

		accounts = append(accounts, info)
	}

	if accounts == nil {
		accounts = []AccountInfo{}
	}

	writeJSON(w, http.StatusOK, AccountListResponse{Accounts: accounts})
}

// handleSourceStatus returns read-only sync status for all matching sources.
func (s *Server) handleSourceStatus(w http.ResponseWriter, r *http.Request) {
	statusStore, ok := s.store.(SourceStatusStore)
	if s.store == nil || !ok {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	sourceType := r.URL.Query().Get("source_type")
	sources, err := statusStore.ListSourcesContext(r.Context(), sourceType)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.logger.Error("failed to list sources for status",
			"source_type", sourceType,
			"error", err,
		)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source status")
		return
	}

	schedules, _, err := s.accountSchedules(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			s.logger.Error("failed to resolve scheduled source", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source status")
		}
		return
	}
	failing := s.syncAlertSnapshot().Failing
	statuses := make([]SourceStatus, 0, len(sources))
	for _, source := range sources {
		if r.Context().Err() != nil {
			return
		}
		status, err := s.sourceStatus(r.Context(), statusStore, source, sources, schedules[source.ID])
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			s.logger.Error("failed to build source sync status",
				"source_id", source.ID,
				"source_type", source.SourceType,
				"identifier", source.Identifier,
				"error", err,
			)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source status")
			return
		}
		applyFailingSource(&status, failing)
		statuses = append(statuses, status)
	}

	writeJSON(w, http.StatusOK, SourceStatusResponse{Sources: statuses})
}

// accountSchedules returns the scheduled accounts that sync each source, and
// the scheduled accounts that have no source yet.
func (s *Server) accountSchedules(ctx context.Context) (schedules map[int64][]AccountStatus, missing []AccountStatus, err error) {
	if s.scheduler == nil {
		return nil, nil, nil
	}
	accounts := s.scheduler.Status()
	if len(accounts) == 0 {
		return nil, nil, nil
	}
	resolver, ok := s.store.(scheduleSourceResolver)
	if !ok {
		return nil, nil, errors.New("store cannot resolve scheduled sources")
	}
	schedules = make(map[int64][]AccountStatus)
	for _, scheduled := range accounts {
		matches, err := resolver.GetSourcesByIdentifierOrDisplayNameContext(ctx, scheduled.Email)
		if err != nil {
			return nil, nil, err
		}
		matches, retired := scheduler.SelectSyncSources(matches, scheduled.Email)
		if len(matches) == 0 && !retired {
			missing = append(missing, scheduled)
		}
		for _, match := range matches {
			schedules[match.ID] = append(schedules[match.ID], scheduled)
		}
	}
	return schedules, missing, nil
}

// scheduledSources reports which sources an account or generic job syncs, and
// the scheduled ones with no source yet: some importers fail before creating one.
func (s *Server) scheduledSources(ctx context.Context, sources []*store.Source) (scheduled map[int64]bool, missing []freshness.LoopBehindSource, err error) {
	schedules, accounts, err := s.accountSchedules(ctx)
	if err != nil || s.scheduler == nil {
		return nil, nil, err
	}
	addMissing := func(sourceType, identifier, lastError string) {
		hint := "Its scheduled sync hasn't saved anything yet."
		if lastError != "" {
			// Sources cannot show this account, so its error appears nowhere else.
			hint = "Its scheduled sync failed: " + lastError
		}
		missing = append(missing, freshness.LoopBehindSource{SourceType: sourceType, Identifier: identifier, Hint: hint})
	}
	for _, account := range accounts {
		// The scheduler syncs an account without a source as Gmail.
		addMissing(sourceTypeGmail, account.Email, account.LastError)
	}
	hasSource := make(map[string]bool, len(sources))
	for _, source := range sources {
		if job, ok := SchedulerJobNameForSource(source.SourceType, source.Identifier); ok {
			hasSource[job] = true
		}
	}
	for _, job := range s.scheduler.JobStatus() {
		if job.Name == InlineJobName {
			// This job syncs every account in the config, so check each one.
			for _, account := range s.cfg.Inline.Accounts {
				if !slices.ContainsFunc(sources, func(source *store.Source) bool {
					return source.SourceType == sourceTypeInline && source.Identifier == account.Identifier
				}) {
					addMissing(sourceTypeInline, account.Identifier, job.LastError)
				}
			}
		} else if !hasSource[job.Name] {
			kind, identifier, _ := strings.Cut(job.Name, ":")
			addMissing(strings.ReplaceAll(kind, "-", "_"), cmp.Or(identifier, job.Name), job.LastError)
		}
	}
	scheduled = make(map[int64]bool, len(sources))
	for _, source := range sources {
		scheduling := s.sourceScheduling(source.SourceType, source.Identifier, sources)
		scheduled[source.ID] = len(schedules[source.ID]) > 0 ||
			scheduling.kind == sourceScheduleGeneric && s.scheduler.IsJobScheduled(scheduling.jobName)
	}
	return scheduled, missing, nil
}

// sourceScheduling restricts the singleton Messages job to its import target
// and the singleton Inline job to the accounts in the config.
func (s *Server) sourceScheduling(sourceType, identifier string, sources []*store.Source) sourceScheduleClassification {
	scheduling := classifySourceScheduling(sourceType, identifier)
	if sourceType == sourceTypeInline && s.cfg.GetInlineAccount(identifier) == nil {
		// Inline accounts can be scheduled, but no job syncs this one.
		return sourceScheduleClassification{kind: sourceScheduleGeneric}
	}
	if sourceType != "apple_messages" {
		return scheduling
	}
	var messagesSources []*store.Source
	for _, source := range sources {
		if source.SourceType == "apple_messages" {
			messagesSources = append(messagesSources, source)
		}
	}
	selected := store.SelectImessageSource(messagesSources)
	if selected != nil && selected.Identifier == identifier || selected == nil && identifier == "local" {
		return scheduling
	}
	return sourceScheduleClassification{kind: sourceScheduleNonSchedulable}
}

func (s *Server) scheduleSelectsSource(ctx context.Context, label string, source *store.Source) (bool, error) {
	resolver, ok := s.store.(scheduleSourceResolver)
	if !ok {
		return false, errors.New("store cannot resolve scheduled sources")
	}
	matches, err := resolver.GetSourcesByIdentifierOrDisplayNameContext(ctx, label)
	if err != nil {
		return false, err
	}
	matches, _ = scheduler.SelectSyncSources(matches, label)
	return slices.ContainsFunc(matches, func(match *store.Source) bool { return match.ID == source.ID }), nil
}

func (s *Server) sourceStatus(ctx context.Context, statusStore SourceStatusStore, source *store.Source, sources []*store.Source, schedules []AccountStatus) (SourceStatus, error) {
	status := SourceStatus{
		ID:         source.ID,
		SourceType: source.SourceType,
		Identifier: source.Identifier,
		Retired:    source.MergedIntoSourceID != 0,
		UpdatedAt:  source.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if source.DisplayName.Valid {
		status.DisplayName = new(source.DisplayName.String)
	}
	if source.LastSyncAt.Valid {
		status.LastSyncAt = nullableTimePtr(source.LastSyncAt.Time)
	}

	active, err := statusStore.GetActiveSyncReadOnly(ctx, source.ID)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return SourceStatus{}, fmt.Errorf("get active sync: %w", err)
	}
	status.ActiveSync = syncRunStatus(active)
	if err := s.hydrateSyncRunStatus(ctx, statusStore, status.ActiveSync); err != nil {
		return SourceStatus{}, err
	}
	scheduling := s.sourceScheduling(source.SourceType, source.Identifier, sources)
	schedulerRunning := false
	if s.scheduler != nil {
		switch scheduling.kind {
		case sourceScheduleGeneric:
			schedulerRunning = s.applyGenericJobStatus(&status, scheduling.jobName)
		case sourceScheduleAccount:
			for _, scheduled := range schedules {
				status.Scheduled = true
				status.Schedule = scheduled.Schedule
				status.SchedulerLastError = scheduled.LastError
				schedulerRunning = scheduled.Running
				if !scheduled.NextRun.IsZero() {
					status.NextSyncAt = nullableTimePtr(scheduled.NextRun)
				}
				applySchedulerQueueState(&status, scheduled.Queued, scheduled.Pending, scheduled.StartedAt, scheduled.QueuedAt)
				if schedulerRunning || status.SchedulerQueued || status.SchedulerPending {
					break
				}
			}
		case sourceScheduleNonSchedulable:
		}
	}
	configFilterReason := s.cfg.SourceFilterReason(source.SourceType, source.Identifier)
	switch {
	case scheduling.kind == sourceScheduleNonSchedulable:
		status.SyncUnavailableReason = "source_not_schedulable"
	case status.Retired:
		clearScheduledStatus(&status)
		status.SyncUnavailableReason = "source_not_schedulable"
	case source.HistoryOnly:
		clearScheduledStatus(&status)
		status.SyncUnavailableReason = "history_only"
	case source.ReanchorRequired:
		clearScheduledStatus(&status)
		status.SyncUnavailableReason = syncalert.AttentionReasonReanchorRequired
		status.SyncUnavailableHint = syncalert.ReanchorHint(source.ID, source.Identifier)
	case configFilterReason != "":
		clearScheduledStatus(&status)
		status.SyncUnavailableReason = configFilterReason
		status.SyncUnavailableHint = syncalert.ConfigFilterHint(source.ID, source.SourceType, source.Identifier, configFilterReason)
	case status.ActiveSync != nil:
		status.SyncUnavailableReason = "sync_already_running"
	case schedulerRunning || status.SchedulerQueued || status.SchedulerPending:
		status.SyncUnavailableReason = "sync_already_running"
	case s.scheduler == nil:
		status.SyncUnavailableReason = "scheduler_unavailable"
	case !status.Scheduled:
		status.SyncUnavailableReason = "sync_not_configured"
	default:
		status.CanSync = true
	}

	// Webhook runs record single changes between polling syncs. Leave them out
	// so a recent webhook run cannot hide a failing polling sync.
	latest, err := statusStore.GetLatestSyncExcludingTypeContext(ctx, source.ID, meta.WebhookSyncType)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return SourceStatus{}, fmt.Errorf("get latest sync: %w", err)
	}
	status.LatestSync = syncRunStatus(latest)
	status.NeedsSignIn = s.gmailNeedsSignIn(source, latest)
	if err := s.hydrateSyncRunStatus(ctx, statusStore, status.LatestSync); err != nil {
		return SourceStatus{}, err
	}

	lastSync := statusStore.GetLastSuccessfulSyncExcludingTypeContext
	if source.SourceType == "discord" {
		lastSync = statusStore.GetLastErrorFreeSyncExcludingTypeContext
	}
	lastSuccessful, err := lastSync(ctx, source.ID, meta.WebhookSyncType)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return SourceStatus{}, fmt.Errorf("get last successful sync: %w", err)
	}
	status.LastSuccessfulSync = syncRunStatus(lastSuccessful)
	if err := s.hydrateSyncRunStatus(ctx, statusStore, status.LastSuccessfulSync); err != nil {
		return SourceStatus{}, err
	}

	mail := mailSourceTypes[source.SourceType]
	if !mail {
		// MBOX imports accept any source type.
		if mail, err = statusStore.HasMailImportsContext(ctx, source.ID); err != nil {
			return SourceStatus{}, err
		}
	}
	if mail || source.SourceType == "discord_package" {
		summary, err := statusStore.SummarizeUnresolved(ctx, source.ID)
		if err != nil {
			return SourceStatus{}, fmt.Errorf("summarize unresolved items: %w", err)
		}
		if len(summary.Groups) > 0 {
			status.Unresolved = &UnresolvedSummary{Total: summary.Messages, AttachmentsDir: s.cfg.AttachmentsDir(), RemoteImagesOff: summary.PendingImages && !s.cfg.Sync.ArchiveRemoteImages, FromImports: summary.FromImports, FromPst: summary.FromPst, FromSyncs: summary.FromSyncs, ImportsNeedAttachments: summary.ImportsNeedAttachments}
			for _, group := range summary.Groups {
				status.Unresolved.Groups = append(status.Unresolved.Groups, UnresolvedGroup{Cause: group.Cause, Count: group.Count, Examples: group.Examples})
			}
		}
	}
	return status, nil
}

var mailSourceTypes = map[string]bool{
	sourceTypeGmail: true, "": true, "imap": true, "msmail": true, // "" is a legacy Gmail source
	"mbox": true, "hey": true, "google-groups": true, "eml": true, "maildir": true, "pst": true,
}

// applyFailingSource marks status when its source is in the failing list.
func applyFailingSource(status *SourceStatus, failing []syncalert.Source) {
	for _, src := range failing {
		if src.SourceType == status.SourceType && src.Identifier == status.Identifier {
			status.ConsecutiveFailures = src.ConsecutiveFailures
			status.FailingSince = nullableTimePtr(src.FailingSince)
			return
		}
	}
}

func clearScheduledStatus(status *SourceStatus) {
	status.Scheduled = false
	status.Schedule = ""
	status.NextSyncAt = nil
	status.SchedulerLastError = ""
	status.SchedulerQueued = false
	status.SchedulerQueuedAt = nil
	status.SchedulerPending = false
	status.SchedulerStartedAt = nil
}

// applyGenericJobStatus populates status.Scheduled/Schedule/SchedulerLastError/
// NextSyncAt from the scheduler's generic-job state (see
// SchedulerJobNameForSource) when source's type is driven by one of those
// jobs rather than the account scheduler. It reports whether that job is
// currently running (false if no matching job exists).
func (s *Server) applyGenericJobStatus(status *SourceStatus, jobName string) bool {
	for _, job := range s.scheduler.JobStatus() {
		if job.Name != jobName {
			continue
		}
		status.Scheduled = true
		status.Schedule = job.Schedule
		status.SchedulerLastError = job.LastError
		if !job.NextRun.IsZero() {
			status.NextSyncAt = nullableTimePtr(job.NextRun)
		}
		applySchedulerQueueState(status, job.Queued, job.Pending, job.StartedAt, job.QueuedAt)
		return job.Running
	}
	return false
}

func applySchedulerQueueState(status *SourceStatus, queued, pending bool, startedAt, queuedAt time.Time) {
	if queued && !queuedAt.IsZero() {
		status.SchedulerQueuedAt = nullableTimePtr(queuedAt)
	}
	status.SchedulerQueued = queued
	status.SchedulerPending = pending
	if !startedAt.IsZero() {
		status.SchedulerStartedAt = nullableTimePtr(startedAt)
	}
}

func (s *Server) hydrateSyncRunStatus(ctx context.Context, statusStore SourceStatusStore, status *SyncRunStatus) error {
	if status == nil {
		return nil
	}

	skippedCount, err := statusStore.CountSyncRunItemsContext(ctx, status.ID, store.SyncRunItemStatusSkipped)
	if err != nil {
		return fmt.Errorf("count skipped sync items: %w", err)
	}
	status.SkippedCount = skippedCount

	items, err := statusStore.ListSyncRunItemsContext(ctx, status.ID, store.SyncRunItemStatusError, store.SyncRunItemErrorDisplayLimit)
	if err != nil {
		return fmt.Errorf("list sync item errors: %w", err)
	}
	status.ItemErrors = syncRunItemStatuses(items)
	return nil
}

func syncRunStatus(run *store.SyncRun) *SyncRunStatus {
	if run == nil {
		return nil
	}

	status := &SyncRunStatus{
		ID:                run.ID,
		SourceID:          run.SourceID,
		StartedAt:         run.StartedAt.UTC().Format(time.RFC3339),
		Status:            run.Status,
		MessagesProcessed: run.MessagesProcessed,
		MessagesAdded:     run.MessagesAdded,
		MessagesUpdated:   run.MessagesUpdated,
		ErrorsCount:       run.ErrorsCount,
	}
	if run.CompletedAt.Valid {
		status.CompletedAt = nullableTimePtr(run.CompletedAt.Time)
	}
	if run.ErrorMessage.Valid && !run.PausedForChange() {
		status.ErrorMessage = new(run.ErrorMessage.String)
	}
	return status
}

func syncRunItemStatuses(items []store.SyncRunItem) []SyncRunItemStatus {
	if len(items) == 0 {
		return nil
	}
	out := make([]SyncRunItemStatus, len(items))
	for i, item := range items {
		out[i] = SyncRunItemStatus{
			SourceMessageID: item.SourceMessageID,
			Phase:           item.Phase,
			ErrorKind:       item.ErrorKind,
			ErrorMessage:    item.ErrorMessage,
			CreatedAt:       item.CreatedAt.UTC().Format(time.RFC3339),
		}
	}
	return out
}

// handleTriggerSync manually triggers a sync for an account.
func (s *Server) handleTriggerSync(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler_unavailable", "Scheduler not available")
		return
	}

	account := r.PathValue("account")
	if account == "" {
		writeError(w, http.StatusBadRequest, "missing_account", "Account email is required")
		return
	}
	sourceType := r.URL.Query().Get("source_type")
	security, _ := securityFromRequest(r)
	manual := security.auth.Mode == AuthModeSession || security.auth.Mode == AuthModeLoopback && requestOriginMatches(r, security.scheme, security.host)

	var sources []*store.Source
	if sourceType == "apple_messages" {
		statusStore, ok := s.store.(SourceStatusStore)
		if !ok {
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source scheduling")
			return
		}
		var err error
		sources, err = statusStore.ListSourcesContext(r.Context(), sourceType)
		if err != nil {
			s.logger.Error("failed to select scheduled source", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source scheduling")
			return
		}
	}
	scheduling := s.sourceScheduling(sourceType, account, sources)
	switch scheduling.kind {
	case sourceScheduleNonSchedulable:
		writeError(w, http.StatusBadRequest, "source_not_schedulable", "Source type cannot be scheduled: "+sourceType)
		return
	case sourceScheduleGeneric:
		if sourceType == "beeper" {
			if statusStore, ok := s.store.(SourceStatusStore); ok {
				beeperSources, err := statusStore.ListSourcesContext(r.Context(), "beeper")
				if err != nil {
					s.logger.Error("failed to inspect beeper source state", "error", err)
					writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source status")
					return
				}
				for _, src := range beeperSources {
					if src.Identifier == account || (src.Alias != "" && strings.EqualFold(src.Alias, account)) {
						if src.HistoryOnly {
							writeError(w, http.StatusConflict, "history_only",
								fmt.Sprintf("Beeper source %d is history-only; run 'msgvault update-account --source-id %d --history-only=false' to resume syncing", src.ID, src.ID))
							return
						}
						if src.ReanchorRequired {
							writeError(w, http.StatusConflict, syncalert.AttentionReasonReanchorRequired,
								"Beeper source requires re-anchor. "+syncalert.ReanchorHint(src.ID, src.Identifier))
							return
						}
						if filterReason := s.cfg.SourceFilterReason(src.SourceType, src.Identifier); filterReason != "" {
							writeError(w, http.StatusConflict, filterReason,
								syncalert.ConfigFilterHint(src.ID, src.SourceType, src.Identifier, filterReason))
							return
						}
						break
					}
				}
			}
		}
		if !s.scheduler.IsJobScheduled(scheduling.jobName) {
			writeError(w, http.StatusNotFound, "not_found", "Account is not scheduled: "+account)
			return
		}
		disp, err := s.scheduler.StartJob(scheduling.jobName, manual)
		if err != nil {
			s.logger.Error("failed to trigger generic sync job",
				"job", scheduling.jobName, "identifier", account, "error", err)
			writeError(w, http.StatusConflict, "sync_error", err.Error())
			return
		}
		s.logger.Info("generic sync triggered via API",
			"job", scheduling.jobName, "identifier", account, "disposition", disp)
		var message string
		switch disp {
		case scheduler.JobStarted:
			message = "Sync started for " + account
		case scheduler.JobPending:
			message = "Sync already running for " + account + "; one follow-up run queued"
		default:
			message = "Sync for " + account + " is already queued or has a follow-up pending; request merged, no additional run"
		}
		writeJSON(w, http.StatusAccepted, TriggerSyncResponse{
			Status:      "accepted",
			Message:     message,
			Disposition: string(disp),
		})
		return
	case sourceScheduleAccount:
		label := account
		if resolver, ok := s.store.(scheduleSourceResolver); ok && (sourceType != "" || !s.scheduler.IsScheduled(account)) {
			matches, err := resolver.GetSourcesByIdentifierOrDisplayNameContext(r.Context(), account)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source scheduling")
				return
			}
			for _, source := range matches {
				if (sourceType != "" && source.SourceType != sourceType) || classifySourceScheduling(source.SourceType, source.Identifier).kind != sourceScheduleAccount || !strings.EqualFold(source.Identifier, account) || source.MergedIntoSourceID != 0 {
					continue
				}
				label = ""
				for _, scheduled := range s.scheduler.Status() {
					selected, err := s.scheduleSelectsSource(r.Context(), scheduled.Email, source)
					if err != nil {
						writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve source scheduling")
						return
					}
					if selected {
						label = scheduled.Email
						break
					}
				}
				break
			}
		}
		if label == "" || !s.scheduler.IsScheduled(label) {
			writeError(w, http.StatusNotFound, "not_found", "Account is not scheduled: "+account)
			return
		}
		if err := s.scheduler.TriggerSync(label, manual); err != nil {
			s.logger.Error("failed to trigger sync", "account", account, "error", err)
			writeError(w, http.StatusConflict, "sync_error", err.Error())
			return
		}
		s.logger.Info("sync triggered via API", "account", account)
		writeJSON(w, http.StatusAccepted, TriggerSyncResponse{
			Status:  "accepted",
			Message: "Sync started for " + account,
		})
	}
}

// handleSchedulerStatus returns the scheduler status.
func (s *Server) handleSchedulerStatus(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler_unavailable", "Scheduler not available")
		return
	}

	statuses := s.scheduler.Status()
	if statuses == nil {
		statuses = []AccountStatus{}
	}

	writeJSON(w, http.StatusOK, SchedulerStatusResponse{
		Running:  s.scheduler.IsRunning(),
		Accounts: statuses,
	})
}

// tokenFile represents the on-disk token format (matches oauth package).
type tokenFile struct {
	oauth2.Token

	Scopes   []string `json:"scopes,omitempty"`
	TenantID string   `json:"tenant_id,omitempty"`
	ClientID string   `json:"client_id,omitempty"`
}

type TokenUploadRequest struct {
	AccessToken  string    `json:"access_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry,omitzero"`
	Scopes       []string  `json:"scopes,omitempty"`
	TenantID     string    `json:"tenant_id,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
}

// handleUploadToken accepts a token from a remote client and saves it.
// POST /api/v1/auth/token/{email}.
func (s *Server) handleUploadToken(w http.ResponseWriter, r *http.Request) {
	email := r.PathValue("email")
	if email == "" {
		writeError(w, http.StatusBadRequest, "missing_email", "Email address is required")
		return
	}

	// Validate email format (basic check)
	if !strings.Contains(email, "@") || !strings.Contains(email, ".") {
		writeError(w, http.StatusBadRequest, "invalid_email", "Invalid email format")
		return
	}

	// Read and validate token JSON
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1MB limit
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", "Failed to read request body")
		return
	}

	var tf tokenFile
	if err := json.Unmarshal(body, &tf); err != nil {
		s.logger.Warn("invalid token JSON", "error", err)
		writeError(w, http.StatusBadRequest, "invalid_json", "Invalid token JSON format")
		return
	}

	// Validate token has required fields
	if tf.RefreshToken == "" {
		writeError(w, http.StatusBadRequest, "invalid_token", "Token must include refresh_token")
		return
	}

	data, err := json.Marshal(tf, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to serialize token")
		return
	}
	if err := oauth.NewTokenStore(s.cfg.TokensDir(), s.cfg.OAuth.Tokens).Write(r.Context(), email, data); err != nil {
		s.logger.Error("failed to save uploaded token", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to save token")
		return
	}

	s.logger.Info("token uploaded via API", "email", email)
	writeJSON(w, http.StatusCreated, StatusMessageResponse{
		Status:  "created",
		Message: "Token saved for " + email,
	})
}

// AddAccountRequest represents a request to add an account to the config.
type AddAccountRequest struct {
	Email    string `json:"email"`
	Schedule string `json:"schedule"` // Cron expression, defaults to "0 2 * * *"
	Enabled  bool   `json:"enabled"`  // Defaults to true
}

// handleAddAccount adds an account to the config file.
// POST /api/v1/accounts.
func (s *Server) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	var req AddAccountRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		s.logger.Warn("invalid account request JSON", "error", err)
		writeError(w, http.StatusBadRequest, "invalid_json", "Invalid request JSON format")
		return
	}
	if !requireSingleJSONValue(w, dec, "invalid_json") {
		return
	}

	// Validate email
	if req.Email == "" {
		writeError(w, http.StatusBadRequest, "missing_email", "Email is required")
		return
	}
	// An IMAP account is registered under its server URL, whose host needs no dot.
	imapConfig, imapErr := imapclient.ParseIdentifier(req.Email)
	isIMAP := imapErr == nil && imapConfig.Host != "" && imapConfig.Username != ""
	if !isIMAP && (!strings.Contains(req.Email, "@") || !strings.Contains(req.Email, ".")) {
		writeError(w, http.StatusBadRequest, "invalid_email", "Invalid email format")
		return
	}

	// Set defaults
	if req.Schedule == "" {
		req.Schedule = "0 2 * * *" // Default: 2am daily
	}
	req.Enabled = true // Always enable — caller is export-token registering for sync

	// Validate cron expression before persisting
	if err := scheduler.ValidateCronExpr(req.Schedule); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_schedule", err.Error())
		return
	}

	s.cfgMu.Lock()
	snapshot, persisted, err := s.readPersistedSettings()
	if err != nil {
		s.cfgMu.Unlock()
		s.logger.Error("failed to read config", "error", err)
		writeError(w, http.StatusInternalServerError, "save_error", fmt.Errorf("%w: %w", config.ErrSaveRefused, err).Error())
		return
	}
	for _, account := range persisted.Accounts {
		if account.Email == req.Email && account.Schedule != "" {
			s.cfgMu.Unlock()
			writeJSON(w, http.StatusOK, StatusMessageResponse{Status: "exists", Message: "Account already configured for " + req.Email})
			return
		}
	}

	// Preserve clients saved by sign-in since the daemon started.
	currentClients := s.cfg.ReloadMailClients()
	s.cfg.OAuth.ClientSecrets = currentClients.OAuth.ClientSecrets
	s.cfg.OAuth.ClientSecretsCommand = currentClients.OAuth.ClientSecretsCommand
	s.cfg.Microsoft.ClientID = currentClients.Microsoft.ClientID
	_, err = config.EditMailAccountSync(s.cfg.ConfigFilePath(), snapshot.ETag, req.Email, config.MailAccountSync{Schedule: req.Schedule, Enabled: req.Enabled})
	if err != nil {
		if errors.Is(err, config.ErrConfigChanged) {
			s.settingsPendingRestart.Store(true)
		}
		s.cfgMu.Unlock()
		s.logger.Error("failed to save config", "error", err)
		message := "Failed to save configuration"
		if errors.Is(err, config.ErrSaveRefused) {
			message = err.Error()
		}
		writeError(w, http.StatusInternalServerError, "save_error", message)
		return
	}
	// Only the newly registered schedule becomes live. Other saved changes
	// remain pending until restart.
	index := slices.IndexFunc(s.cfg.Accounts, func(acc config.AccountSchedule) bool { return acc.Email == req.Email })
	if index >= 0 {
		s.cfg.Accounts[index].Schedule = req.Schedule
		s.cfg.Accounts[index].Enabled = req.Enabled
	} else {
		s.cfg.Accounts = append(s.cfg.Accounts, config.AccountSchedule{Email: req.Email, Schedule: req.Schedule, Enabled: req.Enabled})
	}
	s.cfgMu.Unlock()

	// Register with live scheduler (best-effort — config is already saved)
	if s.scheduler != nil {
		if err := s.scheduler.AddAccount(req.Email, req.Schedule); err != nil {
			s.logger.Warn("account saved but scheduler registration failed",
				"email", req.Email, "error", err)
		}
	}

	s.logger.Info("account added via API", "email", req.Email, "schedule", req.Schedule)
	writeJSON(w, http.StatusCreated, StatusMessageResponse{
		Status:  "created",
		Message: "Account added for " + req.Email,
	})
}

// ============================================================================
// Raw SQL Query Endpoint
// ============================================================================

type QueryRequest struct {
	SQL   string `json:"sql"`
	Fresh *bool  `json:"fresh,omitempty"`
}

// ErrSQLQueryEngineUnavailable is returned when a raw SQL request has no
// analytics engine. Callers outside the API package use this sentinel so the
// handler can preserve its 503 engine-unavailable response.
var ErrSQLQueryEngineUnavailable = errors.New("SQL query requires DuckDB engine (analytics cache may not be built)")
var ErrCacheBuildUnavailable = errors.New("analytics cache build unavailable")

// AnalyticsInitializingMessage identifies a temporary startup failure.
const AnalyticsInitializingMessage = "Analytics engine is initializing"

// handleQuery executes a raw SQL query against DuckDB views.
// POST /api/v1/query.
func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	s.handleSQLQuery(w, r, false)
}

func (s *Server) handleArchiveQuery(w http.ResponseWriter, r *http.Request) {
	s.handleSQLQuery(w, r, true)
}

func (s *Server) handleSQLQuery(w http.ResponseWriter, r *http.Request, archiveOnly bool) {
	var req QueryRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "Invalid request body")
		return
	}
	if !requireSingleJSONValue(w, dec, "invalid_json") {
		return
	}
	if req.SQL == "" {
		writeError(w, http.StatusBadRequest, "missing_sql", "Field 'sql' is required")
		return
	}
	// Reject writes and multi-statement input before execution. The engine
	// enforces this too (for in-process callers), but checking here guarantees
	// the endpoint contract and returns a clear 400 without touching the query
	// runner.
	if err := readonly.EnsureReadOnly(req.SQL); err != nil {
		writeError(w, http.StatusBadRequest, "not_read_only", err.Error())
		return
	}
	fresh := false
	if req.Fresh != nil {
		fresh = *req.Fresh
	}
	if values, present := r.URL.Query()["fresh"]; present {
		if len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_fresh", "Specify fresh once")
			return
		}
		parsed, err := strconv.ParseBool(values[0])
		if err != nil || (req.Fresh != nil && parsed != *req.Fresh) {
			writeError(w, http.StatusBadRequest, "invalid_fresh", "Invalid or conflicting fresh value")
			return
		}
		fresh = parsed
	}

	// Startup already owns cache recovery. Keep serving an installed SQL
	// engine, but do not start a duplicate build while it is unavailable.
	if s.analyticsCacheInitializingForContext(r.Context()) {
		if _, usable := s.queryEngineForContext(r.Context()).(query.SQLQuerier); !usable {
			writeError(w, http.StatusServiceUnavailable, "engine_unavailable", AnalyticsInitializingMessage)
			return
		}
	}

	var result *query.QueryResult
	var accepted *CacheBuildAccepted
	var err error
	if archiveOnly {
		if s.archiveSQLQueryRunner == nil {
			err = ErrSQLQueryEngineUnavailable
		} else {
			result, accepted, err = s.archiveSQLQueryRunner(r.Context(), req.SQL, fresh)
		}
	} else if s.sqlQueryRunner != nil {
		result, accepted, err = s.sqlQueryRunner(r.Context(), req.SQL, fresh)
	} else {
		result, err = s.runSQLQuery(r.Context(), req.SQL)
	}
	if err != nil {
		if errors.Is(err, ErrCacheBuildUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "cache_build_unavailable", err.Error())
			return
		}
		if errors.Is(err, ErrSQLQueryEngineUnavailable) {
			message := ErrSQLQueryEngineUnavailable.Error()
			if s.analyticsModeForContext(r.Context()) == AnalyticsModePostgres {
				message = "SQL queries require a SQLite archive; this archive uses PostgreSQL"
			}
			writeError(w, http.StatusServiceUnavailable, "engine_unavailable", message)
			return
		}
		if s.writeIfContextError(w, err) {
			return
		}
		if errors.Is(err, readonly.ErrQueryNotReadOnly) {
			writeError(w, http.StatusBadRequest, "not_read_only", err.Error())
			return
		}
		if errors.Is(err, query.ErrSQLResultTooLarge) {
			writeError(w, http.StatusBadRequest, "result_too_large", query.ErrSQLResultTooLarge.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "query_error", err.Error())
		return
	}
	if accepted != nil {
		writeJSON(w, http.StatusAccepted, accepted)
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleCacheBuildStatus(w http.ResponseWriter, r *http.Request) {
	if s.cacheBuildStatusReader == nil {
		writeError(w, http.StatusServiceUnavailable, "cache_build_unavailable", "Analytics cache build status unavailable")
		return
	}
	status, ok := s.cacheBuildStatusReader(r.PathValue("job_id"))
	if !ok {
		writeError(w, http.StatusNotFound, "cache_build_not_found", "Analytics cache build not found")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) runSQLQuery(ctx context.Context, sql string) (*query.QueryResult, error) {
	if s.analyticsInitializingForContext(ctx) {
		return nil, ErrSQLQueryEngineUnavailable
	}
	querier, ok := s.queryEngineForContext(ctx).(query.SQLQuerier)
	if !ok {
		return nil, ErrSQLQueryEngineUnavailable
	}
	return querier.QuerySQL(ctx, sql)
}

func (s *Server) writeIfAnalyticsInitializing(ctx context.Context, w http.ResponseWriter) bool {
	if !s.analyticsInitializingForContext(ctx) {
		return false
	}
	writeError(w, http.StatusServiceUnavailable, "engine_unavailable", AnalyticsInitializingMessage)
	return true
}

// ============================================================================
// TUI Aggregate Endpoints
// ============================================================================

// AggregateResponse represents aggregate query results.
type AggregateResponse struct {
	IndexState       string             `json:"index_state,omitempty"`
	ViewType         string             `json:"view_type"`
	Rows             []AggregateRowJSON `json:"rows"`
	AppliedSourceIDs []int64            `json:"applied_source_ids,omitempty"`
}

// AggregateRowJSON represents a single aggregate row in JSON format.
type AggregateRowJSON struct {
	Key             string `json:"key"`
	Count           int64  `json:"count"`
	TotalSize       int64  `json:"total_size"`
	AttachmentSize  int64  `json:"attachment_size"`
	AttachmentCount int64  `json:"attachment_count"`
	TotalUnique     int64  `json:"total_unique"`
}

// TotalStatsResponse represents detailed stats with filters.
//
// MessageCount is the total over the filtered population; unless the request
// sets hide_deleted=true it includes messages deleted from their source
// account (the archive retains them). ActiveMessages and
// SourceDeletedMessages break that total into its two populations so a client
// can label it rather than guess which semantic the number carries.
type TotalStatsResponse struct {
	IndexState            string  `json:"index_state,omitempty"`
	MessageCount          int64   `json:"message_count"`
	ActiveMessages        int64   `json:"active_messages"`
	SourceDeletedMessages int64   `json:"source_deleted_messages"`
	TotalSize             int64   `json:"total_size"`
	AttachmentCount       int64   `json:"attachment_count"`
	AttachmentSize        int64   `json:"attachment_size"`
	LabelCount            int64   `json:"label_count"`
	AccountCount          int64   `json:"account_count"`
	AppliedSearchScope    *bool   `json:"applied_search_scope,omitzero" nullable:"false"`
	AppliedSourceIDs      []int64 `json:"applied_source_ids,omitempty"`
}

// SearchFastResponse represents fast search results with stats.
type SearchFastResponse struct {
	HasMore          bool                `json:"has_more,omitzero"`
	Conversations    []ConversationHit   `json:"conversations,omitzero"`
	Warnings         []string            `json:"warnings,omitempty"`
	IndexState       string              `json:"index_state,omitempty"`
	Query            string              `json:"query"`
	Messages         []MessageSummary    `json:"messages"`
	TotalCount       int64               `json:"total_count"`
	Stats            *TotalStatsResponse `json:"stats,omitzero" nullable:"false"`
	AppliedSourceIDs []int64             `json:"applied_source_ids,omitempty"`
	Hints            []query.SearchHint  `json:"hints,omitempty"`
}

type TextConversationRow struct {
	ConversationID   int64  `json:"conversation_id"`
	Title            string `json:"title"`
	SourceType       string `json:"source_type"`
	MessageCount     int64  `json:"message_count"`
	ParticipantCount int64  `json:"participant_count"`
	LastMessageAt    string `json:"last_message_at,omitempty"`
	LastPreview      string `json:"last_preview"`
}

type TextConversationsResponse struct {
	CacheRevision string                `json:"cache_revision"`
	Count         int                   `json:"count"`
	HasMore       bool                  `json:"has_more"`
	Offset        int                   `json:"offset"`
	Limit         int                   `json:"limit"`
	Conversations []TextConversationRow `json:"conversations"`
}

type TextMessagesResponse struct {
	CacheRevision string                 `json:"cache_revision"`
	Count         int                    `json:"count"`
	HasMore       bool                   `json:"has_more"`
	Offset        int                    `json:"offset"`
	Limit         int                    `json:"limit"`
	Messages      []query.MessageSummary `json:"messages"`
}

type TextSearchResponse struct {
	AppliedSourceID *int64                 `json:"applied_source_id,omitzero" nullable:"false"`
	Count           int                    `json:"count"`
	HasMore         bool                   `json:"has_more"`
	Offset          int                    `json:"offset"`
	Limit           int                    `json:"limit"`
	Messages        []query.MessageSummary `json:"messages"`
}

// aggregateViewTypes are the accepted view_type values, surfaced in 400 messages.
var aggregateViewTypes = []string{
	"senders", "sender_names", "recipients", "recipient_names",
	"domains", aggregateViewLabels, aggregateViewLists, "time",
}

func invalidAggregateViewTypeMessage() string {
	return "Invalid view_type. Must be one of: " + strings.Join(aggregateViewTypes, ", ")
}

const (
	aggregateViewLabels = "labels"
	aggregateViewLists  = "lists"
)

// parseViewType parses a view type string into query.ViewType.
func parseViewType(s string) (query.ViewType, bool) {
	switch strings.ToLower(s) {
	case "senders":
		return query.ViewSenders, true
	case "sender_names":
		return query.ViewSenderNames, true
	case "recipients":
		return query.ViewRecipients, true
	case "recipient_names":
		return query.ViewRecipientNames, true
	case "domains":
		return query.ViewDomains, true
	case aggregateViewLabels:
		return query.ViewLabels, true
	case aggregateViewLists:
		return query.ViewLists, true
	case "time":
		return query.ViewTime, true
	default:
		return query.ViewSenders, false
	}
}

// viewTypeString converts a query.ViewType to its API string representation.
func viewTypeString(v query.ViewType) string {
	switch v {
	case query.ViewSenders:
		return "senders"
	case query.ViewSenderNames:
		return "sender_names"
	case query.ViewRecipients:
		return "recipients"
	case query.ViewRecipientNames:
		return "recipient_names"
	case query.ViewDomains:
		return "domains"
	case query.ViewLabels:
		return aggregateViewLabels
	case query.ViewLists:
		return aggregateViewLists
	case query.ViewTime:
		return "time"
	default:
		return "unknown"
	}
}

// Accepted values for enum query parameters, surfaced in 400 messages.
var (
	aggregateSortFields = []string{"count", "size", "attachment_size", nameKey}
	messageSortFields   = []string{activityDateField, "size", "subject"}
	textSortFields      = []string{"last_message", "count", "name"}
	sortDirections      = []string{"asc", apiSortDirectionDesc}
	timeGranularities   = []string{"year", "month", "day"}
)

// parseSortField parses an aggregate sort field. ok is false for unknown values.
func parseSortField(s string) (query.SortField, bool) {
	switch strings.ToLower(s) {
	case "count":
		return query.SortByCount, true
	case "size":
		return query.SortBySize, true
	case "attachment_size":
		return query.SortByAttachmentSize, true
	case "name":
		return query.SortByName, true
	default:
		return query.SortByCount, false
	}
}

// parseSortDirection parses a direction string. ok is false for unknown values.
func parseSortDirection(s string) (query.SortDirection, bool) {
	switch strings.ToLower(s) {
	case "asc":
		return query.SortAsc, true
	case apiSortDirectionDesc:
		return query.SortDesc, true
	default:
		return query.SortDesc, false
	}
}

// parseTimeGranularity parses a granularity string. ok is false for unknown values.
func parseTimeGranularity(s string) (query.TimeGranularity, bool) {
	switch strings.ToLower(s) {
	case "year":
		return query.TimeYear, true
	case "month":
		return query.TimeMonth, true
	case "day":
		return query.TimeDay, true
	default:
		return query.TimeMonth, false
	}
}

func parseTextViewType(s string) (query.TextViewType, bool) {
	switch strings.ToLower(s) {
	case textViewConversationsValue:
		return query.TextViewConversations, true
	case "contacts":
		return query.TextViewContacts, true
	case "contact_names":
		return query.TextViewContactNames, true
	case "sources":
		return query.TextViewSources, true
	case aggregateViewLabels:
		return query.TextViewLabels, true
	case "time":
		return query.TextViewTime, true
	default:
		return query.TextViewContacts, false
	}
}

func textViewTypeString(v query.TextViewType) string {
	switch v {
	case query.TextViewConversations:
		return textViewConversationsValue
	case query.TextViewContacts:
		return "contacts"
	case query.TextViewContactNames:
		return "contact_names"
	case query.TextViewSources:
		return "sources"
	case query.TextViewLabels:
		return aggregateViewLabels
	case query.TextViewTime:
		return "time"
	default:
		return "unknown"
	}
}

func parseTextSortField(s string) (query.TextSortField, bool) {
	switch strings.ToLower(s) {
	case "last_message":
		return query.TextSortByLastMessage, true
	case "count":
		return query.TextSortByCount, true
	case "name":
		return query.TextSortByName, true
	default:
		return query.TextSortByLastMessage, false
	}
}

// parseAggregateOptions extracts common aggregate options from query parameters.
// Unparseable integers/dates and unknown enum values return a paramError so the
// handler can reject them with a 400; out-of-range limits are clamped.
func parseAggregateOptions(r *http.Request) (query.AggregateOptions, error) {
	opts := query.DefaultAggregateOptions()
	scopes, err := parseAccountScopes(r)
	if err != nil {
		return opts, err
	}
	opts.AccountScopes = scopes

	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseSortField(v)
		if !ok {
			return opts, enumParamError("sort", v, aggregateSortFields)
		}
		opts.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return opts, enumParamError("direction", v, sortDirections)
		}
		opts.SortDirection = dir
	}
	limit, ok, err := queryInt(r, "limit")
	if err != nil {
		return opts, err
	}
	if ok && limit > 0 {
		opts.Limit = limit
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return opts, enumParamError("time_granularity", v, timeGranularities)
		}
		opts.TimeGranularity = gran
	}
	if sourceID, ok, err := queryInt64(r, "source_id"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceID = &sourceID
	}
	if sourceIDs, ok, err := queryInt64s(r, "source_ids"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceIDs = normalizeSourceIDs(sourceIDs)
	}
	if opts.WithAttachmentsOnly, _, err = queryBool(r, "attachments_only"); err != nil {
		return opts, err
	}
	if opts.HideDeletedFromSource, _, err = queryBool(r, "hide_deleted"); err != nil {
		return opts, err
	}
	if v := r.URL.Query().Get("search_query"); v != "" {
		if parsed := search.ParseOR(v); parsed.Err() != nil {
			return opts, newParamError("search_query", parsed.Err().Error())
		}
		opts.SearchQuery = v
	}
	if after, ok, err := queryDate(r, "after"); err != nil {
		return opts, err
	} else if ok {
		opts.After = &after
	}
	if before, ok, err := queryDate(r, "before"); err != nil {
		return opts, err
	} else if ok {
		opts.Before = &before
	}

	return opts, nil
}

// parseMessageFilter extracts filter parameters from query parameters.
// Unparseable integers/dates and unknown enum values return a paramError so the
// handler can reject them with a 400 instead of silently ignoring the filter.
// requestWithoutParams returns a shallow copy of r whose URL query has the
// named parameters removed. The original request is left untouched. Used to
// hand a filter parser a request view that excludes params owned by another
// parser on the same endpoint.
func requestWithoutParams(r *http.Request, keys ...string) *http.Request {
	q := r.URL.Query()
	for _, k := range keys {
		q.Del(k)
	}
	clone := *r
	u := *r.URL
	u.RawQuery = q.Encode()
	clone.URL = &u
	return &clone
}

func parseMessageFilter(r *http.Request) (query.MessageFilter, error) {
	var filter query.MessageFilter
	scopes, err := parseAccountScopes(r)
	if err != nil {
		return filter, err
	}
	filter.AccountScopes = scopes
	filter.Pagination.Limit = -1 // sentinel: "not provided"

	filter.Sender = r.URL.Query().Get("sender")
	filter.SenderName = r.URL.Query().Get("sender_name")
	filter.Recipient = r.URL.Query().Get(recipientParam)
	filter.RecipientName = r.URL.Query().Get("recipient_name")
	filter.Domain = r.URL.Query().Get("domain")
	filter.Label = r.URL.Query().Get("label")
	filter.ListID = r.URL.Query().Get("list_id")
	filter.MessageType = r.URL.Query().Get("message_type")

	period, err := queryTimePeriod(r)
	if err != nil {
		return filter, err
	}
	filter.TimeRange.Period = period
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return filter, enumParamError("time_granularity", v, timeGranularities)
		}
		filter.TimeRange.Granularity = gran
	}
	if id, ok, err := queryInt64(r, "conversation_id"); err != nil {
		return filter, err
	} else if ok {
		filter.ConversationID = &id
	}
	if id, ok, err := queryInt64(r, "source_id"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceID = &id
	}
	if ids, ok, err := queryInt64s(r, "source_ids"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceIDs = normalizeSourceIDs(ids)
	}
	if filter.WithAttachmentsOnly, _, err = queryBool(r, "attachments_only"); err != nil {
		return filter, err
	}
	if filter.HideDeletedFromSource, _, err = queryBool(r, "hide_deleted"); err != nil {
		return filter, err
	}

	if after, ok, err := queryDate(r, "after"); err != nil {
		return filter, err
	} else if ok {
		filter.After = &after
	}
	if before, ok, err := queryDate(r, "before"); err != nil {
		return filter, err
	} else if ok {
		filter.Before = &before
	}

	// EmptyValueTargets — comma-separated view type names
	if v := r.URL.Query().Get("empty_targets"); v != "" {
		for name := range strings.SplitSeq(v, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			vt, ok := parseViewType(name)
			if !ok {
				return filter, enumParamError("empty_targets", name, aggregateViewTypes)
			}
			filter.SetEmptyTarget(vt)
		}
	}

	// Pagination. A non-numeric value is rejected; a negative offset/limit is
	// clamped (limit=0 has a count-only meaning on some endpoints). The -1
	// limit sentinel means "not provided" — callers apply their own default.
	if offset, ok, err := queryInt(r, "offset"); err != nil {
		return filter, err
	} else if ok && offset >= 0 {
		filter.Pagination.Offset = offset
	}
	if limit, ok, err := queryInt(r, "limit"); err != nil {
		return filter, err
	} else if ok && limit >= 0 {
		filter.Pagination.Limit = limit
	}

	// Sorting
	if v := r.URL.Query().Get("sort"); v != "" {
		switch strings.ToLower(v) {
		case activityDateField:
			filter.Sorting.Field = query.MessageSortByDate
		case "size":
			filter.Sorting.Field = query.MessageSortBySize
		case "subject":
			filter.Sorting.Field = query.MessageSortBySubject
		default:
			return filter, enumParamError("sort", v, messageSortFields)
		}
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return filter, enumParamError("direction", v, sortDirections)
		}
		filter.Sorting.Direction = dir
	}

	return filter, nil
}

func parseTextFilter(r *http.Request) (query.TextFilter, error) {
	drill, err := parseTextDrill(r)
	if err != nil {
		return query.TextFilter{}, err
	}
	filter := drill.Filter()

	if id, ok, err := queryInt64(r, "source_id"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceID = &id
	}
	if ids, ok, err := queryInt64s(r, "participant_id"); err != nil {
		return filter, err
	} else if ok {
		for _, id := range ids {
			if id <= 0 {
				return filter, newParamError("participant_id", "query parameter \"participant_id\" must contain only positive integers")
			}
		}
		filter.ParticipantIDs = ids
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return filter, enumParamError("time_granularity", v, timeGranularities)
		}
		filter.TimeRange.Granularity = gran
	}
	if after, ok, err := queryDate(r, "after"); err != nil {
		return filter, err
	} else if ok {
		filter.After = &after
	}
	if before, ok, err := queryDate(r, "before"); err != nil {
		return filter, err
	} else if ok {
		filter.Before = &before
	}
	if offset, ok, err := queryInt(r, "offset"); err != nil {
		return filter, err
	} else if ok && offset >= 0 {
		filter.Pagination.Offset = offset
	}
	if limit, ok, err := queryInt(r, "limit"); err != nil {
		return filter, err
	} else if ok && limit >= 0 {
		filter.Pagination.Limit = limit
	}
	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseTextSortField(v)
		if !ok {
			return filter, enumParamError("sort", v, textSortFields)
		}
		filter.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return filter, enumParamError("direction", v, sortDirections)
		}
		filter.SortDirection = dir
	}

	return filter, nil
}

func parseTextAggregateOptions(r *http.Request) (query.TextAggregateOptions, error) {
	opts := query.TextAggregateOptions{
		SortField:       query.TextSortByCount,
		SortDirection:   query.SortDesc,
		Limit:           100,
		TimeGranularity: query.TimeMonth,
	}

	if id, ok, err := queryInt64(r, "source_id"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceID = &id
	}
	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseTextSortField(v)
		if !ok {
			return opts, enumParamError("sort", v, textSortFields)
		}
		opts.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return opts, enumParamError("direction", v, sortDirections)
		}
		opts.SortDirection = dir
	}
	if limit, ok, err := queryInt(r, "limit"); err != nil {
		return opts, err
	} else if ok && limit > 0 {
		opts.Limit = limit
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return opts, enumParamError("time_granularity", v, timeGranularities)
		}
		opts.TimeGranularity = gran
		opts.TimeGranularitySet = true
	}
	if opts.SearchQuery = r.URL.Query().Get("search_query"); search.Parse(opts.SearchQuery).Err() != nil {
		return opts, newParamError("search_query", "search_query: "+search.Parse(opts.SearchQuery).Err().Error())
	}
	if after, ok, err := queryDate(r, "after"); err != nil {
		return opts, err
	} else if ok {
		opts.After = &after
	}
	if before, ok, err := queryDate(r, "before"); err != nil {
		return opts, err
	} else if ok {
		opts.Before = &before
	}
	var err error
	opts.Drill, err = parseTextDrill(r)
	return opts, err
}

func queryTimePeriod(r *http.Request) (string, error) {
	if v := r.URL.Query().Get("time_period"); v != "" {
		if _, _, ok := query.ParseTimePeriodBounds(v); !ok {
			return "", newParamError("time_period",
				fmt.Sprintf("query parameter %q must be YYYY, YYYY-MM, or YYYY-MM-DD, got %q", "time_period", v))
		}
		return v, nil
	}
	return "", nil
}

func parseTextDrill(r *http.Request) (query.TextDrill, error) {
	period, err := queryTimePeriod(r)
	if err != nil {
		return query.TextDrill{}, err
	}
	q := r.URL.Query()
	return query.TextDrill{
		ContactPhone: q.Get("contact_phone"),
		ContactName:  q.Get("contact_name"),
		SourceType:   q.Get("source_type"),
		Label:        q.Get("label"),
		TimePeriod:   period,
	}, nil
}

// toAggregateRowJSON converts query.AggregateRow to JSON format.
func toAggregateRowJSON(row query.AggregateRow) AggregateRowJSON {
	return AggregateRowJSON{
		Key:             row.Key,
		Count:           row.Count,
		TotalSize:       row.TotalSize,
		AttachmentSize:  row.AttachmentSize,
		AttachmentCount: row.AttachmentCount,
		TotalUnique:     row.TotalUnique,
	}
}

func toTextConversationRow(row query.ConversationRow) TextConversationRow {
	var lastMessageAt string
	if !row.LastMessageAt.IsZero() {
		lastMessageAt = row.LastMessageAt.UTC().Format(time.RFC3339)
	}
	return TextConversationRow{
		ConversationID:   row.ConversationID,
		Title:            row.Title,
		SourceType:       row.SourceType,
		MessageCount:     row.MessageCount,
		ParticipantCount: row.ParticipantCount,
		LastMessageAt:    lastMessageAt,
		LastPreview:      row.LastPreview,
	}
}

func (s *Server) textEngine(ctx context.Context, w http.ResponseWriter) (query.TextEngine, bool) {
	engine := s.queryEngineForContext(ctx)
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return nil, false
	}
	textEngine, ok := engine.(query.TextEngine)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "text_engine_unavailable", "Text query engine not available")
		return nil, false
	}
	return textEngine, true
}

func (s *Server) textSnapshotReader(
	textEngine query.TextEngine, w http.ResponseWriter,
) (query.TextSnapshotReader, bool) {
	reader, ok := textEngine.(query.TextSnapshotReader)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "text_snapshot_unavailable", "Text snapshot revision is not available")
		return nil, false
	}
	return reader, true
}

// toTotalStatsResponse converts query.TotalStats to JSON format.
func toTotalStatsResponse(stats *query.TotalStats) *TotalStatsResponse {
	if stats == nil {
		return nil
	}
	return &TotalStatsResponse{
		MessageCount:          stats.MessageCount,
		ActiveMessages:        stats.ActiveMessageCount,
		SourceDeletedMessages: stats.SourceDeletedMessageCount,
		TotalSize:             stats.TotalSize,
		AttachmentCount:       stats.AttachmentCount,
		AttachmentSize:        stats.AttachmentSize,
		LabelCount:            stats.LabelCount,
		AccountCount:          stats.AccountCount,
	}
}

// toMessageSummaryFromQuery converts query.MessageSummary to API MessageSummary.
func toMessageSummaryFromQuery(m query.MessageSummary) MessageSummary {
	labels := m.Labels
	if labels == nil {
		labels = []string{}
	}
	from := m.FromEmail
	if from == "" && m.FromPhone != "" {
		from = m.FromPhone
	}
	switch {
	case m.FromName != "" && from != "":
		from = fmt.Sprintf("%s <%s>", m.FromName, from)
	case from == "" && m.FromName != "":
		from = m.FromName
	}
	return MessageSummary{
		ID:                m.ID,
		SourceID:          m.SourceID,
		SourceMessageID:   m.SourceMessageID,
		ConversationID:    m.ConversationID,
		Subject:           m.Subject,
		MessageType:       m.MessageType,
		From:              from,
		FromEmail:         m.FromEmail,
		FromName:          m.FromName,
		FromPhone:         m.FromPhone,
		Recipients:        &MessageRecipients{To: m.To, Cc: m.Cc, Bcc: m.Bcc},
		To:                formatQueryAddresses(m.To),
		Cc:                formatQueryAddresses(m.Cc),
		Bcc:               formatQueryAddresses(m.Bcc),
		SentAt:            m.SentAt.UTC().Format(time.RFC3339Nano),
		DeletedAt:         formatDeletedAt(m.DeletedAt),
		Snippet:           m.Snippet,
		Labels:            labels,
		HasAttach:         m.HasAttachments,
		AttachmentCount:   new(m.AttachmentCount),
		HiddenTextPresent: m.HiddenTextPresent,
		SizeBytes:         m.SizeEstimate,
	}
}

func toBodySearchContext(m query.MessageSummary) BodySearchContext {
	return BodySearchContext{
		MessageID:                m.ID,
		ContextSnippets:          m.BodyContextSnippets,
		ContextSnippetsTruncated: m.BodyContextSnippetsTruncated,
	}
}

func formatQueryAddresses(addrs []query.Address) []string {
	if addrs == nil {
		return []string{}
	}
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, formatQueryAddress(addr))
	}
	return out
}

func formatQueryAddress(addr query.Address) string {
	switch {
	case addr.Name != "" && addr.Email != "":
		return fmt.Sprintf("%s <%s>", addr.Name, addr.Email)
	case addr.Email != "":
		return addr.Email
	default:
		return addr.Name
	}
}

func formatDeletedAt(deletedAt *time.Time) string {
	if deletedAt == nil {
		return ""
	}
	return deletedAt.UTC().Format(time.RFC3339)
}

// handleAggregates returns aggregate data for a view type.
// GET /api/v1/aggregates?view_type=senders&sort=count&direction=desc&limit=100.
func (s *Server) handleAggregates(w http.ResponseWriter, r *http.Request) {
	if s.writeIfAnalyticsInitializing(r.Context(), w) {
		return
	}
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		viewTypeStr = "senders" // Default
	}
	viewType, ok := parseViewType(viewTypeStr)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_view_type",
			invalidAggregateViewTypeMessage())
		return
	}

	opts, err := parseAggregateOptions(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}

	rows, err := engine.Aggregate(r.Context(), viewType, opts)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("aggregate query failed", "view_type", viewTypeStr, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	writeJSON(w, http.StatusOK, AggregateResponse{
		IndexState:       agentIndexState(r),
		ViewType:         viewTypeString(viewType),
		Rows:             jsonRows,
		AppliedSourceIDs: append([]int64(nil), opts.SourceIDs...),
	})
}

// handleSubAggregates returns sub-aggregate data after drill-down.
// GET /api/v1/aggregates/sub?view_type=labels&sender=foo@example.com.
func (s *Server) handleSubAggregates(w http.ResponseWriter, r *http.Request) {
	if s.writeIfAnalyticsInitializing(r.Context(), w) {
		return
	}
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		writeError(w, http.StatusBadRequest, "missing_view_type", "view_type parameter is required")
		return
	}
	viewType, ok := parseViewType(viewTypeStr)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_view_type",
			invalidAggregateViewTypeMessage())
		return
	}

	// The sub-aggregate endpoint reuses the message-filter parser for
	// drill-down scope, but sort/direction/limit/offset are owned by
	// parseAggregateOptions. Aggregate sort values (count, name,
	// attachment_size) are not valid message sorts, so parse the filter from
	// a request view with those aggregate-owned params removed to avoid a
	// spurious 400 from parseMessageFilter's message-sort validation.
	filter, err := parseMessageFilter(requestWithoutParams(r, "sort", "direction", "limit", "offset"))
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	opts, err := parseAggregateOptions(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}

	rows, err := engine.SubAggregate(r.Context(), filter, viewType, opts)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("sub-aggregate query failed", "view_type", viewTypeStr, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Sub-aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	writeJSON(w, http.StatusOK, AggregateResponse{
		IndexState:       agentIndexState(r),
		ViewType:         viewTypeString(viewType),
		Rows:             jsonRows,
		AppliedSourceIDs: append([]int64(nil), filter.SourceIDs...),
	})
}

// handleFilteredMessages returns a filtered list of messages.
// GET /api/v1/messages/filter?sender=foo@example.com&offset=0&limit=500.
func (s *Server) handleFilteredMessages(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if filter.Pagination.Limit <= 0 {
		filter.Pagination.Limit = maxPageSize
	}
	// Thread fetches (conversation_id) are naturally bounded by thread
	// size, so skip the page-size cap to avoid silent truncation.
	if filter.ConversationID == nil &&
		filter.Pagination.Limit > maxPageSize {
		filter.Pagination.Limit = maxPageSize
	}

	// Fetch one extra row to determine has_more accurately.
	requestLimit := filter.Pagination.Limit
	filter.Pagination.Limit = requestLimit + 1

	messages, err := engine.ListMessages(r.Context(), filter)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("filtered messages query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Message query failed")
		return
	}

	hasMore := len(messages) > requestLimit
	if hasMore {
		messages = messages[:requestLimit]
	}

	summaries := make([]MessageSummary, len(messages))
	for i, m := range messages {
		summaries[i] = toMessageSummaryFromQuery(m)
	}

	if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	writeJSON(w, http.StatusOK, FilteredMessagesResponse{
		IndexState:       agentIndexState(r),
		Count:            len(summaries),
		HasMore:          hasMore,
		Offset:           filter.Pagination.Offset,
		Limit:            requestLimit,
		Messages:         summaries,
		AppliedSourceIDs: append([]int64(nil), filter.SourceIDs...),
	})
}

// defaultChangesPageSize is the feed's page size when the caller asks for none.
// maxPageSize caps it.
const defaultChangesPageSize = 100

// changesTimeLayout serialises every timestamp in the feed, the watermark
// inside a cursor included: RFC3339Nano, not this package's usual RFC3339,
// because a cursor truncated to whole seconds resumes below the page it was
// handed.
const changesTimeLayout = time.RFC3339Nano

// ChangedMessageJSON is one row of the feed. Every field is an identity field,
// the watermark, or a `messages` column the content_changed_at triggers cover
// (see store.MessagesContentColumns); child-table data the watermark cannot see
// — labels, recipients, per-attachment rows, raw MIME — is deliberately absent.
// Rows are snapshots, never patches; `omitempty` is load-bearing because a field
// without it is `required` in the schema, and the generated client rejects an
// empty one.
//
// Every timestamp carries `format:"date-time"` so generated clients expose
// typed instants rather than strings.
type ChangedMessageJSON struct {
	ID                  int64   `json:"id"`
	SourceID            int64   `json:"source_id"`
	SourceMessageID     string  `json:"source_message_id,omitempty"`
	ConversationID      int64   `json:"conversation_id"`
	MessageType         string  `json:"message_type,omitempty"`
	ListID              *string `json:"list_id,omitzero" nullable:"false"`
	Subject             string  `json:"subject,omitempty"`
	Snippet             string  `json:"snippet,omitempty"`
	SentAt              *string `json:"sent_at,omitzero" nullable:"false" format:"date-time"`
	ReceivedAt          *string `json:"received_at,omitzero" nullable:"false" format:"date-time"`
	InternalDate        *string `json:"internal_date,omitzero" nullable:"false" format:"date-time"`
	SizeEstimate        int64   `json:"size_estimate"`
	HasAttachments      bool    `json:"has_attachments"`
	AttachmentCount     int     `json:"attachment_count"`
	DeletedAt           *string `json:"deleted_at,omitzero" nullable:"false" format:"date-time"`
	DeletedFromSourceAt *string `json:"deleted_from_source_at,omitzero" nullable:"false" format:"date-time"`
	ContentChangedAt    string  `json:"content_changed_at" format:"date-time"`
}

// ChangesResponse is one page of the content-change feed. NextCursor is the
// position to send back; an empty page echoes the requested cursor, so a
// caught-up consumer can poll forever without replaying the archive — the
// exception being a cursor above the database clock (see handleMessageChanges).
// It is never empty, so it needs no `omitempty` to satisfy the generated
// client's validator. JSON v2 always encodes Messages as an array, including
// when the handler leaves the slice nil. CompleteThrough is a bound, never a cursor: while
// HasMore is true it stands above rows this page did not carry, so a consumer
// that resumes from it instead of NextCursor skips them.
//
// CompleteThrough is nullable because "no commit bound has been established"
// is a state, not a timestamp.
type ChangesResponse struct {
	Messages        []ChangedMessageJSON `json:"messages"`
	Count           int                  `json:"count"`
	HasMore         bool                 `json:"has_more"`
	NextCursor      string               `json:"next_cursor" doc:"Opaque cursor for the next request. Always present and never empty. Store it and send it back as the cursor parameter; do not parse, construct, compare, or order it — its contents may change without notice"`
	ServerTime      string               `json:"server_time" format:"date-time"`
	CompleteThrough *string              `json:"complete_through" format:"date-time" nullable:"true" doc:"Instant the feed is complete through: every change committed strictly below it is reachable from this page's cursor. Null means no commit bound has been established yet; keep polling"`
}

// handleMessageChanges returns messages whose content changed strictly after
// the position the cursor encodes, in (content_changed_at, id) order.
// GET /api/v1/messages/changes?cursor=<next_cursor of the previous page>&limit=100.
func (s *Server) handleMessageChanges(w http.ResponseWriter, r *http.Request) {
	grant := s.requestAuthentication(r).Grant
	// Shape-validated before any capability check: a typo is a 400 on every
	// backend. Which archive the cursor belongs to needs the store and is
	// checked below, once the archive can be identified.
	position, err := queryChangesCursor(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	filter, err := parseChangesFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	limit, ok, err := queryInt(r, "limit")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	// The store reads no clock for a non-positive limit, so clamp before calling.
	if !ok || limit <= 0 {
		limit = defaultChangesPageSize
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	if grant != nil {
		release, apiErr := s.beginAgentRead(r, "listChangedMessages", grant, agentgrant.PermissionSearchRead)
		if apiErr != nil {
			writeAPIHTTPError(w, apiErr)
			return
		}
		defer release()
		for _, id := range filter.SourceIDs {
			if !slices.Contains(agentReadSourceIDs(r), id) {
				writeAPIHTTPError(w, agentReadDenied(agentgrant.PermissionSearchRead))
				return
			}
		}
	}

	// Every cursor is a position in ONE archive, so the feed cannot read or issue
	// one without knowing which archive this is. A store that cannot say gets the
	// same defined refusal as one that cannot serve the feed: an unbound cursor
	// is the silent-loss mode the binding exists to prevent, so there is no
	// fallback.
	identifier, ok := s.store.(ArchiveIdentifier)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "feature_unavailable",
			"The configured store cannot identify its archive, so the message change "+
				"feed cannot issue a resumable cursor")
		return
	}
	archiveUID, err := identifier.ArchiveUIDContext(r.Context())
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("archive identity unavailable for the change feed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error",
			"Archive identity is unavailable, so the message change feed cannot issue a cursor")
		return
	}
	if err := position.boundTo(archiveUID); err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if grant != nil {
		filter = filter.bindGrant(grant)
	}
	digest := filter.digest()
	if position.filter != "" && position.filter != digest {
		s.rejectBadParam(w, changesCursorError("was issued for a different filter; restart from an unfiltered cursor or the original filter"))
		return
	}
	since := position.cursor

	lister, ok := s.store.(ChangedMessageLister)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "feature_unavailable",
			"The configured store cannot serve the message change feed")
		return
	}

	// One extra row decides has_more without a count == limit false positive.
	readLimit := limit + 1
	if filter.hasSelectors() {
		readLimit = s.changeFeedScanBudget() + 1
	}
	page, err := lister.ListChangedMessages(r.Context(), since, readLimit)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("changed messages query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Message change query failed")
		return
	}
	if filter.PersonID != 0 {
		reference := resolver.Reference{Kind: resolver.ReferencePerson, ID: filter.PersonID}
		resolution, resolveErr := resolver.Resolve(r.Context(), s.store, reference, nil)
		if resolveErr != nil {
			if grant != nil && (errors.Is(resolveErr, store.ErrPersonNotFound) || errors.Is(resolveErr, resolver.ErrEmptyPopulation)) {
				writeAPIHTTPError(w, agentReadDenied(agentgrant.PermissionSearchRead))
				return
			}
			s.writePersonScopeError(w, reference, resolveErr, "change feed")
			return
		}
		filter.participants = resolution.Scope.ParticipantIDs
		if grant != nil {
			checker, ok := s.store.(interface {
				PersonInSources(ctx context.Context, participantIDs, sourceIDs []int64) (bool, error)
			})
			if !ok {
				writeError(w, 503, "source_scope_unavailable", "Source authorization is unavailable")
				return
			}
			found, err := checker.PersonInSources(r.Context(), filter.participants, agentReadSourceIDs(r))
			if err != nil {
				if s.writeIfContextError(w, err) {
					return
				}
				s.logger.Error("check person source scope", "error", err)
				writeError(w, 500, "internal_error", "Person source scope unavailable")
				return
			}
			if !found {
				writeAPIHTTPError(w, agentReadDenied(agentgrant.PermissionSearchRead))
				return
			}
		}
	}

	rows := page.Messages
	hasMore := len(rows) > limit
	var filteredNext store.ChangedMessagesCursor
	if filter.hasSelectors() {
		rows, filteredNext, hasMore = scanChangesWithBudget(page, since, filter, limit, s.changeFeedScanBudget())
	} else if hasMore {
		rows = rows[:limit]
	}

	if grant != nil {
		_, ok := withholdRows(s, w, r, rows, func(row *store.ChangedMessage) int64 { return row.ID }, func(row *store.ChangedMessage) { row.Subject, row.Snippet = verification.Masked, verification.Masked })
		if !ok {
			return
		}
	}
	messages := make([]ChangedMessageJSON, len(rows))
	for i, m := range rows {
		messages[i] = toChangedMessageJSON(m)
	}

	next := since
	switch {
	case filter.hasSelectors():
		next = filteredNext
	case len(rows) > 0:
		last := rows[len(rows)-1]
		next = store.ChangedMessagesAfter(last.ContentChangedAt, last.ID)
	case grant != nil && page.CompleteThrough.After(since.At()):
		// An exhausted scoped page can resume at the safe commit bound.
		next = store.ChangedMessagesFrom(page.CompleteThrough)
	case since.At().After(page.ServerTime) && !page.CompleteThrough.IsZero():
		// A cursor above the database clock is unsatisfiable — the page query stops
		// strictly below the clock — so echoing it back would wedge the consumer on
		// 200 / count=0 / has_more=false forever. Recovery lands on the COMMIT
		// BOUND, not on the clock: an in-flight writer's stamped but uncommitted row
		// sits between the two, and a cursor at the clock would never deliver it.
		// The bound is by construction below every write it can see; the writes it
		// cannot see, and the backward clock step this clamp cannot repair, are in
		// the exception list docs/api-server.md's delivery contract enumerates,
		// which this comment deliberately does not restate. A server with no bound
		// yet has no safe target, so the guard above leaves such a cursor echoed —
		// the one case where the published cursor can stand above server_time, and
		// docs/api-server.md says so.
		//
		// The recovery position is the START of the bound instant, not a pair
		// carrying an id tiebreak: the tiebreak the caller sent belonged to a
		// different instant, and no replacement VALUE would do, because every
		// int64 is a legal message id and the store's tiebreak is strict (see
		// store.ChangedMessagesCursor). A tiebreak of 0 here dropped the rows
		// stamped exactly at the bound whose ids were 0 or below.
		next = store.ChangedMessagesFrom(page.CompleteThrough)
	}

	if s.writeIfContextError(w, r.Context().Err()) {
		return
	}
	s.logIfChangeFeedStalled(page.ServerTime, page.CompleteThrough)
	var completeThrough *string
	if !page.CompleteThrough.IsZero() {
		formatted := page.CompleteThrough.UTC().Format(changesTimeLayout)
		completeThrough = &formatted
	}

	writeJSON(w, http.StatusOK, ChangesResponse{
		Messages:        messages,
		Count:           len(messages),
		HasMore:         hasMore,
		NextCursor:      encodeChangesCursor(archiveUID, next, digest),
		ServerTime:      page.ServerTime.UTC().Format(changesTimeLayout),
		CompleteThrough: completeThrough,
	})
}

// changesStallThreshold is how far complete_through may fall behind server_time
// before the feed is stalled rather than merely lagging; a healthy gap is
// milliseconds. What it measures differs by backend — see the WARN's cause.
const changesStallThreshold = time.Minute

// changesStallLogInterval throttles the stall WARN, which consumers would
// otherwise re-trigger on every poll for as long as the condition lasts.
const changesStallLogInterval = time.Minute

// logIfChangeFeedStalled reports a change feed that has stopped advancing. A
// stalled feed is an operator problem — some connection is holding a write
// transaction open — and the operator is reading logs, not someone else's
// polling responses. A zero complete_through is instead no bound established
// yet; it gets its own cause and no lag figure, because serverTime.Sub(zero)
// saturates time.Duration at 2562047h47m16.854775807s — which Round(time.Second)
// cannot shorten — reading as a broken clock rather than a young server.
func (s *Server) logIfChangeFeedStalled(serverTime, completeThrough time.Time) {
	if completeThrough.IsZero() {
		if s.claimChangesStallLog() {
			s.logger.Warn("message change feed is not advancing",
				"lag", "unknown",
				"complete_through", "none",
				"server_time", serverTime.UTC().Format(changesTimeLayout),
				"cause", "no commit bound has been established yet: a write transaction "+
					"has been open on every attempt since this server started, so the "+
					"feed cannot say that anything has committed")
		}
		return
	}
	lag := serverTime.Sub(completeThrough)
	if lag < changesStallThreshold {
		return
	}
	if !s.claimChangesStallLog() {
		return
	}
	s.logger.Warn("message change feed is not advancing",
		"lag", lag.Round(time.Second).String(),
		"complete_through", completeThrough.UTC().Format(changesTimeLayout),
		"server_time", serverTime.UTC().Format(changesTimeLayout),
		"cause", "a write transaction on the message table is open and the feed "+
			"cannot publish past the instant it began. On PostgreSQL the lag is "+
			"that transaction's own age. On SQLite the transaction's start is "+
			"unknowable, so the lag is the age of the last proof that the database "+
			"was quiescent: a writer that started a moment ago reports the whole "+
			"gap since that proof, including time in which nothing polled this feed")
}

// claimChangesStallLog reports whether this observation is the one that logs.
func (s *Server) claimChangesStallLog() bool {
	now := time.Now()
	last := s.changesStallLoggedAt.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < changesStallLogInterval {
		return false
	}
	return s.changesStallLoggedAt.CompareAndSwap(last, now.UnixNano())
}

func toChangedMessageJSON(m store.ChangedMessage) ChangedMessageJSON {
	return ChangedMessageJSON{
		ID:                  m.ID,
		SourceID:            m.SourceID,
		SourceMessageID:     m.SourceMessageID,
		ConversationID:      m.ConversationID,
		MessageType:         m.MessageType,
		ListID:              m.ListID,
		Subject:             m.Subject,
		Snippet:             m.Snippet,
		SentAt:              changesTimePtr(m.SentAt),
		ReceivedAt:          changesTimePtr(m.ReceivedAt),
		InternalDate:        changesTimePtr(m.InternalDate),
		SizeEstimate:        m.SizeEstimate,
		HasAttachments:      m.HasAttachments,
		AttachmentCount:     m.AttachmentCount,
		DeletedAt:           changesTimePtr(m.DeletedAt),
		DeletedFromSourceAt: changesTimePtr(m.DeletedFromSourceAt),
		ContentChangedAt:    m.ContentChangedAt.UTC().Format(changesTimeLayout),
	}
}

// changesTimePtr formats an optional timestamp, preserving null over an epoch.
func changesTimePtr(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := value.UTC().Format(changesTimeLayout)
	return &formatted
}

func (s *Server) handleGmailIDsByFilter(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	searchQuery := strings.TrimSpace(r.URL.Query().Get("q"))
	searchMode := strings.TrimSpace(r.URL.Query().Get("search_mode"))
	var maxResults *int64
	if r.URL.Query().Has("max_results") && r.URL.Query().Get("max_results") == "" {
		writeError(w, http.StatusBadRequest, "invalid_max_results", "max_results must be an integer")
		return
	}
	if value, provided, err := queryInt64(r, "max_results"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if provided {
		if value < 1 || value > query.MaxDeletionTargetSearchResults {
			writeError(w, http.StatusBadRequest, "invalid_max_results",
				fmt.Sprintf("max_results must be between 1 and %d", query.MaxDeletionTargetSearchResults))
			return
		}
		maxResults = &value
	}
	if maxResults != nil && (searchQuery == "" || searchMode == string(query.DeletionSearchAggregate)) {
		writeError(w, http.StatusBadRequest, "invalid_max_results", "max_results requires q and a fast or deep search mode")
		return
	}
	var targets []query.DeletionTarget
	var matched int
	indexIntact := func() bool { return true }
	if searchQuery == "" {
		if searchMode != "" {
			writeError(w, http.StatusBadRequest, "invalid_search", "search_mode requires q")
			return
		}
		targets, err = engine.GetDeletionTargetsByFilter(r.Context(), filter)
	} else {
		parsed := search.ParseOR(searchQuery)
		if parseErr := parsed.Err(); parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_search", parseErr.Error())
			return
		}
		if parsed.IncludeCold {
			writeError(w, http.StatusBadRequest, "include_cold_lexical_only", "include:cold is for lexical search only; remove it before selecting provider deletion targets")
			return
		}
		// A fast search matches subjects and senders without the index.
		if searchMode != string(query.DeletionSearchFast) && parsed.HasAnyTextTerms() {
			if !s.requireCompleteSearchIndex(w, r) {
				return
			}
			indexIntact = s.watchSearchIndex()
		}
		switch searchMode {
		case string(query.DeletionSearchFast), string(query.DeletionSearchDeep):
			if maxResults != nil {
				resolver, ok := engine.(query.BoundedDeletionTargetSearchResolver)
				if !ok {
					writeError(w, http.StatusServiceUnavailable, "search_unavailable", "Bounded search-aware deletion resolution is not available")
					return
				}
				targets, matched, err = resolver.GetDeletionTargetsBySearchBounded(
					r.Context(), parsed, filter, query.DeletionSearchMode(searchMode), int(*maxResults),
				)
				break
			}
			resolver, ok := engine.(query.DeletionTargetSearchResolver)
			if !ok {
				writeError(w, http.StatusServiceUnavailable, "search_unavailable", "Search-aware deletion resolution is not available")
				return
			}
			targets, err = resolver.GetDeletionTargetsBySearch(
				r.Context(), parsed, filter, query.DeletionSearchMode(searchMode),
			)
		case string(query.DeletionSearchAggregate):
			viewType, ok := parseViewType(r.URL.Query().Get("view_type"))
			if !ok {
				writeError(w, http.StatusBadRequest, "invalid_view_type", "aggregate search requires a valid view_type")
				return
			}
			if !r.URL.Query().Has("aggregate_key") {
				writeError(w, http.StatusBadRequest, "missing_aggregate_key", "aggregate search requires aggregate_key")
				return
			}
			resolver, ok := engine.(query.DeletionTargetAggregateSearchResolver)
			if !ok {
				writeError(w, http.StatusServiceUnavailable, "search_unavailable", "Aggregate search deletion resolution is not available")
				return
			}
			targets, err = resolver.GetDeletionTargetsByAggregateSearch(
				r.Context(), searchQuery, filter, viewType, r.URL.Query().Get("aggregate_key"),
			)
		default:
			writeError(w, http.StatusBadRequest, "invalid_search_mode", "search_mode must be fast, deep, or aggregate")
			return
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		s.logger.Error("gmail id filter query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Gmail ID query failed")
		return
	}
	if !indexIntact() {
		writeIncompleteSearchIndex(w)
		return
	}
	if targets == nil {
		targets = []query.DeletionTarget{}
	}
	var matchedCount *int64
	if maxResults != nil {
		matchedCount = new(int64(matched))
	}
	writeJSON(w, http.StatusOK, GmailIDsResponse{
		MatchedCount:     matchedCount,
		GmailIDs:         deletion.SourceMessageIDs(targets),
		Targets:          targets,
		SearchQuery:      searchQuery,
		SearchMode:       searchMode,
		AppliedSourceIDs: append([]int64(nil), filter.SourceIDs...),
	})
}

func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "Attachment ID must be a number")
		return
	}

	att, err := engine.GetAttachment(r.Context(), id)
	if err != nil {
		s.logger.Error("failed to get attachment", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve attachment")
		return
	}
	if att == nil {
		writeError(w, http.StatusNotFound, "not_found", "Attachment not found")
		return
	}
	if !s.agentObjectSourceAllowed(r, att.SourceID) {
		writeError(w, http.StatusNotFound, "not_found", "Attachment not found")
		return
	}
	withheld, ok := s.attachmentWithheld(w, r, []query.AttachmentInfo{*att})
	if !ok {
		return
	}
	if withheld {
		att.Filename = verification.Masked
		att.URL = ""
	}

	writeJSON(w, http.StatusOK, AttachmentInfo{
		ID:          att.ID,
		Filename:    att.Filename,
		MimeType:    att.MimeType,
		Size:        att.Size,
		ContentHash: att.ContentHash,
		Docbank:     att.Docbank,
		URL:         att.URL,
	})
}

func (s *Server) attachmentCandidatesForRequest(r *http.Request, hash string) ([]query.AttachmentInfo, *apiHTTPError) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		return nil, newAPIHTTPError(http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
	}

	attachments, err := engine.GetAttachmentsByHash(r.Context(), hash)
	if err != nil {
		s.logger.Error("failed to look up attachment by hash", "error", err, "hash", hash)
		return nil, newAPIHTTPError(http.StatusInternalServerError, "internal_error", "Failed to look up attachment")
	}
	// Agents see only attachments in granted accounts, so a hash held elsewhere reads as missing.
	attachments = slices.DeleteFunc(attachments, func(att query.AttachmentInfo) bool { return !s.agentObjectSourceAllowed(r, att.SourceID) })
	if len(attachments) == 0 {
		return nil, newAPIHTTPError(http.StatusNotFound, "not_found", "Attachment not found")
	}
	return attachments, nil
}

// handleGetAttachmentContent streams a stored attachment's raw bytes by its
// SHA-256 content hash. The /content suffix keeps this binary response distinct
// from GET /attachments/{id}, which returns attachment metadata as JSON.
func (s *Server) handleGetAttachmentContent(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := msgexport.ValidateContentHash(hash); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_hash", "Attachment hash must be a 64-character hex SHA-256")
		return
	}
	attachments, apiErr := s.attachmentCandidatesForRequest(r, hash)
	if apiErr != nil {
		writeAPIHTTPError(w, apiErr)
		return
	}
	att := &attachments[0]

	var content io.ReadCloser
	var contentLength int64
	var err error
	if s.blobStore != nil {
		content, contentLength, err = s.blobStore.OpenStream(store.WithoutReadSnapshotContext(r.Context()), hash)
	}
	if s.blobStore == nil || errors.Is(err, os.ErrNotExist) {
		content, contentLength, att, err = openLooseAttachmentCandidates(
			s.cfg.AttachmentsDir(), hash, attachments,
		)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "not_found", "Attachment content not available")
			return
		}
		s.logger.Error("failed to open attachment content", "error", err, "hash", hash)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to open attachment")
		return
	}
	reader, withheld, apiErr := s.textAttachmentReader(w, r, content, attachments)
	if reader == nil {
		_ = content.Close()
		if apiErr != nil {
			writeAPIHTTPError(w, apiErr)
		}
		return
	}
	releaseReadSnapshot(r)
	contentType := att.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	filename := att.Filename
	if withheld {
		filename = verification.Masked
	}
	w.Header().Set("Content-Disposition", contentDisposition(filename))
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")

	_, copyErr := io.Copy(w, reader)
	if err := errors.Join(copyErr, content.Close()); err != nil {
		// Status and headers are already committed, so only logging is possible.
		s.logger.Error("failed to stream attachment", "error", err, "hash", hash)
	}
}

func openLooseAttachmentCandidates(
	attachmentsDir string,
	contentHash string,
	attachments []query.AttachmentInfo,
) (io.ReadCloser, int64, *query.AttachmentInfo, error) {
	content, contentLength, index, _, err := attachmentstore.OpenLooseCandidates(attachmentsDir, contentHash, func() ([]string, error) {
		paths := make([]string, len(attachments))
		for i := range attachments {
			paths[i] = attachments[i].StoragePath
		}
		return paths, nil
	})
	if err != nil {
		return nil, 0, nil, err
	}
	if index == -1 {
		index = 0
	}
	return content, contentLength, &attachments[index], nil
}

func openLooseAttachmentContent(attachmentsDir, contentHash, storagePath string) (io.ReadCloser, int64, error) {
	var path string
	var err error
	if storagePath == "" {
		path, err = msgexport.StoragePath(attachmentsDir, contentHash)
	} else {
		path, err = resolveRecordedAttachmentPath(attachmentsDir, storagePath)
	}
	if err != nil {
		return nil, 0, err
	}
	return attachmentstore.OpenLooseFile(path)
}

func resolveRecordedAttachmentPath(attachmentsDir, storagePath string) (string, error) {
	return attachmentstore.ResolveRecordedPath(attachmentsDir, storagePath)
}

func contentDisposition(filename string) string {
	if filename == "" {
		return "attachment"
	}
	ascii := strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, filename)
	value := fmt.Sprintf("attachment; filename=%q", ascii)
	if ascii != filename {
		value += "; filename*=UTF-8''" + url.PathEscape(filename)
	}
	return value
}

func (s *Server) handleSearchByDomains(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	domains := parseDomainValues(r.URL.Query()["domains"])
	if len(domains) == 0 {
		writeError(w, http.StatusBadRequest, "missing_domains", "At least one domain is required")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if filter.Pagination.Limit <= 0 {
		filter.Pagination.Limit = maxPageSize
	}
	if filter.Pagination.Limit > maxPageSize {
		filter.Pagination.Limit = maxPageSize
	}

	sourceIDs := filter.SourceIDs
	if sourceIDs == nil && filter.SourceID != nil {
		sourceIDs = []int64{*filter.SourceID}
	}
	requestLimit := filter.Pagination.Limit
	result, err := engine.SearchByDomains(
		r.Context(),
		domains,
		filter.After,
		filter.Before,
		requestLimit,
		filter.Pagination.Offset,
		sourceIDs,
	)
	if err != nil {
		s.logger.Error("domain search failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Domain search failed")
		return
	}

	summaries := make([]MessageSummary, len(result.Messages))
	for i, m := range result.Messages {
		summaries[i] = toMessageSummaryFromQuery(m)
	}

	if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	writeJSON(w, http.StatusOK, FilteredMessagesResponse{
		Count:    len(summaries),
		HasMore:  result.HasMore,
		Offset:   filter.Pagination.Offset,
		Limit:    requestLimit,
		Messages: summaries,
	})
}

func parseDomainValues(values []string) []string {
	var domains []string
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			domains = append(domains, part)
		}
	}
	return domains
}

// handleTotalStats returns detailed stats with optional filters.
// GET /api/v1/stats/total?source_id=1&attachments_only=true.
func (s *Server) handleTotalStats(w http.ResponseWriter, r *http.Request) {
	if s.writeIfAnalyticsInitializing(r.Context(), w) {
		return
	}
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	var opts query.StatsOptions
	for _, name := range []string{
		"sender", "sender_name", recipientParam, "recipient_name", "domain", "label", "list_id",
		"message_type", "time_period", "time_granularity", "conversation_id", "after", "before", "empty_targets",
		"account_scopes",
	} {
		if _, present := r.URL.Query()[name]; present {
			opts.Filter = &filter
			break
		}
	}

	if id, ok, err := queryInt64(r, "source_id"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceID = &id
	}
	if ids, ok, err := queryInt64s(r, "source_ids"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceIDs = normalizeSourceIDs(ids)
	}
	opts.WithAttachmentsOnly = filter.WithAttachmentsOnly
	opts.HideDeletedFromSource = filter.HideDeletedFromSource
	if v := r.URL.Query().Get("search_query"); v != "" {
		q := search.ParseOR(v)
		if err := q.Err(); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
			return
		}
		opts.SearchQuery = v
	}
	if enabled, ok, err := queryBool(r, "search_scope"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		opts.SearchScope = enabled
	}
	if v := r.URL.Query().Get("group_by"); v != "" {
		viewType, ok := parseViewType(v)
		if !ok {
			s.rejectBadParam(w, enumParamError("group_by", v, aggregateViewTypes))
			return
		}
		opts.GroupBy = viewType
	}

	stats, err := engine.GetTotalStats(r.Context(), opts)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("total stats query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Stats query failed")
		return
	}

	response := toTotalStatsResponse(stats)
	if response != nil {
		response.IndexState = agentIndexState(r)
		if opts.SearchScope {
			response.AppliedSearchScope = &opts.SearchScope
		}
		if opts.SourceIDs != nil {
			response.AppliedSourceIDs = append([]int64(nil), opts.SourceIDs...)
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func normalizeSourceIDs(ids []int64) []int64 {
	if ids == nil {
		return nil
	}
	normalized := append([]int64(nil), ids...)
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

// conversationSearch validates the opt-in without changing ungrouped requests.
func conversationSearch[T any](w http.ResponseWriter, r *http.Request, engine query.Engine) (T, bool) {
	var none T
	values, present := r.URL.Query()["group_by"]
	if !present {
		return none, true
	}
	if len(values) != 1 || values[0] != "conversation" {
		writeError(w, http.StatusBadRequest, "invalid_group_by", "group_by must be conversation or omitted")
		return none, false
	}
	if searcher, ok := engine.(T); ok {
		return searcher, true
	}
	writeConversationSearchUnavailable(w)
	return none, false
}

func writeConversationSearchUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusNotImplemented, "conversation_search_unavailable", "Query engine does not support conversation search")
}

func (s *Server) writeIfSearchUnavailable(w http.ResponseWriter, err error) bool {
	if errors.Is(err, query.ErrConversationSearchUnavailable) {
		writeConversationSearchUnavailable(w)
		return true
	}
	return s.writeIfContextError(w, err)
}

func representatives(hits []query.ConversationHit) []query.MessageSummary {
	rows := make([]query.MessageSummary, len(hits))
	for i := range hits {
		rows[i] = hits[i].MessageSummary
	}
	return rows
}

func conversationHits(hits []query.ConversationHit, masked []query.MessageSummary) []ConversationHit {
	rows := make([]ConversationHit, len(hits))
	for i, hit := range hits {
		rows[i] = ConversationHit{Message: masked[i], NewestAt: hit.NewestAt, MessageCount: hit.MessageCount, Participants: slices.DeleteFunc(hit.Participants, func(label string) bool { return label == "" })}
	}
	return rows
}

// handleFastSearch performs fast metadata search (subject, sender, recipient).
// GET /api/v1/search/fast?q=invoice&offset=0&limit=100.
func (s *Server) handleFastSearch(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	queryStr := r.URL.Query().Get("q")
	if queryStr == "" {
		writeError(w, http.StatusBadRequest, "missing_query", "Query parameter 'q' is required")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	q := search.ParseOR(queryStr)
	if err := q.Err(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}

	// Aggregates are opt-in through an explicit grouping view.
	statsGroupBy := query.ViewNoStats
	if v := r.URL.Query().Get("view_type"); v != "" {
		var ok bool
		statsGroupBy, ok = parseViewType(v)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_view_type",
				invalidAggregateViewTypeMessage())
			return
		}
	}

	offset := filter.Pagination.Offset
	limit := filter.Pagination.Limit
	// Allow limit=0 for count-only requests (used by SearchFastCount).
	if limit < 0 {
		limit = 100
	} else if limit > maxPageSize {
		limit = maxPageSize
	}

	indexState := agentIndexState(r)
	grouped, ok := conversationSearch[query.ConversationSearcher](w, r, engine)
	if !ok {
		return
	}
	var result *query.SearchFastResult
	if grouped != nil {
		// parseMessageFilter maps both absent and negative limits to -1.
		if statsGroupBy != query.ViewNoStats || (r.URL.Query().Has("limit") && filter.Pagination.Limit <= 0) {
			writeError(w, http.StatusBadRequest, "invalid_group_by", "Conversation search requires a positive limit and no view_type")
			return
		}
		result, err = grouped.SearchFastConversations(r.Context(), q, filter, limit, offset)
	} else {
		result, err = engine.SearchFastWithStats(r.Context(), q, queryStr, filter, statsGroupBy, limit, offset)
	}
	if err != nil {
		if s.writeIfSearchUnavailable(w, err) {
			return
		}
		if query.IsEncodingError(err) {
			s.logger.Error("fast search hit invalid UTF-8 in the analytics cache", "error", err)
			writeError(w, http.StatusInternalServerError, "cache_encoding_error",
				"The analytics cache contains invalid UTF-8. Run 'msgvault build-cache --full-rebuild' and retry.")
			return
		}
		s.logger.Error("fast search failed", "query_shape", queryShapeForRequest(r), "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Search failed")
		return
	}

	summaries := make([]MessageSummary, len(result.Messages))
	for i, m := range result.Messages {
		summaries[i] = toMessageSummaryFromQuery(m)
	}

	var conversations []ConversationHit
	if grouped != nil {
		rows := representatives(result.Conversations)
		if !s.maskSearchResults(w, r, rows, result.Conversations) {
			return
		}
		conversations = conversationHits(result.Conversations, rows)
	} else if !s.maskMessageSummaries(w, r, summaries, nil) {
		return
	}
	writeJSON(w, http.StatusOK, SearchFastResponse{
		Conversations:    conversations,
		HasMore:          result.HasMore,
		Hints:            result.Hints,
		Warnings:         search.LiteralORWarnings(queryStr),
		IndexState:       indexState,
		Query:            queryStr,
		Messages:         summaries,
		TotalCount:       result.TotalCount,
		Stats:            toTotalStatsResponse(result.Stats),
		AppliedSourceIDs: append([]int64(nil), filter.SourceIDs...),
	})
}

// handleDeepSearch performs composite full-text search, or exact body-only
// search when scope=body is requested.
// GET /api/v1/search/deep?q=invoice&scope=body&offset=0&limit=100&source_id=1&hide_deleted=true.
func (s *Server) handleDeepSearch(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	queryStr := r.URL.Query().Get("q")
	if queryStr == "" {
		writeError(w, http.StatusBadRequest, "missing_query", "Query parameter 'q' is required")
		return
	}
	const bodyScope = "body"
	scope := r.URL.Query().Get("scope")
	if scope != "" && scope != bodyScope {
		writeError(w, http.StatusBadRequest, "invalid_scope", "Invalid search scope. Must be 'body' or omitted")
		return
	}

	filter, err := parseMessageFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	q := search.ParseWithOR(queryStr, scope != bodyScope)
	if err := q.Err(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if scope == bodyScope && len(q.TextTerms) == 0 {
		writeError(w, http.StatusBadRequest, "missing_free_text",
			"Body-scoped search requires at least one free-text term")
		return
	}
	if filter.SourceIDs != nil {
		writeError(w, http.StatusBadRequest, "unsupported_filter",
			"Deep search does not support source_ids filters")
		return
	}

	// Exact body-only search rejects view filters whose exact MessageFilter
	// semantics cannot be preserved through search.Query. Generic Deep search
	// below keeps the complete filter independent from user-entered operators.
	if scope == bodyScope && (filter.Sender != "" || filter.SenderName != "" ||
		filter.Recipient != "" || filter.RecipientName != "" ||
		filter.Domain != "" || filter.Label != "" ||
		filter.TimeRange.Period != "" || filter.HasEmptyTargets() ||
		filter.MessageType != "" || filter.ListID != "") {
		writeError(w, http.StatusBadRequest, "unsupported_filter",
			"Body search does not support sender, sender_name, recipient, "+
				"recipient_name, domain, label, time_period, empty_targets, "+
				"message_type, or list_id filters")
		return
	}

	// Deep search uses its own pagination defaults (100 rows) rather
	// than parseMessageFilter's 500-row default for list endpoints.
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	grouped, ok := conversationSearch[query.ConversationSearcher](w, r, engine)
	if !ok {
		return
	}
	if grouped != nil && scope != bodyScope {
		writeError(w, http.StatusBadRequest, "invalid_group_by", "Grouped deep search requires scope=body")
		return
	}

	// Fetch one extra row to determine has_more accurately.
	var messages []query.MessageSummary
	var hits []query.ConversationHit
	var hasMore bool
	var totalCount int64
	var stats *query.TotalStats
	if scope == bodyScope {
		merged := query.MergeFilterIntoQuery(q, filter)
		if filter.HideDeletedFromSource {
			merged.DeletionScope = search.DeletionScopeActive
		} else {
			// Preserve the pre-2.12 deep-search contract: omitted or false
			// hide_deleted includes retained source-deleted messages.
			merged.DeletionScope = search.DeletionScopeAny
		}
		var result *query.SearchFastResult
		if grouped != nil {
			result, err = grouped.SearchBodyConversations(r.Context(), merged, limit, offset)
			if err == nil {
				hits, hasMore = result.Conversations, result.HasMore
				messages = representatives(hits)
			}
		} else {
			bodySearcher, ok := engine.(query.MessageBodySearcher)
			if !ok {
				writeError(w, http.StatusNotImplemented, "body_search_unavailable",
					"Query engine does not support exact message body search")
				return
			}
			result, err = bodySearcher.SearchMessageBodies(r.Context(), merged, limit+1, offset)
			if err == nil {
				messages = result.Messages
			}
		}
	} else {
		searchScope := *q
		if filter.HideDeletedFromSource {
			searchScope.DeletionScope = search.DeletionScopeActive
		} else {
			// Preserve the pre-2.12 deep-search contract: omitted or false
			// hide_deleted includes retained source-deleted messages.
			searchScope.DeletionScope = search.DeletionScopeAny
		}
		var result *query.SearchFastResult
		result, err = engine.SearchDeepWithStats(r.Context(), &searchScope, filter, limit+1, offset)
		if err == nil {
			messages = result.Messages
			totalCount = result.TotalCount
			stats = result.Stats
		}
	}
	if err != nil {
		if s.writeIfSearchUnavailable(w, err) {
			return
		}
		if scope == bodyScope && errors.Is(err, bodycontext.ErrInvalidQuery) {
			writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
			return
		}
		if scope == bodyScope && (errors.Is(err, query.ErrMessageBodySearchUnavailable) ||
			errors.Is(err, bodycontext.ErrIndexStale)) {
			writeError(w, http.StatusServiceUnavailable, "body_search_index_unavailable", err.Error())
			return
		}
		s.logger.Error("deep search failed", "query", queryStr, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Search failed")
		return
	}

	if len(messages) > limit {
		hasMore = true
		messages = messages[:limit]
	}
	if scope == bodyScope {
		if hasMore || (offset > 0 && len(messages) == 0) {
			totalCount = -1
		} else {
			totalCount = int64(offset + len(messages))
		}
	} else if totalCount >= 0 {
		hasMore = totalCount > int64(offset+len(messages))
	}

	summaries := []MessageSummary{}
	var conversations []ConversationHit
	if grouped != nil {
		if !s.maskSearchResults(w, r, messages, hits) {
			return
		}
		conversations = conversationHits(hits, messages)
	} else {
		summaries = make([]MessageSummary, len(messages))
		for i, m := range messages {
			summaries[i] = toMessageSummaryFromQuery(m)
		}
	}
	var bodyContexts []BodySearchContext
	if scope == bodyScope {
		bodyContexts = make([]BodySearchContext, len(messages))
		for i, message := range messages {
			bodyContexts[i] = toBodySearchContext(message)
		}
	}

	var warnings []string
	if scope != bodyScope {
		warnings = search.LiteralORWarnings(queryStr)
	}
	if grouped == nil && !s.maskMessageSummaries(w, r, summaries, bodyContexts) {
		return
	}
	writeJSON(w, http.StatusOK, DeepSearchResponse{
		Conversations: conversations,
		Warnings:      warnings,
		IndexState:    agentIndexState(r),
		Query:         queryStr,
		Scope:         scope,
		Messages:      summaries,
		BodyContexts:  bodyContexts,
		Count:         len(messages),
		TotalCount:    totalCount,
		Stats:         toTotalStatsResponse(stats),
		HasMore:       hasMore,
		Offset:        offset,
		Limit:         limit,
	})
}

func (s *Server) handleTextConversations(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := s.textEngine(r.Context(), w)
	if !ok {
		return
	}
	snapshotReader, ok := s.textSnapshotReader(textEngine, w)
	if !ok {
		return
	}

	filter, err := parseTextFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if filter.Pagination.Limit <= 0 {
		filter.Pagination.Limit = 100
	}
	if filter.Pagination.Limit > maxPageSize {
		filter.Pagination.Limit = maxPageSize
	}

	requestLimit := filter.Pagination.Limit
	filter.Pagination.Limit = requestLimit + 1
	rows, cacheRevision, err := snapshotReader.ListConversationsSnapshot(
		r.Context(), filter,
	)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("text conversations query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Text conversations query failed")
		return
	}

	hasMore := len(rows) > requestLimit
	if hasMore {
		rows = rows[:requestLimit]
	}

	conversations := make([]TextConversationRow, len(rows))
	for i, row := range rows {
		conversations[i] = toTextConversationRow(row)
	}

	writeJSON(w, http.StatusOK, TextConversationsResponse{
		CacheRevision: cacheRevision,
		Count:         len(conversations),
		HasMore:       hasMore,
		Offset:        filter.Pagination.Offset,
		Limit:         requestLimit,
		Conversations: conversations,
	})
}

func (s *Server) handleTextAggregates(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := s.textEngine(r.Context(), w)
	if !ok {
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		viewTypeStr = "contacts"
	}
	viewType, ok := parseTextViewType(viewTypeStr)
	if !ok || viewType == query.TextViewConversations {
		writeError(w, http.StatusBadRequest, "invalid_view_type",
			"Invalid view_type. Must be one of: contacts, contact_names, sources, labels, time")
		return
	}

	opts, err := parseTextAggregateOptions(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	rows, err := textEngine.TextAggregate(r.Context(), viewType, opts)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("text aggregate query failed", "view_type", viewTypeStr, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Text aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	writeJSON(w, http.StatusOK, AggregateResponse{
		ViewType: textViewTypeString(viewType),
		Rows:     jsonRows,
	})
}

func (s *Server) handleTextConversationMessages(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := s.textEngine(r.Context(), w)
	if !ok {
		return
	}
	snapshotReader, ok := s.textSnapshotReader(textEngine, w)
	if !ok {
		return
	}

	idStr := r.PathValue("id")
	conversationID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || conversationID < 1 {
		writeError(w, http.StatusBadRequest, "invalid_id", "Conversation ID must be a positive integer")
		return
	}

	filter, err := parseTextFilter(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	filter.SearchQuery = r.URL.Query().Get("search_query")
	if filter.Pagination.Limit <= 0 {
		filter.Pagination.Limit = maxPageSize
	}
	if filter.Pagination.Limit > maxPageSize {
		filter.Pagination.Limit = maxPageSize
	}

	requestLimit := filter.Pagination.Limit
	filter.Pagination.Limit = requestLimit + 1
	messages, cacheRevision, err := snapshotReader.ListConversationMessagesSnapshot(
		r.Context(), conversationID, filter,
	)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("text conversation messages query failed", "conversation_id", conversationID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Text conversation messages query failed")
		return
	}

	hasMore := len(messages) > requestLimit
	if hasMore {
		messages = messages[:requestLimit]
	}
	if messages == nil {
		messages = []query.MessageSummary{}
	}
	if !s.fillQuerySummaryMarks(w, r, messages) {
		return
	}

	writeJSON(w, http.StatusOK, TextMessagesResponse{
		CacheRevision: cacheRevision,
		Count:         len(messages),
		HasMore:       hasMore,
		Offset:        filter.Pagination.Offset,
		Limit:         requestLimit,
		Messages:      messages,
	})
}

func (s *Server) handleTextSearch(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := s.textEngine(r.Context(), w)
	if !ok {
		return
	}

	queryStr := r.URL.Query().Get("q")
	if queryStr == "" {
		writeError(w, http.StatusBadRequest, "missing_query", "Query parameter 'q' is required")
		return
	}

	offset, _, err := queryInt(r, "offset")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if offset < 0 {
		offset = 0
	}
	limit, _, err := queryInt(r, "limit")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	var sourceID *int64
	if id, present, err := queryInt64(r, "source_id"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if present {
		sourceID = &id
	}

	messages, err := textEngine.TextSearch(r.Context(), queryStr, sourceID, limit+1, offset)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("text search failed", "query", queryStr, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Text search failed")
		return
	}

	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	if messages == nil {
		messages = []query.MessageSummary{}
	}
	if !s.fillQuerySummaryMarks(w, r, messages) {
		return
	}

	writeJSON(w, http.StatusOK, TextSearchResponse{
		AppliedSourceID: sourceID,
		Count:           len(messages),
		HasMore:         hasMore,
		Offset:          offset,
		Limit:           limit,
		Messages:        messages,
	})
}

func (s *Server) handleTextStats(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := s.textEngine(r.Context(), w)
	if !ok {
		return
	}

	var opts query.TextStatsOptions
	if id, ok, err := queryInt64(r, "source_id"); err != nil {
		s.rejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceID = &id
	}
	opts.SearchQuery = r.URL.Query().Get("search_query")
	var err error
	opts.Drill, err = parseTextDrill(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}

	stats, err := textEngine.GetTextStats(r.Context(), opts)
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		s.logger.Error("text stats query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Text stats query failed")
		return
	}

	writeJSON(w, http.StatusOK, toTotalStatsResponse(stats))
}

// isEngineUnsupported reports whether err indicates the configured query
// engine cannot satisfy the requested operation. Postgres and remote engines
// both have methods that return sentinel errors instead of data; mapping
// those to a stable status code keeps the API honest about engine
// capabilities rather than emitting 500 for predictable misses.
func isEngineUnsupported(err error) bool {
	return errors.Is(err, query.ErrNotImplemented) || errors.Is(err, daemonclient.ErrNotSupported)
}

type archivedMessageRawReader interface {
	GetArchivedMessageRaw(ctx context.Context, id int64) ([]byte, error)
}

// handleMessageInline serves a CID-referenced inline MIME part (e.g. an
// embedded image) from the raw message data. The CID is passed as a `cid`
// query parameter so values containing `/` (legal per RFC 5322) round-trip
// without ambiguity in the routing layer.
func (s *Server) handleMessageInline(w http.ResponseWriter, r *http.Request) {
	engine := s.queryEngineForContext(r.Context())

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "Message ID must be a number")
		return
	}

	cidParam := r.URL.Query().Get("cid")
	if cidParam == "" {
		writeError(w, http.StatusBadRequest, "missing_cid", "Missing 'cid' query parameter")
		return
	}
	if strings.HasPrefix(cidParam, "remote-image:") {
		s.serveArchivedRemoteImage(w, r, id, cidParam)
		return
	}
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	loadRaw := func(ctx context.Context) ([]byte, error) {
		if reader, ok := s.store.(archivedMessageRawReader); ok {
			return reader.GetArchivedMessageRaw(ctx, id)
		}
		return engine.GetMessageRaw(ctx, id)
	}

	entry, err := s.inlineCache.Parsed(r.Context(), id, loadRaw)
	if err != nil {
		switch {
		case isEngineUnsupported(err):
			writeError(w, http.StatusNotImplemented, "not_supported", "Inline MIME parts are not available on this engine")
		case errors.Is(err, inlinecache.ErrRawNotFound):
			writeError(w, http.StatusNotFound, "not_found", "Message raw data not found")
		default:
			s.logger.Error("failed to get raw MIME for inline part", "error", err, "id", id, "cid", cidParam)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load message")
		}
		return
	}
	if entry.Err != nil {
		switch {
		case errors.Is(entry.Err, inlinecache.ErrRawTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Message too large to render inline images")
		case errors.Is(entry.Err, inlinecache.ErrTooManyParts):
			writeError(w, http.StatusUnprocessableEntity, "too_many_inline_parts", "Message has too many inline parts to render")
		default:
			s.logger.Error("failed to parse MIME for inline part", "error", entry.Err, "id", id, "cid", cidParam)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to parse message")
		}
		return
	}

	part, ok := entry.Lookup(cidParam)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "Inline part not found")
		return
	}
	ct := strings.ToLower(strings.TrimSpace(part.ContentType))
	if !strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "image/svg") {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_type", "Inline content type not permitted")
		return
	}
	if len(part.Content) > inlinecache.MaxPartBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Inline part exceeds size cap")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(part.Content)
}
