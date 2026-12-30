package cmd

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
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

	var stdout bytes.Buffer
	rootCmd.SetOut(&stdout)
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
	require.Contains(stdout.String(), "Result: added=2 with_errors=false file=export.mbox\n")
	require.NotContains(stdout.String(), "in Thunderbird:")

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

func TestImportMboxCmd_AttachmentFailureIsReported(t *testing.T) {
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

	var stdout bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{
		"--home", tmp,
		"import-mbox",
		"me@hey.com", mboxPath,
		"--source-type", "hey",
		"--no-resume",
		"--checkpoint-interval", "1",
	})

	require.EqualError(t, rootCmd.ExecuteContext(t.Context()), "import completed with 1 error")
	assert.Contains(t, stdout.String(), "Import complete (with errors).\nResult: added=0 with_errors=true file=export.mbox\n")
}

func TestImportMboxCmd_EndToEnd_ZipResumeAcrossFiles(t *testing.T) {
	t.Run("first member failure retains checkpoint", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		t.Cleanup(saveImportMboxState(t))
		prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
		t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
		tmp := t.TempDir()
		zipPath := filepath.Join(tmp, "export.zip")
		email.WriteZip(t, zipPath, map[string]string{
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
		t.Cleanup(func() { _ = st.Close() })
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
		email.WriteZip(t, zipPath, map[string]string{"a.mbox": one, "b.mbox": two})
		files, err := mboxzip.ResolveMboxExport(t.Context(), zipPath, tmp, nil)
		require.NoError(t, err)
		st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
		opts := importer.MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", NoResume: true, Export: zipPath, MoreFiles: true}
		_, err = importer.ImportMbox(t.Context(), st, files[0], opts)
		require.NoError(t, err)
		opts.MoreFiles = false
		opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return errors.New("ingest failed")
		}
		summary, err := importer.ImportMbox(t.Context(), st, files[1], opts)
		require.NoError(t, err)
		require.True(t, summary.HardErrors)
		require.NoError(t, st.Close())
		email.WriteZip(t, zipPath, map[string]string{"a.mbox": added + one, "b.mbox": two})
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

func TestImportMboxCmd_RejectsZipWithRepeatedMemberPath(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportMboxState(t))
	prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
	t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "export.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	for _, subject := range []string{"One", "Two"} {
		w, err := zw.Create("Inbox/mail.mbox")
		require.NoError(t, err)
		_, err = w.Write([]byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: " + subject + "\n\nBody\n"))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{"--home", tmp, "import-mbox", "me@example.com", zipPath, "--no-attachments"})
	require.ErrorContains(t, rootCmd.ExecuteContext(t.Context()), `more than one entry named "Inbox/mail.mbox"`)
	st, err := store.Open(filepath.Join(tmp, "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Zero(t, count, "no member imports")
}

func TestImportMboxCmd_MissingFileIsNotFound(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(tmp))
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := importMboxCmd.RunE(cmd, []string{"archive@example.com", filepath.Join(tmp, "Downlods", "All mail.mbox")})
	require.Error(err)
	assert.True(strings.HasPrefix(err.Error(), `file not found: "All mail.mbox": `), err.Error())
}

func TestImportMboxCmd_TildeZip(t *testing.T) {
	require := require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	home := t.TempDir()
	setTestHome(t, home)

	name := "takeout-20261213T100000Z-001.zip"
	require.NoError(os.Mkdir(filepath.Join(home, "Downloads"), 0o700))
	email.WriteZip(t, filepath.Join(home, "Downloads", name), map[string]string{
		"Takeout/Mail/All mail.mbox": "From a@example.com Mon Jan 1 00:00:00 2024\n" +
			"From: a@example.com\nSubject: hi\nMessage-ID: <one@example.com>\n\nbody\n",
	})

	var out bytes.Buffer
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(withStoreResolverConfig(t, lifecycleTestConfig(tmp)))
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)

	require.NoError(importMboxCmd.RunE(cmd, []string{"archive@example.com", "~/Downloads/" + name}))
	assert.Contains(t, out.String(), "added=1")
}

func TestImportMboxCmd_CancelDuringCacheRefresh(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportMboxState(t))
	tmp := t.TempDir()
	cfg := lifecycleTestConfig(tmp)
	refreshes := recordCacheRebuilds(t, cfg)
	ctx, cancel := context.WithCancel(withStoreResolverConfig(t, cfg))
	defer cancel()
	invocationFromContext(ctx).logger = slog.New(&cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "cache rebuilt", cancel: cancel})
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From alice@example.com Mon Jan 1 12:00:00 2024\nFrom: alice@example.com\nSubject: Hello\n\nHello.\n"), 0600))
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := importMboxCmd.RunE(cmd, []string{"archive@example.com", path})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Contains(t, out.String(), "Import complete.")
	require.NoError(t, err)
	assert.Equal(t, []int{1}, *refreshes)
}

func TestImportMboxCmd_DeletedInThunderbird(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportMboxState(t))
	prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
	t.Cleanup(func() { rootCmd.SetOut(prevOut); rootCmd.SetErr(prevErr); rootCmd.SetArgs(nil) })
	tmp := t.TempDir()
	path := filepath.Join(tmp, "export.zip")
	const deleted = "From a@example.com Mon Jan 1 00:00:00 2024\nX-Mozilla-Status: 0009\nX-Mozilla-Status2: 00000000\nSubject: Deleted\n\nBody\n"
	email.WriteZip(t, path, map[string]string{
		"a.mbox": deleted,
		"b.mbox": deleted,
	})
	var stdout bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(io.Discard)
	rootCmd.SetArgs([]string{"--home", tmp, "import-mbox", "me@example.com", path, "--no-attachments"})
	require.NoError(t, rootCmd.ExecuteContext(t.Context()))
	assert.Contains(t, stdout.String(), "  Deleted or moved in Thunderbird: 2 messages (not imported)\n")
}

func TestImportMboxCmd_CheckpointError(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportMboxState(t))
	path := filepath.Join(t.TempDir(), "export.mbox")
	const start = "From a@example.test Mon Jan 1 00:00:00 2024\nSubject: "
	require.NoError(t, os.WriteFile(path, []byte(start+"First\n\nGood\n"+start+"Last\n\nAlso good\n"), 0600))
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			cfg := lifecycleTestConfig(t.TempDir())
			st, err := store.Open(cfg.DatabaseDSN())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })
			require.NoError(t, st.InitSchemaContext(t.Context()))
			_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_checkpoint
				BEFORE UPDATE OF messages_processed ON sync_runs
				WHEN NEW.messages_processed > 0 AND NEW.errors_count = 0
				BEGIN SELECT RAISE(FAIL, 'checkpoint failed'); END`)
			require.NoError(t, err)
			recordCacheRebuilds(t, cfg)
			ctx, cancel := context.WithCancel(withStoreResolverConfig(t, cfg))
			defer cancel()
			if mode == "cancel" {
				invocationFromContext(ctx).logger = slog.New(&cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "failed to save checkpoint", cancel: cancel})
			}
			cmd := &cobra.Command{Use: "import-mbox"}
			cmd.SetContext(ctx)
			var out bytes.Buffer
			cmd.SetOut(&out)
			err = importMboxCmd.RunE(cmd, []string{"archive@example.test", path})
			if mode == "cancel" {
				var interrupted *mailImportInterruptedError
				require.ErrorAs(t, err, &interrupted)
				return
			}
			require.EqualError(t, err, "import completed with 1 error")
			assert.Contains(t, out.String(), "Added:          2 messages")
		})
	}
}
