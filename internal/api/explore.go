package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

const apiSortDirectionDesc = "desc"

const (
	exploreDefaultLimit       = 100
	exploreMaxLimit           = 500
	exploreEntryMaxLimit      = 5000
	exploreSearchModeFullText = "full_text"
	exploreSearchModeSemantic = "semantic"
	exploreSearchModeHybrid   = "hybrid"
)

type ExploreFilter struct {
	Dimension string   `json:"dimension" enum:"source,participant,domain,message_type,kind,mailing_list,after,before,deletion,identity,account,inbox_state,read_state,conversation_scope"`
	Values    []string `json:"values" minItems:"1"`
}

// Explore filter dimension names, matching ExploreFilter.Dimension's enum tag.
const (
	exploreFilterAccount     = explorecatalog.FilterAccount
	exploreFilterSource      = explorecatalog.FilterSource
	exploreFilterParticipant = explorecatalog.FilterParticipant
	exploreFilterDomain      = explorecatalog.FilterDomain
	exploreFilterMessageType = explorecatalog.FilterMessageType
	exploreFilterKind        = explorecatalog.FilterKind
	exploreFilterMailingList = explorecatalog.FilterMailingList
	exploreFilterAfter       = explorecatalog.FilterAfter
	exploreFilterBefore      = explorecatalog.FilterBefore
	exploreFilterDeletion    = explorecatalog.FilterDeletion
	exploreFilterIdentity    = explorecatalog.FilterIdentity
)

var (
	errInvalidExploreIdentityFilter     = errors.New("invalid identity filter")
	errExploreIdentityFilterUnavailable = errors.New("identity filter unavailable")
)

type exploreIdentityFilter struct {
	sourceID   int64
	identifier string
	direction  query.IdentityDirection
}

type ExploreSort struct {
	Field     string `json:"field" enum:"occurred_at"`
	Direction string `json:"direction" enum:"desc,asc" doc:"Semantic and hybrid search rank by relevance and accept only desc"`
}

// validateExploreEntrySort defaults an empty sort to newest first and checks
// the one supported entry sort. Semantic and hybrid search order rows by
// relevance and keep the newest candidates, so they accept only the default.
func validateExploreEntrySort(request *ExploreHTTPRequest) error {
	if len(request.Sort) == 0 {
		request.Sort = []ExploreSort{{Field: explorecatalog.EntrySortField, Direction: explorecatalog.EntrySortDirectionDesc}}
	}
	if len(request.Sort) != 1 || !explorecatalog.IsEntrySort(request.Sort[0].Field, request.Sort[0].Direction) {
		return errors.New("entry exploration sorts only by occurred_at, desc or asc")
	}
	if request.Sort[0].Direction != explorecatalog.EntrySortDirectionDesc &&
		(request.SearchMode == exploreSearchModeSemantic || request.SearchMode == exploreSearchModeHybrid) {
		return errors.New("semantic and hybrid search rank by relevance and support only occurred_at desc")
	}
	return nil
}

type ExploreGroupDimension string

const (
	ExploreGroupSource      ExploreGroupDimension = explorecatalog.GroupSource
	ExploreGroupParticipant ExploreGroupDimension = explorecatalog.GroupParticipant
	ExploreGroupDomain      ExploreGroupDimension = explorecatalog.GroupDomain
	ExploreGroupMessageType ExploreGroupDimension = explorecatalog.GroupMessageType
	ExploreGroupMailingList ExploreGroupDimension = explorecatalog.GroupMailingList
	ExploreGroupKind        ExploreGroupDimension = explorecatalog.GroupKind
	ExploreGroupYear        ExploreGroupDimension = explorecatalog.GroupYear
	ExploreGroupMonth       ExploreGroupDimension = explorecatalog.GroupMonth
	ExploreGroupDay         ExploreGroupDimension = explorecatalog.GroupDay
)

var exploreGroupDimensions = func() []ExploreGroupDimension {
	values := explorecatalog.RequestGroupingDimensions()
	dimensions := make([]ExploreGroupDimension, len(values))
	for i, value := range values {
		dimensions[i] = ExploreGroupDimension(value)
	}
	return dimensions
}()

type ExploreHTTPRequest struct {
	Filters             []ExploreFilter         `json:"filters,omitempty"`
	Query               string                  `json:"query,omitempty" doc:"Search query; full_text accepts standalone pipe-separated OR alternatives; other modes read pipes as text"`
	SearchMode          string                  `json:"search_mode,omitempty" enum:"full_text,semantic,hybrid" doc:"Search mode; pipe OR is full_text only"`
	Grouping            []ExploreGroupDimension `json:"grouping,omitempty"`
	Presentation        string                  `json:"presentation,omitempty" enum:"table,timeline,files,conversations"`
	Sort                []ExploreSort           `json:"sort,omitempty"`
	Cursor              string                  `json:"cursor,omitempty"`
	Limit               int                     `json:"limit,omitzero" minimum:"0" maximum:"5000"`
	CandidateSnapshotID string                  `json:"candidate_snapshot_id,omitempty"`
	Timezone            string                  `json:"timezone,omitempty" doc:"IANA timezone of the after and before filters; all-day calendar events then match by their own date"`
}

type ExploreHTTPResponse struct {
	Warnings               []string               `json:"warnings,omitempty"`
	Rows                   []query.EntryRow       `json:"rows"`
	TotalCount             *int64                 `json:"total_count,omitzero" nullable:"false"`
	CacheRevision          string                 `json:"cache_revision"`
	SearchProvenance       query.SearchProvenance `json:"search_provenance"`
	CandidateSnapshotID    string                 `json:"candidate_snapshot_id,omitempty"`
	NextCursor             string                 `json:"next_cursor,omitempty"`
	CandidatePoolSaturated bool                   `json:"candidate_pool_saturated,omitzero"`
	// SearchDeletionScope is "active" when a semantic or hybrid search
	// narrowed an unrestricted deletion context to active messages only —
	// vector candidates never include source-deleted messages, and the
	// narrowing is declared instead of silent.
	SearchDeletionScope string `json:"search_deletion_scope,omitempty"`
}

type ExploreGroupSort struct {
	Field     string `json:"field" enum:"key,count,estimated_bytes,latest_at"`
	Direction string `json:"direction" enum:"asc,desc"`
}

type ExploreGroupsHTTPRequest struct {
	Timezone     string                  `json:"timezone,omitempty" doc:"IANA timezone for day, month, and year grouping; defaults to UTC"`
	SentOnly     bool                    `json:"sent_only,omitempty" doc:"Count sent messages only, excluding drafts and unsent items"`
	Filters      []ExploreFilter         `json:"filters,omitempty"`
	Query        string                  `json:"query,omitempty" doc:"Search query; full_text accepts standalone pipe-separated OR alternatives; other modes read pipes as text"`
	SearchMode   string                  `json:"search_mode,omitempty" enum:"full_text,semantic,hybrid" doc:"Search mode; pipe OR is full_text only"`
	Grouping     []ExploreGroupDimension `json:"grouping" minItems:"1" maxItems:"1" doc:"Day counts individual messages; other dimensions count entries, with chats collapsed into conversations"`
	Presentation string                  `json:"presentation,omitempty" enum:"table,conversations"`
	Sort         []ExploreGroupSort      `json:"sort,omitempty" maxItems:"1"`
	Cursor       string                  `json:"cursor,omitempty"`
	Limit        int                     `json:"limit,omitzero" minimum:"0" maximum:"500"`
	// GroupKey restricts the response to the single group whose key equals it
	// exactly, regardless of the group's rank under the predicate. total_count
	// then reports the matched-row count (0 or 1).
	GroupKey string `json:"group_key,omitempty"`
}

type ExploreGroupsHTTPResponse struct {
	Overview            *query.ExploreGroupOverview `json:"overview,omitempty"`
	Warnings            []string                    `json:"warnings,omitempty"`
	Rows                []query.ExploreGroupRow     `json:"rows"`
	TotalCount          int64                       `json:"total_count"`
	CacheRevision       string                      `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance      `json:"search_provenance"`
	NextCursor          string                      `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                      `json:"candidate_snapshot_id,omitempty"`
	SearchDeletionScope string                      `json:"search_deletion_scope,omitempty"`
}

type ExploreSelection struct {
	Mode                string                 `json:"mode" enum:"explicit,all_matching"`
	Predicate           ExploreHTTPRequest     `json:"predicate"`
	RowKeys             []string               `json:"row_keys,omitempty"`
	Exclusions          []string               `json:"exclusions,omitempty"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type ExplorePreflightRequest struct {
	Selection ExploreSelection `json:"selection"`
}

type ExploreUnavailableAction struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

type ExploreActionTarget struct {
	Action    string `json:"action"`
	MessageID int64  `json:"message_id"`
	Filename  string `json:"filename"`
}

type ExplorePreflightResponse struct {
	DeletableCount      int64                      `json:"deletable_count"`
	Count               int64                      `json:"count"`
	EstimatedBytes      int64                      `json:"estimated_bytes"`
	CacheRevision       string                     `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance     `json:"search_provenance"`
	UnavailableActions  []ExploreUnavailableAction `json:"unavailable_actions"`
	ActionTargets       []ExploreActionTarget      `json:"action_targets"`
	OperationToken      string                     `json:"operation_token"`
	ExpiresAt           time.Time                  `json:"expires_at"`
	SearchDeletionScope string                     `json:"search_deletion_scope,omitempty"`
}

type ExploreMatchCountsRequest struct {
	Predicate ExploreHTTPRequest `json:"predicate"`
	RowKeys   []string           `json:"row_keys" minItems:"1" maxItems:"500"`
}

type ExploreRowMatchCount struct {
	RowKey string `json:"row_key"`
	Count  int64  `json:"count"`
}

type ExploreMatchCountsResponse struct {
	Counts             []ExploreRowMatchCount `json:"counts"`
	CacheRevision      string                 `json:"cache_revision"`
	LexicalRevision    string                 `json:"lexical_index_revision"`
	CanonicalQueryHash string                 `json:"canonical_query_hash"`
}

type exploreCursor struct {
	Offset           int    `json:"offset"`
	Request          string `json:"request"`
	Revision         string `json:"revision"`
	SearchRevision   string `json:"search_revision,omitempty"`
	VisualGeneration int64  `json:"visual_generation,omitzero"`
	VisualRevision   string `json:"visual_revision,omitempty"`
	Snapshot         string `json:"snapshot,omitempty"`
	IdentityRevision int64  `json:"identity_revision,omitzero"`

	// DecayDate pins the UTC decay date (time.DateOnly) a relationship
	// listing was first ranked with, so subsequent pages reuse it instead of
	// re-reading the clock (see handleRelationships). Without it, pagination
	// crossing UTC midnight would re-rank with a new decay date and silently
	// duplicate or skip rows without any cursor revision changing.
	DecayDate string `json:"decay_date,omitempty"`

	// CadenceEvaluatedAt pins Directory cadence hydration to the first
	// relationship page so status and due filters remain stable across pages.
	CadenceEvaluatedAt string `json:"cadence_evaluated_at,omitempty"`
	CadenceFingerprint string `json:"cadence_fingerprint,omitempty"`

	// Timezone and CanonicalID pin a relationship timeline cursor (see
	// handleRelationshipTimeline) to the request that produced it. Unlike
	// every other explore-style cursor, a mismatch on any field here —
	// including the request hash — maps uniformly to 409 cursor_invalidated
	// rather than a 400/409 split, per that endpoint's contract.
	Timezone    string `json:"timezone,omitempty"`
	CanonicalID int64  `json:"canonical_id,omitzero"`
}

type explorePrepared struct {
	request             ExploreHTTPRequest
	query               query.ExploreRequest
	requestHash         string
	offset              int
	searchDeletionScope string
}

func registerExploreRoutes(api huma.API) {
	registerExploreRoute[ExploreHTTPRequest, ExploreHTTPResponse](api, "explore", "/explore", "Explore canonical archive entries", withServer((*Server).handleExplore))
	registerExploreRoute[ExploreGroupsHTTPRequest, ExploreGroupsHTTPResponse](api, "exploreGroups", "/explore/groups", "Group canonical archive entries", withServer((*Server).handleExploreGroups))
	registerExploreRoute[ExplorePreflightRequest, ExplorePreflightResponse](api, "preflightExploreSelection", "/explore/preflight", "Preflight a revision-pinned analytical selection", withServer((*Server).handleExplorePreflight))
	registerExploreRoute[ExploreMatchCountsRequest, ExploreMatchCountsResponse](api, "countExploreMatches", "/explore/match-counts", "Count exact lexical matches in visible rows", withServer((*Server).handleExploreMatchCounts))
	registerExploreFilesRoute(api)
}

func registerExploreRoute[Req any, Resp any](api huma.API, operationID, path, summary string, handler http.HandlerFunc) {
	op := rawAPIV1Operation(operationID, http.MethodPost, path, summary)
	op.Tags = []string{"Exploration"}
	op.RequestBody = jsonRequestBodyFor[Req](api)
	op.Responses = jsonResponsesFor[Resp](api)
	addErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
	op.Responses[httpStatusKey(http.StatusServiceUnavailable)] = exploreUnavailableResponseFor(api)
	registerRawHumaRoute(api, op, handler)
}

func exploreUnavailableResponseFor(api huma.API) *huma.Response {
	return &huma.Response{
		Description: http.StatusText(http.StatusServiceUnavailable),
		Content: map[string]*huma.MediaType{
			applicationJSONMediaType: {Schema: &huma.Schema{AnyOf: []*huma.Schema{
				schemaFor[ExploreCacheUnavailableResponse](api),
				schemaFor[ErrorResponse](api),
			}}},
		},
	}
}

func (s *Server) handleExplore(w http.ResponseWriter, r *http.Request) {
	s.handleExploreWithScope(w, r, nil)
}

// Upgrade work changes SQLite's data version without changing unsearched page keys.
// The gate's hold time identifies one attempt; writes can resume between attempts.
func (s *Server) archiveUpgradeExploreRevision(ctx context.Context) string {
	label, since, held := s.operationGateHolder()
	if !held || label != "archive upgrade" || !s.archiveUpgradePending() {
		return ""
	}
	policyStore, ok := s.store.(interface {
		ConversationPolicyRevision(ctx context.Context) (int64, error)
	})
	if !ok {
		return ""
	}
	revision, err := policyStore.ConversationPolicyRevision(ctx)
	if err != nil {
		return ""
	}
	return "upgrade-" + since.UTC().Format(time.RFC3339Nano) + "-p" + strconv.FormatInt(revision, 10)
}

func (s *Server) handleExploreWithScope(w http.ResponseWriter, r *http.Request, scope *ExploreFilter) {
	var request ExploreHTTPRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	canonicalizeExploreRequest(&request)
	engine := s.queryEngineForContext(r.Context())
	explorer, _ := engine.(query.Explorer)
	var entries query.EntryExplorer = explorer
	reader, live := engine.(*query.LiveExploreEngine)
	upgradeRevision := s.archiveUpgradeExploreRevision(r.Context())
	if live && (request.SearchMode == exploreSearchModeSemantic || request.SearchMode == exploreSearchModeHybrid) {
		s.writeExploreUnavailable(r.Context(), w, query.CacheAbsent)
		return
	}
	var releaseSnapshot func()
	if live {
		started := time.Now()
		ctx, release, _, err := reader.BeginExploreSnapshot(r.Context())
		addExploreTiming(w, "snapshot", time.Since(started))
		if err != nil {
			s.writeExploreError(r.Context(), w, err)
			return
		}
		defer release()
		releaseSnapshot = release
		r = r.WithContext(ctx)
		entries = reader
	}
	prepared, ok := s.prepareExploreRequest(w, r, request, scope)
	if !ok {
		return
	}
	if prepared.request.Cursor != "" && (prepared.request.SearchMode == exploreSearchModeSemantic || prepared.request.SearchMode == exploreSearchModeHybrid) {
		cursor, err := s.decodeExploreCursor(prepared.request.Cursor)
		if err != nil || cursor.Snapshot == "" {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "semantic cursor is missing its candidate snapshot")
			return
		}
		prepared.request.CandidateSnapshotID = cursor.Snapshot
	}
	candidatesStarted := time.Now()
	searchSpec, snapshotID, ok := s.resolveExploreSearch(r.Context(), w, prepared.request)
	addExploreTiming(w, "candidates", time.Since(candidatesStarted))
	if !ok {
		return
	}
	if prepared.request.Cursor != "" {
		cursor, _ := s.decodeExploreCursor(prepared.request.Cursor)
		if cursor.SearchRevision != exploreResolvedSearchRevision(searchSpec) {
			writeError(w, http.StatusConflict, "search_revision_changed", "The resolved search index revision changed; restart pagination")
			return
		}
	}
	prepared.query.Search = searchSpec
	prepared.query.CollectScopeCounts = savedViewScopeCollector(w, request.Cursor, searchSpec)
	if scope != nil {
		prepared.query.SentOnly = true
		prepared.query.PersonInteractionsOnly = scope.Dimension == exploreFilterParticipant
		if err := applyIdentityScope(&prepared.query.Context, *scope); err != nil {
			writeError(w, http.StatusConflict, "identity_scope_conflict", err.Error())
			return
		}
	}
	semanticPage := searchSpec.Mode == query.SearchSemantic || searchSpec.Mode == query.SearchHybrid
	if semanticPage {
		prepared.query.Page = query.PageSpec{Limit: exploreMaxLimit}
	}
	if live && s.archiveUpgradePending() && prepared.request.Cursor == "" {
		prepared.query.Page.Limit = min(prepared.query.Page.Limit, 50)
	}
	if entries == nil {
		s.writeExploreUnavailable(r.Context(), w, query.CacheAbsent)
		return
	}
	projectionStarted := time.Now()
	result, err := entries.Explore(r.Context(), prepared.query)
	addExploreTiming(w, "projection", time.Since(projectionStarted))
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if live && searchSpec.Mode == query.SearchNone && upgradeRevision != "" && upgradeRevision == s.archiveUpgradeExploreRevision(r.Context()) {
		result.CacheRevision = upgradeRevision
	}
	if snapshotID != "" {
		s.enrichExploreSemanticRows(result.Rows, prepared.request, snapshotID)
	}
	semanticTotal := len(result.Rows)
	if semanticPage {
		start := min(prepared.offset, len(result.Rows))
		end := min(start+prepared.request.Limit, len(result.Rows))
		result.Rows = result.Rows[start:end]
	}
	if prepared.offset > 0 {
		cursor, err := s.decodeExploreCursor(prepared.request.Cursor)
		if err != nil || cursor.Revision != result.CacheRevision {
			writeError(w, http.StatusConflict, "archive_revision_changed", "Results changed; restart pagination")
			return
		}
	}
	if err := s.hydrateExploreAllDayDates(r.Context(), result.Rows); err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	identitiesStarted := time.Now()
	err = s.hydrateExploreIdentityMatches(r.Context(), result.Rows)
	addExploreTiming(w, "identities", time.Since(identitiesStarted))
	if err != nil {
		if s.writeIfContextError(w, err) {
			return
		}
		writeError(w, http.StatusServiceUnavailable, "identity_matches_unavailable", "Message identity matches could not be resolved")
		return
	}
	// An empty archive has nothing the analytical cache would add, so a
	// rebuild or cache warning would only distract from adding a first source.
	archiveEmpty := false
	if live && result.TotalCount == 0 && !s.archiveUpgradePending() {
		// A failed check keeps the warning.
		if empty, emptyErr := reader.ArchiveEmpty(r.Context()); emptyErr == nil {
			archiveEmpty = empty
		}
	}
	if releaseSnapshot != nil {
		releaseSnapshot()
	}
	response := ExploreHTTPResponse{
		Rows: result.Rows, CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID,
		SearchDeletionScope: prepared.searchDeletionScope,
	}
	if prepared.request.SearchMode == exploreSearchModeFullText {
		response.Warnings = search.LiteralORWarnings(prepared.request.Query)
	}
	if live && !archiveEmpty {
		warning := ""
		if s.archiveUpgradePending() {
			warning = "Showing saved results while the archive upgrade finishes. Grouping, person filters, semantic search, and bulk actions are unavailable during the upgrade."
			if s.archiveUpgradeFailedFunc != nil && s.archiveUpgradeFailedFunc() {
				warning = "Archive upgrade failed. The daemon will retry after one minute. Saved results may be out of date. Check the daemon log and resolve the cause."
			}
		} else if s.analyticsCacheInitializingForContext(r.Context()) {
			warning = "Showing live archive data while the analytical cache rebuilds. Grouping, person filters, semantic search, and bulk actions return when it finishes."
		} else if s.analyticsModeForContext(r.Context()) != AnalyticsModeSQL {
			warning = "Showing live archive data because the analytical cache is unavailable. Grouping, person filters, semantic search, and bulk actions need it: run msgvault build-cache --full-rebuild, then restart msgvault."
		}
		if warning != "" {
			response.Warnings = append(response.Warnings, warning)
		}
	}
	response.CandidatePoolSaturated = searchSpec.CandidatePoolSaturated
	if snapshotID != "" && s.exploreState != nil {
		if snapshot, found := s.exploreState.snapshot(snapshotID, exploreSnapshotRequestHash(prepared.request)); found {
			response.CandidatePoolSaturated = response.CandidatePoolSaturated || snapshot.PoolSaturated
		}
	}
	if (prepared.query.Search.Mode == query.SearchNone || prepared.query.Search.Mode == query.SearchFullText) && !response.CandidatePoolSaturated {
		response.TotalCount = &result.TotalCount
	}
	totalForPagination := int(result.TotalCount)
	if semanticPage {
		totalForPagination = semanticTotal
	}
	if nextOffset := prepared.offset + len(result.Rows); nextOffset < totalForPagination {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{
			Offset: nextOffset, Request: prepared.requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(searchSpec), Snapshot: snapshotID,
		})
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) hydrateExploreAllDayDates(ctx context.Context, rows []query.EntryRow) error {
	reader, ok := s.store.(interface {
		AllDayDates(ctx context.Context, ids []int64) (map[int64]string, error)
	})
	if !ok {
		return nil
	}
	var ids []int64
	for _, row := range rows {
		if row.MessageType == "calendar_event" && row.AnchorMessageID != nil {
			ids = append(ids, *row.AnchorMessageID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	dates, err := reader.AllDayDates(ctx, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		if id := rows[i].AnchorMessageID; id != nil {
			rows[i].AllDayDate = dates[*id]
		}
	}
	return nil
}

// addExploreTiming reports milliseconds in the browser's request timing panel.
// Candidate resolution includes lexical/embedding/retrieval subphases; callers
// should not add its duration to those component measurements.
func addExploreTiming(w http.ResponseWriter, name string, duration time.Duration) {
	w.Header().Add("Server-Timing", fmt.Sprintf(
		"%s;dur=%.3f", name, float64(duration)/float64(time.Millisecond),
	))
}

func (s *Server) hydrateExploreIdentityMatches(ctx context.Context, rows []query.EntryRow) error {
	messageIDs := make([]int64, 0, len(rows))
	seen := make(map[int64]struct{}, len(rows))
	for i := range rows {
		rows[i].MatchedSenderIdentities = make([]string, 0)
		rows[i].MatchedRecipientIdentities = make([]string, 0)
		if rows[i].AnchorMessageID == nil || *rows[i].AnchorMessageID < 1 {
			continue
		}
		messageID := *rows[i].AnchorMessageID
		if _, exists := seen[messageID]; exists {
			continue
		}
		seen[messageID] = struct{}{}
		messageIDs = append(messageIDs, messageID)
	}
	if len(messageIDs) == 0 {
		return nil
	}
	matcher, ok := s.store.(MessageIdentityStore)
	if !ok {
		return nil
	}
	matches, err := matcher.MatchMessageIdentitiesContext(ctx, messageIDs)
	if err != nil {
		return err
	}
	for i := range rows {
		if rows[i].AnchorMessageID == nil {
			continue
		}
		match, found := matches[*rows[i].AnchorMessageID]
		if !found {
			continue
		}
		rows[i].MatchedSenderIdentities = append(rows[i].MatchedSenderIdentities, match.Sender...)
		rows[i].MatchedRecipientIdentities = append(rows[i].MatchedRecipientIdentities, match.Recipients...)
	}
	return nil
}

func (s *Server) handleExploreGroups(w http.ResponseWriter, r *http.Request) {
	var request ExploreGroupsHTTPRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	canonicalizeExploreFilters(request.Filters)
	request.Query = strings.TrimSpace(request.Query)
	request.SearchMode = strings.ToLower(strings.TrimSpace(request.SearchMode))
	request.Presentation = strings.ToLower(strings.TrimSpace(request.Presentation))
	request.GroupKey = strings.TrimSpace(request.GroupKey)
	if err := validateExploreSearchPair(request.Query, request.SearchMode); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_search", err.Error())
		return
	}
	request.Presentation = exploreQueryPresentation(request.Presentation)
	if request.Presentation != "table" {
		writeError(w, http.StatusBadRequest, "invalid_presentation", "Grouped exploration supports presentation=table or conversations")
		return
	}
	if len(request.Grouping) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_grouping", "exactly one grouping dimension is required")
		return
	}
	dimension := ExploreGroupDimension(strings.ToLower(strings.TrimSpace(string(request.Grouping[0]))))
	if !slices.Contains(exploreGroupDimensions, dimension) {
		writeError(w, http.StatusBadRequest, "invalid_grouping", fmt.Sprintf("unknown grouping dimension %q", dimension))
		return
	}
	ctx, err := exploreContext(request.Filters)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_filter")
		return
	}
	if err := s.resolveExploreIdentityContext(r.Context(), request.Filters, &ctx); err != nil {
		s.writeExploreFilterError(w, err, "invalid_filter")
		return
	}
	searchDeletionScope := applySemanticDeletionScope(request.SearchMode, &ctx)
	if request.Limit == 0 {
		request.Limit = exploreDefaultLimit
	}
	if request.Limit < 1 || request.Limit > exploreMaxLimit {
		writeError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", exploreMaxLimit))
		return
	}
	sortSpec := query.SortSpec{Field: "count", Direction: apiSortDirectionDesc}
	if len(request.Sort) > 1 {
		writeError(w, http.StatusBadRequest, "invalid_sort", "at most one group sort is supported")
		return
	}
	if len(request.Sort) == 1 {
		sortSpec = query.SortSpec{Field: strings.ToLower(request.Sort[0].Field), Direction: strings.ToLower(request.Sort[0].Direction)}
		if !slices.Contains([]string{"key", "count", "estimated_bytes", "latest_at"}, sortSpec.Field) ||
			!slices.Contains([]string{"asc", apiSortDirectionDesc}, sortSpec.Direction) {
			writeError(w, http.StatusBadRequest, "invalid_sort", "unknown group sort field or direction")
			return
		}
	}
	request.Grouping = []ExploreGroupDimension{dimension}
	requestHash := hashCanonicalValue(request, true)
	offset, ok := s.parseExploreCursor(w, request.Cursor, requestHash)
	if !ok {
		return
	}
	searchRequest := ExploreHTTPRequest{Filters: request.Filters, Query: request.Query, SearchMode: request.SearchMode}
	canonicalizeExploreRequest(&searchRequest)
	_, searchSpec, snapshotID, ok := s.resolvePagedExploreSearch(r.Context(), w, request.Cursor, searchRequest)
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.Explorer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, query.CacheAbsent)
		return
	}
	groupingStarted := time.Now()
	result, err := analyzer.ExploreGroups(r.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{
			Context: ctx, Search: searchSpec, SentOnly: request.SentOnly,
			CollectScopeCounts: savedViewScopeCollector(w, request.Cursor, searchSpec),
		},
		Dimension: string(dimension), GroupKey: request.GroupKey, Timezone: request.Timezone, Sort: sortSpec,
		Page: query.PageSpec{Limit: request.Limit, Offset: offset},
	})
	addExploreTiming(w, "grouping", time.Since(groupingStarted))
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if request.Cursor != "" {
		cursor, _ := s.decodeExploreCursor(request.Cursor)
		if cursor.Revision != result.CacheRevision {
			writeError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
			return
		}
	}
	response := ExploreGroupsHTTPResponse{Overview: result.Overview, Rows: result.Rows, TotalCount: result.TotalCount, CacheRevision: result.CacheRevision, SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID, SearchDeletionScope: searchDeletionScope}
	if request.SearchMode == exploreSearchModeFullText {
		response.Warnings = search.LiteralORWarnings(request.Query)
	}
	if next := offset + len(result.Rows); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{
			Offset: next, Request: requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(searchSpec), Snapshot: snapshotID,
		})
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleExplorePreflight(w http.ResponseWriter, r *http.Request) {
	var request ExplorePreflightRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	selection := &request.Selection
	if selection.Mode != "explicit" && selection.Mode != "all_matching" {
		writeError(w, http.StatusBadRequest, "invalid_selection", "selection mode must be explicit or all_matching")
		return
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), selection.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_selection_predicate")
		return
	}
	if selection.CacheRevision == "" {
		writeError(w, http.StatusBadRequest, "invalid_selection", "cache_revision is required")
		return
	}
	if predicate.request.SearchMode == exploreSearchModeSemantic || predicate.request.SearchMode == exploreSearchModeHybrid {
		if selection.CandidateSnapshotID == "" {
			writeError(w, http.StatusBadRequest, "candidate_snapshot_required", "Semantic and hybrid preflight require the server-issued candidate snapshot")
			return
		}
		predicate.request.CandidateSnapshotID = selection.CandidateSnapshotID
	}
	searchSpec, _, ok := s.resolveExploreSearch(r.Context(), w, predicate.request)
	if !ok || !requireCompleteCandidatePool(w, searchSpec) {
		return
	}
	predicate.query.Search = searchSpec
	selectionRequest := query.ExploreSelectionRequest{Explore: predicate.query, ExcludedKeys: selection.Exclusions}
	if selection.Mode == "explicit" {
		if selection.RowKeys == nil {
			writeError(w, http.StatusBadRequest, "invalid_selection", "explicit selection requires row_keys")
			return
		}
		selectionRequest.IncludedKeys = selection.RowKeys
	}
	engine := s.queryEngineForContext(r.Context())
	analyzer, ok := engine.(query.Explorer)
	if !ok || s.analyticsProvisionalForContext(r.Context()) {
		s.writeExploreUnavailable(r.Context(), w, query.CacheAbsent)
		return
	}
	stats, err := analyzer.ExploreSelectionStats(r.Context(), selectionRequest)
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if selection.CacheRevision != stats.CacheRevision {
		writeError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; run preflight again")
		return
	}
	if searchSpec.Mode != query.SearchNone && !sameSearchProvenance(selection.SearchProvenance, stats.SearchProvenance) {
		writeError(w, http.StatusConflict, "search_revision_changed", "The search index revision changed; run preflight again")
		return
	}
	selectionHash := hashCanonicalValue(selection, false)
	state := s.exploreState
	if state == nil {
		state = newExploreServerState(time.Now)
		s.exploreState = state
	}
	token := state.issueOperation(selectionHash, stats.Count, stats.CacheRevision)
	unavailableActions := make([]ExploreUnavailableAction, 0, 4)
	actionTargets := make([]ExploreActionTarget, 0, 1)
	// Staging skips items it can't delete, so only the deletable ones must
	// belong to one account.
	if stats.DeletableCount == 0 {
		unavailableActions = append(unavailableActions, ExploreUnavailableAction{
			Action: "stage_deletion", Reason: "selection_contains_items_that_cannot_be_deleted_from_source",
		})
	} else if stats.MixedDeletionAccounts != "" {
		unavailableActions = append(unavailableActions, ExploreUnavailableAction{
			Action: "stage_deletion", Reason: "multi_account_selection:" + stats.MixedDeletionAccounts,
		})
	}
	if stats.FileCount == 0 {
		unavailableActions = append(unavailableActions, ExploreUnavailableAction{
			Action: "export_files", Reason: "selection_contains_no_files",
		})
	}
	if stats.Count != 1 {
		unavailableActions = append(unavailableActions, ExploreUnavailableAction{
			Action: "export", Reason: "browser_export_requires_single_message",
		})
	} else if stats.RawExportMessageID == nil {
		unavailableActions = append(unavailableActions, ExploreUnavailableAction{
			Action: "export", Reason: "selection_has_no_exportable_raw_message",
		})
	} else {
		messageID := *stats.RawExportMessageID
		raw, rawErr := engine.GetMessageRaw(r.Context(), messageID)
		if rawErr != nil {
			s.logger.Warn("raw export preflight failed", "message_id", messageID, "error", rawErr)
			unavailableActions = append(unavailableActions, ExploreUnavailableAction{
				Action: "export", Reason: "raw_message_unavailable",
			})
		} else if len(raw) == 0 {
			unavailableActions = append(unavailableActions, ExploreUnavailableAction{
				Action: "export", Reason: "selection_has_no_exportable_raw_message",
			})
		} else {
			actionTargets = append(actionTargets, ExploreActionTarget{
				Action: "export", MessageID: messageID, Filename: fmt.Sprintf("message-%d.eml", messageID),
			})
		}
	}
	unavailableActions = append(unavailableActions, ExploreUnavailableAction{
		Action: "open_in_source", Reason: "trusted_source_link_unavailable",
	})
	writeJSON(w, http.StatusOK, ExplorePreflightResponse{
		DeletableCount: stats.DeletableCount,
		Count:          stats.Count, EstimatedBytes: stats.EstimatedBytes, CacheRevision: stats.CacheRevision,
		SearchProvenance: stats.SearchProvenance, UnavailableActions: unavailableActions,
		ActionTargets:  actionTargets,
		OperationToken: token, ExpiresAt: state.now().Add(exploreOperationTokenTTL),
		SearchDeletionScope: predicate.searchDeletionScope,
	})
}

func sameSearchProvenance(left, right query.SearchProvenance) bool {
	if left.LexicalIndexRevision != right.LexicalIndexRevision {
		return false
	}
	if left.VectorGeneration == nil || right.VectorGeneration == nil {
		return left.VectorGeneration == nil && right.VectorGeneration == nil
	}
	return *left.VectorGeneration == *right.VectorGeneration
}

func (s *Server) handleExploreMatchCounts(w http.ResponseWriter, r *http.Request) {
	var request ExploreMatchCountsRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	if (request.Predicate.SearchMode != exploreSearchModeFullText && request.Predicate.SearchMode != exploreSearchModeHybrid) || request.Predicate.Query == "" {
		writeError(w, http.StatusBadRequest, "lexical_search_required", "match counts require a full_text or hybrid predicate")
		return
	}
	if len(request.RowKeys) == 0 || len(request.RowKeys) > exploreMaxLimit {
		writeError(w, http.StatusBadRequest, "invalid_row_keys", fmt.Sprintf("row_keys must contain between 1 and %d entries", exploreMaxLimit))
		return
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), request.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_match_predicate")
		return
	}
	searchSpec, _, ok := s.resolveExploreSearch(r.Context(), w, predicate.request)
	if !ok || !requireCompleteCandidatePool(w, searchSpec) {
		return
	}
	predicate.query.Search = searchSpec
	slices.Sort(request.RowKeys)
	request.RowKeys = slices.Compact(request.RowKeys)
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.Explorer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, query.CacheAbsent)
		return
	}
	state := s.exploreState
	if state == nil {
		state = newExploreServerState(time.Now)
		s.exploreState = state
	}
	revisionProbe, err := analyzer.ExploreSelectionStats(r.Context(), query.ExploreSelectionRequest{
		Explore: predicate.query, IncludedKeys: []string{},
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	cacheRequest := predicate.request
	cacheRequest.Query = ""
	canonicalQueryHash := exploreCanonicalQueryHash(predicate.request.Query, predicate.request.SearchMode)
	cacheKey := canonicalExploreHash(cacheRequest) + "|" + canonicalQueryHash + "|" + revisionProbe.CacheRevision + "|" + searchSpec.LexicalIndexRevision + "|" + hashCanonicalValue(request.RowKeys, false)
	if cached, found := state.getMatchCounts(cacheKey); found {
		counts := make([]ExploreRowMatchCount, len(request.RowKeys))
		for i, key := range request.RowKeys {
			counts[i] = ExploreRowMatchCount{RowKey: key, Count: cached[key]}
		}
		writeJSON(w, http.StatusOK, ExploreMatchCountsResponse{Counts: counts, CacheRevision: revisionProbe.CacheRevision, LexicalRevision: searchSpec.LexicalIndexRevision, CanonicalQueryHash: canonicalQueryHash})
		return
	}
	matchRequest := predicate.query
	if searchSpec.Mode == query.SearchHybrid {
		matchRequest.Search.Mode = query.SearchFullText
		matchRequest.Search.CandidateMessageIDs = searchSpec.LexicalCandidateMessageIDs
		matchRequest.Search.LexicalCandidateMessageIDs = nil
		matchRequest.Search.VectorGeneration = nil
	}
	result, err := analyzer.ExploreMatchCounts(r.Context(), query.ExploreMatchCountsRequest{
		Explore: matchRequest, RowKeys: request.RowKeys,
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	state.putMatchCounts(cacheKey, result.Counts)
	counts := make([]ExploreRowMatchCount, len(request.RowKeys))
	for i, key := range request.RowKeys {
		counts[i] = ExploreRowMatchCount{RowKey: key, Count: result.Counts[key]}
	}
	writeJSON(w, http.StatusOK, ExploreMatchCountsResponse{
		Counts: counts, CacheRevision: result.CacheRevision,
		LexicalRevision: result.SearchProvenance.LexicalIndexRevision, CanonicalQueryHash: canonicalQueryHash,
	})
}

func exploreCanonicalQueryHash(queryText, mode string) string {
	parsed := search.ParseWithOR(queryText, mode == exploreSearchModeFullText)
	if parsed.Err() != nil {
		return ""
	}
	return hashCanonicalValue(canonicalParsedExploreQuery(parsed), false)
}

func exploreQueryPresentation(presentation string) string {
	if presentation == "" || presentation == "conversations" {
		return "table"
	}
	return presentation
}

func (s *Server) prepareExploreRequest(w http.ResponseWriter, r *http.Request, request ExploreHTTPRequest, scope *ExploreFilter) (explorePrepared, bool) {
	if request.Limit == 0 {
		request.Limit = exploreDefaultLimit
	}
	if request.Limit < 1 || request.Limit > exploreEntryMaxLimit {
		writeError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", exploreEntryMaxLimit))
		return explorePrepared{}, false
	}
	if err := validateExploreSearchPair(request.Query, request.SearchMode); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_search", err.Error())
		return explorePrepared{}, false
	}
	if len(request.Grouping) != 0 {
		writeError(w, http.StatusBadRequest, "invalid_grouping", "Grouping is available through /api/v1/explore/groups")
		return explorePrepared{}, false
	}
	request.Presentation = exploreQueryPresentation(request.Presentation)
	if request.Presentation != "table" {
		writeError(w, http.StatusBadRequest, "invalid_presentation", "Entry exploration supports presentation=table or conversations")
		return explorePrepared{}, false
	}
	if err := validateExploreEntrySort(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_sort", err.Error())
		return explorePrepared{}, false
	}
	ctx, err := request.exploreContext()
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_filter")
		return explorePrepared{}, false
	}
	if err := s.resolveExploreIdentityContext(r.Context(), request.Filters, &ctx); err != nil {
		s.writeExploreFilterError(w, err, "identity_filter_unavailable")
		return explorePrepared{}, false
	}
	searchDeletionScope := applySemanticDeletionScope(request.SearchMode, &ctx)
	requestHash := canonicalScopedExploreHash(request, scope)
	offset := 0
	if request.Cursor != "" {
		cursor, err := s.decodeExploreCursor(request.Cursor)
		if err != nil || cursor.Offset < 0 || cursor.Request != requestHash {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor does not match the canonical request")
			return explorePrepared{}, false
		}
		offset = cursor.Offset
	}
	return explorePrepared{
		request: request, requestHash: requestHash, offset: offset,
		searchDeletionScope: searchDeletionScope,
		query: query.ExploreRequest{
			Context: ctx, Presentation: query.PresentationTable,
			Sort: []query.SortSpec{{Field: "sent_at", Direction: request.Sort[0].Direction}},
			Page: query.PageSpec{Limit: request.Limit, Offset: offset},
		},
	}, true
}

func (s *Server) resolveExploreIdentityContext(
	ctx context.Context,
	filters []ExploreFilter,
	result *query.Context,
) error {
	if result.Identity == nil {
		return nil
	}
	identity, err := parseExploreIdentityFilter(filters)
	if err != nil {
		return err
	}
	resolver, ok := s.store.(MessageIdentityStore)
	if !ok {
		return errExploreIdentityFilterUnavailable
	}
	resolved, err := resolver.ResolveAccountIdentityContext(ctx, identity.sourceID, identity.identifier)
	if errors.Is(err, store.ErrAccountIdentityNotFound) {
		return fmt.Errorf("%w: identity is not confirmed for the selected source", errInvalidExploreIdentityFilter)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return errExploreIdentityFilterUnavailable
	}
	if resolved.SourceID != identity.sourceID {
		return fmt.Errorf("%w: identity does not match the selected source", errInvalidExploreIdentityFilter)
	}
	// An email-shaped identity carries its stored address into the predicate
	// for envelope-first matching, and stays matchable even with zero
	// resolved participants: the address may survive only in
	// message_recipients.envelope_address, the raw header snapshot, after a
	// participant merge. Identifier types without an envelope surface keep
	// the match-none short-circuit when no participant carries them.
	emailIdentifier := ""
	if resolved.IdentifierIsEmail {
		emailIdentifier = resolved.Identifier
	}
	result.Identity = &query.IdentityPredicate{
		SourceID:        resolved.SourceID,
		ParticipantIDs:  slices.Clone(resolved.ParticipantIDs),
		EmailIdentifier: emailIdentifier,
		MatchNone:       len(resolved.ParticipantIDs) == 0 && !resolved.IdentifierIsEmail,
		Direction:       identity.direction,
	}
	return nil
}

func (s *Server) writeExploreFilterError(w http.ResponseWriter, err error, fallbackCode string) {
	if errors.Is(err, errInvalidExploreIdentityFilter) {
		writeError(w, http.StatusBadRequest, "invalid_identity_filter", "identity filter is malformed, unconfirmed, or does not match the selected source")
		return
	}
	if errors.Is(err, errExploreIdentityFilterUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "identity_filter_unavailable", "The identity filter could not be resolved")
		return
	}
	if s.writeIfContextError(w, err) {
		return
	}
	writeError(w, http.StatusBadRequest, fallbackCode, err.Error())
}

func canonicalScopedExploreHash(request ExploreHTTPRequest, scope *ExploreFilter) string {
	request.Limit = 0
	if scope == nil {
		return canonicalExploreHash(request)
	}
	request.Cursor = ""
	return hashCanonicalValue(struct {
		Request ExploreHTTPRequest `json:"request"`
		Scope   ExploreFilter      `json:"identity_scope"`
	}{Request: request, Scope: *scope}, false)
}

// applyIdentityScope pins an identity-scoped endpoint's person or domain onto
// the base predicate. Identity filters are conjunctive (see exploreContext):
// when the base predicate already carries a participant or domain group, the
// endpoint's scope is appended as an additional AND group rather than
// replacing or narrowing it, so e.g. a context filtered to domain A can open
// domain B's timeline or files and see the entries they share (A∩B). A scope
// group the predicate already carries is not duplicated.
func applyIdentityScope(context *query.Context, scope ExploreFilter) error {
	switch scope.Dimension {
	case exploreFilterParticipant:
		// One or more IDs: identity-scoped endpoints pass every member of
		// the requested participant's cluster so alias-owned activity is in
		// scope.
		if len(scope.Values) == 0 {
			return errors.New("participant identity scope requires at least one exact ID")
		}
		ids := make([]int64, len(scope.Values))
		for i, value := range scope.Values {
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil || id < 1 {
				return errors.New("participant identity scope requires positive integer IDs")
			}
			ids[i] = id
		}
		if len(context.ParticipantIDs) == 0 {
			context.ParticipantIDs = ids
			return nil
		}
		duplicate := sameIDSet(context.ParticipantIDs, ids) ||
			slices.ContainsFunc(context.AdditionalParticipantGroups, func(group []int64) bool {
				return sameIDSet(group, ids)
			})
		if !duplicate {
			context.AdditionalParticipantGroups = append(context.AdditionalParticipantGroups, ids)
		}
	case exploreFilterDomain:
		if len(scope.Values) != 1 {
			return errors.New("domain identity scope requires one exact domain")
		}
		domain := strings.ToLower(strings.TrimSpace(scope.Values[0]))
		if domain == "" {
			return errors.New("domain identity scope requires an exact domain")
		}
		if len(context.Domains) == 0 {
			context.Domains = []string{domain}
			return nil
		}
		group := []string{domain}
		duplicate := sameDomainSet(context.Domains, group) ||
			slices.ContainsFunc(context.AdditionalDomainGroups, func(candidate []string) bool {
				return sameDomainSet(candidate, group)
			})
		if !duplicate {
			context.AdditionalDomainGroups = append(context.AdditionalDomainGroups, group)
		}
	default:
		return fmt.Errorf("unsupported identity scope %q", scope.Dimension)
	}
	return nil
}

// sameIDSet reports whether a and b contain the same IDs regardless of order.
func sameIDSet(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	as, bs := slices.Clone(a), slices.Clone(b)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}

// sameDomainSet reports whether a and b contain the same domains regardless of
// order, case, and surrounding whitespace (the query engine compares domains
// case-insensitively).
func sameDomainSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	normalize := func(values []string) []string {
		result := make([]string, len(values))
		for i, value := range values {
			result[i] = strings.ToLower(strings.TrimSpace(value))
		}
		slices.Sort(result)
		return result
	}
	return slices.Equal(normalize(a), normalize(b))
}

func (r ExploreHTTPRequest) exploreContext() (query.Context, error) {
	c, err := exploreContext(r.Filters)
	c.Timezone = r.Timezone
	return c, err
}

// exploreContext parses the filter list into a query.Context. Repeated
// "participant" or "domain" filters are conjunctive (AND): each additional
// occurrence narrows the entries to those also involving that group, on top
// of the primary group carried in ParticipantIDs/Domains. Every other
// dimension is single-valued per request and rejects a repeat.
func exploreContext(filters []ExploreFilter) (query.Context, error) {
	var result query.Context
	identity, err := parseExploreIdentityFilter(filters)
	if err != nil {
		return result, err
	}
	seen := map[string]struct{}{}
	for _, filter := range filters {
		conjunctive := filter.Dimension == exploreFilterParticipant || filter.Dimension == exploreFilterDomain ||
			filter.Dimension == exploreFilterMailingList
		if !conjunctive {
			if _, ok := seen[filter.Dimension]; ok {
				return result, fmt.Errorf("filter dimension %q may appear only once", filter.Dimension)
			}
			seen[filter.Dimension] = struct{}{}
		}
		if len(filter.Values) == 0 {
			return result, fmt.Errorf("filter dimension %q requires at least one value", filter.Dimension)
		}
		switch filter.Dimension {
		case explorecatalog.FilterInboxState, explorecatalog.FilterReadState:
			if err := explorecatalog.ValidateMailboxStates(filter.Dimension, filter.Values); err != nil {
				return result, err
			}
			if filter.Dimension == explorecatalog.FilterInboxState {
				result.InboxStates = append([]string(nil), filter.Values...)
			} else {
				result.ReadStates = append([]string(nil), filter.Values...)
			}
		case exploreFilterAccount:
			if len(filter.Values) != 1 {
				return result, errors.New("account filter requires one virtual account key or email address")
			}
			scope, err := exploreAccountScope(filter.Values[0])
			if err != nil {
				return result, err
			}
			result.AccountScopes = append(result.AccountScopes, scope)
		case explorecatalog.FilterConversationScope:
			result.ConversationScope, err = explorecatalog.ParseConversationScope(filter.Values)
			if err != nil {
				return result, err
			}
		case exploreFilterSource:
			ids := make([]int64, len(filter.Values))
			for i, value := range filter.Values {
				id, _, _, err := store.ParseAccountFilterValue(exploreFilterSource, value)
				if err != nil {
					return result, err
				}
				ids[i] = id
			}
			result.SourceIDs = ids
		case exploreFilterParticipant:
			ids := make([]int64, len(filter.Values))
			for i, value := range filter.Values {
				id, err := strconv.ParseInt(value, 10, 64)
				if err != nil || id < 1 {
					return result, fmt.Errorf("filter dimension %q requires positive integer IDs", filter.Dimension)
				}
				ids[i] = id
			}
			if len(result.ParticipantIDs) == 0 {
				result.ParticipantIDs = ids
			} else {
				result.AdditionalParticipantGroups = append(result.AdditionalParticipantGroups, ids)
			}
		case exploreFilterDomain:
			domains := append([]string(nil), filter.Values...)
			if len(result.Domains) == 0 {
				result.Domains = domains
			} else {
				result.AdditionalDomainGroups = append(result.AdditionalDomainGroups, domains)
			}
		case exploreFilterMessageType:
			result.MessageTypes = append([]string(nil), filter.Values...)
		case exploreFilterKind:
			for _, value := range filter.Values {
				kind := query.EntryKind(strings.ToLower(value))
				switch kind {
				case query.EntryEmail, query.EntryConversation, query.EntryEvent, query.EntryMeeting, query.EntryItem:
					result.Kinds = append(result.Kinds, kind)
				default:
					return result, fmt.Errorf("unknown entry kind %q", value)
				}
			}
		case exploreFilterMailingList:
			values := append([]string(nil), filter.Values...)
			if len(result.MailingLists) == 0 {
				result.MailingLists = values
			} else {
				result.AdditionalMailingListGroups = append(result.AdditionalMailingListGroups, values)
			}
		case exploreFilterAfter, exploreFilterBefore:
			if len(filter.Values) != 1 {
				return result, fmt.Errorf("filter dimension %q requires exactly one timestamp", filter.Dimension)
			}
			value, err := time.Parse(time.RFC3339, filter.Values[0])
			if err != nil {
				return result, fmt.Errorf("filter dimension %q requires an RFC3339 timestamp", filter.Dimension)
			}
			if filter.Dimension == exploreFilterAfter {
				result.After = &value
			} else {
				result.Before = &value
			}
		case exploreFilterDeletion:
			if len(filter.Values) != 1 {
				return result, fmt.Errorf("filter dimension %q requires exactly one value", exploreFilterDeletion)
			}
			result.Deletion = query.DeletionFilter(filter.Values[0])
			if result.Deletion != query.DeletionActive && result.Deletion != query.DeletionDeleted && result.Deletion != query.DeletionAny {
				return result, fmt.Errorf("filter dimension %q accepts active or deleted", exploreFilterDeletion)
			}
		case exploreFilterIdentity:
			result.Identity = &query.IdentityPredicate{
				SourceID:  identity.sourceID,
				Direction: identity.direction,
			}
		default:
			return result, fmt.Errorf("unknown filter dimension %q", filter.Dimension)
		}
	}
	return result, nil
}

func parseExploreIdentityFilter(filters []ExploreFilter) (exploreIdentityFilter, error) {
	var (
		identityFilters []ExploreFilter
		sourceFilters   []ExploreFilter
	)
	for _, filter := range filters {
		switch filter.Dimension {
		case exploreFilterIdentity:
			identityFilters = append(identityFilters, filter)
		case exploreFilterSource:
			sourceFilters = append(sourceFilters, filter)
		}
	}
	if len(identityFilters) == 0 {
		return exploreIdentityFilter{}, nil
	}
	invalid := func(message string) (exploreIdentityFilter, error) {
		return exploreIdentityFilter{}, fmt.Errorf("%w: %s", errInvalidExploreIdentityFilter, message)
	}
	if len(identityFilters) != 1 {
		return invalid("exactly one identity filter is required")
	}
	if len(sourceFilters) != 1 || len(sourceFilters[0].Values) != 1 {
		return invalid("identity filter requires exactly one matching source filter")
	}
	identityValues := identityFilters[0].Values
	if len(identityValues) != 3 {
		return invalid("identity filter requires source ID, identifier, and direction")
	}
	identitySourceID, err := strconv.ParseInt(identityValues[0], 10, 64)
	if err != nil || identitySourceID < 1 {
		return invalid("identity filter requires a positive source ID")
	}
	selectedSourceID, err := strconv.ParseInt(sourceFilters[0].Values[0], 10, 64)
	if err != nil || selectedSourceID < 1 || selectedSourceID != identitySourceID {
		return invalid("identity filter requires exactly one matching source filter")
	}
	if identityValues[1] == "" {
		return invalid("identity filter requires a non-empty identifier")
	}
	direction := query.IdentityDirection(identityValues[2])
	if direction == "" {
		direction = query.IdentityDirectionAny
	}
	if direction != query.IdentityDirectionAny &&
		direction != query.IdentityDirectionSender &&
		direction != query.IdentityDirectionRecipient {
		return invalid("identity filter direction must be any, sender, or recipient")
	}
	return exploreIdentityFilter{
		sourceID:   identitySourceID,
		identifier: identityValues[1],
		direction:  direction,
	}, nil
}

// exploreSearchDefinitionError is a search rule violation that depends only
// on the request, so it carries the error code the Explore endpoints report.
type exploreSearchDefinitionError struct {
	code    string
	message string
}

func (e *exploreSearchDefinitionError) Error() string { return e.message }

// errExploreIncludeColdUnsupported refuses include:cold in every Explore mode.
// Explore reads analytical views that hold Full conversations only, so Cold
// candidates could never appear in its results; they would only consume the
// candidate cap.
var errExploreIncludeColdUnsupported = &exploreSearchDefinitionError{
	code:    "include_cold_unsupported",
	message: "include:cold is not available in Explore, which covers full conversations only; use message search to find cold text",
}

// validateExploreSearchDefinition applies the search rules that depend only on
// the request and not on the daemon's environment: query syntax, and for the
// semantic and hybrid modes an active-only deletion scope and free text to
// embed. The resolvers call it at run time; Saved View writes call it at save
// time so a definition that can never search is refused before it is stored.
// Index readiness and vector configuration stay with the resolvers.
func validateExploreSearchDefinition(
	request ExploreHTTPRequest, context query.Context,
) (*search.Query, *exploreSearchDefinitionError) {
	if request.SearchMode == "" {
		return nil, nil
	}
	parsed := search.ParseWithOR(request.Query, request.SearchMode == exploreSearchModeFullText)
	if err := parsed.Err(); err != nil {
		return nil, &exploreSearchDefinitionError{code: "invalid_query", message: err.Error()}
	}
	if parsed.IncludeCold {
		return nil, errExploreIncludeColdUnsupported
	}
	if request.SearchMode == exploreSearchModeFullText {
		return parsed, nil
	}
	if context.Deletion == query.DeletionDeleted {
		return nil, &exploreSearchDefinitionError{
			code:    "semantic_deletion_unsupported",
			message: "Semantic and hybrid search cover active messages only; remove the deletion:deleted filter to search",
		}
	}
	if strings.Join(parsed.TextTerms, " ") == "" {
		return nil, &exploreSearchDefinitionError{
			code: "missing_free_text", message: "Semantic and hybrid exploration require free text",
		}
	}
	return parsed, nil
}

func validateExploreSearchPair(queryText, mode string) error {
	if (queryText == "") != (mode == "") {
		return errors.New("query and search_mode must be provided together")
	}
	if mode != "" && !slices.Contains([]string{exploreSearchModeFullText, exploreSearchModeSemantic, exploreSearchModeHybrid}, mode) {
		return errors.New("search_mode must be full_text, semantic, or hybrid")
	}
	return nil
}

func canonicalizeExploreRequest(request *ExploreHTTPRequest) {
	canonicalizeExploreFilters(request.Filters)
	request.Query = strings.TrimSpace(request.Query)
	request.SearchMode = strings.ToLower(strings.TrimSpace(request.SearchMode))
	request.Presentation = strings.ToLower(strings.TrimSpace(request.Presentation))
	for i := range request.Grouping {
		request.Grouping[i] = ExploreGroupDimension(strings.ToLower(strings.TrimSpace(string(request.Grouping[i]))))
	}
	for i := range request.Sort {
		request.Sort[i].Field = strings.ToLower(strings.TrimSpace(request.Sort[i].Field))
		request.Sort[i].Direction = strings.ToLower(strings.TrimSpace(request.Sort[i].Direction))
	}
}

func canonicalizeExploreFilters(filters []ExploreFilter) {
	for i := range filters {
		filters[i].Dimension = strings.ToLower(strings.TrimSpace(filters[i].Dimension))
		for j := range filters[i].Values {
			filters[i].Values[j] = strings.TrimSpace(filters[i].Values[j])
		}
		if filters[i].Dimension == exploreFilterIdentity {
			if len(filters[i].Values) == 3 {
				direction := strings.ToLower(filters[i].Values[2])
				if direction == "" {
					direction = string(query.IdentityDirectionAny)
				}
				filters[i].Values[2] = direction
			}
			continue
		}
		slices.Sort(filters[i].Values)
		filters[i].Values = slices.Compact(filters[i].Values)
	}
	slices.SortFunc(filters, func(a, b ExploreFilter) int { return strings.Compare(a.Dimension, b.Dimension) })
}

func canonicalExploreHash(request ExploreHTTPRequest) string {
	request.Cursor = ""
	data, err := json.Marshal(request, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("marshal canonical explore request: %v", err))
	}
	return fmt.Sprintf("explore-%x", sha256.Sum256(data))
}

func hashCanonicalValue(value any, clearCursor bool) string {
	if clearCursor {
		switch request := value.(type) {
		case ExploreGroupsHTTPRequest:
			request.Cursor = ""
			value = request
		case ExploreHTTPRequest:
			request.Cursor = ""
			value = request
		}
	}
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("marshal canonical explore value: %v", err))
	}
	return fmt.Sprintf("explore-%x", sha256.Sum256(data))
}

func exploreResolvedSearchRevision(spec query.SearchSpec) string {
	if spec.LexicalIndexRevision != "" {
		return spec.LexicalIndexRevision
	}
	if spec.VectorGeneration != nil {
		return fmt.Sprintf("vector:%d", *spec.VectorGeneration)
	}
	return ""
}

func (s *Server) parseExploreCursor(w http.ResponseWriter, encoded, requestHash string) (int, bool) {
	if encoded == "" {
		return 0, true
	}
	cursor, err := s.decodeExploreCursor(encoded)
	if err != nil || cursor.Offset < 0 || cursor.Request != requestHash {
		writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor does not match the canonical request")
		return 0, false
	}
	return cursor.Offset, true
}

func prepareExplorePredicate(request ExploreHTTPRequest) (explorePrepared, error) {
	request.Filters = slices.Clone(request.Filters)
	for i := range request.Filters {
		request.Filters[i].Values = slices.Clone(request.Filters[i].Values)
	}
	request.Grouping = slices.Clone(request.Grouping)
	request.Sort = slices.Clone(request.Sort)
	canonicalizeExploreRequest(&request)
	if err := validateExploreSearchPair(request.Query, request.SearchMode); err != nil {
		return explorePrepared{}, err
	}
	if request.Cursor != "" {
		return explorePrepared{}, errors.New("selection predicates must not contain a cursor")
	}
	for _, dimension := range request.Grouping {
		if !slices.Contains(exploreGroupDimensions, dimension) {
			return explorePrepared{}, fmt.Errorf("unknown grouping dimension %q", dimension)
		}
	}
	if request.Presentation == "" {
		request.Presentation = "table"
	}
	if !explorecatalog.IsPresentation(request.Presentation) {
		return explorePrepared{}, fmt.Errorf("unknown presentation %q", request.Presentation)
	}
	if err := validateExploreEntrySort(&request); err != nil {
		return explorePrepared{}, err
	}
	ctx, err := request.exploreContext()
	if err != nil {
		return explorePrepared{}, err
	}
	searchDeletionScope := applySemanticDeletionScope(request.SearchMode, &ctx)
	return explorePrepared{
		request: request, requestHash: canonicalExploreHash(request),
		searchDeletionScope: searchDeletionScope,
		query:               query.ExploreRequest{Context: ctx},
	}, nil
}

func (s *Server) prepareResolvedExplorePredicate(
	ctx context.Context,
	request ExploreHTTPRequest,
) (explorePrepared, error) {
	prepared, err := prepareExplorePredicate(request)
	if err != nil {
		return explorePrepared{}, err
	}
	if err := s.resolveExploreIdentityContext(ctx, prepared.request.Filters, &prepared.query.Context); err != nil {
		return explorePrepared{}, err
	}
	return prepared, nil
}

// resolvePagedExploreSearch resolves a paginated request's search, pinning a
// semantic cursor's candidate snapshot and rejecting a changed search revision.
func (s *Server) resolvePagedExploreSearch(
	ctx context.Context, w http.ResponseWriter, rawCursor string, request ExploreHTTPRequest,
) (exploreCursor, query.SearchSpec, string, bool) {
	var cursor exploreCursor
	if rawCursor != "" {
		cursor, _ = s.decodeExploreCursor(rawCursor)
		if request.SearchMode == exploreSearchModeSemantic || request.SearchMode == exploreSearchModeHybrid {
			if cursor.Snapshot == "" {
				writeError(w, http.StatusBadRequest, "invalid_cursor", "semantic cursor is missing its candidate snapshot")
				return exploreCursor{}, query.SearchSpec{}, "", false
			}
			request.CandidateSnapshotID = cursor.Snapshot
		}
	}
	searchSpec, snapshotID, ok := s.resolveExploreSearch(ctx, w, request)
	if !ok || !requireCompleteCandidatePool(w, searchSpec) {
		return exploreCursor{}, query.SearchSpec{}, "", false
	}
	if rawCursor != "" && cursor.SearchRevision != exploreResolvedSearchRevision(searchSpec) {
		writeError(w, http.StatusConflict, "search_revision_changed", "The resolved search index revision changed; restart pagination")
		return exploreCursor{}, query.SearchSpec{}, "", false
	}
	return cursor, searchSpec, snapshotID, true
}

func (s *Server) resolveExploreSearch(ctx context.Context, w http.ResponseWriter, request ExploreHTTPRequest) (query.SearchSpec, string, bool) {
	return s.resolveExploreSearchWith(ctx, w, request, false)
}

// resolveExploreSearchWith resolves a request's search. With requireIndex, a
// text search fails when the full-text index cannot answer it, instead of
// matching subjects and snippets only.
func (s *Server) resolveExploreSearchWith(
	ctx context.Context, w http.ResponseWriter, request ExploreHTTPRequest, requireIndex bool,
) (query.SearchSpec, string, bool) {
	if request.SearchMode == "" {
		return query.SearchSpec{}, "", true
	}
	// Refuse before vector preflight and cached snapshots answer instead.
	if search.Parse(request.Query).IncludeCold {
		writeError(w, http.StatusBadRequest, errExploreIncludeColdUnsupported.code, errExploreIncludeColdUnsupported.message)
		return query.SearchSpec{}, "", false
	}
	if request.SearchMode == exploreSearchModeSemantic || request.SearchMode == exploreSearchModeHybrid {
		return s.resolveExploreVectorSearch(ctx, w, request, requireIndex)
	}
	if request.SearchMode != exploreSearchModeFullText {
		writeError(w, http.StatusBadRequest, "invalid_search_mode", "search_mode must be full_text, semantic, or hybrid")
		return query.SearchSpec{}, "", false
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "lexical_index_unavailable", "The full-text index is unavailable")
		return query.SearchSpec{}, "", false
	}
	filters, err := request.exploreContext()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return query.SearchSpec{}, "", false
	}
	parsed, failure := validateExploreSearchDefinition(request, filters)
	if failure != nil {
		writeError(w, http.StatusBadRequest, failure.code, failure.message)
		return query.SearchSpec{}, "", false
	}
	// Candidate resolution must cover the same population the analytical
	// deletion filter selects: with the historical hard-coded active-only
	// scope, deletion:deleted full-text searches always intersected to
	// empty and unrestricted searches silently omitted source-deleted
	// messages the FTS index does contain.
	parsed.DeletionScope = lexicalDeletionScope(filters.Deletion)
	matchable := applyLexicalFilterPushdown(parsed, filters)
	candidateCap := s.lexicalCandidateCap
	if candidateCap <= 0 {
		candidateCap = query.MaxExploreCandidateMessageIDs
	}
	ids := make([]int64, 0)
	var reportedTotal int64
	if matchable {
		started := time.Now()
		searchIDs := s.store.SearchMessageIDsQueryContext
		if requireIndex && parsed.HasAnyTextTerms() {
			searchIDs = s.store.SearchMessageIDsFTSContext
		}
		ids, reportedTotal, err = searchIDs(ctx, parsed, candidateCap)
		addExploreTiming(w, "lexical", time.Since(started))
		if err != nil {
			if s.writeIfContextError(w, err) {
				return query.SearchSpec{}, "", false
			}
			writeError(w, http.StatusServiceUnavailable, "lexical_index_unavailable", "The full-text index could not resolve candidates")
			return query.SearchSpec{}, "", false
		}
	}
	slices.Sort(ids)
	saturated := reportedTotal > int64(len(ids))
	revision := "fts5:" + hashCanonicalValue(struct {
		ParsedQuery string  `json:"parsed_query"`
		IDs         []int64 `json:"ids"`
		Total       int64   `json:"total"`
		Saturated   bool    `json:"saturated"`
	}{ParsedQuery: canonicalParsedExploreQuery(parsed), IDs: ids, Total: reportedTotal, Saturated: saturated}, false)
	return query.SearchSpec{
		Mode: query.SearchFullText, Query: request.Query, CandidateMessageIDs: ids,
		LexicalIndexRevision: revision, CandidatePoolSaturated: saturated,
	}, "", true
}

// applyLexicalFilterPushdown intersects supported filters with query operators
// before the lexical and vector candidate caps. All filters still apply in
// the analytical query. An empty intersection lets us skip the index.
func applyLexicalFilterPushdown(parsed *search.Query, filters query.Context) bool {
	parsed.AccountScopes = append(parsed.AccountScopes, search.CloneAccountScopes(filters.AccountScopes)...)
	if len(filters.SourceIDs) > 0 {
		if len(parsed.AccountIDs) == 0 {
			parsed.AccountIDs = slices.Clone(filters.SourceIDs)
		} else {
			parsed.AccountIDs = slices.DeleteFunc(slices.Clone(parsed.AccountIDs), func(id int64) bool {
				return !slices.Contains(filters.SourceIDs, id)
			})
			if len(parsed.AccountIDs) == 0 {
				return false
			}
		}
	}
	parsed.ConversationScope = filters.ConversationScope
	if len(filters.MessageTypes) > 0 {
		// The parser lowercases message_type: values and stored types are
		// lowercase, so lowercased filter values intersect exactly.
		types := make([]string, 0, len(filters.MessageTypes))
		for _, messageType := range filters.MessageTypes {
			types = append(types, strings.ToLower(messageType))
		}
		types, noMatches := search.IntersectValues(parsed.MessageTypes, types)
		if noMatches {
			return false
		}
		parsed.MessageTypes = types
	}
	appendListGroup := func(values []string) {
		if len(values) > 0 {
			parsed.ListIDExactGroups = append(parsed.ListIDExactGroups, slices.Clone(values))
		}
	}
	appendListGroup(filters.MailingLists)
	for _, group := range filters.AdditionalMailingListGroups {
		appendListGroup(group)
	}
	applyLexicalDateBounds(parsed, filters)
	return true
}

// Search stores all-day dates at UTC midnight, so in other zones the date range
// widens to keep them. The exact range still applies to everything else.
func applyLexicalDateBounds(parsed *search.Query, filters query.Context) {
	if filters.Timezone != "" && filters.Timezone != "UTC" {
		parsed.TimedAfterDate, parsed.TimedBeforeDate = filters.After, filters.Before
		includeAllDaySearchDates(&filters)
	}
	if filters.After != nil && (parsed.AfterDate == nil || filters.After.After(*parsed.AfterDate)) {
		bound := *filters.After
		parsed.AfterDate = &bound
	}
	if filters.Before != nil && (parsed.BeforeDate == nil || filters.Before.Before(*parsed.BeforeDate)) {
		bound := *filters.Before
		parsed.BeforeDate = &bound
	}
}

// Search stores all-day dates at UTC midnight. Extend the interval only
// enough to include those dates before search limits the candidate count.
func includeAllDaySearchDates(filters *query.Context) {
	loc, err := time.LoadLocation(filters.Timezone)
	if err != nil {
		return
	}
	midnight := func(t time.Time) time.Time {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	if filters.After != nil {
		if start := midnight(*filters.After); start.Before(*filters.After) {
			filters.After = &start
		}
	}
	if filters.Before != nil {
		// The upper bound is exclusive and search uses whole seconds.
		end := midnight(filters.Before.Add(-time.Nanosecond)).Add(time.Second)
		if end.After(*filters.Before) {
			filters.Before = &end
		}
	}
}

func requireCompleteCandidatePool(w http.ResponseWriter, spec query.SearchSpec) bool {
	if !spec.CandidatePoolSaturated {
		return true
	}
	writeError(w, http.StatusConflict, "candidate_pool_saturated", "The search matched more items than the bounded analytical candidate pool; narrow the query before requesting exact aggregates or actions")
	return false
}

func (s *Server) resolveExploreVectorSearch(
	ctx context.Context, w http.ResponseWriter, request ExploreHTTPRequest, requireIndex bool,
) (query.SearchSpec, string, bool) {
	indexIntact := s.watchSearchIndex()
	// Gate BEFORE the snapshot branch: a cached candidate snapshot would
	// otherwise keep serving a wrongly-scoped index after scope drift
	// without touching any fingerprint check at all.
	if !s.vectorSearchPreflight(ctx, w) {
		return query.SearchSpec{}, "", false
	}
	requestHash := exploreSnapshotRequestHash(request)
	state := s.exploreState
	if state == nil {
		state = newExploreServerState(time.Now)
		s.exploreState = state
	}
	if request.CandidateSnapshotID != "" {
		snapshot, ok := state.snapshot(request.CandidateSnapshotID, requestHash)
		if !ok {
			writeError(w, http.StatusConflict, "candidate_snapshot_expired", "The semantic candidate snapshot is missing, expired, or belongs to another predicate")
			return query.SearchSpec{}, "", false
		}
		if requireIndex && !snapshot.IndexComplete {
			writeError(w, http.StatusConflict, "candidate_snapshot_expired", "The search ran before the full-text index was complete, so excluded words may have been missed; run the search again")
			return query.SearchSpec{}, "", false
		}
		// A snapshot pins the generation its candidates were drawn from, so
		// reusing it must re-run the same active-generation check the
		// issuing path runs: a one-off scoped rebuild (or any full rebuild)
		// can activate a NEW generation without changing the configured
		// scope, leaving the daemon "ready" while the snapshot's generation
		// is retired — on pgvector its embeddings are already deleted.
		// Fresh searches would get index_stale; a cached snapshot must not
		// slip past that. A same-fingerprint swap invalidates the snapshot
		// too (its candidates reference the retired generation), so the
		// snapshot must belong to the CURRENT active generation.
		_, backend, cfg := s.vectorComponents()
		if backend == nil {
			writeError(w, http.StatusServiceUnavailable, "vector_not_enabled", "Vector search is not configured")
			return query.SearchSpec{}, "", false
		}
		expectedFingerprint := ""
		if cfg.Enabled {
			expectedFingerprint = cfg.GenerationFingerprint()
		}
		active, err := vector.ResolveActiveForFingerprint(ctx, backend, expectedFingerprint)
		if err != nil {
			s.writeExploreVectorError(ctx, w, err)
			return query.SearchSpec{}, "", false
		}
		if int64(active.ID) != snapshot.Generation {
			writeError(w, http.StatusConflict, "candidate_snapshot_expired", "The semantic candidate snapshot belongs to a retired vector generation; re-run the search")
			return query.SearchSpec{}, "", false
		}
		generation := snapshot.Generation
		spec := query.SearchSpec{
			Mode: query.SearchSemantic, Query: request.Query, CandidateMessageIDs: snapshot.IDs,
			VectorGeneration: &generation, CandidatePoolSaturated: snapshot.PoolSaturated,
		}
		if request.SearchMode == exploreSearchModeHybrid {
			spec.Mode = query.SearchHybrid
			spec.LexicalIndexRevision = snapshot.LexicalRevision
			spec.LexicalCandidateMessageIDs = snapshot.LexicalIDs
		}
		return spec, request.CandidateSnapshotID, true
	}
	hybridEngine, _, _ := s.vectorComponents()
	if hybridEngine == nil {
		writeError(w, http.StatusServiceUnavailable, "vector_not_enabled", "Vector search is not configured")
		return query.SearchSpec{}, "", false
	}
	exploreCtx, err := request.exploreContext()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return query.SearchSpec{}, "", false
	}
	parsed, failure := validateExploreSearchDefinition(request, exploreCtx)
	if failure != nil {
		writeError(w, http.StatusBadRequest, failure.code, failure.message)
		return query.SearchSpec{}, "", false
	}
	// Participant and domain filters are absent from the vector filter
	// vocabulary (vector.Filter has directional from:/to: groups but no
	// "involves this person or domain in any role" dimension), so they are
	// never pushed into the ranking predicate. They still apply: the
	// analytical context carries them into DuckDB, which narrows the ranked
	// candidate set post-ranking — exact within the pool, whose completeness
	// CandidatePoolSaturated already reports. Identity-scoped explore
	// endpoints apply their participant/domain scope over semantic
	// candidates the same way (see applyIdentityScope in
	// handleExploreWithScope).
	var lexicalSpec query.SearchSpec
	if request.SearchMode == exploreSearchModeHybrid {
		var ok bool
		// Filters ride along so the lexical membership and its saturation
		// flag describe the filtered population; an unfiltered branch could
		// wrongly mark a narrow filtered result as saturated and block
		// groups, files, and preflight. The deletion dimension is pinned to
		// active: applySemanticDeletionScope narrows the hybrid analytical
		// context to active-only, so the lexical branch must resolve the
		// same population instead of the requested (possibly unrestricted)
		// scope. deletion:deleted never reaches here — it was rejected above.
		lexicalSpec, _, ok = s.resolveExploreSearch(ctx, w, ExploreHTTPRequest{
			Query: search.Format(parsed), SearchMode: exploreSearchModeFullText,
			Filters: withActiveDeletionFilter(request.Filters), Timezone: request.Timezone,
		})
		if !ok {
			return query.SearchSpec{}, "", false
		}
	}
	freeText := strings.Join(parsed.TextTerms, " ")
	// Mirror the lexical resolver's pushdown semantics: request source and
	// message-type filters intersect with equivalent query operators, and
	// date bounds only tighten. Because the vector backends OR the values
	// within each filter dimension, appending here would broaden the
	// candidate predicate beyond what the query text alone matches. An
	// empty intersection can match nothing, so it skips the vector index
	// entirely instead of running a broadened query.
	if !applyLexicalFilterPushdown(parsed, exploreCtx) {
		return s.resolveEmptyVectorCandidates(ctx, w, request, state, requestHash, lexicalSpec)
	}
	filter, err := hybridEngine.BuildFilter(ctx, parsed)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "search_filter_unavailable", "The semantic search filter could not be resolved")
		return query.SearchSpec{}, "", false
	}
	mode := hybrid.ModeVector
	if request.SearchMode == exploreSearchModeHybrid {
		mode = hybrid.ModeHybrid
	}
	// Vector backends compare subject terms against lowercased subjects,
	// so mixed-case terms must be lowercased or subject boosting silently
	// misses (same treatment as the search handlers).
	subjectTerms := make([]string, 0, len(parsed.TextTerms))
	for _, t := range parsed.TextTerms {
		subjectTerms = append(subjectTerms, strings.ToLower(t))
	}
	hits, meta, err := hybridEngine.Search(ctx, hybrid.SearchRequest{
		Mode: mode, FreeText: freeText, Filter: filter, Limit: exploreMaxLimit,
		SubjectTerms: subjectTerms,
	})
	if err != nil {
		s.writeExploreVectorError(ctx, w, err)
		return query.SearchSpec{}, "", false
	}
	addExploreTiming(w, "embedding", meta.QueryEmbeddingDuration)
	w.Header().Add("Server-Timing", fmt.Sprintf("retrieval;dur=%.3f;desc=%q",
		float64(meta.RetrievalDuration)/float64(time.Millisecond), meta.Accelerator))

	poolSaturated := meta.PoolSaturated || len(hits) >= exploreMaxLimit || lexicalSpec.CandidatePoolSaturated
	if len(hits) > exploreMaxLimit {
		hits = hits[:exploreMaxLimit]
		poolSaturated = true
	}
	ids := make([]int64, len(hits))
	snapshotHits := make([]exploreCandidateHit, len(hits))
	for i, hit := range hits {
		ids[i] = hit.MessageID
		score := hit.VectorScore
		if request.SearchMode == exploreSearchModeHybrid && !math.IsNaN(hit.RRFScore) {
			score = hit.RRFScore
		}
		snapshotHits[i] = exploreCandidateHit{MessageID: hit.MessageID, Score: score}
	}
	summaries, err := s.getMessagesSummariesByIDs(ctx, ids)
	if err == nil {
		byID := make(map[int64]string, len(summaries))
		for _, summary := range summaries {
			byID[summary.ID] = query.FlattenSnippet(summary.Snippet)
		}
		for i := range snapshotHits {
			snapshotHits[i].Excerpt = byID[snapshotHits[i].MessageID]
		}
	}
	lexicalRevision := ""
	if request.SearchMode == exploreSearchModeHybrid {
		lexicalRevision = lexicalSpec.LexicalIndexRevision
	}
	snapshotID := state.issueSnapshot(exploreCandidateSnapshot{
		RequestHash: requestHash, IDs: ids, LexicalIDs: lexicalSpec.CandidateMessageIDs, Hits: snapshotHits,
		Generation: int64(meta.Generation.ID), LexicalRevision: lexicalRevision, PoolSaturated: poolSaturated,
		IndexComplete: indexIntact(),
	})
	generation := int64(meta.Generation.ID)
	spec := query.SearchSpec{Mode: query.SearchSemantic, Query: request.Query, CandidateMessageIDs: ids, VectorGeneration: &generation, CandidatePoolSaturated: poolSaturated}
	if request.SearchMode == exploreSearchModeHybrid {
		spec.Mode = query.SearchHybrid
		spec.LexicalIndexRevision = lexicalRevision
		spec.LexicalCandidateMessageIDs = lexicalSpec.CandidateMessageIDs
	}
	return spec, snapshotID, true
}

// resolveEmptyVectorCandidates terminates a semantic or hybrid search whose
// structured predicate is unsatisfiable — a request filter intersected with
// an equivalent query operator to the empty set — without embedding the query
// or touching the vector index. The empty candidate set still carries full
// provenance: the active generation is resolved with the same fingerprint
// rules the hybrid engine applies, so pagination, preflight, and revision
// pinning treat the empty result like any other resolved candidate set.
func (s *Server) resolveEmptyVectorCandidates(
	ctx context.Context,
	w http.ResponseWriter,
	request ExploreHTTPRequest,
	state *exploreServerState,
	requestHash string,
	lexicalSpec query.SearchSpec,
) (query.SearchSpec, string, bool) {
	_, backend, cfg := s.vectorComponents()
	if backend == nil {
		writeError(w, http.StatusServiceUnavailable, "vector_not_enabled", "Vector search is not configured")
		return query.SearchSpec{}, "", false
	}
	expectedFingerprint := ""
	if cfg.Enabled {
		expectedFingerprint = cfg.GenerationFingerprint()
	}
	active, err := vector.ResolveActiveForFingerprint(ctx, backend, expectedFingerprint)
	if err != nil {
		s.writeExploreVectorError(ctx, w, err)
		return query.SearchSpec{}, "", false
	}
	generation := int64(active.ID)
	ids := make([]int64, 0)
	lexicalRevision := ""
	if request.SearchMode == exploreSearchModeHybrid {
		lexicalRevision = lexicalSpec.LexicalIndexRevision
	}
	snapshotID := state.issueSnapshot(exploreCandidateSnapshot{
		RequestHash: requestHash, IDs: ids, LexicalIDs: lexicalSpec.CandidateMessageIDs,
		Hits: make([]exploreCandidateHit, 0), Generation: generation,
		LexicalRevision: lexicalRevision, PoolSaturated: lexicalSpec.CandidatePoolSaturated,
		// No message matches these filters, so the index left nothing out.
		IndexComplete: true,
	})
	spec := query.SearchSpec{
		Mode: query.SearchSemantic, Query: request.Query, CandidateMessageIDs: ids,
		VectorGeneration: &generation, CandidatePoolSaturated: lexicalSpec.CandidatePoolSaturated,
	}
	if request.SearchMode == exploreSearchModeHybrid {
		spec.Mode = query.SearchHybrid
		spec.LexicalIndexRevision = lexicalRevision
		spec.LexicalCandidateMessageIDs = lexicalSpec.CandidateMessageIDs
	}
	return spec, snapshotID, true
}

// applySemanticDeletionScope narrows an unrestricted deletion context to
// active-only for semantic and hybrid searches and reports the narrowed
// scope for the response. Vector generations embed live messages only and
// both vector backends exclude source-deleted rows from every query path
// (see semanticCoverageContext), so semantic candidates can never include
// archived messages; declaring the narrowing keeps the analytical context
// and the response contract explicit instead of silently returning
// active-only results under an unrestricted deletion context. A
// deletion:deleted context is left untouched — the vector resolver rejects
// it with semantic_deletion_unsupported.
func applySemanticDeletionScope(searchMode string, context *query.Context) string {
	if searchMode != exploreSearchModeSemantic && searchMode != exploreSearchModeHybrid {
		return ""
	}
	if context.Deletion == query.DeletionDeleted {
		return ""
	}
	context.Deletion = query.DeletionActive
	return string(query.DeletionActive)
}

// withActiveDeletionFilter returns the filters with the deletion dimension
// replaced by (or set to) deletion:active. The hybrid lexical branch uses it
// so the lexical candidate population matches the active-only analytical
// context that applySemanticDeletionScope declares.
func withActiveDeletionFilter(filters []ExploreFilter) []ExploreFilter {
	result := make([]ExploreFilter, 0, len(filters)+1)
	for _, filter := range filters {
		if filter.Dimension != exploreFilterDeletion {
			result = append(result, filter)
		}
	}
	return append(result, ExploreFilter{
		Dimension: exploreFilterDeletion, Values: []string{string(query.DeletionActive)},
	})
}

// lexicalDeletionScope maps the analytical deletion filter onto the scope
// the store's lexical candidate resolver applies, so full-text candidates
// cover exactly the population the DuckDB deletion filter selects. Note the
// differing zero values: an absent deletion filter is unrestricted
// (query.DeletionAny == ""), while the search zero value is active-only.
func lexicalDeletionScope(deletion query.DeletionFilter) search.DeletionScope {
	switch deletion {
	case query.DeletionDeleted:
		return search.DeletionScopeDeleted
	case query.DeletionAny:
		return search.DeletionScopeAny
	case query.DeletionActive:
		return search.DeletionScopeActive
	}
	// exploreContext rejects unknown deletion values before resolution;
	// fail closed to the narrowest population if one ever slips through.
	return search.DeletionScopeActive
}

func exploreSnapshotRequestHash(request ExploreHTTPRequest) string {
	candidateRequest := ExploreHTTPRequest{
		Filters: request.Filters, Query: request.Query, SearchMode: request.SearchMode, Timezone: request.Timezone,
	}
	canonicalizeExploreRequest(&candidateRequest)
	return hashCanonicalValue(candidateRequest, false)
}

func canonicalParsedExploreQuery(parsed *search.Query) string {
	return hashCanonicalValue(canonicalizeParsedExploreQuery(parsed), false)
}

func canonicalizeParsedExploreQuery(parsed *search.Query) *search.Query {
	if parsed == nil {
		return nil
	}
	canonical := *parsed
	canonicalStrings := func(values []string) []string {
		values = slices.Clone(values)
		slices.Sort(values)
		return slices.Compact(values)
	}
	canonical.TextTerms = canonicalStrings(parsed.TextTerms)
	canonical.FromAddrs = canonicalStrings(parsed.FromAddrs)
	canonical.ToAddrs = canonicalStrings(parsed.ToAddrs)
	canonical.CcAddrs = canonicalStrings(parsed.CcAddrs)
	canonical.BccAddrs = canonicalStrings(parsed.BccAddrs)
	canonical.SubjectTerms = canonicalStrings(parsed.SubjectTerms)
	canonical.Labels = canonicalStrings(parsed.Labels)
	canonical.ListIDExactGroups = make([][]string, len(parsed.ListIDExactGroups))
	for i, group := range parsed.ListIDExactGroups {
		canonical.ListIDExactGroups[i] = canonicalStrings(group)
	}
	slices.SortFunc(canonical.ListIDExactGroups, slices.Compare)
	canonical.MessageTypes = canonicalStrings(parsed.MessageTypes)
	canonical.Exclude = parsed.Exclude.Clone()
	canonical.Exclude.TextTerms = canonicalStrings(parsed.Exclude.TextTerms)
	canonical.Exclude.FromAddrs = canonicalStrings(parsed.Exclude.FromAddrs)
	canonical.Exclude.ToAddrs = canonicalStrings(parsed.Exclude.ToAddrs)
	canonical.Exclude.CcAddrs = canonicalStrings(parsed.Exclude.CcAddrs)
	canonical.Exclude.BccAddrs = canonicalStrings(parsed.Exclude.BccAddrs)
	canonical.Exclude.SubjectTerms = canonicalStrings(parsed.Exclude.SubjectTerms)
	canonical.Exclude.Labels = canonicalStrings(parsed.Exclude.Labels)
	canonical.Exclude.Filenames = canonicalStrings(parsed.Exclude.Filenames)
	canonical.Exclude.ListIDs = canonicalStrings(parsed.Exclude.ListIDs)
	canonical.Exclude.AccountAddrs = canonicalStrings(parsed.Exclude.AccountAddrs)
	canonical.Exclude.ReceivedAddrs = canonicalStrings(parsed.Exclude.ReceivedAddrs)
	canonical.Exclude.MessageTypes = canonicalStrings(parsed.Exclude.MessageTypes)
	slices.Sort(canonical.Exclude.ConversationIDs)
	canonical.Exclude.ConversationIDs = slices.Compact(canonical.Exclude.ConversationIDs)
	canonical.Exclude.BeforeDate = nil
	canonical.Exclude.AfterDate = nil
	canonical.Alternatives = slices.Clone(parsed.Alternatives)
	for i, alternative := range parsed.Alternatives {
		canonical.Alternatives[i] = canonicalizeParsedExploreQuery(alternative)
	}
	canonical.AccountIDs = slices.Clone(parsed.AccountIDs)
	slices.Sort(canonical.AccountIDs)
	canonical.AccountIDs = slices.Compact(canonical.AccountIDs)
	// Exact candidate membership already captures the resolved date boundary.
	// Excluding clock-derived instants keeps an unchanged relative-date query
	// stable across cursor pages.
	canonical.BeforeDate = nil
	canonical.AfterDate = nil
	canonical.UnsupportedOperators = nil
	return &canonical
}

func (s *Server) enrichExploreSemanticRows(rows []query.EntryRow, request ExploreHTTPRequest, snapshotID string) {
	if s.exploreState == nil {
		return
	}
	snapshot, ok := s.exploreState.snapshot(snapshotID, exploreSnapshotRequestHash(request))
	if !ok {
		return
	}
	byID := make(map[int64]exploreCandidateHit, len(snapshot.Hits))
	rank := make(map[int64]int, len(snapshot.Hits))
	for i, hit := range snapshot.Hits {
		byID[hit.MessageID] = hit
		rank[hit.MessageID] = i
	}
	rowRank := make(map[string]int, len(rows))
	for i := range rows {
		bestRank := len(snapshot.Hits) + 1
		if rows[i].StrongestMatchedMessageID != nil {
			messageID := *rows[i].StrongestMatchedMessageID
			if candidateRank, found := rank[messageID]; found {
				bestRank = candidateRank
			}
			if hit, found := byID[messageID]; found {
				score := hit.Score
				rows[i].Match.SemanticScore = &score
				rows[i].Match.StrongestExcerpt = hit.Excerpt
			}
		}
		rowRank[rows[i].Key] = bestRank
	}
	slices.SortStableFunc(rows, func(a, b query.EntryRow) int {
		if difference := rowRank[a.Key] - rowRank[b.Key]; difference != 0 {
			return difference
		}
		return strings.Compare(a.Key, b.Key)
	})
}

func (s *Server) writeExploreVectorError(ctx context.Context, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, vector.ErrNotEnabled):
		writeError(w, http.StatusServiceUnavailable, "vector_not_enabled", "Vector search is not configured")
	case errors.Is(err, vector.ErrIndexStale):
		s.writeIndexStale(ctx, w, err)
	case errors.Is(err, vector.ErrIndexBuilding):
		writeError(w, http.StatusServiceUnavailable, "index_building", "The vector index is still being built")
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		writeError(w, http.StatusServiceUnavailable, "embedding_timeout", "The embedding endpoint did not respond in time")
	case errors.Is(err, vector.ErrIndexScopeMismatch):
		writeError(w, http.StatusBadRequest, "index_scope_mismatch", err.Error())
	default:
		writeError(w, http.StatusServiceUnavailable, "semantic_search_unavailable", "Semantic search could not resolve candidates")
	}
}

func newExploreCursorKey() [32]byte {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return key
}

func (s *Server) encodeExploreCursor(cursor exploreCursor) string {
	data, err := json.Marshal(cursor, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("marshal explore cursor: %v", err))
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	mac := hmac.New(sha256.New, s.exploreCursorKey[:])
	_, _ = mac.Write([]byte(payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + signature
}

func (s *Server) decodeExploreCursor(encoded string) (exploreCursor, error) {
	payload, encodedSignature, ok := strings.Cut(encoded, ".")
	if !ok || payload == "" || encodedSignature == "" || strings.Contains(encodedSignature, ".") {
		return exploreCursor{}, errors.New("invalid explore cursor signature")
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil {
		return exploreCursor{}, fmt.Errorf("decode explore cursor signature: %w", err)
	}
	mac := hmac.New(sha256.New, s.exploreCursorKey[:])
	_, _ = mac.Write([]byte(payload))
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return exploreCursor{}, errors.New("invalid explore cursor signature")
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return exploreCursor{}, fmt.Errorf("decode explore cursor: %w", err)
	}
	var cursor exploreCursor
	err = json.Unmarshal(data, &cursor)
	return cursor, err
}

func decodeExploreJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, dst); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid request body: "+err.Error())
		return false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "Request body must contain one JSON object")
		return false
	}
	return true
}

func (s *Server) writeExploreError(ctx context.Context, w http.ResponseWriter, err error) {
	var unavailable *query.CacheUnavailableError
	if errors.As(err, &unavailable) || errors.Is(err, query.ErrCacheUnavailable) {
		readiness := query.CacheInterrupted
		if unavailable != nil {
			readiness = unavailable.Readiness
		}
		s.writeExploreUnavailable(ctx, w, readiness)
		return
	}
	if errors.Is(err, query.ErrInvalidExploreRequest) {
		writeError(w, http.StatusBadRequest, "invalid_explore_request", err.Error())
		return
	}
	if s.writeIfContextError(w, err) {
		return
	}
	s.logger.Error("exploration failed", "error", err)
	if duckdbutil.IsOutOfMemory(err) {
		writeError(w, http.StatusServiceUnavailable, "query_resource_exhausted",
			"This query ran out of memory or temporary disk space. Try narrowing the results with filters. "+
				"The person running msgvault can check available resources and increase analytics.query_memory_limit "+
				"or analytics.query_temp_limit in config.toml, then restart the server.")
		return
	}
	writeError(w, http.StatusInternalServerError, "explore_failed",
		"Couldn't load results. Try again. If this keeps happening, ask the person running msgvault to check the server logs.")
}

type ExploreCacheUnavailableResponse struct {
	Error          string               `json:"error"`
	Message        string               `json:"message"`
	Readiness      query.CacheReadiness `json:"readiness" enum:"absent,building,interrupted,stale_schema,drifted"`
	RecoveryAction string               `json:"recovery_action"`
}

func (s *Server) writeExploreUnavailable(
	ctx context.Context,
	w http.ResponseWriter,
	readiness query.CacheReadiness,
) {
	if s.analyticsCacheInitializingForContext(ctx) {
		writeJSON(w, http.StatusServiceUnavailable, ExploreCacheUnavailableResponse{
			Error: "analytical_cache_unavailable", Message: "The analytical cache is being prepared",
			Readiness: query.CacheReadiness("building"),
		})
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, ExploreCacheUnavailableResponse{
		Error: "analytical_cache_unavailable", Message: "The committed analytical cache is unavailable",
		Readiness: readiness, RecoveryAction: "Run msgvault build-cache --full-rebuild and retry",
	})
}

// exploreAccountScope reads one account filter value: a virtual account key
// from the account catalog, or an exact address matched on every source.
func exploreAccountScope(value string) (search.AccountScope, error) {
	sourceID, address, unattributed, err := store.ParseAccountFilterValue(exploreFilterAccount, value)
	if err != nil {
		return search.AccountScope{}, err
	}
	if sourceID != 0 {
		scope := search.AccountScope{SourceID: &sourceID, Unattributed: unattributed}
		if !unattributed {
			if address, err = search.ParseAccountAddress(address); err != nil {
				return search.AccountScope{}, err
			}
			scope.Addresses = []string{address}
		}
		return scope, nil
	}
	address, err = search.ParseAccountAddress(address)
	if err != nil {
		return search.AccountScope{}, fmt.Errorf("account filter: %w", err)
	}
	return search.AccountScope{Addresses: []string{address}}, nil
}
