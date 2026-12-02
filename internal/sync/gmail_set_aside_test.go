package sync

import (
	"encoding/json"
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
				encoded, err := json.Marshal(summary)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), "refused")
			} else {
				assert.Equal(t, "fetch_refused", items[0].ErrorKind)
			}
		} else {
			assert.Zero(t, summary.Errors)
		}
		env.SetHistory(1001)
	}
	assert.Len(t, env.Mock.GetMessageCalls, 5)
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "set_aside", items[0].ErrorKind)
}

func TestGmailRefusalTemporaryFailuresKeepRetrying(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["message"] = errors.New("network failure")
	env.SetHistory(1001, historyAdded("message"))
	for range 7 {
		assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
		env.SetHistory(1001)
	}
	assert.Len(t, env.Mock.GetMessageCalls, 7)
}

func TestGmailChangingRefusalsKeepRetrying(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.SetHistory(1001, historyAdded("message"))
	for i := range 6 {
		env.Mock.GetMessageError["message"] = fmt.Errorf("refusal %d: %w", i%2, &gmail.StatusError{StatusCode: 400})
		assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
		env.SetHistory(1001)
	}
	assert.Len(t, env.Mock.GetMessageCalls, 6)
}

func TestGmailAccountRestrictionRecovers(t *testing.T) {
	env := newTestEnv(t)
	env.Mock.AddMessage("message", testMIME(), []string{"INBOX"})
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["message"] = fmt.Errorf("%s%w", `{"error":{"errors":[{"reason":"domainPolicy"}]}}`, &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyAdded("message"))
	for range 5 {
		assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
		env.SetHistory(1001)
	}
	delete(env.Mock.GetMessageError, "message")
	summary := runIncrementalSync(t, env)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 6)
}

func TestGmailTransientFailureBreaksRefusalStreak(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.SetHistory(1001, historyAdded("message"))
	for i := range 9 {
		env.Mock.GetMessageError["message"] = fmt.Errorf("bad message: %w", &gmail.StatusError{StatusCode: 400})
		if i == 4 {
			env.Mock.GetMessageError["message"] = errors.New("network failure")
		}
		assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
		env.SetHistory(1001)
	}
	assert.Len(t, env.Mock.GetMessageCalls, 9)
}

func TestSetAsideAddedHistory(t *testing.T) {
	env := newTestEnv(t)
	seedSetAside(t, env, "refused")
	env.SetHistory(1002, historyAdded("refused"))
	assert.Zero(t, runIncrementalSync(t, env).Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestAcquisitionFailureDescriptions(t *testing.T) {
	assert.Equal(t, "message set aside", AcquisitionFailureDescription("set_aside"))
	assert.Equal(t, "message download failed", AcquisitionFailureDescription("fetch_refused"))
}

func TestRefusalCountUsesRunSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	syncer := New(gmail.NewMockAPI(), st, nil)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	refusal := fmt.Errorf("%s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	for range 5 {
		require.NoError(t, syncer.recordAcquisitionFailure(t.Context(), run, "message", syncItemPhaseFetch, syncItemKindFetchError, refusal))
	}
	items, err := st.ListSyncRunItems(run, store.SyncRunItemStatusError, 1)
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

func TestSetAsideHistoryEventsAndDeletion(t *testing.T) {
	env := newTestEnv(t)
	seedSetAside(t, env, "refused", "absent", "present")
	env.Mock.AddMessage("healthy", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("present", testMIME(), []string{"INBOX"})
	env.SetHistory(1002, historyLabelAdded("refused", "INBOX"), historyAdded("healthy"))
	summary := runIncrementalSync(t, env)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	env.SetHistory(1003, historyDeleted("refused"))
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
