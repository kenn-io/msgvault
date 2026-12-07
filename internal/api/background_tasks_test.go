package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestHealthListsBackgroundTasksForTheOwnerOnly(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger: testLogger(),
		BackgroundTasks: func() []BackgroundTaskHealth {
			return []BackgroundTaskHealth{
				{Name: "vector-init", State: BackgroundTaskPending, Reason: "waiting for the archive upgrade"},
				{Name: "meta-webhooks", State: BackgroundTaskFailed, StartedAt: &started, Error: "listener for user@example.com closed"},
			}
		},
	})

	assert.Empty(t, healthResponseForServer(t, srv).Background, "public health must not carry task errors")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("X-Api-Key", "secret-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	var body struct {
		Background []map[string]any `json:"background"`
	}
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
	assert.Equal(t, []map[string]any{
		{"name": "vector-init", "state": "pending", "reason": "waiting for the archive upgrade"},
		{"name": "meta-webhooks", "state": "failed", "started_at": "2026-03-04T05:06:07Z", "error": "listener for user@example.com closed"},
	}, body.Background)
}
