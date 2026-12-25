package query

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Fast search reads the saved names once, not once for each sender and
// recipient it compares.
func TestMetadataSearchReadsSavedNamesOnce(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	for _, key := range []string{"g2", "g3", "g4"} {
		id, err := st.UpsertMessage(&store.Message{
			SourceID: seeded.Source, SourceMessageID: key, ConversationID: seeded.Conversation, MessageType: "imessage",
		})
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipients(id, "to", []int64{seeded.Participant}, []string{""}))
	}
	var dialect querydialect.Dialect = querydialect.SQLite{}
	if st.IsPostgreSQL() {
		dialect = querydialect.PostgreSQL{}
	}
	engine := NewEngineWithDialect(st.DB(), dialect)
	conditions, args, join := engine.buildMetadataSearchQueryParts(t.Context(), &search.Query{TextTerms: []string{"zq"}})
	statement := "SELECT m.id FROM messages m " + join + " WHERE " + strings.Join(conditions, " AND ")

	if !st.IsPostgreSQL() {
		// person_binding names the lookup of one participant's saved name.
		assert.NotContains(dbtest.ExplainQueryPlan(t, st.DB(), statement, args...), "person_binding")
		return
	}
	var raw []byte
	require.NoError(engine.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+statement, args...).Scan(&raw))
	var plan []struct {
		Plan planNode `json:"Plan"`
	}
	require.NoError(json.Unmarshal(raw, &plan))
	var read int
	var walk func(node planNode)
	walk = func(node planNode) {
		if node.Relation == "persons" || node.Relation == "person_participants" {
			read++
			assert.LessOrEqual(node.Loops, float64(1), "%s read more than once", node.Relation)
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(plan[0].Plan)
	assert.Positive(read, "search must read saved names")
}

type planNode struct {
	Relation string     `json:"Relation Name"`
	Loops    float64    `json:"Actual Loops"`
	Plans    []planNode `json:"Plans"`
}
