//go:build fts5 && sqlite_vec

package evalcmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// seedLifecycleShapedArchive builds an archive with the row shapes a long-lived
// install accumulates and a fresh benchmark corpus never has:
//
//	thread-1  m1 live, m2 live
//	thread-2  m3 live, m4 deleted from its source account
//	thread-3  m5 dedup-hidden (deleted_at set — a losing duplicate)
//	thread-4  no messages left at all
//
// Three messages are retrievable, across two threads. The tables hold five and
// four.
func seedLifecycleShapedArchive(t *testing.T) *store.Store {
	t.Helper()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "msgvault.db"))

	_, err := s.DB().ExecContext(t.Context(), `
INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'me@example.com');
INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
	(1, 1, 'thread-1', 'email_thread'),
	(2, 1, 'thread-2', 'email_thread'),
	(3, 1, 'thread-3', 'email_thread'),
	(4, 1, 'thread-4', 'email_thread');
INSERT INTO messages
	(id, conversation_id, source_id, source_message_id, message_type, subject, sent_at,
	 size_estimate, deleted_at, deleted_from_source_at) VALUES
	(1, 1, 1, '<m1@example.com>', 'email', 'Lease renewal terms',  '2020-01-01T00:00:00Z', 100, NULL, NULL),
	(2, 1, 1, '<m2@example.com>', 'email', 'Re: Lease renewal',    '2020-01-02T00:00:00Z', 100, NULL, NULL),
	(3, 2, 1, '<m3@example.com>', 'email', 'Insurance certificate','2020-02-01T00:00:00Z', 100, NULL, NULL),
	(4, 2, 1, '<m4@example.com>', 'email', 'Deleted upstream',     '2020-02-02T00:00:00Z', 100, NULL, '2023-06-01T00:00:00Z'),
	(5, 3, 1, '<m5@example.com>', 'email', 'Duplicate copy',       '2020-03-01T00:00:00Z', 100, '2023-01-01T00:00:00Z', NULL);
`)
	require.NoError(t, err, "seed archive")
	return s
}

// TestCollectCorpusStats_CountsOnlyTheSearchablePopulation is the regression for
// provenance that described the tables instead of the haystack.
//
// COUNT(*) over messages and conversations includes dedup-hidden duplicates,
// messages deleted from their source, and conversations with nothing left in
// them — none of which any search this command runs can return. Reporting them
// as the corpus size inflates the denominator a reader mentally divides recall
// by, and does it invisibly: on the flat TREC corpus this branch is normally
// exercised against, every count coincides.
func TestCollectCorpusStats_CountsOnlyTheSearchablePopulation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := seedLifecycleShapedArchive(t)

	// What the raw tables hold, so a change to the fixture cannot quietly
	// make the assertions below trivially true.
	var rawMessages, rawConversations int64
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&rawMessages))
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&rawConversations))
	require.EqualValues(5, rawMessages)
	require.EqualValues(4, rawConversations)

	ev, _ := newTestEvaluator(t, s, "message")
	CollectCorpusStats(t.Context(), s.DB(), &ev.prov)

	assert.EqualValues(3, ev.prov.Messages,
		"the dedup-hidden and source-deleted rows are not part of the searched corpus")
	assert.EqualValues(2, ev.prov.Conversations,
		"and neither is a thread with no live message left in it")
}

// TestCollectCorpusStats_MatchesWhatSearchCanReturn ties the count to the
// retrieval path rather than to a hand-written expectation: whatever the
// production FTS search is willing to return over the whole archive is the
// population the provenance block must be describing.
func TestCollectCorpusStats_MatchesWhatSearchCanReturn(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := seedLifecycleShapedArchive(t)

	// An empty query with no text terms filters on nothing but the deletion
	// scope, so the result set is exactly the live population.
	found, _, err := s.SearchMessagesQueryContext(t.Context(), &search.Query{}, 0, 100)
	require.NoError(err, "production store search")

	threads := map[int64]struct{}{}
	for _, m := range found {
		threads[m.ConversationID] = struct{}{}
	}

	ev, _ := newTestEvaluator(t, s, "message")
	CollectCorpusStats(t.Context(), s.DB(), &ev.prov)

	assert.EqualValues(len(found), ev.prov.Messages,
		"the reported corpus must be the one search draws from")
	assert.EqualValues(len(threads), ev.prov.Conversations)
}
