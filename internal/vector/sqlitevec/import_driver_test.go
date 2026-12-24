//go:build sqlite_vec

package sqlitevec

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/sqliteutil"
)

func TestViewsOfAnImportedFileCannotUseVectorSearch(t *testing.T) {
	require.NoError(t, RegisterExtension())
	path := filepath.Join(t.TempDir(), "backup.db")
	db, err := sql.Open(DriverName(), path)
	require.NoError(t, err)
	for _, statement := range []string{
		`CREATE VIRTUAL TABLE vectors USING vec1(embedding)`,
		`CREATE TABLE message (body TEXT)`,
		`INSERT INTO message VALUES ('hello')`,
		`CREATE VIEW plain AS SELECT upper(body) AS body FROM message`,
		`CREATE VIEW calls_function AS SELECT vec1_info() AS body`,
		`CREATE VIEW reads_index AS SELECT count(*) AS body FROM vectors`,
	} {
		_, err = db.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	imported, err := sqliteutil.OpenReadOnlyDatabase(t.Context(), path, "message")
	require.NoError(t, err)
	defer func() { require.NoError(t, imported.Close()) }()
	var body string
	require.NoError(t, imported.QueryRowContext(t.Context(), `SELECT body FROM plain`).Scan(&body))
	require.Equal(t, "HELLO", body)
	require.ErrorContains(t, imported.QueryRowContext(t.Context(), `SELECT body FROM calls_function`).Scan(&body), "unsafe use")
	require.ErrorContains(t, imported.QueryRowContext(t.Context(), `SELECT body FROM reads_index`).Scan(&body), "unsafe use")
}
