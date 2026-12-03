package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
)

func seedSetAside(t *testing.T, env *TestEnv, ids ...string) {
	t.Helper()
	env.CreateSourceWithHistory(t, "1000")
	for _, id := range ids {
		env.Mock.GetMessageError[id] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	}
	records := make([]gmail.HistoryRecord, 0, len(ids))
	for _, id := range ids {
		records = append(records, historyAdded(id))
	}
	env.SetHistory(1001, records...)
	for range 5 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
}

func TestGmailRefusalStopsAfterFiveSyncs(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for i := 1; i <= 7; i++ {
		if i == 5 {
			env.SetHistory(1002, historyLabelAdded("refused", "STARRED"))
		}
		summary := runIncrementalSync(t, env)
		if i <= 5 {
			assert.Equal(t, int64(1), summary.Errors)
			items, err := env.Store.ListSyncRunItems(summary.SyncRunID, "error", 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			if i == 5 {
				assert.Equal(t, "set_aside", items[0].ErrorKind)
				assert.Contains(t, summary.SetAside, "refused")
			} else {
				assert.Equal(t, "fetch_error", items[0].ErrorKind)
			}
		} else {
			assert.Zero(t, summary.Errors)
		}
		if i < 5 {
			env.SetHistory(1001)
		} else {
			env.SetHistory(1002)
		}
	}
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestSetAsideFullSyncSkipsMessage(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	seedSetAside(t, env, "refused")
	delete(env.Mock.GetMessageError, "refused")
	summary := runFullSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Zero(t, summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestRecoveryCountsAsOneSync(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for range 2 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, err = env.Syncer.RecoverExpiredHistory(t.Context(), source)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "fetch_error", items[0].ErrorKind)
	env.SetHistory(1001)
	fourth := runIncrementalSync(t, env)
	assert.Empty(t, fourth.SetAside)
	env.SetHistory(1001)
	fifth := runIncrementalSync(t, env)
	assert.Contains(t, fifth.SetAside, "refused")
}

func TestExpiredHistoryAfterReplayCountsAsOneSync(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for range 3 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	env.Mock.Profile.HistoryID = 1002
	env.Mock.HistoryError = &gmail.NotFoundError{Path: "/history"}
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	fourth, err := env.Syncer.IncrementalWithHistoryRecovery(t.Context(), source, nil)
	require.NoError(t, err)
	assert.Empty(t, fourth.SetAside)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "fetch_error", items[0].ErrorKind)
	env.Mock.HistoryError = nil
	env.SetHistory(1002)
	fifth := runIncrementalSync(t, env)
	assert.Contains(t, fifth.SetAside, "refused")
}

func TestSetAsideHistoryEvents(t *testing.T) {
	env := newTestEnv(t)
	seedSetAside(t, env, "refused")
	env.Mock.AddMessage("healthy", testMIME(), []string{"INBOX"})
	env.SetHistory(1002, historyAdded("refused"), historyAdded("healthy"))
	summary := runIncrementalSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 6)
	env.SetHistory(1003, historyLabelAdded("refused", "INBOX"))
	assert.Zero(t, runIncrementalSync(t, env).Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 6)
}
