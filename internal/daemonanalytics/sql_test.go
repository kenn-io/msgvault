package daemonanalytics

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestRunDaemonSQLQueryWithJobsServesStaleAndCoalescesFresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := cachetest.SingleMessageStore(t)
	c.Analytics.MinRebuildInterval = 0
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	require.NoError(err)
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseBuild := func() { releaseOnce.Do(func() { close(release) }) }
	firstBuild := true
	cachebuild.BuildCacheBeforeMessagesExportHook = func() error {
		if !firstBuild {
			return nil
		}
		firstBuild = false
		// The first export has already pinned its SQLite snapshot here.
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	jobs := NewJobs(ctx, nil, nil, func(context.Context, RefreshMode) error {
		_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return err
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		releaseBuild()
		cancel()
		drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 180*time.Second)
		defer drainCancel()
		require.True(jobs.WaitContext(drainCtx))
		cachebuild.BuildCacheBeforeMessagesExportHook = nil
	})
	active, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	select {
	case <-started:
	case <-ctx.Done():
		require.FailNow("cache job did not reach its export snapshot")
	}
	result, accepted, err := RunSQL(ctx, c, s, engine, "SELECT COUNT(*) FROM messages", QueryOptions{}, jobs)
	require.NoError(err, "published rows must remain readable while the builder is held")
	assert.Nil(accepted)
	require.NotNil(result.Cache)
	assert.True(result.Cache.Building)
	assert.EqualValues(1, result.Rows[0][0])
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (3, 1, 'message-3', 1, 'email', '2024-01-03 00:00:00')
	`)
	require.NoError(err)
	_, first, err := RunSQL(ctx, c, s, engine, "SELECT 1", QueryOptions{Fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(first)
	assert.NotEqual(active.JobID, first.JobID)
	assert.Equal(api.CacheBuildQueued, first.Status)
	_, second, err := RunSQL(ctx, c, s, engine, "SELECT 1", QueryOptions{Fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(second)
	assert.Equal(first.JobID, second.JobID)
	releaseBuild()
	require.Eventually(func() bool {
		job, ok := jobs.Status(first.JobID)
		return ok && (job.Status == api.CacheBuildPublished || job.Status == api.CacheBuildFailed)
	}, 180*time.Second, 10*time.Millisecond)
	job, ok := jobs.Status(first.JobID)
	require.True(ok)
	require.Equal(api.CacheBuildPublished, job.Status, job.Error)
	result, accepted, err = RunSQL(ctx, c, s, engine, "SELECT COUNT(*) FROM messages", QueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(accepted)
	assert.EqualValues(3, result.Rows[0][0], "fresh must include the write after the first builder's snapshot")
}

func TestQueryWithAutomaticCacheBuildsDisabledServesStaleWithoutStartingJob(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := cachetest.SingleMessageStore(t)
	c.Analytics.AutoBuildCache = false
	c.Analytics.MinRebuildInterval = 0
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	require.NoError(err)
	started := make(chan struct{}, 1)
	jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error {
		started <- struct{}{}
		return nil
	})
	result, accepted, err := RunSQL(t.Context(), c, s, engine, "SELECT COUNT(*) FROM messages", QueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(accepted)
	require.NotNil(result.Cache)
	assert.NotEmpty(result.Cache.StaleReason)
	assert.False(jobs.Active())
	select {
	case <-started:
		assert.Fail("automatic cache build started despite auto_build_cache=false")
	default:
	}
	_, forced, err := RunSQL(t.Context(), c, s, engine, "SELECT 1", QueryOptions{Fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(forced)
	assert.NotEmpty(forced.JobID)
}

func TestFreshQueryVerifiesCleanPublicationInBackground(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := cachetest.SingleMessageStore(t)
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	started := make(chan RefreshMode, 1)
	jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
		started <- mode
		return nil
	})
	result, accepted, err := RunSQL(t.Context(), c, s, engine, "SELECT 1", QueryOptions{Fresh: true}, jobs)
	require.NoError(err)
	assert.Nil(result)
	require.NotNil(accepted)
	assert.NotEmpty(accepted.JobID)
	select {
	case mode := <-started:
		assert.Equal(RefreshAuto, mode)
	case <-time.After(time.Second):
		require.FailNow("fresh query did not start cache verification")
	}
}

func TestSQLAnalyticsModeQueryQueuesMissingCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	engine := query.NewEngine(s.DB(), false)
	t.Cleanup(func() { _ = engine.Close() })
	started := make(chan RefreshMode, 1)
	jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
		started <- mode
		return nil
	})
	result, accepted, err := RunSQL(t.Context(), c, s, engine, "SELECT 1", QueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(result)
	require.NotNil(accepted)
	assert.NotEmpty(accepted.JobID)
	select {
	case mode := <-started:
		assert.Equal(RefreshAuto, mode)
	case <-time.After(time.Second):
		require.FailNow("missing cache did not queue recovery")
	}
}

func TestQueryUsesPublishedParquetWhenDaemonEngineIsSQLite(t *testing.T) {
	c, s := cachetest.SingleMessageStore(t)
	_, buildErr := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, buildErr)
	sqliteEngine := query.NewEngine(s.DB(), false)
	t.Cleanup(func() { _ = sqliteEngine.Close() })
	// Model a SQL-capable fallback without changing the real SQLite engine.
	// Cache queries must still go to DuckDB when a publication exists.
	engine := &sqlCapableSQLiteFallback{Engine: sqliteEngine}
	jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error { return nil })

	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineSQL} {
		t.Run(mode, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			c.Analytics.Engine = mode
			result, accepted, err := RunSQL(t.Context(), c, s, engine,
				"SELECT COUNT(*) FROM v_senders", QueryOptions{}, jobs)
			requirements.NoError(err)
			assertions.Nil(accepted)
			requirements.NotNil(result)
			requirements.NotNil(result.Cache)
			assertions.EqualValues(0, result.Rows[0][0])
		})
	}
}

type sqlCapableSQLiteFallback struct{ query.Engine }

func (*sqlCapableSQLiteFallback) QuerySQL(context.Context, string) (*query.QueryResult, error) {
	return nil, errors.New("cache query reached SQLite fallback")
}

func TestQueryQueuesRepairWhenPublishedShardDisappears(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh-%t", fresh), func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			c, s := cachetest.SingleMessageStore(t)
			_, buildErr := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			require.NoError(t, buildErr)
			c.Analytics.AutoBuildCache = true
			engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), c, s)
			requirements.NoError(err)
			t.Cleanup(func() { _ = engine.Close() })
			shards, err := filepath.Glob(filepath.Join(c.AnalyticsDir(), "messages", "*", "*.parquet"))
			requirements.NoError(err)
			requirements.NotEmpty(shards)
			requirements.NoError(os.Remove(shards[0]))
			started := make(chan RefreshMode, 1)
			jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
				started <- mode
				return nil
			})

			result, accepted, err := RunSQL(t.Context(), c, s, engine,
				"SELECT COUNT(*) FROM v_senders", QueryOptions{Fresh: fresh}, jobs)
			requirements.NoError(err)
			assertions.Nil(result)
			requirements.NotNil(accepted)
			assertions.NotEmpty(accepted.JobID)
			assertions.Nil(accepted.Cache, "damaged publication must not be advertised as queryable")
			select {
			case mode := <-started:
				assertions.Equal(RefreshAuto, mode)
			case <-time.After(time.Second):
				requirements.FailNow("cache repair did not start")
			}
		})
	}
}

func TestRunDaemonSQLQueryReturnsCancellationWhenCachePublicationIsLocked(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	engine := query.NewEngine(s.DB(), false)
	defer func() { _ = engine.Close() }()

	publicationLock, err := cachebuild.CacheBuildFileLock(c.AnalyticsDir())
	require.NoError(err)
	require.NoError(publicationLock.Lock())
	t.Cleanup(func() { _ = publicationLock.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error {
		return errors.New("canceled query must not start a rebuild")
	})
	_, accepted, err := RunSQL(ctx, c, s, engine, "select 1", QueryOptions{}, jobs)

	require.ErrorIs(err, context.Canceled)
	assert.Nil(accepted)
	assert.False(jobs.Active(), "a canceled query must stop before starting a cache rebuild")
}
