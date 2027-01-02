package api

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/vector/visual"
)

const filesMaxLimit = 500

type FileContentState string

const (
	FileContentMetadataOnly FileContentState = "metadata_only"
	FileContentURLOnly      FileContentState = "url_only"
	FileContentMissingBlob  FileContentState = "missing_blob"
	FileContentLocal        FileContentState = "local_content"
	FileContentUnverified   FileContentState = "unverified"
)

type FileSearchSort struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

type FileSearchHTTPRequest struct {
	Predicate         ExploreHTTPRequest     `json:"predicate"`
	FilenameQuery     string                 `json:"filename_query,omitempty"`
	VisualQuery       string                 `json:"visual_query,omitempty"`
	VisualImageBase64 string                 `json:"visual_image_base64,omitempty"`
	MIMEFamilies      []query.FileMIMEFamily `json:"mime_families,omitempty"`
	Sort              FileSearchSort         `json:"sort"`
	Cursor            string                 `json:"cursor,omitempty"`
	Limit             int                    `json:"limit,omitzero" minimum:"0" maximum:"500"`
}

// PersonFileSearchHTTPRequest keeps the normal Files filters while making
// the person-relative direction set an explicit, generated-client contract.
type PersonFileSearchHTTPRequest struct {
	Predicate         ExploreHTTPRequest          `json:"predicate"`
	FilenameQuery     string                      `json:"filename_query,omitempty"`
	VisualQuery       string                      `json:"visual_query,omitempty"`
	VisualImageBase64 string                      `json:"visual_image_base64,omitempty"`
	MIMEFamilies      []query.FileMIMEFamily      `json:"mime_families,omitempty"`
	Directions        []query.PersonFileDirection `json:"directions,omitempty" enum:"from_person,to_person,group"`
	Sort              FileSearchSort              `json:"sort"`
	Cursor            string                      `json:"cursor,omitempty"`
	Limit             int                         `json:"limit,omitzero" minimum:"0" maximum:"500"`
}

type FileSearchRow struct {
	SenderLabel        string               `json:"sender_label,omitempty"`
	ID                 int64                `json:"id"`
	Key                string               `json:"key"`
	EntryKey           string               `json:"entry_key"`
	MessageID          int64                `json:"message_id"`
	ConversationID     int64                `json:"conversation_id"`
	OccurredAt         time.Time            `json:"occurred_at"`
	SourceID           int64                `json:"source_id"`
	SourceType         string               `json:"source_type"`
	SourceIdentifier   string               `json:"source_identifier"`
	ContainingTitle    string               `json:"containing_title"`
	Filename           string               `json:"filename"`
	MimeType           string               `json:"mime_type"`
	MIMEFamily         query.FileMIMEFamily `json:"mime_family"`
	Size               int64                `json:"size_bytes"`
	ParticipantIDs     []int64              `json:"participant_ids,omitempty"`
	ParticipantLabels  []string             `json:"participant_labels,omitempty"`
	ParticipantDomains []string             `json:"participant_domains,omitempty"`
	ContentState       FileContentState     `json:"content_state" enum:"metadata_only,url_only,missing_blob,local_content,unverified" doc:"List availability is based on metadata; file details check whether storage can be opened."`
	ContentAvailable   *bool                `json:"content_available" nullable:"true" doc:"Null means availability has not been checked."`
	SearchExplain      *FileSearchExplain   `json:"search_explain,omitzero" nullable:"false"`
}

type FileSearchExplain struct {
	FilenameRank *int    `json:"filename_rank,omitzero" nullable:"false"`
	VisualRank   *int    `json:"visual_rank,omitzero" nullable:"false"`
	RRF          float64 `json:"rrf"`
}

type FileSearchHTTPResponse struct {
	Files               []FileSearchRow        `json:"files"`
	TotalCount          int64                  `json:"total_count"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	NextCursor          string                 `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type PersonFileSearchRow struct {
	FileSearchRow

	PersonProvenance query.PersonFileProvenance `json:"person_provenance"`
}

type PersonFileSearchHTTPResponse struct {
	Files               []PersonFileSearchRow  `json:"files"`
	TotalCount          int64                  `json:"total_count"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	NextCursor          string                 `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type FileGroupsHTTPRequest struct {
	Predicate     ExploreHTTPRequest      `json:"predicate"`
	FilenameQuery string                  `json:"filename_query,omitempty"`
	MIMEFamilies  []query.FileMIMEFamily  `json:"mime_families,omitempty"`
	Grouping      []ExploreGroupDimension `json:"grouping" minItems:"1" maxItems:"1"`
	Sort          []ExploreGroupSort      `json:"sort,omitempty" maxItems:"1"`
	Cursor        string                  `json:"cursor,omitempty"`
	Limit         int                     `json:"limit,omitzero" minimum:"0" maximum:"500"`
}

type FileGroupsHTTPResponse struct {
	Rows                []query.ExploreGroupRow `json:"rows"`
	TotalCount          int64                   `json:"total_count"`
	CacheRevision       string                  `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance  `json:"search_provenance"`
	NextCursor          string                  `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                  `json:"candidate_snapshot_id,omitempty"`
}

type FileMetadataResponse struct {
	Docbank          []ledger.DocbankAttachmentRef `json:"docbank,omitempty"`
	ID               int64                         `json:"id"`
	MessageID        int64                         `json:"message_id"`
	MessageType      string                        `json:"message_type"`
	ConversationID   int64                         `json:"conversation_id"`
	EntryKey         string                        `json:"entry_key"`
	Filename         string                        `json:"filename"`
	MimeType         string                        `json:"mime_type"`
	Size             int64                         `json:"size_bytes"`
	ContentHash      string                        `json:"content_hash,omitempty"`
	URL              string                        `json:"url,omitempty"`
	ContentState     FileContentState              `json:"content_state" enum:"metadata_only,url_only,missing_blob,local_content" doc:"File details check whether content can be opened; read or integrity errors can still occur."`
	ContentAvailable bool                          `json:"content_available"`
}

type visualRevisionSource interface {
	VisualPublicationRevision(ctx context.Context, generationID int64) (string, error)
	ActiveVisualGeneration(ctx context.Context) (store.VisualGeneration, error)
}

// preSearchVisualRevision reads the current visual-index revision before
// ranking runs. Returns empty when no generation is active or the store
// cannot report revisions; the search itself surfaces not-ready states.
func (s *Server) preSearchVisualRevision(ctx context.Context) (string, error) {
	revisionSource, ok := s.store.(visualRevisionSource)
	if !ok {
		return "", nil
	}
	generation, err := revisionSource.ActiveVisualGeneration(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return revisionSource.VisualPublicationRevision(ctx, generation.ID)
}

type fileMetadataCatalog interface {
	GetFileMetadata(ctx context.Context, id int64) (*store.FileMetadata, error)
	GetFileMetadataBatch(ctx context.Context, ids []int64) (map[int64]store.FileMetadata, error)
}

func registerFilesRoutes(api huma.API) {
	registerFileSuggestionRoutes(api)
	registerExploreRoute[FileSearchHTTPRequest, FileSearchHTTPResponse](
		api, "searchFiles", "/files/search", "Search analytical files", withServer((*Server).handleSearchFiles),
	)
	registerPersonFileRoute(api, "searchParticipantFiles", "/participants/{id}/files/search",
		"Search one participant cluster's analytical files", "", withServer((*Server).handleSearchParticipantFiles))
	registerPersonFileRoute(api, "searchPersonFiles", "/people/{id}/files/search",
		"Search one durable person's analytical files", "Durable person ID", withServer((*Server).handleSearchPersonFiles))
	registerExploreRoute[FileSearchHTTPRequest, FileSearchHTTPResponse](
		api, "searchDomainFiles", "/domains/{domain}/files/search", "Search one domain's analytical files", withServer((*Server).handleSearchDomainFiles),
	)
	registerExploreRoute[FileGroupsHTTPRequest, FileGroupsHTTPResponse](
		api, "groupFiles", "/files/groups", "Group analytical files", withServer((*Server).handleGroupFiles),
	)
	registerAPIV1RawHumaJSONRoute[FileMetadataResponse](
		api, "getFile", http.MethodGet, "/files/{id}", "Get authoritative file metadata", withServer((*Server).handleGetFile),
	)
}

func registerPersonFileRoute(
	api huma.API,
	operationID, path, summary, idDescription string,
	handler http.HandlerFunc,
) {
	op := rawAPIV1Operation(operationID, http.MethodPost, path, summary)
	op.Tags = []string{"Exploration"}
	if idDescription != "" {
		op.Parameters = append(op.Parameters, &huma.Param{
			Name: "id", In: apiwire.PathKey, Required: true, Description: idDescription,
			Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64},
		})
	}
	op.RequestBody = apiwire.JSONRequestBodyFor[PersonFileSearchHTTPRequest](api)
	op.Responses = apiwire.JSONResponsesFor[PersonFileSearchHTTPResponse](api)
	apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusUnprocessableEntity, http.StatusServiceUnavailable)
	op.Responses[apiwire.HTTPStatusKey(http.StatusServiceUnavailable)] = exploreUnavailableResponseFor(api)
	apiwire.RegisterRawRoute(api, op, handler)
}

func (s *Server) handleGroupFiles(w http.ResponseWriter, r *http.Request) {
	var request FileGroupsHTTPRequest
	if !decodeExploreJSON(w, r, &request) {
		return
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), request.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_files_predicate")
		return
	}
	if len(request.Grouping) != 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_grouping", "exactly one grouping dimension is required")
		return
	}
	dimension := ExploreGroupDimension(strings.ToLower(strings.TrimSpace(string(request.Grouping[0]))))
	if !slices.Contains(exploreGroupDimensions, dimension) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_grouping", fmt.Sprintf("unknown grouping dimension %q", dimension))
		return
	}
	request.FilenameQuery = strings.TrimSpace(request.FilenameQuery)
	for i := range request.MIMEFamilies {
		request.MIMEFamilies[i] = query.FileMIMEFamily(strings.ToLower(strings.TrimSpace(string(request.MIMEFamilies[i]))))
	}
	slices.Sort(request.MIMEFamilies)
	request.MIMEFamilies = slices.Compact(request.MIMEFamilies)
	if request.Limit == 0 {
		request.Limit = exploreDefaultLimit
	}
	if request.Limit < 1 || request.Limit > filesMaxLimit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", filesMaxLimit))
		return
	}
	sortSpec := query.SortSpec{Field: "count", Direction: apiSortDirectionDesc}
	if len(request.Sort) > 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_sort", "at most one group sort is supported")
		return
	}
	if len(request.Sort) == 1 {
		sortSpec = query.SortSpec{
			Field:     strings.ToLower(strings.TrimSpace(request.Sort[0].Field)),
			Direction: strings.ToLower(strings.TrimSpace(request.Sort[0].Direction)),
		}
		if !slices.Contains([]string{"key", "count", "estimated_bytes", "latest_at"}, sortSpec.Field) ||
			!slices.Contains([]string{"asc", apiSortDirectionDesc}, sortSpec.Direction) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_sort", "unknown group sort field or direction")
			return
		}
		request.Sort = []ExploreGroupSort{{Field: sortSpec.Field, Direction: sortSpec.Direction}}
	}
	request.Predicate = predicate.request
	request.Grouping = []ExploreGroupDimension{dimension}
	canonical := request
	canonical.Cursor = ""
	requestHash := hashCanonicalValue(canonical, false)
	offset, ok := s.parseExploreCursor(w, request.Cursor, requestHash)
	if !ok {
		return
	}
	searchRequest := predicate.request
	cursor, searchSpec, snapshotID, ok := s.resolvePagedExploreSearch(r.Context(), w, request.Cursor, searchRequest)
	if !ok {
		return
	}
	grouper, ok := s.queryEngineForContext(r.Context()).(query.FileGrouper)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := grouper.GroupFiles(r.Context(), query.FileGroupRequest{
		Explore:       query.ExploreRequest{Context: predicate.query.Context, Search: searchSpec},
		FilenameQuery: request.FilenameQuery, MIMEFamilies: request.MIMEFamilies,
		Dimension: string(dimension), Sort: sortSpec,
		Page: query.PageSpec{Limit: request.Limit, Offset: offset},
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if request.Cursor != "" && cursor.Revision != result.CacheRevision {
		apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
		return
	}
	response := FileGroupsHTTPResponse{
		Rows: result.Rows, TotalCount: result.TotalCount, CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID,
	}
	if next := offset + len(result.Rows); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{
			Offset: next, Request: requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(searchSpec), Snapshot: snapshotID,
		})
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) handleSearchFiles(w http.ResponseWriter, r *http.Request) {
	s.handleSearchFilesWithScope(w, r, nil)
}

func (s *Server) handleSearchParticipantFiles(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveParticipantPathID(w, r)
	if !ok {
		return
	}
	s.handleSearchPersonFilesReference(w, r, resolver.Reference{
		Kind: resolver.ReferenceParticipant, ID: id,
	})
}

func (s *Server) handleSearchPersonFiles(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/people/"), "/files/search")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_id", "person ID must be a positive integer")
		return
	}
	s.handleSearchPersonFilesReference(w, r, resolver.Reference{
		Kind: resolver.ReferencePerson, ID: id,
	})
}

func (s *Server) handleSearchPersonFilesReference(
	w http.ResponseWriter,
	r *http.Request,
	reference resolver.Reference,
) {
	var personRequest PersonFileSearchHTTPRequest
	if !decodeFileSearchJSON(w, r, &personRequest) {
		return
	}
	_, _, err := resolver.NormalizeDirections(personRequest.Directions)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_file_directions", err.Error())
		return
	}
	resolved, err := resolver.Resolve(r.Context(), s.store, reference, personRequest.Directions)
	if err != nil {
		s.writePersonScopeError(w, reference, err, "file")
		return
	}
	s.handleSearchFilesRequest(w, r, FileSearchHTTPRequest{
		Predicate: personRequest.Predicate, FilenameQuery: personRequest.FilenameQuery,
		VisualQuery: personRequest.VisualQuery, VisualImageBase64: personRequest.VisualImageBase64,
		MIMEFamilies: personRequest.MIMEFamilies, Sort: personRequest.Sort,
		Cursor: personRequest.Cursor, Limit: personRequest.Limit,
	}, nil, &resolved.Scope)
}

func (s *Server) handleSearchDomainFiles(w http.ResponseWriter, r *http.Request) {
	domain, ok := domainPathFactSuffix(w, r, "/files/search")
	if !ok {
		return
	}
	scope := ExploreFilter{Dimension: exploreFilterDomain, Values: []string{domain}}
	s.handleSearchFilesWithScope(w, r, &scope)
}

func (s *Server) handleSearchFilesWithScope(w http.ResponseWriter, r *http.Request, scope *ExploreFilter) {
	var request FileSearchHTTPRequest
	if !decodeFileSearchJSON(w, r, &request) {
		return
	}
	s.handleSearchFilesRequest(w, r, request, scope, nil)
}

func (s *Server) handleSearchFilesRequest(
	w http.ResponseWriter,
	r *http.Request,
	request FileSearchHTTPRequest,
	scope *ExploreFilter,
	person *query.PersonFileScope,
) {
	visualQuery := visual.SearchQuery{Text: strings.TrimSpace(request.VisualQuery), Limit: 100}
	if request.VisualImageBase64 != "" {
		if visualQuery.Text != "" {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_visual_query", "Provide visual_query or visual_image_base64, not both")
			return
		}
		image, decodeErr := base64.StdEncoding.DecodeString(request.VisualImageBase64)
		if decodeErr != nil || int64(len(image)) > visual.MaxQueryImageBytes {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_visual_query", "Visual query image is invalid or too large")
			return
		}
		s.vectorMu.RLock()
		service := s.visualSearch
		s.vectorMu.RUnlock()
		if service == nil {
			service = &visual.SearchService{}
		}
		visualQuery.Image, decodeErr = service.DecodeQueryImage(image)
		if decodeErr != nil {
			apiwire.WriteError(w, http.StatusUnsupportedMediaType, "unsupported_image_query", decodeErr.Error())
			return
		}
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), request.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_files_predicate")
		return
	}
	if request.Limit == 0 {
		request.Limit = 100
	}
	if request.Limit < 1 || request.Limit > filesMaxLimit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", filesMaxLimit))
		return
	}
	if request.Sort.Field == "" {
		request.Sort = FileSearchSort{Field: "occurred_at", Direction: apiSortDirectionDesc}
	}
	request.Predicate = predicate.request
	requestHash := canonicalScopedFileSearchHash(request, scope, person)
	offset, ok := s.parseExploreCursor(w, request.Cursor, requestHash)
	if !ok {
		return
	}
	cursor, searchSpec, snapshotID, ok := s.resolvePagedExploreSearch(r.Context(), w, request.Cursor, predicate.request)
	if !ok {
		return
	}
	predicate.query.Search = searchSpec
	if scope != nil || person != nil {
		predicate.query.SentOnly = true
	}
	if scope != nil {
		if err := applyIdentityScope(&predicate.query.Context, *scope); err != nil {
			apiwire.WriteError(w, http.StatusConflict, "identity_scope_conflict", err.Error())
			return
		}
	}
	searcher, ok := s.queryEngineForContext(r.Context()).(query.FileSearcher)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	fileRequest := query.FileSearchRequest{
		Explore: predicate.query, FilenameQuery: strings.TrimSpace(request.FilenameQuery),
		MIMEFamilies: request.MIMEFamilies,
		Sort:         query.SortSpec{Field: request.Sort.Field, Direction: request.Sort.Direction},
		Page:         query.PageSpec{Limit: request.Limit, Offset: offset},
		Person:       person,
	}
	var result *query.FileSearchResponse
	var searchExplain map[int64]FileSearchExplain
	var visualGeneration int64
	var preVisualRevision string
	if visualQuery.Text != "" || visualQuery.Image != nil {
		// Push the hard filters the visual index can evaluate into the
		// vector search itself, so a scoped query ranks the nearest IN-SCOPE
		// attachments instead of post-filtering a global top-K down to
		// nothing. Filters the index cannot evaluate (participants, labels,
		// multiple accounts) still intersect afterwards, so a heavily scoped
		// query remains best-effort over the candidate set.
		applyVisualSearchScope(&visualQuery, fileRequest)
		// Capture the visual-index revision BEFORE ranking: a publish
		// landing during the search would otherwise pair this page's stale
		// results with the newer revision and let the next page slide past
		// the guard. Stored pre-search, a racing publish fails the next
		// page's comparison and restarts pagination instead.
		visualRevision, revisionErr := s.preSearchVisualRevision(r.Context())
		if revisionErr != nil {
			s.writeExploreError(r.Context(), w, revisionErr)
			return
		}
		preVisualRevision = visualRevision
		result, searchExplain, visualGeneration, err = s.searchFilesWithVisual(
			r.Context(), searcher, fileRequest, visualQuery, request.Cursor != "")
	} else {
		result, err = searcher.SearchFiles(r.Context(), fileRequest)
	}
	if err != nil {
		if errors.Is(err, visual.ErrSearchNotReady) {
			apiwire.WriteError(w, http.StatusServiceUnavailable, "visual_search_not_ready", err.Error())
			return
		}
		if errors.Is(err, visual.ErrInvalidCursor) {
			apiwire.WriteError(w, http.StatusConflict, "visual_cursor_stale",
				"The visual query vector for this cursor is no longer available; restart pagination")
			return
		}
		s.writeExploreError(r.Context(), w, err)
		return
	}
	// The visual-index revision pins the set of current publications the
	// first page ranked with: each page recomputes rankings and applies an
	// offset, so a publish or tombstone landing mid-pagination would
	// silently skip or duplicate rows without this guard. Captured before
	// ranking, above.
	visualRevision := preVisualRevision
	if request.Cursor != "" {
		if cursor.VisualGeneration != visualGeneration {
			apiwire.WriteError(w, http.StatusConflict, "visual_generation_changed", "The active visual index generation changed; restart pagination")
			return
		}
		if cursor.VisualRevision != visualRevision {
			apiwire.WriteError(w, http.StatusConflict, "visual_index_changed", "The visual index changed; restart pagination")
			return
		}
		if cursor.Revision != result.CacheRevision {
			apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
			return
		}
	}
	catalog, ok := s.store.(fileMetadataCatalog)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	ids := make([]int64, len(result.Files))
	for i, file := range result.Files {
		ids[i] = file.ID
	}
	metadata, err := catalog.GetFileMetadataBatch(r.Context(), ids)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	response := FileSearchHTTPResponse{
		Files: make([]FileSearchRow, 0, len(result.Files)), TotalCount: result.TotalCount,
		CacheRevision: result.CacheRevision, SearchProvenance: result.SearchProvenance,
		CandidateSnapshotID: snapshotID,
	}
	for _, file := range result.Files {
		authority, found := metadata[file.ID]
		if !found {
			apiwire.WriteError(w, http.StatusConflict, "file_metadata_changed", "The authoritative file metadata changed; refresh the Files workspace")
			return
		}
		state, available := fileContentState(authority)
		response.Files = append(response.Files, FileSearchRow{
			ID: file.ID, Key: file.Key, EntryKey: file.EntryKey, MessageID: file.MessageID,
			SenderLabel:    file.SenderLabel,
			ConversationID: file.ConversationID, OccurredAt: file.OccurredAt,
			SourceID: file.SourceID, SourceType: file.SourceType, SourceIdentifier: file.SourceIdentifier,
			ContainingTitle: file.ContainingTitle, Filename: file.Filename, MimeType: file.MimeType,
			MIMEFamily: file.MIMEFamily, Size: file.Size, ParticipantIDs: file.ParticipantIDs,
			ParticipantLabels: file.ParticipantLabels, ParticipantDomains: file.ParticipantDomains,
			ContentState: state, ContentAvailable: available,
			SearchExplain: fileSearchExplainFor(searchExplain, file.ID),
		})
	}
	if next := offset + len(result.Files); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{
			Offset: next, Request: requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(searchSpec), VisualGeneration: visualGeneration,
			VisualRevision: visualRevision, Snapshot: snapshotID,
		})
	}
	if person == nil {
		apiwire.WriteJSON(w, http.StatusOK, response)
		return
	}
	personResponse := PersonFileSearchHTTPResponse{
		Files: make([]PersonFileSearchRow, 0, len(result.Files)), TotalCount: response.TotalCount,
		CacheRevision: response.CacheRevision, SearchProvenance: response.SearchProvenance,
		NextCursor: response.NextCursor, CandidateSnapshotID: response.CandidateSnapshotID,
	}
	for i, file := range result.Files {
		if file.PersonProvenance == nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "person_file_provenance_unavailable",
				"Person file provenance is unavailable")
			return
		}
		personResponse.Files = append(personResponse.Files, PersonFileSearchRow{
			FileSearchRow: response.Files[i], PersonProvenance: *file.PersonProvenance,
		})
	}
	apiwire.WriteJSON(w, http.StatusOK, personResponse)
}

// applyVisualSearchScope maps the request's hard filters onto the visual
// index's native predicates where an exact mapping exists.
func applyVisualSearchScope(visualQuery *visual.SearchQuery, request query.FileSearchRequest) {
	context := request.Explore.Context
	visualQuery.Person = request.Person
	if len(context.SourceIDs) == 1 {
		visualQuery.SourceID = context.SourceIDs[0]
	}
	visualQuery.After = context.After
	visualQuery.Before = context.Before
	if len(request.MIMEFamilies) == 1 {
		switch request.MIMEFamilies[0] {
		case query.FileMIMEImage:
			visualQuery.MIMEPrefix = "image/"
		case query.FileMIMEVideo:
			visualQuery.MIMEPrefix = "video/"
		default:
			// Other families have no exact MIME-prefix mapping; they stay a
			// post-filter over the candidate set.
		}
	}
	if visualQuery.Filename == "" {
		visualQuery.Filename = strings.TrimSpace(request.FilenameQuery)
	}
}

func (s *Server) searchFilesWithVisual(
	ctx context.Context,
	searcher query.FileSearcher,
	request query.FileSearchRequest,
	visualQuery visual.SearchQuery,
	continuation bool,
) (*query.FileSearchResponse, map[int64]FileSearchExplain, int64, error) {
	s.vectorMu.RLock()
	visualService := s.visualSearch
	s.vectorMu.RUnlock()
	if visualService == nil {
		return nil, nil, 0, visual.ErrSearchNotReady
	}
	candidatePage := query.PageSpec{Limit: filesMaxLimit}
	var lexical *query.FileSearchResponse
	if strings.TrimSpace(request.FilenameQuery) != "" {
		lexicalRequest := request
		lexicalRequest.Page = candidatePage
		var err error
		lexical, err = searcher.SearchFiles(ctx, lexicalRequest)
		if err != nil {
			return nil, nil, 0, err
		}
	} else if _, err := analytics.ValidateFileSearchFilters(request); err != nil {
		// With no filename search to validate filters, reject them before embedding can start a download.
		return nil, nil, 0, err
	}
	// Scopes without a native vector-index predicate (participants, labels,
	// multiple accounts) are applied by the candidate fetch below, so one
	// global result window can under-fill a narrow scope. Page through the
	// vector results until the scoped candidate budget is met or the result
	// set is exhausted, with a hard ceiling so a very narrow scope over a
	// huge archive stays bounded. The query embeds ONCE per pagination:
	// EmbedQueryVector consults the search service's generation-keyed
	// vector cache, so a cursor continuation reuses the vector instead of
	// paying another hosted embedding and stays stable against provider
	// nondeterminism (the generation and cache-revision guards already 409
	// on index swaps).
	var queryVector []float32
	if continuation {
		// A cursor page must reuse the exact vector page one ranked with;
		// a fresh embedding can reorder the fused results and silently
		// skip or duplicate rows across the offset boundary.
		var err error
		queryVector, err = visualService.QueryVectorForContinuation(ctx, visualQuery)
		if err != nil {
			return nil, nil, 0, err
		}
	} else {
		var err error
		queryVector, _, err = visualService.EmbedQueryVector(ctx, visualQuery)
		if err != nil {
			return nil, nil, 0, err
		}
	}
	visualQuery.QueryVector = queryVector
	const maxVisualCandidatePages = 10
	visualRanks := make(map[int64]int, visualQuery.Limit)
	var visualFiles *query.FileSearchResponse
	var visualGenerationID int64
	for page := 0; ; page++ {
		visualResult, err := visualService.Search(ctx, visualQuery)
		if err != nil {
			return nil, nil, 0, err
		}
		visualGenerationID = visualResult.GenerationID
		// Backend ranks restart at one on every cursor page; reciprocal-rank
		// fusion needs the global position, which is the insertion order
		// across the strictly score-descending pages. Each page's fetch
		// carries only its own IDs, keeping every SearchFiles call within
		// the request-size cap while results accumulate.
		newIDs := make([]int64, 0, len(visualResult.Results))
		for _, hit := range visualResult.Results {
			if _, exists := visualRanks[hit.AttachmentID]; exists {
				continue
			}
			visualRanks[hit.AttachmentID] = len(visualRanks) + 1
			newIDs = append(newIDs, hit.AttachmentID)
		}
		if len(newIDs) > 0 {
			visualRequest := request
			visualRequest.FilenameQuery = ""
			visualRequest.AttachmentIDs = newIDs
			visualRequest.Page = candidatePage
			pageFiles, err := searcher.SearchFiles(ctx, visualRequest)
			if err != nil {
				return nil, nil, 0, err
			}
			if visualFiles == nil {
				visualFiles = pageFiles
			} else {
				if visualFiles.CacheRevision != pageFiles.CacheRevision {
					return nil, nil, 0, errors.New("analytical cache changed during visual file fusion")
				}
				visualFiles.Files = append(visualFiles.Files, pageFiles.Files...)
			}
		}
		scoped := 0
		if visualFiles != nil {
			scoped = len(visualFiles.Files)
		}
		if scoped >= candidatePage.Limit || visualResult.NextCursor == "" ||
			page+1 >= maxVisualCandidatePages {
			break
		}
		visualQuery.Cursor = visualResult.NextCursor
	}
	// A no-hit visual query still needs the committed cache revision for the
	// Files cursor contract. Read one hard-filtered row and discard it.
	if lexical == nil && visualFiles == nil {
		probe := request
		probe.FilenameQuery = ""
		probe.Page = query.PageSpec{Limit: 1}
		probeResult, probeErr := searcher.SearchFiles(ctx, probe)
		if probeErr != nil {
			return nil, nil, 0, probeErr
		}
		probeResult.Files = nil
		probeResult.TotalCount = 0
		return probeResult, map[int64]FileSearchExplain{}, visualGenerationID, nil
	}
	base := lexical
	if base == nil {
		base = visualFiles
	}
	if lexical != nil && visualFiles != nil && lexical.CacheRevision != visualFiles.CacheRevision {
		return nil, nil, 0, errors.New("analytical cache changed during visual file fusion")
	}
	fused, explain := fuseFileRanks(lexical, visualFiles, visualRanks)
	total := len(fused)
	start := min(request.Page.Offset, total)
	end := min(start+request.Page.Limit, total)
	base.Files = fused[start:end]
	base.TotalCount = int64(total)
	return base, explain, visualGenerationID, nil
}

func fuseFileRanks(
	lexical *query.FileSearchResponse,
	visualFiles *query.FileSearchResponse,
	visualRanks map[int64]int,
) ([]query.FileRow, map[int64]FileSearchExplain) {
	rows := make(map[int64]query.FileRow)
	explain := make(map[int64]FileSearchExplain)
	if lexical != nil {
		for index, row := range lexical.Files {
			rank := index + 1
			rows[row.ID] = row
			explain[row.ID] = FileSearchExplain{FilenameRank: &rank, RRF: 1 / float64(60+rank)}
		}
	}
	if visualFiles != nil {
		for _, row := range visualFiles.Files {
			rank, exists := visualRanks[row.ID]
			if !exists {
				continue
			}
			rows[row.ID] = row
			entry := explain[row.ID]
			entry.VisualRank = &rank
			entry.RRF += 1 / float64(60+rank)
			explain[row.ID] = entry
		}
	}
	fused := make([]query.FileRow, 0, len(rows))
	for _, row := range rows {
		fused = append(fused, row)
	}
	slices.SortFunc(fused, func(a, b query.FileRow) int {
		if explain[a.ID].RRF > explain[b.ID].RRF {
			return -1
		}
		if explain[a.ID].RRF < explain[b.ID].RRF {
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return fused, explain
}

func fileSearchExplainFor(explain map[int64]FileSearchExplain, id int64) *FileSearchExplain {
	if explain == nil {
		return nil
	}
	value, ok := explain[id]
	if !ok {
		return nil
	}
	return &value
}

// decodeFileSearchJSON accepts the wider request envelope that a base64
// visual query image needs; both files-search request shapes carry one.
func decodeFileSearchJSON[T any](w http.ResponseWriter, r *http.Request, dst *T) bool {
	const envelopeBytes = (visual.MaxQueryImageBytes*4)/3 + (2 << 20)
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, envelopeBytes), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, dst); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid request body: "+err.Error())
		return false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Request body must contain one JSON object")
		return false
	}
	return true
}

func canonicalScopedFileSearchHash(
	request FileSearchHTTPRequest,
	scope *ExploreFilter,
	person *query.PersonFileScope,
) string {
	request.Cursor = ""
	if scope == nil && person == nil {
		return hashCanonicalValue(request, false)
	}
	return hashCanonicalValue(struct {
		Request FileSearchHTTPRequest  `json:"request"`
		Scope   *ExploreFilter         `json:"identity_scope,omitzero" nullable:"false"`
		Person  *query.PersonFileScope `json:"person_scope,omitzero" nullable:"false"`
	}{Request: request, Scope: scope, Person: person}, false)
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_id", "File ID must be a positive integer")
		return
	}
	catalog, ok := s.store.(fileMetadataCatalog)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	file, err := catalog.GetFileMetadata(r.Context(), id)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	if file == nil {
		apiwire.WriteError(w, http.StatusNotFound, "file_not_found", "File not found")
		return
	}
	state, _ := fileContentState(*file)
	available := false
	if state == FileContentUnverified {
		content, _, err := s.openFileContent(r.Context(), *file)
		if errors.Is(err, os.ErrNotExist) {
			state, available = FileContentMissingBlob, false
		} else if err != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to open file content")
			return
		} else {
			_ = content.Close()
			state, available = FileContentLocal, true
		}
	}
	apiwire.WriteJSON(w, http.StatusOK, FileMetadataResponse{
		ID: file.ID, MessageID: file.MessageID, MessageType: file.MessageType, ConversationID: file.ConversationID,
		EntryKey: fileEntryKey(*file),
		Filename: file.Filename, MimeType: file.MimeType, Size: file.Size,
		ContentHash: file.ContentHash, URL: file.URL, ContentState: state, ContentAvailable: available, Docbank: file.Docbank,
	})
}

func (s *Server) handleGetFileContent(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_id", "File ID must be a positive integer")
		return
	}
	catalog, ok := s.store.(fileMetadataCatalog)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	file, err := catalog.GetFileMetadata(r.Context(), id)
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "file_metadata_unavailable", "Authoritative file metadata is unavailable")
		return
	}
	if file == nil {
		apiwire.WriteError(w, http.StatusNotFound, "file_not_found", "File not found")
		return
	}
	if file.URL != "" || file.ContentHash == "" {
		apiwire.WriteError(w, http.StatusNotFound, "file_content_unavailable", "File content is not available")
		return
	}
	content, length, err := s.openFileContent(r.Context(), *file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			apiwire.WriteError(w, http.StatusNotFound, "file_content_unavailable", "File content is not available")
			return
		}
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to open file content")
		return
	}
	contentType := file.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", contentDisposition(file.Filename))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, copyErr := io.Copy(w, content)
	if err := errors.Join(copyErr, content.Close()); err != nil {
		s.logger.Error("failed to stream file", "error", err, "file_id", id)
	}
}

// fileEntryKey builds the canonical explore entry key of the attachment's
// containing item through the same classification the explore engine renders
// in SQL, so metadata-only deep links can match a listed entry exactly.
func fileEntryKey(file store.FileMetadata) string {
	return query.EntryKeyFacts{
		SourceID: file.SourceID, SourceMessageID: file.SourceMessageID,
		MessageID: file.MessageID, ConversationID: file.ConversationID,
		MessageType: file.MessageType, ConversationType: file.ConversationType,
	}.EntryKey()
}

// openFileContent resolves attachment bytes hash-first: the packed CAS blob
// store, then the loose content-addressed path, then the recorded storage
// path kept by legacy loose rows. The caller must have already excluded
// URL-backed and hash-less rows.
func (s *Server) openFileContent(ctx context.Context, file store.FileMetadata) (io.ReadCloser, int64, error) {
	var content io.ReadCloser
	var length int64
	err := os.ErrNotExist
	if s.blobStore != nil {
		content, length, err = s.blobStore.OpenStream(ctx, file.ContentHash)
	}
	if errors.Is(err, os.ErrNotExist) {
		content, length, err = openLooseAttachmentContent(s.cfg.AttachmentsDir(), file.ContentHash, "")
	}
	if errors.Is(err, os.ErrNotExist) && file.StoragePath != "" {
		content, length, err = openLooseAttachmentContent(s.cfg.AttachmentsDir(), file.ContentHash, file.StoragePath)
	}
	return content, length, err
}

// fileContentState classifies list rows from their metadata. Details check whether storage can be opened.
func fileContentState(file store.FileMetadata) (FileContentState, *bool) {
	if file.URL != "" {
		return FileContentURLOnly, new(false)
	}
	if file.ContentHash == "" {
		return FileContentMetadataOnly, new(false)
	}
	return FileContentUnverified, nil
}
