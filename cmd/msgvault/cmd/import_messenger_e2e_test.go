package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func saveMessengerState(t *testing.T) func() {
	t.Helper()
	cfg := testConfigValue()
	cfgFile := ""
	homeDir := ""
	logger := testLoggerValue()
	verbose := false

	prevCfg := cfg
	prevLogger := logger
	prevNoDefaultIdentity := importMessengerNoDefaultIdentity
	prevMe := importMessengerMe
	prevFormat := importMessengerFormat
	prevLimit := importMessengerLimit
	prevNoResume := importMessengerNoResume
	prevCheckpoint := importMessengerCheckpointEvery
	prevCfgFile := cfgFile
	prevHomeDir := homeDir
	prevVerbose := verbose
	prevOut := rootCmd.OutOrStdout()
	prevErr := rootCmd.ErrOrStderr()
	return func() {
		cfg = prevCfg
		logger = prevLogger
		importMessengerNoDefaultIdentity = prevNoDefaultIdentity
		importMessengerMe = prevMe
		importMessengerFormat = prevFormat
		importMessengerLimit = prevLimit
		importMessengerNoResume = prevNoResume
		importMessengerCheckpointEvery = prevCheckpoint
		cfgFile = prevCfgFile
		homeDir = prevHomeDir
		verbose = prevVerbose
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	}
}

func TestImportMessenger_JSON_EndToEnd(t *testing.T) {
	markDaemonCLISubprocessForTest(t)

	fixture, err := filepath.Abs("../../../internal/fbmessenger/testdata/json_simple")
	require.NoError(t, err)

	run := func(t *testing.T, home, me string) string {
		t.Helper()
		t.Cleanup(saveMessengerState(t))
		var stdout bytes.Buffer
		rootCmd.SetOut(&stdout)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs([]string{"--home", home, "import-messenger", "--me", me, fixture})
		require.NoError(t, rootCmd.ExecuteContext(t.Context()), "import-messenger")
		return stdout.String()
	}

	t.Run("matching me", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tmp := t.TempDir()
		out := run(t, tmp, "Test.User@facebook.messenger")
		assert.Contains(out, "Import complete", "stdout missing Import complete")
		assert.NotContains(out, "remove-account")

		st, err := store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(err, "open store")
		t.Cleanup(func() { _ = st.Close() })

		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE message_type='fbmessenger'").Scan(&n))
		assert.Equal(4, n, "messages")
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM participants WHERE LOWER(email_address)='test.user@facebook.messenger'").Scan(&n))
		assert.Equal(1, n, "self participant count")
	})

	t.Run("warning distinguishes invisible characters in the account", func(t *testing.T) {
		out := run(t, t.TempDir(), "test.\u200euser@facebook.messenger")
		assert.Contains(t, out, `Account: "test.\u200euser@facebook.messenger"`)
	})

	t.Run("unmatched me warns before reimport", func(t *testing.T) {
		out := run(t, t.TempDir(), "Wrong.Name@facebook.messenger")
		assert.Contains(t, out, `no messages matched --me "Wrong.Name@facebook.messenger" (slug: "wrong.name")`)
		assert.Contains(t, out, "creates a second account and saves the same messages twice")
		assert.Contains(t, out, "If --me was wrong every time you imported into this account")
		assert.Contains(t, out, "msgvault remove-account, using the same archive as this import")
		assert.Contains(t, out, `Account: "Wrong.Name@facebook.messenger"`)
		assert.Contains(t, out, "Source type: facebook_messenger")
		assert.Contains(t, out, "Otherwise, keep this account")
	})
}

func TestImportMessenger_HTML_EndToEnd(t *testing.T) {
	markDaemonCLISubprocessForTest(t)

	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()
	t.Cleanup(saveMessengerState(t))

	fixture, err := filepath.Abs("../../../internal/fbmessenger/testdata/html_simple")
	require.NoError(err)

	var stdout bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-messenger",
		"--me", "test.user@facebook.messenger",
		fixture,
	})
	require.NoError(rootCmd.ExecuteContext(t.Context()), "import-messenger")
	assert.Contains(stdout.String(), "Import complete", "stdout missing Import complete")
	st, err := store.Open(filepath.Join(tmp, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE message_type='fbmessenger'").Scan(&n))
	assert.Equal(3, n, "messages")
	var rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT DISTINCT raw_format FROM message_raw").Scan(&rawFormat))
	assert.Equal("fbmessenger_html", rawFormat, "raw_format")
}

func TestImportMessenger_FailuresSuggestRetry(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	fixture, err := filepath.Abs("../../../internal/fbmessenger/testdata/json_simple")
	require.NoError(t, err)

	for _, tc := range []struct{ name, trigger string }{
		{"skipped message", `CREATE TRIGGER reject BEFORE INSERT ON message_bodies
			WHEN NEW.message_id = (SELECT MIN(id) FROM messages)
			BEGIN SELECT RAISE(ABORT, 'synthetic body failure'); END`},
		{"failed thread", `CREATE TRIGGER reject BEFORE INSERT ON conversations
			BEGIN SELECT RAISE(ABORT, 'synthetic conversation failure'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			tmp := t.TempDir()
			t.Cleanup(saveMessengerState(t))
			dbPath := filepath.Join(tmp, "msgvault.db")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			_, err := st.DB().ExecContext(t.Context(), tc.trigger)
			require.NoError(err)
			require.NoError(st.Close())

			run := func() string {
				var stdout bytes.Buffer
				rootCmd.SetOut(&stdout)
				rootCmd.SetErr(io.Discard)
				rootCmd.SetArgs([]string{"--home", tmp, "import-messenger", "--me", "test.user@facebook.messenger", fixture})
				require.NoError(rootCmd.ExecuteContext(t.Context()), "import-messenger")
				return stdout.String()
			}
			const hint = "To retry failed threads and skipped messages, run the import again."
			assert.Contains(run(), hint)

			st, err = store.Open(dbPath)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject`)
			require.NoError(err)
			require.NoError(st.Close())
			assert.NotContains(run(), hint)
		})
	}
}

func TestImportMessengerRunsPostSourceMigrationWithMessengerIdentity(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()
	t.Cleanup(saveMessengerState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err, "create eligible email source")
	require.NoError(st.Close(), "close seed store")

	fixture, err := filepath.Abs("../../../internal/fbmessenger/testdata/json_simple")
	require.NoError(err)
	importMessengerMe = "test.user@facebook.messenger"
	importMessengerFormat = "auto"
	importMessengerCheckpointEvery = 200

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-messenger"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	require.NoError(runImportMessenger(cmd, fixture), "import-messenger")
	assert.Contains(stdout.String(), "Import complete", "stdout missing Import complete")

	st, err = store.Open(testCfg.DatabaseDSN())
	require.NoError(err, "open store after import")
	t.Cleanup(func() { _ = st.Close() })

	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	require.NoError(err, "ListAccountIdentities gmail")
	require.Len(emailIDs, 1, "post-source migration should run for eligible email sources")
	assert.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")

	messengerSources, err := st.GetSourcesByIdentifier("test.user@facebook.messenger")
	require.NoError(err, "get messenger source")
	require.Len(messengerSources, 1, "messenger source")
	assert.Equal("facebook_messenger", messengerSources[0].SourceType, "messenger source type")
	messengerIDs, err := st.ListAccountIdentities(messengerSources[0].ID)
	require.NoError(err, "ListAccountIdentities messenger")
	require.Len(messengerIDs, 1)
	assert.Equal(importMessengerMe, messengerIDs[0].Address, "only the Messenger handle belongs on this source")
}

func TestImportMessenger_MissingDir(t *testing.T) {
	markDaemonCLISubprocessForTest(t)

	tmp := t.TempDir()
	t.Cleanup(saveMessengerState(t))

	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-messenger",
		"--me", "test.user@facebook.messenger",
		filepath.Join(tmp, "does", "not", "exist"),
	})
	err := rootCmd.ExecuteContext(t.Context())
	require.Error(t, err, "expected error for missing dir")
	msg := err.Error()
	assert.True(t, strings.Contains(msg, "not found") || strings.Contains(msg, "no such"),
		"error should describe missing path, got %v", err)
}

func TestImportMessenger_UnreadDates(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveMessengerState(t))
	root := t.TempDir()
	dir := filepath.Join(root, "messages", "inbox", "alice_1")
	require.NoError(t, os.MkdirAll(dir, 0755))
	html := "<div>Participants: Alice, Bob</div><div>Alice</div><div>hello</div><div>Jan 06, 2025 10:00:15 am</div>"
	for _, file := range []string{"message_1.html", "message_2.html"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(html), 0600))
	}
	var stdout bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetArgs([]string{"--home", t.TempDir(), "import-messenger", "--me", "bob@facebook.messenger", root})
	require.NoError(t, rootCmd.ExecuteContext(t.Context()))
	assert.Contains(t, stdout.String(), `Unread dates:   2 messages skipped, for example "Jan 06, 2025 10:00:15 am"`)
}
