package importer

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportMbox_ResumeRereadsReplacedFile(t *testing.T) {
	a := "From a@example.com Mon Jan 1 12:00:00 2024\nFrom: a@example.com\nSubject: A\n\nA body\n"
	c := "From c@example.com Mon Jan 1 12:00:00 2024\nFrom: c@example.com\nSubject: C\n\nC body\n"
	b := "From b@example.com Mon Jan 1 13:00:00 2024\nFrom: b@example.com\nSubject: B\n\nB body\n"
	require.Len(t, c, len(a))
	for _, tc := range []struct {
		name                       string
		offset                     int
		zip, recordedExport, moved bool
	}{
		{name: "replaced message", offset: len(a)},
		{name: "beyond EOF", offset: len(c+b) + 1},
		{name: "moved legacy zip", offset: len(a), zip: true, moved: true},
		{name: "replaced zip", offset: len(a), zip: true, recordedExport: true},
		{name: "moved zip", offset: len(a), zip: true, recordedExport: true, moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db := filepath.Join(dir, "archive.db")
			path := filepath.Join(dir, "export.mbox")
			previousPath := path
			export := ""
			previousExport := ""
			if tc.zip {
				export = filepath.Join(dir, "export.zip")
				previousExport = export
				previousPath = filepath.Join(dir, "old-content", "mail.mbox")
				path = filepath.Join(dir, "new-content", "mail.mbox")
				if tc.moved {
					path = previousPath
					export = filepath.Join(dir, "moved.zip")
				}
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(previousPath), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			st := testutil.NewSQLiteTestStoreAt(t, db)
			require.NoError(t, os.WriteFile(previousPath, []byte(a), 0o600))
			_, err := ImportMbox(t.Context(), st, previousPath, MboxImportOptions{Identifier: "owner@example.com"})
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("mbox", "owner@example.com")
			require.NoError(t, err)
			id, err := st.StartSync(src.ID, "import-mbox")
			require.NoError(t, err)
			token := fmt.Sprintf(`{"file":%q,"offset":%d,"seq":1`, previousPath, tc.offset)
			if tc.recordedExport {
				token += fmt.Sprintf(`,"export":%q`, previousExport)
			}
			token += "}"
			require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: token, MessagesProcessed: 1, MessagesAdded: 1}))
			require.NoError(t, st.Close())
			require.NoError(t, os.WriteFile(path, []byte(c+b), 0o600))
			reopened, err := store.Open(db)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			summary, err := ImportMbox(t.Context(), reopened, path, MboxImportOptions{Identifier: "owner@example.com", Export: export})
			require.NoError(t, err)
			require.True(t, summary.WasResumed)
			var count int
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			require.Equal(t, 3, count)
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = 'C'`).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestImportMbox_ReplacedZipReleasedCheckpointNeedsNoResume(t *testing.T) {
	dir := t.TempDir()
	export := filepath.Join(dir, "export.zip")
	writeExport := func(subject string) {
		f, err := os.Create(export)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		member, err := zw.Create("mail.mbox")
		require.NoError(t, err)
		_, err = fmt.Fprintf(member, "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: %s\n\nBody\n", subject)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
	}
	writeExport("Original")
	old, err := mboxzip.ResolveMboxExport(export, dir, nil)
	require.NoError(t, err)
	require.Len(t, old, 1)
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"offset":1}`, old[0])}))
	require.NoError(t, st.FailSync(id, "interrupted"))
	writeExport("Replacement")
	current, err := mboxzip.ResolveMboxExport(export, dir, nil)
	require.NoError(t, err)
	require.Len(t, current, 1)
	opts := MboxImportOptions{Identifier: "owner@example.com", Export: export}
	_, err = ImportMbox(t.Context(), st, current[0], opts)
	require.ErrorContains(t, err, "different file")
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.Equal(t, id, active.ID)
	opts.NoResume = true
	_, err = ImportMbox(t.Context(), st, current[0], opts)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = 'Replacement'`).Scan(&count))
	require.Equal(t, 1, count)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
}

func TestImportMbox_LegacyCheckpointRejectsDifferentZip(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	first := filepath.Join(dir, "imports", "mbox", "first", "mail.mbox")
	second := filepath.Join(dir, "imports", "mbox", "second", "mail.mbox")
	for _, path := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	}
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"offset":1}`, first)}))
	require.NoError(t, st.FailSync(id, "interrupted"))
	_, err = ImportMbox(t.Context(), st, second, MboxImportOptions{Identifier: "owner@example.com", Export: filepath.Join(dir, "second.zip")})
	require.ErrorContains(t, err, "different file")
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.Equal(t, id, active.ID)
}

func TestImportMbox_RenamedFileKeepsInterruptedCheckpoint(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	old := filepath.Join(dir, "old.mbox")
	current := filepath.Join(dir, "renamed.mbox")
	require.NoError(t, os.WriteFile(old, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	src, err := st.GetOrCreateSource("mbox", "owner@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, saveMboxCheckpoint(st, id, old, old, &store.Checkpoint{}))
	require.NoError(t, st.FailSync(id, "interrupted"))
	require.NoError(t, os.Rename(old, current))
	_, err = ImportMbox(t.Context(), st, current, MboxImportOptions{Identifier: "owner@example.com"})
	require.ErrorContains(t, err, "different file")
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.Equal(t, id, active.ID)
}

func TestImportMbox_DifferentExportKeepsInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	member := filepath.Join(dir, "mail.mbox")
	require.NoError(t, os.WriteFile(member, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	first := filepath.Join(dir, "first.zip")
	second := filepath.Join(dir, "second.zip")
	opts := MboxImportOptions{Identifier: "owner@example.com", Export: first}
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
	secondMember := filepath.Join(dir, "second", "mail.mbox")
	require.NoError(t, os.MkdirAll(filepath.Dir(secondMember), 0o700))
	require.NoError(t, os.WriteFile(secondMember, []byte("From b@example.com Mon Jan 1 00:00:00 2024\nSubject: Two\n\nBody\n"), 0o600))
	_, err = ImportMbox(t.Context(), st, secondMember, opts)
	require.ErrorContains(t, err, "different file")
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	require.Zero(t, count)
	active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, checkpoint.ID, active.ID)
}
