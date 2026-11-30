package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPageUsesMergedParticipantForCachedSlackIDs(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UC"] = User{ID: "UC", Profile: UserProfile{Email: "old@example.com"}}
	old, err := imp.res.resolveID(t.Context(), "UC")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UA")))
	fallback, err := imp.res.resolveID(t.Context(), "UA")
	require.NoError(t, err)
	require.Equal(t, old, fallback)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UB")))
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "user@example.com"}}
	merged, err := imp.res.resolveID(t.Context(), "UB")
	require.NoError(t, err)
	require.NotEqual(t, old, merged)
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	sum := &ImportSummary{}
	for i, user := range []string{"UA", "UC"} {
		got, err := imp.res.resolveID(t.Context(), user)
		require.NoError(t, err)
		assert.Equal(t, merged, got)
		msg := Message{Type: "message", TS: []string{"100.000001", "101.000001"}[i], User: user, Text: "hello", Raw: []byte(`{"type":"message"}`)}
		require.NoError(t, imp.processPage(t.Context(), cc, []Message{msg}, sum))
	}
	assert.Equal(t, 2, sum.MessagesAdded)
}

func TestFailedPageDoesNotMergeArchivedSender(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	msg := Message{Type: "message", TS: "100.000001", User: "UA", Text: "hello", Raw: []byte(`{"type":"message"}`)}
	imp := NewImporter(st, nil, "T01")
	require.NoError(t, imp.processPage(t.Context(), cc, []Message{msg}, &ImportSummary{}))
	var before int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, "C01:100.000001").Scan(&before))
	imp = NewImporter(st, nil, "T01")
	imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{Email: "user@example.com"}}
	bad := Message{Type: "message", TS: "101.000001"}
	require.Error(t, imp.processPage(t.Context(), cc, []Message{msg, bad}, &ImportSummary{}))
	var after int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, "C01:100.000001").Scan(&after))
	assert.Equal(t, before, after)
	bad.Raw = []byte(`{"type":"message"}`)
	require.NoError(t, imp.processPage(t.Context(), cc, []Message{msg, bad}, &ImportSummary{}))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, "C01:100.000001").Scan(&after))
	assert.NotEqual(t, before, after)
}

func TestFailedPageReportsOnlyCommittedMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail the second message")
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	imp := NewImporter(st, nil, "T01")
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	sum := &ImportSummary{}
	msgs := []Message{{Type: "message", TS: "100.000001", Text: "one", Raw: []byte(`{"type":"message","ts":"100.000001"}`)}, {Type: "message", TS: "101.000001", Text: "two", Raw: []byte(`{"type":"message","ts":"101.000001"}`)}}
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_second_message BEFORE INSERT ON message_raw
		WHEN (SELECT source_message_id FROM messages WHERE id = NEW.message_id) = 'C01:101.000001'
		BEGIN SELECT RAISE(ABORT, 'failed second message'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, imp.processPage(t.Context(), cc, msgs, sum), "failed second message")
	assert.Zero(t, sum.MessagesAdded)
	assert.Zero(t, sum.MessagesProcessed)
}

func TestThreadDrainRollsBackResumePointWithFailedPage(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail the second reply")
	f := newFakeSlack(t)
	f.users = []map[string]any{{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}}}
	rootTS := ts(0)
	f.convs = []*fakeConv{{ID: "C01", Name: "test", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{{
		TS: rootTS, User: "UME", Text: "root", Replies: []fakeMsg{
			{TS: ts(1), ThreadTS: rootTS, User: "UME", Text: "first"},
			{TS: ts(2), ThreadTS: rootTS, User: "UME", Text: "second"},
		},
	}}}}
	imp, opts := testImporter(t, f)
	limited := opts
	limited.Limit = 1
	_, err := imp.Import(t.Context(), limited)
	require.NoError(t, err)
	src, err := imp.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(t, err)
	before := requireResumeState(t, imp, src.ID).EnsureConv("C01")
	require.Len(t, before.PendingThreads, 1)
	pending := before.PendingThreads[0]

	_, err = imp.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_second_reply BEFORE INSERT ON message_raw
		WHEN (SELECT source_message_id FROM messages WHERE id = NEW.message_id) = 'C01:`+ts(2)+`'
		BEGIN SELECT RAISE(ABORT, 'failed second reply'); END`)
	require.NoError(t, err)
	sum, err := imp.Import(t.Context(), opts)
	require.ErrorContains(t, err, "failed second reply")
	assert.Zero(t, sum.RepliesFetched)
	state := requireResumeState(t, imp, src.ID).EnsureConv("C01")
	require.Len(t, state.PendingThreads, 1)
	assert.Equal(t, pending, state.PendingThreads[0])
	ids, err := imp.store.MessageExistsBatch(src.ID, []string{"C01:" + ts(1), "C01:" + ts(2)})
	require.NoError(t, err)
	assert.Empty(t, ids)

	_, err = imp.store.DB().ExecContext(t.Context(), `DROP TRIGGER fail_second_reply`)
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	ids, err = imp.store.MessageExistsBatch(src.ID, []string{"C01:" + ts(1), "C01:" + ts(2)})
	require.NoError(t, err)
	assert.Len(t, ids, 2)
}
