package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/imaptest"
)

func TestIMAPSyncFolderFilter(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1, "Trash": 1, "Archive": 1, "Junk": 1})
	const identifier = "imap://user@example.com"
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(sourceTypeIMAP, identifier)
	require.NoError(t, err)
	cfg := &config.Config{Sync: config.SyncConfig{IMAPSkipFolders: map[string][]string{identifier: {" trash "}}}}
	for _, tc := range []struct {
		name, account  string
		folders, skip  []string
		want           []string
		wantReconciles bool
	}{
		{"saved", identifier, nil, nil, []string{"INBOX|1", "Archive|1", "Junk|1"}, true},
		{"blank include keeps saved", identifier, []string{" \t "}, nil, []string{"INBOX|1", "Archive|1", "Junk|1"}, true},
		{"blank exclude keeps saved", identifier, nil, []string{" \t "}, []string{"INBOX|1", "Archive|1", "Junk|1"}, true},
		{"folder flag", identifier, []string{"Trash"}, nil, []string{"Trash|1"}, false},
		{"skip-folder flag", identifier, nil, []string{"Junk"}, []string{"INBOX|1", "Trash|1", "Archive|1"}, false},
		{"other account", "imap://other@example.com", nil, nil, []string{"INBOX|1", "Trash|1", "Archive|1", "Junk|1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := imapSyncFolderFilter(t.Context(), st, tc.account, testInvocationWithConfig(cfg), tc.folders, tc.skip)
			client := imaptest.ListedClient(t, addr, filter)
			assert.Equal(t, tc.wantReconciles, client.ReconcilesFilteredDeletions())
			resp, err := client.ListMessages(t.Context(), "", "")
			require.NoError(t, err)
			var ids []string
			for _, msg := range resp.Messages {
				ids = append(ids, msg.ID)
			}
			assert.ElementsMatch(t, tc.want, ids)
		})
	}
}

func TestRunScheduledIMAPSync_SavedFolderExclusions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1, "Trash": 1, "Junk": 1})
	st, src, cfg, ctx := scheduledIMAPSyncFixture(t, addr)
	cfg.Sync.IMAPSkipFolders = map[string][]string{src.Identifier: {"Trash", "Junk"}, "user@example.com": {"Trash"}}
	var logs bytes.Buffer
	invocationFromContext(ctx).logger = slog.New(slog.NewTextHandler(&logs, nil))
	summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
	require.NoError(err)
	assert.Zero(summary.Errors)
	_, err = runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
	require.NoError(err)
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ?`), src.ID)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"INBOX|1"}, ids)
	assert.Equal(1, strings.Count(logs.String(), "IMAP folder exclusions match no stored account"))
	assert.Contains(logs.String(), "account=user@example.com")
}

func TestRunScheduledIMAPSync_KeepsMarkWhileInTrash(t *testing.T) {
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0, "Trash": 0})
	raw := []byte("Message-ID: <overlap@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: overlap\r\n\r\nbody\r\n")
	testutil.AppendIMAPRawMessage(t, user, "Trash", raw)
	st, src, _, ctx := scheduledIMAPSyncFixture(t, addr)
	invocationFromContext(ctx).logger = testDiscardLogger()
	syncMailbox := func() {
		summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
	}
	syncMailbox()
	_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE source_id = ?`), src.ID)
	require.NoError(t, err)
	testutil.SetIMAPFlags(t, addr, "Trash", 1, imapapi.FlagSeen)
	syncMailbox()
	assert.Equal(t, 1, imaptest.TombstonedMessageCount(t, st, src.ID))
}

func TestRunScheduledIMAPSync_FilteredDeletionReconciliation(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 2, "Trash": 0, "Archive": 0})
	st, src, cfg, ctx := scheduledIMAPSyncFixture(t, addr)
	sync := func(skip ...string) {
		t.Helper()
		cfg.Sync.IMAPSkipFolders = map[string][]string{src.Identifier: skip}
		summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
		require.NoError(err)
		require.Zero(summary.Errors)
	}
	// Skipping a folder other than Trash or Junk pauses deletion tracking,
	// so these syncs archive mail without memberships.
	sync("Trash", "Archive")
	require.Zero(imaptest.MembershipRowCount(t, st, src.ID))
	mover, err := imapclient.DialInsecure(addr, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = mover.Close() })
	require.NoError(mover.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
	_, err = mover.Select("INBOX", nil).Wait()
	require.NoError(err)
	_, err = mover.Move(imapapi.UIDSetNum(1), "Trash").Wait()
	require.NoError(err)
	require.NoError(mover.Close())

	// Skipping only Trash reconciles deletions in the scanned folders.
	sync("Trash")
	assert.Equal(1, imaptest.TombstonedMessageCount(t, st, src.ID))
	assert.Equal(1, imaptest.MembershipRowCount(t, st, src.ID))

	// An incremental reconciling sync catches an expunged import that never got a membership.
	testutil.AppendIMAPMessageWithMessageID(t, user, "INBOX", "late@example.com")
	sync("Trash", "Archive")
	testutil.ExpungeIMAPMessage(t, addr, "INBOX", 3)
	sync("Trash")
	assert.Equal(2, imaptest.TombstonedMessageCount(t, st, src.ID))
	assert.Equal(1, imaptest.MembershipRowCount(t, st, src.ID))
}

func TestRunScheduledIMAPSync_FilteredSentRefreshesRetainedDraft(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
		map[string]int{"INBOX": 0, "Drafts": 0, "Sent": 0, "Trash": 0},
		map[string][]imapapi.MailboxAttr{
			"Drafts": {imapapi.MailboxAttrDrafts},
			"Sent":   {imapapi.MailboxAttrSent},
		})
	st, src, cfg, ctx := scheduledIMAPSyncFixture(t, addr)
	cfg.Sync.IMAPSkipFolders = map[string][]string{src.Identifier: {"Trash"}}
	sync := func() *gmail.SyncSummary {
		t.Helper()
		summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
		require.NoError(err)
		require.Zero(summary.Errors)
		return summary
	}
	const messageID = "<filtered-sent-refresh@example.com>"
	draft := testemail.NewMessage().Subject("Draft subject").
		Header("Message-ID", messageID).Body("draftobsoleteword").CRLF().Bytes()
	testutil.AppendIMAPRawMessage(t, user, "Drafts", draft)
	assert.Equal(int64(1), sync().MessagesAdded)
	id, err := st.GetMessageIDByRFC822ID(t.Context(), src.ID, messageID)
	require.NoError(err)
	require.Positive(id)
	trashLabelID, err := st.EnsureLabel(t.Context(), src.ID, "Trash", "Trash", "system")
	require.NoError(err)
	_, err = st.ReconcileMessageLabels(t.Context(), id, []int64{trashLabelID}, false)
	require.NoError(err)

	sent := testemail.NewMessage().Subject("Sent subject").
		Header("Message-ID", messageID).
		To("Final Recipient <final-recipient@example.com>").
		Cc("Final Copy <final-copy@example.com>").
		Body("sentfinalword").CRLF().Bytes()
	testutil.AppendIMAPRawMessage(t, user, "Sent", sent)
	assert.Equal(int64(1), sync().MessagesUpdated)
	message, err := st.GetMessage(id)
	require.NoError(err)
	assert.Equal("Sent|1", message.SourceMessageID)
	assert.Equal("Sent subject", message.Subject)
	assert.Contains(message.BodyText, "sentfinalword")
	assert.NotContains(message.BodyText, "draftobsoleteword")
	assert.Equal([]string{"Final Recipient <final-recipient@example.com>"}, message.To)
	assert.Equal([]string{"Final Copy <final-copy@example.com>"}, message.Cc)
	assert.ElementsMatch([]string{"Drafts", "Sent", "Trash"}, message.Labels)
	raw, err := st.GetMessageRaw(id)
	require.NoError(err)
	assert.Equal(sent, raw)
	states, err := st.GetIMAPFolderStates(t.Context(), src.ID)
	require.NoError(err)
	require.Len(states, 3)

	summary := sync()
	assert.Zero(summary.MessagesAdded)
	assert.Zero(summary.MessagesUpdated)
	after, err := st.GetMessage(id)
	require.NoError(err)
	assert.Equal(message, after)
	afterStates, err := st.GetIMAPFolderStates(t.Context(), src.ID)
	require.NoError(err)
	assert.Equal(states, afterStates)
}

func scheduledIMAPSyncFixture(t *testing.T, addr string) (*store.Store, *store.Source, *config.Config, context.Context) {
	t.Helper()
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	src := addTestIMAPSource(t, st, cfg, addr)
	return st, src, cfg, testInvocationContext(t.Context(), cfg, invocationOptions{})
}

func addTestIMAPSource(t *testing.T, st *store.Store, cfg *config.Config, addr string) *store.Source {
	t.Helper()
	host, portText, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	imapCfg := &imaplib.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}
	src, err := st.GetOrCreateSource(sourceTypeIMAP, imapCfg.Identifier())
	require.NoError(t, err)
	configJSON, err := imapCfg.ToJSON()
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), src.ID, configJSON))
	src, err = st.GetSourceByID(src.ID)
	require.NoError(t, err)
	require.NoError(t, imaplib.SaveCredentials(cfg.TokensDir(), src.Identifier, testutil.IMAPTestPassword))
	return src
}
