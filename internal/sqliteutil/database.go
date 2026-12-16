package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// OpenReadOnlyDatabase opens an existing SQLite database for importer queries
// and checks that each required table exists.
func OpenReadOnlyDatabase(ctx context.Context, path string, requiredTables ...string) (*sql.DB, error) {
	if !Available {
		return nil, errors.New("reading a SQLite database requires a msgvault build with CGO enabled")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat database: %w", err)
	}
	// DatabaseDSN calls filepath.Abs, which would collapse link/.. before
	// following the link and could select a different database.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database symlinks: %w", err)
	}

	// mode=ro prevents checkpointing the source on close. Unlike immutable=1,
	// it still reads committed rows in the WAL. query_only also blocks SQL writes.
	dsn, err := DatabaseDSN(resolved, "mode=ro&_busy_timeout=5000&_query_only=1")
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	for _, table := range requiredTables {
		var found bool
		err := db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE)
		`, table).Scan(&found)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("check table %q: %w", table, err)
		}
		if !found {
			_ = db.Close()
			return nil, fmt.Errorf("missing required table %q", table)
		}
	}
	return db, nil
}

// DatabaseDSN encodes a filesystem path and SQLite options as a file URI.
func DatabaseDSN(path, rawQuery string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	uriPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	return (&url.URL{Scheme: "file", Path: uriPath, RawQuery: rawQuery}).String(), nil
}

// TableColumns returns the column names of table, or an empty set when the
// table does not exist.
func TableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}
