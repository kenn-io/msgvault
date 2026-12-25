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
	"go.kenn.io/msgvault/internal/testutil"
)

func sourceStatusFor(t *testing.T, srv *Server) SourceStatus {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response SourceStatusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Sources, 1)
	return response.Sources[0]
}

func TestHandleSourceStatusReportsGenericJobQueueState(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	started := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	sched := newMockScheduler()
	sched.jobStatuses = []JobStatus{{
		Name: BeeperJobName, Schedule: "*/5 * * * *", Running: true,
		Pending: true, StartedAt: started,
	}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	status := sourceStatusFor(t, srv)
	assert.False(status.SchedulerQueued)
	assert.True(status.SchedulerPending, "a tick during the run is visible")
	require.NotNil(status.SchedulerStartedAt)
	assert.Equal(started.Format(time.RFC3339), *status.SchedulerStartedAt)
}

func TestHandleSourceStatusReportsQueuedAccountSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("gmail", "queued@example.com")
	require.NoError(err)
	sched := newMockScheduler()
	sched.scheduled["queued@example.com"] = true
	sched.statuses = []AccountStatus{{
		Email: "queued@example.com", Running: true, Queued: true, Schedule: "*/5 * * * *",
	}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	status := sourceStatusFor(t, srv)
	assert.True(status.SchedulerQueued, "a sync waiting for another job is visible")
	assert.False(status.SchedulerPending)
	assert.Nil(status.SchedulerStartedAt)
}

func TestInlineAccountRemovedFromConfigIsNotScheduled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, configured, reason string
		scheduled                bool
		triggerCode              int
	}{
		{"configured", "api.inline.chat:user:42", "", true, http.StatusAccepted},
		{"removed", "api.inline.chat:user:43", "sync_not_configured", false, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			const identifier = "api.inline.chat:user:42"
			st := testutil.NewTestStore(t)
			_, err := st.GetOrCreateSource("inline", identifier)
			require.NoError(t, err)
			sched := newMockScheduler()
			sched.scheduledJobs = map[string]bool{InlineJobName: true}
			sched.jobStatuses = []JobStatus{{Name: InlineJobName, Schedule: "*/5 * * * *"}}
			cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}}
			cfg.Inline.Accounts = []config.InlineAccount{{Identifier: tc.configured}}
			srv := NewServer(cfg, st, sched, testLogger())

			status := sourceStatusFor(t, srv)
			assert.Equal(tc.scheduled, status.Scheduled)
			assert.Equal(tc.scheduled, status.CanSync)
			assert.Equal(tc.reason, status.SyncUnavailableReason)

			response := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+identifier+"?source_type=inline")
			assert.Equal(tc.triggerCode, response.Code, response.Body.String())
		})
	}
}
