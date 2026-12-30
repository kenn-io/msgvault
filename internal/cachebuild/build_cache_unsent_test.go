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
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCache_InterruptedMetadataChangeRefreshesUnsentActivity(t *testing.T) {
	f := newUnsentCacheFixture(t)
	require.Positive(t, unsentCount(t, f))
	runID, err := f.Store.StartSync(f.SourceID, "incremental")
	require.NoError(t, err)
	require.NoError(t, f.Store.SetMessageMetadataContext(t.Context(), f.DraftID,
		sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(jobctx.ErrYieldedToWaiter)
	require.NoError(t, f.Store.InterruptSyncWithCheckpoint(ctx, runID, context.Canceled, &store.Checkpoint{}))
	stale, err := NeedsBuildForServing(t.Context(), f.DBPath, f.Analytics)
	require.NoError(t, err)
	require.True(t, stale.FullRebuild, "%+v", stale)
	_, err = BuildAuto(t.Context(), f.DBPath, f.Analytics)
	require.NoError(t, err)
	assert.Zero(t, unsentCount(t, f))
}

// publishedUnsent keeps the IDs of each archive that newUnsentCacheFixture
// copies. Two archives can give the same label different IDs.
var publishedUnsent = map[string]cachetest.UnsentFixture{}

func newUnsentCacheFixture(t *testing.T) cachetest.UnsentFixture {
	t.Helper()
	name := "unsent" + os.Getenv("MSGVAULT_FORCE_CSV_SNAPSHOT")
	dir := publishedCacheCopy(t, name, func() string {
		built := cachetest.NewUnsentSource(t)
		_, err := BuildAuto(t.Context(), built.DBPath, built.Analytics)
		require.NoError(t, err)
		require.NoError(t, built.Store.Close())
		publishedUnsent[name] = built
		return filepath.Dir(built.DBPath)
	})
	f := publishedUnsent[name]
	f.DBPath, f.Analytics = filepath.Join(dir, "archive.db"), filepath.Join(dir, "analytics")
	st, err := store.OpenForTest(t.Context(), f.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	f.Store = st
	clean := NeedsBuild(f.DBPath, f.Analytics)
	require.False(t, clean.NeedsBuild, "%+v", clean)
	return f
}

func TestBuildCacheRefreshesUnsentActivity(t *testing.T) {
	for _, tc := range []struct{ name, csv string }{{"scanner", ""}, {"csv", "1"}} {
		t.Run(tc.name, func(t *testing.T) {
			cachetest.SetPairedCacheSnapshotMode(t, tc.csv != "")
			require := require.New(t)
			assert := assert.New(t)
			f := newUnsentCacheFixture(t)
			_, err := f.Store.ReconcileMessageLabels(t.Context(), f.DraftID, []int64{f.SentLabelID}, true)
			require.NoError(err)
			drift := NeedsBuild(f.DBPath, f.Analytics)
			assert.True(drift.NeedsBuild)
			assert.True(drift.HasUnsentDrift)
			result, err := BuildAuto(t.Context(), f.DBPath, f.Analytics)
			require.NoError(err)
			assert.True(result.IdentityOnly, "%+v, drift=%+v", result, drift)
			clean := NeedsBuild(f.DBPath, f.Analytics)
			assert.False(clean.NeedsBuild, "%+v", clean)
			assert.Zero(unsentCount(t, f))
		})
	}
}

// A label writer can send a covered draft after staleness is checked but
// before the export snapshot. Repair activity without rewriting base shards.
func TestBuildCacheAppendRechecksCoveredUnsentSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newUnsentCacheFixture(t)
	retained := make(map[string][]byte)
	for _, pattern := range []string{
		filepath.Join(f.Analytics, "messages", "**", "*.parquet"),
		filepath.Join(f.Analytics, "message_recipients", "*.parquet"),
	} {
		files, err := filepath.Glob(pattern)
		require.NoError(err)
		require.NotEmpty(files)
		for _, file := range files {
			retained[file], err = os.ReadFile(file)
			require.NoError(err)
		}
	}
	incoming, err := f.Store.UpsertMessage(&store.Message{
		SourceID: f.SourceID, ConversationID: f.ConversationID, SourceMessageID: "incoming", MessageType: "email",
		SenderID: sql.NullInt64{Int64: f.AliceID, Valid: true}, SentAt: sql.NullTime{Time: f.SentAt.Add(time.Hour), Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(incoming, "to", []int64{f.OwnerID}, []string{"Owner"}))
	drift := NeedsBuild(f.DBPath, f.Analytics)
	require.False(drift.FullRebuild)
	changed, err := f.Store.ReconcileMessageLabels(t.Context(), f.DraftID, []int64{f.SentLabelID}, true)
	require.NoError(err)
	require.True(changed)
	// Continue the checked append decision, as the scheduled builder does.
	// The pinned snapshot must detect the send without a second check.
	_, err = buildCacheImpl(t.Context(), f.DBPath, f.Analytics, drift.FullRebuild, false)
	require.NoError(err)
	for file, before := range retained {
		after, err := os.ReadFile(file)
		require.NoError(err)
		assert.Equal(before, after, "retained base shard %s", file)
	}
	assert.Zero(unsentCount(t, f), "the retained draft activity reflects its sent state")
}

func unsentCount(t *testing.T, f cachetest.UnsentFixture) int {
	t.Helper()
	duck, err := sql.Open("duckdb", smallDuckDB)
	require.NoError(t, err)
	defer func() { require.NoError(t, duck.Close()) }()
	var count int
	require.NoError(t, duck.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true) WHERE message_id = ? AND unsent`, filepath.Join(f.Analytics, "relationship_activity", "**", "*.parquet"), f.DraftID).Scan(&count))
	return count
}
