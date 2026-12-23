package dbtest

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3" // Register SQLite for the historical archive.
	"github.com/stretchr/testify/require"
)

func OpenHistoricalRestoreDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "historical.db")+"?_foreign_keys=ON")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TABLE attachments (
		id INTEGER PRIMARY KEY,
		message_id INTEGER NOT NULL,
		content_hash TEXT,
		storage_path TEXT,
		thumbnail_hash TEXT,
		thumbnail_path TEXT
	)`)
	require.NoError(t, err)
	return db
}

func ListSQLiteObjects(t *testing.T, db *sql.DB, kind string, excludedLike ...string) []string {
	t.Helper()
	query := `SELECT name FROM sqlite_master WHERE type = ?`
	args := []any{kind}
	var querySb190 strings.Builder
	for _, pattern := range excludedLike {
		querySb190.WriteString(` AND name NOT LIKE ?`)
		args = append(args, pattern)
	}
	query += querySb190.String()
	query += ` ORDER BY name`
	return QueryStrings(t, db, query, args...)
}

func QueryStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var values []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	return values
}
