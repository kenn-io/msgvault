package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/testutil"
)

func failingBeeperTracker(t *testing.T) *syncalert.Tracker {
	t.Helper()
	tracker := syncalert.NewTracker(nil)
	for range syncalert.FailingThreshold {
		tracker.Record(t.Context(), "beeper", "acct-1", errors.New("unauthorized (401): mint a new token"))
	}
	tracker.Record(t.Context(), "gmail", "ok@example.com", nil)
	return tracker
}

func TestHealthDegradesWhileSourceIsFailing(t *testing.T) {
	t.Parallel()
	tracker := failingBeeperTracker(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger:         testLogger(),
		FailingSources: tracker.Failing,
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

	tracker.Record(t.Context(), "beeper", "acct-1", nil)
	assert.Equal(t, HealthStatusOK, healthResponseForServer(t, srv).Status, "health recovers with the source")
}

func TestSourceStatusReportsFailingRun(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("beeper", "acct-1")
	require.NoError(t, err)
	tracker := failingBeeperTracker(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:          st,
		Logger:         testLogger(),
		FailingSources: tracker.Failing,
	})

	status := sourceStatusFor(t, srv)
	assert.Equal(t, syncalert.FailingThreshold, status.ConsecutiveFailures)
	require.NotNil(t, status.FailingSince)
}
