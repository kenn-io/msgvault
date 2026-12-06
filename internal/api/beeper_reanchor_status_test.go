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
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestHandleSourceStatusMarksBeeperReanchorRequiredUnschedulable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	paused, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(paused.ID), "reanchor needed"))

	healthy, err := st.GetOrCreateSource("beeper", "telegram")
	require.NoError(err)

	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{BeeperJobName: true}
	sched.jobStatuses = []JobStatus{{
		Name:     BeeperJobName,
		Schedule: "*/30 * * * *",
		NextRun:  time.Now().Add(15 * time.Minute),
	}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=beeper", nil))
	require.Equal(http.StatusOK, w.Code, w.Body.String())

	var resp SourceStatusResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[int64]SourceStatus, len(resp.Sources))
	for _, src := range resp.Sources {
		byID[src.ID] = src
	}

	gotPaused := byID[paused.ID]
	assert.False(gotPaused.Scheduled, "reanchor-required source must not report scheduled")
	assert.False(gotPaused.CanSync, "reanchor-required source must not offer Sync now")
	assert.Equal("reanchor_required", gotPaused.SyncUnavailableReason)
	assert.Nil(gotPaused.NextSyncAt)

	gotHealthy := byID[healthy.ID]
	assert.True(gotHealthy.Scheduled)
	assert.True(gotHealthy.CanSync)
	assert.Empty(gotHealthy.SyncUnavailableReason)

	// Triggering sync on the paused Beeper account returns 409 with actionable recovery guidance.
	triggerResp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/signal?source_type=beeper")
	require.Equal(http.StatusConflict, triggerResp.Code, triggerResp.Body.String())
	assert.Contains(triggerResp.Body.String(), "reanchor_required")
	assert.Contains(triggerResp.Body.String(), "sync-beeper reanchor --account signal")

	// Even if a worker exited after setting reanchor_required and left a
	// running sync_runs row behind, sourceStatus prioritizes reanchor_required
	// while retaining ActiveSync details separately.
	_, err = st.StartSync(paused.ID, "beeper")
	require.NoError(err)

	w2 := httptest.NewRecorder()
	srv.Router().ServeHTTP(w2, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=beeper", nil))
	require.Equal(http.StatusOK, w2.Code, w2.Body.String())

	var resp2 SourceStatusResponse
	require.NoError(json.Unmarshal(w2.Body.Bytes(), &resp2))
	var pausedWithActive *SourceStatus
	for i := range resp2.Sources {
		if resp2.Sources[i].ID == paused.ID {
			pausedWithActive = &resp2.Sources[i]
			break
		}
	}
	require.NotNil(pausedWithActive)
	assert.False(pausedWithActive.Scheduled)
	assert.False(pausedWithActive.CanSync)
	assert.Equal("reanchor_required", pausedWithActive.SyncUnavailableReason)
	assert.NotNil(pausedWithActive.ActiveSync, "unfinished sync details remain visible separately")
}
