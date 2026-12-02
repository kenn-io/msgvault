package sync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
)

func seedSetAside(t *testing.T, env *TestEnv, ids ...string) {
	t.Helper()
	env.CreateSourceWithHistory(t, "1000")
	for _, id := range ids {
		env.Mock.GetMessageError[id] = &gmail.StatusError{StatusCode: 403}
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
	env.Mock.GetMessageError["refused"] = &gmail.StatusError{StatusCode: 403}
	env.SetHistory(1001, historyAdded("refused"))
	for i := 1; i <= 21; i++ {
		summary := runIncrementalSync(t, env)
		if i <= 5 {
			assert.Equal(t, int64(1), summary.Errors)
			items, err := env.Store.ListSyncRunItems(summary.SyncRunID, "error", 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			if i == 5 {
				assert.Equal(t, "set_aside", items[0].ErrorKind)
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
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unauthorized", &gmail.StatusError{StatusCode: 401}},
		{"scope", fmt.Errorf("insufficient authentication scopes: %w", &gmail.StatusError{StatusCode: 403})},
		{"server", &gmail.StatusError{StatusCode: 503}},
		{"throttled", &gmail.StatusError{StatusCode: 429}},
		{"quota", fmt.Errorf("%w: %s", &gmail.StatusError{StatusCode: 403}, `{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`)},
		{"network", errors.New("network failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.CreateSourceWithHistory(t, "1000")
			env.Mock.GetMessageError["message"] = tc.err
			env.SetHistory(1001, historyAdded("message"))
			for range 7 {
				assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
				env.SetHistory(1001)
			}
			assert.Len(t, env.Mock.GetMessageCalls, 7)
		})
	}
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
	seedSetAside(t, env, "refused", "remaining")
	env.SetOptions(t, func(opts *Options) { opts.GmailSkipSpamTrash = true })
	env.Mock.AddMessage("healthy", testMIME(), []string{"INBOX"})
	for i := uint64(1002); i < 1005; i++ {
		env.SetHistory(i, historyLabelAdded("refused", "INBOX"), historyAdded("healthy"))
		summary := runIncrementalSync(t, env)
		assert.Zero(t, summary.Errors)
		if i == 1002 {
			assert.Equal(t, int64(1), summary.MessagesAdded)
		}
	}
	env.SetHistory(1005, historyDeleted("refused"))
	runIncrementalSync(t, env)
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "remaining", items[0].SourceMessageID)
	assert.Len(t, env.Mock.GetMessageCalls, 11)
}

func TestSetAsideHistoryRecoveryResolvesAbsent(t *testing.T) {
	env := newTestEnv(t)
	seedSetAside(t, env, "absent", "present")
	env.Mock.AddMessage("present", testMIME(), []string{"INBOX"})
	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(t, err)
	_, err = env.Syncer.RecoverExpiredHistory(t.Context(), source)
	require.NoError(t, err)
	_, items, err := env.Store.ListUnresolvedSyncItems(t.Context(), source.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "present", items[0].SourceMessageID)
}

func TestBatchFetchErrorsDoNotSetAside(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["message"] = &gmail.StatusError{StatusCode: 403}
	env.SetHistory(1001, historyAdded("message"))
	runIncrementalSync(t, env)
	env.SetHistory(1001)
	for range 6 {
		api := &replayControlAPI{MockAPI: env.Mock, batchErrors: map[int]error{0: errors.New("batch outage")}}
		env.Syncer = New(api, env.Store, nil)
		assert.Equal(t, int64(1), runIncrementalSync(t, env).Errors)
	}
}

func TestGmailQuotaRecoveryKeepsRetrying(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.AddMessage("message", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("other", testMIME(), []string{"INBOX"})
	for _, id := range []string{"message", "other"} {
		env.Mock.GetMessageError[id] = fmt.Errorf("%w: %s", &gmail.StatusError{StatusCode: 403}, `{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`)
	}
	env.SetHistory(1001, historyAdded("message"), historyAdded("other"))
	for range 6 {
		assert.Equal(t, int64(2), runIncrementalSync(t, env).Errors)
		env.SetHistory(1001)
	}
	delete(env.Mock.GetMessageError, "message")
	delete(env.Mock.GetMessageError, "other")
	summary := runIncrementalSync(t, env)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	assert.Len(t, env.Mock.GetMessageCalls, 14)
}

func TestGmailRefusalReasonIgnoresJSONEncoding(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.SetHistory(1001, historyAdded("message"), historyAdded("other"))
	for i := range 8 {
		body := `{"error":{"errors":[{"reason":"forbidden","domain":"global"}]}}`
		if i%2 == 0 {
			body = `{ "error": { "errors": [{ "domain": "global", "reason": "forbidden" }] } }`
		}
		env.Mock.GetMessageError["message"] = fmt.Errorf("%w: %s", &gmail.StatusError{StatusCode: 403}, body)
		env.Mock.GetMessageError["other"] = fmt.Errorf("%w: %s", &gmail.StatusError{StatusCode: 403}, body)
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	assert.Len(t, env.Mock.GetMessageCalls, 10)
}

func TestSetAsideLabelEventDuringFifthRefusal(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["message"] = &gmail.StatusError{StatusCode: 403}
	env.SetHistory(1001, historyAdded("message"))
	for range 4 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	env.SetHistory(1002, historyLabelAdded("message", "STARRED"))
	summary := runIncrementalSync(t, env)
	assert.Equal(t, int64(1), summary.Errors)
	assert.Len(t, env.Mock.GetMessageCalls, 5)
}

func TestGmailRefusalAfterScopeErrors(t *testing.T) {
	env := newTestEnv(t)
	env.CreateSourceWithHistory(t, "1000")
	env.Mock.GetMessageError["message"] = fmt.Errorf("insufficient authentication scopes: %w", &gmail.StatusError{StatusCode: 403})
	env.SetHistory(1001, historyAdded("message"))
	for range 4 {
		runIncrementalSync(t, env)
		env.SetHistory(1001)
	}
	env.Mock.GetMessageError["message"] = &gmail.StatusError{StatusCode: 403}
	summary := runIncrementalSync(t, env)
	items, err := env.Store.ListSyncRunItems(summary.SyncRunID, "error", 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "fetch_refused", items[0].ErrorKind)
}
