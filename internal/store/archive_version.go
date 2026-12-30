package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"go.kenn.io/msgvault/internal/sqliteutil"
)

type archiveVersion struct {
	mu         sync.Mutex
	db         *sql.DB
	conn       *sql.Conn
	generation uint64
	closed     bool
}

func (v *archiveVersion) reset() {
	if v.conn != nil {
		_ = v.conn.Close()
		v.conn = nil
	}
	if v.db != nil {
		_ = v.db.Close()
		v.db = nil
	}
	v.generation++
}

func (v *archiveVersion) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	v.reset()
}

// ArchiveVersionContext returns a token comparable only within this Store.
// A change can also reflect unrelated writes, including to other databases
// on the same PostgreSQL server.
func (s *Store) ArchiveVersionContext(ctx context.Context) (string, error) {
	if s.syncBase != nil {
		return s.syncBase.ArchiveVersionContext(ctx)
	}
	if s.IsPostgreSQL() {
		var snapshot string
		err := s.db.QueryRowContext(ctx, "SELECT pg_current_snapshot()::text").Scan(&snapshot)
		return snapshot, err
	}
	// SQLite only reports commits from other connections, and data_version
	// values from different connections aren't comparable.
	v := &s.version
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return "", sql.ErrConnDone
	}
	if v.conn == nil {
		db, err := sqliteutil.OpenReadOnlyDatabase(ctx, s.sqliteFilesystemPath)
		if err != nil {
			return "", err
		}
		v.db = db
		v.conn, err = db.Conn(ctx)
		if err != nil {
			v.reset()
			return "", err
		}
	}
	var version int64
	if err := v.conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		v.reset()
		return "", err
	}
	return fmt.Sprintf("%d:%d", v.generation, version), nil
}
