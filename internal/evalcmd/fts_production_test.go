//go:build fts5 && sqlite_vec

package evalcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func keysOfAPIMessages(msgs []store.APIMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.SourceMessageID)
	}
	return out
}

func keysOfSummaries(msgs []query.MessageSummary) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.SourceMessageID)
	}
	return out
}

// TestRankedFTS_MatchesProductionRelevanceRanking is the regression for the
// mode=fts path having been scored against the wrong search.
//
// query.Engine.Search — what this command used to call — has no relevance
// component at all: it filters, then orders by sent_at DESC. Scoring that as a
// *ranking* measures the archive's date distribution, and reports it as
// retrieval quality. It also diverges from production on which messages are
// eligible at all: it leaves source-deleted messages in the result set, which
// no production search returns by default.
//
// The eval path must instead be the search production runs — the
// BM25-ranked store path behind /api/v1/search?mode=fts, whose messages_fts
// index and subject weighting are the same ones the hybrid engine's BM25 leg
// fuses, so fts and hybrid scores are comparable to each other.
func TestRankedFTS_MatchesProductionRelevanceRanking(t *testing.T) {
	s := evaltest.RankingArchive(t, t.TempDir())
	ctx := t.Context()
	const topic = "renewal"

	// The two searches genuinely disagree here — without that this test
	// would pass no matter which one the eval called.
	production, _, err := s.SearchMessagesQueryContext(ctx, search.Parse(topic), 0, 10)
	require.NoError(t, err, "production store search")
	productionKeys := keysOfAPIMessages(production)
	require.Equal(t, []string{"<m1@example.com>", "<m2@example.com>"}, productionKeys,
		"production ranks the subject hit first and never returns the source-deleted message")

	qeng := query.NewEngine(s.DB(), s.IsPostgreSQL())
	legacy, err := qeng.Search(ctx, search.Parse(topic), 10, 0)
	require.NoError(t, err, "query engine search")
	legacyKeys := keysOfSummaries(legacy)
	require.Equal(t,
		[]string{"<m2@example.com>", "<m3@example.com>", "<m1@example.com>"}, legacyKeys,
		"the chronological path inverts the ranking and includes the source-deleted message")

	ev, diag := newTestEvaluator(t, s, "message")
	ev.limit = 10

	ranked, err := ev.rankedFTS(evalTestQuery(t, topic))
	require.NoError(t, err)

	assert.Equal(t, productionKeys, ranked,
		"the eval's fts mode must rank exactly as production search does")
	assert.NotEqual(t, legacyKeys, ranked,
		"and must no longer reproduce the chronological ordering")
	assert.NotContains(t, ranked, "<m3@example.com>",
		"a message deleted from its source is not something production retrieval returns")
	assert.Empty(t, diag.notes(), "a clean archive produces a clean run")
}

// Evaluation must forward sender terms along with the text query.
func TestRankedFTS_PreservesSenderFilter(t *testing.T) {
	s := evaltest.RankingArchive(t, t.TempDir())
	_, err := s.DB().ExecContext(t.Context(), `
INSERT INTO participants (id, email_address) VALUES (1, 'landlord@example.com');
INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (1, 1, 'from');
`)
	require.NoError(t, err, "seed sender")

	const topic = "from:landlord renewal"

	ev, _ := newTestEvaluator(t, s, "message")
	ev.limit = 10

	ranked, err := ev.rankedFTS(evalTestQuery(t, topic))
	require.NoError(t, err)
	assert.Equal(t, []string{"<m1@example.com>"}, ranked,
		"evaluation retains the sender filter")
}
