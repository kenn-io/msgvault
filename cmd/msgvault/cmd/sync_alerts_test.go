package cmd

import (
	"context"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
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
	assert.Equal(t, []string{"  sync:    sources need attention; details need the daemon API key"},
		failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusNeedsAttention}))
	assert.Empty(t, failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusOK}))

	attLines := failingSourceStatusLines(&api.HealthResponse{
		Status: api.HealthStatusNeedsAttention,
		AttentionSources: []api.AttentionSourceHealth{{
			SourceID:            9,
			SourceType:          "beeper",
			Identifier:          "dead-bridge",
			Reason:              syncalert.AttentionReasonReanchorRequired,
			Hint:                syncalert.ReanchorHint(9, "dead-bridge"),
			ConsecutiveFailures: 3,
		}},
	})
	assert.Equal(t, []string{
		"  attention: beeper dead-bridge (source 9, re-anchor required), 3 prior failed syncs",
		"             " + syncalert.ReanchorHint(9, "dead-bridge"),
	}, attLines)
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
			attempts := syncattempt.New(ctx, st, nil, slog.New(slog.DiscardHandler))
			require.NoError(t, attempts.Monitor.Refresh(ctx))
			state := &invocation{syncAttempts: attempts, cfg: config.NewDefaultConfig()}
			ctx = withInvocation(ctx, state)
			for range 3 {
				require.Error(t, attempts.Wrap(func(ctx context.Context) error { return runConfiguredGitHubSync(ctx, st) })(ctx))
			}
			runs, err := syncattempt.ListSourceFailureRuns(ctx, st.LoggedReader(), 3)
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
