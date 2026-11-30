package cmd

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// interruptedSyncFixture builds the cache over one archived message and
// returns a function that runs one sync attempt ending in a scheduler yield,
// with write applied while it runs.
func interruptedSyncFixture(t *testing.T) (dbPath, analyticsDir string, yieldedSync func(write string)) {
	t.Helper()
	dbPath, analyticsDir, _, _, yieldedSync = interruptedSyncStoreFixture(t)
	return dbPath, analyticsDir, yieldedSync
}

func interruptedSyncStoreFixture(t *testing.T) (
	dbPath, analyticsDir string, st *store.Store, source *store.Source, yieldedSync func(write string),
) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "msgvault.db")
	analyticsDir = filepath.Join(dir, "analytics")
	st = testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "reader@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Thread")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: store.MessageTypeEmail,
		Subject:         sql.NullString{String: "Original subject", Valid: true},
		RFC822MessageID: sql.NullString{String: "<original@example.com>", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(t, err)
	// Archived long before the syncs below start.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '2026-01-01 00:00:00.000'`)
	require.NoError(t, err)
	_, err = buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(t, err)
	require.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild, "the fresh cache starts current")

	return dbPath, analyticsDir, st, source, func(write string) {
		t.Helper()
		runID, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		if write != "" {
			_, err = st.DB().ExecContext(t.Context(), write)
			require.NoError(t, err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(jobctx.ErrYieldedToWaiter)
		require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{}))
		latest, err := st.GetLatestSync(source.ID)
		require.NoError(t, err)
		require.Equal(t, store.SyncStatusCancelled, latest.Status)
	}
}

func TestCacheNeedsBuild_IgnoresInterruptedSyncThatChangedNothing(t *testing.T) {
	dbPath, analyticsDir, yieldedSync := interruptedSyncFixture(t)
	shard, before := cachedMessageShard(t, analyticsDir)

	yieldedSync("")
	yieldedSync("")

	stale := cacheNeedsBuild(dbPath, analyticsDir)
	assert.False(t, stale.NeedsBuild, "a yield that wrote nothing leaves the cache current: %+v", stale)
	result, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.True(t, result.Skipped)
	after, err := os.Stat(shard)
	require.NoError(t, err)
	assert.Equal(t, before.ModTime(), after.ModTime())
}

// A yielded attempt may stop before counting its writes, so its zero counters
// prove nothing; the edited row is what forces the rebuild.
func TestCacheNeedsBuild_RebuildsAfterInterruptedSyncEditedAMessage(t *testing.T) {
	dbPath, analyticsDir, yieldedSync := interruptedSyncFixture(t)

	yieldedSync("")
	yieldedSync("")
	yieldedSync(`UPDATE messages SET subject = 'Edited before the yield' WHERE source_message_id = 'm1'`)

	stale := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild, "%+v", stale)
	assert.True(t, stale.FullRebuild, "an edit to an exported row needs a full rebuild: %+v", stale)
	_, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func cachedMessageShard(t *testing.T, analyticsDir string) (string, os.FileInfo) {
	t.Helper()
	shards, err := filepath.Glob(filepath.Join(analyticsDir, "messages", "*", "*.parquet"))
	require.NoError(t, err)
	require.Len(t, shards, 1)
	info, err := os.Stat(shards[0])
	require.NoError(t, err)
	return shards[0], info
}

func TestBuildCache_TeamsDuplicateDeletedAfterStalenessCheck(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	analyticsDir := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("teams", "reader@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "chat-1", "Chat")
	require.NoError(t, err)
	insert := func(id string) {
		t.Helper()
		_, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conv, SourceMessageID: id, MessageType: store.MessageTypeEmail,
			SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(t, err)
	}
	insert("m1")
	insert("chat:chat-1:m1")
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '2026-01-01 00:00:00.000'`)
	require.NoError(t, err)
	_, err = buildCache(t.Context(), dbPath, analyticsDir, false)
	require.NoError(t, err)
	insert("m2")
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '2026-01-01 00:00:00.000'`)
	require.NoError(t, err)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild)
	require.False(t, stale.FullRebuild, "%+v", stale)

	// The sync deletes the old copy after the builder's staleness decision.
	require.NoError(t, st.MigrateSourceMessageID(t.Context(), source.ID, conv, "m1", "chat:chat-1:m1"))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{}))
	_, err = buildCacheLocked(t.Context(), dbPath, analyticsDir, stale.FullRebuild, false)
	require.NoError(t, err)

	duckdb, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duckdb.Close()) })
	var count int
	err = duckdb.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true)`,
		filepath.Join(analyticsDir, "messages", "**", "*.parquet")).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "the deleted duplicate must leave the cache")
	assert.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_ClockMovesBackDuringInterruptedEdit(t *testing.T) {
	dbPath, analyticsDir, st, source, _ := interruptedSyncStoreFixture(t)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE sync_runs SET started_at = '2099-01-01 00:00:00' WHERE id = ?`, runID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject = 'Edited' WHERE source_id = ?`, source.ID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{}))
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(t, stale.FullRebuild, "%+v", stale)
}

func TestCacheNeedsBuild_InterruptedBookkeepingDoesNotRebuild(t *testing.T) {
	dbPath, analyticsDir, yieldedSync := interruptedSyncFixture(t)
	yieldedSync(`UPDATE messages SET embed_gen = 42 WHERE source_message_id = 'm1'`)
	yieldedSync(`INSERT INTO message_bodies (message_id, body_text) SELECT id, 'Changed body' FROM messages WHERE source_message_id = 'm1'`)
	assert.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_IdleInterruptionAfterCoveredEdit(t *testing.T) {
	dbPath, analyticsDir, yieldedSync := interruptedSyncFixture(t)
	yieldedSync(`UPDATE messages SET subject = 'Edited' WHERE source_message_id = 'm1'`)
	_, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	yieldedSync("")
	assert.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_IdleInterruptionAfterBuildSecond(t *testing.T) {
	dbPath, analyticsDir, st, _, yieldedSync := interruptedSyncStoreFixture(t)
	yieldedSync("")
	buildAt := time.Date(2026, 9, 1, 12, 0, 0, 400_000_000, time.UTC)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE sync_runs SET started_at = '2026-09-01 11:55:00', completed_at = '2026-09-01 12:00:00' WHERE status = 'cancelled'`)
	require.NoError(t, err)
	cacheExportNow = func() time.Time { return buildAt }
	t.Cleanup(func() { cacheExportNow = time.Now })
	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	cacheExportNow = time.Now
	yieldedSync("")
	assert.False(t, cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuildForServing_InterruptedSentStateChange(t *testing.T) {
	dbPath, analyticsDir, yieldedSync := interruptedSyncFixture(t)
	yieldedSync(`UPDATE messages SET is_sent = 0 WHERE source_message_id = 'm1'`)
	stale, err := cacheNeedsBuildForServing(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.True(t, stale.FullRebuild, "%+v", stale)
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	duckdb, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duckdb.Close()) })
	var unsent int
	require.NoError(t, duckdb.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true) WHERE unsent`,
		filepath.Join(analyticsDir, "relationship_activity", "**", "*.parquet")).Scan(&unsent))
	assert.Equal(t, 1, unsent)
}

func TestCacheNeedsBuild_InterruptedUnchangedUpdates(t *testing.T) {
	dbPath, analyticsDir, st, source, _ := interruptedSyncStoreFixture(t)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{MessagesUpdated: 1}))
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	assert.False(t, stale.NeedsBuild, "%+v", stale)
	result, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.True(t, result.Skipped)
}

func TestBuildCache_InterruptedUnchangedUpdatesBeforeSnapshot(t *testing.T) {
	dbPath, analyticsDir, st, source, _ := interruptedSyncStoreFixture(t)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread-2", "Thread 2")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "m2", MessageType: store.MessageTypeEmail,
		SentAt: sql.NullTime{Time: time.Date(2026, 8, 3, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(t, err)
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild)
	require.False(t, stale.FullRebuild)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{MessagesUpdated: 1}))
	result, err := buildCacheLocked(t.Context(), dbPath, analyticsDir, stale.FullRebuild, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.StagedCount, "only the new message is exported")
}

func TestBuildCache_InterruptedUnchangedUpdatesAllowRelatedRefresh(t *testing.T) {
	dbPath, analyticsDir, st, source, _ := interruptedSyncStoreFixture(t)
	label, err := st.EnsureLabel(t.Context(), source.ID, "starred", "Starred", "system")
	require.NoError(t, err)
	var messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'm1'`).Scan(&messageID))
	require.NoError(t, st.LinkMessageLabel(t.Context(), messageID, label))
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.HasRelatedRowDrift)
	require.False(t, stale.FullRebuild)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{MessagesUpdated: 1}))
	result, err := refreshDerivedDatasetsOnly(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	assert.True(t, result.IdentityOnly)
}
