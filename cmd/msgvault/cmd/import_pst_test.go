package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/testutil"
)

const samplePST = "../../../internal/pst/testdata/sample.pst"

func TestImportPstRunsPostSourceMigrationForEligibleSourceTypes(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	emailSource, err := f.store.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err)
	stdout, stderr, err := f.run(t.Context(), "import-pst", "--no-attachments", "archive@example.com", samplePST)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Import complete.")
	assert.Contains(stdout, "  File:           "+samplePST+"\n", "the caller's own spelling is reported")

	emailIDs, err := f.store.ListAccountIdentities(emailSource.ID)
	require.NoError(err)
	require.Len(emailIDs, 1, "post-source migration should run for eligible email sources")
	assert.Equal("legacy@example.com", emailIDs[0].Address)
	pstIDs, err := f.store.ListAccountIdentities(f.source(t, "pst", "archive@example.com").ID)
	require.NoError(err)
	require.Len(pstIDs, 2, "eligible imported source should keep default and migrated identities")
	assert.Equal("archive@example.com", pstIDs[0].Address, "default identity")
	assert.Equal("account-identifier", pstIDs[0].SourceSignal, "default identity signal")
	assert.Equal("legacy@example.com", pstIDs[1].Address, "migrated identity")
	assert.Empty(f.builds, "the daemon refreshes analytics after the command")
}

// An interrupted PST import still runs the post-import identity migration and
// prints its summary. If the migration ran on the canceled context, it would
// fail, and the command would return that error without printing the summary
// or migrating the legacy identity.
func TestImportPstInterruptedRunsMigrationAndPrintsSummary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	emailSource, err := f.store.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err)
	// Interrupt after the importer records the omission so cancellation takes precedence.
	stdout, _, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return strings.Contains(data, "message iterator error")
	}, "import-pst", "--no-resume", "--no-attachments", "archive@example.com", pstWithUnreadableFolder(t, t.TempDir()))
	require.True(canceled, "the import must be interrupted")
	assert.Contains(stdout, "Import interrupted. Run again to resume.")
	assert.Contains(stdout, "Sent Messages: couldn't read the folder's messages")
	require.True(importer.OnlyErrorsOf(err, context.Canceled), "%v", err)
	emailIDs, err := f.store.ListAccountIdentities(emailSource.ID)
	require.NoError(err)
	require.Len(emailIDs, 1, "the post-import migration must run for the interrupted import")
	assert.Equal("legacy@example.com", emailIDs[0].Address)
}

func pstWithUnreadableFolder(t *testing.T, tmp string) string {
	t.Helper()
	data, err := os.ReadFile(samplePST)
	require.NoError(t, err)
	pf, err := pstlib.New(bytes.NewReader(data))
	require.NoError(t, err)
	defer pf.Cleanup()
	// Damage the first message NID in the Sent Messages contents table row matrix
	// (after the 12-byte HN header and 30-byte TCINFO) so GetMessageIterator opens
	// the table and fails during iteration without breaking the rest of the archive.
	var contentsOff int64
	require.NoError(t, pf.WalkFolders(func(folder *pstlib.Folder) error {
		if folder.Name == "Sent Messages" {
			node, nodeErr := pf.GetDataBTreeNode(folder.Identifier + 12)
			require.NoError(t, nodeErr)
			contentsOff = node.FileOffset
		}
		return nil
	}))
	require.NotZero(t, contentsOff)
	for i := range 4 {
		data[contentsOff+42+int64(i)] ^= 0x5a
	}
	path := filepath.Join(tmp, "damaged.pst")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestImportPstReturnsErrorForUnreadableFolderAndLaterOmission(t *testing.T) {
	f := newDaemonImportFixture(t)
	path := pstWithUnreadableFolder(t, t.TempDir())
	stdout, _, err := f.run(t.Context(), "import-pst", "archive@example.com", path)
	require.ErrorContains(t, err, "import completed with errors")
	assert.Contains(t, stdout, "Import complete (with errors).")
	assert.Contains(t, stdout, "Sent Messages: couldn't read the folder's messages")

	// Skipping the folder avoids new errors but leaves the earlier omission unresolved.
	stdout, _, err = f.run(t.Context(), "import-pst", "--skip-folder=Sent Messages", "archive@example.com", path)
	require.ErrorContains(t, err, "import completed with errors")
	assert.Contains(t, stdout, "Errors:         0")
	assert.Contains(t, stdout, "Sent Messages: couldn't read the folder's messages")
}

func TestImportPstFailurePrintsWhatWasNotImported(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses SQLite triggers to inject failures")
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	// The disk fills: one message can't be saved, and neither its omission nor the failed run can be recorded.
	for _, trigger := range []string{
		`CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_failed_run BEFORE UPDATE ON sync_runs WHEN NEW.status = 'failed' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
	} {
		_, err := f.store.DB().ExecContext(t.Context(), trigger)
		require.NoError(err)
	}
	stdout, _, err := f.run(t.Context(), "import-pst", "--no-attachments", "archive@example.com", samplePST)
	require.Error(err)
	assert.Contains(stdout, "Import failed.")
	assert.Contains(stdout, `sample.pst › "test" in Sent Messages: couldn't save the message`)
	assert.Contains(stdout, "import the PST again with --no-resume and no --skip-folder")
}

func TestImportPstMigrationFailurePrintsWhatWasNotImported(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses SQLite triggers to inject failures")
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	_, err := f.store.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err)
	// One message can't be saved or recorded, and the identity migration fails after the import.
	for _, trigger := range []string{
		`CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
		`CREATE TRIGGER reject_identity BEFORE INSERT ON account_identities WHEN NEW.address = 'legacy@example.com' BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
	} {
		_, err := f.store.DB().ExecContext(t.Context(), trigger)
		require.NoError(err)
	}
	stdout, _, err := f.run(t.Context(), "import-pst", "--no-attachments", "archive@example.com", samplePST)
	require.ErrorContains(err, "post-source-create migrations")
	assert.Contains(stdout, `sample.pst › "test" in Sent Messages: couldn't save the message`)
	assert.Contains(stdout, "import the PST again with --no-resume and no --skip-folder")
}

func TestImportPstMissingFileIsNotFound(t *testing.T) {
	f := newDaemonImportFixture(t)
	home := t.TempDir()
	setTestHome(t, home)
	_, _, err := f.run(t.Context(), "import-pst", "archive@example.com", "~/Downlods/Outlook.pst")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), `file not found: "Outlook.pst": `), err.Error())
	assert.Contains(t, err.Error(), filepath.Join(home, "Downlods", "Outlook.pst"))
}

func TestImportPstCancelDuringSummary(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return strings.Contains(data, "Import complete")
	}, "import-pst", "archive@example.com", samplePST)
	require.True(t, canceled)
	require.NoError(t, err, stderr)
}
