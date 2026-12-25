package cachebuild

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Explore shows an unnamed handle's saved person while the cache rebuilds and
// from the built cache, which also titles the person's timeline with it.
func TestBuildCacheShowsSavedPersonNames(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	cache := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	member := storetest.SeedSavedPersonChat(t, st).Participant

	live := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(live.Close()) })
	response, err := live.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Equal("Ann Lee", response.Rows[0].Title)
	assert.Equal("Ann Lee", response.Rows[0].SenderLabel)
	assert.Equal([]string{"Ann Lee"}, response.Rows[0].ParticipantLabels)

	_, err = Build(t.Context(), path, cache, false)
	require.NoError(err)

	engine, err := analytics.Open(t.Context(), cache, "", nil)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })

	listed, err := engine.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(listed.Rows, 1)
	assert.Equal("Ann Lee", listed.Rows[0].Title)

	timeline, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: member})
	require.NoError(err)
	require.Len(timeline.Rows, 1)
	assert.Equal("Ann Lee", timeline.Rows[0].Title)
}
