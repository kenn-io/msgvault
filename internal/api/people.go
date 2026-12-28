package api

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
)

type IdentitySearchSort struct {
	Field     string `json:"field" enum:"activity_count,latest_at,display_label"`
	Direction string `json:"direction" enum:"asc,desc"`
}

type IdentitySearchHTTPRequest struct {
	Predicate     ExploreHTTPRequest `json:"predicate"`
	IdentityQuery string             `json:"identity_query,omitempty"`
	Sort          IdentitySearchSort `json:"sort"`
	Cursor        string             `json:"cursor,omitempty"`
	Limit         int                `json:"limit,omitzero" minimum:"0" maximum:"500"`
}

type ParticipantSearchHTTPResponse struct {
	Rows                []query.PersonSummary  `json:"rows"`
	TotalCount          int64                  `json:"total_count"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	NextCursor          string                 `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type DomainSearchHTTPResponse struct {
	Rows                []query.DomainSummary  `json:"rows"`
	TotalCount          int64                  `json:"total_count"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	NextCursor          string                 `json:"next_cursor,omitempty"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type ParticipantContextSummaryHTTPResponse struct {
	Summary             query.PersonSummary    `json:"summary"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type DomainContextSummaryHTTPResponse struct {
	Summary             query.DomainSummary    `json:"summary"`
	CacheRevision       string                 `json:"cache_revision"`
	SearchProvenance    query.SearchProvenance `json:"search_provenance"`
	CandidateSnapshotID string                 `json:"candidate_snapshot_id,omitempty"`
}

type identitySearchPrepared struct {
	predicate   explorePrepared
	sort        query.SortSpec
	offset      int
	requestHash string
	cursor      exploreCursor
	search      query.SearchSpec
	snapshotID  string
}

var domainFactPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)

func registerParticipantRoutes(api huma.API) {
	registerParticipantCompletionRoute(api)
	registerExploreRoute[IdentitySearchHTTPRequest, ParticipantSearchHTTPResponse](
		api, "searchParticipants", "/participants/search", "Search observed participant clusters", withServer((*Server).handleSearchParticipants),
	)
	getParticipantOp := rawAPIV1Operation("getParticipant", http.MethodGet, "/participants/{id}", "Get one observed participant cluster")
	getParticipantOp.Parameters = append(getParticipantOp.Parameters,
		apiwire.QueryBooleanParam("include_sender_ceiling", "Include sender_class_ceiling and sender_class_ceiling_basis (defaults to true)"))
	getParticipantOp.Responses = apiwire.JSONResponsesFor[query.PersonSummary](api)
	getParticipantOp.Responses[apiwire.HTTPStatusKey(http.StatusServiceUnavailable)] = exploreUnavailableResponseFor(api)
	apiwire.RegisterRawRoute(api, getParticipantOp, withServer((*Server).handleGetParticipant))
	registerAnalyticalDetailRoute[query.PersonInboxResponse](
		api, "listParticipantInboxes", http.MethodGet, "/participants/{id}/inboxes", "List one participant cluster's messaging inboxes", withServer((*Server).handleParticipantInboxes),
	)
	registerExploreRoute[ExploreHTTPRequest, ParticipantContextSummaryHTTPResponse](
		api, "getParticipantContextSummary", "/participants/{id}/summary", "Get one participant cluster's contextual analytical summary", withServer((*Server).handleParticipantContextSummary),
	)
	registerExploreRoute[ExploreHTTPRequest, ExploreHTTPResponse](
		api, "getParticipantTimeline", "/participants/{id}/timeline", "Get one participant cluster's canonical activity timeline", withServer((*Server).handleParticipantTimeline),
	)
	registerExploreRoute[IdentitySearchHTTPRequest, DomainSearchHTTPResponse](
		api, "searchDomains", "/domains/search", "Search analytical domains", withServer((*Server).handleSearchDomains),
	)
	registerAnalyticalDetailRoute[query.DomainSummary](
		api, "getDomain", http.MethodGet, "/domains/{domain}", "Get one analytical domain", withServer((*Server).handleGetDomain),
	)
	registerExploreRoute[ExploreHTTPRequest, DomainContextSummaryHTTPResponse](
		api, "getDomainContextSummary", "/domains/{domain}/summary", "Get one domain's contextual analytical summary", withServer((*Server).handleDomainContextSummary),
	)
	registerExploreRoute[ExploreHTTPRequest, ExploreHTTPResponse](
		api, "getDomainTimeline", "/domains/{domain}/timeline", "Get one domain's canonical activity timeline", withServer((*Server).handleDomainTimeline),
	)
}

func registerAnalyticalDetailRoute[Resp any](
	api huma.API,
	operationID, method, path, summary string,
	handler http.HandlerFunc,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = apiwire.JSONResponsesFor[Resp](api)
	op.Responses[apiwire.HTTPStatusKey(http.StatusServiceUnavailable)] = exploreUnavailableResponseFor(api)
	apiwire.RegisterRawRoute(api, op, handler)
}

func (s *Server) handleSearchParticipants(w http.ResponseWriter, r *http.Request) {
	var request IdentitySearchHTTPRequest
	prepared, ok := s.prepareIdentitySearch(w, r, &request)
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := analyzer.SearchPeople(r.Context(), query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: prepared.predicate.query.Context, Search: prepared.search},
		Query:   strings.TrimSpace(request.IdentityQuery), Sort: prepared.sort,
		Page: query.PageSpec{Limit: request.Limit, Offset: prepared.offset},
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if request.Cursor != "" && prepared.cursor.Revision != result.CacheRevision {
		apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
		return
	}
	ids := make([]int64, len(result.Rows))
	for index, row := range result.Rows {
		ids[index] = row.ID
	}
	shared := s.sharedProfiles(r.Context(), ids, false)
	for index := range result.Rows {
		result.Rows[index].SharedProfile = shared[result.Rows[index].ID]
	}
	response := ParticipantSearchHTTPResponse{Rows: result.Rows, TotalCount: result.TotalCount, CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: prepared.snapshotID}
	if next := prepared.offset + len(result.Rows); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{Offset: next, Request: prepared.requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(prepared.search), Snapshot: prepared.snapshotID})
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) handleSearchDomains(w http.ResponseWriter, r *http.Request) {
	var request IdentitySearchHTTPRequest
	prepared, ok := s.prepareIdentitySearch(w, r, &request)
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := analyzer.SearchDomains(r.Context(), query.DomainSearchRequest{
		Explore: query.ExploreRequest{Context: prepared.predicate.query.Context, Search: prepared.search},
		Query:   strings.TrimSpace(request.IdentityQuery), Sort: prepared.sort,
		Page: query.PageSpec{Limit: request.Limit, Offset: prepared.offset},
	})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if request.Cursor != "" && prepared.cursor.Revision != result.CacheRevision {
		apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; restart pagination")
		return
	}
	response := DomainSearchHTTPResponse{Rows: result.Rows, TotalCount: result.TotalCount, CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: prepared.snapshotID}
	if next := prepared.offset + len(result.Rows); next < int(result.TotalCount) {
		response.NextCursor = s.encodeExploreCursor(exploreCursor{Offset: next, Request: prepared.requestHash, Revision: result.CacheRevision,
			SearchRevision: exploreResolvedSearchRevision(prepared.search), Snapshot: prepared.snapshotID})
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) prepareIdentitySearch(w http.ResponseWriter, r *http.Request, request *IdentitySearchHTTPRequest) (identitySearchPrepared, bool) {
	if !decodeExploreJSON(w, r, request) {
		return identitySearchPrepared{}, false
	}
	if len(request.Predicate.Grouping) > 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_identity_predicate", "identity search does not accept grouping")
		return identitySearchPrepared{}, false
	}
	request.Predicate.Cursor = ""
	prepared, err := s.prepareResolvedExplorePredicate(r.Context(), request.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_identity_predicate")
		return identitySearchPrepared{}, false
	}
	if request.Limit == 0 {
		request.Limit = exploreDefaultLimit
	}
	if request.Limit < 1 || request.Limit > exploreMaxLimit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be between 1 and %d", exploreMaxLimit))
		return identitySearchPrepared{}, false
	}
	request.IdentityQuery = strings.TrimSpace(request.IdentityQuery)
	request.Sort.Field = strings.ToLower(strings.TrimSpace(request.Sort.Field))
	request.Sort.Direction = strings.ToLower(strings.TrimSpace(request.Sort.Direction))
	if request.Sort.Field == "" {
		request.Sort = IdentitySearchSort{Field: "activity_count", Direction: apiSortDirectionDesc}
	}
	if !slices.Contains([]string{"activity_count", "latest_at", "display_label"}, request.Sort.Field) ||
		!slices.Contains([]string{"asc", apiSortDirectionDesc}, request.Sort.Direction) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_sort", "unknown identity sort field or direction")
		return identitySearchPrepared{}, false
	}
	request.Predicate = prepared.request
	canonical := *request
	canonical.Cursor = ""
	requestHash := hashCanonicalValue(canonical, false)
	offset, ok := s.parseExploreCursor(w, request.Cursor, requestHash)
	if !ok {
		return identitySearchPrepared{}, false
	}
	cursor, searchSpec, snapshotID, ok := s.resolvePagedExploreSearch(r.Context(), w, request.Cursor, prepared.request)
	if !ok {
		return identitySearchPrepared{}, false
	}
	return identitySearchPrepared{predicate: prepared, sort: query.SortSpec{Field: request.Sort.Field, Direction: request.Sort.Direction},
		offset: offset, requestHash: requestHash, cursor: cursor, search: searchSpec, snapshotID: snapshotID}, true
}

func (s *Server) handleGetParticipant(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveParticipantPathID(w, r)
	if !ok {
		return
	}
	includeSenderCeiling := true
	if parsed, present, err := apiwire.QueryBool(r, "include_sender_ceiling"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if present {
		includeSenderCeiling = parsed
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	members := s.clusterMemberIDs(id)
	person, err := analyzer.GetPerson(r.Context(), id, query.Context{}, members)
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if person == nil {
		apiwire.WriteError(w, http.StatusNotFound, "participant_not_found", "Participant cluster not found")
		return
	}
	s.attachPersonCluster(person, id, members)
	if identityStore, ok := s.store.(ParticipantIdentityContextStore); ok {
		identityIDs := members
		if len(identityIDs) == 0 {
			identityIDs = []int64{id}
		}
		details, err := identityStore.GetFullParticipantIdentityContext(r.Context(), identityIDs)
		if err != nil {
			s.logger.Warn("participant identity context lookup failed", "error", err, "participant_id", id)
		} else {
			enrichIdentityContext(person, details)
		}
	}
	s.attachPersonProfile(r.Context(), person, id, members)
	if includeSenderCeiling {
		s.fillParticipantSenderCeiling(r.Context(), person, id)
	}
	apiwire.WriteJSON(w, http.StatusOK, person)
}

// attachPersonProfile sets person.Profile to the durable curated person
// covering id's identity cluster, when one has been promoted. Like
// clusterMemberIDs, a missing capability or a lookup failure degrades to no
// profile rather than failing the detail request.
func (s *Server) attachPersonProfile(
	ctx context.Context, person *query.PersonSummary, id int64, members []int64,
) {
	profiles, ok := s.store.(directory.PersonProfileStore)
	if !ok {
		return
	}
	if len(members) == 0 {
		members = []int64{id}
	}
	profile, err := profiles.PersonForParticipantsContext(ctx, members)
	if err != nil {
		s.logger.Error("person profile lookup failed", "error", err, "participant_id", id)
		return
	}
	if profile == nil {
		return
	}
	person.Profile = &query.PersonProfile{
		ID: profile.ID, DisplayName: profile.DisplayName, Revision: profile.Revision,
	}
}

// clusterMemberIDs returns id's sorted cluster member IDs, or nil if the
// store has no ClusterLookupStore capability, the lookup fails, or id is
// unlinked (fewer than two members) — in every one of those cases the
// caller (person detail, person-scoped files search) stays scoped to id
// alone, matching pre-cluster-aware behavior. Errors are swallowed here
// rather than failing the request: an unavailable cluster lookup must
// degrade to unlinked, not break the whole endpoint.
func (s *Server) clusterMemberIDs(id int64) []int64 {
	lookup, ok := s.store.(ClusterLookupStore)
	if !ok {
		return nil
	}
	members, err := lookup.ClusterMembers(id)
	if err != nil || len(members) < 2 {
		return nil
	}
	return members
}

// attachPersonCluster sets person.Cluster from the store's edge graph when
// id is linked (members has ≥2 entries, as returned by clusterMemberIDs).
// Canonical is members[0]: ClusterMembers returns members sorted ascending,
// and the store's link-graph convention roots every cluster at its smallest
// member ID (see ParticipantClusters/rebuildClusterAsStar in
// internal/store/participant_links.go).
func (s *Server) attachPersonCluster(person *query.PersonSummary, id int64, members []int64) {
	if len(members) < 2 {
		return
	}
	lookup, ok := s.store.(ClusterLookupStore)
	if !ok {
		return
	}
	edges, err := lookup.ClusterEdges(id)
	if err != nil {
		s.logger.Error("cluster edges lookup failed", "error", err, "participant_id", id)
		return
	}
	clusterEdges := make([]query.PersonClusterEdge, 0, len(edges))
	for _, e := range edges {
		clusterEdges = append(clusterEdges, query.PersonClusterEdge{ParticipantA: e.A, ParticipantB: e.B})
	}
	person.Cluster = &query.PersonCluster{CanonicalID: members[0], MemberIDs: members, Edges: clusterEdges}
}

func (s *Server) handleParticipantContextSummary(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveParticipantPathID(w, r)
	if !ok {
		return
	}
	explore, snapshotID, ok := s.prepareIdentitySummary(w, r)
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	// Scope the summary to the whole identity cluster so alias-owned
	// activity counts, matching the person detail, timeline, and files
	// search for the same identity.
	result, err := analyzer.GetPersonSummary(r.Context(), id, explore, s.clusterMemberIDs(id))
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if result == nil || len(result.Rows) == 0 {
		apiwire.WriteError(w, http.StatusNotFound, "participant_not_found", "Participant cluster not found in the active analytical context")
		return
	}
	s.fillParticipantSenderCeiling(r.Context(), &result.Rows[0], id)
	apiwire.WriteJSON(w, http.StatusOK, ParticipantContextSummaryHTTPResponse{Summary: result.Rows[0], CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID})
}

func (s *Server) handleGetDomain(w http.ResponseWriter, r *http.Request) {
	domain, ok := domainPathFactSuffix(w, r, "")
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := analyzer.GetDomain(r.Context(), domain, query.Context{})
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if result == nil {
		apiwire.WriteError(w, http.StatusNotFound, "domain_not_found", "Domain not found")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, result)
}

func (s *Server) handleDomainContextSummary(w http.ResponseWriter, r *http.Request) {
	domain, ok := domainPathFactSuffix(w, r, "/summary")
	if !ok {
		return
	}
	explore, snapshotID, ok := s.prepareIdentitySummary(w, r)
	if !ok {
		return
	}
	analyzer, ok := s.queryEngineForContext(r.Context()).(query.PeopleAnalyzer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return
	}
	result, err := analyzer.GetDomainSummary(r.Context(), domain, explore)
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return
	}
	if result == nil || len(result.Rows) == 0 {
		apiwire.WriteError(w, http.StatusNotFound, "domain_not_found", "Domain not found in the active analytical context")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, DomainContextSummaryHTTPResponse{Summary: result.Rows[0], CacheRevision: result.CacheRevision,
		SearchProvenance: result.SearchProvenance, CandidateSnapshotID: snapshotID})
}

func (s *Server) prepareIdentitySummary(w http.ResponseWriter, r *http.Request) (query.ExploreRequest, string, bool) {
	var request ExploreHTTPRequest
	if !decodeExploreJSON(w, r, &request) {
		return query.ExploreRequest{}, "", false
	}
	if len(request.Grouping) > 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_identity_predicate", "identity summary does not accept grouping")
		return query.ExploreRequest{}, "", false
	}
	prepared, err := s.prepareResolvedExplorePredicate(r.Context(), request)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_identity_predicate")
		return query.ExploreRequest{}, "", false
	}
	searchSpec, snapshotID, ok := s.resolveExploreSearch(r.Context(), w, prepared.request)
	if !ok || !requireCompleteCandidatePool(w, searchSpec) {
		return query.ExploreRequest{}, "", false
	}
	return query.ExploreRequest{Context: prepared.query.Context, Search: searchSpec}, snapshotID, true
}

func (s *Server) handleParticipantTimeline(w http.ResponseWriter, r *http.Request) {
	id, ok := positiveParticipantPathID(w, r)
	if !ok {
		return
	}
	// Scope the timeline to the whole identity cluster so alias-owned
	// activity appears, matching the person summary and files search.
	members := s.clusterMemberIDs(id)
	if len(members) == 0 {
		members = []int64{id}
	}
	values := make([]string, len(members))
	for i, member := range members {
		values[i] = strconv.FormatInt(member, 10)
	}
	s.forwardIdentityTimeline(w, r, ExploreFilter{Dimension: exploreFilterParticipant, Values: values})
}

func (s *Server) handleDomainTimeline(w http.ResponseWriter, r *http.Request) {
	domain, ok := domainPathFact(w, r, true)
	if !ok {
		return
	}
	s.forwardIdentityTimeline(w, r, ExploreFilter{Dimension: exploreFilterDomain, Values: []string{domain}})
}

func (s *Server) forwardIdentityTimeline(w http.ResponseWriter, r *http.Request, exact ExploreFilter) {
	s.handleExploreWithScope(w, r, &exact)
}

func positiveParticipantPathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimPrefix(r.URL.Path, "/api/v1/participants/")
	raw = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(raw, "/files/search"), "/inboxes"), "/timeline"), "/summary")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", "participant ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func domainPathFact(w http.ResponseWriter, r *http.Request, timeline bool) (string, bool) {
	suffix := ""
	if timeline {
		suffix = "/timeline"
	}
	return domainPathFactSuffix(w, r, suffix)
}

func domainPathFactSuffix(w http.ResponseWriter, r *http.Request, suffix string) (string, bool) {
	raw := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/domains/"), suffix)
	domain := strings.ToLower(strings.TrimSpace(raw))
	if len(domain) == 0 || len(domain) > 253 || !domainFactPattern.MatchString(domain) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_domain", "domain must be an exact normalized domain fact")
		return "", false
	}
	return domain, true
}
