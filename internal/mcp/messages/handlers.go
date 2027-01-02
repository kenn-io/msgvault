// Package messages implements MCP message search, retrieval and statistics.
package messages

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/readermarks"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/personscope"
	personresolver "go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/chunkmatch"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/visual"
)

const (
	MaxSearchMessagesLimit = 50
	DefaultSearchLimit     = 20
	// searchContextChars is the max byte length of each matches[] snippet in
	// search_message_bodies and search_in_message.
	searchContextChars = 300
	defaultBodyChars   = 2000
	BodyFormatAuto     = "auto"
	BodyFormatText     = "text"
	BodyFormatHTML     = "html"
	BodyFormatHTMLText = "html_text" // text converted from an HTML body with no stored text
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

func SearchLimitArg(args map[string]any) int {
	limit := contract.LimitArg(args, contract.ArgLimit, DefaultSearchLimit)
	if limit <= 0 {
		return DefaultSearchLimit
	}
	if limit > MaxSearchMessagesLimit {
		return MaxSearchMessagesLimit
	}
	return limit
}

func listLimitArg(args map[string]any) int {
	return SearchLimitArg(args)
}

type Handlers struct {
	Marks              *store.Store
	DelegatedOnly      bool
	Engine             query.Engine
	SearchLocation     *time.Location
	HybridSearcher     searchapi.HybridSearcher
	SimilarSearcher    searchapi.SimilarSearcher
	PersonFileSearcher searchapi.PersonFileSearcher

	// Optional vector-search wiring. When HybridEngine is nil, the
	// search_message_bodies handler rejects mode=vector and mode=hybrid with
	// a vector_not_enabled error. Backend is additionally required by
	// the find_similar_messages handler to load seed vectors and
	// resolve the active generation.
	HybridEngine   *hybrid.Engine
	VectorCfg      vector.Config
	Backend        vector.Backend
	VisualSearcher searchapi.VisualSearcher
}

func (h *Handlers) SearchVisualAttachments(ctx context.Context, req contract.Request) (*contract.Result, error) {
	if h.VisualSearcher == nil {
		return contract.ErrorResult("visual_search_not_ready: visual attachment search is unavailable"), nil
	}
	args := req.GetArguments()
	text, _ := args[BodyFormatText].(string)
	imageBase64, _ := args["image_base64"].(string)
	if (strings.TrimSpace(text) == "") == (imageBase64 == "") {
		return contract.ErrorResult("invalid_visual_query: provide exactly one of text or image_base64"), nil
	}
	limit := 20
	if raw, ok := args[contract.ArgLimit].(float64); ok {
		if raw < 1 || raw > 100 || raw != math.Trunc(raw) {
			return contract.ErrorResult("invalid_limit: limit must be between 1 and 100"), nil
		}
		limit = int(raw)
	}
	senderPersonID := int64(0)
	if raw, ok := args["sender_person_id"].(float64); ok {
		if raw < 1 || raw > math.MaxInt64 || raw != math.Trunc(raw) {
			return contract.ErrorResult("invalid_sender_person_id: sender_person_id must be positive"), nil
		}
		senderPersonID = int64(raw)
	}
	parsePositiveID := func(name string) (int64, *contract.Result) {
		raw, exists := args[name].(float64)
		if !exists {
			return 0, nil
		}
		if raw < 1 || raw > math.MaxInt64 || raw != math.Trunc(raw) {
			return 0, contract.ErrorResult("invalid_" + name + ": " + name + " must be positive")
		}
		return int64(raw), nil
	}
	sourceID, toolErr := parsePositiveID("source_id")
	if toolErr != nil {
		return toolErr, nil
	}
	messageID, toolErr := parsePositiveID(contract.ArgMessageID)
	if toolErr != nil {
		return toolErr, nil
	}
	personID, toolErr := parsePositiveID(contract.ArgPersonID)
	if toolErr != nil {
		return toolErr, nil
	}
	participantID, toolErr := parsePositiveID(contract.ArgParticipantID)
	if toolErr != nil {
		return toolErr, nil
	}
	rawDirections, err := contract.StringArrayArg(args, "directions")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	var directions []personscope.Direction
	if len(rawDirections) > 0 {
		directions = make([]personscope.Direction, len(rawDirections))
		for i, raw := range rawDirections {
			directions[i] = personscope.Direction(raw)
		}
		if _, _, err := personresolver.NormalizeDirections(directions); err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
	}
	if senderPersonID > 0 && (personID > 0 || participantID > 0 || len(directions) > 0) {
		return contract.ErrorResult("sender_person_id cannot be combined with person_id, participant_id, or directions"), nil
	}
	if personID > 0 && participantID > 0 {
		return contract.ErrorResult("person_id and participant_id are mutually exclusive"), nil
	}
	if len(directions) > 0 && personID == 0 && participantID == 0 {
		return contract.ErrorResult("directions require person_id or participant_id"), nil
	}
	cursor, _ := args[contract.ArgCursor].(string)
	filename, _ := args["filename"].(string)
	mimePrefix, _ := args["mime_prefix"].(string)
	after, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	before, err := contract.GetDateArg(args, contract.ArgBefore)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if after != nil && before != nil && !after.Before(*before) {
		return contract.ErrorResult("invalid date range: after must be before before"), nil
	}
	var image []byte
	if imageBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(imageBase64)
		if err != nil || int64(len(decoded)) > visual.MaxQueryImageBytes {
			return contract.ErrorResult("invalid_visual_query: image_base64 is invalid or too large"), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
		}
		image = decoded
	}
	response, err := h.VisualSearcher.SearchVisualAttachments(ctx, searchapi.VisualSearchRequest{
		Text: text, Image: image, Limit: limit, Cursor: cursor, SenderPersonID: senderPersonID,
		PersonID: personID, ParticipantID: participantID, Directions: directions,
		SourceID: sourceID, MessageID: messageID, Filename: filename, MIMEPrefix: mimePrefix,
		After: after, Before: before,
	})
	if err != nil {
		if result := TranslateDaemonRequestError(err); result != nil {
			return result, nil
		}
		return contract.ErrorResult("visual_search_failed: " + err.Error()), nil
	}
	return contract.JSONResult(response)
}

func (h *Handlers) SearchPersonFiles(ctx context.Context, req contract.Request) (*contract.Result, error) {
	if h.PersonFileSearcher == nil {
		return contract.ErrorResult("person_file_search_unavailable: person file search is not configured"), nil
	}
	args := req.GetArguments()
	personID, err := contract.GetIDArg(args, contract.ArgPersonID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	rawDirections, err := contract.StringArrayArg(args, "directions")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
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
		return contract.ErrorResult(err.Error()), nil
	}
	if len(directions) > 0 {
		directions = normalizedDirections
	}
	after, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	before, err := contract.GetDateArg(args, contract.ArgBefore)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if after != nil && before != nil && !after.Before(*before) {
		return contract.ErrorResult("invalid date range: after must be before before"), nil
	}
	rawFamilies, err := contract.StringArrayArg(args, "mime_families")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	families := make([]query.FileMIMEFamily, len(rawFamilies))
	for i, raw := range rawFamilies {
		family := query.FileMIMEFamily(strings.ToLower(strings.TrimSpace(raw)))
		switch family {
		case query.FileMIMEImage, query.FileMIMEPDF, query.FileMIMEAudio, query.FileMIMEVideo,
			query.FileMIMEText, query.FileMIMEDocument, query.FileMIMEArchive, query.FileMIMEOther:
			families[i] = family
		default:
			return contract.ErrorResult(fmt.Sprintf("unknown file MIME family %q", raw)), nil
		}
	}
	limit := 100
	if _, found := args[contract.ArgLimit]; found {
		parsed, parseErr := contract.PositiveInt64Arg(args, contract.ArgLimit)
		if parseErr != nil || parsed > 100 {
			return contract.ErrorResult("limit must be an integer between 1 and 100"), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
		}
		limit = int(parsed)
	}
	filename, _ := args["filename"].(string)
	cursor, _ := args[contract.ArgCursor].(string)
	response, err := h.PersonFileSearcher.SearchPersonFiles(ctx, searchapi.PersonFileSearchRequest{
		PersonID: personID, Directions: directions, After: after, Before: before,
		Filename: strings.TrimSpace(filename), MIMEFamilies: families, Limit: limit, Cursor: cursor,
	})
	if err != nil {
		return contract.ErrorResult("person file search failed: " + err.Error()), nil //nolint:nilerr // MCP tool errors are successful protocol responses.
	}
	return contract.JSONResult(response)
}

type expectedHandlerError struct {
	message string
}

func (e *expectedHandlerError) Error() string { return e.message }

type DaemonAPIErrorCoder interface {
	APIErrorCode() string
}

func TranslateDaemonRequestError(err error) *contract.Result {
	if busy, ok := errors.AsType[*daemonclient.OperationInProgressError](err); ok {
		return contract.ErrorResult(busy.Error())
	}
	if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
		return contract.ErrorResult(local.Error())
	}
	var coded DaemonAPIErrorCoder
	if !errors.As(err, &coded) {
		return nil
	}

	var message string
	switch coded.APIErrorCode() {
	case "forbidden", "visual_search_not_ready", "permission_denied", "unsupported_agent_scope", "invalid_scope", "search_index_incomplete", "mailbox_not_synced", "invalid_meeting_subtitles", "invalid_meeting_format", "context_budget_too_small":
		// These known public diagnostics explain how the caller can repair the request.
		message = coded.APIErrorCode() + ": " + daemonErrorMessage(err)
	case "unauthorized":
		message = "unauthorized: Archive authentication failed"
	case "vector_initializing":
		message = "vector_initializing: vector search is still initializing"
	case "vector_init_failed":
		message = "vector_init_failed: vector search failed to initialize"
	case "rerank_unavailable":
		message = rerankUnavailableMessage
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
	return contract.ErrorResult(message)
}

func daemonErrorMessage(err error) string {
	if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok && apiErr.Message != "" {
		return apiErr.Message
	}
	return "grant does not authorize this operation or account scope"
}

func DependencyError(operation string, err error) (*contract.Result, error) {
	if expected, ok := errors.AsType[*expectedHandlerError](err); ok {
		return contract.ErrorResult(expected.message), nil
	}
	if result := TranslateVectorErr(err); result != nil {
		return result, nil
	}
	if result := TranslateDaemonRequestError(err); result != nil {
		return result, nil
	}
	return nil, contract.NewInternalError(operation, err)
}

func MessageLookupError(operation string, err error) (*contract.Result, error) {
	if errors.Is(err, os.ErrNotExist) || err.Error() == "not found" {
		return contract.ErrorResult("message not found"), nil
	}
	return DependencyError(operation, err)
}

func bodySearchError(err error) (*contract.Result, error) {
	switch {
	case errors.Is(err, query.ErrMessageBodySearchUnavailable):
		return contract.ErrorResult("search failed: exact message body search is unavailable"), nil
	case errors.Is(err, bodycontext.ErrIndexStale):
		return contract.ErrorResult("search failed: message body search index layout is stale"), nil
	case errors.Is(err, bodycontext.ErrInvalidQuery):
		return contract.ErrorResult("search failed: invalid message body search query"), nil
	default:
		if result := TranslateDaemonRequestError(err); result != nil {
			return result, nil
		}
		return nil, contract.NewInternalError("search message bodies", err)
	}
}

// TranslateVectorErr maps well-known vector sentinel errors to MCP tool
// error results. Returns nil if the error is not a known sentinel
// (callers should wrap it themselves).
func TranslateVectorErr(err error) *contract.Result {
	switch {
	case errors.Is(err, vector.ErrNotEnabled):
		return contract.ErrorResult(
			"vector_not_enabled: vector search is not configured",
		)
	case errors.Is(err, vector.ErrIndexStale):
		if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok && apiErr.Message != "" {
			return contract.ErrorResult("index_stale: " + apiErr.Message)
		}
		return contract.ErrorResult(
			"index_stale: the vector index does not match configured embedding settings; " +
				"if the embedding settings on the archive host changed since its daemon started, restart that daemon; otherwise align [vector.embed.scope] accounts for an existing account-scoped index, or run `msgvault embeddings build --full-rebuild`",
		)
	case errors.Is(err, vector.ErrIndexBuilding):
		return contract.ErrorResult(
			"index_building: the initial vector index is still being built",
		)
	case errors.Is(err, vector.ErrIndexScopeMismatch):
		return contract.ErrorResult(
			"index_scope_mismatch: the vector index scope does not cover this query; " +
				"add a matching message_type filter or rebuild embeddings for the requested scope",
		)
	case errors.Is(err, vector.ErrNoActiveGeneration):
		return contract.ErrorResult(
			"no_active_generation: vector search has no active index yet; " +
				"run `msgvault embeddings build` to build one",
		)
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		return contract.ErrorResult(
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
func (h *Handlers) getAccountID(ctx context.Context, account string) (*int64, error) {
	if account == "" {
		return nil, nil //nolint:nilnil // empty input -> no filter, not an error
	}
	accounts, err := h.Engine.ListAccounts(ctx)
	if err != nil {
		return nil, contract.NewInternalError("list accounts", err)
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

// searchMessageItem carries a message summary plus body match excerpts.
// Used by search_message_bodies for keyword, vector, and hybrid results.
// Score is present only when mode=vector/hybrid and explain=true.
type searchMessageItem struct {
	query.MessageSummary

	// MatchesTruncated is true when more than maxContextSnippets (5) match
	// excerpts were found; only the first 5 are returned.
	Matches          []searchapi.MessageMatch `json:"matches,omitempty"`
	MatchesTruncated bool                     `json:"matches_truncated,omitzero"`
	Score            *hybridScoreBreakdown    `json:"score,omitzero"`
}

// Only the two keyword tools advertise the optional grouping fields. Keep
// the legacy and semantic schemas on their original message item types.
type conversationFields struct {
	NewestAt     string   `json:"newest_at,omitzero"`
	MessageCount int64    `json:"message_count,omitzero"`
	Participants []string `json:"participants,omitzero"`
}

type MetadataItem struct {
	query.MessageSummary
	conversationFields
}

type KeywordItem struct {
	searchMessageItem
	conversationFields
}

func (h *Handlers) conversationSearcher(args map[string]any) (query.ConversationSearcher, *contract.Result) {
	value, present := args["group_by"]
	if !present {
		return nil, nil
	}
	if value != "conversation" {
		return nil, contract.ErrorResult("group_by must be conversation or omitted")
	}
	searcher, ok := h.Engine.(query.ConversationSearcher)
	if !ok {
		return nil, contract.ErrorResult("conversation search is unavailable")
	}
	return searcher, nil
}

// SearchMessages preserves the legacy combined search tool while clients
// migrate to the split tools. An omitted mode retains metadata-search
// semantics; vector and hybrid modes delegate to semantic_search_messages.
func (h *Handlers) SearchMessages(ctx context.Context, req contract.Request) (*contract.Result, error) {
	mode, _ := req.GetArguments()[contract.ArgMode].(string)
	switch mode {
	case "":
		return h.SearchMetadata(ctx, req)
	case SearchModeVector, SearchModeHybrid:
		return h.SemanticSearchMessages(ctx, req)
	default:
		return contract.ErrorResult(
			fmt.Sprintf("invalid mode %q: must be %s or %s (or omit for metadata search)", mode, SearchModeVector, SearchModeHybrid),
		), nil
	}
}

// SearchMetadata searches message metadata only (subject, sender, recipients,
// labels, dates). Use search_message_bodies for full-body keyword, vector, or
// hybrid search.
func (h *Handlers) SearchMetadata(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	grouped, failure := h.conversationSearcher(args)
	if failure != nil {
		return failure, nil
	}

	queryStr, _ := args[contract.ArgQuery].(string)
	if queryStr == "" {
		return contract.ErrorResult("query parameter is required"), nil
	}

	q := search.ParseORInLocation(queryStr, h.SearchLocation)
	if err := q.Err(); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	limit := SearchLimitArg(args)
	offset := contract.IntArg(args, contract.ArgOffset, 0)

	selection, err := h.ResolveReadSelection(ctx, contract.StringArgument(args, contract.ArgAccount), args)
	if err != nil {
		return DependencyError("resolve metadata-search account", err)
	}

	if selection.SourceID != nil {
		q.AccountIDs = []int64{*selection.SourceID}
	}

	filter := query.MessageFilter{HideDeletedFromSource: true}
	selection.ApplyToFilter(&filter)

	if grouped != nil {
		result, err := grouped.SearchFastConversations(ctx, q, filter, limit, offset)
		if err != nil {
			return nil, contract.NewInternalError("search metadata by conversation", err)
		}
		if err := readermarks.Search(ctx, h.Marks, result); err != nil {
			return nil, contract.NewInternalError("load message marks", err)
		}
		hits := result.Conversations
		return contract.JSONResult(MetadataPage[query.ConversationHit]{
			paginatedResponse: newPaginatedResponseNoTotal(hits, offset, result.HasMore),
			IndexState:        result.IndexState, Hints: result.Hints, Warnings: search.LiteralORWarnings(queryStr),
		})
	}
	result, err := h.Engine.SearchFastWithStats(ctx, q, queryStr, filter, query.ViewNoStats, limit+1, offset)
	if err != nil {
		return nil, contract.NewInternalError("search metadata", err)
	}
	if err := readermarks.Search(ctx, h.Marks, result); err != nil {
		return nil, contract.NewInternalError("load message marks", err)
	}
	hasMore := len(result.Messages) > limit
	if hasMore {
		result.Messages = result.Messages[:limit]
	}
	if result.TotalCount < 0 {
		return contract.JSONResult(SearchMetadataResponse{
			paginatedResponse: newPaginatedResponseNoTotal(result.Messages, offset, hasMore), Hints: result.Hints, IndexState: result.IndexState, Warnings: search.LiteralORWarnings(queryStr),
		})
	}
	return metadataSearchResult(result.Messages, result.TotalCount, offset, result.IndexState, search.LiteralORWarnings(queryStr), result.Hints)
}

func metadataSearchResult(messages []query.MessageSummary, total int64, offset int, state string, warnings []string, hints []query.SearchHint) (*contract.Result, error) {
	return contract.JSONResult(SearchMetadataResponse{paginatedResponse: newPaginatedResponse(messages, total, offset), IndexState: state, Warnings: warnings, Hints: hints})
}

// SearchMessageBodies searches message bodies by keyword, vector, or hybrid.
// It returns messages whose body matches the query, plus matches — short
// excerpts centered on each matched term. Requires at least one free-text term
// for keyword mode; use search_metadata for filter-only queries.
func (h *Handlers) SearchMessageBodies(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	queryStr, _ := args[contract.ArgQuery].(string)
	if queryStr == "" {
		return contract.ErrorResult("query parameter is required"), nil
	}

	mode, _ := args[contract.ArgMode].(string)
	if mode == "" {
		mode = SearchModeKeyword
	}

	switch mode {
	case SearchModeKeyword:
	case SearchModeVector, SearchModeHybrid:
		return contract.ErrorResult(
			fmt.Sprintf("invalid mode %q: search_message_bodies is keyword-only; use semantic_search_messages for vector or hybrid search", mode),
		), nil
	default:
		return contract.ErrorResult(
			fmt.Sprintf("invalid mode %q: search_message_bodies only supports keyword search; use semantic_search_messages for vector or hybrid search", mode),
		), nil
	}

	q := search.ParseInLocation(queryStr, h.SearchLocation)
	if err := q.Err(); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	limit := SearchLimitArg(args)
	offset := contract.IntArg(args, contract.ArgOffset, 0)

	selection, err := h.ResolveReadSelection(ctx, contract.StringArgument(args, contract.ArgAccount), args)
	if err != nil {
		return DependencyError("resolve body-search account", err)
	}
	if err := selection.singleSourceCollection(); err != nil {
		return DependencyError("resolve body-search collection", err)
	}
	if err := selection.ApplyToQuery(q); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	q.HideDeleted = true

	if len(q.TextTerms) == 0 {
		return contract.ErrorResult(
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
		bodySearcher, ok := h.Engine.(query.MessageBodySearcher)
		if !ok {
			return contract.ErrorResult("search_message_bodies is unavailable: the query engine does not support exact body-only search"), nil
		}
		result, err = bodySearcher.SearchMessageBodies(ctx, q, limit+1, offset)
	}
	if err != nil {
		return bodySearchError(err)
	}
	if err := readermarks.Search(ctx, h.Marks, result); err != nil {
		return nil, contract.NewInternalError("load message marks", err)
	}
	count := len(result.Messages)
	if grouped != nil {
		count = len(result.Conversations)
	}
	data := make([]KeywordItem, min(count, limit))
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
			return contract.ErrorResult(fmt.Sprintf(
				"body context unavailable for message %d: search backend returned no context", r.ID,
			)), nil
		}
	}

	return contract.JSONResult(BodySearchPage[KeywordItem]{
		paginatedResponse: newPaginatedResponseNoTotal(data, offset, result.HasMore || count > limit),
		Mode:              SearchModeKeyword,
		Warnings:          search.BodySearchWarnings(queryStr),
		IndexState:        result.IndexState,
	})
}

// SemanticSearchMessages runs vector/hybrid body search. Unlike
// SearchMessageBodies (keyword), mode defaults to hybrid and keyword is
// rejected. Vector availability, the free-text requirement, and index
// staleness are all enforced by the shared searchMessageBodiesHybrid path,
// which returns vector_not_enabled when vector search is not configured.
func (h *Handlers) SemanticSearchMessages(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	queryStr, _ := args[contract.ArgQuery].(string)
	if queryStr == "" {
		return contract.ErrorResult("query parameter is required"), nil
	}

	mode, _ := args[contract.ArgMode].(string)
	if mode == "" {
		mode = SearchModeHybrid
	}
	switch mode {
	case SearchModeVector, SearchModeHybrid:
	default:
		return contract.ErrorResult(
			fmt.Sprintf("invalid mode %q: must be %s or %s (default %s); use search_message_bodies for keyword search",
				mode, SearchModeVector, SearchModeHybrid, SearchModeHybrid),
		), nil
	}
	explain, _ := args["explain"].(bool)

	q := search.ParseInLocation(queryStr, h.SearchLocation)
	if err := q.Err(); err != nil {
		return contract.ErrorResult(err.Error()), nil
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
	Rerank         *float64 `json:"rerank,omitzero"`
	SubjectBoosted bool     `json:"subject_boosted,omitzero"`
}

// SearchMessageBodiesResponse is the paginated body for search_message_bodies.
// It is returned for all modes (keyword, vector, hybrid); Mode/PoolSaturated/Generation
// are only meaningful for vector/hybrid.
type SearchMessageBodiesResponse = BodySearchPage[searchMessageItem]

type BodySearchPage[T any] struct {
	paginatedResponse[T]

	Warnings []string `json:"warnings,omitempty"`

	IndexState    string                        `json:"index_state,omitempty"`
	Mode          string                        `json:"mode"`
	PoolSaturated bool                          `json:"pool_saturated"`
	Accelerator   string                        `json:"accelerator,omitempty"`
	Generation    searchapi.HybridGeneration    `json:"generation"`
	TookMS        int64                         `json:"took_ms"`
	Timings       searchapi.HybridSearchTimings `json:"timings"`
	Rerank        *searchapi.HybridRerank       `json:"rerank,omitempty"`
}

// searchMessageBodiesHybrid runs vector or hybrid search via the configured
// hybrid engine. Mirrors api/handlers.go handleHybridSearch: returns
// descriptive errors when the engine is not configured or the index is
// stale/building, otherwise returns RRF-ranked hits hydrated via
// GetMessageSummariesByIDs (body omitted — use search_message_bodies or
// search_in_message for body content).
func (h *Handlers) searchMessageBodiesHybrid(
	ctx context.Context, args map[string]any,
	queryStr string, parsed *search.Query, mode string, explain bool,
) (*contract.Result, error) {
	if parsed.IncludeCold {
		return contract.ErrorResult("include:cold is available only for lexical search; use search_message_bodies or search_metadata"), nil
	}
	if h.HybridSearcher == nil && h.HybridEngine == nil {
		return contract.ErrorResult("vector_not_enabled: vector search is not configured on this server"), nil
	}
	freeText := strings.Join(parsed.TextTerms, " ")
	if freeText == "" {
		return contract.ErrorResult("missing_free_text: mode=" + mode +
			" requires at least one free-text term; use search_metadata for filter-only queries"), nil
	}
	started := time.Now()
	account := contract.StringArgument(args, contract.ArgAccount)
	limit := SearchLimitArg(args)
	offset := contract.IntArg(args, contract.ArgOffset, 0)
	var selection AccountSelection
	var err error
	_, hasCollection := args["collection"]
	_, hasSourceID := args[contract.ArgSourceID]
	if hasCollection || hasSourceID {
		if hasSourceID && h.HybridSearcher != nil {
			selection, err = forwardedSourceSelection(account, args)
		} else {
			selection, err = h.ResolveReadSelection(ctx, account, args)
		}
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, true, limit, h.HybridSearcher != nil, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return DependencyError("resolve semantic-search collection", err)
		}
	}
	if selection.sourceIDs != nil && len(selection.sourceIDs) == 0 && h.HybridSearcher == nil {
		parsed.ConversationIDs = []int64{} // An empty scope matches no conversations.
	}
	if h.HybridSearcher != nil {
		return h.searchMessageBodiesHybridViaSearcher(ctx, args, queryStr, mode, explain, selection, started)
	}
	if selection.sourceIDs == nil && selection.SourceID == nil {
		selection, err = h.ResolveAccount(ctx, account)
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, account != "", limit, false, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return DependencyError("resolve semantic-search account", err)
		}
	}

	filter, err := h.HybridEngine.BuildFilter(ctx, parsed)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, account != "" || selection.sourceIDs != nil, limit, false, searchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(started).Milliseconds(),
		}); ok {
			return result, nil
		}
		return nil, contract.NewInternalError("build semantic-search filter", err)
	}
	if selection.sourceIDs != nil {
		filter.SourceIDs = selection.sourceIDs
	} else if selection.SourceID != nil {
		filter.SourceIDs = []int64{*selection.SourceID}
	}
	filter.AccountScopes = append(filter.AccountScopes, selection.scopes()...)
	scoped := !filter.IsEmpty()

	maxPage := h.VectorCfg.Search.MaxPageSizeHybridClamp()
	requestedEnd := offset + limit
	wantedFetch := requestedEnd + 1 // probe one past the page end for has_more
	fetchLimit := wantedFetch
	hitMaxPageCap := false
	if maxPage > 0 {
		if offset >= maxPage {
			return contract.ErrorResult(fmt.Sprintf(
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

	useRerank, explicit := rerankArg(args)
	if !explicit {
		useRerank = h.VectorCfg.Rerank.Enabled && h.VectorCfg.Rerank.Default && h.HybridEngine.RerankAvailable()
	}
	req := hybrid.SearchRequest{
		Mode:     hybrid.Mode(mode),
		FreeText: freeText,
		Filter:   filter,
		Limit:    fetchLimit,
		Terms:    parsed.TextTerms,
		Explain:  explain,
		Rerank:   useRerank,
	}

	hits, meta, err := h.HybridEngine.Search(ctx, req)
	if errors.Is(err, hybrid.ErrRerankNotConfigured) {
		return contract.ErrorResult(rerankUnavailableMessage), nil
	}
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
		return DependencyError("search semantic index", err)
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
	summaries, err := h.Engine.GetMessageSummariesByIDs(ctx, hitIDs)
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
		return nil, contract.NewInternalError("hydrate semantic-search results", err)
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
			sb.Rerank = hit.RerankScore
			item.Score = sb
		}
		items = append(items, item)
	}

	var page []searchMessageItem
	if offset < len(items) {
		end := min(offset+limit, len(items))
		page = items[offset:end]
	}

	minScore := floatArg(args, contract.ArgMinScore, 0)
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

	return contract.JSONResult(SearchMessageBodiesResponse{
		paginatedResponse: newPaginatedResponseNoTotal(page, offset, hasMore),
		Mode:              mode,
		PoolSaturated:     meta.PoolSaturated,
		Accelerator:       meta.Accelerator,
		Generation: searchapi.HybridGeneration{
			ID:          int64(meta.Generation.ID),
			Model:       meta.Generation.Model,
			Dimension:   meta.Generation.Dimension,
			Fingerprint: meta.Generation.Fingerprint,
			State:       string(meta.Generation.State),
		},
		TookMS: time.Since(started).Milliseconds(),
		Timings: searchapi.HybridSearchTimings{
			QueryEmbeddingMS: meta.QueryEmbeddingDuration.Milliseconds(),
			RetrievalMS:      meta.RetrievalDuration.Milliseconds(),
			HydrationMS:      hydrationDuration.Milliseconds(),
			RerankMS:         meta.Rerank.Duration.Milliseconds(),
		},
		Rerank: hybridRerankFromMeta(meta.Rerank),
	})
}

const rerankUnavailableMessage = "rerank_unavailable: search reranking is not configured on this server; " +
	"enable [vector.rerank] and configure its API key, or omit rerank"

func rerankArg(args map[string]any) (value, explicit bool) {
	value, explicit = args[contract.ArgRerank].(bool)
	return value, explicit
}

func hybridRerankFromMeta(meta hybrid.RerankMeta) *searchapi.HybridRerank {
	if !meta.Requested {
		return nil
	}
	return &searchapi.HybridRerank{
		Applied:    meta.Applied,
		Model:      meta.Model,
		Candidates: meta.Candidates,
		Fallback:   meta.Fallback,
	}
}

func (h *Handlers) searchMessageBodiesHybridViaSearcher(
	ctx context.Context, args map[string]any,
	queryStr string, mode string, explain bool, selection AccountSelection, started time.Time,
) (*contract.Result, error) {
	limit := SearchLimitArg(args)
	offset := contract.IntArg(args, contract.ArgOffset, 0)

	var account string
	var accountScopes []search.AccountScope
	var collection string
	if selection.sourceIDs == nil {
		rawAccount := contract.StringArgument(args, contract.ArgAccount)
		var err error
		account, accountScopes, err = h.resolveForwardedAccount(ctx, rawAccount)
		if err != nil {
			if result, ok := searchDeadlineToolError(ctx, err, ToolSemanticSearchMessages, mode, rawAccount != "", limit, true, searchPhaseDiagnostics{
				Phase:  "filter",
				TookMS: time.Since(started).Milliseconds(),
			}); ok {
				return result, nil
			}
			return DependencyError("resolve semantic-search account", err)
		}
	} else {
		collection = contract.StringArgument(args, "collection")
	}
	scoped := selection.SourceID != nil || account != "" || len(accountScopes) > 0 || collection != ""
	var rerank *bool
	if value, explicit := rerankArg(args); explicit {
		rerank = &value
	}
	forwardStarted := time.Now()
	result, err := h.HybridSearcher.SearchHybrid(ctx, searchapi.HybridSearchRequest{
		SourceID:       selection.SourceID,
		Query:          queryStr,
		Mode:           mode,
		Account:        account,
		AccountScopes:  accountScopes,
		Collection:     collection,
		Limit:          limit,
		Offset:         offset,
		IncludeMatches: true,
		MinScore:       floatArg(args, contract.ArgMinScore, 0),
		Rerank:         rerank,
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
		return DependencyError("search daemon semantic index", err)
	}
	if result == nil {
		result = &searchapi.HybridSearchResult{}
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
		summaries, err := h.Engine.GetMessageSummariesByIDs(ctx, missingIDs)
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
			return nil, contract.NewInternalError("hydrate daemon semantic-search results", err)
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
				Rerank:         hit.RerankScore,
				SubjectBoosted: hit.SubjectBoosted,
			}
		}
		if len(hit.Matches) > 0 {
			item.Matches = make([]searchapi.MessageMatch, len(hit.Matches))
			for i, match := range hit.Matches {
				score := match.Score
				item.Matches[i] = searchapi.MessageMatch{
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

	return contract.JSONResult(SearchMessageBodiesResponse{
		paginatedResponse: newPaginatedResponseNoTotal(items, offset, hasMore),
		Mode:              mode,
		PoolSaturated:     result.PoolSaturated,
		Accelerator:       result.Accelerator,
		Generation:        result.Generation,
		TookMS:            tookMS,
		Timings:           timings,
		Rerank:            result.Rerank,
	})
}

// SimilarMessagesResponse is the full response body for
// find_similar_messages.
type SimilarMessagesResponse struct {
	SeedMessageID int64                          `json:"seed_message_id"`
	Returned      int                            `json:"returned"`
	Accelerator   string                         `json:"accelerator,omitempty"`
	Generation    searchapi.HybridGeneration     `json:"generation"`
	TookMS        int64                          `json:"took_ms"`
	Timings       searchapi.SimilarSearchTimings `json:"timings"`
	Messages      []query.MessageSummary         `json:"messages"`
}

// FindSimilarMessages returns nearest-neighbour messages to a seed
// message using the active vector index. The seed is excluded from
// results. Structured filters (account, after, before, has_attachment)
// are applied at the backend level.
func (h *Handlers) FindSimilarMessages(ctx context.Context, req contract.Request) (*contract.Result, error) {
	if h.SimilarSearcher != nil {
		return h.findSimilarMessagesViaSearcher(ctx, req)
	}
	if h.Backend == nil {
		return contract.ErrorResult(
			"vector_not_enabled: vector search is not configured on this server",
		), nil
	}
	started := time.Now()
	args := req.GetArguments()

	seedID, err := contract.GetIDArg(args, contract.ArgMessageID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	limit := similarLimitArg(args)
	if maxPage := h.VectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 && limit > maxPage {
		limit = maxPage
	}

	filter, err := h.filterFromFindSimilarArgs(ctx, args)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", contract.StringArgument(args, contract.ArgAccount) != "", limit, false, searchPhaseDiagnostics{
			Phase:  "filter",
			TookMS: time.Since(started).Milliseconds(),
		}); ok {
			return result, nil
		}
		return DependencyError("build similar-message filter", err)
	}
	scoped := !filter.IsEmpty()

	seedLookupStarted := time.Now()
	active, err := vector.ResolveActiveForFingerprint(ctx, h.Backend, h.VectorCfg.GenerationFingerprint())
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: time.Since(seedLookupStarted).Milliseconds(),
		}); ok {
			return result, nil
		}
		return DependencyError("resolve active vector generation", err)
	}
	if err := hybrid.ValidateBuildScope(h.VectorCfg.Embed.Scope.BuildScope(), filter); err != nil {
		return DependencyError("validate vector index scope", err)
	}

	seed, err := h.Backend.LoadVector(ctx, seedID)
	seedLookupDuration := time.Since(seedLookupStarted)
	if err != nil {
		if result, ok := searchDeadlineToolError(ctx, err, ToolFindSimilarMessages, "similar", scoped, limit, false, searchPhaseDiagnostics{
			Phase:        "seed_lookup",
			TookMS:       time.Since(started).Milliseconds(),
			SeedLookupMS: seedLookupDuration.Milliseconds(),
		}); ok {
			return result, nil
		}
		return DependencyError("load seed vector", err)
	}

	// +1 so we can drop the seed itself from results without coming up short.
	retrievalStarted := time.Now()
	var hits []vector.Hit
	var searchMeta vector.SearchMetadata
	if metaBackend, ok := h.Backend.(vector.MetadataSearchingBackend); ok {
		hits, searchMeta, err = metaBackend.SearchWithMetadata(ctx, active.ID, seed, limit+1, filter)
	} else {
		hits, err = h.Backend.Search(ctx, active.ID, seed, limit+1, filter)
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
		return DependencyError("search similar-message vectors", err)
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
	summaries, err := h.Engine.GetMessageSummariesByIDs(ctx, wantIDs)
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
		return nil, contract.NewInternalError("hydrate similar-message results", err)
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

	return contract.JSONResult(SimilarMessagesResponse{
		SeedMessageID: seedID,
		Returned:      len(messages),
		Accelerator:   searchMeta.Accelerator,
		Generation: searchapi.HybridGeneration{
			ID:          int64(active.ID),
			Model:       active.Model,
			Dimension:   active.Dimension,
			Fingerprint: active.Fingerprint,
			State:       string(active.State),
		},
		TookMS: time.Since(started).Milliseconds(),
		Timings: searchapi.SimilarSearchTimings{
			SeedLookupMS: seedLookupDuration.Milliseconds(),
			RetrievalMS:  retrievalDuration.Milliseconds(),
			HydrationMS:  hydrationDuration.Milliseconds(),
		},
		Messages: messages,
	})
}

func (h *Handlers) findSimilarMessagesViaSearcher(ctx context.Context, req contract.Request) (*contract.Result, error) {
	started := time.Now()
	args := req.GetArguments()

	seedID, err := contract.GetIDArg(args, contract.ArgMessageID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	limit := similarLimitArg(args)
	if maxPage := h.VectorCfg.Search.MaxPageSizeHybridClamp(); maxPage > 0 && limit > maxPage {
		limit = maxPage
	}
	rawAccount := contract.StringArgument(args, contract.ArgAccount)
	var selection AccountSelection
	var account string
	var accountScopes []search.AccountScope
	if _, ok := args[contract.ArgSourceID]; ok {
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
		return DependencyError("resolve similar-search account", err)
	}
	messageType, _ := args["message_type"].(string)
	after, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	before, err := contract.GetDateArg(args, contract.ArgBefore)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	var hasAttachment *bool
	if v, ok := args["has_attachment"].(bool); ok {
		hasAttachment = &v
	}
	scoped := selection.SourceID != nil || account != "" || len(accountScopes) > 0 || messageType != "" || after != nil || before != nil || hasAttachment != nil

	forwardStarted := time.Now()
	result, err := h.SimilarSearcher.FindSimilar(ctx, searchapi.SimilarSearchRequest{
		SourceID:      selection.SourceID,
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
		return DependencyError("search daemon similar messages", err)
	}
	if result == nil {
		result = &searchapi.SimilarSearchResult{SeedMessageID: seedID}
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

	return contract.JSONResult(SimilarMessagesResponse{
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
func (h *Handlers) filterFromFindSimilarArgs(ctx context.Context, args map[string]any) (vector.Filter, error) {
	var f vector.Filter

	account, _ := args[contract.ArgAccount].(string)
	selection, err := h.ResolveReadSelection(ctx, account, args)
	if err != nil {
		return f, err
	}
	if selection.SourceID != nil {
		f.SourceIDs = []int64{*selection.SourceID}
	}
	f.AccountScopes = selection.scopes()
	if messageType, _ := args["message_type"].(string); messageType != "" {
		f.MessageTypes = vector.NewBuildScope([]string{messageType}, nil).MessageTypes
	}

	if v, ok := args["has_attachment"].(bool); ok && v {
		tr := true
		f.HasAttachment = &tr
	}
	after, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return f, &expectedHandlerError{message: err.Error()}
	}
	if after != nil {
		f.After = after
	}
	before, err := contract.GetDateArg(args, contract.ArgBefore)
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
			// A window too small for one whole character keeps its runes,
			// so paging still advances.
			if whole := textcut.PrefixBytes(body[adjStart:], len(s)); whole != "" {
				s = whole
			}
			return s, adjStart, adjStart + len(s)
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

type GetMessageResponse struct {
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

func (h *Handlers) GetMessage(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	id, err := contract.GetIDArg(args, "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	selection, err := h.ResolveReadSelection(ctx, "", args)
	if err != nil {
		return DependencyError("resolve message collection", err)
	}
	msg, err := h.Engine.GetMessage(ctx, id)
	if err != nil {
		return MessageLookupError("load message", err)
	}
	if msg == nil || (selection.sourceIDs != nil && !slices.Contains(selection.sourceIDs, msg.SourceID)) {
		return contract.ErrorResult("message not found"), nil
	}

	if err := readermarks.Message(ctx, h.Marks, msg); err != nil {
		return nil, contract.NewInternalError("load message marks", err)
	}
	maxChars := contract.IntArg(args, contract.ArgMaxChars, defaultBodyChars)
	if maxChars <= 0 {
		maxChars = defaultBodyChars
	} else if maxChars > maxBodyChars {
		maxChars = maxBodyChars
	}

	requestedBodyFormat, _ := args["body_format"].(string)
	if requestedBodyFormat == "" {
		requestedBodyFormat = BodyFormatAuto
	}

	includeSegments, _ := args["include_segments"].(bool)
	fullBody := msg.BodyText
	bodyFormat := BodyFormatText
	switch requestedBodyFormat {
	case BodyFormatAuto:
		fullBody, bodyFormat = automaticMessageBody(msg)
		if includeSegments && bodyFormat == BodyFormatHTML {
			// Ranges index text, so page the text ingest stores for HTML-only mail.
			fullBody, bodyFormat = mime.HTMLBodyText(fullBody), BodyFormatHTMLText
		}
	case BodyFormatText:
	case BodyFormatHTML:
		fullBody = msg.BodyHTML
		bodyFormat = BodyFormatHTML
	default:
		return contract.ErrorResult("body_format must be one of auto, text, html"), nil
	}
	bodyLen := len(fullBody)

	var start, end int
	fullBodyRequested, _ := args["full_body"].(bool)
	if fullBodyRequested {
		start, end = 0, bodyLen
	} else if centerAt := contract.IntArg(args, "center_at", -1); centerAt >= 0 {
		// Center on the whole character at center_at, so a wide one is kept.
		from := textutil.CharStart(fullBody, min(centerAt, bodyLen-1))
		start, end, _ = textutil.MatchWindow(fullBody, from, textutil.NextCharStart(fullBody, from+1)-from, maxChars)
	} else {
		offset := min(contract.IntArg(args, contract.ArgOffset, 0), bodyLen)
		start = textutil.WindowStart(fullBody, offset, maxChars)
		end = min(start+maxChars, bodyLen)
	}

	bodySlice, sliceStart, sliceEnd := bodyByteSliceRange(fullBody, start, end)
	bodyText := bodySlice
	bodyHTML := ""
	if bodyFormat == BodyFormatHTML {
		bodyText = ""
		bodyHTML = bodySlice
	}

	response := GetMessageResponse{
		Readout:              msg.Readout,
		IsDraft:              msg.IsDraft,
		IsEdited:             msg.IsEdited,
		Reactions:            msg.Reactions,
		SenderAuth:           msg.SenderAuth,
		Calendar:             msg.Calendar,
		WebURL:               msg.WebURL,
		ID:                   msg.ID,
		SourceMessageID:      msg.SourceMessageID,
		ConversationID:       msg.ConversationID,
		SourceConversationID: msg.SourceConversationID,
		Subject:              msg.Subject,
		MessageType:          msg.MessageType,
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
		if bodyFormat == BodyFormatHTML {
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
	return contract.JSONResult(response)
}

func (h *Handlers) attachVectorChunkMatches(
	ctx context.Context,
	genID vector.GenerationID,
	queryVec []float32,
	items []searchMessageItem,
	minScore float64,
) error {
	scorer, ok := h.Backend.(vector.ChunkScoringBackend)
	if !ok || len(queryVec) == 0 || len(items) == 0 {
		return nil
	}
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := h.Engine.GetMessage(ctx, items[i].ID)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			return contract.NewInternalError("load message for semantic match context", err)
		}
		if msg == nil {
			continue
		}
		chunkHits, err := scorer.ScoreMessageChunks(ctx, genID, msg.ID, queryVec)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return err
			}
			return contract.NewInternalError("score semantic match chunks", err)
		}
		matches, truncated := chunkmatch.Build(
			msg.Subject, embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML), h.VectorCfg, chunkHits,
			minScore, maxContextSnippets, searchContextChars,
		)
		items[i].Matches = messageMatchesFromChunks(matches)
		items[i].MatchesTruncated = truncated
	}
	return nil
}

func (h *Handlers) vectorMatchesInMessage(
	ctx context.Context,
	messageID int64,
	queryStr string,
	minScore float64,
	limit, offset int,
) (*contract.Result, error) {
	if h.HybridEngine == nil || h.Backend == nil {
		return contract.ErrorResult(
			"vector_not_enabled: vector search is not configured on this server",
		), nil
	}
	scorer, ok := h.Backend.(vector.ChunkScoringBackend)
	if !ok {
		return contract.ErrorResult(
			"vector_not_enabled: chunk scoring is not available on this backend",
		), nil
	}

	active, err := vector.ResolveActiveForFingerprint(ctx, h.Backend, h.VectorCfg.GenerationFingerprint())
	if err != nil {
		return DependencyError("resolve vector index for message search", err)
	}

	queryVec, err := h.HybridEngine.EmbedQuery(ctx, queryStr)
	if err != nil {
		return DependencyError("embed message-search query", err)
	}

	msg, err := h.Engine.GetMessage(ctx, messageID)
	if err != nil {
		return MessageLookupError("load message for vector search", err)
	}
	if msg == nil {
		return contract.ErrorResult("message not found"), nil
	}

	chunkHits, err := scorer.ScoreMessageChunks(ctx, active.ID, messageID, queryVec)
	if err != nil {
		return DependencyError("score message chunks", err)
	}

	chunkMatches, _ := chunkmatch.Build(
		msg.Subject, embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML), h.VectorCfg, chunkHits,
		minScore, len(chunkHits), searchContextChars,
	)
	allMatches := messageMatchesFromChunks(chunkMatches)

	total := int64(len(allMatches))
	if offset >= len(allMatches) {
		return contract.JSONResult(SearchInMessageResponse{
			paginatedResponse: newPaginatedResponse([]searchapi.MessageMatch{}, total, offset),
			HiddenTextPresent: msg.HiddenTextPresent,
		})
	}
	end := min(offset+limit, len(allMatches))
	page := allMatches[offset:end]
	// Re-cap page length after pagination.
	if len(page) > limit {
		page = page[:limit]
	}
	return contract.JSONResult(SearchInMessageResponse{
		paginatedResponse: newPaginatedResponse(page, total, offset),
		HiddenTextPresent: msg.HiddenTextPresent,
	})
}

func (h *Handlers) SearchInMessage(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	id, err := contract.GetIDArg(args, "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	queryStr, _ := args[contract.ArgQuery].(string)
	queryStr = strings.TrimSpace(queryStr)
	if queryStr == "" {
		return contract.ErrorResult("query parameter is required"), nil
	}

	mode, _ := args[contract.ArgMode].(string)
	limit := contract.LimitArg(args, contract.ArgLimit, 10)
	offset := contract.IntArg(args, contract.ArgOffset, 0)

	switch mode {
	case "", "keyword":
		// default: literal term search
	case SearchModeVector:
		return h.vectorMatchesInMessage(ctx, id, queryStr, floatArg(args, contract.ArgMinScore, 0), limit, offset)
	default:
		return contract.ErrorResult(
			fmt.Sprintf("invalid mode %q: must be keyword (default) or %s", mode, SearchModeVector),
		), nil
	}

	msg, err := h.Engine.GetMessage(ctx, id)
	if err != nil {
		return MessageLookupError("load message for keyword search", err)
	}
	if msg == nil {
		return contract.ErrorResult("message not found"), nil
	}

	body, _ := automaticMessageBody(msg)
	page, total, err := findTermMatches(ctx, body, queryStr, offset, limit)
	if err != nil {
		return MessageLookupError("search message body", err)
	}
	return contract.JSONResult(SearchInMessageResponse{
		paginatedResponse: newPaginatedResponse(page, total, offset),
		HiddenTextPresent: msg.HiddenTextPresent,
	})
}

// automaticMessageBody keeps HTML raw so search offsets match get_message windows.
func automaticMessageBody(msg *query.MessageDetail) (string, string) {
	if msg.BodyText == "" && msg.BodyHTML != "" {
		return msg.BodyHTML, BodyFormatHTML
	}
	return msg.BodyText, BodyFormatText
}

// findTermMatches compares runes in the original body under Unicode simple
// case folding, so offsets, lines, and snippets point at the original bytes
// and every sigma form (Σ, σ, ς) matches the others. It returns up to limit
// matches starting at offset, and counts all of them.
func findTermMatches(ctx context.Context, body, term string, offset, limit int) ([]searchapi.MessageMatch, int64, error) {
	page := []searchapi.MessageMatch{}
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
				start, end, _ := textutil.MatchWindow(body, pos, n, searchContextChars)
				charOffset, matchLine := pos, line
				page = append(page, searchapi.MessageMatch{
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

func (h *Handlers) ListMessages(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	// Look up account filter
	selection, err := h.ResolveReadSelection(ctx, contract.StringArgument(args, contract.ArgAccount), args)
	if err != nil {
		return DependencyError("resolve message-list account", err)
	}

	filter := query.MessageFilter{
		Pagination: query.Pagination{
			Limit:  listLimitArg(args) + 1,
			Offset: contract.IntArg(args, contract.ArgOffset, 0),
		},
	}
	selection.ApplyToFilter(&filter)

	if v, ok := args[contract.ArgFrom].(string); ok && v != "" {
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
	if filter.After, err = contract.GetDateArg(args, contract.ArgAfter); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if filter.Before, err = contract.GetDateArg(args, contract.ArgBefore); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if v, ok := args["conversation_id"].(float64); ok && v != 0 {
		v2 := int64(v)
		filter.ConversationID = &v2
	}

	results, err := h.Engine.ListMessages(ctx, filter)
	if err != nil {
		return nil, contract.NewInternalError("list messages", err)
	}

	pageLimit := listLimitArg(args)
	offset := filter.Pagination.Offset
	hasMore := len(results) > pageLimit
	if hasMore {
		results = results[:pageLimit]
	}

	if err := readermarks.Summaries(ctx, h.Marks, results); err != nil {
		return nil, contract.NewInternalError("load message marks", err)
	}
	return contract.JSONResult(ListMessagesResponse(newPaginatedResponseNoTotal(results, offset, hasMore)))
}

// GetStatsResponse is the JSON body returned by the get_stats MCP tool.
// VectorSearch is omitempty so archives without vector search do not
// surface an empty sub-object to callers.
type GetStatsResponse struct {
	Stats        *query.TotalStats   `json:"stats"`
	Accounts     []query.AccountInfo `json:"accounts"`
	VectorSearch *vector.StatsView   `json:"vector_search,omitzero"`
}

func (h *Handlers) GetStats(ctx context.Context, _ contract.Request) (*contract.Result, error) {
	stats, err := h.Engine.GetTotalStats(ctx, query.StatsOptions{})
	if err != nil {
		return nil, contract.NewInternalError("load archive statistics", err)
	}

	accounts, err := h.Engine.ListAccounts(ctx)
	if err != nil {
		return nil, contract.NewInternalError("list archive accounts", err)
	}
	if lister, ok := h.Engine.(query.VirtualAccountLister); ok {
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

	vs, vsErr := vector.CollectStats(ctx, h.Backend)
	if vsErr != nil {
		slog.Warn("MCP vector statistics are incomplete", "error", vsErr)
	}

	return contract.JSONResult(GetStatsResponse{
		Stats:        stats,
		Accounts:     accounts,
		VectorSearch: vs,
	})
}

func (h *Handlers) Aggregate(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	groupBy, _ := args[contract.ArgGroupBy].(string)
	if groupBy == "" {
		return contract.ErrorResult("group_by parameter is required"), nil
	}

	// Look up account filter
	selection, err := h.ResolveReadSelection(ctx, contract.StringArgument(args, contract.ArgAccount), args)
	if err != nil {
		return DependencyError("resolve aggregate account", err)
	}

	opts := query.AggregateOptions{
		SourceID:      selection.SourceID,
		SourceIDs:     selection.sourceIDs,
		AccountScopes: selection.scopes(),
		Limit:         contract.LimitArg(args, contract.ArgLimit, 50),
	}

	if opts.After, err = contract.GetDateArg(args, contract.ArgAfter); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if opts.Before, err = contract.GetDateArg(args, contract.ArgBefore); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	viewTypeMap := map[string]query.ViewType{
		contract.ArgSender: query.ViewSenders,
		"recipient":        query.ViewRecipients,
		"domain":           query.ViewDomains,
		"label":            query.ViewLabels,
		contract.ArgList:   query.ViewLists,
		"time":             query.ViewTime,
	}

	viewType, ok := viewTypeMap[groupBy]
	if !ok {
		return contract.ErrorResult("invalid group_by: " + groupBy), nil
	}

	rows, err := h.Engine.Aggregate(ctx, viewType, opts)
	if err != nil {
		return nil, contract.NewInternalError("aggregate messages", err)
	}

	return contract.JSONResult(AggregateResponse{Data: nonNilSlice(rows)})
}

func similarLimitArg(args map[string]any) int {
	limit := contract.LimitArg(args, contract.ArgLimit, DefaultSearchLimit)
	if limit <= 0 {
		return DefaultSearchLimit
	}
	return limit
}

func (h *Handlers) SearchByDomains(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()

	domainsStr, _ := args[contract.ArgDomains].(string)
	domainsStr = strings.TrimSpace(domainsStr)
	if domainsStr == "" {
		return contract.ErrorResult("domains is required"), nil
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
		return contract.ErrorResult("at least one domain is required"), nil
	}

	limit := contract.LimitArg(args, contract.ArgLimit, 100)
	if limit == 0 {
		limit = 100
	}
	offset := contract.IntArg(args, contract.ArgOffset, 0)

	afterDate, err := contract.GetDateArg(args, contract.ArgAfter)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	beforeDate, err := contract.GetDateArg(args, contract.ArgBefore)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}

	result, err := h.Engine.SearchByDomains(ctx, domains, afterDate, beforeDate, limit, offset, nil)
	if err != nil {
		return nil, contract.NewInternalError("search messages by domain", err)
	}

	return contract.JSONResult(SearchByDomainsResponse(newPaginatedResponseNoTotal(
		result.Messages, offset, result.HasMore)))
}

func nonNilSlice[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}
