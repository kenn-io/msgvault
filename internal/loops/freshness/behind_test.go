package freshness_test

import (
	"context"
	"encoding/json"
	"errors"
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
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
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

	newRouter := func(cfg *config.Config, st api.MessageStore, sched api.SyncScheduler) http.Handler {
		t.Helper()
		cfg.HomeDir = t.TempDir()
		cfg.Data.DataDir = cfg.HomeDir
		server := api.NewServerWithOptions(api.ServerOptions{
			Config: cfg, Store: st, Scheduler: sched, Logger: slog.New(slog.DiscardHandler),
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

	looptest.RecordSync(t, f.Store, f.Source.ID, "full", now.Add(-time.Hour))
	cfg, sched, want := looptest.BehindSources(t, f.Store, f.Source, now)
	none := list(newRouter(config.NewDefaultConfig(), f.Store, scheduler.New(nil)), "")
	assert.Equal(t, []freshness.LoopBehindSource{}, none.BehindSources, "nothing is scheduled")
	assert.False(t, none.BehindSourcesUnknown)
	router := newRouter(cfg, f.Store, sched)
	out := list(router, "")
	assert.Len(t, out.Items, 2)
	assert.ElementsMatch(t, want, out.BehindSources)
	assert.False(t, out.BehindSourcesUnknown)
	empty := list(router, "?person_id=999999")
	assert.Empty(t, empty.Items)
	assert.ElementsMatch(t, want, empty.BehindSources)

	unread := list(newRouter(cfg, unreadableSyncTimes{f.Store}, sched), "")
	assert.Len(t, unread.Items, 2, "a failed sync-time lookup must not hide open loops")
	assert.Equal(t, []freshness.LoopBehindSource{}, unread.BehindSources)
	assert.True(t, unread.BehindSourcesUnknown)
}

type unreadableSyncTimes struct{ *store.Store }

func (unreadableSyncTimes) LastSourceSyncsContext(context.Context) (map[int64]time.Time, error) {
	return nil, errors.New("sync times unavailable")
}
