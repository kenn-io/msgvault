package cmd

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil"
)

type failingCardDAVService struct {
	scheduledCardDAVFixture
}

func (f *failingCardDAVService) Sync(context.Context, carddav.SyncOptions) (carddav.SyncResult, error) {
	return carddav.SyncResult{}, errors.New("later book failed")
}

func TestCardDAVSchedulerRequestsCacheRebuildAfterFailedSync(t *testing.T) {
	req := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = true
	requests := make(chan string, 2)
	refresher := newBackgroundCacheRefresher(t.Context(), func(_ context.Context, id string) error {
		requests <- id
		return nil
	}, nil)
	old := daemonCacheRefresher
	daemonCacheRefresher = refresher
	t.Cleanup(func() {
		daemonCacheRefresher = old
		req.NoError(refresher.Shutdown(context.WithoutCancel(t.Context())))
	})
	sched := scheduler.New(nil)
	t.Cleanup(func() { sched.Stop() })
	service := &failingCardDAVService{}
	req.NoError(reconcileCardDAVSchedulerJob(sched, config.CardDAVConfig{Enabled: true, Schedule: "0 */6 * * *"}, service, slog.New(slog.DiscardHandler), config.DefaultCardDAVConnection, testInvocationWithConfig(cfg), nil))
	req.ErrorContains(sched.TriggerJob(api.CardDAVJobName), "later book failed")
	select {
	case id := <-requests:
		req.Equal("carddav", id)
	case <-time.After(10 * time.Second):
		req.FailNow("cache refresh was not requested")
	}
}

func TestCardDAVIdentityRefreshRunsWithCurrentCacheAndQueuesRepairOnFailure(t *testing.T) {
	req := require.New(t)
	checks := assert.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	analyticsDir := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	first, err := st.EnsureParticipant("first@example.test", "First", "example.test")
	req.NoError(err)
	second, err := st.EnsureParticipant("second@example.test", "Second", "example.test")
	req.NoError(err)
	_, err = cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
	req.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	req.NoError(err)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = dir
	cfg.Data.DatabaseURL = dbPath
	cfg.Analytics.AutoBuildCache = true
	refreshErr := errors.New("identity cache refresh interrupted")
	oldDerived, oldScheduled := runDerivedCacheSubprocess, runScheduledBuildCacheSubprocess
	runDerivedCacheSubprocess = func(context.Context, string) error { return refreshErr }
	repaired := make(chan struct{}, 1)
	runScheduledBuildCacheSubprocess = func(ctx context.Context) error {
		_, err := cachebuild.BuildDerivedOnly(ctx, dbPath, analyticsDir)
		if err == nil {
			repaired <- struct{}{}
		}
		return err
	}
	t.Cleanup(func() {
		runDerivedCacheSubprocess = oldDerived
		runScheduledBuildCacheSubprocess = oldScheduled
	})

	adapter := &storeAPIAdapter{store: st, config: cfg, analyticsDir: analyticsDir}
	_, err = adapter.RefreshIdentityDatasets(t.Context())
	req.ErrorIs(err, refreshErr)

	_, err = st.LinkParticipants(first, second)
	req.NoError(err)
	revision, err := st.IdentityRevision()
	req.NoError(err)
	checks.Greater(revision, before.IdentityRevision)
	req.True(cachebuild.NeedsBuildForScheduledRefresh(t.Context(), dbPath, analyticsDir).NeedsBuild)

	refresher := newBackgroundCacheRefresher(adapter.invocationContext(t.Context()), nil, nil)
	oldRefresher := daemonCacheRefresher
	daemonCacheRefresher = refresher
	t.Cleanup(func() {
		daemonCacheRefresher = oldRefresher
		req.NoError(refresher.Shutdown(context.WithoutCancel(t.Context())))
	})
	_, err = adapter.RefreshIdentityDatasets(t.Context())
	req.ErrorIs(err, refreshErr)
	select {
	case <-repaired:
	case <-time.After(5 * time.Second):
		req.FailNow("background worker did not publish the repaired identity cache")
	}
	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	req.NoError(err)
	checks.Equal(revision, after.IdentityRevision)
	checks.False(cachebuild.NeedsBuildForScheduledRefresh(t.Context(), dbPath, analyticsDir).NeedsBuild)
}

func TestRefreshIdentityDatasetsDoesNotQueueRecoveryOnCanceledContext(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	analyticsDir := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = dir
	cfg.Data.DatabaseURL = dbPath
	cfg.Analytics.AutoBuildCache = true

	synctest.Test(t, func(t *testing.T) {
		req := require.New(t)
		queued := make(chan string, 1)
		refresher := newBackgroundCacheRefresher(t.Context(), func(_ context.Context, id string) error {
			queued <- id
			return nil
		}, nil)
		oldRefresher := daemonCacheRefresher
		daemonCacheRefresher = refresher
		defer func() {
			daemonCacheRefresher = oldRefresher
			req.NoError(refresher.Shutdown(t.Context()))
		}()

		oldDerived := runDerivedCacheSubprocess
		runDerivedCacheSubprocess = func(ctx context.Context, _ string) error { return ctx.Err() }
		defer func() { runDerivedCacheSubprocess = oldDerived }()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		adapter := &storeAPIAdapter{store: st, config: cfg, analyticsDir: analyticsDir}
		_, err := adapter.RefreshIdentityDatasets(ctx)
		req.ErrorIs(err, context.Canceled)

		// Let any goroutine spawned by daemonCacheRefresher.Request run and
		// settle before asserting no recovery rebuild was queued.
		synctest.Wait()
		select {
		case id := <-queued:
			req.FailNowf("unexpected background cache rebuild queued on canceled context", "identifier=%q", id)
		default:
		}
	})
}
