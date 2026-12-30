package cachebuild

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheMergedHistoryDeletionEligibility(t *testing.T) {
	setup := require.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "archive.db")
	analytics := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	history, err := st.GetOrCreateSource("gmail", "history@example.test")
	setup.NoError(err)
	live, err := st.GetOrCreateSource("gmail", "live@example.test")
	setup.NoError(err)
	var ids []int64
	for _, source := range []*store.Source{history, live} {
		conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Synthetic message")
		setup.NoError(err)
		id, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: "provider-message",
			MessageType: "email", Subject: sql.NullString{String: source.Identifier, Valid: true},
			SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		})
		setup.NoError(err)
		ids = append(ids, id)
	}
	_, err = Build(t.Context(), dbPath, analytics, false)
	setup.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: history.ID, IntoSourceID: live.ID,
	})
	setup.NoError(err)
	staleness := NeedsBuildContext(t.Context(), dbPath, analytics)
	assert.True(t, staleness.NeedsBuild)
	assert.True(t, staleness.FullRebuild)
	_, err = BuildAuto(t.Context(), dbPath, analytics)
	setup.NoError(err)

	for _, mode := range []string{"scanner", "csv"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, mode == "csv")
			if mode == "csv" {
				analytics = filepath.Join(dir, "analytics-csv")
				_, err := Build(t.Context(), dbPath, analytics, true)
				require.NoError(err)
			}
			for _, attached := range []bool{true, false} {
				var db *sql.DB
				if attached {
					db = st.DB()
				}
				engine, err := queryanalytics.Open(t.Context(), analytics, "", db)
				require.NoError(err)
				t.Cleanup(func() { require.NoError(engine.Close()) })
				stats, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
					IncludeDeletableMessageIDs: true,
				})
				require.NoError(err)
				assert.Equal(int64(2), stats.Count)
				assert.Equal(int64(1), stats.DeletableCount)
				assert.Equal([]int64{ids[1]}, stats.DeletableMessageIDs)
				targets, err := engine.GetDeletionTargetsByMessageIDs(t.Context(), ids)
				require.NoError(err)
				require.Len(targets, 1)
				assert.Equal(ids[1], targets[0].MessageID)
				targets, err = engine.GetDeletionTargetsByFilter(t.Context(), query.MessageFilter{})
				require.NoError(err)
				require.Len(targets, 1)
				assert.Equal(ids[1], targets[0].MessageID)
				historyStats, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
					ExcludedKeys: []string{fmt.Sprintf("source:%d:message:provider-message", live.ID)}, IncludeDeletableMessageIDs: true,
				})
				require.NoError(err)
				assert.Equal(int64(1), historyStats.Count)
				assert.Zero(historyStats.DeletableCount)
				assert.Empty(historyStats.DeletableMessageIDs)
			}
		})
	}
}
