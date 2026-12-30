//go:build cgo

package testutil

/*
// Use SQLite's stable API without requiring system SQLite headers.
extern int sqlite3_db_config(void*, int, ...);
#define SQLITE_DBCONFIG_ENABLE_TRIGGER 1003

static int disable_triggers(void *db) {
	return sqlite3_db_config(db, SQLITE_DBCONFIG_ENABLE_TRIGGER, 0, (int*)0);
}
*/
import "C"

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
)

// sqliteReuse holds the archives that finished tests handed back. Opening an
// archive parses the whole schema on every connection and compiles each
// statement again, which costs more than most tests do with it.
var sqliteReuse struct {
	mu   sync.Mutex
	dir  string // set while a package reuses archives
	all  bool   // NewTestStore and NewSQLiteTestStore reuse them too
	next int
	idle []*reusableSQLiteStore
}

// reusableSQLiteStore is an open archive in its own directory.
type reusableSQLiteStore struct {
	store     *store.Store
	db        *sql.DB // differs from store.DB() after a test replaced it
	path      string
	schema    int    // schema version of a new archive
	statistic string // query planner statistics of a new archive
	settings  string // settings of a new connection
	restorer  *sqliteRestorer
}

// ReuseSQLiteStores runs the tests of m so that NewTestStore and
// NewSQLiteTestStore hand out the archives of finished tests again. A test
// still gets the content of a new archive, row IDs included. Call it from
// TestMain. A test that installs a hook on a connection must disarm it, since
// nothing can tell that a connection has one.
func ReuseSQLiteStores(m *testing.M) int {
	dir, err := os.MkdirTemp("", "msgvault-sqlite-reuse-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create directory for reused archives:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	defer func() {
		for _, archive := range sqliteReuse.idle {
			_ = archive.close()
		}
	}()
	sqliteReuse.dir, sqliteReuse.all = dir, true
	return m.Run()
}

// AllowSQLiteStoreReuse lets NewReusedSQLiteTestStore keep its archives in dir,
// which the caller creates and removes. Other test stores stay new. Use it from
// TestMain in a package where some tests leave work running after they end,
// because that work could write into the archive of the next test.
func AllowSQLiteStoreReuse(dir string) { sqliteReuse.dir = dir }

// NewReusedSQLiteTestStore is NewSQLiteTestStore on the archive of a finished
// test. The caller must not leave work running that uses the store.
func NewReusedSQLiteTestStore(t *testing.T) *store.Store {
	t.Helper()
	if st := reusedSQLiteStore(t); st != nil {
		return st
	}
	return NewSQLiteTestStore(t)
}

// reusedByDefault is reusedSQLiteStore in a package that reuses all archives.
func reusedByDefault(t *testing.T) *store.Store {
	t.Helper()
	if !sqliteReuse.all {
		return nil
	}
	return reusedSQLiteStore(t)
}

// reusedSQLiteStore returns the archive of a finished test with the content of
// a new one, or a new archive that a later test can reuse. It returns nil when
// the package does not reuse archives.
func reusedSQLiteStore(t *testing.T) *store.Store {
	t.Helper()
	// Clocks in a synctest bubble start in 2000. A pool that outlives the
	// bubble must not start goroutines in it.
	if sqliteReuse.dir == "" || time.Now().UTC().Year() == 2000 {
		return nil
	}
	archive := takeSQLiteStore(t)
	t.Cleanup(func() {
		// Cleanup runs after t.Context() is canceled.
		ctx := context.WithoutCancel(t.Context())
		if !t.Failed() && archive.unchanged(ctx) {
			sqliteReuse.mu.Lock()
			defer sqliteReuse.mu.Unlock()
			sqliteReuse.idle = append(sqliteReuse.idle, archive)
			return
		}
		_ = archive.close()
		_ = os.RemoveAll(filepath.Dir(archive.path))
	})
	assignFreshArchiveUID(t, archive.store)
	return archive.store
}

func takeSQLiteStore(t *testing.T) *reusableSQLiteStore {
	t.Helper()
	template, err := sqliteTemplateBytes(t.Context())
	require.NoError(t, err, "build sqlite template")
	templatePath := filepath.Join(sqliteReuse.dir, "template.db")

	sqliteReuse.mu.Lock()
	if sqliteReuse.next == 0 {
		err = os.WriteFile(templatePath, template, 0o600)
	}
	sqliteReuse.next++
	number := sqliteReuse.next
	var archive *reusableSQLiteStore
	if last := len(sqliteReuse.idle) - 1; last >= 0 {
		archive, sqliteReuse.idle = sqliteReuse.idle[last], sqliteReuse.idle[:last]
	}
	sqliteReuse.mu.Unlock()
	require.NoError(t, err, "write sqlite template")

	if archive != nil {
		if archive.restorer == nil {
			archive.restorer, err = newSQLiteRestorer(t.Context(), archive.path, templatePath)
			require.NoError(t, err, "prepare to restore sqlite template")
		}
		require.NoError(t, archive.restorer.restore(t.Context()), "restore sqlite template")
		archive.store, err = archive.store.RenewForTest(t.Context())
		require.NoError(t, err, "renew store")
		return archive
	}

	path := filepath.Join(sqliteReuse.dir, fmt.Sprintf("archive-%d", number), "test.db")
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o700), "create sqlite fixture directory")
	require.NoError(t, os.WriteFile(path, template, 0o600), "clone sqlite template")
	st, err := store.OpenForTest(t.Context(), path)
	require.NoError(t, err, "open store")
	archive = &reusableSQLiteStore{store: st, db: st.DB(), path: path}
	archive.schema, archive.statistic, err = sqliteSchemaState(t.Context(), st.DB())
	require.NoError(t, err, "read schema state")
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err, "open connection")
	defer func() { _ = conn.Close() }()
	archive.settings, err = sqliteConnectionSettings(t.Context(), conn)
	require.NoError(t, err, "read connection settings")
	return archive
}

// unchanged reports whether restore can undo everything a test did to the
// archive. It is false after a test closed the store, left a query open, or
// changed the schema, a connection setting or the files next to the database.
func (a *reusableSQLiteStore) unchanged(ctx context.Context) bool {
	db := a.store.DB()
	// A query would wait forever if the test left the only connection in use.
	if db != a.db || db.Stats().InUse != 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	schema, statistic, err := sqliteSchemaState(ctx, db)
	if err != nil || schema != a.schema || statistic != a.statistic {
		return false
	}
	files, err := os.ReadDir(filepath.Dir(a.path))
	if err != nil {
		return false
	}
	for _, file := range files {
		suffix, ok := strings.CutPrefix(file.Name(), filepath.Base(a.path))
		if !ok || suffix != "" && suffix != "-wal" && suffix != "-shm" && !strings.HasSuffix(suffix, ".lock") {
			return false
		}
	}
	// Holding every connection at once visits each of them.
	for range db.Stats().OpenConnections {
		conn, err := db.Conn(ctx)
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		if settings, err := sqliteConnectionSettings(ctx, conn); err != nil || settings != a.settings {
			return false
		}
	}
	return true
}

// close closes the database without the maintenance of Store.Close, because
// nothing reads the archive again.
func (a *reusableSQLiteStore) close() error {
	err := a.store.CloseForTest()
	if a.restorer != nil {
		err = errors.Join(err, a.restorer.close())
	}
	return err
}

func sqliteSchemaState(ctx context.Context, db *sql.DB) (schema int, statistic string, err error) {
	if err := db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schema); err != nil {
		return 0, "", err
	}
	var analyzed bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'sqlite_stat1')").Scan(&analyzed); err != nil || !analyzed {
		return schema, "", err
	}
	err = db.QueryRowContext(ctx, `SELECT COALESCE(group_concat(tbl || ' ' || COALESCE(idx, '') || ' ' || COALESCE(stat, ''), char(10)), '') FROM sqlite_stat1`).Scan(&statistic)
	return schema, statistic, err
}

func sqliteConnectionSettings(ctx context.Context, conn *sql.Conn) (string, error) {
	// Reading defer_foreign_keys would stop the connection from reusing compiled
	// writes. It ends with its transaction, so it cannot reach another test.
	var settings strings.Builder
	for _, name := range []string{
		"foreign_keys", "ignore_check_constraints", "recursive_triggers", "query_only",
		"synchronous", "busy_timeout", "writable_schema", "wal_autocheckpoint", "journal_size_limit", "cache_size", "journal_mode",
	} {
		var value string
		if err := conn.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value); err != nil {
			return "", fmt.Errorf("read %s: %w", name, err)
		}
		fmt.Fprintf(&settings, "%s=%s ", name, value)
	}
	var temporary, attached int
	err := conn.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sqlite_temp_schema),
		(SELECT COUNT(*) FROM pragma_database_list WHERE name NOT IN ('main', 'temp'))`).Scan(&temporary, &attached)
	fmt.Fprintf(&settings, "temporary=%d attached=%d", temporary, attached)
	return settings.String(), err
}

// sqliteRestorer empties the tables of one archive and puts the rows of a new
// archive back. It has its own connection, because it runs without triggers
// and foreign keys. The connections of the store see its commit as they would
// a write by another process, and keep their schema and compiled statements.
type sqliteRestorer struct {
	db     *sql.DB
	conn   *sql.Conn
	filled string            // tells for each of tables whether it has rows
	tables []string          // tables that are empty in a new archive
	seeds  map[string]string // copies the rows of the other tables, by table
}

func newSQLiteRestorer(ctx context.Context, path, templatePath string) (_ *sqliteRestorer, err error) {
	db, err := sql.Open(sqliteutil.DriverName(), path+"?_synchronous=OFF&_foreign_keys=OFF&_busy_timeout=30000&_stmt_cache_size=500")
	if err != nil {
		return nil, err
	}
	r := &sqliteRestorer{db: db, seeds: map[string]string{}}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.close())
		}
	}()
	if r.conn, err = db.Conn(ctx); err != nil {
		return nil, err
	}
	if err := r.conn.Raw(disableSQLiteTriggers); err != nil {
		return nil, err
	}
	if _, err := r.conn.ExecContext(ctx, "ATTACH DATABASE ? AS template", templatePath); err != nil {
		return nil, err
	}
	// Tests that change the planner statistics do not hand their archive back.
	rows, err := r.conn.QueryContext(ctx, `SELECT t.name, group_concat('"' || c.name || '"')
		FROM template.sqlite_schema t JOIN pragma_table_xinfo(t.name, 'template') c
		WHERE t.type = 'table' AND t.sql NOT LIKE 'CREATE VIRTUAL TABLE%' AND t.name <> 'sqlite_stat1' AND c.hidden = 0
		GROUP BY t.name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns := map[string]string{}
	for rows.Next() {
		var table, names string
		if err := rows.Scan(&table, &names); err != nil {
			return nil, err
		}
		columns[table] = names
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var filled []string
	for table, names := range columns {
		var seeded bool
		if err := r.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM template."`+table+`")`).Scan(&seeded); err != nil {
			return nil, err
		}
		if seeded {
			r.seeds[table] = fmt.Sprintf(`INSERT INTO main.%[1]q (%[2]s) SELECT %[2]s FROM template.%[1]q`, table, names)
			continue
		}
		r.tables = append(r.tables, table)
		filled = append(filled, `EXISTS (SELECT 1 FROM main."`+table+`")`)
	}
	r.filled = "SELECT " + strings.Join(filled, ", ")
	return r, nil
}

func (r *sqliteRestorer) restore(ctx context.Context) error {
	filled := make([]bool, len(r.tables))
	targets := make([]any, len(filled))
	for i := range filled {
		targets[i] = &filled[i]
	}
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, r.filled).Scan(targets...); err != nil {
		return err
	}
	for i, table := range r.tables {
		if !filled[i] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM main."`+table+`"`); err != nil {
			return fmt.Errorf("empty %s: %w", table, err)
		}
	}
	for table, insert := range r.seeds {
		if _, err := tx.ExecContext(ctx, `DELETE FROM main."`+table+`"`); err != nil {
			return fmt.Errorf("empty %s: %w", table, err)
		}
		if _, err := tx.ExecContext(ctx, insert); err != nil {
			return fmt.Errorf("seed %s: %w", table, err)
		}
	}
	return tx.Commit()
}

func (r *sqliteRestorer) close() error {
	var err error
	if r.conn != nil {
		err = r.conn.Close()
	}
	return errors.Join(err, r.db.Close())
}

// disableSQLiteTriggers sets an option that go-sqlite3 has no function for.
func disableSQLiteTriggers(driverConn any) error {
	conn, ok := sqliteutil.SQLiteConnection(driverConn)
	if !ok {
		return fmt.Errorf("SQLite driver returned %T", driverConn)
	}
	db := reflect.ValueOf(conn).Elem().FieldByName("db").UnsafePointer()
	if rc := C.disable_triggers(db); rc != 0 {
		return fmt.Errorf("disable triggers: SQLite error %d", int(rc))
	}
	return nil
}
