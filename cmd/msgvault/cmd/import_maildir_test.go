package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func writeMaildir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"new", "cur", "tmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0700))
	}
	testutil.WriteFile(t, root, "new/one", []byte("From: alice@example.com\r\nSubject: Maildir CLI\r\n\r\nbody"))
	return root
}

func TestImportMaildirCommandArchivesMail(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, err := f.run(t.Context(), "import-maildir", "--identifier=alice@example.com", writeMaildir(t))
	require.NoError(t, err, stderr)
	f.source(t, "maildir", "alice@example.com")
	assert.Equal(t, 1, f.count(t, "messages WHERE subject = 'Maildir CLI'"))
}

// Ctrl-C can land while the importer commits the finished sync. The import
// itself succeeded, so the default identity must still be recorded before the
// legacy identity migration runs.
func TestImportMaildirCancelDuringFinalSyncCommitRecordsDefaultIdentity(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return strings.Contains(data, "sql tx commit") && f.count(t, "sync_runs WHERE status = 'completed'") > 0
	}, "import-maildir", "--identifier=alice@example.com", writeMaildir(t))
	require.True(t, canceled, "the cancel must land after the sync completes")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, f.count(t, "account_identities WHERE address = 'alice@example.com'"))
}
