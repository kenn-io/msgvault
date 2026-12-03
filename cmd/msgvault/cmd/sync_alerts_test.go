package cmd

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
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
