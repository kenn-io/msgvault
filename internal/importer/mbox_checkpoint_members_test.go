package importer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportMbox_ReplayingEarlierMemberKeepsInterruptedCheckpoint(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	first := filepath.Join(dir, "a.mbox")
	later := filepath.Join(dir, "b.mbox")
	export := filepath.Join(dir, "export.zip")
	require.NoError(t, os.WriteFile(first, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	require.NoError(t, os.WriteFile(later, []byte("From b@example.com Mon Jan 1 00:00:00 2024\nSubject: Two\n\nBody\n"), 0o600))
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"export":%q}`, later, export)}))
	require.NoError(t, st.FailSync(id, "interrupted"))
	_, err = ImportMbox(t.Context(), st, first, MboxImportOptions{Identifier: "owner@example.com", Export: export, MoreFiles: true})
	require.NoError(t, err)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	other := filepath.Join(dir, "other", "mail.mbox")
	_, err = ImportMbox(t.Context(), st, other, MboxImportOptions{Identifier: "owner@example.com", Export: filepath.Join(dir, "other.zip")})
	require.ErrorContains(t, err, "different file")
	_, err = ImportMbox(t.Context(), st, later, MboxImportOptions{Identifier: "owner@example.com", Export: export})
	require.NoError(t, err)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
}

func TestImportMbox_DifferentPlainFileKeepsInterruptedCheckpoint(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	first := filepath.Join(dir, "first.mbox")
	second := filepath.Join(dir, "second.mbox")
	for _, path := range []string{first, second} {
		require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	}
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, saveMboxCheckpoint(st, id, first, first, &store.Checkpoint{}))
	require.NoError(t, st.FailSync(id, "interrupted"))
	_, err = ImportMbox(t.Context(), st, second, MboxImportOptions{Identifier: "owner@example.com"})
	require.ErrorContains(t, err, "different file")
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.Equal(t, id, active.ID)
}
