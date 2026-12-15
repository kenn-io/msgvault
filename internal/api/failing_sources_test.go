package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
		Config:     &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger:     testLogger(),
		SyncAlerts: monitor.Snapshot,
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
		Config:     &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:      st,
		Logger:     testLogger(),
		SyncAlerts: monitor.Snapshot,
	})

	status := sourceStatusFor(t, srv)
	assert.Equal(t, syncalert.FailingThreshold, status.ConsecutiveFailures)
	require.NotNil(t, status.FailingSince)
}

func TestHealthReportsNeedsAttentionSeparatelyFromDegraded(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	snap := syncalert.Snapshot{
		Attention: []syncalert.AttentionSource{{
			SourceID:            11,
			SourceType:          "beeper",
			Identifier:          "dead-bridge",
			Reason:              syncalert.AttentionReasonReanchorRequired,
			Hint:                syncalert.ReanchorHint(11, "dead-bridge"),
			ConsecutiveFailures: 3,
			FailingSince:        time.Now().UTC(),
			LastError:           "anchor mismatch",
		}},
	}
	monitor := syncalert.NewSnapshotMonitor(func(context.Context) (syncalert.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return snap, nil
	}, nil, testLogger())
	require.NoError(t, monitor.Refresh(t.Context()))

	srv := NewServerWithOptions(ServerOptions{
		Config:     &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger:     testLogger(),
		SyncAlerts: monitor.Snapshot,
	})

	public := healthResponseForServer(t, srv)
	assert.Equal(t, HealthStatusNeedsAttention, public.Status, "attention source must not report degraded")
	assert.Empty(t, public.FailingSources)
	assert.Empty(t, public.AttentionSources, "public health must not name attention sources")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("X-Api-Key", "secret-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	var owner HealthResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &owner))
	assert.Equal(t, HealthStatusNeedsAttention, owner.Status)
	assert.Empty(t, owner.FailingSources)
	require.Len(t, owner.AttentionSources, 1)
	assert.Equal(t, int64(11), owner.AttentionSources[0].SourceID)
	assert.Equal(t, "dead-bridge", owner.AttentionSources[0].Identifier)
	assert.Equal(t, syncalert.AttentionReasonReanchorRequired, owner.AttentionSources[0].Reason)
	assert.Contains(t, owner.AttentionSources[0].Hint, "update-account --source-id 11 --history-only")

	// When a schedulable source is also failing, degraded takes precedence while
	// owner /api/v1/health reports both lists.
	mu.Lock()
	snap.Failing = []syncalert.Source{{
		SourceID:            12,
		SourceType:          "beeper",
		Identifier:          "live-failing",
		ConsecutiveFailures: 3,
		FailingSince:        time.Now().UTC(),
		LastError:           "unauthorized (401)",
	}}
	mu.Unlock()
	require.NoError(t, monitor.Refresh(t.Context()))

	assert.Equal(t, HealthStatusDegraded, healthResponseForServer(t, srv).Status)
	resp2 := httptest.NewRecorder()
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req2.Header.Set("X-Api-Key", "secret-key")
	srv.Router().ServeHTTP(resp2, req2)
	require.Equal(t, http.StatusOK, resp2.Code)
	var ownerBoth HealthResponse
	require.NoError(t, json.Unmarshal(resp2.Body.Bytes(), &ownerBoth))
	assert.Equal(t, HealthStatusDegraded, ownerBoth.Status)
	assert.Len(t, ownerBoth.FailingSources, 1)
	assert.Len(t, ownerBoth.AttentionSources, 1)

	// Clearing both returns status to ok.
	mu.Lock()
	snap = syncalert.Snapshot{}
	mu.Unlock()
	require.NoError(t, monitor.Refresh(t.Context()))
	assert.Equal(t, HealthStatusOK, healthResponseForServer(t, srv).Status)
}

func TestUpdateCLIAccountHistoryOnlyNotifiesSyncAlerts(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "dead-bridge")
	require.NoError(t, err)

	var pokes atomic.Int32
	srv := NewServerWithOptions(ServerOptions{
		Config:                   &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:                    st,
		Logger:                   testLogger(),
		OnSourceLifecycleChanged: func() { pokes.Add(1) },
	})

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/account",
		strings.NewReader(fmt.Sprintf(`{"source_id":%d,"history_only":true}`, src.ID)),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, int32(1), pokes.Load(), "history-only update must poke the sync-alert monitor")
}
