//go:build fts5 && sqlite_vec

package evalcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
)

// TestRankedFTS_CrossSourceIDsCollapseIntoOneKey characterizes the hazard the
// precondition exists to prevent, so the guard below is not asserting the
// absence of a problem nobody has shown to exist.
//
// Message 1 (gmail) and message 3 (whatsapp) are unrelated documents that
// happen to carry the same source-assigned id. Retrieval finds both, and the
// doc-key extraction reduces them to one key: the ranking hands the scoring
// core two hits' worth of evidence under a single id, so a judgment written
// about the gmail message silently grades the whatsapp one as well, and the
// depth quietly loses a rank.
func TestRankedFTS_CrossSourceIDsCollapseIntoOneKey(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	s := evaltest.TwoSourceArchive(t, t.TempDir(), true)
	const topic = "renewal"

	found, _, err := s.SearchMessagesQueryContext(t.Context(), evalTestQuery(t, topic), 0, 10)
	require.NoError(err, "production store search")
	require.Len(found, 3, "all three messages are live and match the topic")

	ev, _ := newTestEvaluator(t, s, "message")
	ev.limit = 10
	ranked, err := ev.rankedFTS(evalTestQuery(t, topic))
	require.NoError(err, "rankedFTS")

	assert.Len(ranked, 2,
		"three retrieved messages reduce to two keys: the two sources' ids collided")
	assert.Contains(ranked, "<shared@example.com>",
		"and the surviving key names a document in each source at once")
}

// TestRequireDisjointSourceIDs_RejectsCollidingMessageIDs is the guard for that
// collapse under --doc-key=message. The run must stop with an error that names
// the colliding id, the key, and the column whose uniqueness does not hold.
func TestRequireDisjointSourceIDs_RejectsCollidingMessageIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	s := evaltest.TwoSourceArchive(t, t.TempDir(), true)
	registry := newDocKeyRegistry()

	err := requireDisjointSourceIDs(t.Context(), s.DB(), "message", registry["message"])
	require.Error(err, "a colliding message id must stop the run, not be scored")
	assert.Contains(err.Error(), "<shared@example.com>", "the offending id is named")
	assert.Contains(err.Error(), "source_message_id", "and so is the column whose uniqueness failed")
	assert.NotContains(err.Error(), "<s1-only@example.com>",
		"an id held by one source only is not a collision")
}

// TestRequireDisjointSourceIDs_RejectsCollidingConversationIDs pins the same
// guard for the coarser key, whose id lives on conversations rather than
// messages. Here the message ids are disjoint and only the thread ids overlap,
// so the two keys must reach opposite verdicts on the same archive — a check
// that quietly looked at one column for both keys would pass this.
func TestRequireDisjointSourceIDs_RejectsCollidingConversationIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	s := evaltest.TwoSourceArchive(t, t.TempDir(), false)
	registry := newDocKeyRegistry()

	require.NoError(requireDisjointSourceIDs(t.Context(), s.DB(), "message", registry["message"]),
		"the message ids are disjoint in this archive")

	err := requireDisjointSourceIDs(t.Context(), s.DB(), "conversation", registry["conversation"])
	require.Error(err, "the thread ids are not")
	assert.Contains(err.Error(), "thread-1")
	assert.Contains(err.Error(), "source_conversation_id")
}

// TestRequireDisjointSourceIDs_AllowsSeveralSourcesWithDisjointIDs is the other
// half of the decision: the precondition is disjointness, not single-source.
// msgvault archives normally hold several accounts, and refusing to score one
// because it has two sources — when nothing in it can collide — would be a wall
// built for a hazard that is not there.
func TestRequireDisjointSourceIDs_AllowsSeveralSourcesWithDisjointIDs(t *testing.T) {
	require := require.New(t)
	s := evaltest.TwoSourceArchive(t, t.TempDir(), false)

	var sources int
	require.NoError(s.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(DISTINCT source_id) FROM messages`).Scan(&sources))
	require.Equal(2, sources, "the archive really does hold two connected accounts")

	require.NoError(requireDisjointSourceIDs(
		t.Context(), s.DB(), "message", newDocKeyRegistry()["message"]),
		"two accounts that share no message id are scorable")
}

// TestRequireDisjointSourceIDs_IgnoresUnretrievableCopies pins the population
// the check runs over. A dedup-hidden or source-deleted copy is not something
// any search here returns, so it cannot reach a ranking and cannot collide with
// anything — counting it would refuse to score an archive that is fine.
func TestRequireDisjointSourceIDs_IgnoresUnretrievableCopies(t *testing.T) {
	require := require.New(t)
	s := evaltest.TwoSourceArchive(t, t.TempDir(), true)

	// Hide the second source's copy the way dedup does, leaving the row in
	// place.
	_, err := s.DB().ExecContext(
		t.Context(),
		`UPDATE messages SET deleted_at = '2023-01-01T00:00:00Z' WHERE id = 3`)
	require.NoError(err, "hide the duplicate")

	require.NoError(requireDisjointSourceIDs(
		t.Context(), s.DB(), "message", newDocKeyRegistry()["message"]),
		"the surviving copy is the only retrievable one, so the id names one document")
}

// TestRequireDisjointSourceIDs_RejectsAKeyWithNoArchiveColumn keeps the check
// from being skipped by omission. A doc-key added without saying where its ids
// live would otherwise sail past the guard and reintroduce the collapse; it has
// to fail loudly instead, naming itself.
func TestRequireDisjointSourceIDs_RejectsAKeyWithNoArchiveColumn(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	s := evaltest.TwoSourceArchive(t, t.TempDir(), false)
	unbacked := docKeySpec{extract: func(evalHit) string { return "x" }}

	err := requireDisjointSourceIDs(t.Context(), s.DB(), "thread", unbacked)
	require.Error(err, "an unbacked key must not silently skip the check")
	assert.Contains(err.Error(), `"thread"`)
}

// TestRunEval_StopsOnCrossSourceIDCollisions drives the whole command, so the
// guard is pinned at the call site and not just in its own helper. Without it
// the run completes and reports a perfect MRR for q1: the whatsapp message
// carries the gmail message's id, so its hit is scored against the gmail
// message's judgment.
func TestRunEval_StopsOnCrossSourceIDCollisions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dir := t.TempDir()
	evaltest.TwoSourceArchive(t, dir, true)
	cmd, _ := newEvalCommand(t, dir,
		"q1 0 <shared@example.com> 1\n",
		"q1\trenewal\n")

	err := cmd.ExecuteContext(t.Context())
	require.Error(err, "the run must stop rather than print a number it cannot justify")
	assert.Contains(err.Error(), "more than one connected source")
	assert.Contains(err.Error(), "--doc-key=message")
}
