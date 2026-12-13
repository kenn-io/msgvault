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
	assert.Contains(gotPaused.SyncUnavailableHint, "sync-beeper reanchor --account signal")
	assert.Contains(gotPaused.SyncUnavailableHint, "update-account --source-id")
	assert.Contains(gotPaused.SyncUnavailableHint, "--history-only")
	assert.Nil(gotPaused.NextSyncAt)

	gotHealthy := byID[healthy.ID]
	assert.True(gotHealthy.Scheduled)
	assert.True(gotHealthy.CanSync)
	assert.Empty(gotHealthy.SyncUnavailableReason)
	assert.Empty(gotHealthy.SyncUnavailableHint)

	// Triggering sync on the paused Beeper account returns 409 with both ways out.
	triggerResp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/signal?source_type=beeper")
	require.Equal(http.StatusConflict, triggerResp.Code, triggerResp.Body.String())
	assert.Contains(triggerResp.Body.String(), "reanchor_required")
	assert.Contains(triggerResp.Body.String(), "sync-beeper reanchor --account signal")
	assert.Contains(triggerResp.Body.String(), "--history-only")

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

func TestHandleSourceStatusMarksConfigFilteredAndHistoryOnlyBeeperUnschedulable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	excluded, err := st.GetOrCreateSource("beeper", "whatsapp")
	require.NoError(err)
	unlisted, err := st.GetOrCreateSource("beeper", "telegram")
	require.NoError(err)
	historyOnlySrc, err := st.GetOrCreateSource("beeper", "retired-bridge")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(historyOnlySrc.ID), "anchor mismatch"))
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), historyOnlySrc.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(err)
	included, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)

	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{BeeperJobName: true}
	sched.jobStatuses = []JobStatus{{
		Name:     BeeperJobName,
		Schedule: "*/30 * * * *",
		NextRun:  time.Now().Add(15 * time.Minute),
	}}
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Beeper: config.BeeperConfig{
			Accounts:        []string{"signal", "whatsapp", "retired-bridge"},
			ExcludeAccounts: []string{"whatsapp"},
		},
	}
	srv := NewServer(cfg, st, sched, testLogger())

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=beeper", nil))
	require.Equal(http.StatusOK, w.Code, w.Body.String())

	var resp SourceStatusResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[int64]SourceStatus, len(resp.Sources))
	for _, src := range resp.Sources {
		byID[src.ID] = src
	}

	assert.Equal("excluded_by_config", byID[excluded.ID].SyncUnavailableReason)
	assert.False(byID[excluded.ID].Scheduled)
	assert.False(byID[excluded.ID].CanSync)
	assert.Contains(byID[excluded.ID].SyncUnavailableHint, "--history-only")

	assert.Equal("not_in_allowlist", byID[unlisted.ID].SyncUnavailableReason)
	assert.False(byID[unlisted.ID].Scheduled)
	assert.False(byID[unlisted.ID].CanSync)
	assert.Contains(byID[unlisted.ID].SyncUnavailableHint, "--history-only")

	assert.Equal("history_only", byID[historyOnlySrc.ID].SyncUnavailableReason, "history-only supersedes stale reanchor marker")
	assert.False(byID[historyOnlySrc.ID].Scheduled)
	assert.False(byID[historyOnlySrc.ID].CanSync)
	assert.Empty(byID[historyOnlySrc.ID].SyncUnavailableHint)

	assert.True(byID[included.ID].Scheduled)
	assert.True(byID[included.ID].CanSync)
	assert.Empty(byID[included.ID].SyncUnavailableReason)

	// Triggering sync on an excluded or history-only Beeper account fails closed with 409.
	excludedResp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/whatsapp?source_type=beeper")
	require.Equal(http.StatusConflict, excludedResp.Code, excludedResp.Body.String())
	assert.Contains(excludedResp.Body.String(), "excluded_by_config")

	historyResp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/retired-bridge?source_type=beeper")
	require.Equal(http.StatusConflict, historyResp.Code, historyResp.Body.String())
	assert.Contains(historyResp.Body.String(), "history_only")
}

func TestHandleSourceStatusKeepsMicrosoftCalendarSchedulableUnderGCalAllowlist(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	googleIncluded, err := st.GetOrCreateSource("gcal", "user@example.com/primary")
	require.NoError(err)
	googleUnlisted, err := st.GetOrCreateSource("gcal", "user@example.com/holidays")
	require.NoError(err)
	msCal, err := st.GetOrCreateSource("mscalendar", "user@example.com/holidays")
	require.NoError(err)

	jobName := GCalJobNameForAccountEmail("user@example.com")
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{jobName: true}
	sched.jobStatuses = []JobStatus{{
		Name:     jobName,
		Schedule: "0 */6 * * *",
		NextRun:  time.Now().Add(time.Hour),
	}}
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		GCal: []config.GCalSource{
			{
				Name:      "disabled-earlier",
				Email:     "user@example.com",
				Enabled:   false,
				Schedule:  "0 */6 * * *",
				Calendars: []string{"holidays"},
			},
			{
				Name:      "scheduled-active",
				Email:     "user@example.com",
				Enabled:   true,
				Schedule:  "0 */6 * * *",
				Calendars: []string{"primary"},
			},
		},
	}
	srv := NewServer(cfg, st, sched, testLogger())

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
	require.Equal(http.StatusOK, w.Code, w.Body.String())

	var resp SourceStatusResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[int64]SourceStatus, len(resp.Sources))
	for _, src := range resp.Sources {
		byID[src.ID] = src
	}

	assert.Empty(byID[googleIncluded.ID].SyncUnavailableReason, "later scheduled profile overrides earlier disabled profile")
	assert.True(byID[googleIncluded.ID].Scheduled)
	assert.True(byID[googleIncluded.ID].CanSync)

	assert.Equal("not_in_allowlist", byID[googleUnlisted.ID].SyncUnavailableReason)
	assert.False(byID[googleUnlisted.ID].CanSync)
	assert.Contains(byID[googleUnlisted.ID].SyncUnavailableHint, "msgvault daemon restart")

	assert.Empty(byID[msCal.ID].SyncUnavailableReason, "gcal.calendars must not exclude Microsoft calendars")
	assert.True(byID[msCal.ID].Scheduled)
	assert.True(byID[msCal.ID].CanSync)
}
