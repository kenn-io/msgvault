package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
	pstPath, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
	require.NoError(err, "pst fixture path")
	importPstSourceType = "pst"
	importPstNoResume = true
	importPstCheckpointInterval = 200
	importPstNoAttachments = true

	// The importer logs this as it reaches the first folder, after the
	// source exists, so the import stops as an interrupt would.
	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	handler := &cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "processing folder", cancel: cancel}
	invocationFromContext(testCtx).logger = slog.New(handler)
	var stdout bytes.Buffer
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	err = importPstCmd.RunE(cmd, []string{"archive@example.com", pstPath})
	require.ErrorIs(ctx.Err(), context.Canceled, "the import must be interrupted")
	assert.Contains(stdout.String(), "Import interrupted. Run again to resume.", "stdout")
	require.ErrorIs(err, context.Canceled, "import-pst")

	st, err = store.Open(testCfg.DatabaseDSN())
	require.NoError(err, "open store after import")
	t.Cleanup(func() { _ = st.Close() })
	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	require.NoError(err, "ListAccountIdentities gmail")
	require.Len(emailIDs, 1, "the post-import migration must run for the interrupted import")
	assert.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")
}

func TestImportPstPrintsErrors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ledgerFailure bool
	}{
		{"ledger failure", true},
		{"unresolved attachment", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markDaemonCLISubprocessForTest(t)
			t.Cleanup(saveImportPstState(t))
			testCfg := lifecycleTestConfig(t.TempDir())
			testCtx := withStoreResolverConfig(t, testCfg)
			st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
			path, err := filepath.Abs("../../../internal/pst/testdata/support.pst")
			require.NoError(t, err)
			source, err := st.GetOrCreateSource("pst", "archive@example.test")
			require.NoError(t, err)
			syncID, err := st.StartSync(source.ID, "import-pst")
			require.NoError(t, err)
			const archiveID = "e892af7026d8" // support.pst's header fingerprint
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			scope := fmt.Sprintf("%s-%x", archiveID, sha256.Sum256(data))
			item := store.SyncRunItem{SyncRunID: syncID, SourceMessageID: "pst-folder-" + scope + "-ROOT_FOLDER", Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_subfolders_unreadable", ErrorMessage: "previous failure"}
			if !tc.ledgerFailure {
				file, err := pstreader.Open(path)
				require.NoError(t, err)
				var key, skippedFolder string
				err = file.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
					if key != "" {
						return nil
					}
					iter, err := folder.GetMessageIterator()
					if err != nil {
						return nil //nolint:nilerr // Empty folders have no message iterator.
					}
					for iter.Next() {
						msg := iter.Value()
						message := pstreader.ExtractMessage(msg, entry.Path)
						if message == nil {
							continue
						}
						attachments, _, err := pstreader.ReadAttachments(msg, 128<<20)
						if err != nil {
							return err
						}
						if len(attachments) > 0 {
							key = fmt.Sprintf("pst-%s-%s#%d", scope, message.EntryID, attachments[0].Index)
							skippedFolder = folder.Name
							break
						}
					}
					return iter.Err()
				}, nil)
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.NotEmpty(t, key)
				item.SourceMessageID = key
				item.ErrorKind = "pst_attachment_omitted"
				item.ErrorMessage = "Attachment report.pdf was left out"
				importPstSkipFolders = []string{skippedFolder}
			}
			require.NoError(t, st.RecordSyncRunItemContext(t.Context(), item))
			require.NoError(t, st.FailSync(syncID, "interrupted"))
			if tc.ledgerFailure {
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_pst_resolution BEFORE INSERT ON sync_run_items WHEN NEW.status = 'resolved' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
				require.NoError(t, err)
			}
			require.NoError(t, st.Close())
			importPstSourceType, importPstNoResume, importPstCheckpointInterval = "pst", true, 200
			var stdout bytes.Buffer
			cmd := &cobra.Command{Use: "import-pst"}
			cmd.SetContext(testCtx)
			cmd.SetOut(&stdout)
			cmd.SetErr(io.Discard)
			err = importPstCmd.RunE(cmd, []string{"archive@example.test", path})
			if tc.ledgerFailure {
				require.ErrorContains(t, err, "ledger unavailable")
				assert.Contains(t, stdout.String(), "Import complete (with errors).")
			} else {
				require.NoError(t, err)
				assert.Contains(t, stdout.String(), "Import complete (with errors).")
				assert.Contains(t, stdout.String(), "Not imported:")
				assert.Contains(t, stdout.String(), "Attachment report.pdf was left out")
			}
		})
	}
}
