package cmd

import (
	"database/sql"
	"path/filepath"
	"regexp"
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
		{"conflicting collection", []string{"--across-conversations", "--dry-run", "--collection", "synthetic"}, "none of the others"},
		{"bad token", []string{"--across-conversations", "--account", "synthetic", "--yes", "--pair", "bad"}, "invalid --pair"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDeduplicateRoutingGlobals(t)
			cmd := newDeduplicateRoutingTestCommand()
			if tc.name == "conflicting collection" {
				cmd = rootCmd
				oldHome := cmd.PersistentFlags().Lookup("home").Value.String()
				t.Cleanup(func() {
					for _, name := range []string{"across-conversations", "account", "dry-run", "collection"} {
						deduplicateCmd.Flags().Lookup(name).Changed = false
					}
					cmd.SetArgs(nil)
					require.NoError(t, cmd.PersistentFlags().Lookup("home").Value.Set(oldHome))
					cmd.PersistentFlags().Lookup("home").Changed = false
				})
			}
			args := tc.args
			if tc.name == "conflicting collection" {
				args = append([]string{"--home", t.TempDir(), "deduplicate"}, args...)
			}
			cmd.SetArgs(args)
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

func chatCLIArchiveFixture(t *testing.T, rooms []string) (*config.Config, *store.Source, []int64) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir, cfg.Data.DatabaseURL = dir, dir, ""
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	require.NoError(t, st.InitSchemaContext(t.Context()))
	src, err := st.GetOrCreateSource("beeper", "synthetic-chat")
	require.NoError(t, err)
	var ids []int64
	for i, room := range rooms {
		conv, e := st.EnsureConversationWithTypeContext(t.Context(), src.ID, room, "direct_chat", room)
		require.NoError(t, e)
		id, e := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: room, MessageType: "beeper", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, e)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "synthetic chat", Valid: true}, sql.NullString{}))
		require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
		if i == 0 {
			_, e = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
			require.NoError(t, e)
		}
		ids = append(ids, id)
	}
	require.NoError(t, st.Close())
	return cfg, src, ids
}

func TestDeduplicateChatCLIWithSyntheticArchive(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	markDaemonCLISubprocessForTest(t)
	cfg, src, ids := chatCLIArchiveFixture(t, []string{"archive", "live"})
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	run := func(args ...string) {
		t.Helper()
		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(ctx)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
	}
	done := captureStdout(t)
	run("--account", src.Identifier, "--across-conversations", "--dry-run")
	output := done()
	match := regexp.MustCompile(`; --pair ([0-9]+:[0-9]+:[a-f0-9]{64})`).FindStringSubmatch(output)
	require.Len(t, match, 2)
	token := match[1]
	resetDeduplicateRoutingGlobals(t)
	run("--account", src.Identifier, "--across-conversations", "--dry-run", "--yes", "--pair", token)
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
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
	cfg, src, _ := chatCLIArchiveFixture(t, []string{"archive", "live", "competing"})
	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.SetArgs([]string{"--account", src.Identifier, "--across-conversations", "--dry-run"})
	done := captureStdout(t)
	err := cmd.Execute()
	output := done()
	require.NoError(t, err)
	assert.Contains(t, output, "possible overlap 1 (needs review 1)")
	assert.NotContains(t, output, "; --pair ")
}

func TestDeduplicateChatRejectsOtherProviderBeforeBackup(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	markDaemonCLISubprocessForTest(t)
	cfg, src, _ := chatCLIArchiveFixture(t, []string{"archive", "live"})
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET source_type='slack' WHERE id=?`), src.ID)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	for _, args := range [][]string{
		{"--account", src.Identifier, "--across-conversations", "--dry-run"},
		{"--account", src.Identifier, "--across-conversations", "--yes", "--pair", "1:2:0000000000000000000000000000000000000000000000000000000000000000"},
	} {
		resetDeduplicateRoutingGlobals(t)
		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		cmd.SetArgs(args)
		require.ErrorContains(t, cmd.Execute(), "Beeper")
	}
	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".dedup-backup-*")
	require.NoError(t, err)
	assert.Empty(t, backups)
}
