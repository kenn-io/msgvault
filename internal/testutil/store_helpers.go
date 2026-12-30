package testutil

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// FailAttachmentCountUpdates rejects changes to a message's attachment count
// until the caller removes the trigger and retries the import.
func FailAttachmentCountUpdates(t *testing.T, st *store.Store) func() {
	t.Helper()
	create := `CREATE TRIGGER fail_attachment_count BEFORE UPDATE OF attachment_count ON messages
		WHEN NEW.attachment_count <> OLD.attachment_count
		BEGIN SELECT RAISE(ABORT, 'forced attachment count failure'); END`
	drop := `DROP TRIGGER fail_attachment_count`
	if st.IsPostgreSQL() {
		create = `CREATE FUNCTION fail_attachment_count() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'forced attachment count failure'; END $$;
			CREATE TRIGGER fail_attachment_count BEFORE UPDATE OF attachment_count ON messages
			FOR EACH ROW WHEN (NEW.attachment_count <> OLD.attachment_count)
			EXECUTE FUNCTION fail_attachment_count()`
		drop = `DROP TRIGGER fail_attachment_count ON messages; DROP FUNCTION fail_attachment_count()`
	}
	_, err := st.DB().ExecContext(t.Context(), create)
	require.NoError(t, err)
	return func() {
		_, err := st.DB().ExecContext(t.Context(), drop)
		require.NoError(t, err)
	}
}

// LatestImportErrors returns the total and the messages visible on Sources.
func LatestImportErrors(t *testing.T, st *store.Store, sourceID int64) (int64, []string) {
	t.Helper()
	run, err := st.GetLatestSync(sourceID)
	require.NoError(t, err)
	require.NotNil(t, run)
	items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, store.SyncRunItemErrorDisplayLimit)
	require.NoError(t, err)
	var messages []string
	for _, item := range items {
		messages = append(messages, item.ErrorMessage)
	}
	return run.ErrorsCount, messages
}

// InsertSourceWithID simulates an older archive reusing a removed source's ID.
func InsertSourceWithID(t *testing.T, st *store.Store, id int64, kind, identifier string) {
	t.Helper()
	override := ""
	if st.IsPostgreSQL() {
		override = " OVERRIDING SYSTEM VALUE"
	}
	_, err := st.DB().ExecContext(t.Context(), st.Rebind("INSERT INTO sources (id, source_type, identifier)"+override+" VALUES (?, ?, ?)"), id, kind, identifier)
	require.NoError(t, err)
}

// RemoveSource removes a source the way production does, for tests that do not
// need the sync and packed-attachment results.
func RemoveSource(st *store.Store, sourceID int64) error {
	_, _, err := st.RemoveSourceSerialized(context.Background(), sourceID)
	return err
}

// NewTestStore creates a temporary database for testing.
// The database is automatically cleaned up when the test completes.
//
// Backend selection via MSGVAULT_TEST_DB env var:
//   - unset or empty: SQLite (default)
//   - starts with "postgres://" or "postgresql://": PostgreSQL
//
// PostgreSQL tests get a template clone or, when cloning is unavailable, a private schema.
func NewTestStore(t *testing.T) *store.Store {
	t.Helper()

	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if strings.HasPrefix(testDB, "postgres://") || strings.HasPrefix(testDB, "postgresql://") {
		return newPostgresTestStore(t, testDB)
	}

	return NewSQLiteTestStore(t)
}

// ReorderRawRow changes the JSON key order without changing any CSV fields.
func ReorderRawRow(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT MIN(message_id) FROM message_raw").Scan(&id))
	raw, err := st.GetMessageRawContext(ctx, id)
	require.NoError(t, err)
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	_, err = dec.ReadToken() // {
	require.NoError(t, err)
	_, err = dec.ReadToken() // first key
	require.NoError(t, err)
	require.NoError(t, dec.SkipValue())
	end := dec.InputOffset()
	require.Equal(t, byte(','), raw[end])
	reordered := fmt.Sprintf("{%s,%s}", raw[end+1:len(raw)-1], raw[1:end])
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = ?"), []byte(reordered), id)
	require.NoError(t, err)
}

// HoldConversationPolicyFence holds the archive's conversation policy fence in
// mode until the returned release runs or the test ends. On PostgreSQL the
// advisory lock lives in an open transaction on its own pooled connection.
func HoldConversationPolicyFence(t *testing.T, st *store.Store, mode store.ConversationPolicyLockMode) func() {
	t.Helper()
	if !st.IsPostgreSQL() {
		release, err := st.AcquireSQLiteConversationPolicyFence(t.Context(), mode)
		require.NoError(t, err, "acquire conversation policy fence")
		t.Cleanup(release)
		return release
	}
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err, "begin conversation policy fence transaction")
	release := func() { _ = tx.Rollback() }
	t.Cleanup(release)
	require.NoError(t, st.LockPostgresConversationPolicyTx(t.Context(), tx, mode), "acquire conversation policy fence")
	return release
}

// NewSQLiteTestStore creates a temporary SQLite store, ALWAYS, ignoring
// MSGVAULT_TEST_DB. Use it for tests that are intrinsically tied to a SQLite
// main DB regardless of the configured backend — e.g. the sqlitevec vectors
// backend, whose Open-time probes (mainTableExists' sqlite_master lookup,
// resetOrphanedEmbedGen/BackfillEmbedGenForUpgrade) run SQLite-dialect SQL
// against the main handle. In production sqlitevec is only ever paired with a
// SQLite main store (the backend factory picks pgvector when the store is
// PostgreSQL), so such a test must not adopt a PostgreSQL main store just
// because MSGVAULT_TEST_DB is set.
func NewSQLiteTestStore(t *testing.T) *store.Store {
	t.Helper()
	if st := reusedSQLiteStore(t); st != nil {
		return st
	}
	return NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "test.db"))
}

// WriteSQLiteTestArchive writes an initialized, empty SQLite archive to dbPath
// without opening it, for tests whose command opens the archive itself. Every
// archive it writes has the same archive UID.
func WriteSQLiteTestArchive(t *testing.T, dbPath string) {
	t.Helper()

	template, err := sqliteTemplateBytes(t.Context())
	require.NoError(t, err, "build sqlite template")

	require.NotContains(t, dbPath, "://", "a SQLite test archive takes a file path, not a database URL")
	require.NoFileExists(t, dbPath, "a SQLite test archive needs a new path; reopen an existing archive with store.Open")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o700), "create sqlite fixture directory")
	require.NoError(t, os.WriteFile(dbPath, template, 0o600), "clone sqlite template")
}

// NewSQLiteTestStoreAt clones an empty SQLite store at dbPath and closes it on cleanup.
func NewSQLiteTestStoreAt(t *testing.T, dbPath string) *store.Store {
	t.Helper()

	WriteSQLiteTestArchive(t, dbPath)
	st, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(t, err, "open store")

	// A test may already have closed the store to run a command against the file.
	t.Cleanup(func() { _ = st.CloseForTest() })
	assignFreshArchiveUID(t, st)

	return st
}

// SkipIfPostgres skips the calling test when MSGVAULT_TEST_DB targets
// PostgreSQL. Use this for tests that exercise SQLite-only constructs
// (FTS5 MATCH, PRAGMA, BEGIN EXCLUSIVE, SQLite trigger syntax) where
// PostgreSQL's portable equivalent is covered by a separate test or
// by the Dialect interface.
func SkipIfPostgres(t *testing.T, reason string) {
	t.Helper()
	dbtest.SkipIfPostgres(t, reason)
}

// newPostgresTestStore creates an isolated PostgreSQL store for the given URL.
// It clones the test binary's template database or, if the role cannot create
// databases or cloning is disabled, initializes a private schema. Any other
// template build failure fails the fixture. Cleanup queues the clone for
// removal if space is available or drops the schema.
func newPostgresTestStore(t *testing.T, dbURL string) *store.Store {
	t.Helper()

	if os.Getenv(templateDisableEnv) != "0" {
		tmpl := templateFor(dbURL)
		err := tmpl.ensure()
		if err == nil {
			return cloneTestDatabase(t, tmpl)
		}
		require.ErrorIs(t, err, errTemplateUnavailable, "only a role without CREATEDB uses the per-schema path")
	}

	return newSchemaTestStore(t, dbURL)
}

// cloneTestDatabase hands the test a fresh clone of the template.
func cloneTestDatabase(t *testing.T, tmpl *pgTemplate) *store.Store {
	t.Helper()

	waitForCloneDropBackpressure(t.Context())
	// Setup runs outside any synctest bubble, so it cannot select on a
	// bubble-owned t.Context().Done() channel.
	setupCtx := context.WithoutCancel(t.Context())
	var (
		name string
		err  error
	)
	runOutsideBubble(func() {
		name, err = tmpl.clone(setupCtx)
	})
	require.NoError(t, err, "clone template database")

	// Register removal before opening, so a failure below does not leak the
	// clone.
	var st *store.Store
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		if st != nil {
			_ = st.Close()
		}
		select {
		case cloneDrops <- cloneDrop{dbURL: tmpl.dbURL, name: name}:
		default: // The next same-scope sweep reclaims the clone.
		}
	})

	st, err = store.Open(withDatabase(tmpl.dbURL, name))
	require.NoError(t, err, "open store")
	assignFreshArchiveUID(t, st)

	return st
}

// newSchemaTestStore is the per-schema path: create a schema, migrate it, drop
// it on cleanup.
func newSchemaTestStore(t *testing.T, dbURL string) *store.Store {
	t.Helper()

	schemaName := createTestSchema(t, dbURL)
	// Cleanup runs outside any synctest bubble, so it cannot select on a
	// bubble-owned t.Context().Done() channel.
	cleanupCtx := context.WithoutCancel(t.Context())

	// Register schema cleanup immediately so that any failure below this
	// point (store.Open, InitSchema) doesn't leak the schema.
	var st *store.Store
	t.Cleanup(func() {
		if st != nil {
			_ = st.Close()
		}
		runOutsideBubble(func() {
			cleanupDB, err := pgAdminDB(dbURL)
			if err != nil {
				return
			}
			dropOwnedSchema(cleanupCtx, cleanupDB, schemaName)
		})
	})

	st, err := store.Open(schemaURL(dbURL, schemaName))
	require.NoError(t, err, "open store")
	require.NoError(t, st.InitSchema(), "init schema")

	return st
}

// createTestSchema creates an empty, unmigrated schema for one test. This is
// the path a fixture takes when the warm pool has nothing ready or is
// unavailable, so its failures must read exactly as they did before the pool
// existed.
func createTestSchema(t *testing.T, dbURL string) string {
	t.Helper()

	buf := make([]byte, 8)
	_, err := rand.Read(buf)
	require.NoError(t, err, "random schema name")
	schemaName := "msgvault_test_" + hex.EncodeToString(buf)

	// Setup runs outside any synctest bubble, so it cannot select on a
	// bubble-owned t.Context().Done() channel.
	setupCtx := context.WithoutCancel(t.Context())
	var (
		setupErr  error
		schemaErr error
	)
	runOutsideBubble(func() {
		setupDB, err := pgAdminDB(dbURL)
		if err != nil {
			setupErr = err
			return
		}
		_, schemaErr = setupDB.ExecContext(setupCtx, "CREATE SCHEMA "+schemaName)
	})
	require.NoError(t, setupErr, "open setup connection")
	require.NoErrorf(t, schemaErr, "create schema %s", schemaName)

	return schemaName
}

// fixtureSchemaNamePattern matches the schemas createTestSchema builds, so a
// drop can rebuild its target from validated parts.
var fixtureSchemaNamePattern = regexp.MustCompile("^msgvault_test_([0-9a-f]{16})$")

// dropOwnedSchema removes a schema this package created, and does nothing at
// all for any other name. Failure is ignored: the schema is a leak, not a
// wrong verdict.
func dropOwnedSchema(ctx context.Context, db *sql.DB, name string) {
	match := fixtureSchemaNamePattern.FindStringSubmatch(name)
	if match == nil {
		return
	}

	_, _ = db.ExecContext(ctx, "DROP SCHEMA IF EXISTS msgvault_test_"+match[1]+" CASCADE")
}

// schemaURL returns dbURL with its search_path pointed at a schema.
func schemaURL(dbURL, schemaName string) string {
	separator := "?"
	if strings.Contains(dbURL, "?") {
		separator = "&"
	}

	return dbURL + separator + "search_path=" + schemaName
}

// assignFreshArchiveUID gives a cloned database its own archive identity.
// InitSchema() mints one durable UID per database and the template carries the
// one it was built with; a clone is a new archive, so it must not share it.
// The key is the store's own ("archive_uid", see store/archive_identity.go),
// written here because a store never reassigns an identity in production.
func assignFreshArchiveUID(t *testing.T, st *store.Store) {
	t.Helper()

	random := make([]byte, 32)
	_, err := rand.Read(random)
	require.NoError(t, err, "random archive UID")

	statement := "UPDATE archive_metadata SET value = ? WHERE key = 'archive_uid'"
	if st.IsPostgreSQL() {
		statement = "UPDATE archive_metadata SET value = $1 WHERE key = 'archive_uid'"
	}
	result, err := st.DB().ExecContext(t.Context(), statement, hex.EncodeToString(random))
	require.NoError(t, err, "assign archive UID")
	updated, err := result.RowsAffected()
	require.NoError(t, err, "assigned archive UID rows")
	require.Equal(t, int64(1), updated, "the template carried exactly one archive UID to replace")
}

// CreateIndexedSourceMessage inserts a synthetic email and its search index for shared read fixtures.
func CreateIndexedSourceMessage(ctx context.Context, st *store.Store, identifier, providerID, subject, body string) (*store.Source, int64, error) {
	source, err := st.GetOrCreateSource("test", identifier)
	if err != nil {
		return nil, 0, fmt.Errorf("create fixture source: %w", err)
	}
	conv, err := st.EnsureConversation(ctx, source.ID, "thread", "Synthetic")
	if err != nil {
		return nil, 0, fmt.Errorf("create fixture conversation: %w", err)
	}
	id, err := st.UpsertMessageContext(ctx, &store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: providerID, MessageType: "email", Subject: sql.NullString{String: subject, Valid: true}})
	if err != nil {
		return nil, 0, fmt.Errorf("create fixture message: %w", err)
	}
	if body != "" {
		if err := st.UpsertMessageBodyContext(ctx, id, sql.NullString{String: body, Valid: true}, sql.NullString{}); err != nil {
			return nil, 0, fmt.Errorf("create fixture body: %w", err)
		}
	}
	if err := st.UpsertFTSContext(ctx, id, subject, body, identifier, "", ""); err != nil {
		return nil, 0, fmt.Errorf("index fixture message: %w", err)
	}
	return source, id, nil
}

// InsertPersonUIDAlias records a retired person UID without a merge or delete.
func InsertPersonUIDAlias(t *testing.T, st *store.Store, retiredUID string, survivingPersonID *int64, reason string) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_uid_aliases
		(retired_uid, surviving_person_id, reason) VALUES (?, ?, ?)`), retiredUID, survivingPersonID, reason)
	require.NoError(t, err)
}

// PersonUIDAliasExists reports whether the archive stores an alias for a
// retired person UID, including one without a surviving person.
func PersonUIDAliasExists(t *testing.T, st *store.Store, retiredUID string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT EXISTS (SELECT 1 FROM person_uid_aliases WHERE retired_uid = ?)`), retiredUID).Scan(&exists))
	return exists
}

// SearchAroundFTSRebuild returns the source message IDs that a text search for
// each term finds before and after rebuilding the search index, cold
// conversations included.
func SearchAroundFTSRebuild(t *testing.T, st *store.Store, terms ...string) (before, after map[string][]string) {
	t.Helper()
	require.True(t, st.FTS5Available(), "full-text search")
	find := func() map[string][]string {
		found := make(map[string][]string, len(terms))
		for _, term := range terms {
			results, _, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{term}, IncludeCold: true}, 0, 100)
			require.NoError(t, err)
			for _, result := range results {
				found[term] = append(found[term], result.SourceMessageID)
			}
			slices.Sort(found[term])
		}
		return found
	}
	before = find()
	_, err := st.RebuildFTSContext(t.Context(), nil)
	require.NoError(t, err)
	return before, find()
}

// CheckMessageCodes lets agents without verification.read search the messages
// that st has now.
func CheckMessageCodes(ctx context.Context, st *store.Store) error {
	// The check skips changes of the current instant.
	if _, err := st.DB().ExecContext(ctx, `UPDATE messages SET content_changed_at = '2020-01-01 00:00:00.000'`); err != nil {
		return fmt.Errorf("date fixture messages: %w", err)
	}
	if _, _, err := st.CheckMessageCodesContext(ctx, 1000); err != nil {
		return fmt.Errorf("check fixture messages: %w", err)
	}
	return nil
}
