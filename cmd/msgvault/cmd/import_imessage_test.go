package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/scheduler/applejob"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// newOutgoingIMessageDB returns a Messages database whose message 1 is outgoing.
func newOutgoingIMessageDB(t *testing.T) string {
	t.Helper()
	path, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
 INSERT INTO message (date, text, is_from_me) VALUES (700000000, 'outgoing', 1)`)
	require.NoError(t, err)
	return path
}

func requireIMessageSender(t *testing.T, st *store.Store, want string) {
	t.Helper()
	var address string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT p.email_address FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.source_message_id = '1'`).Scan(&address))
	require.Equal(t, want, address)
}

// Each import starts with an empty archive. An earlier import would have saved
// the owner's address, which later imports reuse without the setting.
func TestManualImessageImportUsesScheduledConfig(t *testing.T) {
	for _, explicitPath := range []bool{true, false} {
		name := "configured database"
		if explicitPath {
			name = "flag overrides configured database"
		}
		t.Run(name, func(t *testing.T) {
			f := newDaemonImportFixture(t)
			path := newOutgoingIMessageDB(t)
			f.cfg.IMessage.DBPath = path
			f.cfg.IMessage.Me = "owner@example.test"
			args := []string{"import-imessage", "--no-attachments"}
			if explicitPath {
				f.cfg.IMessage.DBPath = filepath.Join(t.TempDir(), "unused-chat.db")
				args = append(args, "--db-path="+path)
			}
			_, stderr, err := f.run(t.Context(), args...)
			require.NoError(t, err, stderr)
			requireIMessageSender(t, f.store, "owner@example.test")
		})
	}
}

func TestScheduledImessageImportUsesConfiguredSender(t *testing.T) {
	f := newDaemonImportFixture(t)
	f.cfg.Analytics.AutoBuildCache = false
	f.cfg.IMessage.DBPath = newOutgoingIMessageDB(t)
	f.cfg.IMessage.Me = "owner@example.test"
	ctx := testInvocationContext(t.Context(), f.cfg, invocationOptions{})
	require.NoError(t, runScheduledIMessage(ctx, f.store, f.cfg.IMessage))
	requireIMessageSender(t, f.store, "owner@example.test")
}

// Config limits and --max-media-mb must both reach the importer through the
// command. Dropping either from the policy handoff leaves the attachment
// stored and fails the case that sets it.
func TestImessageMediaLimitsChangeStoredAttachments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		capMB int64
		flags []string
		state attachmentpolicy.DownloadState
	}{
		{"config size cap", 1, nil, attachmentpolicy.StateSkipped},
		{"flag raises config cap", 1, []string{"--max-media-mb=5"}, attachmentpolicy.StateStored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newDaemonImportFixture(t)
			require.NoError(os.WriteFile(f.cfg.ConfigFilePath(), fmt.Appendf(nil, "[imessage]\nmax_media_mb = %d\n", tc.capMB), 0o600))
			chatPath, chat := testutil.NewIMessageAttachmentChatDB(t)
			_, err := chat.ExecContext(t.Context(), `UPDATE attachment SET total_bytes=?`, 2<<20)
			require.NoError(err)
			root := t.TempDir()
			testutil.WriteFile(t, root, "Attachments/voice.caf", make([]byte, 2<<20))

			args := append([]string{"import-imessage", "--db-path=" + chatPath, "--messages-root=" + root}, tc.flags...)
			_, stderr, err := f.run(t.Context(), args...)
			require.NoError(err, stderr)

			src, err := applejob.ResolveIMessageSource(t.Context(), f.store)
			require.NoError(err)
			var messageID int64
			require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
				`SELECT id FROM messages WHERE source_id=? AND source_message_id=?`), src.ID, "1").Scan(&messageID))
			refs, err := f.store.MessageIMessageAttachmentsContext(t.Context(), messageID)
			require.NoError(err)
			require.Len(refs, 1)
			ref := refs["imessage:1"]
			assert.Equal(tc.state, ref.State)
			if tc.state == attachmentpolicy.StateStored {
				assert.FileExists(filepath.Join(f.cfg.AttachmentsDir(), ref.StoragePath))
			}
		})
	}
}

func TestImportImessageNoAttachmentsStoresNone(t *testing.T) {
	f := newDaemonImportFixture(t)
	chatPath, _ := testutil.NewIMessageAttachmentChatDB(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "Attachments/voice.caf", []byte("caffSYNTHETIC"))
	_, stderr, err := f.run(t.Context(), "import-imessage", "--db-path="+chatPath, "--messages-root="+root, "--no-attachments")
	require.NoError(t, err, stderr)
	assert.Positive(t, f.count(t, "messages"))
	assert.Zero(t, f.count(t, "attachments WHERE attachment_state = 'stored'"))
}

// A bad --max-media-mb fails before the command reaches a daemon.
func TestImessageMaxMediaMBRejectedBeforeForwarding(t *testing.T) {
	for name, flag := range map[string]string{
		"negative":        "--max-media-mb=-1",
		"overflows bytes": "--max-media-mb=9223372036854775807",
	} {
		t.Run(name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			home := t.TempDir()
			root := newRootCommand()
			root.AddCommand(newImportImessageCmd(forwardImport))
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			root.SetArgs([]string{"--home", home, "--no-log-file", "import-imessage", "--db-path", filepath.Join(home, "chat.db"), flag})

			err := executeRootContext(t.Context(), root)
			require.Error(err)
			require.ErrorContains(err, "--max-media-mb")
			assert.Equal(2, ExitCode(err), "a bad flag returns usage exit code")
			assert.Contains(output.String(), "hint:", "a bad flag prints recovery guidance")
			assert.NoFileExists(filepath.Join(home, "msgvault.db"))
		})
	}
}

func TestImportImessageCLIRefusesDifferentChatDB(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-a', 700000000, 'original from A')`)
	require.NoError(err)
	pathB, chatB := testutil.NewIMessageChatDB(t)
	_, err = chatB.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-b', 710000000, 'unrelated from B')`)
	require.NoError(err)

	_, stderr, err := f.run(t.Context(), "import-imessage", "--no-attachments", "--db-path="+pathA)
	require.NoError(err, stderr)
	_, _, err = f.run(t.Context(), "import-imessage", "--no-attachments", "--db-path="+pathB)
	require.ErrorContains(err, imessage.ErrSourceIdentityMismatch.Error())
	assert.Contains(err.Error(), "ROWID 1")
	assert.Contains(err.Error(), "guid-a")
	assert.Contains(err.Error(), "guid-b")

	src, err := applejob.ResolveIMessageSource(t.Context(), f.store)
	require.NoError(err)
	var body string
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_id = ? AND m.source_message_id = '1'`), src.ID).Scan(&body))
	assert.Equal("original from A", body)
	run, err := f.store.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, run.Status)
}

func TestImportImessageNoBuildCacheSkipsCacheRefresh(t *testing.T) {
	f := newDaemonImportFixture(t)
	path := writeTwoIMessages(t)
	_, stderr, err := f.run(t.Context(), "import-imessage", "--no-attachments", "--no-build-cache", "--db-path="+path)
	require.NoError(t, err, stderr)
	assert.Empty(t, f.modes)
	assert.Equal(t, 2, f.count(t, "messages"))
}

func writeTwoIMessages(t *testing.T) string {
	t.Helper()
	path, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `
		INSERT INTO chat VALUES ('any;-;synthetic', NULL, 'peer@example.test');
		INSERT INTO message VALUES ('synthetic-1', NULL, NULL, 725760000000000000, 0, 'SMS', 0, NULL);
		INSERT INTO message VALUES ('synthetic-2', NULL, NULL, 725846400000000000, 0, 'SMS', 0, NULL);
		INSERT INTO chat_message_join VALUES (1, 1);
		INSERT INTO chat_message_join VALUES (1, 2);
	`)
	require.NoError(t, err)
	return path
}

// An interrupted import still publishes what earlier runs committed.
func TestImportImessageInterruptedStillRefreshes(t *testing.T) {
	f := newDaemonImportFixture(t)
	path := writeTwoIMessages(t)
	stdout, stderr, canceled, err := f.runCanceled(t, func(stream, data string) bool {
		return stream == cliStreamStdout && strings.Contains(data, "Importing iMessages from")
	}, "import-imessage", "--no-attachments", "--db-path="+path)
	require.True(t, canceled)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Import interrupted.")
	assert.Zero(t, f.count(t, "messages"))
	f.assertBuilds(t, 0)
}
