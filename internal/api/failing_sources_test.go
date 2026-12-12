package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/testutil"
)

// failingBeeper returns a monitor that reports one failing Beeper source
// until heal is called.
func failingBeeper(t *testing.T) (monitor *syncalert.Monitor, heal func()) {
	t.Helper()
	var mu sync.Mutex
	failing := []syncalert.Source{{
		SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: syncalert.FailingThreshold,
		FailingSince: time.Now().UTC(), LastError: "unauthorized (401): mint a new token",
	}}
	monitor = syncalert.NewMonitor(func(context.Context) ([]syncalert.Source, error) {
		mu.Lock()
		defer mu.Unlock()
		return failing, nil
	}, nil, testLogger())
	require.NoError(t, monitor.Refresh(t.Context()))
	return monitor, func() {
		mu.Lock()
		failing = nil
		mu.Unlock()
		require.NoError(t, monitor.Refresh(t.Context()))
	}
}

func TestHealthDegradesWhileSourceIsFailing(t *testing.T) {
	t.Parallel()
	monitor, recoverSource := failingBeeper(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger:         testLogger(),
		FailingSources: monitor.Failing,
	})

	public := healthResponseForServer(t, srv)
	assert.Equal(t, HealthStatusDegraded, public.Status, "public health stays 200 but reports degraded")
	assert.Empty(t, public.FailingSources, "public health must not name sources")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("X-Api-Key", "secret-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	var body HealthResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
	assert.Equal(t, HealthStatusDegraded, body.Status)
	require.Len(t, body.FailingSources, 1)
	got := body.FailingSources[0]
	assert.Equal(t, "beeper", got.SourceType)
	assert.Equal(t, "acct-1", got.Identifier)
	assert.Equal(t, syncalert.FailingThreshold, got.ConsecutiveFailures)
	assert.Equal(t, "unauthorized (401): mint a new token", got.LastError)
	assert.WithinDuration(t, time.Now(), got.FailingSince, time.Minute)
	assert.Nil(t, got.LastSuccessAt)

	recoverSource()
	assert.Equal(t, HealthStatusOK, healthResponseForServer(t, srv).Status, "health recovers with the source")
}

func TestSourceStatusReportsFailingRun(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("beeper", "acct-1")
	require.NoError(t, err)
	monitor, _ := failingBeeper(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:          st,
		Logger:         testLogger(),
		FailingSources: monitor.Failing,
	})

	status := sourceStatusFor(t, srv)
	assert.Equal(t, syncalert.FailingThreshold, status.ConsecutiveFailures)
	require.NotNil(t, status.FailingSince)
}
