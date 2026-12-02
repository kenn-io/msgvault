package importer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBughuntMboxReplacedDuringResume(t *testing.T) {
	a := "From a@example.com Mon Jan 1 12:00:00 2024\nFrom: a@example.com\nSubject: A\n\nA body\n"
	c := "From c@example.com Mon Jan 1 12:00:00 2024\nFrom: c@example.com\nSubject: C\n\nC body\n"
	b := "From b@example.com Mon Jan 1 13:00:00 2024\nFrom: b@example.com\nSubject: B\n\nB body\n"
	require.Equal(t, len(a), len(c))
	for _, tc := range []struct {
		name, replacement string
		count             int
	}{
		{"replaced", c + b, 3},
		{"prepended", c + a, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			require.NoError(t, saveMboxCheckpoint(st, id, path, int64(len(a)), 1, &store.Checkpoint{MessagesProcessed: 1, MessagesAdded: 1}))
			require.NoError(t, st.Close())
			require.NoError(t, os.WriteFile(path, []byte(tc.replacement), 0o600))
			reopened, err := store.Open(db)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			summary, err := ImportMbox(t.Context(), reopened, path, MboxImportOptions{Identifier: "owner@example.com"})
			require.NoError(t, err)
			require.True(t, summary.WasResumed)
			var count int
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			require.Equal(t, tc.count, count)
			require.NoError(t, reopened.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = 'C'`).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}
