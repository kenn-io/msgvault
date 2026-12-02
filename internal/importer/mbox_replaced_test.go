package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBughuntMboxReplacedDuringResume(t *testing.T) {
	a := "From a@example.com Mon Jan 1 12:00:00 2024\nFrom: a@example.com\nSubject: A\n\nA body\n"
	c := "From c@example.com Mon Jan 1 12:00:00 2024\nFrom: c@example.com\nSubject: C\n\nC body\n"
	b := "From b@example.com Mon Jan 1 13:00:00 2024\nFrom: b@example.com\nSubject: B\n\nB body\n"
	require.Len(t, c, len(a))
	dir := t.TempDir()
	db := filepath.Join(dir, "archive.db")
	path := filepath.Join(dir, "export.mbox")
	st := testutil.NewSQLiteTestStoreAt(t, db)
	require.NoError(t, os.WriteFile(path, []byte(a), 0o600))
	_, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "owner@example.com"})
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, saveMboxCheckpoint(st, id, path, &store.Checkpoint{MessagesProcessed: 1, MessagesAdded: 1}))
	require.NoError(t, st.Close())
	require.NoError(t, os.WriteFile(path, []byte(c+b), 0o600))
	reopened, err := store.Open(db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	summary, err := ImportMbox(t.Context(), reopened, path, MboxImportOptions{Identifier: "owner@example.com"})
	require.NoError(t, err)
	require.True(t, summary.WasResumed)
	var count int
	require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	require.Equal(t, 3, count)
	require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = 'C'`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestImportMbox_DifferentExportKeepsInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	member := filepath.Join(dir, "mail.mbox")
	require.NoError(t, os.WriteFile(member, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	first := filepath.Join(dir, "first.zip")
	second := filepath.Join(dir, "second.zip")
	opts := MboxImportOptions{Identifier: "owner@example.com", Export: first}
	_, err := ImportMbox(t.Context(), st, member, opts)
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("mbox", opts.Identifier)
	require.NoError(t, err)
	opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		return errors.New("ingest failed")
	}
	require.NoError(t, os.WriteFile(member, []byte("From b@example.com Mon Jan 1 00:00:00 2024\nSubject: Two\n\nBody\n"), 0o600))
	summary, err := ImportMbox(t.Context(), st, member, opts)
	require.NoError(t, err)
	require.True(t, summary.HardErrors)
	checkpoint, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.NotNil(t, checkpoint)
	opts.Export = second
	_, err = ImportMbox(t.Context(), st, member, opts)
	require.ErrorContains(t, err, "different file")
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	require.Equal(t, 1, count)
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, checkpoint.ID, active.ID)
}

func TestImportMbox_ReleasedZipCheckpoint(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		name := "member path"
		if symlink {
			name = "symlink"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
			oldMember := filepath.Join(dir, "old", "mail.mbox")
			member := filepath.Join(dir, "new", "mail.mbox")
			require.NoError(t, os.MkdirAll(filepath.Dir(oldMember), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Dir(member), 0o700))
			data := []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n")
			require.NoError(t, os.WriteFile(oldMember, data, 0o600))
			require.NoError(t, os.WriteFile(member, data, 0o600))
			checkpointFile := oldMember
			if symlink {
				checkpointFile = filepath.Join(dir, "link.mbox")
				require.NoError(t, os.Symlink(oldMember, checkpointFile))
			}
			src, err := st.GetOrCreateSource("mbox", "owner@example.com")
			require.NoError(t, err)
			id, err := st.StartSync(src.ID, "import-mbox")
			require.NoError(t, err)
			cursor := fmt.Sprintf(`{"file":%q,"offset":42,"seq":1}`, checkpointFile)
			require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: cursor}))
			require.NoError(t, st.FailSync(id, "worker stopped"))
			summary, err := ImportMbox(t.Context(), st, member, MboxImportOptions{Identifier: "owner@example.com", Export: filepath.Join(dir, "export.zip")})
			require.NoError(t, err)
			require.True(t, summary.WasResumed)
			require.Equal(t, int64(1), summary.MessagesAdded)
		})
	}
}

func TestImportMbox_AmbiguousReleasedZipKeepsCheckpoint(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	oldMember := filepath.Join(dir, "imports", "mbox", "old", "nested", "a.mbox")
	newDir := filepath.Join(dir, "imports", "mbox", "new", "nested")
	require.NoError(t, os.MkdirAll(filepath.Dir(oldMember), 0o700))
	require.NoError(t, os.MkdirAll(newDir, 0o700))
	message := func(subject string) []byte {
		return []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: " + subject + "\n\nBody\n")
	}
	require.NoError(t, os.WriteFile(oldMember, message("Old"), 0o600))
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"offset":42,"seq":1}`, oldMember)}))
	require.NoError(t, st.FailSync(id, "worker stopped"))
	for _, subject := range []string{"New one", "New two"} {
		member := filepath.Join(newDir, subject+".mbox")
		require.NoError(t, os.WriteFile(member, message(subject), 0o600))
		_, err := ImportMbox(t.Context(), st, member, MboxImportOptions{Identifier: "owner@example.com", Export: filepath.Join(dir, "new.zip")})
		require.NoError(t, err)
		active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
		require.NoError(t, err)
		require.Contains(t, active.CursorBefore.String, oldMember)
	}
	otherOldMember := filepath.Join(filepath.Dir(filepath.Dir(oldMember)), "other.mbox")
	require.NoError(t, os.WriteFile(otherOldMember, message("Old"), 0o600))
	_, err = ImportMbox(t.Context(), st, otherOldMember, MboxImportOptions{Identifier: "owner@example.com", Export: filepath.Join(dir, "old.zip")})
	require.NoError(t, err)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	require.Equal(t, 3, count)
}
