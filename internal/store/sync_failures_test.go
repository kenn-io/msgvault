package store_test

import (
	"testing"
	"time"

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

func TestListSourceFailureRunsExcludesReanchorBlockedAndListsThemSeparately(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	failRun := func(sourceID int64, msg string) {
		t.Helper()
		id, err := st.StartSyncContext(ctx, sourceID, "")
		require.NoError(t, err)
		require.NoError(t, st.FailSyncContext(ctx, id, msg))
	}

	// Dead Beeper bridge: 3 failed runs, then re-anchor marker set.
	blockedWithFailures, err := st.GetOrCreateSourceContext(ctx, "beeper", "dead-bridge")
	require.NoError(t, err)
	for range 3 {
		failRun(blockedWithFailures.ID, "verify beeper sync anchor: bridge deleted")
	}
	require.NoError(t, st.SetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(blockedWithFailures.ID), "anchor mismatch"))

	// Newly blocked Beeper source with no prior failed runs still needs attention.
	blockedFresh, err := st.GetOrCreateSourceContext(ctx, "beeper", "fresh-reanchor")
	require.NoError(t, err)
	require.NoError(t, st.SetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(blockedFresh.ID), "IDs reassigned"))

	// Active failing source without re-anchor marker stays in ListSourceFailureRuns.
	stillFailing, err := st.GetOrCreateSourceContext(ctx, "beeper", "active-failing")
	require.NoError(t, err)
	for range 3 {
		failRun(stillFailing.ID, "unauthorized (401)")
	}

	runs, err := st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	require.Len(t, runs, 1, "re-anchor-blocked sources must stay out of failing runs")
	assert.Equal(t, stillFailing.ID, runs[0].SourceID)
	assert.Equal(t, "active-failing", runs[0].Identifier)

	blocked, err := st.ListReanchorBlockedSources(ctx)
	require.NoError(t, err)
	require.Len(t, blocked, 2)
	assert.Equal(t, blockedWithFailures.ID, blocked[0].SourceID)
	assert.Equal(t, "dead-bridge", blocked[0].Identifier)
	assert.Equal(t, 3, blocked[0].ConsecutiveFailures)
	assert.Equal(t, "verify beeper sync anchor: bridge deleted", blocked[0].LastError)
	assert.Equal(t, "anchor mismatch", blocked[0].MarkerReason)
	assert.False(t, blocked[0].FailingSince.IsZero())

	assert.Equal(t, blockedFresh.ID, blocked[1].SourceID)
	assert.Equal(t, "fresh-reanchor", blocked[1].Identifier)
	assert.Equal(t, 0, blocked[1].ConsecutiveFailures)
	assert.Equal(t, "IDs reassigned", blocked[1].MarkerReason)

	// Marking dead-bridge history-only clears it from both lists even while the marker stays.
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(ctx, blockedWithFailures.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(t, err)

	runs, err = st.ListSourceFailureRuns(ctx, 3)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	blocked, err = st.ListReanchorBlockedSources(ctx)
	require.NoError(t, err)
	require.Len(t, blocked, 1)
	assert.Equal(t, "fresh-reanchor", blocked[0].Identifier)

	// Accepting re-anchor deletes the marker and clears fresh-reanchor too.
	_, err = st.UpdateSourceSettingsContext(ctx, blockedFresh.ID, store.SourceSettingsUpdate{AcceptReanchor: true})
	require.NoError(t, err)
	blocked, err = st.ListReanchorBlockedSources(ctx)
	require.NoError(t, err)
	assert.Empty(t, blocked)
}

func TestLastSourceSyncsContext(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	old := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
	recent := old.Add(71 * time.Hour)
	source := func(kind, name string) int64 {
		t.Helper()
		src, err := st.GetOrCreateSourceContext(ctx, kind, name)
		require.NoError(t, err)
		return src.ID
	}
	run := func(id int64, kind string, at time.Time, fingerprint string) {
		t.Helper()
		runID, err := st.StartSyncContext(ctx, id, kind)
		require.NoError(t, err)
		require.NoError(t, st.CompleteSyncContext(ctx, runID, ""))
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sync_runs SET completed_at = ?, request_fingerprint = ? WHERE id = ?"), at, fingerprint, runID)
		require.NoError(t, err)
	}
	chat := source("beeper", "chat")
	run(chat, "poll", old.Add(-time.Hour), "")
	run(chat, "poll", old, "")
	run(chat, "beeper_media", recent, "")
	run(chat, store.SyncTypeWebhook, recent, "")
	mail := source("gmail", "mail@example.test")
	run(mail, "full", old, "")
	run(mail, "full", recent, store.RefreshLabelsMarker)
	run(mail, "import-mbox", recent, "")
	limited := source("imap", "limited@example.test")
	run(limited, "full", old, "")
	run(limited, "full", recent, store.LimitedSyncMarker)
	files := source("whatsapp", "files")
	run(files, "whatsapp_import", recent, "")
	run(files, "full", recent, "")
	run(files, "", recent, "")
	live := source("whatsapp", "live")
	run(live, "whatsapp_apple_import", old, "")
	run(live, "full", recent, "")
	got, err := st.LastSourceSyncsContext(ctx)
	require.NoError(t, err)
	for _, id := range []int64{chat, mail, live, limited} {
		assert.True(t, got[id].HasRun)
		assert.True(t, old.Equal(got[id].LastSuccessAt), "source %d: %v", id, got[id])
	}
	assert.Contains(t, got, files)
	assert.Equal(t, store.SourceSync{}, got[files])
}
