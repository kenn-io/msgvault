//go:build cgo

package sqliteutil

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mattn/go-sqlite3"
)

// writeCacheDriver opens connections that reuse compiled writes. go-sqlite3
// caches a write only while foreign keys are off, because SQLite compiles the
// foreign key checks into it and does not always notice that a setting changed.
// Compiling a write to a table with many triggers takes longer than running it.
// The driver's _stmt_cache_size option sets how many writes a connection keeps.
type writeCacheDriver struct{ base *sqlite3.SQLiteDriver }

func (d *writeCacheDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the driver's typed connection errors.
	}
	sqliteConn, ok := conn.(*sqlite3.SQLiteConn)
	if !ok {
		return nil, errors.Join(fmt.Errorf("SQLite driver returned %T", conn), conn.Close())
	}
	return &writeCacheConn{SQLiteConn: sqliteConn, limit: statementCacheSize(name)}, nil
}

func statementCacheSize(dsn string) int {
	_, query, _ := strings.Cut(dsn, "?")
	values, err := url.ParseQuery(query)
	if err != nil {
		return 0
	}
	size, err := strconv.Atoi(values.Get("_stmt_cache_size"))
	if err != nil {
		return 0
	}
	return size
}

// writeCacheConn is a connection whose repeated writes compile once.
// database/sql never uses a connection from two goroutines at a time.
type writeCacheConn struct {
	*sqlite3.SQLiteConn

	// writes holds the idle statements, the least recently used first.
	writes []cachedWrite
	// limit is how many statements to keep.
	limit int
	// deferred stops the cache in a transaction that ran defer_foreign_keys.
	// SQLite resets that setting when the transaction ends, without expiring
	// the writes compiled under it.
	deferred bool
}

type cachedWrite struct {
	query string
	stmt  *sqlite3.SQLiteStmt
}

// SQLiteConnection returns the go-sqlite3 connection behind the value that
// sql.Conn.Raw passes for a database opened with DriverName.
func SQLiteConnection(driverConn any) (*sqlite3.SQLiteConn, bool) {
	if cached, ok := driverConn.(*writeCacheConn); ok {
		return cached.SQLiteConn, true
	}
	conn, ok := driverConn.(*sqlite3.SQLiteConn)
	return conn, ok
}

// SQLiteDriver returns the go-sqlite3 driver behind the driver registered as
// DriverName.
func SQLiteDriver(d driver.Driver) (*sqlite3.SQLiteDriver, bool) {
	if cached, ok := d.(*writeCacheDriver); ok {
		return cached.base, true
	}
	base, ok := d.(*sqlite3.SQLiteDriver)
	return base, ok
}

func (c *writeCacheConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.resume()
	return c.SQLiteConn.BeginTx(ctx, opts) //nolint:wrapcheck // Preserve database/sql driver sentinels and typed errors.
}

// resume uses the cache again after a transaction with deferred foreign keys.
func (c *writeCacheConn) resume() {
	if c.deferred && c.AutoCommit() {
		c.deferred = false
	}
}

func (c *writeCacheConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	stmt, reuse, err := c.take(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if !reuse {
		return c.SQLiteConn.ExecContext(ctx, query, args) //nolint:wrapcheck // Preserve database/sql driver sentinels and typed errors.
	}
	result, err := stmt.ExecContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err //nolint:wrapcheck // Preserve the driver's typed errors.
	}
	return result, c.put(query, stmt)
}

func (c *writeCacheConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	stmt, reuse, err := c.take(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if !reuse {
		return c.SQLiteConn.QueryContext(ctx, query, args) //nolint:wrapcheck // Preserve database/sql driver sentinels and typed errors.
	}
	rows, err := stmt.QueryContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err //nolint:wrapcheck // Preserve the driver's typed errors.
	}
	sqliteRows, ok := rows.(*sqlite3.SQLiteRows)
	if !ok {
		return nil, errors.Join(fmt.Errorf("SQLite driver returned %T", rows), rows.Close(), stmt.Close())
	}
	return &writeCacheRows{SQLiteRows: sqliteRows, conn: c, query: query, stmt: stmt}, nil
}

func (c *writeCacheConn) Close() error {
	return errors.Join(c.clear(), c.SQLiteConn.Close())
}

// writeCacheRows returns the statement of a write with a RETURNING clause to
// the cache once its rows are read.
type writeCacheRows struct {
	*sqlite3.SQLiteRows

	conn  *writeCacheConn
	query string
	stmt  *sqlite3.SQLiteStmt
}

func (r *writeCacheRows) Close() error {
	if r.stmt == nil {
		return nil
	}
	stmt := r.stmt
	r.stmt = nil
	if err := r.SQLiteRows.Close(); err != nil {
		return errors.Join(err, stmt.Close())
	}
	return r.conn.put(r.query, stmt)
}

// take returns a compiled statement that nobody else uses. It reports false
// when the driver should run the query itself.
func (c *writeCacheConn) take(ctx context.Context, query string, args []driver.NamedValue) (*sqlite3.SQLiteStmt, bool, error) {
	if c.resume(); c.limit <= 0 || c.deferred {
		return nil, false, nil
	}
	if !singleWrite(query) {
		if strings.Contains(strings.ToLower(query), "defer_foreign_keys") {
			c.deferred = true
			if c.AutoCommit() {
				// Without a transaction, the setting lasts until some later
				// write commits. Nothing tells when, so stop for good.
				c.limit = 0
			}
			return nil, false, c.clear()
		}
		return nil, false, nil
	}
	var stmt *sqlite3.SQLiteStmt
	if i := slices.IndexFunc(c.writes, func(w cachedWrite) bool { return w.query == query }); i >= 0 {
		stmt = c.writes[i].stmt
		c.writes = slices.Delete(c.writes, i, i+1)
	} else {
		prepared, err := c.PrepareContext(ctx, query)
		if err != nil {
			return nil, false, err //nolint:wrapcheck // Preserve the driver's typed errors.
		}
		var ok bool
		if stmt, ok = prepared.(*sqlite3.SQLiteStmt); !ok {
			return nil, false, errors.Join(fmt.Errorf("SQLite driver returned %T", prepared), prepared.Close())
		}
	}
	// The driver reports a wrong argument count better than the statement.
	if stmt.NumInput() != len(args) {
		return nil, false, c.put(query, stmt)
	}
	return stmt, true, nil
}

func (c *writeCacheConn) put(query string, stmt *sqlite3.SQLiteStmt) error {
	c.writes = append(c.writes, cachedWrite{query: query, stmt: stmt})
	if len(c.writes) <= c.limit {
		return nil
	}
	oldest := c.writes[0].stmt
	c.writes = slices.Delete(c.writes, 0, 1)
	if err := oldest.Close(); err != nil {
		return fmt.Errorf("close compiled write: %w", err)
	}
	return nil
}

func (c *writeCacheConn) clear() error {
	var err error
	for _, write := range c.writes {
		err = errors.Join(err, write.stmt.Close())
	}
	c.writes = nil
	return err
}

// Match the write after the last CTE. A match inside a literal or comment
// can only put a read in the write cache.
var withWrite = regexp.MustCompile(`(?i)\)\s*(INSERT|UPDATE|DELETE)\b`)

// singleWrite reports whether query looks like one INSERT, UPDATE, DELETE, or REPLACE.
// A statement can compile only the first of several, so any semicolon, even
// inside a literal, leaves the query to the driver.
func singleWrite(query string) bool {
	if strings.Contains(query, ";") {
		return false
	}
	verb, _, _ := strings.Cut(strings.TrimLeft(query, " \t\r\n"), " ")
	verb, _, _ = strings.Cut(verb, "\n")
	switch strings.ToUpper(strings.TrimSpace(verb)) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	case "WITH":
		return withWrite.MatchString(query)
	}
	return false
}
