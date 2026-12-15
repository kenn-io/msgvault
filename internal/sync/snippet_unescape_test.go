package sync

import (
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

func TestFullSyncUnescapesGmailSnippetsOnce(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 4
	env.Mock.Profile.HistoryID = 12345

	env.Mock.Messages["msg-entities"] = &gmail.RawMessage{
		ID:           "msg-entities",
		ThreadID:     "thread-entities",
		LabelIDs:     []string{"INBOX"},
		Raw:          testMIME(),
		Snippet:      "Here&#39;s the vendor&#39;s reply, forwarded at Sam&#39;s request &amp; &quot;approved&quot; &lt;ok&gt;.",
		InternalDate: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 256,
	}
	env.Mock.Messages["msg-double"] = &gmail.RawMessage{
		ID:           "msg-double",
		ThreadID:     "thread-double",
		LabelIDs:     []string{"INBOX"},
		Raw:          testMIME(),
		Snippet:      "Literal entity example: &amp;amp; and &amp;#39;",
		InternalDate: time.Date(2026, 2, 1, 11, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 256,
	}
	env.Mock.Messages["msg-nul"] = &gmail.RawMessage{
		ID:           "msg-nul",
		ThreadID:     "thread-nul",
		LabelIDs:     []string{"INBOX"},
		Raw:          testMIME(),
		Snippet:      "before&#0;after &amp; \x00tail",
		InternalDate: time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 256,
	}
	env.Mock.Messages["msg-bad-mime"] = &gmail.RawMessage{
		ID:           "msg-bad-mime",
		ThreadID:     "thread-bad-mime",
		LabelIDs:     []string{"INBOX"},
		Raw:          []byte("not valid mime at all - just garbage"),
		Snippet:      "Sam&#39;s &amp; Alex&#39;s fallback subject",
		InternalDate: time.Date(2026, 2, 1, 13, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 100,
	}

	summary := runFullSync(t, env)
	assertSummary(t, summary, WantSummary{Added: new(int64(4)), Errors: new(int64(0))})

	readMsg := func(sourceMsgID string) (id int64, subject, snippet string) {
		t.Helper()
		err := env.Store.DB().QueryRowContext(
			t.Context(),
			`SELECT m.id, COALESCE(m.subject, ''), COALESCE(m.snippet, '')
			 FROM messages m
			 WHERE m.source_message_id = ?`,
			sourceMsgID,
		).Scan(&id, &subject, &snippet)
		require.NoError(err)
		return id, subject, snippet
	}

	const wantEntities = `Here's the vendor's reply, forwarded at Sam's request & "approved" <ok>.`
	entitiesID, _, gotEntities := readMsg("msg-entities")
	assert.Equal(wantEntities, gotEntities)

	_, _, gotDouble := readMsg("msg-double")
	assert.Equal("Literal entity example: &amp; and &#39;", gotDouble,
		"Gmail snippets must be unescaped exactly once so literal entities survive")

	_, _, gotNul := readMsg("msg-nul")
	assert.NotContains(gotNul, "\x00")
	assert.True(utf8.ValidString(gotNul))
	assert.Contains(gotNul, " & ")

	_, gotFallbackSubj, gotBadSnippet := readMsg("msg-bad-mime")
	assert.Equal("Sam's & Alex's fallback subject", gotBadSnippet)
	assert.Equal("Sam's & Alex's fallback subject", gotFallbackSubj,
		"MIME recovery fallback subject must use the unescaped snippet")

	// Verify read and search paths return the unescaped snippet.
	eng := query.NewSQLiteEngine(env.Store.DB())
	detail, err := eng.GetMessage(t.Context(), entitiesID)
	require.NoError(err)
	require.NotNil(detail)
	assert.Equal(wantEntities, detail.Snippet)

	fastHits, err := eng.SearchFast(t.Context(), search.Parse(`"Sam's request"`), query.MessageFilter{}, 10, 0)
	require.NoError(err)
	require.Len(fastHits, 1)
	assert.Equal(entitiesID, fastHits[0].ID)
	assert.Equal(wantEntities, fastHits[0].Snippet)
}

func TestIncrementalSyncUnescapesGmailSnippet(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.HistoryID = 2000
	env.CreateSourceWithHistory(t, "1000")

	env.Mock.Messages["msg-inc"] = &gmail.RawMessage{
		ID:           "msg-inc",
		ThreadID:     "thread-inc",
		LabelIDs:     []string{"INBOX"},
		Raw:          testMIME(),
		Snippet:      "Bob&#39;s &amp; Carol&#39;s notes",
		InternalDate: time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 128,
	}
	env.Mock.HistoryRecords = []gmail.HistoryRecord{
		{
			ID: 1500,
			MessagesAdded: []gmail.HistoryMessage{
				{Message: gmail.MessageID{ID: "msg-inc", ThreadID: "thread-inc"}},
			},
		},
	}

	summary := runIncrementalSync(t, env)
	assertSummary(t, summary, WantSummary{Added: new(int64(1)), Errors: new(int64(0))})

	var snippet string
	require.NoError(env.Store.DB().QueryRowContext(
		t.Context(),
		`SELECT snippet FROM messages WHERE source_message_id = ?`,
		"msg-inc",
	).Scan(&snippet))
	assert.Equal("Bob's & Carol's notes", snippet)
}

func TestRepairMessageUnescapesGmailSnippet(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Mock.Profile.MessagesTotal = 1
	env.Mock.Profile.HistoryID = 1000
	env.Mock.Messages["msg-repair"] = repairRaw("msg-repair", "thread-repair", "initial", "body", nil)
	env.Mock.Messages["msg-repair"].Snippet = "old"

	runFullSync(t, env)

	repaired := repairRaw("msg-repair", "thread-repair", "repaired", "body", nil)
	repaired.Snippet = "Vendor&#39;s &amp; buyer&#39;s update"
	env.Mock.Messages["msg-repair"] = repaired

	res, err := env.Syncer.RepairMessage(t.Context(), RepairRequest{Reference: "msg-repair"})
	require.NoError(err)

	var snippet string
	require.NoError(env.Store.DB().QueryRowContext(
		t.Context(),
		`SELECT snippet FROM messages WHERE id = ?`,
		res.InternalID,
	).Scan(&snippet))
	assert.Equal("Vendor's & buyer's update", snippet)
}

func TestIMAPSyncPreservesLiteralEntitiesInSnippet(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	env := newTestEnv(t)
	env.Syncer = New(env.Mock, env.Store, &Options{SourceType: sourceTypeIMAP})

	src, err := env.Store.GetOrCreateSource(sourceTypeIMAP, "imap@example.com")
	require.NoError(err)

	raw := &gmail.RawMessage{
		ID:           "imap-1",
		ThreadID:     "imap-thread-1",
		Raw:          testMIME(),
		Snippet:      "Keep &amp; and &#39; literal for IMAP",
		SizeEstimate: 128,
	}
	prepared, err := env.Syncer.prepareMessage(src.ID, raw, raw.ThreadID, false)
	require.NoError(err)
	assert.Equal("Keep &amp; and &#39; literal for IMAP", prepared.message.Snippet.String)
}
