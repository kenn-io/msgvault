package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/msgvault/internal/sqliteutil"
)

type databaseKind int

const (
	databaseKindUnknown databaseKind = iota
	databaseKindAndroid
	databaseKindApple
)

func openReadOnlyDatabase(ctx context.Context, path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat database: %w", err)
	}

	dsn, err := sqliteDatabaseDSN(path, "_busy_timeout=5000&_query_only=1")
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	db, err := sql.Open(sqliteutil.ImportDriverName(), dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok && sqliteErr.Code == sqlite3.ErrNotADB {
			return nil, fmt.Errorf("%w (for an encrypted msgstore.db.crypt15 backup, pass its 64-digit key in a file with --key-file)", err)
		}
		return nil, err
	}
	return db, nil
}

func sqliteDatabaseDSN(path, rawQuery string) (string, error) {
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

func detectDatabaseKind(ctx context.Context, db *sql.DB) (databaseKind, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT name
		FROM sqlite_master
		WHERE type = 'table'
		  AND name IN ('message', 'jid', 'chat', 'ZWAMESSAGE', 'ZWACHATSESSION')
	`)
	if err != nil {
		return databaseKindUnknown, fmt.Errorf("inspect whatsapp database schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	tables := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return databaseKindUnknown, fmt.Errorf("scan whatsapp database table: %w", err)
		}
		tables[name] = true
	}
	if err := rows.Err(); err != nil {
		return databaseKindUnknown, fmt.Errorf("iterate whatsapp database tables: %w", err)
	}

	switch {
	case tables["message"] && tables["jid"] && tables["chat"]:
		return databaseKindAndroid, nil
	case tables["ZWAMESSAGE"] && tables["ZWACHATSESSION"]:
		return databaseKindApple, nil
	default:
		return databaseKindUnknown, errors.New(
			"not a valid WhatsApp database: expected Android message/jid/chat tables " +
				"or Apple ZWAMESSAGE/ZWACHATSESSION tables",
		)
	}
}
