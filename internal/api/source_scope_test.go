package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestCallerScopedReadsShareSnapshotBudget(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	handler := srv.Handler(nil)
	for range readSnapshotConcurrency {
		srv.readSnapshotSlots <- struct{}{}
	}

	ended, cancel := context.WithCancel(sourcescope.WithSourceIDs(t.Context(), []int64{source.ID}))
	cancel()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequestWithContext(ended, http.MethodGet, "/api/v1/messages", nil))
	assertions.Equal(http.StatusServiceUnavailable, w.Code, w.Body.String())
	assertions.Contains(w.Body.String(), "source_scope_busy")
	assertions.Zero(st.DB().Stats().InUse)
	assertions.Len(srv.readSnapshotSlots, readSnapshotConcurrency)

	for range readSnapshotConcurrency {
		<-srv.readSnapshotSlots
	}
	w = httptest.NewRecorder()
	scoped := sourcescope.WithSourceIDs(t.Context(), []int64{source.ID})
	handler.ServeHTTP(w, httptest.NewRequestWithContext(scoped, http.MethodGet, "/api/v1/messages", nil))
	assertions.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.Empty(srv.readSnapshotSlots, "a finished scoped read returns its slot")
}

func TestScopedSearchByMeaningLeavesOutContactDetailsOfOtherAccounts(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	granted, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "work@example.com", "message", "glacier", "body")
	require.NoError(err)
	_, privateID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "home@example.com", "private", "other", "body")
	require.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.net", "Alice Private", "example.net")
	require.NoError(err)
	for _, message := range []int64{id, privateID} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), alice, message)
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipients(message, "from", []int64{alice}, nil))
	}
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 1, Model: "fake", Dimension: 4, Fingerprint: "fake:4", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: id, Score: 0.9, Rank: 1}},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{}, Store: st, Backend: backend, Logger: testLogger(),
		Engine:       query.NewEngine(st.DB(), st.IsPostgreSQL()),
		HybridEngine: hybrid.NewEngine(backend, st.DB(), realEmbedder{dim: 4}, hybrid.Config{ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10}),
	})
	handler := srv.Handler(nil)
	search := func(ctx context.Context) string {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/search?q=glacier&mode=vector", nil))
		require.Equal(http.StatusOK, w.Code, w.Body.String())
		assert.Contains(w.Body.String(), "alice@example.net")
		return w.Body.String()
	}
	assert.NotContains(search(sourcescope.WithSourceIDs(t.Context(), []int64{granted.ID})), "Alice Private")
	assert.Contains(search(t.Context()), "Alice Private")
}
