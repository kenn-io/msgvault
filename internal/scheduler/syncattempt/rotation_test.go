package syncattempt

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
)

func TestScheduledBeeperAttemptsRebuildAfterPartialFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var attempted []string
	rebuilds := 0
	err := (&Rotation{}).Run(t.Context(), "beeper", Cooperative, []string{"signal", "telegram"},
		nil,
		func(accountID string) (bool, error) {
			attempted = append(attempted, accountID)
			if accountID == "signal" {
				return false, errors.New("partial sync")
			}
			return false, nil
		},
		func() error {
			rebuilds++
			return nil
		},
	)

	require.ErrorContains(err, "beeper signal: partial sync")
	assert.Equal([]string{"signal", "telegram"}, attempted, "one failure must not starve later accounts")
	assert.Equal(1, rebuilds, "any attempted import may write messages and must trigger a cache rebuild")
}

func TestScheduledBeeperAttemptsReturnsRefreshError(t *testing.T) {
	importErr := errors.New("partial sync")
	refreshErr := errors.New("refresh failed")

	err := (&Rotation{}).Run(t.Context(), "beeper", Cooperative, []string{"signal"},
		nil,
		func(string) (bool, error) { return false, importErr },
		func() error { return refreshErr },
	)

	require.ErrorIs(t, err, importErr)
	require.ErrorIs(t, err, refreshErr)
}

func TestScheduledBeeperAttemptsRotatesAfterStop(t *testing.T) {
	assert := assert.New(t)
	rotation := &Rotation{}
	accounts := []string{"a", "b", "c"}
	noRebuild := func() error { return nil }

	var first []string
	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil,
		func(id string) (bool, error) {
			first = append(first, id)
			return id == "b", nil
		}, noRebuild))
	assert.Equal([]string{"a", "b"}, first, "a stopped account ends the job")

	var second []string
	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil,
		func(id string) (bool, error) {
			second = append(second, id)
			return false, nil
		}, noRebuild))
	assert.Equal([]string{"c", "a", "b"}, second, "the next run reaches accounts after the stopped account")

	var third []string
	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil,
		func(id string) (bool, error) {
			third = append(third, id)
			return false, nil
		}, noRebuild))
	assert.Equal([]string{"a", "b", "c"}, third, "a complete run restarts from the first account")
}

func TestScheduledBeeperAttemptsStopBetweenAccounts(t *testing.T) {
	assert := assert.New(t)
	rotation := &Rotation{}
	var attempted []string
	stopped := false
	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, []string{"a", "b", "c"},
		func() bool { return stopped },
		func(id string) (bool, error) {
			attempted = append(attempted, id)
			stopped = true // budget spent by the first account
			return false, nil
		}, func() error { return nil }))
	assert.Equal([]string{"a"}, attempted)
	assert.Equal([]string{"b", "c", "a"}, rotation.order([]string{"a", "b", "c"}),
		"the next run starts with the first account not reached")
}

func TestScheduledBeeperAttemptsResumeAtAccountInterruptedByYield(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rotation := &Rotation{}
	ctx, cancel := context.WithCancel(t.Context())
	var attempted []string
	err := rotation.Run(ctx, "beeper", Cooperative, []string{"a", "b", "c"}, nil,
		func(id string) (bool, error) {
			attempted = append(attempted, id)
			if id == "b" {
				cancel() // an API request made the scheduled job yield mid-account
				return false, context.Canceled
			}
			return false, nil
		}, func() error { return nil })
	require.ErrorIs(err, context.Canceled)
	assert.Equal([]string{"a", "b"}, attempted)
	assert.Equal([]string{"c", "a", "b"}, rotation.order([]string{"a", "b", "c"}),
		"the next run reaches accounts after the interrupted account")
}

func TestScheduledBeeperAttemptsRotateWhenEveryAccountStops(t *testing.T) {
	rotation := &Rotation{}
	var attempted []string
	for range 3 {
		require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, []string{"a", "b", "c"}, nil,
			func(id string) (bool, error) {
				attempted = append(attempted, id)
				return true, nil
			}, func() error { return nil }))
	}
	assert.Equal(t, []string{"a", "b", "c"}, attempted, "each stopped account yields the next tick")
}

func TestScheduledBeeperFinishedPassKeepsFailuresAfterYield(t *testing.T) {
	require := require.New(t)
	ctx, requestPreemption := jobctx.WithPreemption(t.Context())
	requestPreemption()
	outage := errors.New("synthetic outage")
	err := (&Rotation{}).Run(ctx, "beeper", Cooperative, []string{"a", "b"}, nil,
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
	rotation := &Rotation{}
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
	require.NoError(t, rotation.Run(ctx, "beeper", Cooperative, accounts, nil, visit(&first), func() error { return nil }))
	assert.Equal([]string{"large"}, first)

	followUp, requestFollowUpPreemption := jobctx.WithPreemption(jobctx.WithContinuation(t.Context()))
	requestFollowUpPreemption()
	var second []string
	err := rotation.Run(followUp, "beeper", Cooperative, accounts, nil, visit(&second), func() error { return nil })
	assert.Equal([]string{"small"}, second, "the stopped account already had its turn this pass")
	require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)

	var next []string
	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil, visit(&next), func() error { return nil }))
	assert.Equal([]string{"large"}, next, "the next pass resumes the stopped account")
}

func TestScheduledAccountSyncMergedIntoYieldFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sourceType string
		policy     PreemptionPolicy
		want       []string
	}{
		{name: "Beeper starts a new pass", sourceType: "beeper", policy: Cooperative, want: []string{"small", "large"}},
		{name: "Inline resumes the open pass", sourceType: "inline", policy: Canceling, want: []string{"small"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := &Rotation{}
			accounts := []string{"large", "small"}
			var visited []string
			visit := func(id string) (bool, error) {
				visited = append(visited, id)
				return id == "large", nil
			}
			ctx, requestPreemption := jobctx.WithPreemption(t.Context())
			requestPreemption()
			require.NoError(t, rotation.Run(ctx, tc.sourceType, tc.policy, accounts, nil, visit, func() error { return nil }))
			assert.Equal(t, []string{"large"}, visited)
			visited = nil
			require.NoError(t, rotation.Run(t.Context(), tc.sourceType, tc.policy, accounts, nil, visit, func() error { return nil }))
			assert.Equal(t, tc.want, visited)
		})
	}
}

// The scheduler can ask a run to yield after the run last checked, just as it
// finishes the pass. The follow-up has nothing left to resume and must not
// start another pass before the next trigger.
func TestScheduledBeeperYieldFollowUpAfterFinishedPassDefers(t *testing.T) {
	assert := assert.New(t)
	rotation := &Rotation{}
	accounts := []string{"large", "small"}
	var visited []string
	visit := func(id string) (bool, error) {
		visited = append(visited, id)
		return false, nil
	}

	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil, visit, func() error { return nil }))
	assert.Equal(accounts, visited)

	visited = nil
	rebuilds := 0
	err := rotation.Run(jobctx.WithContinuation(t.Context()), "beeper", Cooperative, accounts, nil, visit,
		func() error { rebuilds++; return nil })
	assert.Same(scheduler.ErrDeferUntilNextTrigger, err, "only a bare deferral ends the chain cleanly")
	assert.Empty(visited, "the finished pass has no accounts left to resume")
	assert.Zero(rebuilds)

	require.NoError(t, rotation.Run(t.Context(), "beeper", Cooperative, accounts, nil, visit, func() error { return nil }))
	assert.Equal(accounts, visited, "the next trigger starts a new pass")
}

func TestScheduledAccountAttemptsCancellationAtPassEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     PreemptionPolicy
		accounts   []string
		cause      error
		attemptErr error
		deferred   bool
		next       []string
	}{
		{name: "finished at yield", policy: Canceling, accounts: []string{"a"}, cause: jobctx.ErrYieldedToWaiter, deferred: true},
		{name: "cancelled at yield", policy: Canceling, accounts: []string{"a"}, cause: jobctx.ErrYieldedToWaiter, attemptErr: context.Canceled, next: []string{"a"}},
		{name: "shutdown", policy: Canceling, accounts: []string{"a", "b"}, cause: context.Canceled, next: []string{"b"}},
		{name: "cooperative cancellation", policy: Cooperative, accounts: []string{"a", "b"}, cause: context.Canceled, next: []string{"b", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := &Rotation{}
			ctx, cancel := context.WithCancelCause(t.Context())
			ctx, requestPreemption := jobctx.WithPreemption(ctx)
			err := rotation.Run(ctx, "inline", tc.policy, tc.accounts, nil, func(string) (bool, error) {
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
			err = rotation.Run(jobctx.WithContinuation(t.Context()), "inline", tc.policy, tc.accounts, nil, func(id string) (bool, error) { visited = append(visited, id); return false, nil }, func() error { return nil })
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
	err := (&Rotation{}).Run(t.Context(), "inline", Canceling, nil, nil,
		func(string) (bool, error) { require.FailNow(t, "unexpected account attempt"); return false, nil },
		func() error { require.FailNow(t, "unexpected cache rebuild"); return nil })
	require.ErrorIs(t, err, scheduler.ErrDeferUntilNextTrigger)
}
