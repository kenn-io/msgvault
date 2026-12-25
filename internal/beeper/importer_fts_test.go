//go:build fts5

package beeper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// TestImportIndexesFTS verifies imported messages (including voice-note
// transcriptions) land in the SQLite FTS5 index. Gated on the fts5 build tag
// and skipped on PostgreSQL, which uses a tsvector column instead of the
// messages_fts vtable (fbmessenger FTS test pattern).
func TestImportIndexesFTS(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "directly MATCH-queries the SQLite FTS5 vtable")

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	require.True(st.FTS5Available(), "fts5 build tag set but FTS5 unavailable")

	var ftsHits int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'tomorrow'`).Scan(&ftsHits))
	assert.Equal(1, ftsHits, "voice transcription must be FTS-indexed")

	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts`).Scan(&ftsHits))
	assert.Equal(43, ftsHits, "every persisted message must be FTS-indexed")
}

func TestImportSenderSearchMatchesFTSRebuild(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := e2eChat()
	chat.Msgs[0].SenderName = "Nicknamed"
	f.AddChat(chat)
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Nicknamed", "Alice", "+15550100010")
	assert.Len(before["Nicknamed"], 1)
	assert.Len(before["Alice"], 43)
	assert.Len(before["+15550100010"], 43)
	assert.Equal(before, after)
}

func TestImportNicknameInsideParticipantNameIsSearchable(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := e2eChat()
	chat.Msgs[0].SenderName = "Ann"
	f.AddChat(chat)
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := st.EnsureParticipantByPhone(t.Context(), "+15550100010", "JoAnn", "signal")
	require.NoError(err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Ann", "JoAnn")
	assert.Len(before["Ann"], 1)
	assert.NotEmpty(before["JoAnn"])
	assert.Equal(before, after)
}
