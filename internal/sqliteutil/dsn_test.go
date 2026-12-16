package sqliteutil

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveDSNNormalizesNetURLWindowsPath(t *testing.T) {
	dsn := `file://C:%5CUsers%5Crunner%5Carchive.db?cache=shared`

	normalized, path, err := ResolveDSN(dsn)
	require.NoError(t, err, "ResolveDSN")
	assert.Equal(t, `C:\Users\runner\archive.db`, path)
	assert.Equal(t, `file:///C:/Users/runner/archive.db?cache=shared`, normalized)
}

func TestResolveDSNTreatsLocalhostAuthorityAsLocal(t *testing.T) {
	dsn := `file://localhost/var/lib/msgvault/archive.db?cache=shared`

	normalized, path, err := ResolveDSN(dsn)
	require.NoError(t, err, "ResolveDSN")
	assert.Equal(t, filepath.FromSlash(`/var/lib/msgvault/archive.db`), path)
	assert.Equal(t, dsn, normalized)
}

func TestQueryOnlyDSNRejectsWritesAndKeepsCallerBusyTimeout(t *testing.T) {
	tests := []struct {
		name        string
		options     string
		busyTimeout int
	}{
		{name: "default busy timeout", busyTimeout: 5000},
		{name: "caller busy timeout", options: "?_busy_timeout=100", busyTimeout: 100},
		{name: "caller cannot disable query only", options: "?_query_only=false", busyTimeout: 5000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			path := filepath.Join(t.TempDir(), "archive.db")
			writer, err := sql.Open(DriverName(), path)
			requirements.NoError(err)
			_, err = writer.ExecContext(t.Context(), "CREATE TABLE messages (id INTEGER PRIMARY KEY)")
			requirements.NoError(err)
			requirements.NoError(writer.Close())

			dsn, resolvedPath, err := QueryOnlyDSN(path + tt.options)
			requirements.NoError(err)
			assertions.Equal(path, resolvedPath)
			reader, err := sql.Open(DriverName(), dsn)
			requirements.NoError(err)
			t.Cleanup(func() { _ = reader.Close() })

			var busyTimeout int
			requirements.NoError(reader.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busyTimeout))
			assertions.Equal(tt.busyTimeout, busyTimeout)
			_, err = reader.ExecContext(t.Context(), "INSERT INTO messages (id) VALUES (1)")
			assertions.ErrorContains(err, "readonly")
		})
	}
}
func TestExistingReadWriteDSNPreservesNormalizedFilePaths(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"Windows canonical", `file:///C:/Users/runner/vector%20store.db?cache=shared&mode=rwc`, `file:///C:/Users/runner/vector%20store.db?cache=shared&mode=rw`},
		{"Windows net URL", `file://C:%5CUsers%5Crunner%5Cvector%20store.db?mode=rwc`, `file:///C:/Users/runner/vector%20store.db?mode=rw`},
		{"localhost", `file://localhost/var/lib/vector%20store.db?mode=ro`, `file://localhost/var/lib/vector%20store.db?mode=rw`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn, _, err := ExistingReadWriteDSN(tc.input)
			require.NoError(t, err)
			assert.Equal(t, tc.want, dsn)
		})
	}
}

func TestExistingReadWriteDSNUsesRealExistingWritableFile(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	path := filepath.Join(t.TempDir(), "vector store%.db")
	dsn, resolved, err := ExistingReadWriteDSN(path + "?mode=rwc&_busy_timeout=100")
	requirements.NoError(err)
	assertions.Equal(path, resolved)
	missing, err := sql.Open(DriverName(), dsn)
	requirements.NoError(err)
	requirements.Error(missing.PingContext(t.Context()))
	requirements.NoError(missing.Close())
	assertions.NoFileExists(path)
	writer, err := sql.Open(DriverName(), path)
	requirements.NoError(err)
	_, err = writer.ExecContext(t.Context(), `CREATE TABLE marker (value TEXT)`)
	requirements.NoError(err)
	requirements.NoError(writer.Close())
	existing, err := sql.Open(DriverName(), dsn)
	requirements.NoError(err)
	defer func() { require.NoError(t, existing.Close()) }()
	_, err = existing.ExecContext(t.Context(), `INSERT INTO marker VALUES ('synthetic')`)
	requirements.NoError(err)
	var value string
	requirements.NoError(existing.QueryRowContext(t.Context(), `SELECT value FROM marker`).Scan(&value))
	assertions.Equal("synthetic", value)
	var timeout int
	requirements.NoError(existing.QueryRowContext(t.Context(), `PRAGMA busy_timeout`).Scan(&timeout))
	assertions.Equal(100, timeout)
}

func TestOpenReadOnlyDatabaseMissingPath(t *testing.T) {
	require := require.New(t)

	missingPath := filepath.Join(t.TempDir(), "missing.sqlite")
	_, err := OpenReadOnlyDatabase(t.Context(), missingPath)
	require.ErrorIs(err, os.ErrNotExist)
	entries, err := os.ReadDir(filepath.Dir(missingPath))
	require.NoError(err)
	require.Empty(entries)
}

func TestOpenReadOnlyDatabaseKeepsCompanionDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix path resolution")
	}
	require := require.New(t)
	first, second := t.TempDir(), t.TempDir()
	for dir, version := range map[string]string{first: "VERSION:uint32:331", second: "VERSION:uint32:332"} {
		require.NoError(os.WriteFile(filepath.Join(dir, "DatabaseVersion.sbf"), []byte(version), 0o600))
		db, err := sql.Open("sqlite3", filepath.Join(dir, "database.sqlite"))
		require.NoError(err)
		_, err = db.ExecContext(t.Context(), `CREATE TABLE marker AS SELECT ? AS version`, version)
		require.NoError(db.Close())
		require.NoError(err)
	}
	sub := filepath.Join(second, "sub")
	require.NoError(os.Mkdir(sub, 0o700))
	link := filepath.Join(first, "link")
	require.NoError(os.Symlink(sub, link))

	// Signal locates its version and attachments relative to filepath.Dir(path).
	path := link + "/../database.sqlite"
	version, err := os.ReadFile(filepath.Join(filepath.Dir(path), "DatabaseVersion.sbf"))
	require.NoError(err)
	db, err := OpenReadOnlyDatabase(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	var marker string
	require.NoError(db.QueryRowContext(t.Context(), "SELECT version FROM marker").Scan(&marker))
	assert.Equal(t, string(version), marker)
}

func newWALSource(t *testing.T) (string, *sql.DB) {
	t.Helper()
	require := require.New(t)
	name := "source # %41.sqlite"
	if runtime.GOOS != "windows" {
		name += "?mode=rw"
	}
	path := filepath.Join(t.TempDir(), name)
	createDSN, err := DatabaseDSN(path, "")
	require.NoError(err)
	db, err := sql.Open("sqlite3", createDSN)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(db.Close()) })
	var journalMode string
	require.NoError(db.QueryRowContext(t.Context(), `PRAGMA journal_mode=WAL`).Scan(&journalMode))
	require.Equal("wal", strings.ToLower(journalMode))
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE source_rows (id INTEGER PRIMARY KEY);
		INSERT INTO source_rows (id) VALUES (1);
		CREATE VIEW source_view AS SELECT id FROM source_rows;
	`)
	require.NoError(err)

	return path, db
}

func TestOpenReadOnlyDatabaseRequiredTables(t *testing.T) {
	path, _ := newWALSource(t)
	db, err := OpenReadOnlyDatabase(t.Context(), path, "SOURCE_ROWS", "source_view")
	require.ErrorContains(t, err, "missing required table \"source_view\"")
	assert.Nil(t, db)
}

func TestOpenReadOnlyDatabaseLiveWAL(t *testing.T) {
	path, writer := newWALSource(t)
	reader, err := OpenReadOnlyDatabase(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	_, err = writer.ExecContext(t.Context(), `INSERT INTO source_rows (id) VALUES (2)`)
	require.NoError(t, err)
	var id int
	require.NoError(t, reader.QueryRowContext(t.Context(), `SELECT MAX(id) FROM source_rows`).Scan(&id))
	assert.Equal(t, 2, id)
}

func TestOpenReadOnlyDatabase(t *testing.T) {
	require := require.New(t)
	path, _ := newWALSource(t)
	readOnly, err := OpenReadOnlyDatabase(t.Context(), path)
	require.NoError(err)
	defer func() { require.NoError(readOnly.Close()) }()
	var count int
	require.NoError(readOnly.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_rows`).Scan(&count))
	assert.Equal(t, 1, count)

	conn, err := readOnly.Conn(t.Context())
	require.NoError(err)
	defer func() { require.NoError(conn.Close()) }()
	var queryOnly int
	require.NoError(conn.QueryRowContext(t.Context(), `PRAGMA query_only`).Scan(&queryOnly))
	assert.Equal(t, 1, queryOnly)
	_, err = conn.ExecContext(t.Context(), `PRAGMA query_only=OFF`)
	require.NoError(err)
	require.NoError(conn.QueryRowContext(t.Context(), `PRAGMA query_only`).Scan(&queryOnly))
	require.Zero(queryOnly)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO source_rows (id) VALUES (2)`)
	require.ErrorContains(err, "readonly")
}
