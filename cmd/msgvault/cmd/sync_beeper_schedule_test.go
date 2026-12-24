package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// Other schedules keep queuing work, so the scheduler asks the Beeper job to
// yield after every minute it holds the gate. One account needs about five
// minutes of pages, more than one turn allows. Every scheduled time must still
// give each account one turn without cancelling an import mid-account, end its
// yield follow-ups once every account has had that turn, and let the large
// account finish across scheduled times.
func TestScheduledBeeperPassesShareTurnsWhileQueuedWorkKeepsAskingToYield(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		gate := api.NewSerialOperationGate()
		sched := scheduler.New(nil).
			WithWorkTracker(labelWorkTracker(gate, "a scheduled sync")).
			WithLogger(testDiscardLogger())
		defer func() { <-sched.Stop().Done() }()

		const unit = 10 * time.Second
		const triggers = 8
		accounts := []string{"large"}
		backlog := map[string]int{"large": 30} // five minutes of pages
		for i := range 8 {
			accounts = append(accounts, fmt.Sprintf("small-%d", i))
		}
		committed := map[string]int{}
		completed := map[string]int{}
		cancelled := 0
		runs := 0
		rotation := &scheduledAccountRotation{}
		require.NoError(registerScheduledBeeperJob(sched, "0 0 1 1 *", nil, func(ctx context.Context) error {
			runs++
			shouldStop := func() bool { return jobctx.PreemptionRequested(ctx) }
			return runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, shouldStop, func(id string) (bool, error) {
				// Every visit rechecks recent history before the backlog.
				for done := false; !done; {
					select {
					case <-ctx.Done():
						cancelled++
						return false, ctx.Err()
					case <-time.After(unit):
					}
					if committed[id] < backlog[id] {
						committed[id]++
					} else {
						done = true
					}
					if !done && shouldStop() {
						return true, nil
					}
				}
				completed[id]++
				return false, nil
			}, func() error { return nil })
		}))
		require.NoError(sched.AddJob(scheduler.Job{Name: "other", Schedule: "0 0 1 1 *",
			Run: func(context.Context) error {
				time.Sleep(time.Second)
				return nil
			}}))

		queuing := make(chan struct{})
		go func() {
			for {
				select {
				case <-queuing:
					return
				case <-time.After(5 * time.Second):
					_, _ = sched.StartJob("other", false)
				}
			}
		}()
		for range triggers {
			_, err := sched.StartJob(api.BeeperJobName, false)
			require.NoError(err)
			time.Sleep(30 * time.Minute)
		}
		close(queuing)
		synctest.Wait()

		for _, id := range accounts[1:] {
			assert.Equal(triggers, completed[id], "account %s gets one turn per scheduled time", id)
		}
		assert.Equal(backlog["large"], committed["large"], "the large account finishes across scheduled times")
		assert.Positive(completed["large"])
		assert.Zero(cancelled, "a yield stops at a boundary instead of cancelling the import")
		assert.LessOrEqual(runs, 3*triggers, "follow-ups end once every account has had its turn")
		var status scheduler.JobStatus
		for _, job := range sched.JobStatus() {
			if job.Name == api.BeeperJobName {
				status = job
			}
		}
		assert.False(status.Running)
		assert.False(status.Pending, "a finished pass waits for the next trigger")
		assert.Empty(status.LastError)
		assert.False(status.LastRun.IsZero())
	})
}

func TestScheduledBeeperFinishedPassKeepsFailuresAfterYield(t *testing.T) {
	require := require.New(t)
	ctx, requestPreemption := jobctx.WithPreemption(t.Context())
	requestPreemption()
	outage := errors.New("synthetic outage")
	err := runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, []string{"a", "b"}, &scheduledAccountRotation{}, nil,
		func(id string) (bool, error) {
			if id == "a" {
				return false, outage
			}
			return false, nil
		}, func() error { return nil })
	require.ErrorIs(err, scheduler.ErrDeferUntilNextTrigger)
	require.ErrorIs(err, outage)
}

func TestScheduledBeeperYieldFollowUpSkipsStoppedAccountUntilNextPass(t *testing.T) {
	assert := assert.New(t)
	rotation := &scheduledAccountRotation{}
	accounts := []string{"large", "small"}
	visit := func(visited *[]string) func(string) (bool, error) {
		return func(id string) (bool, error) {
			*visited = append(*visited, id)
			return id == "large", nil // large stops at a boundary on every turn
		}
	}

	ctx, requestPreemption := jobctx.WithPreemption(t.Context())
	requestPreemption()
	var first []string
	require.NoError(t, runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit(&first), func() error { return nil }))
	assert.Equal([]string{"large"}, first)

	followUp, requestFollowUpPreemption := jobctx.WithPreemption(jobctx.WithContinuation(t.Context()))
	requestFollowUpPreemption()
	var second []string
	err := runScheduledAccountAttempts(followUp, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit(&second), func() error { return nil })
	assert.Equal([]string{"small"}, second, "the stopped account already had its turn this pass")
	require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)

	var next []string
	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit(&next), func() error { return nil }))
	assert.Equal([]string{"large"}, next, "the next pass resumes the stopped account")
}

func TestScheduledAccountSyncMergedIntoYieldFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sourceType string
		policy     accountPreemptionPolicy
		want       []string
	}{
		{name: "Beeper starts a new pass", sourceType: sourceTypeBeeper, policy: cooperativeAccountPreemption, want: []string{"small", "large"}},
		{name: "Inline resumes the open pass", sourceType: sourceTypeInline, policy: cancelingAccountPreemption, want: []string{"small"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := &scheduledAccountRotation{}
			accounts := []string{"large", "small"}
			var visited []string
			visit := func(id string) (bool, error) {
				visited = append(visited, id)
				return id == "large", nil
			}
			ctx, requestPreemption := jobctx.WithPreemption(t.Context())
			requestPreemption()
			require.NoError(t, runScheduledAccountAttempts(ctx, tc.sourceType, tc.policy, accounts, rotation, nil, visit, func() error { return nil }))
			assert.Equal(t, []string{"large"}, visited)
			visited = nil
			require.NoError(t, runScheduledAccountAttempts(t.Context(), tc.sourceType, tc.policy, accounts, rotation, nil, visit, func() error { return nil }))
			assert.Equal(t, tc.want, visited)
		})
	}
}

// The scheduler can ask a run to yield after the run last checked, just as it
// finishes the pass. The follow-up has nothing left to resume and must not
// start another pass before the next trigger.
func TestScheduledBeeperYieldFollowUpAfterFinishedPassDefers(t *testing.T) {
	assert := assert.New(t)
	rotation := &scheduledAccountRotation{}
	accounts := []string{"large", "small"}
	var visited []string
	visit := func(id string) (bool, error) {
		visited = append(visited, id)
		return false, nil
	}

	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit, func() error { return nil }))
	assert.Equal(accounts, visited)

	visited = nil
	rebuilds := 0
	err := runScheduledAccountAttempts(jobctx.WithContinuation(t.Context()), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit,
		func() error { rebuilds++; return nil })
	assert.Same(scheduler.ErrDeferUntilNextTrigger, err, "only a bare deferral ends the chain cleanly")
	assert.Empty(visited, "the finished pass has no accounts left to resume")
	assert.Zero(rebuilds)

	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, visit, func() error { return nil }))
	assert.Equal(accounts, visited, "the next trigger starts a new pass")
}

func TestScheduledAccountAttemptsCancellationAtPassEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     accountPreemptionPolicy
		accounts   []string
		cause      error
		attemptErr error
		deferred   bool
		next       []string
	}{
		{name: "finished at yield", policy: cancelingAccountPreemption, accounts: []string{"a"}, cause: jobctx.ErrYieldedToWaiter, deferred: true},
		{name: "cancelled at yield", policy: cancelingAccountPreemption, accounts: []string{"a"}, cause: jobctx.ErrYieldedToWaiter, attemptErr: context.Canceled, next: []string{"a"}},
		{name: "shutdown", policy: cancelingAccountPreemption, accounts: []string{"a", "b"}, cause: context.Canceled, next: []string{"b"}},
		{name: "cooperative cancellation", policy: cooperativeAccountPreemption, accounts: []string{"a", "b"}, cause: context.Canceled, next: []string{"b", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := &scheduledAccountRotation{}
			ctx, cancel := context.WithCancelCause(t.Context())
			ctx, requestPreemption := jobctx.WithPreemption(ctx)
			err := runScheduledAccountAttempts(ctx, sourceTypeInline, tc.policy, tc.accounts, rotation, nil, func(string) (bool, error) {
				if errors.Is(tc.cause, jobctx.ErrYieldedToWaiter) {
					requestPreemption()
				}
				cancel(tc.cause)
				return false, tc.attemptErr
			}, func() error { return nil })
			if tc.deferred {
				require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			var visited []string
			err = runScheduledAccountAttempts(jobctx.WithContinuation(t.Context()), sourceTypeInline, tc.policy, tc.accounts, rotation, nil, func(id string) (bool, error) { visited = append(visited, id); return false, nil }, func() error { return nil })
			if tc.deferred {
				require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.next, visited)
		})
	}
}

func TestScheduledAccountAttemptsNoAccountsDefers(t *testing.T) {
	err := runScheduledAccountAttempts(t.Context(), sourceTypeInline, cancelingAccountPreemption, nil, &scheduledAccountRotation{}, nil,
		func(string) (bool, error) { require.FailNow(t, "unexpected account attempt"); return false, nil },
		func() error { require.FailNow(t, "unexpected cache rebuild"); return nil })
	require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)
}

func TestScheduledBeeperRecoverySharesBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := testutil.NewTestStore(t)
		cfg := lifecycleTestConfig(t.TempDir())
		require.NoError(t, beeper.SaveToken(cfg.TokensDir(), "synthetic"))
		ctx := withInvocation(t.Context(), testInvocationWithConfig(cfg))
		state := beeper.NewSyncState()
		state.Anchors = []beeper.AnchorProbe{{ChatID: "chat", MessageID: "msg", Timestamp: time.Now()}}
		cursor, err := state.Marshal()
		require.NoError(t, err)
		for i := range 4 {
			source, err := st.GetOrCreateSource(sourceTypeBeeper, fmt.Sprintf("paused-%d", i))
			require.NoError(t, err)
			run, err := st.StartSync(source.ID, sourceTypeBeeper)
			require.NoError(t, err)
			require.NoError(t, st.CompleteSync(run, cursor))
			require.NoError(t, st.SetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(source.ID), "verification required"))
		}
		original := http.DefaultTransport
		defer func() { http.DefaultTransport = original }()
		requests := 0
		http.DefaultTransport = mediaBusyRoundTripper(func(r *http.Request) (*http.Response, error) {
			requests++
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		start := time.Now()
		require.NoError(t, runConfiguredBeeperSync(ctx, st))
		assert.Positive(t, requests)
		assert.LessOrEqual(t, time.Since(start), scheduledBeeperBudget)
	})
}
