package sync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
)

func TestBatchRelayedSenderNameUpdates(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	env.CreateSource(t)
	seedMessages(env, 3, 1001, "unnamed", "named", "other")
	env.Mock.MessagePages = [][]string{{"unnamed", "named", "other"}}
	env.Mock.Messages["unnamed"].Raw = []byte("From: notifications@github.com\r\nX-GitHub-Sender: example-user\r\nTo: test@example.com\r\nSubject: first\r\n\r\nHi")
	env.Mock.Messages["named"].Raw = []byte("From: Example Author <notifications@github.com>\r\nX-GitHub-Sender: example-user\r\nTo: test@example.com\r\nSubject: second\r\n\r\nHi")
	runFullSync(t, env)
	var name string
	require.NoError(t, env.Store.DB().QueryRowContext(t.Context(), `SELECT p.display_name FROM messages m JOIN participants p ON p.id=m.sender_id WHERE m.source_message_id='named'`).Scan(&name))
	assert.Equal(t, "Example Author", name)
}

func TestBatchExcludedMailCreatesNoAuthorOrConversation(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	source := env.CreateSource(t)
	env.SetOptions(t, func(o *Options) { o.GmailSkipSpamTrash = true })
	env.Mock.AddMessage("excluded", []byte("From: Example Author <notifications@github.com>\r\nX-GitHub-Sender: excluded-user\r\nTo: test@example.com\r\nSubject: spam\r\n\r\nHi"), []string{"SPAM"})
	env.Mock.AddMessage("kept", testMIME(), []string{"INBOX"})
	list := &gmail.MessageListResponse{Messages: []gmail.MessageID{{ID: "excluded", ThreadID: "excluded-thread"}, {ID: "kept", ThreadID: "kept-thread"}}}
	syncID := startSyncRun(t, env, source.ID)
	result, err := env.Syncer.processBatch(t.Context(), syncID, source.ID, list, nil, &store.Checkpoint{}, &gmail.SyncSummary{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.added)
	var count int
	require.NoError(t, env.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_identifiers WHERE identifier_type='github' AND identifier_value='excluded-user'`).Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, env.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations WHERE source_conversation_id='excluded-thread'`).Scan(&count))
	assert.Zero(t, count)
}

func TestBatchCommitsEarlierMessageWhenLabelRefreshStops(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	source := env.CreateSource(t)
	env.SetOptions(t, func(o *Options) { o.RefreshLabels = true })
	env.Syncer.pendingAcquisitions = map[string]struct{}{"first": {}, "later": {}}
	labels, err := env.Store.EnsureLabelsBatch(t.Context(), source.ID, map[string]store.LabelInfo{
		"INBOX": {Name: "Inbox", Type: labelTypeSystem},
	})
	require.NoError(t, err)
	env.Mock.AddMessage("first", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("later", testMIME(), []string{"NEW_LABEL"})
	list := &gmail.MessageListResponse{Messages: []gmail.MessageID{{ID: "first", ThreadID: "first-thread"}, {ID: "later", ThreadID: "later-thread"}}}
	syncID := startSyncRun(t, env, source.ID)
	env.Syncer.acquisitionSyncID = syncID
	_, err = env.Syncer.processBatch(t.Context(), syncID, source.ID, list, labels, &store.Checkpoint{}, &gmail.SyncSummary{})
	require.ErrorContains(t, err, "NEW_LABEL")
	ids, err := env.Store.MessageExistsBatch(source.ID, []string{"first", "later"})
	require.NoError(t, err)
	assert.Contains(t, ids, "first")
	assert.NotContains(t, ids, "later")
}

func TestBatchKeepsNeighborsWhenMessageWriteFails(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	source := env.CreateSource(t)
	env.Mock.AddMessage("first", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("failed", testMIME(), []string{"INBOX"})
	env.Mock.AddMessage("last", testMIME(), []string{"INBOX"})
	list := &gmail.MessageListResponse{Messages: []gmail.MessageID{{ID: "first", ThreadID: "thread-1"}, {ID: "failed", ThreadID: "thread-2"}, {ID: "last", ThreadID: "thread-3"}}}
	removeFault := acquisitionWriteFault(t, env, "messages", "INSERT", `NEW.source_message_id = 'failed'`)
	defer removeFault()
	syncID := startSyncRun(t, env, source.ID)
	checkpoint := &store.Checkpoint{}
	result, err := env.Syncer.processBatch(t.Context(), syncID, source.ID, list, nil, checkpoint, &gmail.SyncSummary{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), result.added)
	assert.Equal(t, int64(1), checkpoint.ErrorsCount)
	ids, err := env.Store.MessageExistsBatch(source.ID, []string{"first", "failed", "last"})
	require.NoError(t, err)
	assert.Contains(t, ids, "first")
	assert.NotContains(t, ids, "failed")
	assert.Contains(t, ids, "last")
}

func TestBatchContinuesWhenConversationPreparationFails(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	source := env.CreateSource(t)
	for _, id := range []string{"first", "failed", "last"} {
		env.Mock.AddMessage(id, testMIME(), []string{"INBOX"})
	}
	list := &gmail.MessageListResponse{Messages: []gmail.MessageID{{ID: "first", ThreadID: "thread-1"}, {ID: "failed", ThreadID: "thread-2"}, {ID: "last", ThreadID: "thread-3"}}}
	removeFault := acquisitionWriteFault(t, env, "conversations", "INSERT", `NEW.source_conversation_id = 'thread-2'`)
	defer removeFault()
	syncID := startSyncRun(t, env, source.ID)
	checkpoint := &store.Checkpoint{}
	result, err := env.Syncer.processBatch(t.Context(), syncID, source.ID, list, nil, checkpoint, &gmail.SyncSummary{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), result.added)
	assert.Equal(t, int64(1), checkpoint.ErrorsCount)
	ids, err := env.Store.MessageExistsBatch(source.ID, []string{"first", "failed", "last"})
	require.NoError(t, err)
	assert.Contains(t, ids, "first")
	assert.NotContains(t, ids, "failed")
	assert.Contains(t, ids, "last")
}

func TestBatchWithRelayedAuthorsUsesTransaction(t *testing.T) {
	env := acquisitionDurabilityEnv(t)
	source := env.CreateSource(t)
	raws := []gmail.RawMessageBatchResult{
		{Message: &gmail.RawMessage{ID: "unnamed", Raw: []byte("From: notifications@github.com\r\nX-GitHub-Sender: example-user\r\nTo: test@example.com\r\nSubject: first\r\n\r\nHi")}},
		{Message: &gmail.RawMessage{ID: "named", Raw: []byte("From: Example Author <notifications@github.com>\r\nX-GitHub-Sender: example-user\r\nTo: test@example.com\r\nSubject: second\r\n\r\nHi")}},
		{Message: &gmail.RawMessage{ID: "ordinary", Raw: testMIME()}},
	}
	ids := []string{"unnamed", "named", "ordinary"}
	threads := map[string]string{"unnamed": "thread-1", "named": "thread-2", "ordinary": "thread-3"}
	err := env.Syncer.ingestFetchedBatch(t.Context(), source.ID, ids, raws, threads, func(string, *gmail.RawMessage) bool { return true }, func(ctx context.Context) error {
		done, err := env.Store.SavepointContext(ctx)
		if err != nil {
			return err
		}
		if _, err := env.Syncer.ingestMessage(ctx, source.ID, raws[0].Message, threads[ids[0]], nil); err != nil {
			return err
		}
		if err := done(false); err != nil {
			return err
		}
		for i := 1; i < len(raws); i++ {
			if _, err := env.Syncer.ingestMessage(ctx, source.ID, raws[i].Message, threads[ids[i]], nil); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	stored, err := env.Store.MessageExistsBatch(source.ID, ids)
	require.NoError(t, err)
	assert.NotContains(t, stored, "unnamed")
	assert.Contains(t, stored, "named")
	assert.Contains(t, stored, "ordinary")
	var name string
	err = env.Store.DB().QueryRowContext(t.Context(), `SELECT p.display_name FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.source_message_id = 'named'`).Scan(&name)
	require.NoError(t, err)
	assert.Equal(t, "Example Author", name)
}
