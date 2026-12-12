package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestListSourceFailureRunsCountsFailuresSinceLastSuccess(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	run := func(sourceID int64, syncType string, fail string) {
		t.Helper()
		id, err := st.StartSyncContext(ctx, sourceID, syncType)
		require.NoError(t, err)
		if fail == "" {
			require.NoError(t, st.CompleteSyncContext(ctx, id, ""))
			return
		}
		require.NoError(t, st.FailSyncContext(ctx, id, fail))
	}

	failing, err := st.GetOrCreateSourceContext(ctx, "beeper", "acct-failing")
	require.NoError(t, err)
	run(failing.ID, "", "network down")
	run(failing.ID, "", "")
	run(failing.ID, "", "unauthorized (401)")
	require.NoError(t, st.RecordNotStartedSync(ctx, failing.ID, "unauthorized (401)"))
	run(failing.ID, store.SyncTypeWebhook, "") // pushed changes are not a sync success
	run(failing.ID, "hex_push", "")            // nor is one uploaded Hex meeting
	run(failing.ID, "hex_push", "Hex remote import failed")
	run(failing.ID, "beeper_media", "") // nor is an attachment backfill
	run(failing.ID, "beeper_media", "media server down")
	run(failing.ID, "", "daemon_restarted")                    // a restart interrupted it; not a failure either
	run(failing.ID, "", "gmail sync failed: context canceled") // a stop request
	run(failing.ID, "", "unauthorized (401): mint a new token")

	flaky, err := st.GetOrCreateSourceContext(ctx, "gmail", "flaky@example.com")
	require.NoError(t, err)
	run(flaky.ID, "", "timeout")
	run(flaky.ID, "", "timeout")

	idle, err := st.GetOrCreateSourceContext(ctx, "beeper", "acct-history-only")
	require.NoError(t, err)
	for range 3 {
		run(idle.ID, "", "login failed")
	}
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(ctx, idle.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(t, err)

	runs, err := st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	require.Len(t, runs, 1, "only sources with three failures since their last success, excluding history-only ones")
	got := runs[0]
	assert.Equal(t, "beeper", got.SourceType)
	assert.Equal(t, "acct-failing", got.Identifier)
	assert.Equal(t, 3, got.ConsecutiveFailures)
	assert.Equal(t, "unauthorized (401): mint a new token", got.LastError)
	assert.False(t, got.FailingSince.IsZero())
	assert.False(t, got.LastSuccessAt.IsZero())

	runs, err = st.ListSourceFailureRuns(ctx, 2)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, "flaky@example.com", runs[1].Identifier)
	assert.True(t, runs[1].LastSuccessAt.IsZero(), "a source that never synced has no last success")
}
