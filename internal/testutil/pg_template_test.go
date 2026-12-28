package testutil

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// requirePostgresTestURL returns the configured PostgreSQL test URL, skipping
// the calling test when MSGVAULT_TEST_DB is unset or points at SQLite.
func requirePostgresTestURL(t *testing.T) string {
	t.Helper()
	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(testDB, "postgres://") && !strings.HasPrefix(testDB, "postgresql://") {
		t.Skip("PostgreSQL-only: set MSGVAULT_TEST_DB to a postgres:// URL")
	}
	return testDB
}

// requireTemplate returns this binary's template, skipping the calling test
// when fixtures are on the per-schema path instead: cloning switched off, or
// a role that cannot CREATE DATABASE. The contracts below are the template's.
func requireTemplate(t *testing.T, dbURL string) *pgTemplate {
	t.Helper()
	if os.Getenv(templateDisableEnv) == "0" {
		t.Skip("template cloning is switched off")
	}
	tmpl := templateFor(dbURL)
	if err := tmpl.ensure(); errors.Is(err, errTemplateUnavailable) {
		t.Skipf("template cloning unavailable on this server: %v", err)
	} else {
		require.NoError(t, err, "build PostgreSQL test template")
	}
	return tmpl
}

// currentSchemaOf reports the schema a store's connections resolve unqualified
// names against.
func currentSchemaOf(t *testing.T, st *store.Store) string {
	t.Helper()
	var name string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&name), "select current_schema")
	return name
}

// countSources reports how many rows the store's sources table holds. A fresh
// fixture has none; a fixture that shares a database with another test does
// not.
func countSources(t *testing.T, st *store.Store) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM sources").Scan(&count), "count sources")
	return count
}

// currentDatabaseOf reports the database a store's connections are attached
// to, which is the per-test clone the fixture handed it.
func currentDatabaseOf(t *testing.T, st *store.Store) string {
	t.Helper()
	var name string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT current_database()").Scan(&name), "select current_database")
	return name
}

// databaseExists reports whether a database of the given name is present.
func databaseExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var count int
	require.NoError(t,
		db.QueryRowContext(t.Context(), "SELECT count(*) FROM pg_database WHERE datname = $1", name).Scan(&count),
		"count pg_database rows")
	return count > 0
}

// TestPostgresFixturesGetPrivateEmptyDatabases locks the fixture contract:
// two fixtures in one binary get different databases, each starts empty, and
// writes through one are invisible to the other.
func TestPostgresFixturesGetPrivateEmptyDatabases(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requireTemplate(t, requirePostgresTestURL(t))

	first := NewTestStore(t)
	second := NewTestStore(t)

	assert.NotEqual(currentDatabaseOf(t, first), currentDatabaseOf(t, second), "fixtures must not share a database")
	assert.Equal(0, countSources(t, first), "first fixture starts empty")
	assert.Equal(0, countSources(t, second), "second fixture starts empty")

	_, err := first.GetOrCreateSource("gmail", "isolation@example.com")
	require.NoError(err, "write through the first fixture")

	assert.Equal(1, countSources(t, first), "write lands in the first fixture")
	assert.Equal(0, countSources(t, second), "write must not leak into the second fixture")
}

// TestPostgresFixtureDatabaseDroppedAfterCleanup proves the claiming test owns
// removal of the clone it was handed.
func TestPostgresFixtureDatabaseDroppedAfterCleanup(t *testing.T) {
	require := require.New(t)
	dbURL := requirePostgresTestURL(t)
	requireTemplate(t, dbURL)

	adminDB, err := pgAdminDB(dbURL)
	require.NoError(err, "open admin connection")

	var database string
	t.Run("owner", func(t *testing.T) {
		database = currentDatabaseOf(t, NewTestStore(t))
	})

	require.NotEmpty(database, "subtest recorded its database")
	require.Eventually(func() bool {
		var exists bool
		err := adminDB.QueryRowContext(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", database).Scan(&exists)
		return err == nil && !exists
	}, time.Minute, 100*time.Millisecond, "clone is gone after the owning test's cleanup")

	// The worker captured the original channel before dropping the first clone.
	originalDrops := cloneDrops
	fullDrops := make(chan cloneDrop, cap(originalDrops))
	for range cap(fullDrops) {
		fullDrops <- cloneDrop{}
	}
	cloneDrops = fullDrops
	t.Cleanup(func() { cloneDrops = originalDrops })
	t.Run("full queue", func(sub *testing.T) {
		database = currentDatabaseOf(sub, NewTestStore(sub))
	})
	cloneDrops = originalDrops
	require.NotEmpty(database)
	t.Cleanup(func() { dropOwnedDatabase(context.WithoutCancel(t.Context()), adminDB, database) })
	require.True(databaseExists(t, adminDB, database), "overflow clone remains for the next sweep")
}

func TestPostgresCloneDropsRecoverFromStalledHandshake(t *testing.T) {
	dbURL := requirePostgresTestURL(t)
	tmpl := requireTemplate(t, dbURL)
	admin, err := pgAdminDB(dbURL)
	require.NoError(t, err)
	var clones []string
	for range 2 {
		name, err := tmpl.clone(t.Context())
		require.NoError(t, err)
		clones = append(clones, name)
		t.Cleanup(func() { dropOwnedDatabase(context.WithoutCancel(t.Context()), admin, name) })
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	cloneDrops <- cloneDrop{dbURL: "postgres://test@" + listener.Addr().String() + "/test?sslmode=disable", name: "msgvault_tc_12345678_1234567890abcdef_1234567890abcdef"}
	select {
	case conn := <-accepted:
		t.Cleanup(func() { _ = conn.Close() })
	case <-time.After(10 * time.Second):
		require.FailNow(t, "worker did not connect")
	}
	next, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = next.Close() })
	nextAccepted := make(chan struct{})
	go func() {
		conn, err := next.Accept()
		if err == nil {
			_ = conn.Close()
			close(nextAccepted)
		}
	}()
	cloneDrops <- cloneDrop{dbURL: "postgres://test@" + next.Addr().String() + "/test?sslmode=disable", name: "msgvault_tc_12345678_1234567890abcdef_1234567890abcdef"}
	for _, name := range clones {
		cloneDrops <- cloneDrop{dbURL: dbURL, name: name}
	}
	select {
	case <-nextAccepted:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "worker did not advance after the stalled handshake")
	}
	// The server side of the stalled handshake stays open during recovery.
	require.Eventually(t, func() bool {
		for _, name := range clones {
			var exists bool
			err := admin.QueryRowContext(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists)
			if err != nil || exists {
				return false
			}
		}
		return true
	}, time.Minute, 100*time.Millisecond, "worker must drop healthy clones after the stalled handshake")
}

func TestCloneDropFailureIsLogged(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	name := "msgvault_tc_87654321_fedcba0987654321_fedcba0987654321"
	session, err := sql.Open("pgx", "postgres://test@"+address+"/test?sslmode=disable")
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	dropCloneLogged(session, name, logger)

	var record map[string]any
	require.NoError(t, json.Unmarshal(logged.Bytes(), &record))
	assert.Equal(t, "WARN", record["level"])
	assert.Equal(t, name, record["database"])
	assert.NotEmpty(t, record["error"])
}

// TestPostgresFixtureIssuesNoDDLOnceTemplateExists is the invariant that
// decides the fixture's shape. Several tests capture slog.Default() and assert
// over the whole buffer, so fixture store queries must not include schema DDL.
func TestPostgresFixtureIssuesNoDDLOnceTemplateExists(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requireTemplate(t, requirePostgresTestURL(t))

	sqltrace.Configure(sqltrace.Options{FullTrace: true, MaxStmtChars: 10_000})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })
	var logged bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	fixture := NewTestStore(t)
	for i := range 20 {
		_, err := fixture.GetOrCreateSource("gmail", fmt.Sprintf("quiet-%d@example.test", i))
		require.NoError(err, "write through the fixture")
	}

	trace := strings.ToLower(logged.String())
	require.Contains(trace, "sources", "the capture observed this test's own queries")
	assert.NotContains(trace, "create table", "fixture setup must clone the template, not replay the schema")
	assert.NotContains(trace, "create index", "fixture setup must clone the template, not replay the schema")
}

// TestNewTestStoreFallsBackWhenTemplatesDisabled covers the path a server
// without CREATEDB takes: the fixture creates its own schema in the configured
// database and behaves exactly as before templates existed.
func TestNewTestStoreFallsBackWhenTemplatesDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requirePostgresTestURL(t)
	t.Setenv(templateDisableEnv, "0")

	st := NewTestStore(t)

	assert.Truef(strings.HasPrefix(currentSchemaOf(t, st), "msgvault_test_"),
		"the fallback path creates its own schema, got %q", currentSchemaOf(t, st))
	assert.Equal(0, countSources(t, st), "fallback fixture starts empty")

	_, err := st.GetOrCreateSource("gmail", "fallback@example.com")
	require.NoError(err, "write through the fallback fixture")
	assert.Equal(1, countSources(t, st), "fallback fixture is writable")
}

// A server that is still starting up fails one template build. The next
// fixture must build the template again instead of sending every later fixture
// down the per-schema path, which replays the whole schema per test and made a
// filtered store run outlast its 45-minute timeout.
func TestTemplateBuildRetriesAfterServerStartupFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	startingUp := &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}
	builds := 0
	tmpl := &pgTemplate{dbURL: "postgres://unused", build: func(string) (string, string, *sql.Conn, error) {
		builds++
		if builds == 1 {
			return "", "", nil, fmt.Errorf("configured database name: %w", startingUp)
		}
		return "0123abcd", "0123456789abcdef", nil, nil
	}}

	err := tmpl.ensure()
	require.ErrorIs(err, startingUp, "the fixture that met the starting server reports why")
	require.NotErrorIs(err, errTemplateUnavailable, "a starting server says nothing about CREATEDB")

	require.NoError(tmpl.ensure(), "the next fixture builds the template")
	assert.Equal(2, builds)
	assert.Equal("msgvault_tt_0123abcd_0123456789abcdef", tmpl.name())
}

// A role without CREATEDB cannot build a template at all, so that answer is
// kept: later fixtures go straight to the per-schema path without asking again.
func TestTemplateBuildRemembersMissingCreateDatabasePrivilege(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	denied := &pgconn.PgError{Code: "42501", Message: "permission denied to create database"}
	builds := 0
	tmpl := &pgTemplate{dbURL: "postgres://unused", build: func(string) (string, string, *sql.Conn, error) {
		builds++
		return "", "", nil, fmt.Errorf("create template database: %w", denied)
	}}

	require.ErrorIs(tmpl.ensure(), errTemplateUnavailable)
	require.ErrorIs(tmpl.ensure(), errTemplateUnavailable)
	assert.Equal(1, builds, "the server is asked once")
}

// createOwnedDatabaseForTest creates a database shaped like one of ours and
// registers its removal, so a test can stage databases for the sweep without
// leaking them on failure.
func createOwnedDatabaseForTest(t *testing.T, admin *sql.DB, name string) {
	t.Helper()
	_, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoErrorf(t, err, "create database %s", name)
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { dropOwnedDatabase(context.WithoutCancel(t.Context()), admin, name) })
}

// TestSweepReclaimsOnlyUnownedTemplates covers the sweep's ownership rule: a
// template whose owner session is gone is reclaimed together with its clones;
// one whose lock is still held — by another running binary, or by this one —
// is left alone; and one from another scope is never judged at all, because
// its owner's lock lives in a database this sweep cannot observe.
func TestSweepReclaimsOnlyUnownedTemplates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbURL := requirePostgresTestURL(t)
	ctx := t.Context()

	// Sibling test binaries sweep the configured database's scope too. Use a
	// private database so they cannot claim the staged orphans before this test.
	parent := requireTemplate(t, dbURL)
	parentAdmin, err := pgAdminDB(dbURL)
	require.NoError(err, "open parent admin connection")
	privateDB, err := parent.clone(ctx)
	require.NoError(err, "clone private lock scope")
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { dropOwnedDatabase(context.WithoutCancel(t.Context()), parentAdmin, privateDB) })
	dbURL = withDatabase(dbURL, privateDB)

	admin, err := pgAdminDB(dbURL)
	require.NoError(err, "open admin connection")
	t.Cleanup(func() { _ = admin.Close() })

	// This binary's own template first: building it sweeps, and the staged
	// databases below must be judged by the sweep under test, not that one.
	own := requireTemplate(t, dbURL)
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		dropOwnedDatabase(context.WithoutCancel(t.Context()), admin, own.name())
		_, _ = own.owner.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", templateLockKey(own.token))
		_ = own.owner.Close()
	})

	deadToken, err := newTemplateToken()
	require.NoError(err, "dead owner token")
	dead := templateDBPrefix + own.scope + "_" + deadToken
	deadClone := cloneDBPrefix + own.scope + "_" + deadToken + "_" + deadToken
	createOwnedDatabaseForTest(t, admin, dead)
	createOwnedDatabaseForTest(t, admin, deadClone)

	// A live owner elsewhere: its lock is held on a session that outlives the
	// sweep, exactly as a running sibling binary holds its own.
	liveToken, err := newTemplateToken()
	require.NoError(err, "live owner token")
	live := templateDBPrefix + own.scope + "_" + liveToken
	createOwnedDatabaseForTest(t, admin, live)

	// A template from a run configured against another database on this
	// server. Nobody holds its lock here, and that is exactly why the sweep
	// must not read anything into it.
	foreignScope := "0123abcd"
	if foreignScope == own.scope {
		foreignScope = "abcd0123"
	}
	foreignToken, err := newTemplateToken()
	require.NoError(err, "foreign owner token")
	foreign := templateDBPrefix + foreignScope + "_" + foreignToken
	createOwnedDatabaseForTest(t, admin, foreign)
	holder, err := admin.Conn(ctx)
	require.NoError(err, "pin holder session")
	_, err = holder.ExecContext(ctx, "SELECT pg_advisory_lock($1)", templateLockKey(liveToken))
	require.NoError(err, "hold the live owner's lock")
	t.Cleanup(func() {
		_, _ = holder.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", templateLockKey(liveToken))
		_ = holder.Close()
	})

	dropped, err := sweepOrphanTemplates(ctx, admin, own.scope)
	require.NoError(err, "sweep")

	assert.Contains(dropped, dead, "sweep reclaims the dead owner's template")
	assert.Contains(dropped, deadClone, "sweep reclaims the dead owner's clone")
	assert.False(databaseExists(t, admin, dead), "dead owner's template is gone")
	assert.False(databaseExists(t, admin, deadClone), "dead owner's clone is gone")
	assert.True(databaseExists(t, admin, live), "a live owner's template survives")
	assert.True(databaseExists(t, admin, own.name()), "this binary's own template survives")
	assert.NotContains(dropped, foreign, "sweep never judges another scope's template")
	assert.True(databaseExists(t, admin, foreign), "another scope's template survives")
}

// TestDropOwnedDatabaseIgnoresForeignNames is the safety gate on every DROP
// DATABASE this package issues: only names it generated can reach SQL.
func TestDropOwnedDatabaseIgnoresForeignNames(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbURL := requirePostgresTestURL(t)

	admin, err := pgAdminDB(dbURL)
	require.NoError(err, "open admin connection")

	var configured string
	require.NoError(admin.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&configured), "configured database")
	// Not through createOwnedDatabaseForTest: its cleanup is the function under
	// test, which must refuse this name, so the test drops it directly.
	lookalike := templateDBPrefix + "lookalike"
	_, err = admin.ExecContext(t.Context(), "DROP DATABASE IF EXISTS "+lookalike)
	require.NoError(err, "clear a leftover lookalike")
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+lookalike)
	require.NoError(err, "create lookalike database")
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE IF EXISTS "+lookalike)
	})

	dropOwnedDatabase(t.Context(), admin, configured)
	dropOwnedDatabase(t.Context(), admin, lookalike)

	assert.True(databaseExists(t, admin, configured), "the configured database can never be a target")
	assert.True(databaseExists(t, admin, lookalike), "a name outside the generated shape is never dropped")
}

const synctestFirstStoreChildEnv = "MSGVAULT_TEST_SYNCTEST_FIRST_STORE_CHILD"

// TestPostgresNewTestStoreInsideSynctestBubble proves the first PostgreSQL
// fixture in a fresh test binary can open inside a synctest bubble without
// binding pgAdminDB's connectionOpener or net's lazy resolverConfig semaphore
// to that bubble.
func TestPostgresNewTestStoreInsideSynctestBubble(t *testing.T) {
	dbURL := requirePostgresTestURL(t)
	if os.Getenv(synctestFirstStoreChildEnv) == "" {
		executable, err := os.Executable()
		require.NoError(t, err, "locate test binary")
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestPostgresNewTestStoreInsideSynctestBubble$", "-test.count=1")
		cmd.Env = append(os.Environ(), synctestFirstStoreChildEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "fresh-process synctest fixture failed:\n%s", output)
		return
	}

	var firstDB string
	synctest.Test(t, func(t *testing.T) {
		st := NewTestStore(t)
		_, err := st.GetOrCreateSource("gmail", "synctest-bubble@example.com")
		require.NoError(t, err)
		firstDB = currentDatabaseOf(t, st)
	})

	// Follow with an outside-bubble fixture and wait for the background clone
	// dropper to dial and drop the first clone, exercising both pgAdminDB and
	// net's resolverConfig from outside the exited bubble.
	second := NewTestStore(t)
	_, err := second.GetOrCreateSource("gmail", "outside-bubble@example.com")
	require.NoError(t, err)

	if _, _, ok := ownedDatabaseParts(firstDB); !ok {
		return
	}
	admin, err := pgAdminDB(dbURL)
	require.NoError(t, err, "open admin connection")
	require.Eventually(t, func() bool {
		return !databaseExists(t, admin, firstDB)
	}, time.Minute, 100*time.Millisecond, "background dropper removes the bubble fixture's clone")
}
