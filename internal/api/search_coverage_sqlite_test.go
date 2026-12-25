//go:build fts5 && sqlite_vec

package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestHandleSearchReportsAcceleratorPath(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "test-model", Dimension: 2, MaxInputChars: 1000},
	}
	backend := newRealCoverageBackend(t, vectorCfg, "active-matching")
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{
		ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
	})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
		Store:  &mockStore{}, HybridEngine: engine, Backend: backend,
		VectorCfg: vectorCfg, VectorStatus: VectorStatusReady, Logger: testLogger(),
	})
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&mode=vector", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var body hybridSearchResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal(t, "exact", body.Accelerator)
}

func TestSearchCoverageRealGenerationStateMatrix(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled: true,
		Embeddings: vector.EmbeddingsConfig{
			Model: "test-model", Dimension: 2, MaxInputChars: 1000,
		},
	}
	tests := []struct {
		name         string
		generation   string
		vectorStatus VectorStatus
		wantStatus   SearchCoverageStatus
		wantEligible int64
		wantEmbedded int64
		wantActions  []SearchCoverageAction
	}{
		{
			name: "no generation", wantStatus: SearchCoverageUnavailable,
			wantActions: []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "matching first build", generation: "building-matching",
			vectorStatus: VectorStatusInitializing,
			wantStatus:   SearchCoverageUnavailable,
			wantActions:  []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "different first build", generation: "building-different",
			vectorStatus: VectorStatusInitializing,
			wantStatus:   SearchCoverageUnavailable,
			wantActions:  []SearchCoverageAction{SearchCoverageActionRetry, SearchCoverageActionBuildIndex},
		},
		{
			name: "matching active", generation: "active-matching",
			wantStatus: SearchCoverageReady, wantEligible: 2, wantEmbedded: 2,
		},
		{
			name: "stale active", generation: "active-different",
			wantStatus: SearchCoverageStale, wantEligible: 2, wantEmbedded: 2,
			wantActions: []SearchCoverageAction{SearchCoverageActionBuildIndex},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			vectorStatus := tt.vectorStatus
			if vectorStatus == "" {
				vectorStatus = VectorStatusReady
			}
			backend := newRealCoverageBackend(t, vectorCfg, tt.generation)
			// Settings can load before the analytical cache is ready after a restart.
			var engine query.Engine
			if tt.generation == "active-matching" || tt.generation == "active-different" {
				engine = newExploreDuckDBFixture(t)
			}
			cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg}
			srv := NewServerWithOptions(ServerOptions{
				Config: cfg, Store: &mockStore{stats: &StoreStats{}}, Engine: engine,
				Backend: backend, VectorCfg: vectorCfg, VectorStatus: vectorStatus, Logger: testLogger(),
			})

			response := postExploreJSON(t, srv, "/api/v1/search/coverage", `{
				"filters":[{"dimension":"source","values":["1"]}]
			}`)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var body SearchCoverageResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(tt.wantStatus, body.Status)
			assert.Equal(tt.wantEligible, body.EligibleCount)
			assert.Equal(tt.wantEmbedded, body.EmbeddedCount)
			assert.ElementsMatch(tt.wantActions, body.Actions)
		})
	}
}

func newRealCoverageBackend(t *testing.T, cfg vector.Config, generationState string) *sqlitevec.Backend {
	t.Helper()
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "coverage@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "coverage", "email_thread", "Coverage")
	require.NoError(t, err)
	for _, sourceMessageID := range []string{"one", "two"} {
		_, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, SourceMessageID: sourceMessageID,
			ConversationID: conversationID, MessageType: "email",
			Subject: sql.NullString{String: sourceMessageID, Valid: true},
		})
		require.NoError(t, err)
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 2, MainDB: st.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	if generationState == "" {
		return backend
	}
	fingerprint := cfg.GenerationFingerprint()
	if generationState == "building-different" || generationState == "active-different" {
		cfg.Embeddings.Model = "old-model"
		fingerprint = cfg.GenerationFingerprint()
	}
	generationID, err := backend.CreateGeneration(ctx, "test-model", 2, fingerprint)
	require.NoError(t, err)
	if generationState == "building-matching" || generationState == "building-different" {
		return backend
	}
	require.NoError(t, backend.Upsert(ctx, generationID, []vector.Chunk{
		{MessageID: 1, Vector: []float32{1, 0}},
		{MessageID: 2, Vector: []float32{0, 1}},
	}))
	require.NoError(t, st.SetEmbedGen(ctx, []int64{1, 2}, int64(generationID)))
	require.NoError(t, backend.ActivateGeneration(ctx, generationID, true))
	return backend
}

func TestExploreCalendarKeywordLimit(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	mock := gcal.NewMockAPI()
	mock.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
	mock.FullEvents["primary"] = [][]gcal.Event{{
		{ID: "next", Summary: "retreat", Status: gcal.StatusConfirmed, Start: gcal.EventDateTime{Date: "2024-04-02"}, End: gcal.EventDateTime{Date: "2024-04-03"}},
		{ID: "cancel", Summary: "lesson", Status: gcal.StatusCancelled, RecurringEventID: "series", OriginalStartTime: gcal.EventDateTime{Date: "2024-04-01"}},
	}}
	mock.FullSyncToken["primary"] = "T1"
	_, err := calsync.New(mock, st, calsync.Options{AccountEmail: "owner@example.com"}).Full(ctx)
	require.NoError(t, err)
	_, err = st.BackfillFTS(nil)
	require.NoError(t, err)
	start := time.Date(2024, 4, 1, 4, 0, 0, 0, time.UTC)
	for term, want := range map[string]int64{"retreat": 0, "lesson": 1} {
		q := &search.Query{TextTerms: []string{term}}
		query.ApplyLexicalFilterPushdown(q, query.Context{Timezone: "America/New_York", After: &start, Before: new(start.Add(24 * time.Hour))})
		_, total, err := st.SearchMessageIDsQueryContext(ctx, q, 1)
		require.NoError(t, err)
		assert.Equal(t, want, total, term)
	}
}

func TestExploreMeaningLocalDayLimit(t *testing.T) {
	ctx := t.Context()
	_, st := newScopedFullTextServer(t)
	var path string
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path))
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 2, MainDB: st.DB(), MainPath: path})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	gen, err := backend.CreateGeneration(ctx, "test-model", 2, "test")
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: 3, Vector: []float32{1, 0}},
		{MessageID: 2, Vector: []float32{0, 1}},
	}))
	require.NoError(t, st.SetEmbedGen(ctx, []int64{2, 3}, int64(gen)))
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))
	q := &search.Query{}
	start := time.Date(2026, 7, 18, 10, 30, 0, 0, time.UTC)
	query.ApplyLexicalFilterPushdown(q, query.Context{Timezone: "Pacific/Honolulu", After: &start})
	filter, err := hybrid.BuildFilter(ctx, st.DB(), st.Rebind, q)
	require.NoError(t, err)
	hits, err := backend.Search(ctx, gen, []float32{1, 0}, 1, filter)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(2), hits[0].MessageID)
	fused, _, err := backend.FusedSearch(ctx, vector.FusedRequest{Generation: gen, QueryVec: []float32{1, 0}, FTSTerms: []string{"alpha"}, KPerSignal: 1, Limit: 1, RRFK: 60, Filter: filter})
	require.NoError(t, err)
	require.Len(t, fused, 1)
	assert.Equal(t, int64(2), fused[0].MessageID)
}
