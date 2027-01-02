package sync

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/search"
)

func searchLabelSourceMessageIDs(t *testing.T, env *TestEnv, queryStr string) []string {
	t.Helper()
	parsed := search.Parse(queryStr)
	require.NoError(t, parsed.Err())
	results, _, err := env.Store.SearchMessagesQuery(parsed, 0, 100)
	require.NoError(t, err, "SearchMessagesQuery(%q)", queryStr)
	ids := make([]string, 0, len(results))
	for _, msg := range results {
		ids = append(ids, msg.SourceMessageID)
	}
	return ids
}

func TestGmailSyncRecreatedLabel_Incremental(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 2
	env.Mock.Profile.HistoryID = 1000
	inbox := &gmail.Label{ID: "INBOX", Name: "INBOX", Type: "system"}
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_1", Name: "Clients", Type: "user"},
	}
	env.Mock.AddMessage("msg1", testMIME(), []string{"INBOX", "Label_1"})
	env.Mock.AddMessage("msg2", testMIME(), []string{"INBOX"})
	runFullSync(t, env)

	require.Equal([]string{"msg1"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))

	// In Gmail: remove Label_1 from msg1, delete Label_1, create Label_2
	// with the same name "Clients", and apply Label_2 to msg2.
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_2", Name: "Clients", Type: "user"},
	}
	env.SetHistory(1010,
		historyLabelRemoved("msg1", "Label_1"),
		historyLabelAdded("msg2", "Label_2"),
	)
	runIncrementalSync(t, env)

	assert.Equal([]string{"msg2"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))
	assertMessageNotHasLabel(t, env.Store, "msg1", "Label_2")
	assertMessageHasLabel(t, env.Store, "msg1", "INBOX")
	assertMessageHasLabel(t, env.Store, "msg2", "Label_2")

	source, err := env.Store.GetOrCreateSource("gmail", testEmail)
	require.NoError(err)
	_, err = env.Store.LabelIDContext(t.Context(), source.ID, "Label_1")
	require.ErrorIs(err, sql.ErrNoRows)
}

func TestGmailSyncRecreatedLabel_DirectDeleteWithoutRemovalHistory(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 2
	env.Mock.Profile.HistoryID = 1000
	inbox := &gmail.Label{ID: "INBOX", Name: "INBOX", Type: "system"}
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_1", Name: "Clients", Type: "user"},
	}
	env.Mock.AddMessage("msg1", testMIME(), []string{"INBOX", "Label_1"})
	env.Mock.AddMessage("msg2", testMIME(), []string{"INBOX"})
	runFullSync(t, env)

	// Deleting a label directly in Gmail omits LabelsRemoved history for msg1.
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_2", Name: "Clients", Type: "user"},
	}
	env.SetHistory(1010, historyLabelAdded("msg2", "Label_2"))
	runIncrementalSync(t, env)

	assert.Equal([]string{"msg2"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))
	assertMessageNotHasLabel(t, env.Store, "msg1", "Label_2")
	assertMessageHasLabel(t, env.Store, "msg1", "INBOX")
	assertMessageHasLabel(t, env.Store, "msg2", "Label_2")
}

func TestGmailSyncRecreatedLabel_FullSyncWithoutRefreshLabels(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 1
	env.Mock.Profile.HistoryID = 1000
	inbox := &gmail.Label{ID: "INBOX", Name: "INBOX", Type: "system"}
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_1", Name: "Clients", Type: "user"},
	}
	env.Mock.AddMessage("msg1", testMIME(), []string{"INBOX", "Label_1"})
	runFullSync(t, env)

	require.Equal([]string{"msg1"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))

	// Delete Label_1, recreate "Clients" as Label_2, and archive a new msg2
	// with Label_2 via an ordinary full sync (RefreshLabels = false).
	env.Mock.Profile.MessagesTotal = 2
	env.Mock.Profile.HistoryID = 1020
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_2", Name: "Clients", Type: "user"},
	}
	env.Mock.Messages["msg1"].LabelIDs = []string{"INBOX"}
	env.Mock.AddMessage("msg2", testMIME(), []string{"INBOX", "Label_2"})
	runFullSync(t, env)

	assert.Equal([]string{"msg2"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))
	assertMessageNotHasLabel(t, env.Store, "msg1", "Label_2")
	assertMessageHasLabel(t, env.Store, "msg1", "INBOX")
	assertMessageHasLabel(t, env.Store, "msg2", "Label_2")
}

func TestGmailSyncRenamedLabelWithNewLabelTakingOldName(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 2
	env.Mock.Profile.HistoryID = 1000
	inbox := &gmail.Label{ID: "INBOX", Name: "INBOX", Type: "system"}
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_1", Name: "Clients", Type: "user"},
	}
	env.Mock.AddMessage("msg1", testMIME(), []string{"INBOX", "Label_1"})
	env.Mock.AddMessage("msg2", testMIME(), []string{"INBOX"})
	runFullSync(t, env)

	// Rename Label_1 to "Archive" (keeping msg1's membership) and create a
	// fresh Label_2 named "Clients" for msg2.
	env.Mock.Labels = []*gmail.Label{
		inbox,
		{ID: "Label_1", Name: "Archive", Type: "user"},
		{ID: "Label_2", Name: "Clients", Type: "user"},
	}
	env.SetHistory(1010, historyLabelAdded("msg2", "Label_2"))
	runIncrementalSync(t, env)

	assert.Equal([]string{"msg1"}, searchLabelSourceMessageIDs(t, env, "label:Archive"))
	assert.Equal([]string{"msg2"}, searchLabelSourceMessageIDs(t, env, "label:Clients"))
	assertMessageHasLabel(t, env.Store, "msg1", "Label_1")
	assertMessageNotHasLabel(t, env.Store, "msg1", "Label_2")
	assertMessageHasLabel(t, env.Store, "msg2", "Label_2")
}
