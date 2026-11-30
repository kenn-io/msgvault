package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
)

// skipUnlessPostgresInternal skips the calling internal (package store) test
// unless MSGVAULT_TEST_DB points at PostgreSQL.
func skipUnlessPostgresInternal(t *testing.T) string {
	t.Helper()
	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(testDB, "postgres://") && !strings.HasPrefix(testDB, "postgresql://") {
		t.Skip("PG-only: requires MSGVAULT_TEST_DB pointing at PostgreSQL")
	}
	return testDB
}

// newPGStoreInternal returns a private PostgreSQL archive cloned from the
// test binary's template, or initialized in a private schema when cloning is off.
// The fixture is dropped on cleanup.
func newPGStoreInternal(t *testing.T) *Store {
	t.Helper()
	return pgTestStore(t)
}

func TestSourceIdentityWriteWaitsForDirectoryBeforeSourceLock(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	source, err := st.GetOrCreateSource("slack", "workspace@example.com")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	blocker, err := st.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, st.lockParticipantDirectoryMutationTxContext(ctx, blocker))
	var pid int
	require.NoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	done := make(chan error, 1)
	go func() {
		done <- st.WithSourceIdentityWriteTxContext(ctx, source.ID, func(ctx context.Context) error {
			_, err := st.EnsureParticipantContext(ctx, "sender@example.com", "Sender", "example.com")
			return err
		})
	}()
	joined := false
	defer func() {
		_ = blocker.Rollback()
		cancel()
		if !joined {
			<-done
		}
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		return st.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND ? = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked) == nil && blocked
	}, 5*time.Second, 10*time.Millisecond, "source transaction must wait for the directory lock")
	probe, err := st.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = probe.Rollback() }()
	_, err = probe.ExecContext(ctx, `SELECT id FROM sources WHERE id = ? FOR UPDATE NOWAIT`, source.ID)
	require.NoError(t, err, "the waiting transaction must not hold the source lock")
	require.NoError(t, probe.Rollback())
	require.NoError(t, blocker.Rollback())
	err = <-done
	joined = true
	require.NoError(t, err)
}

func replaceTestStoreDB(t *testing.T, st *Store, db *sql.DB) {
	t.Helper()
	old := st.db.DB
	st.db = newLoggedDB(db, st.dialect.Rebind)
	require.NoError(t, old.Close())
}

// newUninitializedPGStoreInternal opens an empty schema-isolated PostgreSQL
// store without running InitSchema. Tests that need to observe a specific
// schema-initialization boundary use this; ordinary tests use
// newPGStoreInternal above.
func newUninitializedPGStoreInternal(tb testing.TB, dbURL string) *Store {
	tb.Helper()

	buf := make([]byte, 8)
	_, err := rand.Read(buf)
	require.NoError(tb, err, "random schema name")
	schemaName := "msgvault_test_" + hex.EncodeToString(buf)

	setupDB, err := sql.Open("pgx", dbURL)
	require.NoError(tb, err, "open setup connection")
	_, schemaErr := setupDB.ExecContext(tb.Context(), "CREATE SCHEMA "+schemaName)
	_ = setupDB.Close()
	require.NoErrorf(tb, schemaErr, "create schema %s", schemaName)

	var st *Store
	tb.Cleanup(func() {
		if st != nil {
			_ = st.Close()
		}
		cleanupDB, err := sql.Open("pgx", dbURL)
		if err != nil {
			return
		}
		defer func() { _ = cleanupDB.Close() }()
		_, _ = cleanupDB.ExecContext(context.WithoutCancel(tb.Context()), fmt.Sprintf("DROP SCHEMA %s CASCADE", schemaName))
	})

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	testURL := dbURL + sep + "search_path=" + schemaName

	st, err = Open(testURL)
	require.NoError(tb, err, "open store")
	return st
}

// TestExclusiveLockTablesCoverCascade pins finding S4: every table with a
// transitive ON DELETE CASCADE foreign-key chain to sources(id) MUST appear in
// exclusiveLockTables, otherwise RemoveSourceSerialized's cascade DELETE can
// race a concurrent writer to that table and reopen the race the EXCLUSIVE
// lock exists to close.
func TestExclusiveLockTablesCoverCascade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)

	// UNION deduplicates tables reached through multiple paths and terminates
	// even if a future schema introduces a cascade cycle. Scope every edge to
	// this fixture's schema so sibling fixtures cannot leak into the result.
	rows, err := st.DB().QueryContext(t.Context(), `
		WITH RECURSIVE cascade_tables(oid) AS (
			SELECT 'sources'::regclass::oid
			UNION
			SELECT c.conrelid FROM pg_constraint c
			JOIN cascade_tables parent ON parent.oid = c.confrelid
			WHERE c.contype = 'f' AND c.confdeltype = 'c'
			  AND EXISTS (SELECT 1 FROM pg_class child
				JOIN pg_namespace ns ON ns.oid = child.relnamespace
				WHERE child.oid = c.conrelid AND ns.nspname = current_schema())
		)
		SELECT oid::regclass::text FROM cascade_tables
		WHERE oid <> 'sources'::regclass::oid
	`)
	require.NoError(err, "query cascade tables")
	defer func() { _ = rows.Close() }()

	lockSet := make(map[string]bool, len(exclusiveLockTables))
	for _, tbl := range exclusiveLockTables {
		lockSet[tbl] = true
	}

	var cascadeTables []string
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name), "scan cascade table name")
		// conrelid::regclass may schema-qualify; take the bare table name.
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		name = strings.Trim(name, `"`)
		cascadeTables = append(cascadeTables, name)
	}
	require.NoError(rows.Err(), "iterate cascade tables")

	// Sanity: the catalog must actually report cascade tables, otherwise the
	// query is wrong and the test would vacuously pass.
	require.NotEmpty(cascadeTables, "expected cascade-to-sources tables in catalog")
	assert.Contains(cascadeTables, "source_import_items",
		"source_import_items must be a direct cascade target (sanity)")
	assert.Contains(cascadeTables, "sync_checkpoints",
		"sync_checkpoints must be a direct cascade target (sanity)")
	assert.Contains(cascadeTables, "recording_references", "must traverse messages")
	assert.Contains(cascadeTables, "source_merge_preserved_attachments", "must traverse attachments")
	assert.Contains(cascadeTables, "visual_work_claims", "must traverse messages")

	var missing []string
	for _, tbl := range cascadeTables {
		if !lockSet[tbl] {
			missing = append(missing, tbl)
		}
	}
	sort.Strings(missing)
	assert.Empty(missing,
		"every ON DELETE CASCADE-to-sources table must be in exclusiveLockTables; missing: %v", missing)

	// Source removal explicitly deletes identity candidates whose polymorphic
	// observation endpoints belong to the source. Evidence then cascades from
	// those candidates. Both tables are part of the serialized delete's write
	// set even though neither has a direct foreign key to sources.
	assert.True(lockSet["identity_match_candidates"],
		"identity_match_candidates must be locked for source observation cleanup")
	assert.True(lockSet["identity_match_evidence"],
		"identity_match_evidence must be locked for candidate cascade cleanup")
}

// TestRemoveSourceSerializedDoesNotDeadlockWithPersonMerge pins the lock
// ordering documented on BeginExclusive: MergeParticipants writes person
// tables BEFORE participants/messages, the opposite of exclusiveLockTables'
// LOCK TABLE order, so without BeginExclusive first taking the
// identity-mutation row lock a serialized source removal racing an
// importer-driven merge could deadlock (LOCK TABLE holds participants and
// waits on persons; the merge holds persons and waits on participants).
// PostgreSQL surfaces such a deadlock as an error on one transaction after
// deadlock_timeout, so the loop requires every racing pair to succeed.
func TestRemoveSourceSerializedDoesNotDeadlockWithPersonMerge(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()

	for i := range 15 {
		source, err := st.GetOrCreateSource("gmail", fmt.Sprintf("race%d@example.com", i))
		require.NoError(err, "iteration %d: create source", i)
		winner, err := st.EnsureParticipant(fmt.Sprintf("winner%d@example.com", i), "Winner", "example.com")
		require.NoError(err, "iteration %d: winner", i)
		loser, err := st.EnsureParticipant(fmt.Sprintf("loser%d@example.com", i), "Loser", "example.com")
		require.NoError(err, "iteration %d: loser", i)
		_, _, err = st.CreatePersonFromParticipant(loser)
		require.NoError(err, "iteration %d: promote", i)

		var wg sync.WaitGroup
		var removeErr, mergeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, removeErr = st.RemoveSourceSerialized(ctx, source.ID)
		}()
		go func() {
			defer wg.Done()
			mergeErr = st.MergeParticipants(loser, winner)
		}()
		wg.Wait()

		require.NoError(removeErr, "iteration %d: remove source", i)
		require.NoError(mergeErr, "iteration %d: merge participants", i)
	}
}

// TestRemoveSourceSerializedDoesNotDeadlockWithLegacyIdentityMigration pins
// the other half of the BeginExclusive ordering contract: the legacy
// identity-config migration writes account_identities and only then bumps
// the identity revision, so without taking the identity-mutation row lock
// at the start of its transaction it could deadlock against BeginExclusive
// (row lock held, waiting on LOCK TABLE account_identities). The
// applied_migrations marker is cleared each iteration so the migration
// re-runs with a fresh address and actually reaches the revision bump. The
// removed sources are non-email (imessage) so the migration never writes
// identities for a source that is concurrently deleted.
func TestRemoveSourceSerializedDoesNotDeadlockWithLegacyIdentityMigration(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()

	_, err := st.GetOrCreateSource("gmail", "stable@example.com")
	require.NoError(err, "create eligible source")

	for i := range 15 {
		source, err := st.GetOrCreateSource("imessage", fmt.Sprintf("+1555010%04d", i))
		require.NoError(err, "iteration %d: create removable source", i)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(
			`DELETE FROM applied_migrations WHERE name = ?`), migrationLegacyIdentity)
		require.NoError(err, "iteration %d: clear migration marker", i)
		address := fmt.Sprintf("me%d@example.com", i)

		var wg sync.WaitGroup
		var removeErr, migrateErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, removeErr = st.RemoveSourceSerialized(ctx, source.ID)
		}()
		go func() {
			defer wg.Done()
			_, _, _, _, migrateErr = st.MigrateLegacyIdentityConfig([]string{address})
		}()
		wg.Wait()

		require.NoError(removeErr, "iteration %d: remove source", i)
		require.NoError(migrateErr, "iteration %d: migrate identity config", i)
	}
}

// TestRemoveSourceSerializedDoesNotDeadlockWithSetParticipantIdentifier pins
// the ordering contract for SetParticipantIdentifier: when the written
// identifier matches a confirmed account identity (owner evidence), the call
// bumps the identity revision, so it must take the identity-mutation row
// lock before writing participant_identifiers — the reverse order deadlocks
// against BeginExclusive (row held, waiting on LOCK TABLE
// participant_identifiers). The identifier alternates between two
// participants each iteration so every call takes the write path.
func TestRemoveSourceSerializedDoesNotDeadlockWithSetParticipantIdentifier(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()

	stable, err := st.GetOrCreateSource("gmail", "stable@example.com")
	require.NoError(err, "create stable source")
	_, err = st.DB().ExecContext(
		t.Context(),
		`INSERT INTO account_identities (source_id, address, source_signal)
		 VALUES ($1, $2, $3)`,
		stable.ID, "me@example.com", "test")
	require.NoError(err, "seed owner evidence")
	alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err, "alice")
	bob, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	require.NoError(err, "bob")

	for i := range 15 {
		source, err := st.GetOrCreateSource("imessage", fmt.Sprintf("+1555020%04d", i))
		require.NoError(err, "iteration %d: create removable source", i)
		target := alice
		if i%2 == 1 {
			target = bob
		}

		var wg sync.WaitGroup
		var removeErr, setErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, removeErr = st.RemoveSourceSerialized(ctx, source.ID)
		}()
		go func() {
			defer wg.Done()
			setErr = st.SetParticipantIdentifier(target, "email", "me@example.com")
		}()
		wg.Wait()

		require.NoError(removeErr, "iteration %d: remove source", i)
		require.NoError(setErr, "iteration %d: set participant identifier", i)
	}
}

func TestMergeSourcesDoesNotDeadlockWithSerializedSourceRemoval(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()
	from, err := st.GetOrCreateSource("gmail", "merge-history@example.test")
	require.NoError(err)
	into, err := st.GetOrCreateSource("gmail", "merge-live@example.test")
	require.NoError(err)
	removable, err := st.GetOrCreateSource("gmail", "remove-unrelated@example.test")
	require.NoError(err)

	beforeLock := make(chan struct{})
	continueMerge := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(continueMerge) }) }
	defer release()
	st.sourceMergeBeforeIdentityLockHook = func() {
		close(beforeLock)
		<-continueMerge
	}
	defer func() { st.sourceMergeBeforeIdentityLockHook = nil }()

	mergeDone := make(chan error, 1)
	go func() {
		_, err := st.MergeSourcesContext(ctx, MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
		mergeDone <- err
	}()
	select {
	case <-beforeLock:
	case <-time.After(10 * time.Second):
		require.FailNow("merge did not reach the identity-lock barrier")
	}

	removeDone := make(chan error, 1)
	go func() {
		_, _, err := st.RemoveSourceSerialized(ctx, removable.ID)
		removeDone <- err
	}()

	// Policy W now precedes both identity and table locks. Observe removal
	// waiting at that real advisory fence while merge owns it, then let merge
	// finish; neither operation may retain lower-order locks across that wait.
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	removeFinished := false
	var removeErr error
	waitingForPolicy := false
	for !removeFinished && !waitingForPolicy {
		select {
		case removeErr = <-removeDone:
			removeFinished = true
		case <-ticker.C:
			var waiting bool
			err := st.DB().QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
                WHERE datname=current_database() AND pid<>pg_backend_pid()
                AND wait_event_type='Lock' AND query LIKE '%msgvault.conversation_policy%'
                AND query LIKE '%pg_advisory_xact_lock%'
			)`).Scan(&waiting)
			require.NoError(err, "observe serialized removal's policy lock")
			waitingForPolicy = waiting
		case <-deadline.C:
			require.FailNow("serialized removal neither completed nor exposed its waiting policy lock")
		}
	}
	release()

	select {
	case err := <-mergeDone:
		require.NoError(err, "merge must succeed after lock ordering is respected")
	case <-time.After(15 * time.Second):
		require.FailNow("merge did not finish after releasing the identity-lock barrier")
	}
	if !removeFinished {
		select {
		case removeErr = <-removeDone:
		case <-time.After(15 * time.Second):
			require.FailNow("serialized source removal did not finish")
		}
	}
	require.NoError(removeErr, "unrelated serialized source removal must succeed")
}

// is57014 reports whether err is the PostgreSQL query_canceled SQLSTATE raised
// when statement_timeout fires.
func is57014(err error) bool { return isPgError(err, "57014") }

// TestMaintenanceHatchLiftsStatementTimeout proves finding S1's hatch actually
// disables the per-statement timeout on PostgreSQL using a deterministic
// pg_sleep that outlasts a low timeout.
//
//   - Negative control: under SET LOCAL statement_timeout='100ms',
//     SELECT pg_sleep(0.3) is cancelled with SQLSTATE 57014.
//   - Positive (exact reset SQL): issuing the dialect's
//     MaintenanceTimeoutResetSQL (SET LOCAL statement_timeout = 0) after the
//     low SET LOCAL lets the same pg_sleep(0.3) SUCCEED — all on one tx/conn,
//     which is required for SET LOCAL to take effect.
//   - End-to-end: runMaintenance over a single-connection pool whose session
//     statement_timeout is 100ms runs pg_sleep(0.3) to completion, because the
//     hatch resets the timeout to 0 inside the maintenance tx.
func TestMaintenanceHatchLiftsStatementTimeout(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()

	d := &PostgreSQLDialect{}

	// Negative control: a low SET LOCAL timeout cancels the long sleep.
	t.Run("low_timeout_cancels_without_reset", func(t *testing.T) {
		require := require.New(t)
		tx, err := st.DB().BeginTx(ctx, nil)
		require.NoError(err, "begin tx")
		defer func() { _ = tx.Rollback() }()

		_, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = '100ms'")
		require.NoError(err, "set low statement_timeout")

		_, err = tx.ExecContext(ctx, "SELECT pg_sleep(0.3)")
		require.Error(err, "pg_sleep(0.3) must be cancelled under a 100ms timeout")
		assert.True(t, is57014(err), "expected SQLSTATE 57014 (query_canceled), got %v", err)
	})

	// Positive: the dialect's exact reset SQL lifts the low timeout in-tx.
	t.Run("reset_sql_lifts_low_timeout", func(t *testing.T) {
		require := require.New(t)
		tx, err := st.DB().BeginTx(ctx, nil)
		require.NoError(err, "begin tx")
		defer func() { _ = tx.Rollback() }()

		_, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = '100ms'")
		require.NoError(err, "set low statement_timeout")

		_, err = tx.ExecContext(ctx, d.MaintenanceTimeoutResetSQL())
		require.NoError(err, "apply maintenance reset SQL")

		_, err = tx.ExecContext(ctx, "SELECT pg_sleep(0.3)")
		require.NoError(err, "pg_sleep(0.3) must succeed once the timeout is reset to 0")
	})

	// End-to-end: runMaintenance over a 1-connection pool whose session
	// statement_timeout is low. The single physical connection retains the
	// session GUC across Close, so runMaintenance reuses it; the hatch's
	// SET LOCAL statement_timeout = 0 must override it for the maintenance tx.
	t.Run("runMaintenance_overrides_session_timeout", func(t *testing.T) {
		require := require.New(t)
		st.DB().SetMaxOpenConns(1)
		st.DB().SetMaxIdleConns(1)

		// Pin the session timeout on the single pooled connection.
		conn, err := st.DB().Conn(ctx)
		require.NoError(err, "grab the single pooled connection")
		_, err = conn.ExecContext(ctx, "SET statement_timeout = '100ms'")
		require.NoError(err, "set session statement_timeout low")
		require.NoError(conn.Close(), "return connection to pool")

		// Confirm the session timeout actually bites without the hatch: a bare
		// pg_sleep(0.3) on the pool must be cancelled.
		_, err = st.DB().ExecContext(ctx, "SELECT pg_sleep(0.3)")
		require.Error(err, "bare pg_sleep(0.3) must be cancelled by the 100ms session timeout")
		require.True(is57014(err), "expected 57014 from bare pg_sleep, got %v", err)

		// Through the hatch: the same long sleep must complete.
		err = st.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			_, err := tx.ExecContext(ctx, "SELECT pg_sleep(0.3)")
			return err
		})
		require.NoError(err, "runMaintenance must lift the session timeout and let pg_sleep(0.3) complete")
	})
}

// TestRepackMetadataMaintenanceLiftsStatementTimeout proves the public repack
// metadata phases use runMaintenance rather than the pool's ordinary timeout.
// Slow DELETE triggers make both stale-index repair and zero-live record
// cleanup exceed a deliberately tiny session timeout; both must still finish.
func TestRepackMetadataMaintenanceLiftsStatementTimeout(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()
	const (
		packID = "01hzy3v7q8r9s0t1a2v3w4x6j1"
		hash   = "aa11223344556677889900aabbccddeeff00112233445566778899aabbccddee"
	)

	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO attachment_packs (pack_id, entry_count, stored_bytes, created_at)
		VALUES ($1, 1, 64, $2)`, packID, time.Now().UTC().Format(time.RFC3339))
	require.NoError(err, "insert zero-live pack record")
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO attachment_pack_index
		    (blob_hash, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
		VALUES ($1, $2, 6, 64, 64, 0, 0)`, hash, packID)
	require.NoError(err, "insert stale mapping")
	_, err = st.DB().ExecContext(t.Context(), `
		CREATE FUNCTION slow_repack_maintenance_delete() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
		    PERFORM pg_sleep(0.3);
		    RETURN OLD;
		END $$`)
	require.NoError(err, "create slow maintenance trigger function")
	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER slow_repack_mapping_delete
		BEFORE DELETE ON attachment_pack_index
		FOR EACH ROW EXECUTE FUNCTION slow_repack_maintenance_delete()`)
	require.NoError(err, "create slow mapping trigger")
	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER slow_repack_record_delete
		BEFORE DELETE ON attachment_packs
		FOR EACH ROW EXECUTE FUNCTION slow_repack_maintenance_delete()`)
	require.NoError(err, "create slow pack-record trigger")

	st.DB().SetMaxOpenConns(1)
	st.DB().SetMaxIdleConns(1)
	conn, err := st.DB().Conn(ctx)
	require.NoError(err, "grab single pooled connection")
	_, err = conn.ExecContext(ctx, "SET statement_timeout = '100ms'")
	require.NoError(err, "set short session timeout")
	require.NoError(conn.Close(), "return connection to pool")
	_, err = st.DB().ExecContext(ctx, "SELECT pg_sleep(0.3)")
	require.Error(err, "negative control must hit the session timeout")
	assert.True(is57014(err), "expected SQLSTATE 57014 from negative control, got %v", err)

	pruned, err := st.PruneUnreferencedPackIndex(ctx)
	require.NoError(err, "slow prune must run with maintenance timeout disabled")
	assert.Equal(int64(1), pruned)
	usage, err := st.ListPackUsage(ctx)
	require.NoError(err, "usage accounting shares the context-aware maintenance path")
	require.Len(usage, 1)
	assert.Zero(usage[0].LiveEntries)
	assert.Zero(usage[0].MaxLiveStoredLen)
	assert.Zero(usage[0].MaxLiveRawLen)
	entries, err := st.ListReferencedPackEntries(ctx, packID)
	require.NoError(err, "referenced enumeration shares the maintenance path")
	assert.Empty(entries)
	deleted, err := st.DeleteEmptyPackRecord(ctx, packID)
	require.NoError(err, "slow cleanup must run with maintenance timeout disabled")
	assert.True(deleted)
}

// TestSourceWriteTxDoesNotDeadlockWithSerializedSourceRemoval holds a source
// removal between its two lock steps: BeginExclusive takes the identity row,
// then locks sync_runs and the other cascade tables. A page transaction that
// starts in between must wait on the identity row without holding sync_runs,
// or the removal's LOCK TABLE and the page deadlock. The removal's steps run
// by hand because BeginExclusive offers no point to pause between them.
func TestSourceWriteTxDoesNotDeadlockWithSerializedSourceRemoval(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("discord", "900000000000000001")
	require.NoError(err)
	removed, err := st.GetOrCreateSource("discord", "900000000000000002")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "900000000000000003", "channel", "general")
	require.NoError(err)

	removal, err := st.DB().Conn(ctx)
	require.NoError(err)
	defer func() { _ = removal.Close() }()
	_, err = removal.ExecContext(ctx, "BEGIN")
	require.NoError(err)
	defer func() { _, _ = removal.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }()
	_, err = removal.ExecContext(ctx, "UPDATE archive_metadata SET value = value WHERE key = $1", identityRevisionKey)
	require.NoError(err)
	var removalPID int
	require.NoError(removal.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&removalPID))

	pageDone := make(chan error, 1)
	go func() {
		pageDone <- st.WithSourceWriteTxContext(ctx, source.ID, func(ctx context.Context) error {
			_, err := st.UpsertMessageContext(ctx, &Message{
				SourceID: source.ID, ConversationID: conversationID,
				SourceMessageID: "900000000000000004", MessageType: "discord",
			})
			return err
		})
	}()
	require.Eventually(func() bool {
		var waiting bool
		err := st.DB().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> $1 AND wait_event_type = 'Lock')`,
			removalPID).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the page transaction must wait on the removal")

	_, err = removal.ExecContext(ctx, "LOCK TABLE "+strings.Join(exclusiveLockTables, ", ")+" IN EXCLUSIVE MODE")
	require.NoError(err, "the removal must take its table locks while the page waits")
	_, err = removal.ExecContext(ctx, "DELETE FROM sources WHERE id = $1", removed.ID)
	require.NoError(err)
	_, err = removal.ExecContext(ctx, "COMMIT")
	require.NoError(err)
	require.NoError(<-pageDone)
}

// TestSourceWriteTxRepliesBesidePolicyRefresh runs a Discord-style page that
// writes a message, then links a reply, while a policy refresh starts in
// between. The page must hold the shared policy fence from its start: taking
// it only at the reply would wait on the refresh while the refresh waits on
// the page's identity row.
func TestSourceWriteTxRepliesBesidePolicyRefresh(t *testing.T) {
	require := require.New(t)
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("discord", "900000000000000011")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "900000000000000012", "channel", "general")
	require.NoError(err)
	_, err = st.UpsertMessageContext(ctx, &Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "900000000000000013", MessageType: "discord",
	})
	require.NoError(err)

	written := make(chan struct{})
	proceed := make(chan struct{})
	pageDone := make(chan error, 1)
	go func() {
		pageDone <- st.WithSourceWriteTxContext(ctx, source.ID, func(ctx context.Context) error {
			if _, err := st.UpsertMessageContext(ctx, &Message{
				SourceID: source.ID, ConversationID: conversationID,
				SourceMessageID: "900000000000000014", MessageType: "discord",
			}); err != nil {
				return err
			}
			close(written)
			<-proceed
			return st.SetReplyToContext(ctx, source.ID, "900000000000000014", "900000000000000013")
		})
	}()
	<-written
	refreshDone := make(chan error, 1)
	go func() {
		refreshDone <- st.SetConversationPolicyOverride(ctx, source.ID, "900000000000000012", conversationpolicy.Full)
	}()
	require.Eventually(func() bool {
		var waiting bool
		err := st.DB().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock')`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the refresh must wait on the page")
	close(proceed)
	require.NoError(<-pageDone)
	require.NoError(<-refreshDone)
	var parent sql.NullInt64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT reply_to_message_id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		source.ID, "900000000000000014").Scan(&parent))
	assert.True(t, parent.Valid, "the reply links to its parent")
}
