package importer

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportMbox_ReorderedZipMembersKeepReadErrors(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
	export := filepath.Join(dir, "export.zip")
	writeZip := func(names ...string) {
		t.Helper()
		f, err := os.Create(export)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		for _, name := range names {
			w, err := zw.Create(name + "/Inbox.mbox")
			require.NoError(t, err)
			_, err = fmt.Fprintf(w, "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: %s\n\n%s\n", name, strings.Repeat(name, 200))
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
	}
	member := func(files []string, name string) string {
		t.Helper()
		for _, file := range files {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			if strings.Contains(string(raw), "Subject: "+name+"\n") {
				return file
			}
		}
		require.FailNow(t, "missing member", name)
		return ""
	}
	opts := MboxImportOptions{Identifier: "owner@example.com", Export: export, NoResume: true, MaxMessageBytes: 120}
	writeZip("A", "B")
	files, err := mboxzip.ResolveMboxExport(export, filepath.Join(dir, "first"), nil)
	require.NoError(t, err)
	summary, err := ImportMbox(t.Context(), st, member(files, "A"), opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	failedID := items[0].SourceMessageID

	writeZip("B", "A")
	files, err = mboxzip.ResolveMboxExport(export, filepath.Join(dir, "second"), nil)
	require.NoError(t, err)
	opts.MaxMessageBytes = 1024
	_, err = ImportMbox(t.Context(), st, member(files, "B"), opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, failedID, items[0].SourceMessageID)
	_, err = ImportMbox(t.Context(), st, member(files, "A"), opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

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
		{name: "replaced zip", zip: true, recordedExport: true},
		{name: "moved zip", zip: true, recordedExport: true, moved: true},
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
			original := a
			if tc.name == "beyond EOF" {
				original = a + b + c
			}
			require.NoError(t, os.WriteFile(previousPath, []byte(original), 0o600))
			_, err := ImportMbox(t.Context(), st, previousPath, MboxImportOptions{Identifier: "owner@example.com"})
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("mbox", "owner@example.com")
			require.NoError(t, err)
			id, err := st.StartSync(src.ID, "import-mbox")
			require.NoError(t, err)
			token := fmt.Sprintf(`{"file":%q`, previousPath)
			if tc.recordedExport {
				token += fmt.Sprintf(`,"export":%q`, previousExport)
			} else {
				token += fmt.Sprintf(`,"offset":%d,"seq":1`, tc.offset)
			}
			token += "}"
			require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: token, MessagesProcessed: 1, MessagesAdded: 1}))
			require.NoError(t, st.Close())
			if !tc.moved {
				require.NoError(t, os.WriteFile(path, []byte(c+b), 0o600))
			}
			reopened, err := store.Open(db)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			summary, err := ImportMbox(t.Context(), reopened, path, MboxImportOptions{Identifier: "owner@example.com", Export: export})
			require.NoError(t, err)
			require.True(t, summary.WasResumed)
			if tc.moved {
				return
			}
			var count int
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			require.Equal(t, 3, count)
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = 'C'`).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestImportMbox_RejectsDifferentCheckpoint(t *testing.T) {
	for _, scenario := range []string{"different plain file", "renamed file", "different export", "replaced legacy zip"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "archive.db"))
			first := filepath.Join(dir, "first.mbox")
			current := filepath.Join(dir, "second.mbox")
			if scenario == "different export" {
				current = filepath.Join(dir, "second", "mail.mbox")
				require.NoError(t, os.MkdirAll(filepath.Dir(current), 0o700))
			}
			opts := MboxImportOptions{Identifier: "owner@example.com"}
			if scenario == "replaced legacy zip" {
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
				first = old[0]
				writeExport("Replacement")
				replacement, err := mboxzip.ResolveMboxExport(export, dir, nil)
				require.NoError(t, err)
				require.Len(t, replacement, 1)
				current, opts.Export = replacement[0], export
			} else {
				for _, path := range []string{first, current} {
					require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
				}
			}
			src, err := st.GetOrCreateSource("mbox", opts.Identifier)
			require.NoError(t, err)
			id, err := st.StartSync(src.ID, "import-mbox")
			require.NoError(t, err)
			token := fmt.Sprintf(`{"file":%q}`, first)
			if scenario == "different export" {
				token = fmt.Sprintf(`{"file":%q,"export":%q}`, first, filepath.Join(dir, "first.zip"))
				opts.Export = filepath.Join(dir, "second.zip")
			}
			if scenario == "replaced legacy zip" {
				token = fmt.Sprintf(`{"file":%q,"offset":1}`, first)
			}
			require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: token}))
			require.NoError(t, st.FailSync(id, "interrupted"))
			if scenario == "renamed file" {
				require.NoError(t, os.Rename(first, current))
			}
			_, err = ImportMbox(t.Context(), st, current, opts)
			require.ErrorContains(t, err, "different file")
			active, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, "import-mbox")
			require.NoError(t, err)
			require.Equal(t, id, active.ID)
		})
	}
}
