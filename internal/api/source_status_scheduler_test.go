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

func TestParcelSourceStatusAndTriggerFollowConfiguredAccount(t *testing.T) {
	t.Parallel()
	const (
		configuredAccount = "current@example.test"
		previousAccount   = "previous@example.test"
		configuredJob     = "parcel:" + configuredAccount
	)
	st := testutil.NewTestStore(t)
	for _, account := range []string{configuredAccount, previousAccount} {
		_, err := st.GetOrCreateSourceContext(t.Context(), "parcel", account)
		require.NoError(t, err)
	}
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{configuredJob: true}
	sched.jobStatuses = []JobStatus{{Name: configuredJob, Schedule: "*/30 * * * *"}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response SourceStatusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Sources, 2)
	for _, status := range response.Sources {
		if status.Identifier == configuredAccount {
			assert.True(t, status.Scheduled)
			assert.Equal(t, "*/30 * * * *", status.Schedule)
			assert.True(t, status.CanSync)
		} else {
			assert.Equal(t, previousAccount, status.Identifier)
			assert.False(t, status.Scheduled)
			assert.False(t, status.CanSync)
		}
	}
	w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+previousAccount+"?source_type=parcel")
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+configuredAccount+"?source_type=parcel")
	assert.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Equal(t, []string{configuredJob}, sched.startedJobs)
}
