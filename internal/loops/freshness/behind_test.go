package freshness_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/internal/testutil/looptest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestListLoopsBehindSources(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	const owner, alex, sam = storetest.OwnerAddress, "alex@example.test", "sam@example.test"
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: owner, To: []string{alex}, Body: "Hello", SentAt: now.Add(-10 * 24 * time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: alex, To: []string{owner}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: now.Add(-5 * 24 * time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "asked", From: owner, To: []string{sam}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: now.Add(-20 * 24 * time.Hour)})

	newRouter := func(cfg *config.Config) http.Handler {
		t.Helper()
		cfg.HomeDir = t.TempDir()
		cfg.Data.DataDir = cfg.HomeDir
		server := api.NewServerWithOptions(api.ServerOptions{
			Config: cfg, Store: f.Store, Logger: slog.New(slog.DiscardHandler),
		})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
			defer cancel()
			require.NoError(t, server.Shutdown(ctx))
		})
		return server.Router()
	}
	list := func(router http.Handler, query string) api.LoopListResponse {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops"+query, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var out api.LoopListResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}

	old, recent := now.Add(-72*time.Hour), now.Add(-time.Hour)
	looptest.RecordSync(t, f.Store, f.Source.ID, "full", recent)
	assert.Equal(t, []freshness.LoopBehindSource{}, list(newRouter(config.NewDefaultConfig()), "").BehindSources)
	cfg, want := looptest.BehindSources(t, f.Store, f.Source.ID, old, recent)
	router := newRouter(cfg)
	out := list(router, "")
	assert.Len(t, out.Items, 2)
	assert.ElementsMatch(t, want, out.BehindSources)
	empty := list(router, "?person_id=999999")
	assert.Empty(t, empty.Items)
	assert.ElementsMatch(t, want, empty.BehindSources)
}
