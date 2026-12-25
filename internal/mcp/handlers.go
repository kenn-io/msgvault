package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mcp/readermarks"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/personscope"
	personresolver "go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/readonly"
	"go.kenn.io/msgvault/internal/savedview"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/chunkmatch"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	maxLimit               = 1000
	maxSearchMessagesLimit = 50
	defaultSearchLimit     = 20
	// searchContextChars is the max byte length of each matches[] snippet in
	// search_message_bodies and search_in_message.
	searchContextChars   = 300
	defaultBodyChars     = 2000
	bodyFormatAuto       = "auto"
	bodyFormatText       = "text"
	bodyFormatHTML       = "html"
	bodyFormatHTMLText   = "html_text" // text converted from an HTML body with no stored text
	toolArgQuery         = "query"
	toolArgLimit         = "limit"
	toolArgCursor        = "cursor"
	toolArgPersonID      = "person_id"
	toolArgETag          = "etag"
	toolArgParticipantID = "participant_id"
	toolArgMode          = "mode"
	toolArgMessageID     = "message_id"
	toolArgAfter         = "after"
	toolArgBefore        = "before"
	toolArgAccount       = "account"
	toolArgOffset        = "offset"
	toolArgLength        = "length"
	toolArgSourceMsgID   = "source_message_id"
	toolArgSourceID      = "source_id"
	toolArgThreadID      = "thread_id"
	toolArgMinScore      = "min_score"
	toolArgMaxChars      = "max_chars"
	toolArgAttachmentID  = "attachment_id"
	toolArgDestination   = "destination"
	toolArgFrom          = "from"
	toolArgGroupBy       = "group_by"
	toolArgDomains       = "domains"
	toolArgSender        = "sender"
	toolArgList          = "list"
	// maxBodyChars caps the body slice returned by get_message regardless of what
	// the caller requests via max_chars. Prevents a single tool call from flooding
	// the context window; callers page forward using offset.
	maxBodyChars = 4000
	// maxContextSnippets is the maximum number of match excerpts returned for a single message.
	maxContextSnippets = 5
	// totalCountUnknown is returned when the backend cannot report a full match
	// count (hybrid/vector ranking depth, or list_messages without a separate
	// count query). Clients should use has_more for paging.
	totalCountUnknown = -1
)

type paginatedResponse[T any] struct {
	Data     []T   `json:"data"`
	Total    int64 `json:"total"`
	Returned int   `json:"returned"`
	Offset   int   `json:"offset"`
	HasMore  bool  `json:"has_more"`
}

func newPaginatedResponse[T any](data []T, total int64, offset int) paginatedResponse[T] {
	if data == nil {
		data = []T{}
	}
	returned := len(data)
	return paginatedResponse[T]{
		Data:     data,
		Total:    total,
		Returned: returned,
		Offset:   offset,
		HasMore:  int64(offset+returned) < total,
	}
}

// newPaginatedResponseNoTotal builds a page when the backend cannot report a
// total match count. total is always totalCountUnknown; use has_more to page.
func newPaginatedResponseNoTotal[T any](data []T, offset int, hasMore bool) paginatedResponse[T] {
	if data == nil {
		data = []T{}
	}
	return paginatedResponse[T]{
		Data:     data,
		Total:    totalCountUnknown,
		Returned: len(data),
		Offset:   offset,
		HasMore:  hasMore,
	}
}

func searchLimitArg(args map[string]any) int {
	limit := limitArg(args, toolArgLimit, defaultSearchLimit)
	if limit <= 0 {
		return defaultSearchLimit
	}
	if limit > maxSearchMessagesLimit {
		return maxSearchMessagesLimit
	}
	return limit
}

func listLimitArg(args map[string]any) int {
	return searchLimitArg(args)
}

type handlers struct {
	marks                *store.Store
	toolDiscovery        toolDiscovery
	embeddingStatus      EmbeddingStatusReader
	delegatedOnly        bool
	sensitiveConfirm     bool
	downloads            *downloadCache
	engine               query.Engine
	archiveSQLQuerier    ArchiveSQLQuerier
	attachmentsDir       string
	attachmentReader     AttachmentReader
	manifestSaver        DeletionManifestSaver
	hybridSearcher       HybridSearcher
	similarSearcher      SimilarSearcher
	dataDir              string
	mediaSearcher        MediaSearcher
	personFileSearcher   PersonFileSearcher
	peopleBackend        peoplebrowser.Backend
	directoryBackend     peoplebrowser.DirectoryLister
	semanticPeople       peoplebrowser.SemanticPeopleSearcher
	organizationBackend  peoplebrowser.OrganizationLister
	savedViews           savedview.Service
	meetings             MeetingBackend
	calendar             CalendarBackend
	calEvents            CalendarEventsBackend
	timelineBackend      TimelineBackend
	personAgendaBackend  PersonAgendaBackend
	personCards          PersonCardsBackend
	personTierBackend    PersonTierBackend
	kata                 KataBackend
	identityReview       IdentityReviewBackend
	personCardDAV        PersonCardDAVBackend
	messageTags          MessageTagBackend
	personCreator        PersonCreator
	messageArchive       MessageArchiveBackend
	identityScoring      IdentityScoringBackend
	drafts               DraftRunner
	contactRoutesBackend ContactRoutesBackend
	chatDiscoveryBackend ChatDiscoveryBackend
	emailFamilyBackend   EmailFamilyBackend
	deliveryPolicies     DeliveryPolicyBackend
	// deletionSelections is set only when the daemon supports selection staging.
	deletionSelections OperationBackend

	// Optional vector-search wiring. When hybridEngine is nil, the
	// search_message_bodies handler rejects mode=vector and mode=hybrid with
	// a vector_not_enabled error. backend is additionally required by
	// the find_similar_messages handler to load seed vectors and
	// resolve the active generation.
	hybridEngine   *hybrid.Engine
	vectorCfg      vector.Config
	backend        vector.Backend
	visualSearcher VisualSearcher
}

// ArchiveSQLQuerier executes SQL confined to published archive analytics data.
type ArchiveSQLQuerier interface {
	QueryArchiveSQL(ctx context.Context, sql string, fresh bool) (*query.QueryResult, *daemonclient.CacheBuildAccepted, error)
}

func (h *handlers) querySQL(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	sql, ok := args["sql"].(string)
	if !ok || strings.TrimSpace(sql) == "" {
		return toolErrorResult("sql is required"), nil
	}
	if err := readonly.EnsureReadOnly(sql); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	fresh, _ := args["fresh"].(bool)
	if h.archiveSQLQuerier == nil {
		return toolErrorResult("SQL queries are unavailable"), nil
	}
	result, accepted, err := h.archiveSQLQuerier.QueryArchiveSQL(ctx, sql, fresh)
	if err != nil {
		return nil, newInternalError("query SQL", err)
	}
	if accepted != nil {
		return jsonResult(accepted)
	}
	return jsonResult(result)
}

type VisualSearcher interface {
	SearchVisualAttachments(ctx context.Context, request VisualSearchRequest) (*visual.SearchResponse, error)
}

type VisualSearchRequest struct {
	Text           string
	Image          []byte
	Limit          int
	Cursor         string
	SenderPersonID int64
	PersonID       int64
	ParticipantID  int64
	Directions     []personscope.Direction
	SourceID       int64
	MessageID      int64
	Filename       string
	MIMEPrefix     string
	After, Before  *time.Time
}

func (h *handlers) searchVisualAttachments(ctx context.Context, req toolRequest) (*toolResult, error) {
	if h.visualSearcher == nil {
		return toolErrorResult("visual_search_not_ready: visual attachment search is unavailable"), nil
	}
	args := req.GetArguments()
	text, _ := args[bodyFormatText].(string)
	imageBase64, _ := args["image_base64"].(string)
	if (strings.TrimSpace(text) == "") == (imageBase64 == "") {
		return toolErrorResult("invalid_visual_query: provide exactly one of text or image_base64"), nil
	}
	limit := 20
	if raw, ok := args[toolArgLimit].(float64); ok {
		if raw < 1 || raw > 100 || raw != math.Trunc(raw) {
			return toolErrorResult("invalid_limit: limit must be between 1 and 100"), nil
		}
		limit = int(raw)
	}
	senderPersonID := int64(0)
	if raw, ok := args["sender_person_id"].(float64); ok {
		if raw < 1 || raw > math.MaxInt64 || raw != math.Trunc(raw) {
			return toolErrorResult("invalid_sender_person_id: sender_person_id must be positive"), nil
		}
		senderPersonID = int64(raw)
	}
	parsePositiveID := func(name string) (int64, *toolResult) {
		raw, exists := args[name].(float64)
		if !exists {
			return 0, nil
		}
		if raw < 1 || raw > math.MaxInt64 || raw != math.Trunc(raw) {
			return 0, toolErrorResult("invalid_" + name + ": " + name + " must be positive")
		}
		return int64(raw), nil
	}
	sourceID, toolErr := parsePositiveID("source_id")
	if toolErr != nil {
		return toolErr, nil
	}
	messageID, toolErr := parsePositiveID(toolArgMessageID)
	if toolErr != nil {
		return toolErr, nil
	}
	personID, toolErr := parsePositiveID(toolArgPersonID)
	if toolErr != nil {
		return toolErr, nil
	}
	participantID, toolErr := parsePositiveID(toolArgParticipantID)
	if toolErr != nil {
		return toolErr, nil
	}
	rawDirections, err := stringArrayArg(args, "directions")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	var directions []personscope.Direction
	if len(rawDirections) > 0 {
		directions = make([]personscope.Direction, len(rawDirections))
		for i, raw := range rawDirections {
			directions[i] = personscope.Direction(raw)
		}
		if _, _, err := personresolver.NormalizeDirections(directions); err != nil {
			return toolErrorResult(err.Error()), nil
		}
	}
	if senderPersonID > 0 && (personID > 0 || participantID > 0 || len(directions) > 0) {
		return toolErrorResult("sender_person_id cannot be combined with person_id, participant_id, or directions"), nil
	}
	if personID > 0 && participantID > 0 {
		return toolErrorResult("person_id and participant_id are mutually exclusive"), nil
	}
	if len(directions) > 0 && personID == 0 && participantID == 0 {
		return toolErrorResult("directions require person_id or participant_id"), nil
	}
	cursor, _ := args[toolArgCursor].(string)
	filename, _ := args["filename"].(string)
	mimePrefix, _ := args["mime_prefix"].(string)
	after, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	before, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if after != nil && before != nil && !after.Before(*before) {
		return toolErrorResult("invalid date range: after must be before before"), nil
	}
	var image []byte
	if imageBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(imageBase64)
		if err != nil || int64(len(decoded)) > visual.MaxQueryImageBytes {
			return toolErrorResult("invalid_visual_query: image_base64 is invalid or too large"), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
		}
		image = decoded
	}
	response, err := h.visualSearcher.SearchVisualAttachments(ctx, VisualSearchRequest{
		Text: text, Image: image, Limit: limit, Cursor: cursor, SenderPersonID: senderPersonID,
		PersonID: personID, ParticipantID: participantID, Directions: directions,
		SourceID: sourceID, MessageID: messageID, Filename: filename, MIMEPrefix: mimePrefix,
		After: after, Before: before,
	})
	if err != nil {
		if result := translateDaemonRequestError(err); result != nil {
			return result, nil
		}
		return toolErrorResult("visual_search_failed: " + err.Error()), nil
	}
	return jsonResult(response)
}

type PersonFileSearcher interface {
	SearchPersonFiles(ctx context.Context, request PersonFileSearchRequest) (generated.PersonFileSearchHTTPResponse, error)
}

type PersonFileSearchRequest struct {
	PersonID     int64
	Directions   []personscope.Direction
	After        *time.Time
	Before       *time.Time
	Filename     string
	MIMEFamilies []query.FileMIMEFamily
	Limit        int
	Cursor       string
}

func (h *handlers) searchPersonFiles(ctx context.Context, req toolRequest) (*toolResult, error) {
	if h.personFileSearcher == nil {
		return toolErrorResult("person_file_search_unavailable: person file search is not configured"), nil
	}
	args := req.GetArguments()
	personID, err := getIDArg(args, toolArgPersonID)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	rawDirections, err := stringArrayArg(args, "directions")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	var directions []personscope.Direction
	if len(rawDirections) > 0 {
		directions = make([]personscope.Direction, len(rawDirections))
	}
	for i, raw := range rawDirections {
		directions[i] = personscope.Direction(raw)
	}
	normalizedDirections, _, err := personresolver.NormalizeDirections(directions)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if len(directions) > 0 {
		directions = normalizedDirections
	}
	after, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	before, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if after != nil && before != nil && !after.Before(*before) {
		return toolErrorResult("invalid date range: after must be before before"), nil
	}
	rawFamilies, err := stringArrayArg(args, "mime_families")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	families := make([]query.FileMIMEFamily, len(rawFamilies))
	for i, raw := range rawFamilies {
		family := query.FileMIMEFamily(strings.ToLower(strings.TrimSpace(raw)))
		switch family {
		case query.FileMIMEImage, query.FileMIMEPDF, query.FileMIMEAudio, query.FileMIMEVideo,
			query.FileMIMEText, query.FileMIMEDocument, query.FileMIMEArchive, query.FileMIMEOther:
			families[i] = family
		default:
			return toolErrorResult(fmt.Sprintf("unknown file MIME family %q", raw)), nil
		}
	}
	limit := 100
	if _, found := args[toolArgLimit]; found {
		parsed, parseErr := positiveInt64Arg(args, toolArgLimit)
		if parseErr != nil || parsed > 100 {
			return toolErrorResult("limit must be an integer between 1 and 100"), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
		}
		limit = int(parsed)
	}
	filename, _ := args["filename"].(string)
	cursor, _ := args[toolArgCursor].(string)
	response, err := h.personFileSearcher.SearchPersonFiles(ctx, PersonFileSearchRequest{
		PersonID: personID, Directions: directions, After: after, Before: before,
		Filename: strings.TrimSpace(filename), MIMEFamilies: families, Limit: limit, Cursor: cursor,
	})
	if err != nil {
		return toolErrorResult("person file search failed: " + err.Error()), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
	}
	return jsonResult(response)
}

// AttachmentReader fetches content-addressed attachment bytes. It is optional:
// local MCP servers can read from attachmentsDir, while daemon-routed MCP
// servers can fetch the bytes over HTTP.
type AttachmentReader interface {
	ReadAttachment(ctx context.Context, contentHash string) ([]byte, error)
}

// DeletionManifestSaver persists staged deletion manifests. It is optional:
// direct/local MCP servers can save under dataDir, while daemon-routed MCP
// servers save through the selected daemon.
type DeletionManifestSaver interface {
	SaveManifest(ctx context.Context, manifest *deletion.Manifest) error
}

// HybridSearcher runs vector/hybrid searches outside the MCP process. The
// daemon-backed CLI uses this so MCP does not open local vector stores.
type HybridSearcher interface {
	SearchHybrid(ctx context.Context, req HybridSearchRequest) (*HybridSearchResult, error)
}

type HybridSearchRequest struct {
	SourceID       *int64
	Query          string
	Mode           string
	Account        string
	AccountScopes  []search.AccountScope
	Collection     string
	Limit          int
	Offset         int
	IncludeMatches bool
	MinScore       float64
}

type HybridSearchMatch struct {
	CharOffset *int
	Snippet    string
	Line       *int
	Score      float64
}

type HybridSearchHit struct {
	ID               int64
	Summary          *query.MessageSummary
	RRFScore         *float64
	BM25Score        *float64
	VectorScore      *float64
	SubjectBoosted   bool
	Matches          []HybridSearchMatch
	MatchesTruncated bool
}

type HybridSearchResult struct {
	Hits          []HybridSearchHit
	PoolSaturated bool
	Accelerator   string
	Generation    HybridGeneration
	HasMore       bool
	TookMS        int64
	Timings       HybridSearchTimings
}

type HybridSearchTimings struct {
	QueryEmbeddingMS   int64 `json:"query_embedding_ms"`
	RetrievalMS        int64 `json:"retrieval_ms"`
	HydrationMS        int64 `json:"hydration_ms"`
	DaemonForwardingMS int64 `json:"daemon_forwarding_ms,omitzero"`
}

type SimilarSearchTimings struct {
	SeedLookupMS       int64 `json:"seed_lookup_ms"`
	RetrievalMS        int64 `json:"retrieval_ms"`
	HydrationMS        int64 `json:"hydration_ms"`
	DaemonForwardingMS int64 `json:"daemon_forwarding_ms,omitzero"`
}

type SimilarSearcher interface {
	FindSimilar(ctx context.Context, req SimilarSearchRequest) (*SimilarSearchResult, error)
}

type SimilarSearchRequest struct {
	SourceID      *int64
	AccountScopes []search.AccountScope
	MessageID     int64
	Limit         int
	Account       string
	MessageType   string
	After         *time.Time
	Before        *time.Time
	HasAttachment *bool
}

type SimilarSearchResult struct {
	SeedMessageID int64
	Accelerator   string
	Generation    HybridGeneration
	TookMS        int64
	Timings       SimilarSearchTimings
	Messages      []query.MessageSummary
}

type expectedHandlerError struct {
	message string
}

func (e *expectedHandlerError) Error() string { return e.message }

type daemonAPIErrorCoder interface {
	APIErrorCode() string
}

func translateDaemonRequestError(err error) *toolResult {
	if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
		return toolErrorResult(local.Error())
	}
	var coded daemonAPIErrorCoder
	if !errors.As(err, &coded) {
		return nil
	}

	var message string
	switch coded.APIErrorCode() {
	case "permission_denied", "unsupported_agent_scope", "invalid_scope", "search_index_incomplete", "mailbox_not_synced", "invalid_meeting_subtitles", "invalid_meeting_format", "context_budget_too_small":
		// These known public diagnostics explain how the caller can repair the request.
		message = coded.APIErrorCode() + ": " + daemonErrorMessage(err)
	case "unauthorized":
		message = "unauthorized: Archive authentication failed"
	case "visual_search_not_ready":
		message = "visual_search_not_ready: visual attachment search is unavailable"
	case "vector_initializing":
		message = "vector_initializing: vector search is still initializing"
	case "vector_init_failed":
		message = "vector_init_failed: vector search failed to initialize"
	case "invalid_query":
		message = "invalid_query: search query is invalid"
	case "unsupported_filter_mode":
		message = "unsupported_filter_mode: a filter is not supported in this search mode"
	case "invalid_account":
		message = "invalid_account: account filter is invalid"
	case "account_not_found":
		message = "account_not_found: requested account was not found"
	case "pagination_unsupported":
		message = "pagination_unsupported: this search mode does not support the requested page"
	case "pagination_limit":
		message = "pagination_limit: requested offset exceeds the available search window"
	case "invalid_limit":
		message = "invalid_limit: result limit is invalid"
	case "body_search_unavailable":
		message = "body_search_unavailable: exact message body search is unavailable"
	case "body_search_index_unavailable":
		message = "body_search_index_unavailable: message body search index is unavailable; ask the archive owner to search or run rebuild-fts, then retry"
	case "invalid_message_id":
		message = "invalid_message_id: seed message ID is invalid"
	case "query_timeout":
		message = "query_timeout: the request exceeded its time limit; narrow the request and retry"
	case "query_canceled":
		message = "query_canceled: the request was canceled before it completed"
	default:
		return nil
	}
	return toolErrorResult(message)
}

func daemonErrorMessage(err error) string {
	if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok && apiErr.Message != "" {
		return apiErr.Message
	}
	return "grant does not authorize this operation or account scope"
}

func dependencyError(operation string, err error) (*toolResult, error) {
	if expected, ok := errors.AsType[*expectedHandlerError](err); ok {
		return toolErrorResult(expected.message), nil
	}
	if result := translateVectorErr(err); result != nil {
		return result, nil
	}
	if result := translateDaemonRequestError(err); result != nil {
		return result, nil
	}
	return nil, newInternalError(operation, err)
}

func messageLookupError(operation string, err error) (*toolResult, error) {
	if errors.Is(err, os.ErrNotExist) || err.Error() == "not found" {
		return toolErrorResult("message not found"), nil
	}
	return dependencyError(operation, err)
}

func bodySearchError(err error) (*toolResult, error) {
	switch {
	case errors.Is(err, query.ErrMessageBodySearchUnavailable):
		return toolErrorResult("search failed: exact message body search is unavailable"), nil
	case errors.Is(err, bodycontext.ErrIndexStale):
		return toolErrorResult("search failed: message body search index layout is stale"), nil
	case errors.Is(err, bodycontext.ErrInvalidQuery):
		return toolErrorResult("search failed: invalid message body search query"), nil
	default:
		if result := translateDaemonRequestError(err); result != nil {
			return result, nil
		}
		return nil, newInternalError("search message bodies", err)
	}
}

// translateVectorErr maps well-known vector sentinel errors to MCP tool
// error results. Returns nil if the error is not a known sentinel
// (callers should wrap it themselves).
func translateVectorErr(err error) *toolResult {
	switch {
	case errors.Is(err, vector.ErrNotEnabled):
		return toolErrorResult(
			"vector_not_enabled: vector search is not configured",
		)
	case errors.Is(err, vector.ErrIndexStale):
		if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok && apiErr.Message != "" {
			return toolErrorResult("index_stale: " + apiErr.Message)
		}
		return toolErrorResult(
			"index_stale: the vector index does not match configured embedding settings; " +
				"if the embedding settings on the archive host changed since its daemon started, restart that daemon; otherwise align [vector.embed.scope] accounts for an existing account-scoped index, or run `msgvault embeddings build --full-rebuild`",
		)
	case errors.Is(err, vector.ErrIndexBuilding):
		return toolErrorResult(
			"index_building: the initial vector index is still being built",
		)
	case errors.Is(err, vector.ErrIndexScopeMismatch):
		return toolErrorResult(
			"index_scope_mismatch: the vector index scope does not cover this query; " +
				"add a matching message_type filter or rebuild embeddings for the requested scope",
		)
	case errors.Is(err, vector.ErrNoActiveGeneration):
		return toolErrorResult(
			"no_active_generation: vector search has no active index yet; " +
				"run `msgvault embeddings build` to build one",
		)
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		return toolErrorResult(
			"embedding_timeout: the embedding endpoint did not respond in time; " +
				"retry, or raise [vector.embeddings].timeout in config",
		)
	}
	return nil
}

// getAccountID looks up a source ID by its identifier, preferring an exact
// match and otherwise ignoring letter case, so "Me@gmail.com" names the same
// source as "me@gmail.com"; failing that, by its display name, which for an
// IMAP source is often its mailbox address. Returns nil if account is empty
// (no filter), or an error if not found.
func (h *handlers) getAccountID(ctx context.Context, account string) (*int64, error) {
	if account == "" {
		return nil, nil //nolint:nilnil // empty input -> no filter, not an error
	}
	accounts, err := h.engine.ListAccounts(ctx)
	if err != nil {
		return nil, newInternalError("list accounts", err)
	}
	for _, same := range []func(query.AccountInfo) bool{
		func(acc query.AccountInfo) bool { return acc.Identifier == account },
		func(acc query.AccountInfo) bool { return strings.EqualFold(acc.Identifier, account) },
		func(acc query.AccountInfo) bool {
			return acc.DisplayName != "" && strings.EqualFold(acc.DisplayName, account)
		},
	} {
		var matches []query.AccountInfo
		for _, acc := range accounts {
			if !same(acc) {
				continue
			}
			matches = append(matches, acc)
		}
		if len(matches) == 1 {
			return &matches[0].ID, nil
		}
		if len(matches) > 1 {
			sources := make([]string, 0, len(matches))
			for _, acc := range matches {
				sources = append(sources, fmt.Sprintf("%s (ID %d)", acc.SourceType, acc.ID))
			}
			return nil, &expectedHandlerError{message: fmt.Sprintf("account %s matches multiple sources: %s. Pass one ID as source_id to search_metadata, search_messages, search_message_bodies, semantic_search_messages, find_similar_messages, list_messages, aggregate, or stage_deletion", account, strings.Join(sources, ", "))}
		}
	}
	return nil, &expectedHandlerError{message: "account not found: " + account}
}

// getIDArg extracts a required positive integer ID from the arguments map.
func getIDArg(args map[string]any, key string) (int64, error) {
	v, ok := args[key].(float64)
	if !ok {
		return 0, fmt.Errorf("%s parameter is required", key)
	}
	if v != math.Trunc(v) || v < 1 || v > math.MaxInt64 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return int64(v), nil
}

// getDateArg extracts an optional date (YYYY-MM-DD) from the arguments map.
func getDateArg(args map[string]any, key string) (*time.Time, error) {
	v, ok := args[key].(string)
	if !ok || v == "" {
		return nil, nil //nolint:nilnil // absent optional arg is not an error
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return nil, fmt.Errorf("invalid %s date %q: expected YYYY-MM-DD", key, v)
	}
	return &t, nil
}

// searchMessageItem carries a message summary plus body match excerpts.
// Used by search_message_bodies for keyword, vector, and hybrid results.
// Score is present only when mode=vector/hybrid and explain=true.
type searchMessageItem struct {
	query.MessageSummary

	// MatchesTruncated is true when more than maxContextSnippets (5) match
	// excerpts were found; only the first 5 are returned.
	Matches          []messageMatch        `json:"matches,omitempty"`
	MatchesTruncated bool                  `json:"matches_truncated,omitzero"`
	Score            *hybridScoreBreakdown `json:"score,omitzero"`
}

// Only the two keyword tools advertise the optional grouping fields. Keep
// the legacy and semantic schemas on their original message item types.
type conversationFields struct {
	NewestAt     string   `json:"newest_at,omitzero"`
	MessageCount int64    `json:"message_count,omitzero"`
	Participants []string `json:"participants,omitzero"`
}

type metadataItem struct {
	query.MessageSummary
	conversationFields
}

type keywordItem struct {
	searchMessageItem
	conversationFields
}

func (h *handlers) conversationSearcher(args map[string]any) (query.ConversationSearcher, *toolResult) {
	value, present := args["group_by"]
	if !present {
		return nil, nil
	}
	if value != "conversation" {
		return nil, toolErrorResult("group_by must be conversation or omitted")
	}
	searcher, ok := h.engine.(query.ConversationSearcher)
	if !ok {
		return nil, toolErrorResult("conversation search is unavailable")
	}
	return searcher, nil
}

// searchMessages preserves the legacy combined search tool while clients
// migrate to the split tools. An omitted mode retains metadata-search
// semantics; vector and hybrid modes delegate to semantic_search_messages.
func (h *handlers) searchMessages(ctx context.Context, req toolRequest) (*toolResult, error) {
	mode, _ := req.GetArguments()[toolArgMode].(string)
	switch mode {
	case "":
		return h.searchMetadata(ctx, req)
	case searchModeVector, searchModeHybrid:
		return h.semanticSearchMessages(ctx, req)
	default:
		return toolErrorResult(
			fmt.Sprintf("invalid mode %q: must be %s or %s (or omit for metadata search)", mode, searchModeVector, searchModeHybrid),
		), nil
	}
}

// searchMetadata searches message metadata only (subject, sender, recipients,
// labels, dates). Use search_message_bodies for full-body keyword, vector, or
// hybrid search.
func (h *handlers) searchMetadata(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	grouped, failure := h.conversationSearcher(args)
	if failure != nil {
		return failure, nil
	}

	queryStr, _ := args[toolArgQuery].(string)
	if queryStr == "" {
		return toolErrorResult("query parameter is required"), nil
	}

	q := search.ParseOR(queryStr)
	if err := q.Err(); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	limit := searchLimitArg(args)
	offset := intArg(args, toolArgOffset, 0)

	selection, err := h.resolveReadSelection(ctx, stringArgument(args, toolArgAccount), args)
	if err != nil {
		return dependencyError("resolve metadata-search account", err)
	}

	if selection.sourceID != nil {
		q.AccountIDs = []int64{*selection.sourceID}
	}

	var filter query.MessageFilter
	selection.applyToFilter(&filter)

	if grouped != nil {
		result, err := grouped.SearchFastConversations(ctx, q, filter, limit, offset)
		if err != nil {
			return nil, newInternalError("search metadata by conversation", err)
		}
		if err := readermarks.Search(ctx, h.marks, result); err != nil {
			return nil, newInternalError("load message marks", err)
		}
		hits := result.Conversations
		return jsonResult(metadataPage[query.ConversationHit]{
			paginatedResponse: newPaginatedResponseNoTotal(hits, offset, result.HasMore),
			IndexState:        result.IndexState, Hints: result.Hints, Warnings: search.LiteralORWarnings(queryStr),
		})
	}
	result, err := h.engine.SearchFastWithStats(ctx, q, queryStr, filter, query.ViewNoStats, limit+1, offset)
	if err != nil {
		return nil, newInternalError("search metadata", err)
	}
	if err := readermarks.Search(ctx, h.marks, result); err != nil {
		return nil, newInternalError("load message marks", err)
	}
	hasMore := len(result.Messages) > limit
	if hasMore {
		result.Messages = result.Messages[:limit]
	}
	if result.TotalCount < 0 {
		return jsonResult(searchMetadataResponse{
			paginatedResponse: newPaginatedResponseNoTotal(result.Messages, offset, hasMore), Hints: result.Hints, IndexState: result.IndexState, Warnings: search.LiteralORWarnings(queryStr),
		})
	}
	return metadataSearchResult(result.Messages, result.TotalCount, offset, result.IndexState, search.LiteralORWarnings(queryStr), result.Hints)
}

func metadataSearchResult(messages []query.MessageSummary, total int64, offset int, state string, warnings []string, hints []query.SearchHint) (*toolResult, error) {
	return jsonResult(searchMetadataResponse{paginatedResponse: newPaginatedResponse(messages, total, offset), IndexState: state, Warnings: warnings, Hints: hints})
}

// searchMessageBodies searches message bodies by keyword, vector, or hybrid.
// It returns messages whose body matches the query, plus matches — short
// excerpts centered on each matched term. Requires at least one free-text term
// for keyword mode; use search_metadata for filter-only queries.
func (h *handlers) searchMessageBodies(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	queryStr, _ := args[toolArgQuery].(string)
	if queryStr == "" {
		return toolErrorResult("query parameter is required"), nil
	}

	mode, _ := args[toolArgMode].(string)
	if mode == "" {
		mode = searchModeKeyword
	}

	switch mode {
	case searchModeKeyword:
	case searchModeVector, searchModeHybrid:
		return toolErrorResult(
			fmt.Sprintf("invalid mode %q: search_message_bodies is keyword-only; use semantic_search_messages for vector or hybrid search", mode),
		), nil
	default:
		return toolErrorResult(
			fmt.Sprintf("invalid mode %q: search_message_bodies only supports keyword search; use semantic_search_messages for vector or hybrid search", mode),
		), nil
	}

	q := search.Parse(queryStr)
	if err := q.Err(); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	limit := searchLimitArg(args)
	offset := intArg(args, toolArgOffset, 0)

	selection, err := h.resolveReadSelection(ctx, stringArgument(args, toolArgAccount), args)
	if err != nil {
		return dependencyError("resolve body-search account", err)
	}
	if err := selection.singleSourceCollection(); err != nil {
		return dependencyError("resolve body-search collection", err)
	}
	if err := selection.applyToQuery(q); err != nil {
		return toolErrorResult(err.Error()), nil
	}

	if len(q.TextTerms) == 0 {
		return toolErrorResult(
			"search_message_bodies requires at least one free-text term (bare word or quoted phrase); " +
				"Gmail operators such as from: or subject: are metadata filters and do not count — " +
				"use search_metadata for filter-only queries",
		), nil
	}

	grouped, failure := h.conversationSearcher(args)
	if failure != nil {
		return failure, nil
	}
	var result *query.SearchFastResult
	if grouped != nil {
		result, err = grouped.SearchBodyConversations(ctx, q, limit, offset)
	} else {
		bodySearcher, ok := h.engine.(query.MessageBodySearcher)
		if !ok {
			return toolErrorResult("search_message_bodies is unavailable: the query engine does not support exact body-only search"), nil
		}
		result, err = bodySearcher.SearchMessageBodies(ctx, q, limit+1, offset)
	}
	if err != nil {
		return bodySearchError(err)
	}
	if err := readermarks.Search(ctx, h.marks, result); err != nil {
		return nil, newInternalError("load message marks", err)
	}
	count := len(result.Messages)
	if grouped != nil {
		count = len(result.Conversations)
	}
	data := make([]keywordItem, min(count, limit))
	for i := range data {
		item := &data[i]
		if grouped != nil {
			hit := result.Conversations[i]
			item.MessageSummary = hit.MessageSummary
			// An undated group still has a timestamp, unlike an ungrouped row.
			item.NewestAt = hit.NewestAt.Format(time.RFC3339Nano)
			item.MessageCount, item.Participants = hit.MessageCount, hit.Participants
		} else {
			item.MessageSummary = result.Messages[i]
		}
		r := item.MessageSummary
		switch {
		case len(r.BodyContextSnippets) > 0:
			item.Matches, item.MatchesTruncated = bodyContextSnippetsToMatches(r.BodyContextSnippets, r.BodyContextSnippetsTruncated)
		case r.BodyContextSnippetsTruncated:
			item.Matches = nil
			item.MatchesTruncated = true
		default:
			return toolErrorResult(fmt.Sprintf(
				"body context unavailable for message %d: search backend returned no context", r.ID,
			)), nil
		}
	}

	return jsonResult(bodySearchPage[keywordItem]{
		paginatedResponse: newPaginatedResponseNoTotal(data, offset, result.HasMore || count > limit),
		Mode:              searchModeKeyword,
		Warnings:          search.BodySearchWarnings(queryStr),
		IndexState:        result.IndexState,
	})
}

// semanticSearchMessages runs vector/hybrid body search. Unlike
// searchMessageBodies (keyword), mode defaults to hybrid and keyword is
// rejected. Vector availability, the free-text requirement, and index
// staleness are all enforced by the shared searchMessageBodiesHybrid path,
// which returns vector_not_enabled when vector search is not configured.
func (h *handlers) semanticSearchMessages(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	queryStr, _ := args[toolArgQuery].(string)
	if queryStr == "" {
		return toolErrorResult("query parameter is required"), nil
	}

	mode, _ := args[toolArgMode].(string)
	if mode == "" {
		mode = searchModeHybrid
	}
	switch mode {
	case searchModeVector, searchModeHybrid:
	default:
		return toolErrorResult(
			fmt.Sprintf("invalid mode %q: must be %s or %s (default %s); use search_message_bodies for keyword search",
				mode, searchModeVector, searchModeHybrid, searchModeHybrid),
		), nil
	}
	explain, _ := args["explain"].(bool)

	q := search.Parse(queryStr)
	if err := q.Err(); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	return h.searchMessageBodiesHybrid(ctx, args, queryStr, q, mode, explain)
}

// hybridScoreBreakdown exposes fused-score components for debugging.
// All score fields are pointer-typed so "not present in this signal"
// can be distinguished from a legitimate 0.0 score. RRF is omitted in
// mode=vector (only one signal, nothing to fuse).
type hybridScoreBreakdown struct {
	RRF            *float64 `json:"rrf,omitzero"`
	BM25           *float64 `json:"bm25,omitzero"`
	Vector         *float64 `json:"vector,omitzero"`
	SubjectBoosted bool     `json:"subject_boosted,omitzero"`
}

// HybridGeneration describes the active vector-index generation used to answer
// a hybrid/vector query.
type HybridGeneration struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Dimension   int    `json:"dimension"`
	Fingerprint string `json:"fingerprint"`
	State       string `json:"state"`
}

type hybridGenerationSummary = HybridGeneration

// searchMessageBodiesResponse is the paginated body for search_message_bodies.
// It is returned for all modes (keyword, vector, hybrid); Mode/PoolSaturated/Generation
// are only meaningful for vector/hybrid.
type searchMessageBodiesResponse = bodySearchPage[searchMessageItem]

type bodySearchPage[T any] struct {
	paginatedResponse[T]

	Warnings []string `json:"warnings,omitempty"`

	IndexState    string                  `json:"index_state,omitempty"`
	Mode          string                  `json:"mode"`
	PoolSaturated bool                    `json:"pool_saturated"`
	Accelerator   string                  `json:"accelerator,omitempty"`
	Generation    hybridGenerationSummary `json:"generation"`
	TookMS        int64                   `json:"took_ms"`
	Timings       HybridSearchTimings     `json:"timings"`
}

// searchMessageBodiesHybrid runs vector or hybrid search via the configured
// hybrid engine. Mirrors api/handlers.go handleHybridSearch: returns
// descriptive errors when the engine is not configured or the index is
// stale/building, otherwise returns RRF-ranked hits hydrated via
// GetMessageSummariesByIDs (body omitted — use search_message_bodies or
// search_in_message for body content).
func (h *handlers) searchMessageBodiesHybrid(
	ctx context.Context, args map[string]any,
	queryStr string, parsed *search.Query, mode string, explain bool,
) (*toolResult, error) {
	if parsed.IncludeCold {
		return toolErrorResult("include:cold is available only for lexical search; use search_message_bodies or search_metadata"), nil
	}
	if h.hybridSearcher == nil && h.hybridEngine == nil {
		return toolErrorResult("vector_not_enabled: vector search is not configured on this server"), nil
	}
	freeText := strings.Join(parsed.TextTerms, " ")
	if freeText == "" {
		return toolErrorResult("missing_free_text: mode=" + mode +
			" requires at least one free-text term; use search_metadata for filter-only queries"), nil
	}
	started := time.Now()
	account := stringArgument(args, toolArgAccount)
	limit := searchLimitArg(args)
	offset := intArg(args, toolArgOffset, 0)
	var selection accountSelection
	var err error
	_, hasCollection := args["collection"]
	_, hasSourceID := args[toolArgSourceID]
	if hasCollection || hasSourceID {
		if hasSourceID && h.hybridSearcher != nil {
			selection, err = forwardedSourceSelection(account, args)
		} else {
			selection, err = h.resolveReadSelection(ctx, account, args)
		}
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, true, limit, h.hybridSearcher != nil, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return dependencyError("resolve semantic-search collection", err)
		}
	}
	if selection.sourceIDs != nil && len(selection.sourceIDs) == 0 && h.hybridSearcher == nil {
		parsed.ConversationIDs = []int64{} // An empty scope matches no conversations.
	}
	if h.hybridSearcher != nil {
		return h.searchMessageBodiesHybridViaSearcher(ctx, args, queryStr, mode, explain, selection, started)
	}
	if selection.sourceIDs == nil && selection.sourceID == nil {
		selection, err = h.resolveAccount(ctx, account)
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, account != "", limit, false, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return dependencyError("resolve semantic-search account", err)
		}
	}

	subjectTerms := make([]string, 0, len(parsed.TextTerms))
	for _, t := range parsed.TextTerms {
		subjectTerms = append(subjectTerms, strings.ToLower(t))
	}

	filter, err := h.hybridEngine.BuildFilter(ctx, parsed)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, account != "" || selection.sourceIDs != nil, limit, false, searchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(started).Milliseconds(),
		}); ok {
			return result, nil
		}
		return nil, newInternalError("build semantic-search filter", err)
	}
	if selection.sourceIDs != nil {
		filter.SourceIDs = selection.sourceIDs
	} else if selection.sourceID != nil {
		filter.SourceIDs = []int64{*selection.sourceID}
	}
	filter.AccountScopes = append(filter.AccountScopes, selection.scopes()...)
	scoped := !filter.IsEmpty()

	maxPage := h.vectorCfg.Search.MaxPageSizeHybridClamp()
	requestedEnd := offset + limit
	wantedFetch := requestedEnd + 1 // probe one past the page end for has_more
	fetchLimit := wantedFetch
	hitMaxPageCap := false
	if maxPage > 0 {
		if offset >= maxPage {
			return toolErrorResult(fmt.Sprintf(
				"pagination_limit: offset %d exceeds hybrid ranking window (max %d); "+
					"use search_metadata or search_message_bodies for deeper pagination",
				offset, maxPage,
			)), nil
		}
		if fetchLimit > maxPage {
			fetchLimit = maxPage
			hitMaxPageCap = wantedFetch > maxPage
		}
	}

	req := hybrid.SearchRequest{
		Mode:         hybrid.Mode(mode),
		FreeText:     freeText,
		Filter:       filter,
		Limit:        fetchLimit,
		SubjectTerms: subjectTerms,
		Explain:      explain,
	}

	hits, meta, err := h.hybridEngine.Search(ctx, req)
	if err != nil {
		phase := meta.FailedPhase
		if phase == "" {
			phase = "retrieval"
		}
		if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, scoped, limit, false, searchPhaseDiagnostics{
			Phase:            phase,
			Accelerator:      meta.Accelerator,
			TookMS:           time.Since(started).Milliseconds(),
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("search semantic index", err)
	}
	hydrationStarted := time.Now()

	// Bulk-hydrate hits in one round-trip instead of looping
	// GetMessage per result (which fetches body, From, To, Cc, Bcc,
	// labels, and attachments for each id and was the dominant search
	// latency cost).
	hitIDs := make([]int64, len(hits))
	for i, h := range hits {
		hitIDs[i] = h.MessageID
	}
	summaries, err := h.engine.GetMessageSummariesByIDs(ctx, hitIDs)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, scoped, limit, false, searchPhaseDiagnostics{
			Phase:            "hydration",
			Accelerator:      meta.Accelerator,
			TookMS:           time.Since(started).Milliseconds(),
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      time.Since(hydrationStarted).Milliseconds(),
		}); ok {
			return result, nil
		}
		return nil, newInternalError("hydrate semantic-search results", err)
	}
	byID := make(map[int64]query.MessageSummary, len(summaries))
	for _, s := range summaries {
		byID[s.ID] = s
	}
	items := make([]searchMessageItem, 0, len(hits))
	for _, hit := range hits {
		msg, ok := byID[hit.MessageID]
		if !ok {
			continue
		}
		item := searchMessageItem{MessageSummary: msg}
		if explain {
			sb := &hybridScoreBreakdown{SubjectBoosted: hit.SubjectBoosted}
			if !math.IsNaN(hit.RRFScore) {
				v := hit.RRFScore
				sb.RRF = &v
			}
			if !math.IsNaN(hit.BM25Score) {
				v := hit.BM25Score
				sb.BM25 = &v
			}
			if !math.IsNaN(hit.VectorScore) {
				v := hit.VectorScore
				sb.Vector = &v
			}
			item.Score = sb
		}
		items = append(items, item)
	}

	var page []searchMessageItem
	if offset < len(items) {
		end := min(offset+limit, len(items))
		page = items[offset:end]
	}

	minScore := floatArg(args, toolArgMinScore, 0)
	if err := h.attachVectorChunkMatches(ctx, meta.Generation.ID, meta.QueryVector, page, minScore); err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, scoped, limit, false, searchPhaseDiagnostics{
			Phase:            "hydration",
			Accelerator:      meta.Accelerator,
			TookMS:           time.Since(started).Milliseconds(),
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      time.Since(hydrationStarted).Milliseconds(),
		}); ok {
			return result, nil
		}
		return nil, err
	}
	hydrationDuration := time.Since(hydrationStarted)

	nextPageServable := maxPage == 0 || requestedEnd < maxPage
	hasMore := false
	if nextPageServable {
		if requestedEnd < len(items) {
			hasMore = true
		} else if !hitMaxPageCap && meta.PoolSaturated && len(hits) >= fetchLimit {
			hasMore = true
		}
	}

	return jsonResult(searchMessageBodiesResponse{
		paginatedResponse: newPaginatedResponseNoTotal(page, offset, hasMore),
		Mode:              mode,
		PoolSaturated:     meta.PoolSaturated,
		Accelerator:       meta.Accelerator,
		Generation: hybridGenerationSummary{
			ID:          int64(meta.Generation.ID),
			Model:       meta.Generation.Model,
			Dimension:   meta.Generation.Dimension,
			Fingerprint: meta.Generation.Fingerprint,
			State:       string(meta.Generation.State),
		},
		TookMS: time.Since(started).Milliseconds(),
		Timings: HybridSearchTimings{
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      hydrationDuration.Milliseconds(),
		},
	})
}

func (h *handlers) searchMessageBodiesHybridViaSearcher(
	ctx context.Context, args map[string]any,
	queryStr string, mode string, explain bool, selection accountSelection, started time.Time,
) (*toolResult, error) {
	limit := searchLimitArg(args)
	offset := intArg(args, toolArgOffset, 0)

	var account string
	var accountScopes []search.AccountScope
	var collection string
	if selection.sourceIDs == nil {
		rawAccount := stringArgument(args, toolArgAccount)
		var err error
		account, accountScopes, err = h.resolveForwardedAccount(ctx, rawAccount)
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, rawAccount != "", limit, true, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return dependencyError("resolve semantic-search account", err)
		}
	} else {
		collection = stringArgument(args, "collection")
	}
	scoped := selection.sourceID != nil || account != "" || len(accountScopes) > 0 || collection != ""
	forwardStarted := time.Now()
	result, err := h.hybridSearcher.SearchHybrid(ctx, HybridSearchRequest{
		SourceID:       selection.sourceID,
		Query:          queryStr,
		Mode:           mode,
		Account:        account,
		AccountScopes:  accountScopes,
		Collection:     collection,
		Limit:          limit,
		Offset:         offset,
		IncludeMatches: true,
		MinScore:       floatArg(args, toolArgMinScore, 0),
	})
	forwardDuration := time.Since(forwardStarted)
	if err != nil {
		if toolErr, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, scoped, limit, true, searchPhaseDiagnostics{
			Phase:              "daemon_forwarding",
			TookMS:             time.Since(started).Milliseconds(),
			DaemonForwardingMS: forwardDuration.Milliseconds(),
		}); ok {
			return toolErr, nil
		}
		return dependencyError("search daemon semantic index", err)
	}
	if result == nil {
		result = &HybridSearchResult{}
	}

	hits := result.Hits
	hasMore := result.HasMore
	pageHits := hits

	byID := make(map[int64]query.MessageSummary, len(pageHits))
	var missingIDs []int64
	for _, hit := range pageHits {
		if hit.Summary != nil {
			byID[hit.ID] = *hit.Summary
			continue
		}
		missingIDs = append(missingIDs, hit.ID)
	}
	var extraHydration time.Duration
	if len(missingIDs) > 0 {
		hydrationStarted := time.Now()
		summaries, err := h.engine.GetMessageSummariesByIDs(ctx, missingIDs)
		extraHydration = time.Since(hydrationStarted)
		if err != nil {
			if toolErr, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, scoped, limit, true, searchPhaseDiagnostics{
				Phase:              "hydration",
				Accelerator:        result.Accelerator,
				TookMS:             time.Since(started).Milliseconds(),
				QueryEmbeddingMS:   result.Timings.QueryEmbeddingMS,
				RetrievalMS:        result.Timings.RetrievalMS,
				HydrationMS:        result.Timings.HydrationMS + extraHydration.Milliseconds(),
				DaemonForwardingMS: forwardDuration.Milliseconds(),
			}); ok {
				return toolErr, nil
			}
			return nil, newInternalError("hydrate daemon semantic-search results", err)
		}
		for _, s := range summaries {
			byID[s.ID] = s
		}
	}

	items := make([]searchMessageItem, 0, len(pageHits))
	for _, hit := range pageHits {
		msg, ok := byID[hit.ID]
		if !ok {
			continue
		}
		item := searchMessageItem{MessageSummary: msg}
		if explain {
			item.Score = &hybridScoreBreakdown{
				RRF:            hit.RRFScore,
				BM25:           hit.BM25Score,
				Vector:         hit.VectorScore,
				SubjectBoosted: hit.SubjectBoosted,
			}
		}
		if len(hit.Matches) > 0 {
			item.Matches = make([]messageMatch, len(hit.Matches))
			for i, match := range hit.Matches {
				score := match.Score
				item.Matches[i] = messageMatch{
					CharOffset: match.CharOffset,
					Snippet:    match.Snippet,
					Line:       match.Line,
					Score:      &score,
				}
			}
		}
		item.MatchesTruncated = hit.MatchesTruncated
		items = append(items, item)
	}

	timings := result.Timings
	timings.HydrationMS += extraHydration.Milliseconds()
	timings.DaemonForwardingMS = forwardDuration.Milliseconds()
	tookMS := result.TookMS
	if elapsed := time.Since(started).Milliseconds(); elapsed > tookMS {
		tookMS = elapsed
	}

	return jsonResult(searchMessageBodiesResponse{
		paginatedResponse: newPaginatedResponseNoTotal(items, offset, hasMore),
		Mode:              mode,
		PoolSaturated:     result.PoolSaturated,
		Accelerator:       result.Accelerator,
		Generation:        result.Generation,
		TookMS:            tookMS,
		Timings:           timings,
	})
}

// similarMessagesResponse is the full response body for
// find_similar_messages.
type similarMessagesResponse struct {
	SeedMessageID int64                   `json:"seed_message_id"`
	Returned      int                     `json:"returned"`
	Accelerator   string                  `json:"accelerator,omitempty"`
	Generation    hybridGenerationSummary `json:"generation"`
	TookMS        int64                   `json:"took_ms"`
	Timings       SimilarSearchTimings    `json:"timings"`
	Messages      []query.MessageSummary  `json:"messages"`
}

// findSimilarMessages returns nearest-neighbour messages to a seed
// message using the active vector index. The seed is excluded from
// results. Structured filters (account, after, before, has_attachment)
// are applied at the backend level.
func (h *handlers) findSimilarMessages(ctx context.Context, req toolRequest) (*toolResult, error) {
	if h.similarSearcher != nil {
		return h.findSimilarMessagesViaSearcher(ctx, req)
	}
	if h.backend == nil {
		return toolErrorResult(
			"vector_not_enabled: vector search is not configured on this server",
		), nil
	}
	started := time.Now()
	args := req.GetArguments()

	seedID, err := getIDArg(args, toolArgMessageID)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	limit := similarLimitArg(args)
	if maxPage := h.vectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 && limit > maxPage {
		limit = maxPage
	}

	filter, err := h.filterFromFindSimilarArgs(ctx, args)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", stringArgument(args, toolArgAccount) != "", limit, false, searchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(started).Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("build similar-message filter", err)
	}
	scoped := !filter.IsEmpty()

	seedLookupStarted := time.Now()
	active, err := vector.ResolveActiveForFingerprint(ctx, h.backend, h.vectorCfg.GenerationFingerprint())
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: time.Since(seedLookupStarted).Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("resolve active vector generation", err)
	}
	if err := hybrid.ValidateBuildScope(h.vectorCfg.Embed.Scope.BuildScope(), filter); err != nil {
		return dependencyError("validate vector index scope", err)
	}

	seed, err := h.backend.LoadVector(ctx, seedID)
	seedLookupDuration := time.Since(seedLookupStarted)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("load seed vector", err)
	}

	// +1 so we can drop the seed itself from results without coming up short.
	retrievalStarted := time.Now()
	var hits []vector.Hit
	var searchMeta vector.SearchMetadata
	if metaBackend, ok := h.backend.(vector.MetadataSearchingBackend); ok {
		hits, searchMeta, err = metaBackend.SearchWithMetadata(ctx, active.ID, seed, limit+1, filter)
	} else {
		hits, err = h.backend.Search(ctx, active.ID, seed, limit+1, filter)
	}
	retrievalDuration := time.Since(retrievalStarted)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "retrieval",
			Accelerator:  searchMeta.Accelerator,
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("search similar-message vectors", err)
	}

	hydrationStarted := time.Now()
	// Bulk-hydrate keeping rank order. Drop the seed first so the +1
	// over-fetch is paid for in the size budget rather than the
	// hydration round-trip.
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
	summaries, err := h.engine.GetMessageSummariesByIDs(ctx, wantIDs)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "hydration",
			Accelerator:  searchMeta.Accelerator,
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
			HydrationMS:  time.Since(hydrationStarted).Milliseconds(),
		}); ok {
			return result, nil
		}
		return nil, newInternalError("hydrate similar-message results", err)
	}
	byID := make(map[int64]query.MessageSummary, len(summaries))
	for _, s := range summaries {
		byID[s.ID] = s
	}
	messages := make([]query.MessageSummary, 0, len(wantIDs))
	for _, id := range wantIDs {
		if msg, ok := byID[id]; ok {
			messages = append(messages, msg)
		}
	}
	hydrationDuration := time.Since(hydrationStarted)

	return jsonResult(similarMessagesResponse{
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
		TookMS: time.Since(started).Milliseconds(),
		Timings: SimilarSearchTimings{
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
			HydrationMS:  hydrationDuration.Milliseconds(),
		},
		Messages: messages,
	})
}

func (h *handlers) findSimilarMessagesViaSearcher(ctx context.Context, req toolRequest) (*toolResult, error) {
	started := time.Now()
	args := req.GetArguments()

	seedID, err := getIDArg(args, toolArgMessageID)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	limit := similarLimitArg(args)
	if maxPage := h.vectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 && limit > maxPage {
		limit = maxPage
	}
	rawAccount := stringArgument(args, toolArgAccount)
	var selection accountSelection
	var account string
	var accountScopes []search.AccountScope
	if _, ok := args[toolArgSourceID]; ok {
		selection, err = forwardedSourceSelection(rawAccount, args)
	} else {
		account, accountScopes, err = h.resolveForwardedAccount(ctx, rawAccount)
	}
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", rawAccount != "", limit, true, searchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(started).Milliseconds(),
		}); ok {
			return result, nil
		}
		return dependencyError("resolve similar-search account", err)
	}
	messageType, _ := args["message_type"].(string)
	after, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	before, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	var hasAttachment *bool
	if v, ok := args["has_attachment"].(bool); ok {
		hasAttachment = &v
	}
	scoped := selection.sourceID != nil || account != "" || len(accountScopes) > 0 || messageType != "" || after != nil || before != nil || hasAttachment != nil

	forwardStarted := time.Now()
	result, err := h.similarSearcher.FindSimilar(ctx, SimilarSearchRequest{
		SourceID:      selection.sourceID,
		AccountScopes: accountScopes,
		MessageID:     seedID,
		Limit:         limit,
		Account:       account,
		MessageType:   messageType,
		After:         after,
		Before:        before,
		HasAttachment: hasAttachment,
	})
	forwardDuration := time.Since(forwardStarted)
	if err != nil {
		if toolErr, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, true, searchPhaseDiagnostics{
			Phase:              "daemon_forwarding",
			TookMS:             time.Since(started).Milliseconds(),
			DaemonForwardingMS: forwardDuration.Milliseconds(),
		}); ok {
			return toolErr, nil
		}
		return dependencyError("search daemon similar messages", err)
	}
	if result == nil {
		result = &SimilarSearchResult{SeedMessageID: seedID}
	}
	if result.SeedMessageID == 0 {
		result.SeedMessageID = seedID
	}
	timings := result.Timings
	timings.DaemonForwardingMS = forwardDuration.Milliseconds()
	tookMS := result.TookMS
	if elapsed := time.Since(started).Milliseconds(); elapsed > tookMS {
		tookMS = elapsed
	}

	return jsonResult(similarMessagesResponse{
		SeedMessageID: result.SeedMessageID,
		Returned:      len(result.Messages),
		Accelerator:   result.Accelerator,
		Generation:    result.Generation,
		TookMS:        tookMS,
		Timings:       timings,
		Messages:      result.Messages,
	})
}

// filterFromFindSimilarArgs builds a vector.Filter from the
// find_similar_messages args. Returns an error if account lookup fails.
// Sender/label filters are intentionally not exposed — resolving
// participant/label names to IDs requires a main-DB handle that the
// MCP handlers struct does not currently hold. A future task that
// wires the DB through can extend both the schema and this helper.
func (h *handlers) filterFromFindSimilarArgs(ctx context.Context, args map[string]any) (vector.Filter, error) {
	var f vector.Filter

	account, _ := args[toolArgAccount].(string)
	selection, err := h.resolveReadSelection(ctx, account, args)
	if err != nil {
		return f, err
	}
	if selection.sourceID != nil {
		f.SourceIDs = []int64{*selection.sourceID}
	}
	f.AccountScopes = selection.scopes()
	if messageType, _ := args["message_type"].(string); messageType != "" {
		f.MessageTypes = vector.NewBuildScope([]string{messageType}, nil).MessageTypes
	}

	if v, ok := args["has_attachment"].(bool); ok && v {
		tr := true
		f.HasAttachment = &tr
	}
	after, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return f, &expectedHandlerError{message: err.Error()}
	}
	if after != nil {
		f.After = after
	}
	before, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return f, &expectedHandlerError{message: err.Error()}
	}
	if before != nil {
		f.Before = before
	}
	return f, nil
}

// bodyByteSliceRange returns a UTF-8-safe subslice of body[start:end] and the
// adjusted byte offsets actually used. adjEnd is exclusive; callers use it for
// has_more and sequential paging via offset += body_returned.
func bodyByteSliceRange(body string, start, end int) (text string, adjStart, adjEnd int) {
	if start < 0 {
		start = 0
	}
	if end > len(body) {
		end = len(body)
	}
	if start >= len(body) {
		return "", len(body), len(body)
	}
	if start >= end {
		return oneRuneSlice(body, start)
	}

	adjStart, adjEnd = start, end
	for adjStart < adjEnd && !utf8.RuneStart(body[adjStart]) {
		adjStart++
	}
	for adjEnd > adjStart && adjEnd < len(body) && !utf8.RuneStart(body[adjEnd]) {
		adjEnd--
	}
	for adjEnd > adjStart {
		s := body[adjStart:adjEnd]
		if utf8.ValidString(s) {
			return s, adjStart, adjEnd
		}
		adjEnd--
	}
	return oneRuneSlice(body, adjStart)
}

// oneRuneSlice returns a single rune starting at or after start so tiny windows
// and mid-rune offsets still advance sequential paging.
func oneRuneSlice(body string, start int) (text string, adjStart, adjEnd int) {
	adjStart = start
	for adjStart < len(body) && !utf8.RuneStart(body[adjStart]) {
		adjStart++
	}
	if adjStart >= len(body) {
		return "", len(body), len(body)
	}
	_, size := utf8.DecodeRuneInString(body[adjStart:])
	if size <= 0 {
		return "", adjStart, adjStart
	}
	adjEnd = min(len(body), adjStart+size)
	return body[adjStart:adjEnd], adjStart, adjEnd
}

// bodyByteSlice returns body[start:end], nudging boundaries inward so the
// result is always valid UTF-8. MCP body APIs use byte offsets; without
// this, a window can split a multibyte rune (emoji, CJK, accented letters).
func bodyByteSlice(body string, start, end int) string {
	text, _, _ := bodyByteSliceRange(body, start, end)
	return text
}

// contextWindow returns byte offsets [start, end) for a window of up to
// contextChars bytes centered on a match at pos with byte length termLen.
func contextWindow(bodyLen, pos, termLen, contextChars int) (start, end int) {
	start = pos - (contextChars-termLen)/2
	end = start + contextChars
	if start < 0 {
		start = 0
		end = min(bodyLen, contextChars)
	} else if end > bodyLen {
		end = bodyLen
		start = max(0, end-contextChars)
	}
	return start, end
}

type getMessageResponse struct {
	senderclass.Readout

	IsDraft   bool                    `json:"is_draft,omitzero"`
	IsEdited  bool                    `json:"is_edited,omitzero"`
	Reactions []store.MessageReaction `json:"reactions,omitempty"`

	SenderAuth           *senderauth.Verdict       `json:"sender_auth,omitempty"`
	SegmentsVersion      string                    `json:"segments_version,omitempty" jsonschema:"Segment classification version, present when plain-text ranges were requested."`
	Segments             []msgsegment.Segment      `json:"segments,omitempty" jsonschema:"Ranges overlapping this body window, with absolute, unclipped byte offsets."`
	SegmentsTruncated    bool                      `json:"segments_truncated,omitzero" jsonschema:"The 1 MiB scan limit was reached; unexamined bytes keep the last label."`
	SegmentsUnavailable  string                    `json:"segments_unavailable,omitempty" jsonschema:"unsupported_format when ranges were requested for HTML."`
	WebURL               string                    `json:"web_url,omitempty"`
	ID                   int64                     `json:"id"`
	SourceMessageID      string                    `json:"source_message_id"`
	ConversationID       int64                     `json:"conversation_id"`
	SourceConversationID string                    `json:"source_conversation_id"`
	Subject              string                    `json:"subject"`
	MessageType          string                    `json:"message_type,omitempty"`
	ReplyToMessageID     *int64                    `json:"reply_to_message_id,omitempty"`
	RelatedMessageID     *int64                    `json:"related_message_id,omitempty"`
	LinkedMessageIDs     []int64                   `json:"linked_message_ids,omitempty"`
	Calendar             *store.CalendarProjection `json:"calendar,omitempty"`
	Snippet              string                    `json:"snippet"`
	SentAt               time.Time                 `json:"sent_at"`
	ReceivedAt           *time.Time                `json:"received_at,omitempty"`
	DeletedAt            *time.Time                `json:"deleted_at,omitempty"`
	SizeEstimate         int64                     `json:"size_estimate"`
	HasAttachments       bool                      `json:"has_attachments"`
	IsFromMe             bool                      `json:"is_from_me" jsonschema:"True when From is the account owner or a confirmed alias, unproven."`
	From                 []query.Address           `json:"from"`
	To                   []query.Address           `json:"to"`
	Cc                   []query.Address           `json:"cc"`
	Bcc                  []query.Address           `json:"bcc"`
	BodyText             string                    `json:"body_text"`
	BodyHTML             string                    `json:"body_html"`
	HiddenTextPresent    bool                      `json:"hidden_text_present"`
	BodyFormat           string                    `json:"body_format,omitempty"`
	BodyLength           int                       `json:"body_length"`
	BodyReturned         int                       `json:"body_returned"`
	Offset               int                       `json:"offset"`
	HasMore              bool                      `json:"has_more"`
	Labels               []string                  `json:"labels"`
	Attachments          []query.AttachmentInfo    `json:"attachments"`
}

func (h *handlers) getMessage(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	id, err := getIDArg(args, "id")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	selection, err := h.resolveReadSelection(ctx, "", args)
	if err != nil {
		return dependencyError("resolve message collection", err)
	}
	msg, err := h.engine.GetMessage(ctx, id)
	if err != nil {
		return messageLookupError("load message", err)
	}
	if msg == nil || (selection.sourceIDs != nil && !slices.Contains(selection.sourceIDs, msg.SourceID)) {
		return toolErrorResult("message not found"), nil
	}

	if err := readermarks.Message(ctx, h.marks, msg); err != nil {
		return nil, newInternalError("load message marks", err)
	}
	maxChars := intArg(args, toolArgMaxChars, defaultBodyChars)
	if maxChars <= 0 {
		maxChars = defaultBodyChars
	} else if maxChars > maxBodyChars {
		maxChars = maxBodyChars
	}

	requestedBodyFormat, _ := args["body_format"].(string)
	if requestedBodyFormat == "" {
		requestedBodyFormat = bodyFormatAuto
	}

	includeSegments, _ := args["include_segments"].(bool)
	fullBody := msg.BodyText
	bodyFormat := bodyFormatText
	switch requestedBodyFormat {
	case bodyFormatAuto:
		fullBody, bodyFormat = automaticMessageBody(msg)
		if includeSegments && bodyFormat == bodyFormatHTML {
			// Ranges index text, so page the text ingest stores for HTML-only mail.
			fullBody, bodyFormat = mime.HTMLBodyText(fullBody), bodyFormatHTMLText
		}
	case bodyFormatText:
	case bodyFormatHTML:
		fullBody = msg.BodyHTML
		bodyFormat = bodyFormatHTML
	default:
		return toolErrorResult("body_format must be one of auto, text, html"), nil
	}
	bodyLen := len(fullBody)

	var start, end int
	fullBodyRequested, _ := args["full_body"].(bool)
	if fullBodyRequested {
		start, end = 0, bodyLen
	} else if centerAt := intArg(args, "center_at", -1); centerAt >= 0 {
		// Center the window on the given byte offset. contextWindow handles
		// clamping to body boundaries.
		start, end = contextWindow(bodyLen, centerAt, 0, maxChars)
	} else {
		start = min(intArg(args, toolArgOffset, 0), bodyLen)
		end = min(start+maxChars, bodyLen)
	}

	bodySlice, sliceStart, sliceEnd := bodyByteSliceRange(fullBody, start, end)
	bodyText := bodySlice
	bodyHTML := ""
	if bodyFormat == bodyFormatHTML {
		bodyText = ""
		bodyHTML = bodySlice
	}

	response := getMessageResponse{
		Readout:              msg.Readout,
		SenderAuth:           msg.SenderAuth,
		Calendar:             msg.Calendar,
		WebURL:               msg.WebURL,
		ID:                   msg.ID,
		SourceMessageID:      msg.SourceMessageID,
		ConversationID:       msg.ConversationID,
		SourceConversationID: msg.SourceConversationID,
		Subject:              msg.Subject,
		MessageType:          msg.MessageType,
		IsDraft:              msg.IsDraft,
		IsEdited:             msg.IsEdited,
		Reactions:            msg.Reactions,
		ReplyToMessageID:     msg.ReplyToMessageID,
		RelatedMessageID:     msg.RelatedMessageID,
		LinkedMessageIDs:     msg.LinkedMessageIDs,
		Snippet:              msg.Snippet,
		SentAt:               msg.SentAt,
		ReceivedAt:           msg.ReceivedAt,
		DeletedAt:            msg.DeletedAt,
		SizeEstimate:         msg.SizeEstimate,
		HasAttachments:       msg.HasAttachments,
		IsFromMe:             msg.IsFromMe,
		From:                 msg.From,
		To:                   msg.To,
		Cc:                   msg.Cc,
		Bcc:                  msg.Bcc,
		BodyText:             bodyText,
		BodyHTML:             bodyHTML,
		HiddenTextPresent:    msg.HiddenTextPresent,
		BodyFormat:           bodyFormat,
		BodyLength:           bodyLen,
		BodyReturned:         len(bodySlice),
		Offset:               sliceStart,
		HasMore:              sliceEnd < bodyLen,
		Labels:               msg.Labels,
		Attachments:          msg.Attachments,
	}
	if includeSegments {
		if bodyFormat == bodyFormatHTML {
			response.SegmentsUnavailable = "unsupported_format"
		} else {
			response.SegmentsVersion = msgsegment.Version
			var split msgsegment.Result
			if store.IsEmailMessageType(msg.MessageType) {
				split = msgsegment.Split(fullBody)
			} else if bodyLen > 0 {
				split.Segments = []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: bodyLen}}
			}
			response.SegmentsTruncated = split.Truncated
			for _, segment := range split.Segments {
				if segment.Start >= sliceEnd {
					break
				}
				if segment.End <= sliceStart {
					continue
				}
				response.Segments = append(response.Segments, segment)
			}
		}
	}
	return jsonResult(response)
}

func (h *handlers) attachVectorChunkMatches(
	ctx context.Context,
	genID vector.GenerationID,
	queryVec []float32,
	items []searchMessageItem,
	minScore float64,
) error {
	scorer, ok := h.backend.(vector.ChunkScoringBackend)
	if !ok || len(queryVec) == 0 || len(items) == 0 {
		return nil
	}
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := h.engine.GetMessage(ctx, items[i].ID)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			return newInternalError("load message for semantic match context", err)
		}
		if msg == nil {
			continue
		}
		chunkHits, err := scorer.ScoreMessageChunks(ctx, genID, msg.ID, queryVec)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			return newInternalError("score semantic match chunks", err)
		}
		matches, truncated := chunkmatch.Build(
			msg.Subject, embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML), h.vectorCfg, chunkHits,
			minScore, maxContextSnippets, searchContextChars,
		)
		items[i].Matches = messageMatchesFromChunks(matches)
		items[i].MatchesTruncated = truncated
	}
	return nil
}

func (h *handlers) vectorMatchesInMessage(
	ctx context.Context,
	messageID int64,
	queryStr string,
	minScore float64,
	limit, offset int,
) (*toolResult, error) {
	if h.hybridEngine == nil || h.backend == nil {
		return toolErrorResult(
			"vector_not_enabled: vector search is not configured on this server",
		), nil
	}
	scorer, ok := h.backend.(vector.ChunkScoringBackend)
	if !ok {
		return toolErrorResult(
			"vector_not_enabled: chunk scoring is not available on this backend",
		), nil
	}

	active, err := vector.ResolveActiveForFingerprint(ctx, h.backend, h.vectorCfg.GenerationFingerprint())
	if err != nil {
		return dependencyError("resolve vector index for message search", err)
	}

	queryVec, err := h.hybridEngine.EmbedQuery(ctx, queryStr)
	if err != nil {
		return dependencyError("embed message-search query", err)
	}

	msg, err := h.engine.GetMessage(ctx, messageID)
	if err != nil {
		return messageLookupError("load message for vector search", err)
	}
	if msg == nil {
		return toolErrorResult("message not found"), nil
	}

	chunkHits, err := scorer.ScoreMessageChunks(ctx, active.ID, messageID, queryVec)
	if err != nil {
		return dependencyError("score message chunks", err)
	}

	chunkMatches, _ := chunkmatch.Build(
		msg.Subject, embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML), h.vectorCfg, chunkHits,
		minScore, len(chunkHits), searchContextChars,
	)
	allMatches := messageMatchesFromChunks(chunkMatches)

	total := int64(len(allMatches))
	if offset >= len(allMatches) {
		return jsonResult(searchInMessageResponse{
			paginatedResponse: newPaginatedResponse([]messageMatch{}, total, offset),
			HiddenTextPresent: msg.HiddenTextPresent,
		})
	}
	end := min(offset+limit, len(allMatches))
	page := allMatches[offset:end]
	// Re-cap page length after pagination.
	if len(page) > limit {
		page = page[:limit]
	}
	return jsonResult(searchInMessageResponse{
		paginatedResponse: newPaginatedResponse(page, total, offset),
		HiddenTextPresent: msg.HiddenTextPresent,
	})
}

func (h *handlers) searchInMessage(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	id, err := getIDArg(args, "id")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	queryStr, _ := args[toolArgQuery].(string)
	queryStr = strings.TrimSpace(queryStr)
	if queryStr == "" {
		return toolErrorResult("query parameter is required"), nil
	}

	mode, _ := args[toolArgMode].(string)
	limit := limitArg(args, toolArgLimit, 10)
	offset := intArg(args, toolArgOffset, 0)

	switch mode {
	case "", "keyword":
		// default: literal term search
	case searchModeVector:
		return h.vectorMatchesInMessage(ctx, id, queryStr, floatArg(args, toolArgMinScore, 0), limit, offset)
	default:
		return toolErrorResult(
			fmt.Sprintf("invalid mode %q: must be keyword (default) or %s", mode, searchModeVector),
		), nil
	}

	msg, err := h.engine.GetMessage(ctx, id)
	if err != nil {
		return messageLookupError("load message for keyword search", err)
	}
	if msg == nil {
		return toolErrorResult("message not found"), nil
	}

	body, _ := automaticMessageBody(msg)
	page, total, err := findTermMatches(ctx, body, queryStr, offset, limit)
	if err != nil {
		return messageLookupError("search message body", err)
	}
	return jsonResult(searchInMessageResponse{
		paginatedResponse: newPaginatedResponse(page, total, offset),
		HiddenTextPresent: msg.HiddenTextPresent,
	})
}

// automaticMessageBody keeps HTML raw so search offsets match get_message windows.
func automaticMessageBody(msg *query.MessageDetail) (string, string) {
	if msg.BodyText == "" && msg.BodyHTML != "" {
		return msg.BodyHTML, bodyFormatHTML
	}
	return msg.BodyText, bodyFormatText
}

// findTermMatches compares runes in the original body under Unicode simple
// case folding, so offsets, lines, and snippets point at the original bytes
// and every sigma form (Σ, σ, ς) matches the others. It returns up to limit
// matches starting at offset, and counts all of them.
func findTermMatches(ctx context.Context, body, term string, offset, limit int) ([]messageMatch, int64, error) {
	page := []messageMatch{}
	total, line := 0, 1
	for pos, nextCheck := 0, 0; pos < len(body); {
		if pos >= nextCheck {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			nextCheck = pos + 1<<20
		}
		if n := foldPrefixLen(body[pos:], term); n > 0 {
			if total >= offset && len(page) < limit {
				start, end := contextWindow(len(body), pos, n, searchContextChars)
				charOffset, matchLine := pos, line
				page = append(page, messageMatch{
					CharOffset: &charOffset,
					Snippet:    bodyByteSlice(body, start, end),
					Line:       &matchLine,
				})
			}
			total++
		}
		if body[pos] == '\n' {
			line++
		}
		_, size := utf8.DecodeRuneInString(body[pos:])
		pos += size
	}
	return page, int64(total), nil
}

// foldPrefixLen returns the byte length of the prefix of s that equals term
// under Unicode simple case folding, or 0 when s does not start with term.
func foldPrefixLen(s, term string) int {
	n := 0
	for _, want := range term {
		if n >= len(s) {
			return 0
		}
		got, size := utf8.DecodeRuneInString(s[n:])
		if !runesEqualFold(got, want) {
			return 0
		}
		n += size
	}
	return n
}

func runesEqualFold(a, b rune) bool {
	if a == b {
		return true
	}
	for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
		if r == b {
			return true
		}
	}
	return false
}

const maxAttachmentSize = 50 * 1024 * 1024 // 50MB

type attachmentExportFile interface {
	Write(data []byte) (int, error)
	Close() error
}

var markUntrusted = export.MarkUntrusted

var createAttachmentExportFile = func(path string, mode os.FileMode) (attachmentExportFile, string, error) {
	return export.CreateExclusiveFile(path, mode)
}

func (h *handlers) getAttachment(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	id, err := getIDArg(args, toolArgAttachmentID)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	chunkReq, chunked, err := chunkArgs(args)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	var payload *attachmentPayload
	var snapshot *downloadSnapshot
	if chunked {
		snapshot, err = h.downloads.get(ctx, downloadKey{attachment: id}, chunkReq, func() (*downloadSnapshot, error) {
			payload, err := h.attachmentService().loadBounded(ctx, id, MaxDownloadBytes)
			if err != nil {
				return nil, err
			}
			snapshot := &downloadSnapshot{data: payload.data, attachment: payload}
			if h.delegatedOnly {
				snapshot.validate = func(ctx context.Context) error {
					current, err := h.engine.GetAttachment(ctx, id)
					if err != nil {
						return newInternalError("authorize attachment chunk", err)
					}
					if current == nil || current.ContentHash != payload.metadata.ContentHash {
						return errDownloadExpired
					}
					return nil
				}
			}
			return snapshot, nil
		})
		if err == nil {
			payload = snapshot.attachment
		}
	} else {
		payload, err = h.attachmentService().load(ctx, id)
	}
	if err != nil {
		if unavailable, ok := errors.AsType[*attachmentUnavailableError](err); ok {
			return toolErrorResult(unavailable.message), nil
		}
		if errors.Is(err, errDownloadExpired) || errors.Is(err, errDownloadTooLarge) {
			return toolErrorResult(err.Error()), nil
		}
		return nil, err
	}
	att := payload.metadata
	metaObj := getAttachmentResponse{
		Docbank:  att.Docbank,
		Filename: att.Filename,
		MIMEType: payload.mimeType,
		Size:     att.Size,
	}
	if chunked {
		chunk, err := sliceChunk(snapshot.data, snapshot.digest, chunkReq)
		if err != nil {
			return toolErrorResult(err.Error()), nil
		}
		metaObj.Size = chunk.Size
		metaObj.Offset, metaObj.Length = &chunk.Offset, &chunk.Length
		metaObj.SHA256, metaObj.Complete, metaObj.DataBase64 = &chunk.SHA256, &chunk.Complete, &chunk.DataBase64
		return jsonResult(metaObj)
	}
	result, err := jsonResult(metaObj)
	if err != nil {
		return nil, err
	}
	result.embeddedResource = &embeddedResource{
		uri:      attachmentResourceURI(att.ID),
		mimeType: payload.mimeType,
		blob:     base64.StdEncoding.EncodeToString(payload.data),
	}
	return result, nil
}

func (h *handlers) exportAttachment(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	id, err := getIDArg(args, toolArgAttachmentID)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	payload, err := h.attachmentService().load(ctx, id)
	if err != nil {
		if unavailable, ok := errors.AsType[*attachmentUnavailableError](err); ok {
			return toolErrorResult(unavailable.message), nil
		}
		return nil, err
	}
	att := payload.metadata
	data := payload.data

	// Determine destination directory.
	destDir, _ := args[toolArgDestination].(string)
	if destDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, newInternalError("resolve export home directory", err)
		}
		destDir = filepath.Join(home, "Downloads")
	}

	info, err := os.Stat(destDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return toolErrorResult("destination directory does not exist: " + destDir), nil
		}
		return nil, newInternalError("inspect attachment export destination", err)
	}
	if !info.IsDir() {
		return toolErrorResult("destination directory does not exist: " + destDir), nil
	}

	// Sanitize and deduplicate filename.
	filename := export.AttachmentFilename(att.Filename, att.ContentHash)
	f, outPath, err := createAttachmentExportFile(filepath.Join(destDir, filename), 0600)
	if err != nil {
		return nil, newInternalError("create attachment export", err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(outPath)
		return nil, newInternalError("write attachment export", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(outPath)
		return nil, newInternalError("close attachment export", closeErr)
	}
	resp := exportAttachmentResponse{
		Path:     outPath,
		Filename: filepath.Base(outPath),
		Size:     int64(len(data)),
	}
	if err := markUntrusted(outPath); err != nil {
		resp.Warning = export.UnmarkedWarning(resp.Filename, err)
	}
	return jsonResult(resp)
}

func (h *handlers) listMessages(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	// Look up account filter
	selection, err := h.resolveReadSelection(ctx, stringArgument(args, toolArgAccount), args)
	if err != nil {
		return dependencyError("resolve message-list account", err)
	}

	filter := query.MessageFilter{
		Pagination: query.Pagination{
			Limit:  listLimitArg(args) + 1,
			Offset: intArg(args, toolArgOffset, 0),
		},
	}
	selection.applyToFilter(&filter)

	if v, ok := args[toolArgFrom].(string); ok && v != "" {
		// If it looks like an email address, filter by email; otherwise by display name.
		if strings.Contains(v, "@") || strings.HasPrefix(v, "+") {
			filter.Sender = v
		} else {
			filter.SenderName = v
		}
	}
	if v, ok := args["to"].(string); ok && v != "" {
		filter.Recipient = v
	}
	if v, ok := args["label"].(string); ok && v != "" {
		filter.Label = v
	}
	if v, ok := args["has_attachment"].(bool); ok && v {
		filter.WithAttachmentsOnly = true
	}
	if filter.After, err = getDateArg(args, toolArgAfter); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if filter.Before, err = getDateArg(args, toolArgBefore); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if v, ok := args["conversation_id"].(float64); ok && v != 0 {
		v2 := int64(v)
		filter.ConversationID = &v2
	}

	results, err := h.engine.ListMessages(ctx, filter)
	if err != nil {
		return nil, newInternalError("list messages", err)
	}

	pageLimit := listLimitArg(args)
	offset := filter.Pagination.Offset
	hasMore := len(results) > pageLimit
	if hasMore {
		results = results[:pageLimit]
	}

	if err := readermarks.Summaries(ctx, h.marks, results); err != nil {
		return nil, newInternalError("load message marks", err)
	}
	return jsonResult(listMessagesResponse(newPaginatedResponseNoTotal(results, offset, hasMore)))
}

// getStatsResponse is the JSON body returned by the get_stats MCP tool.
// VectorSearch is omitempty so archives without vector search do not
// surface an empty sub-object to callers.
type getStatsResponse struct {
	Stats        *query.TotalStats   `json:"stats"`
	Accounts     []query.AccountInfo `json:"accounts"`
	VectorSearch *vector.StatsView   `json:"vector_search,omitzero"`
}

func (h *handlers) getStats(ctx context.Context, _ toolRequest) (*toolResult, error) {
	stats, err := h.engine.GetTotalStats(ctx, query.StatsOptions{})
	if err != nil {
		return nil, newInternalError("load archive statistics", err)
	}

	accounts, err := h.engine.ListAccounts(ctx)
	if err != nil {
		return nil, newInternalError("list archive accounts", err)
	}
	if lister, ok := h.engine.(query.VirtualAccountLister); ok {
		// The catalog is extra detail; get_stats answers without it, keeping
		// the last known children the account list already carries.
		virtual, err := lister.ListVirtualAccounts(ctx)
		if err != nil {
			slog.Warn("MCP statistics use the last known virtual accounts", "error", err)
		} else {
			for i := range accounts {
				accounts[i].VirtualAccounts = virtual[accounts[i].ID]
			}
		}
	}

	vs, vsErr := vector.CollectStats(ctx, h.backend)
	if vsErr != nil {
		slog.Warn("MCP vector statistics are incomplete", "error", vsErr)
	}

	return jsonResult(getStatsResponse{
		Stats:        stats,
		Accounts:     accounts,
		VectorSearch: vs,
	})
}

func (h *handlers) aggregate(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	groupBy, _ := args[toolArgGroupBy].(string)
	if groupBy == "" {
		return toolErrorResult("group_by parameter is required"), nil
	}

	// Look up account filter
	selection, err := h.resolveReadSelection(ctx, stringArgument(args, toolArgAccount), args)
	if err != nil {
		return dependencyError("resolve aggregate account", err)
	}

	opts := query.AggregateOptions{
		SourceID:      selection.sourceID,
		SourceIDs:     selection.sourceIDs,
		AccountScopes: selection.scopes(),
		Limit:         limitArg(args, toolArgLimit, 50),
	}

	if opts.After, err = getDateArg(args, toolArgAfter); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if opts.Before, err = getDateArg(args, toolArgBefore); err != nil {
		return toolErrorResult(err.Error()), nil
	}

	viewTypeMap := map[string]query.ViewType{
		toolArgSender: query.ViewSenders,
		"recipient":   query.ViewRecipients,
		"domain":      query.ViewDomains,
		"label":       query.ViewLabels,
		toolArgList:   query.ViewLists,
		"time":        query.ViewTime,
	}

	viewType, ok := viewTypeMap[groupBy]
	if !ok {
		return toolErrorResult("invalid group_by: " + groupBy), nil
	}

	rows, err := h.engine.Aggregate(ctx, viewType, opts)
	if err != nil {
		return nil, newInternalError("aggregate messages", err)
	}

	return jsonResult(aggregateResponse{Data: nonNilSlice(rows)})
}

// intArg extracts a non-negative integer from args without the maxLimit clamp
// used by limitArg. It reads unbounded non-negative integers such as
// pagination and body offsets.
func intArg(args map[string]any, key string, def int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	if math.IsNaN(v) || v < 0 || math.IsInf(v, 1) || v > float64(math.MaxInt) {
		return def
	}
	return int(v)
}

// limitArg extracts a non-negative integer limit from a map, with a default.
// JSON numbers arrive as float64. Clamps to maxLimit to prevent excessive
// result sets.
func limitArg(args map[string]any, key string, def int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if math.IsInf(v, 1) || v > float64(maxLimit) {
		return maxLimit
	}
	return int(v)
}

func similarLimitArg(args map[string]any) int {
	limit := limitArg(args, toolArgLimit, defaultSearchLimit)
	if limit <= 0 {
		return defaultSearchLimit
	}
	return limit
}

func positiveInt64Arg(args map[string]any, key string) (int64, error) {
	raw, found := args[key]
	if !found {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 ||
		value >= float64(math.MaxInt64) || math.Trunc(value) != value {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return int64(value), nil
}

func nonnegativeInt64Arg(args map[string]any, key string) (int64, error) {
	raw, found := args[key]
	if !found {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 ||
		value >= float64(math.MaxInt64) || value > maxJSONSafeInteger || math.Trunc(value) != value {
		return 0, fmt.Errorf("%s must be a nonnegative safe integer", key)
	}
	return int64(value), nil
}

func positiveInt64ArrayArg(args map[string]any, key string) ([]int64, error) {
	raw, found := args[key]
	if !found {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of positive integers", key)
	}
	result := make([]int64, 0, len(values))
	for _, value := range values {
		parsed, err := positiveInt64Arg(map[string]any{key: value}, key)
		if err != nil {
			return nil, err
		}
		result = append(result, parsed)
	}
	return result, nil
}

func stringArrayArg(args map[string]any, key string) ([]string, error) {
	raw, found := args[key]
	if !found {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of nonempty strings", key)
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s must be an array of nonempty strings", key)
		}
		result = append(result, text)
	}
	return result, nil
}

// maxStageDeletionResults limits how many messages can be staged in one call.
const maxStageDeletionResults = query.MaxDeletionTargetSearchResults - 1

func (h *handlers) stageDeletion(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	if _, ok := args["selection"]; ok {
		return h.stageDeletionSelection(ctx, req)
	}

	// Look up account filter
	account, _ := args[toolArgAccount].(string)
	selection, err := h.resolveReadSelection(ctx, account, args)
	if err != nil {
		return dependencyError("resolve deletion account", err)
	}
	sourceID := selection.sourceID

	// Check for query vs structured filters
	queryStr, _ := args[toolArgQuery].(string)
	queryStr = strings.TrimSpace(queryStr)
	hasQuery := queryStr != ""

	// Check for any structured filter
	fromStr, _ := args[toolArgFrom].(string)
	domainStr, _ := args["domain"].(string)
	labelStr, _ := args["label"].(string)
	hasAttachment, _ := args["has_attachment"].(bool)
	afterDate, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	beforeDate, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	hasStructuredFilter := fromStr != "" || domainStr != "" || labelStr != "" ||
		hasAttachment || afterDate != nil || beforeDate != nil

	// Validate: must have either query or structured filters, but not both
	if hasQuery && hasStructuredFilter {
		return toolErrorResult("use either 'query' or structured filters (from, domain, label, etc.), not both"), nil
	}
	if !hasQuery && !hasStructuredFilter {
		return toolErrorResult("must provide either 'query' or at least one filter (from, domain, label, after, before, has_attachment)"), nil
	}

	var targets []query.DeletionTarget
	var description string
	var searchNote string
	var skipped int

	if hasQuery {
		// Query-based search
		q := search.ParseOR(queryStr)
		if err := q.Err(); err != nil {
			return toolErrorResult(err.Error()), nil
		}
		if q.IsEmpty() {
			return toolErrorResult("query must contain at least one search term or filter"), nil
		}
		// Query scopes survive FTS fallback; SourceID also crosses the daemon boundary.
		if err := selection.applyToQuery(q); err != nil {
			return toolErrorResult(err.Error()), nil
		}
		mode := query.DeletionSearchFast
		if q.HasOR() && q.HasTextTerms() {
			mode = query.DeletionSearchDeep
			searchNote = "Full-text OR search includes body matches. "
		}
		resolver, ok := h.engine.(query.BoundedDeletionTargetSearchResolver)
		if !ok {
			return dependencyError("search messages for deletion", errors.New("query engine requires bounded deletion search support"))
		}
		filter := query.MessageFilter{SourceID: sourceID}
		var matched int
		targets, matched, err = resolver.GetDeletionTargetsBySearchBounded(ctx, q, filter, mode, maxStageDeletionResults+1)
		if err == nil && mode == query.DeletionSearchFast && matched == 0 && q.HasTextTerms() {
			targets, matched, err = resolver.GetDeletionTargetsBySearchBounded(ctx, q, filter, query.DeletionSearchDeep, maxStageDeletionResults+1)
		}
		if err != nil {
			return dependencyError("search messages for deletion", err)
		}
		if matched > maxStageDeletionResults {
			return toolErrorResult(fmt.Sprintf("more than %d Gmail, Microsoft Graph, or IMAP messages match; stage_deletion stages at most %d per call. Narrow the selection with before:/after:, account, or source_id and stage each part", maxStageDeletionResults, maxStageDeletionResults)), nil
		}
		if matched > 0 && len(targets) == 0 {
			return toolErrorResult(fmt.Sprintf("%d messages match, but none can be deleted from their source", matched)), nil
		}
		skipped = matched - len(targets)
		description = "query: " + queryStr
		if len(description) > 50 {
			description = description[:50]
		}
	} else {
		// Structured filter
		filter := query.MessageFilter{
			SourceID:            sourceID,
			Sender:              fromStr,
			Domain:              domainStr,
			Label:               labelStr,
			WithAttachmentsOnly: hasAttachment,
			After:               afterDate,
			Before:              beforeDate,
			Pagination: query.Pagination{
				Limit: maxStageDeletionResults + 1,
			},
		}
		selection.applyToFilter(&filter)

		var err error
		targets, err = h.engine.GetDeletionTargetsByFilter(ctx, filter)
		if err != nil {
			return nil, newInternalError("filter messages for deletion", err)
		}

		if len(targets) > maxStageDeletionResults {
			return toolErrorResult(fmt.Sprintf("more than %d messages match; stage_deletion stages at most %d per call. Narrow the selection with before:/after:, account, or source_id and stage each part", maxStageDeletionResults, maxStageDeletionResults)), nil
		}

		// Build description from filters
		var parts []string
		if fromStr != "" {
			parts = append(parts, "from:"+fromStr)
		}
		if domainStr != "" {
			parts = append(parts, "domain:"+domainStr)
		}
		if labelStr != "" {
			parts = append(parts, "label:"+labelStr)
		}
		if hasAttachment {
			parts = append(parts, "has:attachment")
		}
		if afterDate != nil {
			parts = append(parts, "after:"+afterDate.Format("2006-01-02"))
		}
		if beforeDate != nil {
			parts = append(parts, "before:"+beforeDate.Format("2006-01-02"))
		}
		description = "filter: " + strings.Join(parts, " ")
		if len(description) > 50 {
			description = description[:50]
		}
	}

	if len(targets) == 0 {
		return toolErrorResult("no deletable messages match the specified criteria"), nil
	}
	source, sourceErr := deletion.SourceReferenceForTargets(targets)
	if errors.Is(sourceErr, deletion.ErrMultipleDeletionSources) {
		return toolErrorResult("selected messages span multiple sources; set account or stage each source separately"), nil
	}
	if errors.Is(sourceErr, deletion.ErrIncompleteDeletionSource) {
		return toolErrorResult("selected message has incomplete source metadata"), nil
	}
	if sourceErr != nil {
		return toolErrorResult(sourceErr.Error()), nil
	}
	gmailIDs := deletion.SourceMessageIDs(targets)

	manifest := deletion.NewManifestForSource(description, gmailIDs, source)
	manifest.CreatedBy = "mcp"

	// Set filter metadata for execution
	manifest.Filters.Account = source.Identifier
	if fromStr != "" {
		manifest.Filters.Senders = []string{fromStr}
	}
	if domainStr != "" {
		manifest.Filters.SenderDomains = []string{domainStr}
	}
	if labelStr != "" {
		manifest.Filters.Labels = []string{labelStr}
	}
	if afterDate != nil {
		manifest.Filters.After = afterDate.Format("2006-01-02")
	}
	if beforeDate != nil {
		manifest.Filters.Before = beforeDate.Format("2006-01-02")
	}

	if err := h.saveDeletionManifest(ctx, manifest); err != nil {
		return dependencyError("save deletion manifest", err)
	}

	return jsonResult(stageDeletionResponse{
		BatchID:      manifest.ID,
		SkippedCount: skipped,
		MessageCount: len(gmailIDs),
		Status:       string(manifest.Status),
		NextStep:     deletionNextStep(manifest.ID, skipped, len(targets), searchNote),
	})
}

func deletionNextStep(id string, skipped, staged int, searchNote string) string {
	// Name the batch so execution cannot pick up another pending batch.
	next := searchNote + "In the invoking CLI's config.toml, set '[deletion] remote_enabled = true' for durable consent and run 'msgvault deletion execute " + id + "'; for one command instead, run 'MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault deletion execute " + id + "'. Run 'msgvault deletion cancel " + id + "' to cancel"
	if skipped > 0 {
		next = fmt.Sprintf("%d of %d matching item(s) were skipped because they are no longer in the archive or cannot be deleted from their source. ", skipped, skipped+staged) + next
	}
	return next
}

func (h *handlers) saveDeletionManifest(ctx context.Context, manifest *deletion.Manifest) error {
	if h.manifestSaver != nil {
		return h.manifestSaver.SaveManifest(ctx, manifest)
	}
	deletionsDir := filepath.Join(h.dataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return fmt.Errorf("create deletion manager: %w", err)
	}
	return manager.SaveManifest(manifest)
}

func (h *handlers) searchByDomains(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()

	domainsStr, _ := args[toolArgDomains].(string)
	domainsStr = strings.TrimSpace(domainsStr)
	if domainsStr == "" {
		return toolErrorResult("domains is required"), nil
	}

	// Split and clean domain list
	var domains []string
	for d := range strings.SplitSeq(domainsStr, ",") {
		d = strings.TrimSpace(d)
		if d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return toolErrorResult("at least one domain is required"), nil
	}

	limit := limitArg(args, toolArgLimit, 100)
	if limit == 0 {
		limit = 100
	}
	offset := intArg(args, toolArgOffset, 0)

	afterDate, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	beforeDate, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}

	result, err := h.engine.SearchByDomains(ctx, domains, afterDate, beforeDate, limit, offset, nil)
	if err != nil {
		return nil, newInternalError("search messages by domain", err)
	}

	return jsonResult(searchByDomainsResponse(newPaginatedResponseNoTotal(
		result.Messages, offset, result.HasMore)))
}

func nonNilSlice[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}
