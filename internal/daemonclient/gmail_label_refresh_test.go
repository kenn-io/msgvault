package daemonclient

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunCLISyncLabelRefresh(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name    string
		full    bool
		wantErr string
	}{
		{name: "full sync forwards refresh", full: true},
		{name: "incremental rejected", wantErr: "requires a full sync"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			var syncCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				syncCalls.Add(1)
				assert.Equal(t, "/api/v1/cli/sync-full", r.URL.Path)
				assert.Equal(t, "reader@example.test", r.URL.Query().Get("email"))
				assert.Equal(t, "true", r.URL.Query().Get("refresh_labels"))
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = w.Write([]byte("{\"type\":\"complete\"}\n"))
			}))
			t.Cleanup(srv.Close)
			client := newTestStore(srv, "")
			err := client.RunCLISync(t.Context(), CLISyncRequest{
				Full: scenario.full, RefreshLabels: true, Email: "reader@example.test",
			}, nil)
			if scenario.wantErr != "" {
				require.ErrorContains(t, err, scenario.wantErr)
				assert.Zero(t, syncCalls.Load(), "a refresh never silently becomes incremental sync")
			} else {
				require.NoError(t, err)
				assert.Equal(t, int32(1), syncCalls.Load())
			}
		})
	}
}

func TestRunCLISyncRecoverExpiredHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/cli/sync", r.URL.Path)
		assert.Equal(t, "true", r.URL.Query().Get("recover_expired_history"))
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte("{\"type\":\"complete\"}\n"))
	}))
	t.Cleanup(srv.Close)
	client := newTestStore(srv, "")
	require.NoError(t, client.RunCLISync(t.Context(), CLISyncRequest{RecoverExpiredHistory: true}, nil))
}
