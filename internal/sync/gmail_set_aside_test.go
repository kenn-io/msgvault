package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
)

func ageRefusals(t *testing.T, env *TestEnv) {
	t.Helper()
	rows, err := env.Store.DB().QueryContext(t.Context(), `SELECT id, created_at FROM sync_run_items WHERE error_kind = 'fetch_error'`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	type item struct {
		id      int64
		created time.Time
	}
	var items []item
	for rows.Next() {
		var i item
		require.NoError(t, rows.Scan(&i.id, &i.created))
		items = append(items, i)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for _, i := range items {
		_, err := env.Store.DB().ExecContext(t.Context(), env.Store.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE id = ?`), i.created.Add(-time.Hour), i.id)
		require.NoError(t, err)
	}
}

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
		ageRefusals(t, env)
		env.SetHistory(1001)
	}
}

func TestGmailRefusalStopsAfterFiveSyncs(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for i := 1; i <= 7; i++ {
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
			ageRefusals(t, env)
			env.SetHistory(1001)
		} else {
			env.SetHistory(1002)
		}
	}
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestSetAsideReportedWhenHistoryFails(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for range 4 {
		runIncrementalSync(t, env)
		ageRefusals(t, env)
		env.SetHistory(1001)
	}
	env.SetHistory(1002)
	env.Mock.HistoryError = errors.New("history failed")
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	summary, err := env.Syncer.IncrementalWithHistoryRecovery(t.Context(), source, nil)
	require.ErrorContains(t, err, "history failed")
	require.NotNil(t, summary)
	assert.Contains(t, summary.SetAside, "refused")
}

func TestRapidRefusalsRemainRetryable(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for range 6 {
		summary := runIncrementalSync(t, env)
		assert.Equal(t, int64(1), summary.Errors)
		assert.Empty(t, summary.SetAside)
		env.SetHistory(1001)
	}
	delete(env.Mock.GetMessageError, "refused")
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	summary := runIncrementalSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
}

func TestSetAsideFullSyncRetriesMessages(t *testing.T) {
	env := newTestEnv(t)
	for _, id := range []string{"recovered", "refused"} {
		env.Mock.AddMessage(id, testMIME(), []string{"INBOX"})
	}
	env.Mock.MessagePages = [][]string{{"recovered", "refused"}}
	seedSetAside(t, env, "recovered", "refused")
	delete(env.Mock.GetMessageError, "recovered")
	summary := runFullSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	ids, err := env.Store.ListSetAsideSyncItemIDs(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"refused"}, ids)
	assertRawDataExists(t, env.Store, "recovered")
}

func TestSetAsideHistoryRecoverySkipsMessage(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	env.Mock.MessagePages = [][]string{{"refused"}}
	seedSetAside(t, env, "refused")
	delete(env.Mock.GetMessageError, "refused")
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	summary, err := env.Syncer.RecoverExpiredHistory(t.Context(), source)
	require.NoError(t, err)
	assert.Zero(t, summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestSetAsideDeletionSettlesFailure(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		name := "incremental"
		if recovery {
			name = "history recovery"
		}
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			seedSetAside(t, env, "deleted", "refused")
			env.SetHistory(1002, historyDeleted("deleted"))
			source, err := env.Store.GetOrCreateSource("gmail", testEmail)
			require.NoError(t, err)
			if recovery {
				env.Syncer = New(&acquisitionDurabilityAPI{MockAPI: env.Mock, catchup: true}, env.Store, nil)
				_, err = env.Syncer.RecoverExpiredHistory(t.Context(), source)
				require.NoError(t, err)
			} else {
				runIncrementalSync(t, env)
			}
			ids, err := env.Store.ListSetAsideSyncItemIDs(t.Context(), source.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{"refused"}, ids)
			_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "refused", items[0].SourceMessageID)
		})
	}
}

type agingRecoveryAPI struct {
	*gmail.MockAPI

	t               *testing.T
	env             *TestEnv
	profiles, ageAt int
}

func (a *agingRecoveryAPI) GetProfile(ctx context.Context) (*gmail.Profile, error) {
	a.profiles++
	if a.profiles == a.ageAt {
		ageRefusals(a.t, a.env)
	}
	return a.MockAPI.GetProfile(ctx)
}

func TestRecoveryCountsAsOneSync(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "direct recovery"
		if expired {
			name = "expired history after replay"
		}
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
			env.Mock.MessagePages = [][]string{{"refused"}}
			env.CreateSourceWithHistory(t, "1000")
			env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
			env.SetHistory(1001, historyAdded("refused"))
			attempts := 2
			if expired {
				attempts = 3
			}
			for range attempts {
				runIncrementalSync(t, env)
				ageRefusals(t, env)
				env.SetHistory(1001)
			}
			source, err := env.Store.GetOrCreateSource("gmail", testEmail)
			require.NoError(t, err)
			ageAt := 2
			if expired {
				ageAt = 3
			}
			api := &agingRecoveryAPI{MockAPI: env.Mock, t: t, env: env, ageAt: ageAt}
			env.Syncer = New(api, env.Store, nil)
			if expired {
				env.Mock.Profile.HistoryID = 1002
				env.Mock.HistoryError = &gmail.NotFoundError{Path: "/history"}
				fourth, err := env.Syncer.IncrementalWithHistoryRecovery(t.Context(), source, nil)
				require.NoError(t, err)
				assert.Empty(t, fourth.SetAside)
				env.Mock.HistoryError = nil
			} else {
				_, err := env.Syncer.RecoverExpiredHistory(t.Context(), source)
				require.NoError(t, err)
			}
			assert.GreaterOrEqual(t, api.profiles, ageAt)
			ageRefusals(t, env)
			_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "fetch_error", items[0].ErrorKind)
			if expired {
				env.SetHistory(1002)
			} else {
				env.SetHistory(1001)
				fourth := runIncrementalSync(t, env)
				assert.Empty(t, fourth.SetAside)
				ageRefusals(t, env)
				env.SetHistory(1001)
			}
			fifth := runIncrementalSync(t, env)
			assert.Contains(t, fifth.SetAside, "refused")
		})
	}
}

func TestSetAsideHistoryEvents(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = gmail.NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))
	env.SetHistory(1001, historyAdded("refused"))
	for range 4 {
		runIncrementalSync(t, env)
		ageRefusals(t, env)
		env.SetHistory(1001)
	}
	env.SetHistory(1002, historyLabelAdded("refused", "INBOX"))
	summary := runIncrementalSync(t, env)
	assert.Contains(t, summary.SetAside, "refused")
	assert.Len(t, env.Mock.GetMessageCalls, 5)
	env.Mock.AddMessage("healthy", testMIME(), []string{"INBOX"})
	env.SetHistory(1003, historyAdded("refused"), historyAdded("healthy"))
	summary = runIncrementalSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 6)
	env.SetHistory(1004, historyLabelAdded("refused", "INBOX"))
	assert.Zero(t, runIncrementalSync(t, env).Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 6)
}
