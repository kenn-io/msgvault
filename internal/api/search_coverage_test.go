package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/vector"
)

func TestSemanticCoverageContextNarrowsSources(t *testing.T) {
	t.Parallel()
	scope := vector.NewBuildScope(nil, []int64{3, 7})

	t.Run("unfiltered context adopts the scope sources", func(t *testing.T) {
		got := semanticCoverageContext(query.Context{}, scope)
		assert.Equal(t, []int64{3, 7}, got.SourceIDs)
	})

	t.Run("account filter intersects the scope", func(t *testing.T) {
		got := semanticCoverageContext(query.Context{SourceIDs: []int64{3, 9}}, scope)
		assert.Equal(t, []int64{3}, got.SourceIDs)
	})

	t.Run("disjoint account filter keeps zero eligibility", func(t *testing.T) {
		got := semanticCoverageContext(query.Context{SourceIDs: []int64{9}}, scope)
		assert.Equal(t, []int64{9}, got.SourceIDs,
			"the source predicate must stay untouched so an identity pairing remains valid")
		assert.Equal(t, []string{noSemanticEligibleMessageType}, got.MessageTypes,
			"the sentinel keeps the eligible set empty instead of widening to all sources")
	})

	t.Run("unscoped generation leaves sources alone", func(t *testing.T) {
		got := semanticCoverageContext(query.Context{SourceIDs: []int64{9}}, vector.BuildScope{})
		assert.Equal(t, []int64{9}, got.SourceIDs)
	})

	t.Run("sources-only scope leaves message types alone", func(t *testing.T) {
		got := semanticCoverageContext(query.Context{MessageTypes: []string{"email"}}, scope)
		assert.Equal(t, []string{"email"}, got.MessageTypes)
	})

	t.Run("message types and sources narrow together", func(t *testing.T) {
		combined := vector.NewBuildScope([]string{"sms"}, []int64{3})
		got := semanticCoverageContext(
			query.Context{MessageTypes: []string{"email", "sms"}, SourceIDs: []int64{3, 9}},
			combined)
		assert.Equal(t, []string{"sms"}, got.MessageTypes)
		assert.Equal(t, []int64{3}, got.SourceIDs)
	})
}

type filteredCoverageBackend struct {
	vector.Backend

	active      vector.Generation
	activeErr   error
	building    *vector.Generation
	buildingErr error
	embeddedIDs map[int64]struct{}
	countAll    bool
	countErr    error
	countCalls  [][]int64
	mu          sync.Mutex
}

func (b *filteredCoverageBackend) BuildingGeneration(context.Context) (*vector.Generation, error) {
	return b.building, b.buildingErr
}

func (b *filteredCoverageBackend) ActiveGeneration(context.Context) (vector.Generation, error) {
	if b.activeErr != nil {
		return vector.Generation{}, b.activeErr
	}
	return b.active, nil
}

func (b *filteredCoverageBackend) EmbeddedMessageCountForIDs(
	_ context.Context,
	_ vector.GenerationID,
	ids []int64,
) (int64, error) {
	b.mu.Lock()
	b.countCalls = append(b.countCalls, append([]int64(nil), ids...))
	b.mu.Unlock()
	if b.countErr != nil {
		return 0, b.countErr
	}
	if b.countAll {
		return int64(len(ids)), nil
	}
	var count int64
	for _, id := range ids {
		if _, ok := b.embeddedIDs[id]; ok {
			count++
		}
	}
	return count, nil
}

// coverageScanEngine fakes the analytical query layer behind coverage: a
// cheap revision probe plus one streamed coverage scan over `total`
// sequential message IDs. Both call counters let tests assert that the
// handler issues zero query-layer calls (no usable generation) or exactly
// one scan (cache hits).
type coverageScanEngine struct {
	query.Engine
	query.Explorer

	revision   string
	total      int
	scan       func(context.Context, query.ExploreCoverageRequest, func([]int64) error) (*query.ExploreCoverageResult, error)
	probeCalls int
	scanCalls  int
}

func (e *coverageScanEngine) ExploreSelectionStats(
	context.Context,
	query.ExploreSelectionRequest,
) (*query.ExploreSelectionStats, error) {
	e.probeCalls++
	return &query.ExploreSelectionStats{CacheRevision: e.revision}, nil
}

func (e *coverageScanEngine) ExploreCoverage(
	ctx context.Context,
	request query.ExploreCoverageRequest,
	visit func([]int64) error,
) (*query.ExploreCoverageResult, error) {
	e.scanCalls++
	if e.scan != nil {
		return e.scan(ctx, request, visit)
	}
	result := &query.ExploreCoverageResult{CacheRevision: e.revision}
	batch := make([]int64, 0, request.BatchSize)
	for id := int64(1); id <= int64(e.total); id++ {
		result.EligibleCount++
		batch = append(batch, id)
		if len(batch) == request.BatchSize {
			if err := visit(batch); err != nil {
				return nil, err
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := visit(batch); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func newCoverageScanServer(t *testing.T, engine query.Engine, backend vector.Backend) *Server {
	t.Helper()
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{stats: &StoreStats{}}, Engine: engine, Backend: backend,
		VectorStatus: VectorStatusReady, Logger: testLogger(),
	})
}

func getSearchCoverage(t *testing.T, srv *Server, body string) SearchCoverageResponse {
	t.Helper()
	response := postExploreJSON(t, srv, "/api/v1/search/coverage", body)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var decoded SearchCoverageResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &decoded))
	return decoded
}

func TestSearchCoverageReportsEveryNamedStateInFilteredContext(t *testing.T) {
	t.Parallel()
	generation := vector.Generation{
		ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive,
	}
	tests := []struct {
		name           string
		status         VectorStatus
		backend        *filteredCoverageBackend
		stale          bool
		wantStatus     SearchCoverageStatus
		wantEligible   int64
		wantEmbedded   int64
		wantPercentage float64
		wantGeneration *int64
		wantRevision   bool
		wantActions    []SearchCoverageAction
	}{
		{name: "disabled", status: VectorStatusDisabled, wantStatus: SearchCoverageDisabled},
		{name: "initializing", status: VectorStatusInitializing, wantStatus: SearchCoverageInitializing},
		{
			name: "stale generation", status: VectorStatusReady, stale: true,
			backend:      &filteredCoverageBackend{active: generation, embeddedIDs: map[int64]struct{}{1: {}, 2: {}}},
			wantStatus:   SearchCoverageStale,
			wantEligible: 2, wantEmbedded: 2, wantPercentage: 100,
			wantGeneration: new(int64(7)), wantRevision: true,
		},
		{
			name: "incomplete", status: VectorStatusReady,
			backend:      &filteredCoverageBackend{active: generation, embeddedIDs: map[int64]struct{}{2: {}}},
			wantStatus:   SearchCoverageIncomplete,
			wantEligible: 2, wantEmbedded: 1, wantPercentage: 50,
			wantGeneration: new(int64(7)), wantRevision: true,
		},
		{
			name: "unavailable backend", status: VectorStatusReady,
			backend:    &filteredCoverageBackend{activeErr: errors.New("vector database is busy")},
			wantStatus: SearchCoverageUnavailable, wantActions: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "ready", status: VectorStatusReady,
			backend:      &filteredCoverageBackend{active: generation, embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}}},
			wantStatus:   SearchCoverageReady,
			wantEligible: 2, wantEmbedded: 2, wantPercentage: 100,
			wantGeneration: new(int64(7)), wantRevision: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			var backend vector.Backend
			if tt.backend != nil {
				backend = tt.backend
			}
			engine := newExploreDuckDBFixture(t)
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store:  &mockStore{stats: &StoreStats{}}, Engine: engine, Backend: backend,
				VectorStatus: tt.status, Logger: testLogger(),
			})
			if tt.stale {
				srv.SetVectorStale("configured generation changed")
			}

			body := getSearchCoverage(t, srv, `{
				"filters":[{"dimension":"source","values":["1"]}]
			}`)

			assert.Equal(tt.wantStatus, body.Status)
			assert.Equal(tt.wantEligible, body.EligibleCount)
			assert.Equal(tt.wantEmbedded, body.EmbeddedCount)
			assert.InDelta(tt.wantPercentage, body.Percentage, 0.001)
			assert.Equal(tt.wantGeneration, body.VectorGeneration)
			if tt.wantRevision {
				assert.NotEmpty(body.CacheRevision)
			} else {
				assert.Empty(body.CacheRevision, "skipped scans must not publish a cache revision")
			}
			assert.ElementsMatch(tt.wantActions, body.Actions)
		})
	}
}

func TestSameCoverageGenerationRejectsInPlaceTopUp(t *testing.T) {
	t.Parallel()
	want := vector.Generation{
		ID: 7, State: vector.GenerationActive, Fingerprint: "test:2", MessageCount: 10,
	}
	got := want
	got.MessageCount++

	assert.False(t, sameCoverageGeneration(SearchCoverageReady, want, SearchCoverageReady, &got))
}

func TestSearchCoverageIntersectsCanonicalContextWithEmbeddingScope(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	generation := vector.Generation{ID: 9, Fingerprint: "test:2", State: vector.GenerationActive}
	backend := &filteredCoverageBackend{active: generation, embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}}}
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}}
	cfg.Vector.Embed.Scope.MessageTypes = []string{"email"}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: &mockStore{stats: &StoreStats{}}, Engine: engine, Backend: backend,
		VectorCfg: cfg.Vector, Logger: testLogger(),
	})

	body := getSearchCoverage(t, srv, `{
		"filters":[
			{"dimension":"source","values":["2"]},
			{"dimension":"deletion","values":["active"]}
		]
	}`)

	assert.Equal(int64(1), body.EligibleCount)
	assert.Equal(int64(1), body.EmbeddedCount)
	assert.Equal(SearchCoverageReady, body.Status)
}

func TestSearchCoverageResolvesIdentityFilterOnce(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	backend := &filteredCoverageBackend{
		active: vector.Generation{
			ID: 7, Fingerprint: "model:2", State: vector.GenerationActive,
		},
		embeddedIDs: map[int64]struct{}{2: {}},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  fixture.store, Engine: fixture.server.QueryEngine(), Backend: backend,
		VectorStatus: VectorStatusReady, Logger: testLogger(),
	})

	body := getSearchCoverage(t, srv, `{"filters":[
		{"dimension":"source","values":["1"]},
		{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
	]}`)

	assertions.Equal(SearchCoverageReady, body.Status)
	assertions.Equal(int64(1), body.EligibleCount)
	assertions.Equal(int64(1), body.EmbeddedCount)
	assertions.Equal(1, fixture.store.resolveCalls)
}

// TestSearchCoverageReportsZeroForIdentityOutsideEmbedScope guards the
// identity/source pairing: an identity filter pins Identity.SourceID to the
// selected source, so a disjoint embed scope must report zero eligibility
// rather than rewrite the source predicate into something the query
// validator rejects.
func TestSearchCoverageReportsZeroForIdentityOutsideEmbedScope(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	backend := &filteredCoverageBackend{
		active: vector.Generation{
			ID: 7, Fingerprint: "model:2", State: vector.GenerationActive,
		},
		embeddedIDs: map[int64]struct{}{2: {}},
	}
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}}
	cfg.Vector.Embed.Scope.SourceIDs = []int64{2}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: fixture.store, Engine: fixture.server.QueryEngine(), Backend: backend,
		VectorCfg: cfg.Vector, VectorStatus: VectorStatusReady, Logger: testLogger(),
	})

	body := getSearchCoverage(t, srv, `{"filters":[
		{"dimension":"source","values":["1"]},
		{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
	]}`)

	assertions.Equal(SearchCoverageReady, body.Status)
	assertions.Zero(body.EligibleCount)
	assertions.Zero(body.EmbeddedCount)
	assertions.InDelta(100.0, body.Percentage, 0.001)
}

func TestSearchCoverageOpenAPIContract(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	doc := OpenAPIDocument()
	op := doc.Paths["/api/v1/search/coverage"].Post
	require.NotNil(op)
	assert.Equal("getSearchCoverage", op.OperationID)
	for _, status := range []string{"200", "400", "503"} {
		assert.Contains(op.Responses, status)
	}
	unavailable := op.Responses["503"].Content[apiwire.JSONMediaType].Schema
	require.Len(unavailable.AnyOf, 2)
	assert.ElementsMatch([]string{
		"#/components/schemas/ExploreCacheUnavailableResponse",
		"#/components/schemas/ErrorResponse",
	}, []string{unavailable.AnyOf[0].Ref, unavailable.AnyOf[1].Ref})
	schema := doc.Components.Schemas.Map()["SearchCoverageResponse"]
	require.NotNil(schema)
	assert.ElementsMatch(
		[]any{"disabled", "initializing", "stale", "incomplete", "unavailable", "ready"},
		schema.Properties["status"].Enum,
	)
	assert.False(schema.Properties["actions"].Nullable)
	assert.ElementsMatch([]any{"retry", "build_index"}, schema.Properties["actions"].Items.Enum)
}

func TestSearchCoverageComputesCountsInOneScanWithBoundedBatches(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const total = 700
	engine := &coverageScanEngine{revision: "cache:test", total: total}
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "", State: vector.GenerationActive},
		countAll: true,
	}
	srv := newCoverageScanServer(t, engine, backend)

	body := getSearchCoverage(t, srv, `{}`)
	assert.Equal(int64(total), body.EligibleCount)
	assert.Equal(int64(total), body.EmbeddedCount)
	assert.Equal(SearchCoverageReady, body.Status)
	assert.Equal("cache:test", body.CacheRevision)
	assert.Equal(1, engine.scanCalls, "coverage must resolve the population in one streamed scan")
	require.Len(backend.countCalls, 3)
	for _, ids := range backend.countCalls {
		assert.LessOrEqual(len(ids), vector.FilteredCoverageBatchSize)
	}
}

func TestSearchCoverageSkipsArchiveScanWithoutUsableGeneration(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled: true,
		Embeddings: vector.EmbeddingsConfig{
			Model: "test-model", Dimension: 2, MaxInputChars: 1000,
		},
	}
	fingerprint := vectorCfg.GenerationFingerprint()
	tests := []struct {
		name       string
		status     VectorStatus
		backend    *filteredCoverageBackend
		wantStatus SearchCoverageStatus
	}{
		{name: "disabled", status: VectorStatusDisabled, wantStatus: SearchCoverageDisabled},
		{
			name: "interrupted first build", status: VectorStatusInitializing,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: fingerprint, State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageUnavailable,
		},
		{
			name: "backend unavailable", status: VectorStatusReady,
			backend:    &filteredCoverageBackend{activeErr: errors.New("vector database is busy")},
			wantStatus: SearchCoverageUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			engine := &coverageScanEngine{revision: "cache:test", total: 700}
			var backend vector.Backend
			if tt.backend != nil {
				backend = tt.backend
			}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store:  &mockStore{stats: &StoreStats{}}, Engine: engine, Backend: backend,
				VectorStatus: tt.status, Logger: testLogger(),
			})

			body := getSearchCoverage(t, srv, `{}`)

			assert.Equal(tt.wantStatus, body.Status)
			assert.Zero(body.EligibleCount)
			assert.Zero(body.EmbeddedCount)
			assert.Empty(body.CacheRevision)
			assert.Zero(engine.probeCalls, "no usable generation must not probe the analytical cache")
			assert.Zero(engine.scanCalls, "no usable generation must not scan the archive")
		})
	}
}

func TestSearchCoverageServesCachedCountsUntilRevisionOrGenerationChanges(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &coverageScanEngine{revision: "cache:one", total: 700}
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "", State: vector.GenerationActive},
		countAll: true,
	}
	srv := newCoverageScanServer(t, engine, backend)

	first := getSearchCoverage(t, srv, `{}`)
	require.Equal(int64(700), first.EligibleCount)
	require.Equal(1, engine.scanCalls)
	require.Len(backend.countCalls, 3)

	cached := getSearchCoverage(t, srv, `{}`)
	assert.Equal(first, cached, "an unchanged revision and generation must serve the cached counts")
	assert.Equal(1, engine.scanCalls, "a cache hit must not rescan the archive")
	assert.Len(backend.countCalls, 3, "a cache hit must not re-intersect the vector index")

	engine.revision = "cache:two"
	recomputed := getSearchCoverage(t, srv, `{}`)
	assert.Equal("cache:two", recomputed.CacheRevision)
	assert.Equal(2, engine.scanCalls, "a cache revision change must recompute coverage")

	backend.active.ID = 8
	regenerated := getSearchCoverage(t, srv, `{}`)
	require.NotNil(regenerated.VectorGeneration)
	assert.Equal(int64(8), *regenerated.VectorGeneration)
	assert.Equal(3, engine.scanCalls, "a vector generation change must recompute coverage")
}

func TestSearchCoverageCachesPerFilterContext(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "", State: vector.GenerationActive},
		countAll: true,
	}
	srv := newCoverageScanServer(t, engine, backend)

	unfiltered := getSearchCoverage(t, srv, `{}`)
	filtered := getSearchCoverage(t, srv, `{"filters":[{"dimension":"source","values":["1"]}]}`)

	assert.Equal(int64(3), unfiltered.EligibleCount)
	assert.Equal(int64(2), filtered.EligibleCount, "a different filter context must not reuse cached counts")
}

func TestSearchCoverageCacheSeparatesResolvedIdentitiesAndDirections(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	require.NoError(fixture.store.AddAccountIdentity(1, "alice@example.com", "manual"))
	engine := &coverageScanEngine{revision: "cache:identity", total: 3}
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "model:2", State: vector.GenerationActive},
		countAll: true,
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  fixture.store, Engine: engine, Backend: backend,
		VectorStatus: VectorStatusReady, Logger: testLogger(),
	})
	request := func(identifier, direction string) string {
		return `{"filters":[` +
			`{"dimension":"source","values":["1"]},` +
			`{"dimension":"identity","values":["1","` + identifier + `","` + direction + `"]}` +
			`]}`
	}

	getSearchCoverage(t, srv, request("BOB@MEMBERS.EXAMPLE", "sender"))
	require.Equal(1, engine.scanCalls)
	getSearchCoverage(t, srv, request("BOB@MEMBERS.EXAMPLE", "sender"))
	require.Equal(1, engine.scanCalls, "an identical resolved identity should hit the cache")

	getSearchCoverage(t, srv, request("BOB@MEMBERS.EXAMPLE", "recipient"))
	require.Equal(2, engine.scanCalls, "direction must participate in the coverage cache key")
	getSearchCoverage(t, srv, request("alice@example.com", "sender"))
	require.Equal(3, engine.scanCalls, "resolved identity must participate in the coverage cache key")
}

// TestSearchCoverageContextHashSeparatesEmailIdentifier guards the coverage
// cache key against alias collisions: two confirmed aliases can resolve to
// the same participant set after a merge, yet envelope-first filtering makes
// their predicates select different populations.
func TestSearchCoverageContextHashSeparatesEmailIdentifier(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	identity := func(emailIdentifier string) query.Context {
		return query.Context{Identity: &query.IdentityPredicate{
			SourceID:        1,
			ParticipantIDs:  []int64{7},
			EmailIdentifier: emailIdentifier,
			Direction:       query.IdentityDirectionSender,
		}}
	}

	aliasA := searchCoverageContextHash(identity("alias-a@example.test"))
	aliasARepeat := searchCoverageContextHash(identity("alias-a@example.test"))
	aliasB := searchCoverageContextHash(identity("alias-b@example.test"))
	assert.Equal(aliasA, aliasARepeat, "identical contexts must share a cache key")
	assert.NotEqual(aliasA, aliasB,
		"aliases resolving to the same participants must not share a cache key")
}

// TestSearchCoverageDetectsScopeDrift pins the coverage endpoint's drift
// detection: the UI polls coverage, so it must be able to be the event that
// re-resolves the embedding scope and report stale — otherwise a daemon
// with no embed schedule keeps reporting ready coverage computed from
// obsolete startup source IDs until some vector search fires the preflight.
func TestSearchCoverageDetectsScopeDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &coverageScanEngine{revision: "cache:test", total: 3}
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "", State: vector.GenerationActive},
		countAll: true,
	}
	srv := newCoverageScanServer(t, engine, backend)
	checks := 0
	srv.SetVectorScopeCheck(func(context.Context) (string, error) {
		checks++
		return "configured embedding scope now resolves to \"src-9\" but vector search was initialized with \"src-7\"", nil
	})

	body := getSearchCoverage(t, srv, `{}`)

	assert.Equal(SearchCoverageStale, body.Status,
		"drifted scope must surface as stale, not ready")
	assert.Contains(body.Detail, "src-9")
	assert.Equal(1, checks, "the coverage request runs the drift check")
}

func TestSearchCoverageRejectsGenerationActivationDuringScan(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, Fingerprint: "model:2", State: vector.GenerationActive},
		countAll: true,
	}
	engine := &coverageScanEngine{revision: "cache:test"}
	engine.scan = func(
		_ context.Context,
		request query.ExploreCoverageRequest,
		visit func([]int64) error,
	) (*query.ExploreCoverageResult, error) {
		assert.Equal(vector.FilteredCoverageBatchSize, request.BatchSize)
		ids := make([]int64, vector.FilteredCoverageBatchSize)
		for i := range ids {
			ids[i] = int64(i + 1)
		}
		if err := visit(ids); err != nil {
			return nil, err
		}
		backend.active = vector.Generation{ID: 8, Fingerprint: "model:2", State: vector.GenerationActive}
		if err := visit([]int64{int64(vector.FilteredCoverageBatchSize + 1)}); err != nil {
			return nil, err
		}
		return &query.ExploreCoverageResult{
			EligibleCount: int64(vector.FilteredCoverageBatchSize + 1), CacheRevision: "cache:test",
		}, nil
	}
	srv := newCoverageScanServer(t, engine, backend)

	response := postExploreJSON(t, srv, "/api/v1/search/coverage", `{}`)

	assert.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	var body apiwire.ErrorResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal("vector_generation_changed", body.Error)
	require.Len(backend.countCalls, 2)
	assert.Len(backend.countCalls[0], vector.FilteredCoverageBatchSize)
}

func TestSearchCoverageStopsOnScanErrorAndCancellation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{name: "query error", err: errors.New("coverage scan failed")},
		{name: "canceled", err: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &filteredCoverageBackend{
				active: vector.Generation{ID: 7, State: vector.GenerationActive}, countAll: true,
			}
			engine := &coverageScanEngine{revision: "cache:test"}
			engine.scan = func(
				_ context.Context,
				_ query.ExploreCoverageRequest,
				visit func([]int64) error,
			) (*query.ExploreCoverageResult, error) {
				if err := visit([]int64{1}); err != nil {
					return nil, err
				}
				return nil, tt.err
			}
			srv := newCoverageScanServer(t, engine, backend)

			response := postExploreJSON(t, srv, "/api/v1/search/coverage", `{}`)
			assert.NotEqual(t, http.StatusOK, response.Code, response.Body.String())
			assert.Equal(t, 1, engine.scanCalls)
			assert.Len(t, backend.countCalls, 1)
		})
	}
}

func TestSearchCoverageReportsUnavailableWhenIntersectionFails(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &coverageScanEngine{revision: "cache:test", total: 700}
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 7, State: vector.GenerationActive},
		countErr: errors.New("vectors.db is busy"),
	}
	srv := newCoverageScanServer(t, engine, backend)

	body := getSearchCoverage(t, srv, `{}`)

	assert.Equal(SearchCoverageUnavailable, body.Status)
	assert.Zero(body.EligibleCount)
	assert.Zero(body.EmbeddedCount)
	assert.Equal([]SearchCoverageAction{SearchCoverageActionRetry}, body.Actions)
	assert.Len(backend.countCalls, 1, "a failed intersection must abort the scan")
}

func TestSearchCoverageRetryDoesNotRequireCLIRunner(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	readOnlyStore := struct{ MessageStore }{MessageStore: &mockStore{stats: &StoreStats{}}}
	backend := &filteredCoverageBackend{activeErr: errors.New("vector database is busy")}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  readOnlyStore, Engine: engine, Backend: backend,
		VectorStatus: VectorStatusReady, Logger: testLogger(),
	})

	body := getSearchCoverage(t, srv, `{}`)
	assert.Equal(SearchCoverageUnavailable, body.Status)
	assert.Equal([]SearchCoverageAction{SearchCoverageActionRetry}, body.Actions)
}

// buildingEmbeddingsStore reports a manual embeddings build in flight.
type buildingEmbeddingsStore struct{ *mockStore }

func (*buildingEmbeddingsStore) EmbeddingsBuildRunning() bool { return true }

func TestSearchCoverageResolvesGenerationStateAndRefreshesStale(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled: true,
		Embeddings: vector.EmbeddingsConfig{
			Model: "test-model", Dimension: 2, MaxInputChars: 1000,
		},
	}
	fingerprint := vectorCfg.GenerationFingerprint()
	matching := vector.Generation{ID: 7, Fingerprint: fingerprint, State: vector.GenerationActive}
	oldCfg := vectorCfg
	oldCfg.Embeddings.Model = "old-model"
	tests := []struct {
		name                     string
		status                   VectorStatus
		backend                  *filteredCoverageBackend
		wantStatus               SearchCoverageStatus
		wantDetail               string
		manual, scheduled, local bool
		wantAction               []SearchCoverageAction
	}{
		{
			name: "starting first build", manual: true, status: VectorStatusReady,
			backend:    &filteredCoverageBackend{activeErr: vector.ErrNoActiveGeneration},
			wantStatus: SearchCoverageInitializing,
		},
		{
			name: "scheduled job without an index", scheduled: true, status: VectorStatusReady,
			backend:    &filteredCoverageBackend{activeErr: vector.ErrNoActiveGeneration},
			wantStatus: SearchCoverageUnavailable,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "unfinished first build from a newer version", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: fingerprint + ":zfuture:dabc", State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageUnavailable,
			wantDetail: "This version of msgvault can't finish the semantic index. Update msgvault, then try again.",
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "local setup resuming first build", local: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: fingerprint, State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageInitializing,
		},
		{
			name: "manual first build", manual: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: fingerprint, State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageInitializing,
		},
		{
			name: "scheduled matching first build", scheduled: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: fingerprint, State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageInitializing,
			wantDetail: "The first semantic index build is in progress",
		},
		{
			name: "no generation", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
			},
			wantStatus: SearchCoverageUnavailable,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "scheduled first build with different settings", scheduled: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageUnavailable,
			wantDetail: "The first semantic index build stopped before it finished.",
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "manual first build with different settings", manual: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				activeErr: vector.ErrNoActiveGeneration,
				building:  &vector.Generation{ID: 8, Fingerprint: "different", State: vector.GenerationBuilding},
			},
			wantStatus: SearchCoverageInitializing,
			wantDetail: "A vector build is running for a different embedding configuration",
		},
		{
			name: "latched stale refreshed", status: VectorStatusStale,
			backend: &filteredCoverageBackend{
				active: matching, embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageReady,
		},
		{
			name: "stale active without building generation", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionBuildIndex},
		},
		{
			name: "stale active with matching building generation", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: fingerprint, State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionBuildIndex},
		},
		{
			name: "stale active with mismatched building generation", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionBuildIndex},
		},
		{
			name: "stale active with running build", manual: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with scheduled build", scheduled: true, status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: fingerprint, State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with newer policy", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: "model:2:p2-111111:c100:e1", State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with newer policy alone", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: "model:2:p2-111111:c100:e1", State: vector.GenerationActive},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with newer policy and matching build", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: "model:2:p2-111111:c100:e1", State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: fingerprint, State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with unknown building policy", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				building:    &vector.Generation{ID: 10, Fingerprint: "other", State: vector.GenerationBuilding},
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
		{
			name: "stale active with building lookup failure", status: VectorStatusReady,
			backend: &filteredCoverageBackend{
				active:      vector.Generation{ID: 9, Fingerprint: oldCfg.GenerationFingerprint(), State: vector.GenerationActive},
				buildingErr: errors.New("building generation unavailable"),
				embeddedIDs: map[int64]struct{}{1: {}, 2: {}, 3: {}},
			},
			wantStatus: SearchCoverageStale,
			wantAction: []SearchCoverageAction{SearchCoverageActionRetry},
		},
	}
	engine := newExploreDuckDBFixture(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg}
			// Local setup publishes enabled settings while startup settings stay pending.
			cfg.Vector.Enabled = false
			srv := NewServerWithOptions(ServerOptions{
				Config: cfg, Store: &mockStore{stats: &StoreStats{}}, Engine: engine,
				Backend: tt.backend, VectorCfg: vectorCfg, VectorStatus: tt.status, Logger: testLogger(),
			})
			srv.localSetup.Running = tt.local
			if tt.manual {
				srv.store = &buildingEmbeddingsStore{mockStore: &mockStore{stats: &StoreStats{}}}
			}
			if tt.scheduled {
				srv.scheduler = &embeddingStatusScheduler{mockScheduler: newMockScheduler(), status: vector.EmbeddingStatus{
					Job: vector.EmbeddingJobState{State: "running"},
				}}
			}
			if tt.status == VectorStatusStale {
				srv.SetVectorStale("old status")
			}

			body := getSearchCoverage(t, srv, `{}`)
			assert.Equal(tt.wantStatus, body.Status)
			if tt.wantDetail != "" {
				assert.Equal(tt.wantDetail, body.Detail)
			}
			assert.ElementsMatch(tt.wantAction, body.Actions)
		})
	}
}

func TestSearchCoverageStaleRestartAdvice(t *testing.T) {
	t.Parallel()
	cfg := vector.Config{Enabled: true}
	backend := &filteredCoverageBackend{active: vector.Generation{ID: 1, Fingerprint: cfg.GenerationFingerprint()}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Vector: cfg}, Store: &mockStore{stats: &StoreStats{}},
		Engine: newExploreDuckDBFixture(t), Backend: backend, VectorCfg: cfg, Logger: testLogger(),
	})
	srv.SetVectorRestartFingerprint(func(context.Context) (string, error) {
		return "model-b", nil
	})
	backend.active = vector.Generation{ID: 2, Fingerprint: "model-b"}
	body := getSearchCoverage(t, srv, `{}`)
	{
		assert := assert.New(t)
		assert.Equal(SearchCoverageStale, body.Status)
		assert.Equal("model-b", body.VectorFingerprint)
		assert.Contains(body.Detail, "msgvault daemon restart")
		assert.NotContains(body.Actions, SearchCoverageActionBuildIndex)
	}

	t.Run("timeout", func(t *testing.T) {
		// In the bubble, waiting for another test's query would end this one's time limit.
		engine, _ := newExploreDuckDBFixtureWithDir(t)
		backend := &filteredCoverageBackend{active: vector.Generation{ID: 2, Fingerprint: "model-b"}}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Vector: cfg}, Store: &mockStore{stats: &StoreStats{}},
			Engine: engine, Backend: backend, VectorCfg: cfg, Logger: testLogger(),
		})
		srv.SetVectorRestartFingerprint(func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
		synctest.Test(t, func(t *testing.T) {
			body := getSearchCoverage(t, srv, `{}`)
			assert.Equal(t, []SearchCoverageAction{SearchCoverageActionRetry}, body.Actions)
		})
	})
}
