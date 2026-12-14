package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestDeleteDedupedBatch_DeletesHiddenRows verifies that DeleteDedupedBatch removes only the
// rows associated with the given batch ID and that ON DELETE CASCADE removes
// child rows (message_labels).
func TestDeleteDedupedBatch_DeletesHiddenRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	idKeep := newRFC822Message(t, f, "keep", "rfc822-delete-a")
	idDrop := newRFC822Message(t, f, "drop", "rfc822-delete-a")

	labels := f.EnsureLabels(
		map[string]string{"INBOX": "Inbox", "SENT": "Sent"}, "system",
	)
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idDrop, labels["INBOX"]), "link INBOX")
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idDrop, labels["SENT"]), "link SENT")

	_, err := f.Store.MergeDuplicates(t.Context(), idKeep, []int64{idDrop}, "batch-delete")
	require.NoError(err, "MergeDuplicates")

	// idDrop should be hidden before delete.
	assertDedupDeleted(t, f.Store, idDrop, true)

	deleted, err := f.Store.DeleteDedupedBatch("batch-delete")
	require.NoError(err, "DeleteDedupedBatch")
	assert.Equal(int64(1), deleted, "DeleteDedupedBatch deleted")

	// Row should be gone.
	var count int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM messages WHERE id = ?"), idDrop,
	).Scan(&count)
	require.NoError(err, "query messages after delete")
	assert.Equal(0, count, "message %d still present after delete", idDrop)

	// Child message_labels rows should cascade-delete.
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM message_labels WHERE message_id = ?"), idDrop,
	).Scan(&count)
	require.NoError(err, "query message_labels after delete")
	assert.Equal(0, count, "message_labels for %d still present after delete", idDrop)

	// Survivor should be untouched.
	assertDedupDeleted(t, f.Store, idKeep, false)
}

// TestDeleteDedupedBatch_UnknownBatch verifies that DeleteDedupedBatch with a non-existent
// batch ID returns 0 without error.
func TestDeleteDedupedBatch_UnknownBatch(t *testing.T) {
	f := storetest.New(t)
	_ = newRFC822Message(t, f, "msg-a", "rfc822-only")

	deleted, err := f.Store.DeleteDedupedBatch("no-such-batch")
	require.NoError(t, err, "DeleteDedupedBatch unknown batch")
	assert.Equal(t, int64(0), deleted, "DeleteDedupedBatch deleted")
}

func TestDeleteDedupedBatchesContext_CancellationRollsBackEveryBatch(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger and registered driver function to pause the second batch")
	require := require.New(t)
	f := storetest.New(t)
	f.Store.DB().SetMaxOpenConns(1)

	idKeepA := newRFC822Message(t, f, "keep-a", "rfc822-cancel-a")
	idDropA := newRFC822Message(t, f, "drop-a", "rfc822-cancel-a")
	_, err := f.Store.MergeDuplicates(t.Context(), idKeepA, []int64{idDropA}, "batch-alpha")
	require.NoError(err, "MergeDuplicates alpha")

	idKeepB := newRFC822Message(t, f, "keep-b", "rfc822-cancel-b")
	idDropB := newRFC822Message(t, f, "drop-b", "rfc822-cancel-b")
	_, err = f.Store.MergeDuplicates(t.Context(), idKeepB, []int64{idDropB}, "batch-beta")
	require.NoError(err, "MergeDuplicates beta")

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	secondBatchStarted := make(chan struct{})
	conn, err := f.Store.DB().Conn(t.Context())
	require.NoError(err, "get SQLite connection")
	err = conn.Raw(func(driverConn any) error {
		sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(ok, "driver connection is SQLite")
		return sqliteConn.RegisterFunc("wait_for_dedup_cancel", func() int {
			close(secondBatchStarted)
			<-ctx.Done()
			return 0
		}, true)
	})
	require.NoError(err, "register cancellation function")
	require.NoError(conn.Close(), "return SQLite connection to pool")

	_, err = f.Store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER wait_before_second_dedup_batch
		BEFORE DELETE ON messages
		WHEN OLD.delete_batch_id = 'batch-beta'
		BEGIN
			SELECT wait_for_dedup_cancel();
		END
	`)
	require.NoError(err, "create cancellation trigger")

	done := make(chan error, 1)
	go func() {
		_, err := f.Store.DeleteDedupedBatchesContext(
			ctx,
			[]string{"batch-alpha", "batch-beta"},
		)
		done <- err
	}()

	select {
	case <-secondBatchStarted:
	case <-time.After(time.Second):
		require.FailNow("second batch deletion did not start")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(time.Second):
		require.FailNow("batch deletion did not stop after cancellation")
	}
	require.ErrorIs(err, context.Canceled)

	for _, batchID := range []string{"batch-alpha", "batch-beta"} {
		var count int64
		err = f.Store.DB().QueryRowContext(
			t.Context(),
			"SELECT COUNT(*) FROM messages WHERE delete_batch_id = ?",
			batchID,
		).Scan(&count)
		require.NoError(err, "count %s after cancellation", batchID)
		assert.Equal(t, int64(1), count, "%s should be restored by transaction rollback", batchID)
	}
}

// Cover the PostgreSQL counterpart to the SQLite trigger/driver-function test
// above without changing its backend selection or synchronization.
func TestDeleteDedupedBatchesContext_PostgresCancellationRollsBackEveryBatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock cancellation; set MSGVAULT_TEST_DB")
	}
	ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(stop)
	var version string
	require.NoError(st.DB().QueryRowContext(ctx, "SELECT version()").Scan(&version))
	require.Contains(version, "PostgreSQL")
	t.Log(version)

	labels := f.EnsureLabels(map[string]string{"dedup": "Dedup"}, "user")
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	receiver := f.EnsureParticipant("receiver@example.test", "Receiver", "example.test")
	var survivors, duplicates []int64
	for _, batch := range []string{"alpha", "beta"} {
		keep := newRFC822Message(t, f, "keep-"+batch, batch+"@example.test")
		drop := newRFC822Message(t, f, "drop-"+batch, batch+"@example.test")
		for _, id := range []int64{keep, drop} {
			require.NoError(st.UpsertMessageBodyContext(ctx, id,
				sql.NullString{String: "body " + batch, Valid: true},
				sql.NullString{String: "<p>body " + batch + "</p>", Valid: true}))
			require.NoError(st.ReplaceMessageRecipientsContext(ctx, id, "from", []int64{sender}, []string{"Sender"}))
			require.NoError(st.ReplaceMessageRecipientsContext(ctx, id, "to", []int64{receiver}, []string{"Receiver"}))
			require.NoError(st.UpsertFTSContext(ctx, id, "", "body "+batch, "sender@example.test", "receiver@example.test", ""))
		}
		require.NoError(st.LinkMessageLabel(ctx, drop, labels["dedup"]))
		require.NoError(st.UpsertAttachment(ctx, drop, batch+".txt", "text/plain", "synthetic/"+batch, strings.Repeat("a", 64), 7))
		require.NoError(st.UpsertReaction(ctx, drop, receiver, "emoji", "thumbsup", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)))
		raw := fmt.Sprintf("From: sender@example.test\r\nTo: receiver@example.test\r\nDelivered-To: receiver@example.test\r\nMessage-ID: <%s@example.test>\r\nIn-Reply-To: <parent@example.test>\r\n\r\nbody %s", batch, batch)
		require.NoError(st.UpsertMessageRawWithFormatContext(ctx, drop, []byte(raw), "mime"))
		merged, err := st.MergeDuplicates(ctx, keep, []int64{drop}, "batch-"+batch)
		require.NoError(err)
		require.Equal(1, merged.LabelsTransferred)
		require.Equal(1, merged.RawMIMEBackfilled)
		survivors = append(survivors, keep)
		duplicates = append(duplicates, drop)
	}

	// Pin an independent reader connection: it cannot run the DELETE or hold
	// the blocking transaction. Compare all columns, including inline PG FTS,
	// in each seeded message and the selected related rows, not just counts.
	reader, err := st.DB().Conn(ctx)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(reader.Close()) })
	tables := []string{"messages", "message_bodies", "message_raw", "message_labels",
		"message_recipients", "attachments", "reactions", "email_link_keys", "message_delivery_addresses"}
	snapshot := func(id int64) map[string]string {
		t.Helper()
		state := make(map[string]string, len(tables))
		for _, table := range tables {
			key := "message_id"
			if table == "messages" {
				key = "id"
			}
			var rows string
			require.NoError(reader.QueryRowContext(ctx, `
				SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)::text), '[]'::jsonb)::text
				FROM `+table+` r WHERE `+key+` = $1`, id).Scan(&rows), table)
			state[table] = rows
		}
		return state
	}
	before := make(map[int64]map[string]string)
	for _, ids := range [][]int64{survivors, duplicates} {
		for _, id := range ids {
			before[id] = snapshot(id)
		}
	}
	for _, id := range duplicates {
		for _, table := range tables {
			require.NotEqual("[]", before[id][table], "nonempty rollback oracle: %s", table)
		}
	}

	// Sequences are not rolled back. This test-only AFTER DELETE marker proves
	// the first mutation happened even though independent readers cannot see it.
	_, err = st.DB().ExecContext(ctx, `
		CREATE SEQUENCE dedup_delete_steps;
		CREATE FUNCTION mark_first_dedup_delete() RETURNS trigger LANGUAGE plpgsql
		SET search_path FROM CURRENT AS $$
		BEGIN
			PERFORM nextval('dedup_delete_steps');
			RETURN OLD;
		END $$;
		CREATE TRIGGER mark_first_dedup_delete AFTER DELETE ON messages
		FOR EACH ROW WHEN (OLD.delete_batch_id = 'batch-alpha')
		EXECUTE FUNCTION mark_first_dedup_delete()`)
	require.NoError(err)
	// These objects belong to the fixture's private clone/schema, whose
	// existing cleanup also removes them if a later assertion fails.
	blocker, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	var blockerPID int
	var lockedID int64
	require.NoError(blocker.QueryRowContext(ctx,
		"SELECT pg_backend_pid(), id FROM messages WHERE id = $1 FOR UPDATE", duplicates[1]).Scan(&blockerPID, &lockedID))
	require.Equal(duplicates[1], lockedID)

	deleteCtx, cancel := context.WithCancel(ctx)
	type outcome struct {
		deleted int64
		err     error
	}
	done := make(chan outcome, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		_ = blocker.Rollback()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			stacktest.Dump(t)
			assert.Fail("dedup worker did not exit during cleanup")
		}
	})
	go func() {
		defer close(finished)
		n, deleteErr := st.DeleteDedupedBatchesContext(deleteCtx, []string{"batch-alpha", "batch-beta"})
		done <- outcome{n, deleteErr}
	}()

	// Observe the real DELETE waiting on this exact blocker, not an unrelated
	// lock wait in another fixture/database. Polling only observes the barrier;
	// elapsed time and machine throughput are not correctness oracles.
	waitCtx, stopWaiting := context.WithTimeout(ctx, 10*time.Second)
	defer stopWaiting()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var waitingPID int
	for {
		err = reader.QueryRowContext(waitCtx, `
			SELECT COALESCE(MIN(pid), 0) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%DELETE FROM messages%'
			  AND $1 = ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&waitingPID)
		if waitCtx.Err() != nil {
			stacktest.Dump(t)
		}
		require.NoError(err, "observe the second batch row-lock wait")
		if waitingPID != 0 {
			break
		}
		select {
		case <-waitCtx.Done():
			stacktest.Dump(t)
			require.FailNow("second batch did not block on the held row lock")
		case <-ticker.C:
		}
	}
	var called bool
	var steps int64
	require.NoError(reader.QueryRowContext(ctx, "SELECT is_called, last_value FROM dedup_delete_steps").Scan(&called, &steps))
	require.True(called, "first batch must actually delete its row before cancellation")
	require.Equal(int64(1), steps)
	t.Logf("first batch AFTER DELETE observed; later DELETE pid=%d blocked by pid=%d", waitingPID, blockerPID)
	for id, state := range before {
		assert.Equal(state, snapshot(id), "independent reader must see no uncommitted prefix: %d", id)
	}

	cancel() // The second batch is still blocked; the first has already mutated.
	var result outcome
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		require.FailNow("dedup did not return after cancellation")
	}
	require.ErrorIs(result.err, context.Canceled)
	assert.Zero(result.deleted, "rolled-back rows must not count as committed deletes")
	for id, state := range before {
		assert.Equal(state, snapshot(id), "rollback must restore every selected row value: %d", id)
	}
	requireStoredCountsMatch(t, st, "after rollback")

	require.NoError(blocker.Rollback())
	_, err = st.DB().ExecContext(ctx, "DROP TRIGGER mark_first_dedup_delete ON messages")
	require.NoError(err)
	n, err := st.DeleteDedupedBatchesContext(ctx, []string{"batch-alpha", "batch-beta"})
	require.NoError(err)
	assert.Equal(int64(2), n)
	for _, id := range duplicates {
		for table, rows := range snapshot(id) {
			assert.Equal("[]", rows, "retry must remove duplicate %d and cascade %s", id, table)
			before[id][table] = "[]"
		}
	}
	for _, id := range survivors {
		assert.Equal(before[id], snapshot(id), "retry must preserve survivor enrichment: %d", id)
	}
	requireStoredCountsMatch(t, st, "after retry")
	n, err = st.DeleteDedupedBatchesContext(ctx, []string{"batch-alpha", "batch-beta", "batch-alpha"})
	require.NoError(err)
	assert.Zero(n, "replaying selected batches, including a repeated ID, must be a no-op")
	for id, state := range before {
		assert.Equal(state, snapshot(id), "replay must preserve the converged state: %d", id)
	}
	requireStoredCountsMatch(t, st, "after replay")
}

// TestDeleteAllDeduped_MultiplesBatches verifies that DeleteAllDeduped removes
// rows from all batches and reports the correct counts.
func TestDeleteAllDeduped_MultipleBatches(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	// batch-alpha hides one message
	idKeepA := newRFC822Message(t, f, "keep-a", "rfc822-multi-a")
	idDropA := newRFC822Message(t, f, "drop-a", "rfc822-multi-a")
	_, err := f.Store.MergeDuplicates(t.Context(), idKeepA, []int64{idDropA}, "batch-alpha")
	require.NoError(err, "MergeDuplicates alpha")

	// batch-beta hides one message
	idKeepB := newRFC822Message(t, f, "keep-b", "rfc822-multi-b")
	idDropB := newRFC822Message(t, f, "drop-b", "rfc822-multi-b")
	_, err = f.Store.MergeDuplicates(t.Context(), idKeepB, []int64{idDropB}, "batch-beta")
	require.NoError(err, "MergeDuplicates beta")

	deleted, batches, err := f.Store.DeleteAllDeduped()
	require.NoError(err, "DeleteAllDeduped")
	assert.Equal(int64(2), deleted, "DeleteAllDeduped deleted")
	assert.Equal(int64(2), batches, "DeleteAllDeduped distinctBatches")

	// All four messages should still exist (survivors untouched).
	var count int
	err = f.Store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count)
	require.NoError(err, "count messages after DeleteAllDeduped")
	assert.Equal(2, count, "messages count (survivors only)")
}

// TestDeleteAllDeduped_PreservesBatchlessSoftDelete verifies that a row with
// deleted_at set but no delete_batch_id is *not* purged by DeleteAllDeduped.
// The contract is "permanently remove rows the dedup pipeline soft-hid",
// keyed on the positive delete_batch_id marker. A future feature that writes
// deleted_at for any other reason (trash view, per-message hide) must not
// have its rows silently destroyed by the dedup hard-delete rung.
func TestDeleteAllDeduped_PreservesBatchlessSoftDelete(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	// One real dedup batch — should be purged.
	idKeep := newRFC822Message(t, f, "keep", "rfc822-batchless")
	idDrop := newRFC822Message(t, f, "drop", "rfc822-batchless")
	_, err := f.Store.MergeDuplicates(t.Context(), idKeep, []int64{idDrop}, "batch-real")
	require.NoError(err, "MergeDuplicates")

	// One row soft-hidden without a batch ID — simulates a future
	// non-dedup soft-delete writer. Should survive DeleteAllDeduped.
	idBatchless := newRFC822Message(t, f, "batchless", "rfc822-other")
	_, err = f.Store.DB().ExecContext(
		t.Context(),
		f.Store.Rebind("UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?"),
		idBatchless,
	)
	require.NoError(err, "set batchless deleted_at")

	deleted, batches, err := f.Store.DeleteAllDeduped()
	require.NoError(err, "DeleteAllDeduped")
	assert.Equal(int64(1), deleted, "DeleteAllDeduped deleted (only the batched row)")
	assert.Equal(int64(1), batches, "DeleteAllDeduped distinctBatches")

	// The batchless row must still exist after the purge.
	var count int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM messages WHERE id = ?"), idBatchless,
	).Scan(&count)
	require.NoError(err, "query batchless row after delete")
	assert.Equal(1, count, "batchless soft-deleted row %d was purged; DeleteAllDeduped must only touch dedup-batched rows", idBatchless)
}

// TestDeleteAllDeduped_Empty verifies that DeleteAllDeduped with no hidden rows
// returns 0/0 without error.
func TestDeleteAllDeduped_Empty(t *testing.T) {
	f := storetest.New(t)
	_ = newRFC822Message(t, f, "visible", "rfc822-vis")

	deleted, batches, err := f.Store.DeleteAllDeduped()
	require.NoError(t, err, "DeleteAllDeduped empty")
	assert.Equal(t, int64(0), deleted, "deleted")
	assert.Equal(t, int64(0), batches, "distinctBatches")
}

// TestDeleteDedupedBatch_ThenUndoNoOps verifies that calling UndoDedup after DeleteDedupedBatch
// returns 0 (the rows no longer exist) without error.
func TestDeleteDedupedBatch_ThenUndoNoOps(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	idKeep := newRFC822Message(t, f, "keep", "rfc822-undo-noop")
	idDrop := newRFC822Message(t, f, "drop", "rfc822-undo-noop")

	_, err := f.Store.MergeDuplicates(t.Context(), idKeep, []int64{idDrop}, "batch-noop")
	require.NoError(err, "MergeDuplicates")

	_, err = f.Store.DeleteDedupedBatch("batch-noop")
	require.NoError(err, "DeleteDedupedBatch")

	restored, err := f.Store.UndoDedup(t.Context(), "batch-noop")
	require.NoError(err, "UndoDedup after delete")
	assert.Equal(t, int64(0), restored, "UndoDedup after delete restored")
}
