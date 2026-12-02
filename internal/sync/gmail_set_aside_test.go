package sync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func seedSetAside(t *testing.T, env *TestEnv, ids ...string) {
	t.Helper()
	env.CreateSourceWithHistory(t, "1000")
	for _, id := range ids {
		env.Mock.GetMessageError[id] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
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
	env.Mock.GetMessageError["refused"] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyAdded("refused"))
	for i := 1; i <= 21; i++ {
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
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "set_aside", items[0].ErrorKind)
}

func TestRefusalCountUsesRunSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	syncer := New(gmail.NewMockAPI(), st, nil)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(t, err)
	otherRun, err := st.StartSync(other.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, syncer.initAcquisitionReplay(t.Context(), source.ID, run))
	syncer.setAsideSummary = map[string]string{}
	refusal := fmt.Errorf("%s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	for range 4 {
		require.NoError(t, st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: otherRun, SourceMessageID: "message", Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: refusal.Error()}))
	}
	require.NoError(t, syncer.recordAcquisitionFailure(t.Context(), run, "message", syncItemPhaseFetch, syncItemKindFetchError, refusal))
	items, err := st.ListSyncRunItems(run, store.SyncRunItemStatusError, 1)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, syncItemKindFetchError, items[0].ErrorKind)
	for range 4 {
		require.NoError(t, st.CompleteSync(run, ""))
		run, err = st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		require.NoError(t, syncer.initAcquisitionReplay(t.Context(), source.ID, run))
		require.NoError(t, syncer.recordAcquisitionFailure(t.Context(), run, "message", syncItemPhaseFetch, syncItemKindFetchError, refusal))
	}
	items, err = st.ListSyncRunItems(run, store.SyncRunItemStatusError, 1)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, syncItemKindSetAside, items[0].ErrorKind)
}

func TestSetAsideFullSyncRetry(t *testing.T) {
	for _, restores := range []bool{true, false} {
		t.Run(fmt.Sprintf("restored=%t", restores), func(t *testing.T) {
			env := newTestEnv(t)
			env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
			seedSetAside(t, env, "refused")
			if restores {
				delete(env.Mock.GetMessageError, "refused")
			}
			summary := runFullSync(t, env)
			source, err := env.Store.GetOrCreateSource("gmail", testEmail)
			require.NoError(t, err)
			_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
			require.NoError(t, err)
			if restores {
				assert.Zero(t, summary.Errors)
				assert.Equal(t, int64(1), summary.MessagesAdded)
				assert.Empty(t, items)
			} else {
				assert.Equal(t, int64(1), summary.Errors)
				require.Len(t, items, 1)
				assert.Equal(t, "set_aside", items[0].ErrorKind)
			}
			assert.Zero(t, runIncrementalSync(t, env).Errors)
			assert.Len(t, env.Mock.GetMessageCalls, 6)
		})
	}
}

func TestSetAsideSurvivesAutomaticRecovery(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	seedSetAside(t, env, "refused")
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	summary, err := env.Syncer.RecoverExpiredHistory(t.Context(), source)
	require.NoError(t, err)
	assert.Zero(t, summary.Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 5)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "set_aside", items[0].ErrorKind)
}

func TestRepeatedRefusalsInOneSyncCountOnce(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyLabelAdded("refused", "STARRED"), historyLabelAdded("refused", "IMPORTANT"), historyLabelAdded("refused", "INBOX"), historyLabelAdded("refused", "SENT"), historyLabelAdded("refused", "UNREAD"))
	runIncrementalSync(t, env)
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "fetch_error", items[0].ErrorKind)
}

func TestRecoveryCountsAsOneSync(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("refused", testMIME(), []string{"INBOX"})
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyAdded("refused"))
	for range 3 {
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
}

func TestSetAsideReportedWhenHistoryFails(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["refused"] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyAdded("refused"))
	for range 4 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	env.SetHistory(1002)
	env.Mock.HistoryError = errors.New("history unavailable")
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	summary, err := env.Syncer.Incremental(t.Context(), source)
	require.Error(t, err)
	require.NotNil(t, summary)
	assert.Contains(t, summary.SetAside, "refused")
}

func TestSetAsideHistoryEventsAndDeletion(t *testing.T) {
	env := newTestEnv(t)
	seedSetAside(t, env, "refused", "absent", "present")
	env.Mock.AddMessage("healthy", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("present", testMIME(), []string{"INBOX"})
	env.SetHistory(1002, historyAdded("refused"), historyAdded("healthy"))
	summary := runIncrementalSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 16)
	env.SetHistory(1003, historyLabelAdded("refused", "INBOX"))
	assert.Zero(t, runIncrementalSync(t, env).Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 16)
	env.SetHistory(1004, historyDeleted("refused"))
	runIncrementalSync(t, env)
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.ElementsMatch(t, []string{"absent", "present"}, []string{items[0].SourceMessageID, items[1].SourceMessageID})
	assert.Len(t, env.Mock.GetMessageCalls, 16)
	_, err = env.Syncer.RecoverExpiredHistory(t.Context(), source)
	require.NoError(t, err)
	_, items, err = env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "present", items[0].SourceMessageID)
}
