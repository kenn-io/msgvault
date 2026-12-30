package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// skippedPstFolders names the folders of support.pst that hold messages. Tests
// of the steps around an import skip them.
var skippedPstFolders = []string{"Drafts", "Sent Messages"}

func saveImportPstState(t *testing.T) func() {
	t.Helper()
	prevSourceType := importPstSourceType
	prevSkipFolders := importPstSkipFolders
	prevNoResume := importPstNoResume
	prevCheckpointInterval := importPstCheckpointInterval
	prevNoAttachments := importPstNoAttachments
	return func() {
		importPstSourceType = prevSourceType
		importPstSkipFolders = prevSkipFolders
		importPstNoResume = prevNoResume
		importPstCheckpointInterval = prevCheckpointInterval
		importPstNoAttachments = prevNoAttachments
	}
}

func TestImportPstRunsPostSourceMigrationForEligibleSourceTypes(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	markDaemonCLISubprocessForTest(t)

	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())

	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(
		err, "create eligible email source")

	require.NoError(
		st.Close(), "close seed store")

	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	require.NoError(
		err, "pst fixture path")

	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true
	importPstSkipFolders = skippedPstFolders

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	require.NoError(
		err, "import-pst")

	assert.Contains(stdout.String(), "Import complete.", "stdout")

	st, err = store.Open(testCfg.DatabaseDSN())
	require.NoError(
		err, "open store after import")

	t.Cleanup(func() { _ = st.Close() })

	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	require.NoError(
		err, "ListAccountIdentities gmail")

	require.Len(emailIDs, 1, "post-source migration should run for eligible email sources")
	assert.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")

	pstSources, err := st.GetSourcesByIdentifier("archive@example.com")
	require.NoError(
		err, "get imported source")

	require.Len(pstSources, 1, "imported source")
	assert.Equal("pst", pstSources[0].SourceType, "imported source type")
	pstIDs, err := st.ListAccountIdentities(pstSources[0].ID)
	require.NoError(
		err, "ListAccountIdentities imported source")

	require.Len(pstIDs, 2, "eligible imported source should keep default and migrated identities")
	assert.Equal("archive@example.com", pstIDs[0].Address, "default identity")
	assert.Equal("account-identifier", pstIDs[0].SourceSignal, "default identity signal")
	assert.Equal("legacy@example.com", pstIDs[1].Address, "migrated identity")
}

func TestRunPstPostImportMigrationsConfirmsDefaultIdentityBeforeHardErrorMigration(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	tmp := t.TempDir()
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	_ = testCtx

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())

	src, err := st.GetOrCreateSource("mbox", "archive@example.com")
	require.NoError(
		err, "create source")

	err = runPstPostImportMigrations(t.Context(), io.Discard, st, &importer.PstImportSummary{
		SourceID:   src.ID,
		HardErrors: true,
	}, "mbox", "archive@example.com", invocationFromContext(testCtx))
	require.NoError(
		err, "post-import migrations")

	ids, err := st.ListAccountIdentities(src.ID)
	require.NoError(
		err, "ListAccountIdentities")

	require.Len(ids, 2, "hard-error migration should not suppress the source identifier")
	assert.Equal("archive@example.com", ids[0].Address, "default identity")
	assert.Equal("account-identifier", ids[0].SourceSignal, "default identity signal")
	assert.Equal("legacy@example.com", ids[1].Address, "migrated identity")
}

// cancelOnLogMessageHandler cancels once when a record with the given message
// is logged.
type cancelOnLogMessageHandler struct {
	slog.Handler

	message string
	cancel  context.CancelFunc
	once    sync.Once
}

func (*cancelOnLogMessageHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *cancelOnLogMessageHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == h.message {
		h.once.Do(h.cancel)
	}
	return nil
}

// An interrupted PST import still runs the post-import identity migration and
// prints its summary. If the migration ran on the cancelled context, it would
// fail, and the command would return that error without printing the summary
// or migrating the legacy identity.
func TestImportPstInterruptedRunsMigrationAndPrintsSummary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err, "create eligible email source")
	require.NoError(st.Close(), "close seed store")
	pstPath := pstWithUnreadableFolder(t, tmp)
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true
	importPstSkipFolders = []string{"Drafts"}

	// Interrupt after the importer records the omission so cancellation takes precedence.
	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	handler := &cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "message iterator error", cancel: cancel}
	invocationFromContext(testCtx).logger = slog.New(handler)
	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	require.ErrorIs(ctx.Err(), context.Canceled, "the import must be interrupted")
	assert.Contains(stdout.String(), "Import interrupted. Run again to resume.", "stdout")
	assert.Contains(stdout.String(), "Sent Messages: couldn't read the folder's messages")
	require.ErrorAs(err, new(*mailImportInterruptedError))

	st, err = store.Open(testCfg.DatabaseDSN())
	require.NoError(err, "open store after import")
	t.Cleanup(func() { _ = st.Close() })
	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	require.NoError(err, "ListAccountIdentities gmail")
	require.Len(emailIDs, 1, "the post-import migration must run for the interrupted import")
	assert.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")
}

func pstWithUnreadableFolder(t *testing.T, tmp string) string {
	t.Helper()
	data, err := os.ReadFile("../../../internal/pst/testdata/support.pst")
	require.NoError(t, err)
	// Damage the Sent Messages table without breaking the rest of the archive.
	for i := range 64 {
		data[467786+i] ^= 0x5a
	}
	path := filepath.Join(tmp, "damaged.pst")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestImportPstReturnsErrorForUnreadableFolderAndLaterOmission(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportPstState(t))
	tmp := t.TempDir()
	path := pstWithUnreadableFolder(t, tmp)

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cfg := lifecycleTestConfig(tmp)
	testutil.WriteSQLiteTestArchive(t, cfg.DatabaseDSN())
	cmd.SetContext(withStoreResolverConfig(t, cfg))
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	args := []string{"archive@example.com", path}
	importPstSkipFolders = []string{"Drafts"}
	require.ErrorContains(t, importPstCmd.RunE(cmd, args), "import completed with errors")
	assert.Contains(t, stdout.String(), "Import complete (with errors).")
	assert.Contains(t, stdout.String(), "Sent Messages: couldn't read the folder's messages")

	// Skipping the folder avoids new errors but leaves the earlier omission unresolved.
	stdout.Reset()
	importPstSkipFolders = skippedPstFolders
	require.ErrorContains(t, importPstCmd.RunE(cmd, args), "import completed with errors")
	assert.Contains(t, stdout.String(), "Errors:         0")
	assert.Contains(t, stdout.String(), "Sent Messages: couldn't read the folder's messages")
}

func TestImportPstFailurePrintsWhatWasNotImported(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCtx := withStoreResolverConfig(t, testCfg)
	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	// The disk fills: one message can't be saved, and neither its omission nor the failed run can be recorded.
	for _, trigger := range []string{
		`CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_failed_run BEFORE UPDATE ON sync_runs WHEN NEW.status = 'failed' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
	} {
		_, err := st.DB().ExecContext(t.Context(), trigger)
		require.NoError(err)
	}
	require.NoError(st.Close(), "close seed store")
	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	require.NoError(err, "pst fixture path")
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true
	importPstSkipFolders = []string{"Drafts"}

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	require.Error(err)
	assert.Contains(stdout.String(), "Import failed.")
	assert.Contains(stdout.String(), `support.pst › "test" in Sent Messages: couldn't save the message`)
	assert.Contains(stdout.String(), "import the PST again with --no-resume and no --skip-folder")
}

func TestImportPstMigrationFailurePrintsWhatWasNotImported(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	tmp := t.TempDir()
	t.Cleanup(saveImportPstState(t))
	testCfg := lifecycleTestConfig(tmp)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	_, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err, "create eligible email source")
	// One message can't be saved or recorded, and the identity migration fails after the import.
	for _, trigger := range []string{
		`CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_identity BEFORE INSERT ON account_identities WHEN NEW.address = 'legacy@example.com' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
	} {
		_, err := st.DB().ExecContext(t.Context(), trigger)
		require.NoError(err)
	}
	require.NoError(st.Close(), "close seed store")
	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	require.NoError(err, "pst fixture path")
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true
	importPstSkipFolders = []string{"Drafts"}

	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	require.ErrorContains(err, "post-source-create migrations")
	assert.Contains(stdout.String(), `support.pst › "test" in Sent Messages: couldn't save the message`)
	assert.Contains(stdout.String(), "import the PST again with --no-resume and no --skip-folder")
}

func TestPrintPstSummary(t *testing.T) {
	const (
		restart     = "import the PST again with --no-resume and no --skip-folder"
		attachments = "Leave out --no-attachments"
		images      = "Turn on [sync] archive_remote_images"
		complete    = "Import complete."
		partial     = "Import complete (with errors)."
	)
	for _, tc := range []struct {
		name                    string
		summary                 importer.PstImportSummary
		cancelled               bool
		header                  string
		withErrors              bool
		restart, storage, image bool
	}{
		{name: "nothing left out", summary: importer.PstImportSummary{MessagesAdded: 2}, header: complete},
		{name: "counted error only", summary: importer.PstImportSummary{MessagesAdded: 2, Errors: 1}, header: partial, withErrors: true},
		{name: "hard errors only", summary: importer.PstImportSummary{MessagesAdded: 2, HardErrors: true}, header: partial, withErrors: true},
		{name: "message left out", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}}, header: partial, withErrors: true, restart: true},
		{name: "attachments missing", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsAttachments: true}, header: partial, withErrors: true, restart: true, storage: true},
		{name: "images missing", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsImages: true}, header: partial, withErrors: true, restart: true, storage: true, image: true},
		{name: "interrupted", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsImages: true}, cancelled: true, header: "Import interrupted. Run again to resume.", withErrors: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			printPstSummary(tc.cancelled, &out, "a.pst", &tc.summary, false)
			lines := strings.Split(out.String(), "\n")
			assert.Equal(t, tc.header, lines[0], "header")
			assert.Equal(t, fmt.Sprintf("Result: added=2 with_errors=%t file=a.pst", tc.withErrors), lines[1], "Result line")
			assert.Equal(t, tc.restart, bytes.Contains(out.Bytes(), []byte(restart)), "restart steps")
			assert.Equal(t, tc.storage, bytes.Contains(out.Bytes(), []byte(attachments)), "attachment storage")
			assert.Equal(t, tc.image, bytes.Contains(out.Bytes(), []byte(images)), "image archiving")
		})
	}
}

func TestImportPstMissingFileIsNotFound(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	markDaemonCLISubprocessForTest(t)
	home := t.TempDir()
	setTestHome(t, home)
	cmd := &cobra.Command{Use: "import-pst"}
	cfg := lifecycleTestConfig(t.TempDir())
	testutil.WriteSQLiteTestArchive(t, cfg.DatabaseDSN())
	cmd.SetContext(withStoreResolverConfig(t, cfg))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := importPstCmd.RunE(cmd, []string{"archive@example.com", "~/Downlods/Outlook.pst"})
	require.Error(err)
	assert.True(strings.HasPrefix(err.Error(), `file not found: "Outlook.pst": `), err.Error())
	assert.Contains(err.Error(), filepath.Join(home, "Downlods", "Outlook.pst"))
}

type cancelOnPstSummary struct {
	cancel context.CancelFunc
}

func (w cancelOnPstSummary) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("Import complete")) {
		w.cancel()
	}
	return len(p), nil
}

func TestImportPstCancelDuringSummary(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Cleanup(saveImportPstState(t))
	importPstSkipFolders = skippedPstFolders
	cfg := lifecycleTestConfig(t.TempDir())
	testutil.WriteSQLiteTestArchive(t, cfg.DatabaseDSN())
	ctx, cancel := context.WithCancel(withStoreResolverConfig(t, cfg))
	defer cancel()
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	cmd.SetOut(cancelOnPstSummary{cancel})
	cmd.SetErr(io.Discard)
	err := importPstCmd.RunE(cmd, []string{"archive@example.com", "../../../internal/pst/testdata/support.pst"})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, err)
}
