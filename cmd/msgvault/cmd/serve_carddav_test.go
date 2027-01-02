package cmd

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
)

type scheduledCardDAVFixture struct {
	syncs   int
	options []carddav.SyncOptions
}

func TestRecoverCardDAVSyncRunsAtStartupTerminalizesOrphansAndLogsOnlyCount(t *testing.T) {
	require := require.New(t)
	assertions := assert.New(t)
	st := lendTestArchive(t)
	_, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{
		AccountID: carddavrecord.DefaultAccountID,
		Trigger:   carddavrepo.SyncTriggerScheduled,
	})
	require.NoError(err)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(recoverCardDAVSyncRunsAtStartup(t.Context(), st, logger))
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assertions.Equal(carddavrepo.SyncRunFailed, runs[0].State)
	assertions.Equal("daemon_restarted", runs[0].ErrorCode)
	assertions.Contains(logs.String(), "count=1")
	assertions.NotContains(strings.ToLower(logs.String()), "error_message")
}

func TestRecoverCardDAVSyncRunsAtStartupReturnsFailure(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `DROP TABLE carddav_sync_runs`)
	require.NoError(t, err)

	err = recoverCardDAVSyncRunsAtStartup(t.Context(), st, slog.New(slog.DiscardHandler))
	require.Error(t, err)
	assert.ErrorContains(t, err, "recover CardDAV sync runs")
}

func (f *scheduledCardDAVFixture) Sync(_ context.Context, options carddav.SyncOptions) (carddav.SyncResult, error) {
	f.syncs++
	f.options = append(f.options, options)
	return carddav.SyncResult{}, nil
}
func (f *scheduledCardDAVFixture) ListBooks(context.Context) ([]carddavrecord.AddressBook, error) {
	return nil, nil
}
func (f *scheduledCardDAVFixture) SetBookRoles(context.Context, int64, carddav.BookRoles) error {
	return nil
}
func (f *scheduledCardDAVFixture) PublicationView(context.Context, int64) (*carddav.PublicationView, error) {
	return &carddav.PublicationView{}, nil
}
func (f *scheduledCardDAVFixture) PublishPerson(context.Context, int64) error { return nil }
func (f *scheduledCardDAVFixture) PreviewPublication(context.Context, int64) (*carddav.PublicationPreview, error) {
	return nil, nil //nolint:nilnil // scheduler fixture never previews
}
func (f *scheduledCardDAVFixture) PublishReviewedPerson(context.Context, int64, string) error {
	return nil
}
func (f *scheduledCardDAVFixture) UnpublishPersonFromBook(context.Context, int64, int64) error {
	return nil
}
func (f *scheduledCardDAVFixture) UnpublishPersonWithOptions(context.Context, int64, carddav.UnpublishOptions) error {
	return nil
}
func (f *scheduledCardDAVFixture) ListConflictViews(context.Context) ([]carddav.ConflictListItem, error) {
	return nil, nil
}
func (f *scheduledCardDAVFixture) GetConflictView(context.Context, int64) (*carddav.ConflictDetail, error) {
	return nil, carddavrecord.ErrConflictNotFound
}
func (f *scheduledCardDAVFixture) ResolveConflictAtRevision(context.Context, int64, carddav.ResolutionChoice, *int64) error {
	return nil
}
func (f *scheduledCardDAVFixture) ResolveConflictWithOptions(context.Context, int64, carddav.ResolutionChoice, carddav.ResolveConflictOptions) error {
	return nil
}

func TestRegisterCardDAVSchedulerJobRequiresEnabledSchedule(t *testing.T) {
	tests := []struct {
		name       string
		config     config.CardDAVConfig
		wantStatus []scheduler.JobStatus
	}{
		{name: "disabled with schedule", config: config.CardDAVConfig{Schedule: "0 */6 * * *"}},
		{name: "enabled without schedule", config: config.CardDAVConfig{Enabled: true}},
		{name: "enabled and scheduled", config: config.CardDAVConfig{Enabled: true, Schedule: "0 */6 * * *"}, wantStatus: []scheduler.JobStatus{{Name: api.CardDAVJobName, Schedule: "0 */6 * * *"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			sched := scheduler.New(nil)
			t.Cleanup(func() { sched.Stop() })
			service := &scheduledCardDAVFixture{}
			logger := slog.New(slog.DiscardHandler)
			require.NoError(reconcileCardDAVSchedulerJob(sched, tt.config, service, logger, config.DefaultCardDAVConnection, nil, nil))
			status := sched.JobStatus()
			if len(tt.wantStatus) == 0 {
				assertions.Empty(status)
				return
			}
			require.Len(status, 1)
			assertions.Equal(tt.wantStatus[0].Name, status[0].Name)
			assertions.Equal(tt.wantStatus[0].Schedule, status[0].Schedule)
		})
	}
}

func TestRegisterCardDAVSchedulerJobSkipsUnavailableService(t *testing.T) {
	sched := scheduler.New(nil)
	t.Cleanup(func() { sched.Stop() })

	require.NoError(t, reconcileCardDAVSchedulerJob(sched,
		config.CardDAVConfig{Enabled: true, Schedule: "0 */6 * * *"}, nil,
		slog.New(slog.DiscardHandler), config.DefaultCardDAVConnection, nil, nil))
	assert.False(t, sched.IsJobScheduled(api.CardDAVJobName))
}

func TestGoogleCardDAVSchedulerWaitsForAuthorization(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	dir := t.TempDir()
	secrets := filepath.Join(dir, "client.json")
	required.NoError(os.WriteFile(secrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","redirect_uris":["https://archive.example/"]}}`), 0600))
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.OAuth.ClientSecrets = secrets
	cfg.CardDAV = config.CardDAVConfig{Provider: "google", BaseURL: carddav.GoogleDiscoveryURL, Username: "person@example.com", Enabled: true, Schedule: "0 1 * * *"}
	required.NoError(cfg.Save())
	st := testutil.NewTestStore(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(testCtx, store.CardDAVDiscoveryInput{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		PrincipalURL: "https://www.googleapis.com/principal/", HomeURL: "https://www.googleapis.com/contacts/",
	})
	required.NoError(err)
	required.NoError(carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Google: true, BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}))
	logger := slog.New(slog.DiscardHandler)
	controller, err := api.NewCardDAVController(cfg, st, logger)
	required.NoError(err)
	required.NotNil(controller.Current(), "manual operations retain a runtime that can load new credentials")
	sched := scheduler.New(nil)
	t.Cleanup(func() { sched.Stop() })
	controller.SetScheduleReconciler(func(settings config.CardDAVConfig, service api.CardDAVOperations) error {
		return reconcileCardDAVSchedulerJob(sched, settings, service, logger, config.DefaultCardDAVConnection, nil, nil)
	})
	required.NoError(controller.ReconcileSchedule(t.Context()))
	status, err := controller.Status(testCtx, "")
	required.NoError(err)
	assertions.Equal("google_authorization_required", status.RepairReason)
	assertions.False(sched.IsJobScheduled(api.CardDAVJobName), "startup must skip an unauthorized Google account")

	request := api.CardDAVAccountRequest{Provider: "google", Username: cfg.CardDAV.Username, Enabled: new(true), Schedule: "0 2 * * *"}
	_, err = controller.Save(testCtx, request)
	required.NoError(err)
	assertions.False(sched.IsJobScheduled(api.CardDAVJobName), "schedule-only saves must also skip missing authorization")

	// A CLI authorization is picked up when the account is saved again.
	tokenPath := filepath.Join(cfg.TokensDir(), cfg.CardDAV.Username+".json")
	token := fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
	required.NoError(os.WriteFile(tokenPath, []byte(token), 0600))
	request.Schedule = "0 3 * * *"
	_, err = controller.Save(testCtx, request)
	required.NoError(err)
	assertions.True(sched.IsJobScheduled(api.CardDAVJobName))
	jobs := sched.JobStatus()
	required.Len(jobs, 1)
	assertions.Equal(request.Schedule, jobs[0].Schedule)

	required.NoError(os.Remove(tokenPath))
	request.Schedule = "0 4 * * *"
	_, err = controller.Save(testCtx, request)
	required.NoError(err)
	assertions.False(sched.IsJobScheduled(api.CardDAVJobName), "saving after credentials are removed must unschedule the account")
}

func TestReconcileCardDAVSchedulerJobUpdatesRunsAndRemovesStableJob(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	tracker := &fakeDaemonWorkTracker{allow: true}
	sched := scheduler.New(nil).WithWorkTracker(tracker)
	t.Cleanup(func() { sched.Stop() })
	service := &scheduledCardDAVFixture{}
	logger := slog.New(slog.DiscardHandler)

	require.NoError(reconcileCardDAVSchedulerJob(sched, config.CardDAVConfig{Enabled: true, Schedule: "0 1 * * *"}, service, logger, config.DefaultCardDAVConnection, nil, nil))
	require.NoError(sched.TriggerJob(api.CardDAVJobName))
	assertions.Equal(1, service.syncs)
	require.Len(service.options, 1)
	assertions.Equal(carddavrepo.SyncTriggerScheduled, service.options[0].Trigger)
	begin, done := tracker.counts()
	assertions.Equal(1, begin)
	assertions.Equal(1, done)

	require.NoError(reconcileCardDAVSchedulerJob(sched, config.CardDAVConfig{Enabled: true, Schedule: "0 2 * * *"}, service, logger, config.DefaultCardDAVConnection, nil, nil))
	status := sched.JobStatus()
	require.Len(status, 1)
	assertions.Equal("0 2 * * *", status[0].Schedule)
	require.NoError(sched.TriggerJob(api.CardDAVJobName))
	assertions.Equal(2, service.syncs)

	require.NoError(reconcileCardDAVSchedulerJob(sched, config.CardDAVConfig{Enabled: false, Schedule: "0 2 * * *"}, service, logger, config.DefaultCardDAVConnection, nil, nil))
	assertions.False(sched.IsJobScheduled(api.CardDAVJobName))
}

func TestCardDAVNamedSchedulerJobsRemainIndependent(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	sched := scheduler.New(nil)
	t.Cleanup(func() { sched.Stop() })
	logger := slog.New(slog.DiscardHandler)
	primary, work := &scheduledCardDAVFixture{}, &scheduledCardDAVFixture{}
	settings := config.CardDAVConfig{Enabled: true, Schedule: "0 1 * * *"}
	require.NoError(reconcileCardDAVSchedulerJob(sched, settings, primary, logger, config.DefaultCardDAVConnection, nil, nil))
	require.NoError(reconcileCardDAVSchedulerJob(sched, settings, work, logger, "work", nil, nil))
	require.Len(sched.JobStatus(), 2)
	require.NoError(sched.TriggerJob("carddav:work"))
	assertions.Equal(0, primary.syncs)
	assertions.Equal(1, work.syncs)
	require.Len(work.options, 1)
	assertions.Equal(carddavrepo.SyncTriggerScheduled, work.options[0].Trigger)
	settings.Schedule = "0 2 * * *"
	require.NoError(reconcileCardDAVSchedulerJob(sched, settings, work, logger, "work", nil, nil))
	require.Len(sched.JobStatus(), 2)
	require.NoError(sched.TriggerJob(api.CardDAVJobName))
	assertions.Equal(1, primary.syncs)
	for _, job := range sched.JobStatus() {
		if job.Name == api.CardDAVJobName {
			assertions.Equal("0 1 * * *", job.Schedule)
		} else {
			assertions.Equal("0 2 * * *", job.Schedule)
		}
	}
	for _, settings := range []config.CardDAVConfig{{Enabled: false, Schedule: "0 2 * * *"}, {Enabled: true, Schedule: "0 2 * * *"}} {
		require.NoError(reconcileCardDAVSchedulerJob(sched, settings, nil, logger, "work", nil, nil))
		assertions.False(sched.IsJobScheduled("carddav:work"))
		assertions.True(sched.IsJobScheduled(api.CardDAVJobName))
	}
}

func TestReconcileCardDAVSchedulerJobSkipsWithErrorDuringArchiveUpgrade(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	sched := scheduler.New(nil)
	t.Cleanup(func() { sched.Stop() })
	service := &scheduledCardDAVFixture{}
	pending := true

	require.NoError(reconcileCardDAVSchedulerJob(
		sched,
		config.CardDAVConfig{Enabled: true, Schedule: "0 1 * * *"},
		service,
		slog.New(slog.DiscardHandler),
		config.DefaultCardDAVConnection,
		nil,
		func() bool { return pending },
	))
	require.True(sched.IsJobScheduled(api.CardDAVJobName), "configured CardDAV schedule must remain visible during archive upgrade")

	err := sched.TriggerJob(api.CardDAVJobName)
	require.ErrorContains(err, "archive upgrade is running")
	assertions.Equal(0, service.syncs, "scheduled sync must not run while archive upgrade is pending")

	pending = false
	require.NoError(sched.TriggerJob(api.CardDAVJobName))
	assertions.Equal(1, service.syncs)
}
