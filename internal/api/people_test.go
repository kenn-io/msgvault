package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type peopleAPIEngine struct {
	*querytest.MockEngine

	peopleRequest        query.PersonSearchRequest
	peopleResult         *query.PersonSearchResponse
	personSummaryRequest query.ExploreRequest
	personSummaryMembers []int64
	personSummaryResult  *query.PersonSearchResponse
	domainRequest        query.DomainSearchRequest
	domainResult         *query.DomainSearchResponse
	domainSummaryRequest query.ExploreRequest
	domainSummaryResult  *query.DomainSearchResponse
	person               *query.PersonSummary
	personClusterMembers []int64
	domain               *query.DomainSummary
	groupRequest         query.ExploreGroupRequest
	groupResult          *query.ExploreGroupResponse
	timeline             query.ExploreRequest
	timelineResult       *query.ExploreResponse
	peopleErr            error
	completionRequest    query.PeopleCompletionRequest
	completionResult     *query.PeopleCompletionResponse
	completionErr        error
}

func (e *peopleAPIEngine) SearchPeople(_ context.Context, request query.PersonSearchRequest) (*query.PersonSearchResponse, error) {
	e.peopleRequest = request
	return e.peopleResult, e.peopleErr
}

func (e *peopleAPIEngine) CompletePeople(
	_ context.Context, request query.PeopleCompletionRequest,
) (*query.PeopleCompletionResponse, error) {
	e.completionRequest = request
	return e.completionResult, e.completionErr
}

func (e *peopleAPIEngine) GetPerson(_ context.Context, _ int64, _ query.Context, clusterMemberIDs []int64) (*query.PersonSummary, error) {
	e.personClusterMembers = clusterMemberIDs
	return e.person, e.peopleErr
}

func (e *peopleAPIEngine) GetPersonSummary(_ context.Context, _ int64, request query.ExploreRequest, clusterMemberIDs []int64) (*query.PersonSearchResponse, error) {
	e.personSummaryRequest = request
	e.personSummaryMembers = clusterMemberIDs
	return e.personSummaryResult, e.peopleErr
}

func (e *peopleAPIEngine) SearchDomains(_ context.Context, request query.DomainSearchRequest) (*query.DomainSearchResponse, error) {
	e.domainRequest = request
	return e.domainResult, e.peopleErr
}

func (e *peopleAPIEngine) GetDomain(_ context.Context, _ string, _ query.Context) (*query.DomainSummary, error) {
	return e.domain, e.peopleErr
}

func (e *peopleAPIEngine) GetDomainSummary(_ context.Context, _ string, request query.ExploreRequest) (*query.DomainSearchResponse, error) {
	e.domainSummaryRequest = request
	return e.domainSummaryResult, e.peopleErr
}

func (e *peopleAPIEngine) Explore(_ context.Context, request query.ExploreRequest) (*query.ExploreResponse, error) {
	e.timeline = request
	return e.timelineResult, e.peopleErr
}

func (e *peopleAPIEngine) ExploreCoverage(context.Context, query.ExploreCoverageRequest, func([]int64) error) (*query.ExploreCoverageResult, error) {
	return &query.ExploreCoverageResult{}, e.peopleErr
}

func (e *peopleAPIEngine) ExploreGroups(_ context.Context, request query.ExploreGroupRequest) (*query.ExploreGroupResponse, error) {
	e.groupRequest = request
	if e.groupResult != nil {
		return e.groupResult, e.peopleErr
	}
	return &query.ExploreGroupResponse{}, e.peopleErr
}

func (e *peopleAPIEngine) ExploreSelectionStats(context.Context, query.ExploreSelectionRequest) (*query.ExploreSelectionStats, error) {
	return &query.ExploreSelectionStats{}, e.peopleErr
}

func (e *peopleAPIEngine) ExploreFiles(context.Context, query.ExploreFilesRequest) (*query.ExploreFilesResponse, error) {
	return &query.ExploreFilesResponse{}, e.peopleErr
}

func (e *peopleAPIEngine) ExploreMatchCounts(context.Context, query.ExploreMatchCountsRequest) (*query.ExploreMatchCountsResponse, error) {
	return &query.ExploreMatchCountsResponse{}, e.peopleErr
}

func newPeopleAPIServer(engine *peopleAPIEngine) *Server {
	return newPeopleAPIServerWithStore(engine, &mockStore{})
}

func newPeopleAPIServerWithStore(engine *peopleAPIEngine, store MessageStore) *Server {
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store, Engine: engine, Logger: testLogger(),
	})
}

func TestPeopleSearchResolvesCanonicalFullTextCandidatesAndReturnsAuthority(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, peopleResult: &query.PersonSearchResponse{
		Rows: []query.PersonSummary{{ID: 12, DisplayLabel: "Shared Name"}}, TotalCount: 1,
		CacheRevision: "cache-people", SearchProvenance: query.SearchProvenance{LexicalIndexRevision: "resolved"},
	}}
	store := &mockStore{messages: []APIMessage{{ID: 42}}, total: 1}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/search", bytes.NewBufferString(`{
		"predicate":{"query":"needle","search_mode":"full_text"},
		"identity_query":"Shared Name","limit":25
	}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	newPeopleAPIServerWithStore(engine, store).Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal(query.SearchFullText, engine.peopleRequest.Explore.Search.Mode)
	assertions.Equal([]int64{42}, engine.peopleRequest.Explore.Search.CandidateMessageIDs)
	assertions.NotEmpty(engine.peopleRequest.Explore.Search.LexicalIndexRevision)
	var body ParticipantSearchHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&body))
	assertions.Equal(query.SearchProvenance{LexicalIndexRevision: "resolved"}, body.SearchProvenance)
}

func TestPeopleAdaptersResolveIdentityFilterOncePerRequest(t *testing.T) {
	t.Parallel()
	t.Run("search", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/participants/search", `{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]},
			"limit":25
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body ParticipantSearchHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		assertions.Equal(int64(2), body.TotalCount)
		assertions.Equal(1, fixture.store.resolveCalls)
	})

	t.Run("summary", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/participants/1/summary", `{
			"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body ParticipantContextSummaryHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		assertions.Equal(int64(1), body.Summary.ActivityCount)
		assertions.Equal(1, fixture.store.resolveCalls)
	})
}

func TestPeopleSearchNamesUnavailableSemanticAuthorityWithoutFallback(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, peopleResult: &query.PersonSearchResponse{
		Rows: []query.PersonSummary{{ID: 11}}, TotalCount: 1, CacheRevision: "cache",
	}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/search", bytes.NewBufferString(`{
		"predicate":{"query":"needle","search_mode":"semantic"},"limit":25
	}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	newPeopleAPIServer(engine).Router().ServeHTTP(response, request)

	assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), "vector_not_enabled")
	assertions.Empty(engine.peopleRequest.Explore.Search.Mode, "unavailable semantic search must not call DuckDB with a broadened predicate")
}

func TestContextualSummaryPOSTsCarryCanonicalSearchAndReturnNamed404(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{},
		personSummaryResult: &query.PersonSearchResponse{Rows: []query.PersonSummary{{ID: 11, DisplayLabel: "Person", ActivityCount: 1, MeetingCount: 4}}, CacheRevision: "cache-person", SearchProvenance: query.SearchProvenance{LexicalIndexRevision: "person-rev"}},
		domainSummaryResult: &query.DomainSearchResponse{Rows: []query.DomainSummary{}, CacheRevision: "cache-domain"},
	}
	store := &mockStore{messages: []APIMessage{{ID: 42}}, total: 1}
	srv := newPeopleAPIServerWithStore(engine, store)
	body := `{"query":"needle","search_mode":"full_text","filters":[{"dimension":"source","values":["7"]}]}`

	person := httptest.NewRecorder()
	personRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/11/summary", bytes.NewBufferString(body))
	personRequest.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(person, personRequest)
	requirements.Equal(http.StatusOK, person.Code, person.Body.String())
	assertions.Equal([]int64{7}, engine.personSummaryRequest.Context.SourceIDs)
	assertions.Equal([]int64{42}, engine.personSummaryRequest.Search.CandidateMessageIDs)
	var personBody ParticipantContextSummaryHTTPResponse
	requirements.NoError(json.NewDecoder(person.Body).Decode(&personBody))
	assertions.Equal(int64(1), personBody.Summary.ActivityCount)
	assertions.Equal(int64(4), personBody.Summary.MeetingCount)
	assertions.Equal(query.SearchProvenance{LexicalIndexRevision: "person-rev"}, personBody.SearchProvenance)

	domain := httptest.NewRecorder()
	domainRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/domains/example.com/summary", bytes.NewBufferString(body))
	domainRequest.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(domain, domainRequest)
	assertions.Equal(http.StatusNotFound, domain.Code, domain.Body.String())
	assertions.Contains(domain.Body.String(), "domain_not_found")
}

func TestPeopleSearchForwardsCanonicalContextAndNeverAcceptsNameAsIdentity(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	when := time.Date(2026, 7, 19, 10, 0, 0, 0, time.UTC)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, peopleResult: &query.PersonSearchResponse{
		Rows: []query.PersonSummary{
			{ID: 11, DisplayLabel: "Shared Name", ActivityCount: 2, FirstAt: when, LastAt: when},
			{ID: 12, DisplayLabel: "Shared Name", ActivityCount: 1, FirstAt: when, LastAt: when},
		}, TotalCount: 2, CacheRevision: "cache-people",
	}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/search", bytes.NewBufferString(`{
		"predicate":{"filters":[{"dimension":"source","values":["7"]}]},
		"identity_query":" Shared Name ","sort":{"field":"display_label","direction":"asc"},"limit":25
	}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	newPeopleAPIServer(engine).Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result ParticipantSearchHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&result))
	requirements.Len(result.Rows, 2)
	assertions.NotEqual(result.Rows[0].ID, result.Rows[1].ID)
	assertions.Equal([]int64{7}, engine.peopleRequest.Explore.Context.SourceIDs)
	assertions.Equal("Shared Name", engine.peopleRequest.Query)
	assertions.Equal(query.SortSpec{Field: "display_label", Direction: "asc"}, engine.peopleRequest.Sort)
}

func TestPeopleSearchSerializesRelationshipTemperatureSummary(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	when := time.Date(2026, 7, 19, 10, 0, 0, 0, time.UTC)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, peopleResult: &query.PersonSearchResponse{
		Rows: []query.PersonSummary{{
			ID: 11, DisplayLabel: "Person", ActivityCount: 3,
			CurrentRelationshipTemperature: 62,
			PeakRelationshipTemperature:    97,
			PeakRelationshipYear:           2018,
			FirstAt:                        when, LastAt: when,
		}}, TotalCount: 1, CacheRevision: "cache-people",
	}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/search",
		bytes.NewBufferString(`{"identity_query":"Person","limit":25}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	newPeopleAPIServer(engine).Router().ServeHTTP(response, request)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ParticipantSearchHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(body.Rows, 1)
	assert.Equal(62, body.Rows[0].CurrentRelationshipTemperature)
	assert.Equal(97, body.Rows[0].PeakRelationshipTemperature)
	assert.Equal(2018, body.Rows[0].PeakRelationshipYear)
}

func TestPersonDetailAndTimelineRequireDurablePositiveID(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	when := time.Date(2026, 7, 19, 10, 0, 0, 0, time.UTC)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{},
		person:         &query.PersonSummary{ID: 11, DisplayLabel: "Person", FirstAt: when, LastAt: when},
		timelineResult: &query.ExploreResponse{Rows: []query.EntryRow{{Key: "source:1:message:1", OccurredAt: when}}, TotalCount: 1, CacheRevision: "cache-timeline"},
	}
	srv := newPeopleAPIServerWithStore(engine, &mockStore{messages: []APIMessage{{ID: 42}}, total: 1})

	detail := httptest.NewRecorder()
	srv.Router().ServeHTTP(detail, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/11", nil))
	requirements.Equal(http.StatusOK, detail.Code, detail.Body.String())

	timeline := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/11/timeline", bytes.NewBufferString(`{"query":"needle","search_mode":"full_text","limit":25}`))
	request.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(timeline, request)
	requirements.Equal(http.StatusOK, timeline.Code, timeline.Body.String())
	assertions.Equal([]int64{11}, engine.timeline.Context.ParticipantIDs)
	assertions.Equal([]int64{42}, engine.timeline.Search.CandidateMessageIDs)
	assertions.NotEmpty(engine.timeline.Search.LexicalIndexRevision)
	assertions.Equal(query.PageSpec{Limit: 25}, engine.timeline.Page)

	for _, path := range []string{"/api/v1/participants/0", "/api/v1/participants/name", "/api/v1/participants/-4/timeline"} {
		method := http.MethodGet
		var body *bytes.Buffer
		if path[len(path)-9:] == "/timeline" {
			method, body = http.MethodPost, bytes.NewBufferString(`{}`)
		} else {
			body = bytes.NewBuffer(nil)
		}
		response := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, path, body)
		req.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(response, req)
		assertions.Equal(http.StatusBadRequest, response.Code, path)
	}
}

func TestDomainEndpointsNormalizeExactDomainAndRejectAmbiguousOrSQLLikeValues(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	when := time.Date(2026, 7, 19, 10, 0, 0, 0, time.UTC)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{},
		domain:         &query.DomainSummary{Domain: "example.com", ActivityCount: 2, FirstAt: when, LastAt: when},
		domainResult:   &query.DomainSearchResponse{Rows: []query.DomainSummary{{Domain: "example.com", FirstAt: when, LastAt: when}}, TotalCount: 1, CacheRevision: "cache-domains"},
		timelineResult: &query.ExploreResponse{Rows: []query.EntryRow{}, CacheRevision: "cache-timeline"},
	}
	srv := newPeopleAPIServer(engine)

	detail := httptest.NewRecorder()
	srv.Router().ServeHTTP(detail, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/domains/EXAMPLE.COM", nil))
	requirements.Equal(http.StatusOK, detail.Code, detail.Body.String())

	timeline := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/domains/EXAMPLE.COM/timeline", bytes.NewBufferString(`{}`))
	request.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(timeline, request)
	requirements.Equal(http.StatusOK, timeline.Code, timeline.Body.String())
	assertions.Equal([]string{"example.com"}, engine.timeline.Context.Domains)

	for _, path := range []string{"/api/v1/domains/%20", "/api/v1/domains/example.com%20OR%201=1"} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		assertions.Equal(http.StatusBadRequest, response.Code, path)
	}
}

// TestGetPersonComposesClusterBlockFromStoreForLinkedParticipant covers the
// handler-level composition documented in ClusterLookupStore and
// handleGetParticipant: for a linked participant, the handler must resolve
// cluster membership from a real store (not a mock), forward every member
// ID to the query layer so identifiers span the whole cluster, and attach a
// PersonCluster with the canonical ID and every store-owned edge.
func TestGetPersonComposesClusterBlockFromStoreForLinkedParticipant(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("primary@example.com", "Primary", "example.com")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("secondary@example.com", "Secondary", "example.com")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)

	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, person: &query.PersonSummary{
		ID: primary, DisplayLabel: "Primary",
		Identifiers: []query.PersonIdentifier{
			{Type: "email", Value: "primary@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: primary},
			{Type: "email", Value: "secondary@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: secondary},
		},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/participants/%d", primary), nil))
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.ElementsMatch([]int64{primary, secondary}, engine.personClusterMembers,
		"the handler must resolve cluster membership from the store and forward it to the query layer")

	var body query.PersonSummary
	requirements.NoError(json.NewDecoder(response.Body).Decode(&body))
	requirements.NotNil(body.Cluster, "a linked participant's detail must carry a cluster block")
	lo, hi := min(primary, secondary), max(primary, secondary)
	assertions.Equal(lo, body.Cluster.CanonicalID, "canonical ID is the cluster's smallest member")
	assertions.ElementsMatch([]int64{primary, secondary}, body.Cluster.MemberIDs)
	assertions.Equal([]query.PersonClusterEdge{{
		ParticipantA: lo, ParticipantB: hi,
		LinkOrigin: &query.PersonClusterLinkOrigin{Kind: "manual"},
	}}, body.Cluster.Edges)
	requirements.Len(body.Identifiers, 2, "identifiers must span every cluster member")
	byParticipant := map[int64]string{}
	for _, identifier := range body.Identifiers {
		byParticipant[identifier.ParticipantID] = identifier.Value
	}
	assertions.Equal("primary@example.com", byParticipant[primary])
	assertions.Equal("secondary@example.com", byParticipant[secondary])
}

// TestGetPersonOmitsClusterBlockForUnlinkedParticipant is the negative case:
// an unlinked participant's detail must not carry a Cluster block, and the
// handler must not widen the query-layer call with a member list.
func TestGetPersonOmitsClusterBlockForUnlinkedParticipant(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	solo, err := st.EnsureParticipant("solo@example.com", "Solo", "example.com")
	requirements.NoError(err)

	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, person: &query.PersonSummary{ID: solo, DisplayLabel: "Solo"}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/participants/%d", solo), nil))
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Nil(engine.personClusterMembers)

	var body query.PersonSummary
	requirements.NoError(json.NewDecoder(response.Body).Decode(&body))
	assertions.Nil(body.Cluster)
	assertions.Nil(body.Profile, "an unpromoted participant's detail must not carry a profile block")
}

// TestGetPersonAttachesDurableProfileFromStore covers the handler-level
// composition documented in attachPersonProfile: when the requested
// participant's cluster has been promoted to a durable person, the detail
// must carry that person's ID, display-name override, and revision so
// clients can PATCH or DELETE the profile straight from the detail view.
func TestGetPersonAttachesDurableProfileFromStore(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("primary@example.com", "Primary", "example.com")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("secondary@example.com", "Secondary", "example.com")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(primary)
	requirements.NoError(err)
	displayName := "Prime"
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &displayName)
	requirements.NoError(err)

	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, person: &query.PersonSummary{
		ID: primary, DisplayLabel: "Primary",
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/participants/%d", secondary), nil))
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())

	var body query.PersonSummary
	requirements.NoError(json.NewDecoder(response.Body).Decode(&body))
	requirements.NotNil(body.Profile, "a promoted cluster's detail must carry the durable profile")
	assertions.Equal(person.ID, body.Profile.ID)
	requirements.NotNil(body.Profile.DisplayName)
	assertions.Equal("Prime", *body.Profile.DisplayName)
	assertions.Equal(person.Revision, body.Profile.Revision)
}

// TestPersonTimelineWidensScopeToIdentityCluster covers identity consistency
// between the person timeline and the rest of the person surface: the
// timeline must scope to the same cluster the person summary and files
// search resolve, so activity owned only by a linked alias is forwarded to
// the engine as in-scope. An unlinked participant stays scoped to its own ID.
func TestPersonTimelineWidensScopeToIdentityCluster(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("primary@example.com", "Primary", "example.com")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("secondary@example.com", "Secondary", "example.com")
	requirements.NoError(err)
	solo, err := st.EnsureParticipant("solo@example.com", "Solo", "example.com")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)

	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{},
		timelineResult: &query.ExploreResponse{Rows: []query.EntryRow{}, CacheRevision: "cache-timeline"}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	timeline := func(participantID int64) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			fmt.Sprintf("/api/v1/participants/%d/timeline", participantID), bytes.NewBufferString(`{}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	}

	timeline(primary)
	assertions.True(engine.timeline.PersonInteractionsOnly)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.timeline.Context.ParticipantIDs,
		"a linked participant's timeline must scope to every cluster member so alias-owned activity is included")

	timeline(secondary)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.timeline.Context.ParticipantIDs,
		"any cluster member resolves the same scope")

	timeline(solo)
	assertions.Equal([]int64{solo}, engine.timeline.Context.ParticipantIDs,
		"an unlinked participant stays scoped to its own ID")
}

// TestPersonContextSummaryWidensScopeToIdentityCluster covers identity
// consistency for the contextual summary: the handler must resolve cluster
// membership from the store and forward it to the query layer, so a predicate
// matching only alias-owned activity still yields the canonical identity's
// metrics — matching the person detail, timeline, and files search. An
// unlinked participant stays scoped to its own ID.
func TestPersonContextSummaryWidensScopeToIdentityCluster(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("primary@example.com", "Primary", "example.com")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("secondary@example.com", "Secondary", "example.com")
	requirements.NoError(err)
	solo, err := st.EnsureParticipant("solo@example.com", "Solo", "example.com")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)

	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{},
		personSummaryResult: &query.PersonSearchResponse{Rows: []query.PersonSummary{{ID: primary, DisplayLabel: "Primary", ActivityCount: 1}}, CacheRevision: "cache-person"}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	summary := func(participantID int64) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			fmt.Sprintf("/api/v1/participants/%d/summary", participantID), bytes.NewBufferString(`{}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	}

	summary(primary)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.personSummaryMembers,
		"a linked participant's summary must scope to every cluster member so alias-owned activity counts")

	summary(secondary)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.personSummaryMembers,
		"any cluster member resolves the same scope")

	summary(solo)
	assertions.Nil(engine.personSummaryMembers,
		"an unlinked participant stays scoped to its own ID")
}

func TestPeopleEndpointsNameUnavailableCacheInsteadOfReturningEmpty(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, peopleErr: &cachepub.CacheUnavailableError{Readiness: cachepub.CacheStaleSchema}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/participants/search", bytes.NewBufferString(`{}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	newPeopleAPIServer(engine).Router().ServeHTTP(response, request)
	assertions.Equal(http.StatusServiceUnavailable, response.Code)
	assertions.Contains(response.Body.String(), "stale_schema")
}

func TestParticipantDetailUsesParticipantNotFoundError(t *testing.T) {
	t.Parallel()
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}}
	response := httptest.NewRecorder()
	newPeopleAPIServer(engine).Router().ServeHTTP(response,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/7", nil))

	require.Equal(t, http.StatusNotFound, response.Code)
	var body apiwire.ErrorResponse
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	assert.Equal(t, "participant_not_found", body.Error)
}

func TestParticipantDetailReturnsDraftOnlyPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	t.Parallel()
	engine, _ := newExploreDuckDBFixtureWithClusters(
		t, exploreFixtureDefaultMessages, exploreFixtureDefaultRecipients, "", 3,
		identityCacheFixtureOptions{unsentMessages: "(SELECT 3::BIGINT AS message_id)"},
	)
	server := newTestServerWithEngine(t, engine)

	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/2", nil))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var person map[string]any
	require.NoError(json.Unmarshal(response.Body.Bytes(), &person))
	assert.Equal("Bob", person["display_label"])
	assert.InDelta(0, person["activity_count"], 0)
	assert.NotContains(person, "first_at")
	assert.NotContains(person, "last_at")
}

type countingSenderCeilingStore struct {
	MessageStore

	calls int
}

func (s *countingSenderCeilingStore) SenderClassCeilingsContext(_ context.Context, participants, _ []int64, _ []int64) (store.SenderClassCeilings, error) {
	s.calls++
	out := store.SenderClassCeilings{Participants: map[int64]senderclass.Relationship{}}
	for _, id := range participants {
		out.Participants[id] = senderclass.RelationshipKnown
	}
	return out, nil
}

func TestParticipantDetailIncludeSenderCeilingParam(t *testing.T) {
	t.Parallel()
	engine := &peopleAPIEngine{
		MockEngine: &querytest.MockEngine{},
		person: &query.PersonSummary{
			ID:           11,
			DisplayLabel: "Alice Example",
			Identifiers:  []query.PersonIdentifier{},
			SourceCounts: []query.SourceCount{},
		},
	}
	ceilingStore := &countingSenderCeilingStore{}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  ceilingStore,
		Engine: engine,
		Logger: testLogger(),
	})

	omitted := httptest.NewRecorder()
	srv.Router().ServeHTTP(omitted, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/11?include_sender_ceiling=false", nil))
	require.Equal(t, http.StatusOK, omitted.Code, omitted.Body.String())
	assert.Zero(t, ceilingStore.calls, "include_sender_ceiling=false must skip ceiling lookups")
	var omittedBody map[string]any
	require.NoError(t, json.Unmarshal(omitted.Body.Bytes(), &omittedBody))
	assert.NotContains(t, omittedBody, "sender_class_ceiling")
	assert.NotContains(t, omittedBody, "sender_class_ceiling_basis")

	included := httptest.NewRecorder()
	srv.Router().ServeHTTP(included, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/11", nil))
	require.Equal(t, http.StatusOK, included.Code, included.Body.String())
	assert.Equal(t, 1, ceilingStore.calls)
	var includedBody map[string]any
	require.NoError(t, json.Unmarshal(included.Body.Bytes(), &includedBody))
	assert.Equal(t, "known", includedBody["sender_class_ceiling"])
	assert.Equal(t, "owner_sent_to", includedBody["sender_class_ceiling_basis"])

	bad := httptest.NewRecorder()
	srv.Router().ServeHTTP(bad, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/participants/11?include_sender_ceiling=bogus", nil))
	assert.Equal(t, http.StatusBadRequest, bad.Code)
}
