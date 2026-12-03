package sync

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
)

func TestGmailSkipSpamTrashFullAndRecovery(t *testing.T) {
	// Use the real Gmail client to verify acquisition and presence requests
	// differ at the provider boundary, including across pages.
	env := gmailCoverageEnv(t)
	provider := &gmailCoverageTransport{history: 1000}
	client := gmailTransportClient(t, provider)
	opts := DefaultOptions()
	opts.GmailSkipSpamTrash = true
	env.Syncer = New(client, env.Store, opts)

	summary := runFullSync(t, env)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	gmailCoverageAbsent(t, env, "spam")
	gmailCoverageAbsent(t, env, "trash")
	assert.Equal(t, []string{"false ", "false "}, gmailMessageLists(t, provider.requests))

	// An archived message without raw MIME moves to Trash before recovery.
	source := gmailCoverageSource(t.Context(), t, env)
	rows, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"normal1"})
	require.NoError(t, err)
	require.Contains(t, rows, "normal1")
	_, err = env.Store.DB().ExecContext(t.Context(), env.Store.Rebind("DELETE FROM message_raw WHERE message_id = ?"), rows["normal1"])
	require.NoError(t, err)
	provider.requests = nil
	provider.labels = map[string]string{"normal1": "TRASH", "normal2": "SPAM"}
	provider.history, provider.expire = 2000, true
	env.Syncer = New(client, env.Store, opts)
	summary, err = env.Syncer.IncrementalWithHistoryRecovery(t.Context(), source, nil)
	require.NoError(t, err)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, []string{
		"false ", "false ",
		"true " + gmailSpamTrashQuery, "true " + gmailSpamTrashQuery,
		"true ", "true ",
	}, gmailMessageLists(t, provider.requests))
	assertMessageHasLabel(t, env.Store, "normal1", "TRASH")
	assertMessageNotHasLabel(t, env.Store, "normal1", "INBOX")
	assertMessageHasLabel(t, env.Store, "normal2", "SPAM")
	gmailCoverageAbsent(t, env, "spam")
	gmailCoverageAbsent(t, env, "trash")
	for _, request := range provider.requests {
		u, err := url.ParseRequestURI(request)
		require.NoError(t, err)
		assert.NotEqual(t, "raw", u.Query().Get("format"))
	}
	for _, id := range []string{"normal1", "normal2"} {
		assertDeletedFromSource(t, env.Store, id, false)
	}
}

func TestGmailSetAsideRecoveryRefreshesArchivedLabels(t *testing.T) {
	// Use the real Gmail client to verify acquisition and presence requests
	// differ at the provider boundary, including across pages.
	env := gmailCoverageEnv(t)
	provider := &gmailCoverageTransport{history: 1000}
	client := gmailTransportClient(t, provider)
	opts := DefaultOptions()
	opts.GmailSkipSpamTrash = true
	env.Syncer = New(client, env.Store, opts)

	summary := runFullSync(t, env)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	gmailCoverageAbsent(t, env, "spam")
	gmailCoverageAbsent(t, env, "trash")
	assert.Equal(t, []string{"false ", "false "}, gmailMessageLists(t, provider.requests))

	// A missing original makes a full sync retry an archived message; repeated refusals can set it aside.
	source := gmailCoverageSource(t.Context(), t, env)
	rows, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"normal1"})
	require.NoError(t, err)
	require.Contains(t, rows, "normal1")
	_, err = env.Store.DB().ExecContext(t.Context(), env.Store.Rebind("DELETE FROM message_raw WHERE message_id = ?"), rows["normal1"])
	require.NoError(t, err)
	previous, err := env.Store.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(t, err)
	require.NoError(t, env.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
		SyncRunID: previous.ID, SourceMessageID: "normal1", Phase: syncItemPhaseFetch,
		Status: store.SyncRunItemStatusError, ErrorKind: syncItemKindSetAside, ErrorMessage: "refused",
	}))
	rows2, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"normal2"})
	require.NoError(t, err)
	_, err = env.Store.DB().ExecContext(t.Context(), env.Store.Rebind("DELETE FROM message_raw WHERE message_id = ?"), rows2["normal2"])
	require.NoError(t, err)
	trash, err := env.Store.LabelIDContext(t.Context(), source.ID, "TRASH")
	require.NoError(t, err)
	_, err = env.Store.ReconcileMessageLabels(t.Context(), rows2["normal2"], []int64{trash}, true)
	require.NoError(t, err)
	require.NoError(t, env.Store.MarkMessageDeleted(source.ID, "normal2"))
	require.NoError(t, env.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: previous.ID, SourceMessageID: "normal2", Phase: syncItemPhaseFetch, Status: store.SyncRunItemStatusError, ErrorKind: syncItemKindSetAside, ErrorMessage: "refused"}))
	provider.requests = nil
	provider.labels = map[string]string{"normal1": "TRASH", "normal2": "INBOX"}
	provider.history, provider.expire = 2000, true
	env.Syncer = New(client, env.Store, opts)
	summary, err = env.Syncer.IncrementalWithHistoryRecovery(t.Context(), source, nil)
	require.NoError(t, err)
	assert.Zero(t, summary.Errors)
	assert.Equal(t, []string{
		"false ", "false ",
		"true " + gmailSpamTrashQuery, "true " + gmailSpamTrashQuery,
		"true ", "true ",
	}, gmailMessageLists(t, provider.requests))
	assertMessageHasLabel(t, env.Store, "normal1", "TRASH")
	assertMessageNotHasLabel(t, env.Store, "normal1", "INBOX")
	aside, err := env.Store.ListSetAsideSyncItemIDs(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Contains(t, aside, "normal1")
	assertMessageHasLabel(t, env.Store, "normal2", "INBOX")
	assertMessageNotHasLabel(t, env.Store, "normal2", "TRASH")
	gmailCoverageAbsent(t, env, "spam")
	gmailCoverageAbsent(t, env, "trash")
	for _, request := range provider.requests {
		u, err := url.ParseRequestURI(request)
		require.NoError(t, err)
		assert.NotEqual(t, "raw", u.Query().Get("format"))
	}
	for _, id := range []string{"normal1", "normal2"} {
		assertDeletedFromSource(t, env.Store, id, false)
	}
}

// gmailMessageLists returns "includeSpamTrash q" for each message listing.
func gmailMessageLists(t *testing.T, requests []string) []string {
	t.Helper()
	var got []string
	for _, request := range requests {
		u, err := url.ParseRequestURI(request)
		require.NoError(t, err)
		if strings.HasSuffix(u.Path, "/messages") {
			got = append(got, u.Query().Get("includeSpamTrash")+" "+u.Query().Get("q"))
		}
	}
	return got
}

func TestGmailSkipSpamTrashFullSkipsMessageMovedAfterListing(t *testing.T) {
	env := gmailCoverageEnv(t)
	provider := &gmailCoverageTransport{history: 1000, moveOnList: map[string]string{"normal2": "SPAM"}}
	opts := DefaultOptions()
	opts.GmailSkipSpamTrash = true
	env.Syncer = New(gmailTransportClient(t, provider), env.Store, opts)

	summary := runFullSync(t, env)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	gmailCoverageRaw(t, env, "normal1")
	gmailCoverageAbsent(t, env, "normal2")
}

func TestGmailSkipSpamTrashReplayStopsRetrying(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	seedMessages(env, 1, 1000, "archived")
	runFullSync(t, env)
	env.SetOptions(t, func(opts *Options) { opts.GmailSkipSpamTrash = true })
	source := gmailCoverageSource(t.Context(), t, env)

	env.Mock.AddMessage("lost", testMIME(), []string{"INBOX"})
	env.Mock.GetMessageError["lost"] = errors.New("synthetic fetch failure")
	env.SetHistory(1001, historyAdded("lost"))
	runIncrementalSync(t, env)
	items, err := env.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)

	// The retry finds the message in Spam and drops it from the retry list.
	delete(env.Mock.GetMessageError, "lost")
	env.Mock.Messages["lost"].LabelIDs = []string{"SPAM"}
	summary := runIncrementalSync(t, env)
	assert.Zero(t, summary.MessagesAdded)
	assertMessageCount(t, env.Store, 1)
	items, err = env.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestGmailSkipSpamTrashHistory(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.Mock.Labels = []*gmail.Label{
		{ID: "INBOX", Name: "INBOX", Type: "system"},
		{ID: "TRASH", Name: "TRASH", Type: "system"},
		{ID: "SPAM", Name: "SPAM", Type: "system"},
	}
	seedMessages(env, 1, 1000, "archived")
	runFullSync(t, env)
	env.SetOptions(t, func(opts *Options) { opts.GmailSkipSpamTrash = true })

	env.Mock.AddMessage("spam", testMIME(), []string{"SPAM"})
	env.Mock.AddMessage("trash", testMIME(), []string{"TRASH"})
	env.Mock.AddMessage("kept", testMIME(), []string{"INBOX"})
	env.SetHistory(1001,
		gmail.HistoryRecord{MessagesAdded: []gmail.HistoryMessage{
			{Message: gmail.MessageID{ID: "spam"}},
			{Message: gmail.MessageID{ID: "kept", ThreadID: "thread_kept"}},
		}},
		historyLabelAdded("trash", "TRASH"),
		historyLabelAdded("archived", "TRASH"),
	)
	summary := runIncrementalSync(t, env)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Equal(t, int64(2), summary.MessagesSkipped)
	assert.Zero(t, summary.Errors)
	assertMessageCount(t, env.Store, 2)
	assertMessageHasLabel(t, env.Store, "archived", "TRASH")
	assertDeletedFromSource(t, env.Store, "archived", false)

	// A removal-only History event can make a previously skipped message eligible.
	env.Mock.Messages["spam"].LabelIDs = []string{"INBOX"}
	env.SetHistory(1002, historyLabelRemoved("spam", "SPAM"))
	summary = runIncrementalSync(t, env)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assertMessageHasLabel(t, env.Store, "spam", "INBOX")
}

func TestGmailSkipSpamTrashLabelRefreshSeesArchivedMoves(t *testing.T) {
	env := gmailCoverageEnv(t)
	provider := &gmailCoverageTransport{history: 1000}
	client := gmailTransportClient(t, provider)
	opts := DefaultOptions()
	opts.GmailSkipSpamTrash = true
	env.Syncer = New(client, env.Store, opts)
	runFullSync(t, env)

	// Archived messages move to Trash and Spam. The filtered acquisition
	// listing would omit them, so their archived INBOX labels would never be
	// replaced. normal2 has also lost its original.
	source := gmailCoverageSource(t.Context(), t, env)
	before, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"normal2"})
	require.NoError(t, err)
	require.Contains(t, before, "normal2")
	_, err = env.Store.DB().ExecContext(t.Context(), env.Store.Rebind("DELETE FROM message_raw WHERE message_id = ?"), before["normal2"])
	require.NoError(t, err)
	provider.requests = nil
	provider.labels = map[string]string{"normal1": "TRASH", "normal2": "SPAM"}
	opts.RefreshLabels = true
	env.Syncer = New(client, env.Store, opts)
	runFullSync(t, env)
	assert.Equal(t, []string{"true ", "true "}, gmailMessageLists(t, provider.requests))
	assertMessageHasLabel(t, env.Store, "normal1", "TRASH")
	assertMessageNotHasLabel(t, env.Store, "normal1", "INBOX")
	assertMessageHasLabel(t, env.Store, "normal2", "SPAM")
	assertMessageNotHasLabel(t, env.Store, "normal2", "INBOX")
	gmailCoverageRaw(t, env, "normal2")
	after, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"normal2"})
	require.NoError(t, err)
	assert.Equal(t, before["normal2"], after["normal2"], "restoring the original keeps the archive identity")
	gmailCoverageAbsent(t, env, "spam")
	gmailCoverageAbsent(t, env, "trash")
}

func TestGmailSkipSpamTrashReplayRestoresArchivedOriginal(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.Mock.Labels = []*gmail.Label{
		{ID: "INBOX", Name: "INBOX", Type: "system"},
		{ID: "SPAM", Name: "SPAM", Type: "system"},
	}
	seedMessages(env, 1, 1000, "archived")
	runFullSync(t, env)
	env.SetOptions(t, func(opts *Options) { opts.GmailSkipSpamTrash = true })
	source := gmailCoverageSource(t.Context(), t, env)
	rows, err := env.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"archived"})
	require.NoError(t, err)
	require.Contains(t, rows, "archived")
	_, err = env.Store.DB().ExecContext(t.Context(), env.Store.Rebind("DELETE FROM message_raw WHERE message_id = ?"), rows["archived"])
	require.NoError(t, err)

	// The archived message moved to Spam, and an earlier attempt to restore
	// its original failed.
	env.Mock.Messages["archived"].LabelIDs = []string{"SPAM"}
	previous, err := env.Store.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(t, err)
	require.NoError(t, env.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
		SyncRunID: previous.ID, SourceMessageID: "archived", Phase: syncItemPhaseFetch,
		Status: store.SyncRunItemStatusError, ErrorKind: syncItemKindFetchError, ErrorMessage: "synthetic fetch failure",
	}))

	runIncrementalSync(t, env)
	raw, err := env.Store.GetMessageRaw(rows["archived"])
	require.NoError(t, err)
	assert.NotEmpty(t, raw, "the replay restores the archived original")
	assertMessageHasLabel(t, env.Store, "archived", "SPAM")
	items, err := env.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}
