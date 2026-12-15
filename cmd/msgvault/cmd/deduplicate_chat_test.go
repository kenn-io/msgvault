package cmd

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestDeduplicateChatFlagsAndDaemonTransport(t *testing.T) {
	token := "1:2:" + strings.Repeat("a", 64)
	token2 := "3:4:" + strings.Repeat("b", 64)
	cases := []struct {
		name      string
		args      []string
		errorText string
	}{
		{"account required", []string{"--across-conversations", "--dry-run"}, "requires --account"},
		{"explicit mode required", []string{"--across-conversations", "--account", "synthetic"}, "requires --dry-run or --yes"},
		{"review required", []string{"--across-conversations", "--account", "synthetic", "--yes"}, "requires at least one"},
		{"mode required", []string{"--pair", token, "--dry-run"}, "requires --across-conversations"},
		{"conflicting collection", []string{"--across-conversations", "--account", "synthetic", "--dry-run", "--collection", "synthetic"}, "none of the others"},
		{"bad token", []string{"--across-conversations", "--account", "synthetic", "--yes", "--pair", "bad"}, "invalid --pair"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDeduplicateRoutingGlobals(t)
			cmd := newDeduplicateRoutingTestCommand()
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			require.ErrorContains(t, err, tc.errorText)
		})
	}
	t.Run("repeat tokens reach daemon", func(t *testing.T) {
		resetDeduplicateRoutingGlobals(t)
		server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"deduplicate", "--account=synthetic", "--across-conversations", "--pair=" + token, "--pair=" + token2, "--yes"}, req.Args)
		}, `{"type":"complete"}`)
		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
		cmd.SetArgs([]string{"--account", "synthetic", "--across-conversations", "--yes", "--pair", token, "--pair", token2})
		require.NoError(t, cmd.Execute())
		assert.EqualValues(t, 1, requests.Load())
	})
}

func TestDeduplicateChatCLIWithSyntheticArchive(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	markDaemonCLISubprocessForTest(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.Data.DatabaseURL = ""
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	require.NoError(t, st.InitSchemaContext(t.Context()))
	src, err := st.GetOrCreateSource("beeper", "synthetic-chat")
	require.NoError(t, err)
	var ids []int64
	for i, room := range []string{"archive", "live"} {
		conv, e := st.EnsureConversationWithTypeContext(t.Context(), src.ID, room, "direct_chat", room)
		require.NoError(t, e)
		id, e := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: room, MessageType: "beeper", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, e)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "synthetic chat", Valid: true}, sql.NullString{}))
		if i == 0 {
			_, e = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
			require.NoError(t, e)
		}
		ids = append(ids, id)
	}
	plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 1)
	p := plan.Pairs[0]
	token := fmt.Sprintf("%d:%d:%s", p.ArchiveConversationID, p.LiveConversationID, p.Fingerprint)
	require.NoError(t, st.Close())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	run := func(args ...string) {
		t.Helper()
		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(ctx)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
	}
	run("--account", src.Identifier, "--across-conversations", "--dry-run", "--yes", "--pair", token)
	st, err = store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	var hidden bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id=?`), ids[0]).Scan(&hidden))
	assert.False(t, hidden)
	require.NoError(t, st.Close())
	resetDeduplicateRoutingGlobals(t)
	run("--account", src.Identifier, "--across-conversations", "--yes", "--no-backup", "--pair", token)
	st, err = store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()
	var batch string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(delete_batch_id,'') FROM messages WHERE id=?`), ids[0]).Scan(&batch))
	assert.NotEmpty(t, batch)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id=?`), ids[1]).Scan(&hidden))
	assert.False(t, hidden)
}

func TestDeduplicateChatAmbiguousPreviewHasNoToken(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	markDaemonCLISubprocessForTest(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir, cfg.Data.DatabaseURL = dir, dir, ""
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	require.NoError(t, st.InitSchemaContext(t.Context()))
	src, err := st.GetOrCreateSource("beeper", "synthetic-ambiguous")
	require.NoError(t, err)
	for _, room := range []string{"archive", "live", "competing"} {
		conv, e := st.EnsureConversationWithTypeContext(t.Context(), src.ID, room, "direct_chat", room)
		require.NoError(t, e)
		id, e := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: room, MessageType: "beeper", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, e)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "synthetic", Valid: true}, sql.NullString{}))
		if room == "archive" {
			_, e = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
			require.NoError(t, e)
		}
	}
	require.NoError(t, st.Close())
	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.SetArgs([]string{"--account", src.Identifier, "--across-conversations", "--dry-run"})
	done := captureStdout(t)
	err = cmd.Execute()
	output := done()
	require.NoError(t, err)
	assert.Contains(t, output, "possible overlap 1 (needs review 1)")
	assert.NotContains(t, output, "; --pair ")
}
