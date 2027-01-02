package query_test

import (
	"database/sql"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSearchSyntaxExactPhrasesApostrophesAndRepeatedBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "thread-syntax", "Syntax Thread")
	require.NoError(t, err)

	addMsg := func(sourceMsgID, senderEmail, senderName, subject, body string, sentAt time.Time) int64 {
		t.Helper()
		senderID, err := st.EnsureParticipant(senderEmail, senderName, "")
		require.NoError(t, err)
		msgID, err := st.UpsertMessage(&store.Message{
			ConversationID:  convID,
			SourceID:        src.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     "email",
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
			Subject:         sql.NullString{String: subject, Valid: true},
			Snippet:         sql.NullString{String: body, Valid: true},
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(msgID, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(t, st.ReplaceMessageRecipients(msgID, "from", []int64{senderID}, []string{senderName}))
		require.NoError(t, st.RefreshStoredMessageFTSContext(ctx, msgID))
		return msgID
	}

	jan15 := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	mar15 := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)

	exactID := addMsg("m1", "alice@example.test", "Pat O'Neil", "annual plan", "Review the annual plan today.", jan15)
	planningID := addMsg("m2", "bob@example.test", "Pat O\u2019Neil", "annual planning", "Starting annual planning soon.", mar15)
	splitID := addMsg("m3", "carol@example.test", "Carol", "Pat\u2019s annual budget plan", "We drafted an annual budget plan.", mar15)

	searchEngineIDs := func(q *search.Query) []int64 {
		t.Helper()
		require.NoError(t, q.Err())
		rows, err := engine.Search(ctx, q, 20, 0)
		require.NoError(t, err)
		ids := make([]int64, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		return ids
	}

	searchStoreIDs := func(q *search.Query) []int64 {
		t.Helper()
		require.NoError(t, q.Err())
		rows, _, err := st.SearchMessagesQueryContext(ctx, q, 0, 20)
		require.NoError(t, err)
		ids := make([]int64, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		return ids
	}

	t.Run("quoted phrase matches whole tokens only", func(t *testing.T) {
		for _, queryText := range []string{
			`"annual plan"`,
			`”annual plan”`,
			`»annual plan«`,
		} {
			q := search.ParseOR(queryText)
			assert.Equal(t, []int64{exactID}, searchEngineIDs(q), "engine %s", queryText)
			assert.Equal(t, []int64{exactID}, searchStoreIDs(q), "store %s", queryText)

			bodySearcher, ok := engine.(query.MessageBodySearcher)
			require.True(t, ok, "engine implements MessageBodySearcher")
			bodyRes, err := bodySearcher.SearchMessageBodies(ctx, q, 20, 0)
			require.NoError(t, err)
			bodyIDs := make([]int64, len(bodyRes.Messages))
			for i, r := range bodyRes.Messages {
				bodyIDs[i] = r.ID
			}
			assert.Equal(t, []int64{exactID}, bodyIDs, "body %s", queryText)
		}

		neg := search.ParseOR(`annual -"annual plan"`)
		assert.ElementsMatch(t, []int64{planningID, splitID}, searchEngineIDs(neg), "engine negative phrase")
		assert.ElementsMatch(t, []int64{planningID, splitID}, searchStoreIDs(neg), "store negative phrase")
	})

	t.Run("straight and curly apostrophes match in subject and from", func(t *testing.T) {
		assert.Equal(t, []int64{splitID}, searchEngineIDs(search.Parse(`subject:"Pat's"`)))
		assert.Equal(t, []int64{splitID}, searchStoreIDs(search.Parse(`subject:"Pat's"`)))

		assert.ElementsMatch(t, []int64{exactID, planningID}, searchEngineIDs(search.Parse("from:O\u2019Neil")))
		assert.ElementsMatch(t, []int64{exactID, planningID}, searchStoreIDs(search.Parse("from:O\u2019Neil")))

		assert.ElementsMatch(t, []int64{exactID, planningID}, searchEngineIDs(search.Parse("from:O'Neil")))
		assert.ElementsMatch(t, []int64{exactID, planningID}, searchStoreIDs(search.Parse("from:O'Neil")))

		assert.Equal(t, []int64{splitID}, searchEngineIDs(search.Parse("annual -from:O\u2019Neil")))
	})

	t.Run("repeated before bounds keep tighter cutoff in either order", func(t *testing.T) {
		q1 := search.Parse("before:2026-02-01 before:2026-04-01")
		q2 := search.Parse("before:2026-04-01 before:2026-02-01")
		assert.Equal(t, []int64{exactID}, searchEngineIDs(q1))
		assert.Equal(t, []int64{exactID}, searchEngineIDs(q2))
		assert.Equal(t, []int64{exactID}, searchStoreIDs(q1))
		assert.Equal(t, []int64{exactID}, searchStoreIDs(q2))
	})
}
