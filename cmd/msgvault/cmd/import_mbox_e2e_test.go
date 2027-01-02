package cmd

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMboxCmd_EndToEnd_MboxFile(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	// Match the daemon's resolved working directory, including macOS's /var link.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(err)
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

	sched := scheduler.New(nil)
	t.Cleanup(func() { <-sched.Stop().Done() })
	projected := make(chan struct{}, 1)
	require.NoError(sched.AddJob(scheduler.Job{Name: activityProjectionJob, Run: func(context.Context) error {
		projected <- struct{}{}
		return nil
	}}))
	f.adapter.embeddingsScheduler = sched

	stdout, stderr, err := f.runIn(t.Context(), tmp, "import-mbox", "--source-type=hey", "--label=hey", "--no-resume", "--checkpoint-interval=1", "me@hey.com", "export.mbox")
	require.NoError(err, stderr)
	require.Contains(stdout, "Result: added=2 with_errors=false file=export.mbox\n")
	require.Contains(stdout, "  Imported:           "+mboxPath+"\n")
	require.NotContains(stdout, "in Thunderbird:")
	<-projected // The import queues the timeline update.

	f.source(t, "hey", "me@hey.com")
	require.Equal(2, f.count(t, "messages"))
	require.Equal(1, f.count(t, "attachments"))
	var storagePath string
	require.NoError(f.store.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments LIMIT 1`).Scan(&storagePath), "select storage_path")
	require.NotEmpty(storagePath, "storage_path empty")
	require.FileExists(filepath.Join(f.cfg.AttachmentsDir(), filepath.FromSlash(storagePath)))
}

func TestImportMboxCmd_AttachmentFailureIsReported(t *testing.T) {
	f := newDaemonImportFixture(t)
	// Force attachment storage errors by making the attachments path a file.
	require.NoError(t, os.WriteFile(f.cfg.AttachmentsDir(), []byte("not a dir"), 0600))
	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()
	path := writeMbox(t, raw)
	stdout, _, err := f.run(t.Context(), "import-mbox", "--source-type=hey", "--no-resume", "--checkpoint-interval=1", "me@hey.com", path)
	require.EqualError(t, err, "import completed with 1 error")
	assert.Contains(t, stdout, "Import complete (with errors).\nResult: added=0 with_errors=true file=export.mbox\n")
}

func writeMbox(t *testing.T, messages ...[]byte) string {
	t.Helper()
	var mbox strings.Builder
	for _, raw := range messages {
		mbox.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
		mbox.Write(raw)
		if !strings.HasSuffix(string(raw), "\n") {
			mbox.WriteString("\n")
		}
	}
	path := filepath.Join(t.TempDir(), "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte(mbox.String()), 0600), "write mbox")
	return path
}

func TestImportMboxCmd_EndToEnd_ZipResumeAcrossFiles(t *testing.T) {
	t.Run("first member failure retains checkpoint", func(t *testing.T) {
		testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject a write failure")
		f := newDaemonImportFixture(t)
		zipPath := filepath.Join(t.TempDir(), "export.zip")
		email.WriteZip(t, zipPath, map[string]string{
			"a.mbox": "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n",
			"b.mbox": "From b@example.com Mon Jan 1 00:00:00 2024\nSubject: Two\n\nBody\n",
		})
		_, err := f.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_first_message BEFORE INSERT ON messages WHEN NEW.subject = 'One' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
		require.NoError(t, err)
		_, _, err = f.run(t.Context(), "import-mbox", "--no-attachments", "me@example.com", zipPath)
		require.ErrorContains(t, err, "import completed with")
		_, err = f.store.GetLatestCheckpointedSyncByType(t.Context(), f.source(t, "mbox", "me@example.com").ID, "import-mbox")
		require.NoError(t, err)
		require.Zero(t, f.count(t, "messages"))
	})
	t.Run("replaced zip reimports earlier file", func(t *testing.T) {
		f := newDaemonImportFixture(t)
		zipPath := filepath.Join(t.TempDir(), "export.zip")
		one := "From alice@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <one@example.com>\nSubject: One\n\nOne\n"
		two := "From bob@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <two@example.com>\nSubject: Two\n\nTwo\n"
		added := "From carol@example.com Mon Jan 1 00:00:00 2024\nMessage-ID: <new@example.com>\nSubject: New\n\nNew\n"
		email.WriteZip(t, zipPath, map[string]string{"a.mbox": one, "b.mbox": two})
		files, err := mboxzip.ResolveMboxExport(t.Context(), zipPath, f.cfg.Data.DataDir, nil)
		require.NoError(t, err)
		opts := importer.MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", NoResume: true, Export: zipPath, MoreFiles: true}
		_, err = importer.ImportMbox(t.Context(), f.store, files[0], opts)
		require.NoError(t, err)
		opts.MoreFiles = false
		opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return errors.New("ingest failed")
		}
		summary, err := importer.ImportMbox(t.Context(), f.store, files[1], opts)
		require.NoError(t, err)
		require.True(t, summary.HardErrors)
		email.WriteZip(t, zipPath, map[string]string{"a.mbox": added + one, "b.mbox": two})
		_, stderr, err := f.run(t.Context(), "import-mbox", "--no-attachments", "me@example.com", zipPath)
		require.NoError(t, err, stderr)
		for _, subject := range []string{"New", "One", "Two"} {
			assert.Equal(t, 1, f.count(t, "messages WHERE subject = '"+subject+"'"), "subject %q", subject)
		}
	})
}

// interruptedMbox holds three messages. The importer warns about the second
// one's date after the first has committed.
func interruptedMbox(t *testing.T) string {
	t.Helper()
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
	return writeMbox(t, message("first", "Mon, 01 Jan 2024 12:00:00 +0000"),
		message("second", "Sat, 01 Jan 2124 12:00:00 +0000"), message("third", "Mon, 01 Jan 2024 14:00:00 +0000"))
}

const implausibleDateWarning = "ignored implausible email Date header"

// An interrupted mbox import still confirms the source's own identifier,
// then runs the deferred legacy identity migration, then prints its summary.
// If either step ran on the canceled context, the migration would fail and
// the command would return before the summary, and the source would be left
// without its own identifier.
func TestImportMboxCmd_InterruptedConfirmsIdentityRunsMigrationAndPrintsSummary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	path := interruptedMbox(t)
	stdout, _, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return strings.Contains(data, implausibleDateWarning)
	}, "import-mbox", "--checkpoint-interval=1", "--no-attachments", "archive@example.com", path)
	require.True(canceled, "the import must be interrupted")
	assert.Contains(stdout, "Import interrupted. Run again to resume.\nResult: added=")
	require.ErrorIs(err, context.Canceled)
	require.True(importer.OnlyErrorsOf(err, context.Canceled))
	require.Equal(1, f.count(t, "messages WHERE subject = 'Message first'"), "the first message commits before the interrupt")

	identities, err := f.store.ListAccountIdentities(f.source(t, "mbox", "archive@example.com").ID)
	require.NoError(err)
	addresses := make([]string, 0, len(identities))
	for _, identity := range identities {
		addresses = append(addresses, identity.Address)
	}
	assert.ElementsMatch([]string{"archive@example.com", "legacy@example.com"}, addresses,
		"the source keeps its own identifier and gains the migrated legacy address")

	stdout, stderr, err := f.run(t.Context(), "import-mbox", "--no-attachments", "archive@example.com", path)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Import complete.")
	assert.Equal(3, f.count(t, "messages"))
}

// stoppingImportDaemon holds the import after a chosen report until the caller's
// stop request arrives.
type stoppingImportDaemon struct {
	*storeAPIAdapter

	hold string
}

func (d *stoppingImportDaemon) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	return d.storeAPIAdapter.RunCLICommand(ctx, req, func(event api.CLIRunEvent) error {
		if err := emit(event); err != nil {
			return err
		}
		if strings.Contains(event.Data, d.hold) {
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
				return errors.New("the stop request never reached the import")
			}
		}
		return nil
	})
}

type cancelOnOutput struct {
	bytes.Buffer

	text   string
	cancel context.CancelFunc
}

func (w *cancelOnOutput) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if strings.Contains(w.String(), w.text) {
		w.cancel()
	}
	return n, err //nolint:wrapcheck // bytes.Buffer never fails.
}

// Ctrl-C in the command asks the daemon to stop the import, waits for its
// checkpoint and summary, and exits as interrupted.
func TestImportMboxCommandStopsDaemonImportAndPrintsItsSummary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: f.cfg, Store: &stoppingImportDaemon{storeAPIAdapter: f.adapter, hold: implausibleDateWarning}, Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, f.cfg.Data.DataDir, server)
	ctx, cancel := context.WithCancel(withStoreResolverConfig(t, f.cfg))
	defer cancel()
	command := newImportMboxCmd(forwardImport)
	var stdout bytes.Buffer
	command.SetContext(ctx)
	command.SetOut(&stdout)
	command.SetErr(&cancelOnOutput{text: implausibleDateWarning, cancel: cancel})
	command.SetArgs([]string{"--checkpoint-interval=1", "--no-attachments", "archive@example.com", interruptedMbox(t)})
	require.ErrorAs(command.Execute(), new(*mailImportInterruptedError))
	assert.Equal(1, strings.Count(stdout.String(), "Import interrupted. Run again to resume."))
	assert.Contains(stdout.String(), "  Added:          ")
	assert.Positive(f.count(t, "messages"))
}

func TestImportMboxCmd_RejectsZipWithRepeatedMemberPath(t *testing.T) {
	f := newDaemonImportFixture(t)
	zipPath := filepath.Join(t.TempDir(), "export.zip")
	file, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(file)
	for _, subject := range []string{"One", "Two"} {
		w, err := zw.Create("Inbox/mail.mbox")
		require.NoError(t, err)
		_, err = w.Write([]byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: " + subject + "\n\nBody\n"))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, file.Close())
	_, _, err = f.run(t.Context(), "import-mbox", "--no-attachments", "me@example.com", zipPath)
	require.ErrorContains(t, err, `more than one entry named "Inbox/mail.mbox"`)
	assert.Zero(t, f.count(t, "messages"), "no member imports")
}

func TestImportMboxCmd_MissingFileIsNotFound(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.runIn(t.Context(), t.TempDir(), "import-mbox", "archive@example.com", filepath.Join("Downlods", "All mail.mbox"))
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), `file not found: "All mail.mbox": `), err.Error())
}

func TestImportMboxCmd_TildeZip(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	home := t.TempDir()
	setTestHome(t, home)
	name := "takeout-20261213T100000Z-001.zip"
	require.NoError(os.Mkdir(filepath.Join(home, "Downloads"), 0o700))
	email.WriteZip(t, filepath.Join(home, "Downloads", name), map[string]string{
		"Takeout/Mail/All mail.mbox": "From a@example.com Mon Jan 1 00:00:00 2024\n" +
			"From: a@example.com\nSubject: hi\nMessage-ID: <one@example.com>\n\nbody\n",
	})
	stdout, stderr, err := f.runIn(t.Context(), t.TempDir(), "import-mbox", "archive@example.com", "~/Downloads/"+name)
	require.NoError(err, stderr)
	assert.Contains(t, stdout, "added=1")
}

func TestImportMboxCmd_CancelDuringCacheRefresh(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL archives have no analytics cache")
	f := newDaemonImportFixture(t)
	path := writeMbox(t, []byte("From: alice@example.com\nSubject: Hello\n\nHello.\n"))
	stdout, stderr, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return strings.Contains(data, "Building analytics cache...")
	}, "import-mbox", "archive@example.com", path)
	require.True(t, canceled)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Import complete.")
	f.assertBuilds(t, 1)
}

func TestImportMboxCmd_DeletedInThunderbird(t *testing.T) {
	f := newDaemonImportFixture(t)
	path := filepath.Join(t.TempDir(), "export.zip")
	const deleted = "From a@example.com Mon Jan 1 00:00:00 2024\nX-Mozilla-Status: 0009\nX-Mozilla-Status2: 00000000\nSubject: Deleted\n\nBody\n"
	email.WriteZip(t, path, map[string]string{"a.mbox": deleted, "b.mbox": deleted})
	stdout, stderr, err := f.run(t.Context(), "import-mbox", "--no-attachments", "me@example.com", path)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "  Deleted or moved in Thunderbird: 2 messages (not imported)\n")
}

func TestImportMboxCmd_CheckpointError(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject a checkpoint failure")
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newDaemonImportFixture(t)
			_, err := f.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_checkpoint
				BEFORE UPDATE OF messages_processed ON sync_runs
				WHEN NEW.messages_processed > 0 AND NEW.errors_count = 0
				BEGIN SELECT RAISE(FAIL, 'checkpoint failed'); END`)
			require.NoError(t, err)
			path := writeMbox(t, []byte("Subject: First\n\nGood\n"), []byte("Subject: Last\n\nAlso good\n"))
			stdout, _, _, err := f.runCanceled(t, func(_, data string) bool {
				return mode == "cancel" && strings.Contains(data, "failed to save checkpoint")
			}, "import-mbox", "archive@example.test", path)
			if mode == "cancel" {
				require.True(t, importer.OnlyErrorsOf(err, context.Canceled), "%v", err)
				return
			}
			require.EqualError(t, err, "import completed with 1 error")
			assert.Contains(t, stdout, "Added:          2 messages")
		})
	}
}
