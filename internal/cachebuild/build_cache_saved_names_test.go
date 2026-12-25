package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// A built cache shows an unnamed handle's saved person on the chat, its
// messages, and the person's timeline.
func TestBuildCacheShowsSavedPersonNames(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	cache := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	member := seedUnnamedChatWithSavedPerson(t, st)
	_, err := Build(t.Context(), path, cache, false)
	require.NoError(err)

	engine, err := analytics.Open(t.Context(), cache, "", nil)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })

	messages, err := engine.ListMessages(t.Context(), query.MessageFilter{})
	require.NoError(err)
	require.Len(messages, 1)
	assert.Equal("Ann Lee", messages[0].FromName)
	assert.Equal("Ann Lee", messages[0].ConversationTitle)

	listed, err := engine.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(listed.Rows, 1)
	assert.Equal("Ann Lee", listed.Rows[0].Title)

	timeline, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: member})
	require.NoError(err)
	require.Len(timeline.Rows, 1)
	assert.Equal("Ann Lee", timeline.Rows[0].Title)
}

// Explore reads the archive while the cache rebuilds, with the same names.
func TestLiveExploreShowsSavedPersonNames(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	seedUnnamedChatWithSavedPerson(t, st)
	engine := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(engine.Close()) })

	response, err := engine.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Equal("Ann Lee", response.Rows[0].Title)
	assert.Equal("Ann Lee", response.Rows[0].SenderLabel)
	assert.Equal([]string{"Ann Lee"}, response.Rows[0].ParticipantLabels)
}

// seedUnnamedChatWithSavedPerson adds one iMessage from an unnamed number that
// belongs to Ann Lee, and returns the number's participant.
func seedUnnamedChatWithSavedPerson(t *testing.T, st *store.Store) int64 {
	t.Helper()
	require := require.New(t)
	const number = "+15550100001"
	source, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	member, err := st.EnsureParticipantByPhone(t.Context(), number, "", "imessage")
	require.NoError(err)
	chat, err := st.EnsureConversationWithType(source.ID, "chat", "direct_chat", number)
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(chat, member, "member"))
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, SourceMessageID: "g1", ConversationID: chat, MessageType: "imessage",
		SenderID: sql.NullInt64{Int64: member, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), member, new("Ann Lee"))
	require.NoError(err)
	return member
}
