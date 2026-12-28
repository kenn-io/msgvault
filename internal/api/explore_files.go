package api

import (
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
)

const exploreFilesMaxLimit = 100

type ExploreFilesHTTPRequest struct {
	Predicate ExploreHTTPRequest `json:"predicate"`
	Cursor    string             `json:"cursor,omitempty"`
	Limit     int                `json:"limit,omitzero" minimum:"0" maximum:"100"`
}

type ExploreFilesHTTPResponse struct {
	Files               []query.ExploreFileFact `json:"files"`
	TotalCount          int64                   `json:"total_count"`
	CacheRevision       string                  `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance  `json:"search_provenance"`
	NextCursor          string                  `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                  `json:"candidate_snapshot_id,omitempty"`
	// SearchDeletionScope is "active" when a semantic or hybrid search
	// narrowed an unrestricted deletion context to active messages only,
	// matching the entry and group responses.
	SearchDeletionScope string `json:"search_deletion_scope,omitempty"`
}

func registerExploreFilesRoute(api huma.API) {
	registerExploreRoute[ExploreFilesHTTPRequest, ExploreFilesHTTPResponse](
		api, "listExploreFiles", "/explore/files", "List bounded chronological attachment facts", withServer((*Server).handleExploreFiles),
	)
}

func (s *Server) handleExploreFiles(w http.ResponseWriter, r *http.Request) {
	var request ExploreFilesHTTPRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), request.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_files_predicate")
		return
	}
	if request.Limit == 0 {
		request.Limit = exploreFilesMaxLimit
	}
	if request.Limit < 1 || request.Limit > exploreFilesMaxLimit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", exploreFilesMaxLimit))
		return
	}
	canonical := request
	canonical.Predicate = predicate.request
	canonical.Cursor = ""
	requestHash := hashCanonicalValue(canonical, false)
	offset, ok := s.parseExploreCursor(w, request.Cursor, requestHash)
	if !ok {
		return
	}
	_, searchSpec, snapshotID, ok := s.resolvePagedExploreSearch(r.Context(), w, request.Cursor, predicate.request)
	if !ok {
		return
	}
	predicate.query.Search = searchSpec
	predicate.query.CollectScopeCounts = savedViewScopeCollector(w, request.Cursor, searchSpec)
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.Explorer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := analyzer.ExploreFiles(r.Context(), query.ExploreFilesRequest{
		Explore: predicate.query, Page: query.PageSpec{Limit: request.Limit, Offset: offset},
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if request.Cursor != "" {
		cursor, _ := s.decodeExploreCursor(request.Cursor)
		if cursor.Revision != result.CacheRevision {
			apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
			return
		}
	}
	response := ExploreFilesHTTPResponse{
		Files: result.Files, TotalCount: result.TotalCount, CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID,
		SearchDeletionScope: predicate.searchDeletionScope,
	}
	if next := offset + len(result.Files); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{
			Offset: next, Request: requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(searchSpec), Snapshot: snapshotID,
		})
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}
