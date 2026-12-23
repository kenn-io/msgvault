package api

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// Servers share their routes, so each request must reach the data and the
// credentials of the server that received it.
func TestServersSharingRoutesKeepTheirOwnState(t *testing.T) {
	const servers, rounds = 4, 15 // Below the limit for failed sign-ins.
	routers := make([]http.Handler, servers)
	for i := range routers {
		cfg := config.NewDefaultConfig()
		cfg.Server.APIKey = fmt.Sprintf("key-%d", i)
		routers[i] = NewServerWithOptions(ServerOptions{
			Config: cfg, Logger: testLogger(), Scheduler: newMockScheduler(),
			Store: &mockStore{stats: &store.Stats{MessageCount: int64(100 + i)}},
		}).Router()
	}
	get := func(t *testing.T, server int, key string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
		r.Header.Set("X-Api-Key", key)
		routers[server].ServeHTTP(w, r)
		return w
	}
	var wait sync.WaitGroup
	for i := range servers {
		wait.Go(func() {
			for range rounds {
				w := get(t, i, fmt.Sprintf("key-%d", i))
				if !assert.Equal(t, http.StatusOK, w.Code, w.Body.String()) {
					return
				}
				var stats struct {
					TotalMessages int64 `json:"total_messages"`
				}
				if !assert.NoError(t, json.Unmarshal(w.Body.Bytes(), &stats)) {
					return
				}
				assert.Equal(t, int64(100+i), stats.TotalMessages)
				assert.Equal(t, http.StatusUnauthorized, get(t, i, fmt.Sprintf("key-%d", (i+1)%servers)).Code)
			}
		})
	}
	wait.Wait()
}

func TestSharedAPIDocumentServesConcurrentFirstRequests(t *testing.T) {
	version := t.Name()
	documents := make([]string, 6)
	var wait sync.WaitGroup
	for i := range documents {
		wait.Go(func() {
			srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Logger: testLogger(), DaemonVersion: version})
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openapi.json", nil))
			documents[i] = w.Body.String()
		})
	}
	wait.Wait()
	require.Contains(t, documents[0], version)
	for _, document := range documents[1:] {
		require.Equal(t, documents[0], document)
	}
}
