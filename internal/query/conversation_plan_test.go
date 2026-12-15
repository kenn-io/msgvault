package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestConversationSearchPlanAndDuckDB(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS()
	e := env.Engine
	q := search.Parse("body")
	conditions, args, join := e.buildSearchQueryParts(t.Context(), q)
	plan := dbtest.ExplainQueryPlan(t, e.db, e.conversationSearchSQL(join, strings.Join(conditions, " AND ")), append(args, 2, 0)...)
	assert.Equal(t, 1, strings.Count(plan, "SCAN fts VIRTUAL TABLE INDEX"))
	duck := &DuckDBEngine{sqliteEngine: e}
	hits, err := duck.SearchConversations(t.Context(), q, 2, 0)
	require.NoError(t, err)
	assert.NotEmpty(t, hits)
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
	for _, grouped := range []bool{false, true} {
		name := "messages"
		if grouped {
			name = "conversations"
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if grouped {
					hits, err := e.SearchConversations(b.Context(), q, 50, 0)
					require.NoError(b, err)
					require.Len(b, hits, 50)
					require.Equal(b, int64(50000), hits[0].MatchedCount)
				} else {
					rows, err := e.Search(b.Context(), q, 50, 0)
					require.NoError(b, err)
					require.Len(b, rows, 50)
				}
			}
		})
	}
}

func TestConversationSearchBeyondMessageWalk(t *testing.T) {
	t.Parallel()
	db := metadataSearchDB(t)
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type)
		VALUES(2,1,'second','email_thread'),(3,1,'third','email_thread');
		INSERT INTO messages(conversation_id,source_id,message_type,source_message_id,subject,sent_at)
		VALUES(2,1,'email','older','shared','2023-01-02'),(3,1,'email','oldest','shared','2023-01-01');
		WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n<1500)
		INSERT INTO messages(conversation_id,source_id,message_type,source_message_id,subject,sent_at)
		SELECT 1,1,'email','message-'||n,'shared','2024-01-01' FROM nums;`)
	require.NoError(t, err)
	e := NewSQLiteEngine(db)
	q := search.Parse("subject:shared")
	first, err := e.SearchConversations(t.Context(), q, 2, 0)
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, int64(1500), first[0].MatchedCount)
	assert.Equal(t, "older", first[1].SourceMessageID)
	second, err := e.SearchConversations(t.Context(), q, 2, 2)
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Equal(t, "oldest", second[0].SourceMessageID)
}
