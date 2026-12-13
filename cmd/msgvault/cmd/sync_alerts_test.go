package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFailingSourceStatusLines(t *testing.T) {
	since := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	lines := failingSourceStatusLines(&api.HealthResponse{
		Status: api.HealthStatusDegraded,
		FailingSources: []api.FailingSourceHealth{{
			SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: 180,
			FailingSince: since, LastError: "unauthorized (401): mint a new token",
		}},
	})
	assert.Equal(t, []string{
		"  failing: beeper acct-1, 180 failed syncs in a row since " + since.Local().Format(time.DateTime),
		"           unauthorized (401): mint a new token",
	}, lines)

	assert.Equal(t, []string{"  sync:    sources are failing; details need the daemon API key"},
		failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusDegraded}))
	assert.Empty(t, failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusOK}))
}

func TestSyncAttemptsRecordFailureBeforeImporterStarts(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSourceContext(ctx, "granola", "notes")
	require.NoError(t, err)
	attempts := newSyncAttempts(ctx, st, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, attempts.monitor.Refresh(ctx))
	missingKey := errors.New(`granola source "notes" has no api_key`)

	for range 3 {
		err := attempts.wrap(func(ctx context.Context) error {
			attempts.record(ctx, "granola", "notes", missingKey)
			return missingKey
		})(ctx)
		require.ErrorIs(t, err, missingKey)
	}
	runs, err := st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	require.Len(t, runs, 1, "failures before the importer starts still reach sync history")
	assert.Equal(t, missingKey.Error(), runs[0].LastError)
	require.NoError(t, attempts.monitor.Refresh(ctx))
	assert.Len(t, attempts.monitor.Failing(), 1)

	// An attempt whose importer wrote its own run is not recorded twice.
	err = attempts.wrap(func(ctx context.Context) error {
		id, startErr := st.StartSyncContext(ctx, src.ID, "")
		require.NoError(t, startErr)
		require.NoError(t, st.FailSyncContext(ctx, id, "provider down"))
		attempts.record(ctx, "granola", "notes", errors.New("provider down"))
		return nil
	})(ctx)
	require.NoError(t, err)
	runs, err = st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 4, runs[0].ConsecutiveFailures)

	// A stop request is not a failure, and outside a scheduled run nothing is recorded.
	require.NoError(t, attempts.wrap(func(ctx context.Context) error {
		attempts.record(ctx, "granola", "notes", context.Canceled)
		return nil
	})(ctx))
	attempts.record(ctx, "granola", "notes", missingKey)
	runs, err = st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	assert.Equal(t, 4, runs[0].ConsecutiveFailures)
}

// The daemon loads the failing-source baseline in the background. A
// scheduled attempt waits for it, so a source that crosses the threshold
// while the daemon starts is reported instead of absorbed into the baseline.
func TestSyncAttemptsWaitForBaselineBeforeRunning(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(t.Context(), "granola", "notes")
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, st.RecordNotStartedSync(t.Context(), src.ID, "unauthorized (401)"))
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var logs bytes.Buffer
		attempts := newSyncAttempts(ctx, st, nil, slog.New(slog.NewTextHandler(&logs, nil)))
		ran := false
		attemptErr := make(chan error, 1)
		go func() {
			attemptErr <- attempts.wrap(func(ctx context.Context) error {
				ran = true
				return st.RecordNotStartedSync(ctx, src.ID, "unauthorized (401)")
			})(ctx)
		}()
		synctest.Wait()
		require.False(t, ran, "the attempt ran before the baseline loaded")

		require.NoError(t, attempts.monitor.Refresh(ctx))
		require.NoError(t, <-attemptErr)
		assert.True(t, ran)
		assert.Empty(t, attempts.monitor.Failing(), "two failures were below the threshold at the baseline")
		require.NoError(t, attempts.monitor.Refresh(ctx))
		assert.Len(t, attempts.monitor.Failing(), 1)
		assert.Contains(t, logs.String(), "source sync is failing")
	})

	// A stopped daemon does not leave attempts waiting for a baseline.
	waiting := newSyncAttempts(t.Context(), st, nil, slog.New(slog.DiscardHandler))
	stopped, stop := context.WithCancel(t.Context())
	stop()
	err = waiting.wrap(func(context.Context) error {
		require.Fail(t, "the attempt ran without a baseline")
		return nil
	})(stopped)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGitHubSyncRecordsFailureBeforeImporterStarts(t *testing.T) {
	for _, accounts := range []int{1, 2} {
		t.Run(strconv.Itoa(accounts), func(t *testing.T) {
			t.Setenv(config.DefaultGitHubTokenEnv, "")
			st := testutil.NewTestStore(t)
			ctx := t.Context()
			for i := range accounts {
				_, err := st.GetOrCreateSourceContext(ctx, "github", strconv.Itoa(123+i))
				require.NoError(t, err)
			}
			attempts := newSyncAttempts(ctx, st, nil, slog.New(slog.DiscardHandler))
			require.NoError(t, attempts.monitor.Refresh(ctx))
			state := &invocation{syncAttempts: attempts, cfg: config.NewDefaultConfig()}
			ctx = context.WithValue(ctx, invocationContextKey{}, state)
			for range 3 {
				require.Error(t, attempts.wrap(func(ctx context.Context) error { return runConfiguredGitHubSync(ctx, st) })(ctx))
			}
			runs, err := st.ListSourceFailureRuns(ctx, 3)
			require.NoError(t, err)
			if accounts > 1 {
				// The failing token may belong to either account, so neither is blamed.
				assert.Empty(t, runs)
				return
			}
			require.Len(t, runs, 1)
			assert.Equal(t, 3, runs[0].ConsecutiveFailures)
		})
	}
}

func TestSyncAttemptsPokeMonitorOnlyOnFailure(t *testing.T) {
	// Use in-process SQLite inside synctest: pgx creates an internal timer on
	// pooled connections inside the bubble and resets it from outside on Close.
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	_, err := st.GetOrCreateSourceContext(t.Context(), "granola", "notes")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var refreshes atomic.Int32
		monitor := syncalert.NewMonitor(func(context.Context) ([]syncalert.Source, error) {
			refreshes.Add(1)
			return nil, nil
		}, nil, slog.New(slog.DiscardHandler))
		attempts := &syncAttempts{store: st, monitor: monitor, logger: slog.New(slog.DiscardHandler)}

		done := make(chan struct{})
		go func() {
			defer close(done)
			monitor.Run(ctx, syncAlertInterval)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		synctest.Wait()
		require.Equal(t, int32(1), refreshes.Load(), "startup baseline runs once")

		// Healthy, interrupted, continuation, and clean deferral runs must not trigger extra refreshes.
		require.NoError(t, attempts.wrap(func(context.Context) error { return nil })(ctx))
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return context.Canceled })(ctx), context.Canceled)
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return jobctx.ErrYieldedToWaiter })(ctx), jobctx.ErrYieldedToWaiter)
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return jobctx.ErrRunBudgetExceeded })(ctx), jobctx.ErrRunBudgetExceeded)
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return scheduler.ErrReschedule })(ctx), scheduler.ErrReschedule)
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return scheduler.ErrDeferUntilNextTrigger })(ctx), scheduler.ErrDeferUntilNextTrigger)
		synctest.Wait()
		assert.Equal(t, int32(1), refreshes.Load(), "successful, interrupted, continuation, and deferred runs must not poke the monitor")

		// A returned sync failure pokes the monitor.
		syncErr := errors.New("provider timeout")
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return syncErr })(ctx), syncErr)
		synctest.Wait()
		assert.Equal(t, int32(2), refreshes.Load(), "a returned failure must poke the monitor")

		// A RescheduleError carrying an error still pokes the monitor.
		reschedErr := &scheduler.RescheduleError{Err: errors.New("batch failed")}
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return reschedErr })(ctx), reschedErr)
		synctest.Wait()
		assert.Equal(t, int32(3), refreshes.Load(), "a failed continuation must poke the monitor")

		// A deferral joined with a real failure still pokes the monitor.
		deferErr := errors.Join(scheduler.ErrDeferUntilNextTrigger, errors.New("account failed"))
		require.ErrorIs(t, attempts.wrap(func(context.Context) error { return deferErr })(ctx), deferErr)
		synctest.Wait()
		assert.Equal(t, int32(4), refreshes.Load(), "a deferral carrying a real error must poke the monitor")

		// A recorded sub-account failure also pokes the monitor even if the job defers or returns nil.
		require.ErrorIs(t, attempts.wrap(func(ctx context.Context) error {
			attempts.record(ctx, "granola", "notes", errors.New("unauthorized (401)"))
			return scheduler.ErrDeferUntilNextTrigger
		})(ctx), scheduler.ErrDeferUntilNextTrigger)
		synctest.Wait()
		assert.Equal(t, int32(5), refreshes.Load(), "a recorded sub-account failure must poke the monitor")

		// The fixed interval still refreshes without any pokes.
		time.Sleep(syncAlertInterval)
		synctest.Wait()
		assert.Equal(t, int32(6), refreshes.Load(), "the periodic ticker must still refresh the monitor")
	})
}
