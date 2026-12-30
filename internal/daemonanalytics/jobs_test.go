package daemonanalytics

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
)

func TestCacheBuildJobsCoalesceAndRetryAfterFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	jobs := NewJobs(t.Context(), nil, nil, func(ctx context.Context, mode RefreshMode) error {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-release:
			return errors.New("synthetic build failure")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	first, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	select {
	case <-started:
	case <-time.After(time.Second):
		require.FailNow("first cache job did not start")
	}
	second, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	assert.Equal(first.JobID, second.JobID)
	assert.Equal(int32(1), calls.Load())
	close(release)
	require.Eventually(func() bool {
		status, ok := jobs.Status(first.JobID)
		return ok && status.Status == api.CacheBuildFailed
	}, time.Second, 10*time.Millisecond)
	retry, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	assert.NotEqual(first.JobID, retry.JobID)
	require.Eventually(func() bool {
		status, ok := jobs.Status(retry.JobID)
		return ok && status.Status == api.CacheBuildFailed
	}, time.Second, 10*time.Millisecond)
	assert.False(jobs.Outstanding())
	assert.Equal(int32(2), calls.Load())
}

func TestCacheBuildJobsVerifyWhenDue(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	started := make(chan RefreshMode, 2)
	jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
		started <- mode
		return nil
	})
	now := time.Now().UTC()
	interval := time.Hour
	require.NoError(jobs.verifyWhenDue(now, interval, now))
	assert.Empty(started)
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now))
	require.Eventually(func() bool { return len(started) == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(RefreshScheduled, <-started)
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now.Add(interval/2)))
	assert.Empty(started)
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now.Add(interval)))
	require.Eventually(func() bool { return len(started) == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(RefreshScheduled, <-started)
}

func TestCacheBuildJobsOverlappingSyncs(t *testing.T) {
	jobs := NewJobs(t.Context(), nil, nil, nil)
	first, second := jobs.Expect(), jobs.Expect()
	assert.True(t, jobs.Outstanding())
	assert.False(t, jobs.Active())
	first()
	assert.True(t, jobs.Outstanding())
	second()
	assert.False(t, jobs.Outstanding())
}

func TestCacheBuildJobsSyncDuringBuildGetsFollowup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		release := make(chan struct{})
		var modes []RefreshMode
		jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
			modes = append(modes, mode)
			<-release
			return nil
		})
		first, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		synctest.Wait()
		assert.True(jobs.Outstanding())
		pending, err := jobs.AcceptAfterWrite(RefreshScheduled)
		require.NoError(err)
		assert.NotEqual(first.JobID, pending.JobID)
		assert.Equal(api.CacheBuildQueued, pending.Status)
		assert.True(jobs.Outstanding())
		coalesced, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		assert.Equal(pending.JobID, coalesced.JobID)
		release <- struct{}{}
		synctest.Wait()
		firstStatus, ok := jobs.Status(first.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildPublished, firstStatus.Status)
		pendingStatus, ok := jobs.Status(pending.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildRunning, pendingStatus.Status)
		assert.Equal([]RefreshMode{RefreshAuto, RefreshAuto}, modes)
		// Once the follow-up has started, another write needs a later snapshot.
		next, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		assert.NotEqual(pending.JobID, next.JobID)
		close(release)
		synctest.Wait()
		assert.False(jobs.Outstanding())
		for _, id := range []string{pending.JobID, next.JobID} {
			status, ok := jobs.Status(id)
			require.True(ok)
			assert.Equal(api.CacheBuildPublished, status.Status)
		}
	})
}

func TestCacheBuildJobsFailedVerificationRetriesSoon(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var calls atomic.Int32
	jobs := NewJobs(t.Context(), nil, nil, func(_ context.Context, mode RefreshMode) error {
		calls.Add(1)
		return errors.New("synthetic verification failure")
	})
	now := time.Now().UTC()
	interval := time.Hour
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now))
	require.Eventually(func() bool { return calls.Load() == 1 && !jobs.Active() }, time.Second, 10*time.Millisecond)
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now.Add(30*time.Second)))
	assert.Equal(int32(1), calls.Load())
	require.NoError(jobs.verifyWhenDue(now.Add(-interval), interval, now.Add(2*time.Minute)))
	require.Eventually(func() bool { return calls.Load() == 2 }, time.Second, 10*time.Millisecond)
}

func TestCacheBuildJobsWaitsForShutdown(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	jobs := NewJobs(ctx, nil, nil, func(context.Context, RefreshMode) error {
		close(started)
		<-release
		return nil
	})
	_, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	<-started
	cancel()
	waitCtx, stopWait := context.WithTimeout(t.Context(), 20*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the job blocks on release past the wait
	defer stopWait()
	require.False(jobs.WaitContext(waitCtx))
	close(release)
	completeCtx, stopComplete := context.WithTimeout(t.Context(), time.Second)
	defer stopComplete()
	require.True(jobs.WaitContext(completeCtx))
}

func TestCacheBuildJobsScheduledCooldownCoversAllAccepts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var calls int
		jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error {
			calls++
			return errors.New("synthetic build failure")
		})
		first, err := jobs.Accept(RefreshScheduled)
		require.NoError(err)
		synctest.Wait()
		synctest.Sleep(30 * time.Second)
		for _, accept := range []func(RefreshMode) (api.CacheBuildStatus, error){jobs.Accept, jobs.AcceptAfterWrite} {
			skipped, err := accept(RefreshScheduled)
			require.NoError(err)
			assert.Empty(skipped.JobID)
		}
		require.NoError(jobs.verifyWhenDue(time.Now().Add(-time.Hour), time.Hour, time.Now()))
		synctest.Wait()
		assert.Equal(1, calls)
		explicit, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		assert.NotEmpty(explicit.JobID)
		synctest.Wait()
		assert.Equal(2, calls)
		synctest.Sleep(31 * time.Second)
		retry, err := jobs.Accept(RefreshScheduled)
		require.NoError(err)
		assert.NotEmpty(retry.JobID)
		assert.NotEqual(first.JobID, retry.JobID)
		synctest.Wait()
		assert.Equal(3, calls)
	})
}

func TestCacheBuildJobsFailedBuildDefersOnlyScheduledFollowup(t *testing.T) {
	for _, mode := range []RefreshMode{RefreshScheduled, RefreshAuto} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				release := make(chan struct{})
				var calls int
				jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error {
					calls++
					<-release
					if calls == 1 {
						return errors.New("synthetic build failure")
					}
					return nil
				})
				_, err := jobs.Accept(RefreshScheduled)
				require.NoError(err)
				synctest.Wait()
				pending, err := jobs.AcceptAfterWrite(mode)
				require.NoError(err)
				close(release)
				synctest.Wait()
				status, ok := jobs.Status(pending.JobID)
				require.True(ok)
				if mode == RefreshScheduled {
					assert.Equal(1, calls)
					assert.Equal(api.CacheBuildFailed, status.Status)
					assert.Contains(status.Error, "retry")
				} else {
					assert.Equal(2, calls)
					assert.Equal(api.CacheBuildPublished, status.Status)
				}
			})
		})
	}
}

func TestCacheBuildJobsRetainsRecentCompletionsAndOutstandingJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		release := make(chan struct{})
		var block bool
		jobs := NewJobs(t.Context(), nil, nil, func(context.Context, RefreshMode) error {
			if block {
				<-release
			}
			return nil
		})
		var completed []string
		for range 102 {
			job, err := jobs.Accept(RefreshAuto)
			require.NoError(err)
			completed = append(completed, job.JobID)
			synctest.Wait()
		}
		for i, id := range completed {
			_, ok := jobs.Status(id)
			assert.Equal(i >= 2, ok)
		}
		block = true
		active, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		synctest.Wait()
		pending, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		assert.NotEqual(active.JobID, pending.JobID)
		release <- struct{}{}
		synctest.Wait()
		_, ok := jobs.Status(completed[2])
		assert.False(ok)
		status, ok := jobs.Status(active.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildPublished, status.Status)
		status, ok = jobs.Status(pending.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildRunning, status.Status)
		close(release)
		synctest.Wait()
	})
}

func TestCacheBuildJobsShutdownSettlesPendingAndQuietsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var logs bytes.Buffer
		var calls int
		jobs := NewJobs(ctx, nil, slog.New(slog.NewTextHandler(&logs, nil)), func(ctx context.Context, _ RefreshMode) error {
			calls++
			<-ctx.Done()
			return errors.New("subprocess terminated")
		})
		first, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		synctest.Wait()
		pending, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		cancel()
		synctest.Wait()
		require.True(jobs.WaitContext(t.Context()))
		assert.Equal(1, calls)
		for _, id := range []string{first.JobID, pending.JobID} {
			status, ok := jobs.Status(id)
			require.True(ok)
			assert.Equal(api.CacheBuildFailed, status.Status)
			assert.Contains(status.Error, "shutting down")
			assert.NotNil(status.FinishedAt)
		}
		assert.Empty(logs.String())
		assert.False(jobs.Active())
	})
}

func TestCacheBuildJobsLogsFailureWhileDaemonRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var logs bytes.Buffer
		jobs := NewJobs(t.Context(), nil, slog.New(slog.NewTextHandler(&logs, nil)), func(context.Context, RefreshMode) error {
			return errors.New("synthetic disk failure")
		})
		job, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		synctest.Wait()
		status, ok := jobs.Status(job.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildFailed, status.Status)
		assert.Contains(logs.String(), "synthetic disk failure")
	})
}

func TestCacheBuildJobsPauseRequeuesInterruptedBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	started := make(chan struct{}, 2)
	var calls atomic.Int32
	jobs := NewJobs(t.Context(), nil, nil, func(ctx context.Context, _ RefreshMode) error {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		started <- struct{}{}
		return nil
	})
	job, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.FailNow("cache build did not start")
	}

	resume, err := jobs.Pause(t.Context())
	require.NoError(err)
	status, ok := jobs.Status(job.JobID)
	require.True(ok)
	assert.Equal(api.CacheBuildQueued, status.Status, "interrupted build keeps its job queued")

	assert.True(jobs.Outstanding())
	assert.False(jobs.Active())

	// Requests during the pause join the queued job instead of starting.
	again, err := jobs.Accept(RefreshAuto)
	require.NoError(err)
	assert.Equal(job.JobID, again.JobID)
	assert.Equal(int32(1), calls.Load())

	resume()
	require.Eventually(func() bool {
		status, ok := jobs.Status(job.JobID)
		return ok && status.Status == api.CacheBuildPublished
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(int32(2), calls.Load())
}

func TestCacheBuildJobsRunInterruptedBuildAfterPauseGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		started := make(chan struct{}, 2)
		stop := make(chan struct{})
		var calls atomic.Int32
		jobs := NewJobs(t.Context(), nil, nil, func(ctx context.Context, _ RefreshMode) error {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-ctx.Done()
				<-stop // the build is slow to stop
				return ctx.Err()
			}
			return nil
		})
		job, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		<-started

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = jobs.Pause(ctx)
		require.ErrorIs(err, context.DeadlineExceeded)

		close(stop)
		synctest.Wait()
		status, ok := jobs.Status(job.JobID)
		require.True(ok)
		assert.Equal(api.CacheBuildPublished, status.Status, "the interrupted job runs without another resume")
		assert.Equal(int32(2), calls.Load())
	})
}

func TestCacheBuildJobsInterruptedBuildFinishesWithQueuedReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		started := make(chan struct{}, 1)
		var calls atomic.Int32
		jobs := NewJobs(t.Context(), nil, nil, func(ctx context.Context, _ RefreshMode) error {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		})
		first, err := jobs.Accept(RefreshAuto)
		require.NoError(err)
		<-started
		// A sync commits while the first build reads an older snapshot.
		replacement, err := jobs.AcceptAfterWrite(RefreshAuto)
		require.NoError(err)
		require.NotEqual(first.JobID, replacement.JobID)

		resume, err := jobs.Pause(t.Context())
		require.NoError(err)
		resume()
		synctest.Wait()

		for _, id := range []string{first.JobID, replacement.JobID} {
			status, ok := jobs.Status(id)
			require.True(ok)
			assert.Equal(api.CacheBuildPublished, status.Status, "job %s", id)
		}
		assert.Equal(int32(2), calls.Load(), "the replacement build covers the interrupted one")
	})
}
