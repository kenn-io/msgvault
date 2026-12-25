package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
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

// A name seen only in a Cold room stays hidden in the list shown while the
// cache rebuilds.
func TestLiveExploreHidesColdRoomName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	source, err := st.GetOrCreateSource("slack", "synthetic:hidden-name")
	require.NoError(err)
	room := func(key string) int64 {
		id, err := st.EnsureConversation(t.Context(), source.ID, key, "Synthetic "+key)
		require.NoError(err)
		require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, key, conversationpolicy.Full))
		return id
	}
	hidden, shown := room("hidden"), room("shown")
	member, err := st.ResolveConversationParticipantContext(t.Context(), hidden, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "SYNTHETIC:MEMBER", DisplayName: "Hidden Handle",
	})
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: shown, SourceMessageID: "g1", MessageType: "slack",
		SentAt:   sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		SenderID: sql.NullInt64{Int64: member.ParticipantID, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{member.ParticipantID}, []string{""}))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "hidden", conversationpolicy.Cold))

	live := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(live.Close()) })
	response, err := live.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.NotContains(response.Rows[0].SenderLabel, "Hidden Handle")
	assert.NotContains(response.Rows[0].ParticipantLabels, "Hidden Handle")
}
