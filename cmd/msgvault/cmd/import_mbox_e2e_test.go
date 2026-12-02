package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMboxCmd_EndToEnd_MboxFile(t *testing.T) {
	cfg := testConfigValue()
	cfgFile := ""
	homeDir := ""
	logger := testLoggerValue()
	verbose := false

	markDaemonCLISubprocessForTest(t)

	require := require.New(t)
	tmp := t.TempDir()

	// Save/restore global state for cmd package.
	prevCfg := cfg
	prevLogger := logger
	prevSourceType := importMboxSourceType
	prevLabel := importMboxLabels
	prevNoResume := importMboxNoResume
	prevCheckpointInterval := importMboxCheckpointInterval
	prevNoAttachments := importMboxNoAttachments
	prevCfgFile := cfgFile
	prevHomeDir := homeDir
	prevVerbose := verbose
	prevOut := rootCmd.OutOrStdout()
	prevErr := rootCmd.ErrOrStderr()
	t.Cleanup(func() {
		cfg = prevCfg
		logger = prevLogger
		importMboxSourceType = prevSourceType
		importMboxLabels = prevLabel
		importMboxNoResume = prevNoResume
		importMboxCheckpointInterval = prevCheckpointInterval
		importMboxNoAttachments = prevNoAttachments
		cfgFile = prevCfgFile
		homeDir = prevHomeDir
		verbose = prevVerbose
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	})

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()

	raw2 := email.NewMessage().
		From("Bob <bob@example.com>").
		To("Alice <alice@example.com>").
		Subject("Re: Hello").
		Date("Mon, 01 Jan 2024 13:00:00 +0000").
		Header("Message-ID", "<msg2@example.com>").
		Header("In-Reply-To", "<msg1@example.com>").
		Header("References", "<msg1@example.com>").
		Body("Reply.\n").
		Bytes()

	var mbox strings.Builder
	mbox.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mbox.Write(raw1)
	if !strings.HasSuffix(string(raw1), "\n") {
		mbox.WriteString("\n")
	}
	mbox.WriteString("From bob@example.com Mon Jan 1 13:00:00 2024\n")
	mbox.Write(raw2)
	if !strings.HasSuffix(string(raw2), "\n") {
		mbox.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mbox.String()), 0600), "write mbox")

	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-mbox",
		"me@hey.com", mboxPath,
		"--source-type", "hey",
		"--label", "hey",
		"--no-resume",
		"--checkpoint-interval", "1",
	})
	require.NoError(rootCmd.ExecuteContext(t.Context()), "import-mbox")

	st, err := store.Open(filepath.Join(tmp, "msgvault.db"))
	require.NoError(err, "open store")
	t.Cleanup(func() { _ = st.Close() })

	var (
		sourceCount     int
		messageCount    int
		attachmentCount int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'hey' AND identifier = 'me@hey.com'`).Scan(&sourceCount), "count sources")
	require.Equal(1, sourceCount, "sourceCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(2, messageCount, "messageCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachmentCount), "count attachments")
	require.Equal(1, attachmentCount, "attachmentCount")

	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments LIMIT 1`).Scan(&storagePath), "select storage_path")
	require.NotEmpty(storagePath, "storage_path empty")
	_, err = os.Stat(filepath.Join(tmp, "attachments", filepath.FromSlash(storagePath)))
	require.NoError(err, "attachment file missing")
}

func TestImportMboxCmd_AttachmentFailureIsBestEffort(t *testing.T) {
	cfg := testConfigValue()
	cfgFile := ""
	homeDir := ""
	logger := testLoggerValue()
	verbose := false

	markDaemonCLISubprocessForTest(t)

	tmp := t.TempDir()

	// Save/restore global state for cmd package.
	prevCfg := cfg
	prevLogger := logger
	prevSourceType := importMboxSourceType
	prevLabel := importMboxLabels
	prevNoResume := importMboxNoResume
	prevCheckpointInterval := importMboxCheckpointInterval
	prevNoAttachments := importMboxNoAttachments
	prevCfgFile := cfgFile
	prevHomeDir := homeDir
	prevVerbose := verbose
	prevOut := rootCmd.OutOrStdout()
	prevErr := rootCmd.ErrOrStderr()
	t.Cleanup(func() {
		cfg = prevCfg
		logger = prevLogger
		importMboxSourceType = prevSourceType
		importMboxLabels = prevLabel
		importMboxNoResume = prevNoResume
		importMboxCheckpointInterval = prevCheckpointInterval
		importMboxNoAttachments = prevNoAttachments
		cfgFile = prevCfgFile
		homeDir = prevHomeDir
		verbose = prevVerbose
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	})

	// Force attachment storage errors by making the attachments path a file.
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "attachments"), []byte("not a dir"), 0600), "write attachments sentinel")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()

	var mbox strings.Builder
	mbox.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mbox.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mbox.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(mboxPath, []byte(mbox.String()), 0600), "write mbox")

	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-mbox",
		"me@hey.com", mboxPath,
		"--source-type", "hey",
		"--no-resume",
		"--checkpoint-interval", "1",
	})

	// Attachment storage failures are best-effort: the import
	// succeeds even though the attachment file can't be written.
	require.NoError(t, rootCmd.ExecuteContext(t.Context()), "expected success")
}

func TestImportMboxCmd_ReturnsCanceledWhenContextCanceled(t *testing.T) {
	cfg := testConfigValue()
	cfgFile := ""
	homeDir := ""
	logger := testLoggerValue()
	verbose := false

	markDaemonCLISubprocessForTest(t)

	tmp := t.TempDir()

	// Save/restore global state for cmd package.
	prevCfg := cfg
	prevLogger := logger
	prevRootCtx := rootCmd.Context()
	prevSourceType := importMboxSourceType
	prevLabel := importMboxLabels
	prevNoResume := importMboxNoResume
	prevCheckpointInterval := importMboxCheckpointInterval
	prevNoAttachments := importMboxNoAttachments
	prevImportCtx := importMboxCmd.Context()
	prevCfgFile := cfgFile
	prevHomeDir := homeDir
	prevVerbose := verbose
	prevOut := rootCmd.OutOrStdout()
	prevErr := rootCmd.ErrOrStderr()
	t.Cleanup(func() {
		cfg = prevCfg
		logger = prevLogger
		rootCmd.SetContext(prevRootCtx)
		importMboxSourceType = prevSourceType
		importMboxLabels = prevLabel
		importMboxNoResume = prevNoResume
		importMboxCheckpointInterval = prevCheckpointInterval
		importMboxNoAttachments = prevNoAttachments
		importMboxCmd.SetContext(prevImportCtx)
		cfgFile = prevCfgFile
		homeDir = prevHomeDir
		verbose = prevVerbose
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	})

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		Bytes()

	var mbox strings.Builder
	mbox.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mbox.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mbox.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(mboxPath, []byte(mbox.String()), 0600), "write mbox")

	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-mbox",
		"me@hey.com", mboxPath,
		"--source-type", "hey",
		"--no-resume",
		"--checkpoint-interval", "1",
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Set the import command's context to the canceled context directly,
	// since Cobra child commands with their own context don't inherit
	// from the root's ExecuteContext.
	importMboxCmd.SetContext(ctx)

	err := rootCmd.ExecuteContext(ctx)
	require.Error(t, err, "expected error")
	require.ErrorIs(t, err, context.Canceled, "expected context.Canceled")
}

func TestImportMboxCmd_EndToEnd_ZipResumeAcrossFiles(t *testing.T) {
	t.Run("retry after first member fails", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		t.Cleanup(saveImportMboxState(t))
		prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
		t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
		tmp := t.TempDir()
		zipPath := filepath.Join(tmp, "export.zip")
		writeZipFile(t, zipPath, map[string]string{
			"a.mbox": "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n",
			"b.mbox": "From b@example.com Mon Jan 1 00:00:00 2024\nSubject: Two\n\nBody\n",
		})
		st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_first_message BEFORE INSERT ON messages WHEN NEW.subject = 'One' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		args := []string{"--home", tmp, "import-mbox", "me@example.com", zipPath, "--no-attachments"}
		rootCmd.SetArgs(args)
		require.ErrorContains(t, rootCmd.ExecuteContext(t.Context()), "import completed with")
		st, err = store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		src, err := st.GetOrCreateSource("mbox", "me@example.com")
		require.NoError(t, err)
		_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
		require.NoError(t, err)
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
		require.Zero(t, count)
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_first_message`)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		rootCmd.SetArgs(args)
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		st, err = store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })
		for _, subject := range []string{"One", "Two"} {
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = ?`, subject).Scan(&count))
			require.Equal(t, 1, count)
		}
	})
	t.Run("legacy checkpoint survives another zip", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		t.Cleanup(saveImportMboxState(t))
		prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
		t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
		tmp := t.TempDir()
		oldZip, newZip := filepath.Join(tmp, "old.zip"), filepath.Join(tmp, "new.zip")
		message := func(subject string) string {
			return "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: " + subject + "\n\nBody\n"
		}
		writeZipFile(t, oldZip, map[string]string{"a.mbox": message("Old one"), "b.mbox": message("Old two")})
		writeZipFile(t, newZip, map[string]string{"a.mbox": message("New one"), "b.mbox": message("New two")})
		files, err := mboxzip.ResolveMboxExport(oldZip, tmp, nil)
		require.NoError(t, err)
		st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
		src, err := st.GetOrCreateSource("mbox", "me@example.com")
		require.NoError(t, err)
		id, err := st.StartSync(src.ID, "import-mbox")
		require.NoError(t, err)
		require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"offset":42,"seq":1}`, files[1])}))
		require.NoError(t, st.FailSync(id, "worker stopped"))
		require.NoError(t, st.Close())
		var output bytes.Buffer
		rootCmd.SetOut(&output)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs([]string{"--home", tmp, "import-mbox", "me@example.com", newZip, "--no-attachments"})
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		require.Contains(t, output.String(), "earlier ZIP import is still unfinished")
		st, err = store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
		require.NoError(t, err)
		require.Contains(t, active.CursorBefore.String, files[1])
		require.NoError(t, st.Close())
		rootCmd.SetArgs([]string{"--home", tmp, "import-mbox", "me@example.com", oldZip, "--no-attachments"})
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		st, err = store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })
		_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
		require.ErrorIs(t, err, store.ErrSyncRunNotFound)
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
		require.Equal(t, 4, count)
	})
	t.Run("replaced zip reimports earlier file", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		t.Cleanup(saveImportMboxState(t))
		prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
		t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
		tmp := t.TempDir()
		zipPath := filepath.Join(tmp, "export.zip")
		one := "From alice@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <one@example.com>\nSubject: One\n\nOne\n"
		two := "From bob@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <two@example.com>\nSubject: Two\n\nTwo\n"
		added := "From carol@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <new@example.com>\nSubject: New\n\nNew\n"
		writeZipFile(t, zipPath, map[string]string{"a.mbox": one, "b.mbox": two})
		files, err := mboxzip.ResolveMboxExport(zipPath, tmp, nil)
		require.NoError(t, err)
		st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
		opts := importer.MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", NoResume: true}
		_, err = importer.ImportMbox(t.Context(), st, files[0], opts)
		require.NoError(t, err)
		opts.Export = zipPath
		opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return errors.New("ingest failed")
		}
		summary, err := importer.ImportMbox(t.Context(), st, files[1], opts)
		require.NoError(t, err)
		require.True(t, summary.HardErrors)
		require.NoError(t, st.Close())
		writeZipFile(t, zipPath, map[string]string{"a.mbox": added + one, "b.mbox": two})
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs([]string{"--home", tmp, "import-mbox", "me@example.com", zipPath, "--source-type", "mbox", "--no-attachments"})
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		st, err = store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })
		for _, subject := range []string{"New", "One", "Two"} {
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = ?`, subject).Scan(&count))
			assert.Equal(t, 1, count, "subject %q", subject)
		}
	})
	t.Run("completed run reimports earlier file", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		t.Cleanup(saveImportMboxState(t))
		prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
		t.Cleanup(func() {
			rootCmd.SetOut(prevOut)
			rootCmd.SetErr(prevErr)
			rootCmd.SetArgs(nil)
		})

		tmp := t.TempDir()
		zipPath := filepath.Join(tmp, "export.zip")
		writeZipFile(t, zipPath, map[string]string{
			"a.mbox": "From alice@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <one@example.com>\nSubject: One\n\nOne\n",
			"b.mbox": "From bob@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <two@example.com>\nSubject: Two\n\nTwo\n",
		})
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		args := []string{"--home", tmp, "import-mbox", "me@example.com", zipPath, "--source-type", "mbox", "--no-attachments"}
		rootCmd.SetArgs(args)
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))

		rootCmd.SetArgs(append(args, "--label", "later"))
		require.NoError(t, rootCmd.ExecuteContext(t.Context()))
		st, err := store.Open(filepath.Join(tmp, "msgvault.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels WHERE message_id = (SELECT id FROM messages WHERE subject = 'One')`).Scan(&count))
		assert.Equal(t, 1, count)
	})
}

func saveImportMboxState(t *testing.T) func() {
	t.Helper()
	prevSourceType := importMboxSourceType
	prevLabels := importMboxLabels
	prevNoResume := importMboxNoResume
	prevCheckpointInterval := importMboxCheckpointInterval
	prevNoAttachments := importMboxNoAttachments
	prevNoDefaultIdentity := noDefaultIdentityImportMbox
	return func() {
		importMboxSourceType = prevSourceType
		importMboxLabels = prevLabels
		importMboxNoResume = prevNoResume
		importMboxCheckpointInterval = prevCheckpointInterval
		importMboxNoAttachments = prevNoAttachments
		noDefaultIdentityImportMbox = prevNoDefaultIdentity
	}
}

// An interrupted mbox import still confirms the source's own identifier,
// then runs the deferred legacy identity migration, then prints its summary.
// If either step ran on the cancelled context, the migration would fail and
// the command would return before the summary, and the source would be left
// without its own identifier.
func TestImportMboxCmd_InterruptedConfirmsIdentityRunsMigrationAndPrintsSummary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	t.Cleanup(saveImportMboxState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	importMboxSourceType = "mbox"
	importMboxLabels = nil
	importMboxNoResume = true
	importMboxCheckpointInterval = 1
	importMboxNoAttachments = true
	noDefaultIdentityImportMbox = false

	message := func(id, date string) []byte {
		return email.NewMessage().
			From("Alice <alice@example.com>").
			To("Bob <bob@example.com>").
			Subject("Message "+id).
			Date(date).
			Header("Message-ID", "<"+id+"@example.com>").
			Body("Hello.\n").
			Bytes()
	}
	// The second message's Date header is implausible, so the importer logs
	// a warning while ingesting it. That warning stands in for an interrupt
	// arriving after the first message committed.
	var mbox strings.Builder
	for _, raw := range [][]byte{
		message("first", "Mon, 01 Jan 2024 12:00:00 +0000"),
		message("second", "Sat, 01 Jan 2124 12:00:00 +0000"),
		message("third", "Mon, 01 Jan 2024 14:00:00 +0000"),
	} {
		mbox.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
		mbox.Write(raw)
		if !strings.HasSuffix(string(raw), "\n") {
			mbox.WriteString("\n")
		}
	}
	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mbox.String()), 0600), "write mbox")

	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	handler := &cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "ignored implausible email Date header", cancel: cancel}
	invocationFromContext(testCtx).logger = slog.New(handler)
	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(ctx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err := importMboxCmd.RunE(cmd, []string{"archive@example.com", mboxPath})
	require.ErrorIs(ctx.Err(), context.Canceled, "the import must be interrupted")
	assert.Contains(stdout.String(), "Import interrupted. Run again to resume.", "stdout")
	require.ErrorIs(err, context.Canceled, "import-mbox")

	st, err := store.Open(testCfg.DatabaseDSN())
	require.NoError(err, "open store after import")
	t.Cleanup(func() { _ = st.Close() })
	src, err := st.GetSourceByIdentifier(t.Context(), "archive@example.com")
	require.NoError(err, "get mbox source")
	require.NotNil(src, "mbox source")
	var committed int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND subject = ?`), src.ID, "Message first").Scan(&committed), "count committed messages")
	require.Equal(1, committed, "the first message commits before the interrupt")

	identities, err := st.ListAccountIdentities(src.ID)
	require.NoError(err, "ListAccountIdentities mbox")
	addresses := make([]string, 0, len(identities))
	for _, identity := range identities {
		addresses = append(addresses, identity.Address)
	}
	assert.ElementsMatch([]string{"archive@example.com", "legacy@example.com"}, addresses,
		"the source keeps its own identifier and gains the migrated legacy address")
}
