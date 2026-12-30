package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// emptyArchive has the current schema and no rows.
var emptyArchive = seededArchive{seed: func(*testing.T, *store.Store) {}}

// place writes a private copy to dbPath without opening it. A command that
// finds an archive there does not have to create the schema.
func (a *seededArchive) place(t *testing.T, dbPath string) {
	t.Helper()
	if a.data == nil {
		require.NoError(t, a.open(t, filepath.Join(t.TempDir(), "msgvault.db")).Close())
	}
	require.NoFileExists(t, dbPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o700))
	require.NoError(t, os.WriteFile(dbPath, a.data, 0o600))
}

// lentArchive is an open archive that one test after another starts empty.
// Opening an archive loads its whole schema, and each new store compiles every
// statement again. That is most of the time of a test that saves a few rows.
type lentArchive struct {
	store *store.Store
	// admin sees and undoes what the tests commit. Foreign keys are off, so
	// clearing a table never cascades into another.
	db            *sql.DB
	admin         *sql.Conn
	dataVersion   int64
	schemaVersion int64
	usedTables    string // names the tables that hold rows but start empty
	seeded        []seededTable
}

// seededTable is a table that does not start empty.
type seededTable struct{ changed, restore string }

// idleArchives holds the lent archives that no test is using.
var idleArchives []*lentArchive

// lendEmptyArchive returns an open, empty SQLite archive. When the test ends,
// the archive goes back to its first state for the next caller. An archive that
// cannot go back, because a test changed the schema or still holds a lock, is
// closed instead.
//
// Only the rows go back. A test that sets a field, hook, or pool limit of the
// store needs testutil.NewSQLiteTestStore. So does a test that leaves work
// running, because that work could write into the next test's archive. A
// parallel test must not call this function.
func lendEmptyArchive(t *testing.T) *store.Store {
	t.Helper()
	var archive *lentArchive
	if last := len(idleArchives) - 1; last >= 0 {
		archive, idleArchives = idleArchives[last], idleArchives[:last]
	} else {
		archive = openLentArchive(t)
	}
	// Cleanup runs after t.Context() is canceled.
	ctx := context.WithoutCancel(t.Context())
	t.Cleanup(func() {
		if err := archive.reset(ctx); err == nil {
			idleArchives = append(idleArchives, archive)
			return
		}
		require.NoError(t, errors.Join(archive.admin.Close(), archive.db.Close(), archive.store.Close()))
	})
	return archive.store
}

// lendTestArchive is lendEmptyArchive for tests that also run on PostgreSQL.
func lendTestArchive(t *testing.T) *store.Store {
	t.Helper()
	if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		return testutil.NewTestStore(t)
	}
	return lendEmptyArchive(t)
}

func openLentArchive(t *testing.T) *lentArchive {
	t.Helper()
	require := require.New(t)
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "lent-archive-") //nolint:usetesting // The archive outlives this test. TestMain removes GOTMPDIR.
	require.NoError(err)
	path := filepath.Join(dir, "msgvault.db")
	emptyArchive.place(t, path)
	ctx := context.WithoutCancel(t.Context())
	archive := &lentArchive{}
	archive.store, err = store.OpenForTest(ctx, path)
	require.NoError(err)
	archive.db, err = sql.Open(sqliteutil.DriverName(), path+"?_busy_timeout=1000&_foreign_keys=OFF&_synchronous=OFF")
	require.NoError(err)
	archive.admin, err = archive.db.Conn(ctx)
	require.NoError(err)

	// Full-text tables keep their rows in shadow tables.
	tables, err := archive.names(ctx, `SELECT name FROM pragma_table_list
		WHERE schema = 'main' AND type IN ('table', 'virtual') AND name <> 'sqlite_schema' ORDER BY type = 'virtual', name`)
	require.NoError(err)
	var empty []string
	for _, table := range tables {
		var used bool
		require.NoError(archive.admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "`+table+`")`).Scan(&used), table)
		if !used {
			empty = append(empty, fmt.Sprintf(`SELECT '%[1]s' WHERE EXISTS (SELECT 1 FROM "%[1]s")`, table))
			continue
		}
		columns, err := archive.names(ctx, `SELECT name FROM pragma_table_info('`+table+`')`)
		require.NoError(err)
		list := `"` + strings.Join(columns, `", "`) + `"`
		_, err = archive.admin.ExecContext(ctx, fmt.Sprintf(`CREATE TEMP TABLE "first_%[1]s" AS SELECT %[2]s FROM main."%[1]s"`, table, list))
		require.NoError(err)
		archive.seeded = append(archive.seeded, seededTable{
			changed: fmt.Sprintf(`SELECT (SELECT COUNT(*) FROM main."%[1]s") <> (SELECT COUNT(*) FROM temp."first_%[1]s")
				OR EXISTS (SELECT %[2]s FROM main."%[1]s" EXCEPT SELECT %[2]s FROM temp."first_%[1]s")`, table, list),
			restore: fmt.Sprintf(`DELETE FROM main."%[1]s"; INSERT INTO main."%[1]s" (%[2]s) SELECT %[2]s FROM temp."first_%[1]s"`, table, list),
		})
	}
	archive.usedTables = strings.Join(empty, " UNION ALL ")
	require.NoError(archive.readVersions(ctx, &archive.dataVersion, &archive.schemaVersion))
	return archive
}

func (a *lentArchive) names(ctx context.Context, query string) ([]string, error) {
	rows, err := a.admin.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// readVersions reports whether another connection committed, and whether the
// schema is still the one that the archive opened with.
func (a *lentArchive) readVersions(ctx context.Context, data, schema *int64) error {
	return errors.Join(
		a.admin.QueryRowContext(ctx, `PRAGMA data_version`).Scan(data),
		a.admin.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(schema),
	)
}

func (a *lentArchive) reset(ctx context.Context) error {
	var data, schema int64
	if err := a.readVersions(ctx, &data, &schema); err != nil {
		return err
	}
	if schema != a.schemaVersion {
		return errors.New("the test changed the schema")
	}
	if data == a.dataVersion {
		return nil
	}
	if err := a.checkSyncLocks(ctx); err != nil {
		return err
	}
	if _, err := a.admin.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	if err := a.restoreRows(ctx); err != nil {
		_, rollbackErr := a.admin.ExecContext(ctx, `ROLLBACK`)
		return errors.Join(err, rollbackErr)
	}
	if _, err := a.admin.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	return a.readVersions(ctx, &a.dataVersion, &schema)
}

// checkSyncLocks fails when the test left a sync running. The store keeps that
// source ID locked, and the next test's first source would get the same ID.
func (a *lentArchive) checkSyncLocks(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	sources, err := a.store.ListSources("")
	if err != nil {
		return err
	}
	for _, source := range sources {
		execution, err := a.store.AcquireSyncExecutionContext(ctx, source.ID)
		if err != nil {
			return err
		}
		if err := execution.Release(); err != nil {
			return err
		}
	}
	return nil
}

func (a *lentArchive) restoreRows(ctx context.Context) error {
	// Triggers record a delete in other tables, so go on until nothing changes.
	for range 5 {
		used, err := a.names(ctx, a.usedTables)
		if err != nil {
			return err
		}
		for _, table := range used {
			if _, err := a.admin.ExecContext(ctx, `DELETE FROM "`+table+`"`); err != nil {
				return err
			}
		}
		settled := len(used) == 0
		for _, table := range a.seeded {
			var changed bool
			if err := a.admin.QueryRowContext(ctx, table.changed).Scan(&changed); err != nil {
				return err
			}
			if changed {
				settled = false
				if _, err := a.admin.ExecContext(ctx, table.restore); err != nil {
					return err
				}
			}
		}
		if settled {
			return nil
		}
	}
	return errors.New("tables keep changing while they are cleared")
}

// archiveRows returns every row of every table except planner statistics.
func archiveRows(t *testing.T, st *store.Store) map[string][]string {
	t.Helper()
	found := map[string][]string{}
	var tables []string
	collect := func(query string, add func(values []string)) {
		rows, err := st.DB().QueryContext(t.Context(), query)
		require.NoError(t, err, query)
		defer func() { require.NoError(t, rows.Close()) }()
		columns, err := rows.Columns()
		require.NoError(t, err)
		for rows.Next() {
			raw := make([]sql.RawBytes, len(columns))
			targets := make([]any, len(columns))
			for i := range raw {
				targets[i] = &raw[i]
			}
			require.NoError(t, rows.Scan(targets...))
			values := make([]string, len(raw))
			for i := range raw {
				values[i] = string(raw[i])
			}
			add(values)
		}
		require.NoError(t, rows.Err())
	}
	collect(`SELECT name FROM pragma_table_list WHERE schema = 'main' AND type IN ('table', 'virtual') AND name NOT LIKE 'sqlite_stat%'`,
		func(values []string) { tables = append(tables, values[0]) })
	for _, table := range tables {
		collect(`SELECT * FROM "`+table+`"`, func(values []string) { found[table] = append(found[table], fmt.Sprintf("%q", values)) })
	}
	return found
}

func TestLentArchiveStartsEmpty(t *testing.T) {
	unused := idleArchives
	idleArchives = nil
	t.Cleanup(func() { idleArchives = append(idleArchives, unused...) })

	var lent *store.Store
	var first map[string][]string
	t.Run("use", func(t *testing.T) {
		lent = lendEmptyArchive(t)
		first = archiveRows(t, lent)
		_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), lent, "archive@example.test", "message", "Subject", "Body")
		require.NoError(t, err)
		participant, err := lent.EnsureParticipant("person@example.test", "Person", "example.test")
		require.NoError(t, err)
		_, _, err = lent.CreatePersonFromParticipant(participant)
		require.NoError(t, err)
		alias, err := lent.EnsureParticipant("alias@example.test", "Alias", "example.test")
		require.NoError(t, err)
		_, err = lent.LinkParticipants(participant, alias)
		require.NoError(t, err)
		source, err := lent.GetOrCreateSource("gmail", "archive@example.test")
		require.NoError(t, err)
		require.NoError(t, lent.AddAccountIdentity(source.ID, "archive@example.test", "manual"))
		_, err = lent.DB().ExecContext(t.Context(), `DELETE FROM attribute_definitions`)
		require.NoError(t, err)
	})
	t.Run("reuse", func(t *testing.T) {
		again := lendEmptyArchive(t)
		require.Same(t, lent, again)
		assert.Equal(t, first, archiveRows(t, again))
	})
	t.Run("running sync", func(t *testing.T) {
		t.Run("leave", func(t *testing.T) {
			st := lendEmptyArchive(t)
			source, err := st.GetOrCreateSource("gmail", "archive@example.test")
			require.NoError(t, err)
			_, err = st.StartSync(source.ID, "full")
			require.NoError(t, err)
		})
		assert.Empty(t, idleArchives, "an archive with a running sync must not be lent again")
	})
}
