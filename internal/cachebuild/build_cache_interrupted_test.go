package cachebuild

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
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func interruptedSyncStoreFixture(t *testing.T) (
	dbPath, analyticsDir string, st *store.Store, source *store.Source, yieldedSync func(write string),
) {
	t.Helper()
	dir := publishedCacheCopy(t, "interrupted", func() string {
		dbPath, analyticsDir, st, _ := interruptedSyncSource(t)
		_, err := Build(t.Context(), dbPath, analyticsDir, false)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		return filepath.Dir(dbPath)
	})
	dbPath, analyticsDir = filepath.Join(dir, "msgvault.db"), filepath.Join(dir, "analytics")
	st, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	source, err = st.GetOrCreateSource("gmail", "reader@example.com")
	require.NoError(t, err)
	require.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild, "the fresh cache starts current")

	return dbPath, analyticsDir, st, source, yieldSync(t, st, source)
}

func yieldSync(t *testing.T, st *store.Store, source *store.Source) func(string) {
	t.Helper()
	return func(write string) {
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

func interruptedSyncSource(t *testing.T) (dbPath, analyticsDir string, st *store.Store, source *store.Source) {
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
	return dbPath, analyticsDir, st, source
}

func TestCacheNeedsBuild_IgnoresInterruptedSyncThatChangedNothing(t *testing.T) {
	dbPath, analyticsDir, st, source := interruptedSyncSource(t)
	seedCacheForInspection(t, dbPath, analyticsDir)
	yieldedSync := yieldSync(t, st, source)
	shard, before := cachedMessageShard(t, analyticsDir)

	yieldedSync("")
	yieldedSync("")

	stale := NeedsBuild(dbPath, analyticsDir)
	assert.False(t, stale.NeedsBuild, "a yield that wrote nothing leaves the cache current: %+v", stale)
	result, err := BuildAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.True(t, result.Skipped)
	after, err := os.Stat(shard)
	require.NoError(t, err)
	assert.Equal(t, before.ModTime(), after.ModTime())
}

// A yielded attempt may stop before counting its writes, so its zero counters
// prove nothing; the edited row is what forces the rebuild.
func TestCacheNeedsBuild_RebuildsAfterMessageEdit(t *testing.T) {
	dbPath, analyticsDir, _, _, yieldedSync := interruptedSyncStoreFixture(t)

	yieldedSync(`UPDATE messages SET subject = 'Edited before the yield' WHERE source_message_id = 'm1'`)

	stale := NeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild, "%+v", stale)
	assert.True(t, stale.FullRebuild, "an edit to an exported row needs a full rebuild: %+v", stale)
	_, err := BuildAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
	yieldedSync("")
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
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
	_, err = Build(t.Context(), dbPath, analyticsDir, false)
	require.NoError(t, err)
	insert("m2")
	stale := NeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild)
	require.False(t, stale.FullRebuild, "%+v", stale)

	// The sync deletes the old copy after the builder's staleness decision.
	_, err = st.MigrateSourceMessageID(t.Context(), source.ID, conv, "m1", "chat:chat-1:m1")
	require.NoError(t, err)
	_, err = BuildLocked(t.Context(), dbPath, analyticsDir, stale.FullRebuild, false)
	require.NoError(t, err)

	duckdb, err := sql.Open("duckdb", smallDuckDB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duckdb.Close()) })
	var count int
	err = duckdb.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true)`,
		filepath.Join(analyticsDir, "messages", "**", "*.parquet")).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "the deleted duplicate must leave the cache")
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_BodyChangeDoesNotRebuild(t *testing.T) {
	dbPath, analyticsDir, st, _ := interruptedSyncSource(t)
	seedCacheForInspection(t, dbPath, analyticsDir)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO message_bodies (message_id, body_text) SELECT id, 'Changed body' FROM messages WHERE source_message_id = 'm1'`)
	require.NoError(t, err)
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuildForServing_SentStateChange(t *testing.T) {
	dbPath, analyticsDir, _, _, yieldedSync := interruptedSyncStoreFixture(t)
	yieldedSync(`UPDATE messages SET is_sent = 0 WHERE source_message_id = 'm1'`)
	stale, err := NeedsBuildForServing(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	assert.True(t, stale.FullRebuild, "%+v", stale)
	_, err = BuildAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(t, err)
	duckdb, err := sql.Open("duckdb", smallDuckDB)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duckdb.Close()) })
	var unsent int
	require.NoError(t, duckdb.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true) WHERE unsent`,
		filepath.Join(analyticsDir, "relationship_activity", "**", "*.parquet")).Scan(&unsent))
	assert.Equal(t, 1, unsent)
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
	stale := NeedsBuild(dbPath, analyticsDir)
	require.True(t, stale.NeedsBuild)
	require.False(t, stale.FullRebuild)
	runID, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{MessagesUpdated: 1}))
	result, err := BuildLocked(t.Context(), dbPath, analyticsDir, stale.FullRebuild, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.StagedCount, "only the new message is exported")
}

func TestCacheNeedsBuild_ResumedWriteFreeYield(t *testing.T) {
	dbPath, analyticsDir, st, source := interruptedSyncSource(t)
	run, err := st.StartSync(source.ID, "full")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject = 'Edited' WHERE source_message_id = 'm1';
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sent_at) SELECT source_id, conversation_id, 'm2', message_type, sent_at FROM messages WHERE source_message_id = 'm1'`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, run, context.Canceled, &store.Checkpoint{PageToken: "next", MessagesAdded: 1, MessagesUpdated: 1}))
	seedCacheForInspection(t, dbPath, analyticsDir)
	for range 2 {
		run, err = st.StartSync(source.ID, "full")
		require.NoError(t, err)
		require.NoError(t, st.InterruptSyncWithCheckpoint(ctx, run, context.Canceled, &store.Checkpoint{PageToken: "next", MessagesAdded: 1, MessagesUpdated: 1}))
		assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
	}
	run, err = st.StartSync(source.ID, "full")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(run, &store.Checkpoint{PageToken: "next", MessagesAdded: 1, MessagesUpdated: 1}))
	require.NoError(t, st.CompleteSync(run, ""))
	assert.True(t, NeedsBuild(dbPath, analyticsDir).FullRebuild)

	// The resumed sync committed one update. Once the marker acknowledges
	// that update, the same checkpoint must not request another rebuild.
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	require.NoError(t, err)
	state.LastCacheUpdateCount = 1
	cachetest.WriteTestCacheState(t, analyticsDir, state)
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_EmailHeaderOnly(t *testing.T) {
	dbPath, analyticsDir, st, source := interruptedSyncSource(t)
	seedCacheForInspection(t, dbPath, analyticsDir)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'm1'`).Scan(&id))
	require.NoError(t, st.RecordEmailHeadersContext(t.Context(), source.ID, id, "", "<parent@example.com>"))
	assert.False(t, NeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheNeedsBuild_ActivityMetadataChange(t *testing.T) {
	for _, metadata := range []string{`{"all_day":true}`, `{"status":"cancelled"}`, `{"imap_content_origin":"sent"}`} {
		t.Run(metadata, func(t *testing.T) {
			dbPath, analyticsDir, st, _ := interruptedSyncSource(t)
			seedCacheForInspection(t, dbPath, analyticsDir)
			_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET metadata = ? WHERE source_message_id = 'm1'`, metadata)
			require.NoError(t, err)
			assert.True(t, NeedsBuild(dbPath, analyticsDir).FullRebuild)
		})
	}
}
