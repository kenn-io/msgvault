package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestConversationSearchPlanScansFTSOnce(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS()
	e := env.Engine
	q := search.Parse("body")
	conditions, args, join := e.buildSearchQueryParts(t.Context(), q)
	rank, args := e.conversationRank(t.Context(), join, q.TextTerms, args, false)
	const limit, offset = 2, 0
	sql := e.conversationSearchSQL(t.Context(), join, strings.Join(conditions, " AND "), rank, "m.deleted_at IS NULL")
	plan := dbtest.ExplainQueryPlan(t, e.db, sql, append(args, false, limit+1, offset, limit, limit)...)
	assert.Equal(t, 1, strings.Count(plan, "SCAN fts VIRTUAL TABLE INDEX"))
}

func TestConversationSearchDuckDBDelegation(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS()
	q := search.Parse("body")
	duck := &DuckDBEngine{sqliteEngine: env.Engine}
	hits, err := duck.SearchConversations(t.Context(), q, 2, 0)
	require.NoError(t, err)
	assert.NotEmpty(t, hits.Conversations)
	_, err = (&DuckDBEngine{}).SearchConversations(t.Context(), q, 2, 0)
	require.ErrorIs(t, err, ErrConversationSearchUnavailable)
}

// Seed a single long conversation ahead of many shorter ones. Keep this
// large fixture out of ordinary tests.
func BenchmarkConversationSearch(b *testing.B) {
	db := metadataSearchDB(b)
	_, err := db.ExecContext(b.Context(), `
		WITH RECURSIVE nums(n) AS (VALUES(2) UNION ALL SELECT n+1 FROM nums WHERE n<15002)
		INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type)
		SELECT n,1,'thread-'||n,'email_thread' FROM nums;
		WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n<200000)
		INSERT INTO messages(conversation_id,source_id,message_type,source_message_id,subject,sent_at,sender_id)
		SELECT CASE WHEN n>150000 THEN 2 ELSE 3+(n-1)/10 END,1,'email','bench-'||n,'shared',
			datetime(1700000000+n,'unixepoch'),1 FROM nums;`)
	require.NoError(b, err)
	e := NewSQLiteEngine(db)
	q := search.Parse("subject:shared")
	b.Run("messages", func(b *testing.B) {
		for b.Loop() {
			rows, err := e.Search(b.Context(), q, 50, 0)
			require.NoError(b, err)
			require.Len(b, rows, 50)
		}
	})
	for offset, name := range []string{"conversations", "after-long-thread"} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				result, err := e.SearchConversations(b.Context(), q, 50, offset)
				require.NoError(b, err)
				require.Len(b, result.Conversations, 50)
				require.Equal(b, []int64{50000, 10}[offset], result.Conversations[0].MessageCount)
			}
		})
	}
}

func TestConversationSearchParticipantIdentities(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	addMultiAuthorMessage(t.Context(), env, "Authors")
	authors := env.AddConversation(dbtest.ConversationOpts{})
	_, err := env.DB.ExecContext(t.Context(), "UPDATE messages SET conversation_id=? WHERE subject='Authors'", authors)
	require.NoError(t, err)
	result, err := env.Engine.SearchConversations(t.Context(), search.Parse("from:author-b@example.com"), 1, 0)
	require.NoError(t, err)
	require.Len(t, result.Conversations, 1)
	assert.Equal(t, []string{"author-a@example.com", "author-b@example.com"}, result.Conversations[0].Participants)

	// A relay with only an observed name must not expose a linked email.
	_, err = env.DB.ExecContext(t.Context(), `UPDATE message_recipients
		SET is_relayed=TRUE, email_address=NULL, display_name='Relay author'
		WHERE message_id=? AND recipient_type='from'`, result.Conversations[0].ID)
	require.NoError(t, err)
	result, err = env.Engine.SearchConversations(t.Context(), search.Parse("subject:Authors"), 1, 0)
	require.NoError(t, err)
	require.Len(t, result.Conversations, 1)
	assert.Equal(t, []string{"Relay author", "Relay author"}, result.Conversations[0].Participants)

	var actors []int64
	for range 2 {
		actors = append(actors, env.AddParticipant(dbtest.ParticipantOpts{DisplayName: new("Alex")}))
	}
	hidden := env.AddParticipant(dbtest.ParticipantOpts{Email: new("hidden@example.org")})
	committee := env.AddConversation(dbtest.ConversationOpts{})
	first := env.AddMessage(dbtest.MessageOpts{ConversationID: committee, Subject: "Committee", ToIDs: actors, BccIDs: []int64{hidden}})
	env.SetRecipientName(first, actors[0], "Former name")
	second := env.AddMessage(dbtest.MessageOpts{ConversationID: committee, Subject: "Committee", CcIDs: []int64{actors[0]}})
	env.SetRecipientName(second, actors[0], "New name")
	fallback := env.AddParticipant(dbtest.ParticipantOpts{Email: new("fallback@example.org")})
	_, err = env.DB.ExecContext(t.Context(), "UPDATE messages SET sender_id=? WHERE id=?", fallback, second)
	require.NoError(t, err)
	result, err = env.Engine.SearchConversations(t.Context(), search.Parse("subject:Committee"), 1, 0)
	require.NoError(t, err)
	require.Len(t, result.Conversations, 1)
	hit := result.Conversations[0]
	assert.Equal(t, int64(2), hit.MessageCount)
	assert.Equal(t, []string{"fallback@example.org", "Alex", "Alex"}, hit.Participants)
}
