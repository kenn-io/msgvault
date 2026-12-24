package slack

import (
	"database/sql"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFailedPageRollsBackMessagesAndIdentity(t *testing.T) {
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
	// Keep the page in one transaction even when writes exceed the batch budget.
	imp.now = func() time.Time { return tsBase }
	imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{Email: "user@example.com"}}
	added := Message{Type: "message", TS: "101.000001", Raw: []byte(`{"type":"message"}`)}
	bad := Message{Type: "message", TS: "102.000001", Raw: []byte(`{"type":"message"}`), Files: []File{{ID: "F01", URLPrivate: "https://files.slack.com/files-pri/F01"}}}
	releaseFailure := installAttachmentInsertFailure(t, st)
	sum := &ImportSummary{}
	require.Error(t, imp.processPage(t.Context(), cc, []Message{msg, added, bad}, sum))
	assert.Zero(t, sum.MessagesAdded)
	assert.Zero(t, sum.MessagesProcessed)
	ids, err := st.MessageExistsBatch(source.ID, []string{"C01:101.000001", "C01:102.000001"})
	require.NoError(t, err)
	assert.Empty(t, ids)
	// A page's participants are admitted against the room before its
	// transaction opens, because admission takes the exclusive policy lock.
	// The failed page rolls back its messages; the identity it resolved stays.
	releaseFailure()
	require.NoError(t, imp.processPage(t.Context(), cc, []Message{msg, added, bad}, &ImportSummary{}))
	var after int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, "C01:100.000001").Scan(&after))
	assert.NotEqual(t, before, after)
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
	// A slow write would otherwise pass the batch budget and commit the first
	// reply on its own. Stay after every message, so history still finds them.
	imp.now = func() time.Time { return tsBase.Add(time.Hour) }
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

func TestProcessPageChunksLargePages(t *testing.T) {
	prevSize := pageWriteBatchSize
	prevBudget := pageWriteBatchBudget
	pageWriteBatchSize = 2
	pageWriteBatchBudget = 0
	t.Cleanup(func() {
		pageWriteBatchSize = prevSize
		pageWriteBatchBudget = prevBudget
	})

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{Email: "ua@example.com", DisplayName: "Alice"}}
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "ub@example.com", DisplayName: "Bob"}}

	msgs := []Message{
		{Type: "message", TS: "100.000001", User: "UA", Text: "root", Raw: []byte(`{"type":"message","ts":"100.000001"}`)},
		{Type: "message", TS: "101.000001", User: "UB", Text: "second", Raw: []byte(`{"type":"message","ts":"101.000001"}`)},
		{Type: "message", TS: "102.000001", User: "UA", Text: "reply in chunk 2 <@UB>", ThreadTS: "100.000001", Raw: []byte(`{"type":"message","ts":"102.000001"}`), Reactions: []Reaction{{Name: "thumbsup", Users: []string{"UB"}}}},
		{Type: "message", TS: "103.000001", User: "UB", Text: "fourth", Raw: []byte(`{"type":"message","ts":"103.000001"}`)},
		{Type: "message", TS: "104.000001", User: "UA", Text: "fifth in chunk 3", Raw: []byte(`{"type":"message","ts":"104.000001"}`)},
	}
	if !st.IsPostgreSQL() {
		// Fail if cross-chunk reply linking falls back to SetReplyTo UPDATE
		// instead of setting reply_to_message_id at INSERT time.
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER forbid_reply_to_update BEFORE UPDATE OF reply_to_message_id ON messages
			BEGIN SELECT RAISE(ABORT, 'unexpected SetReplyTo fallback'); END`)
		require.NoError(t, err)
	}
	sum := &ImportSummary{}
	require.NoError(t, imp.processPage(t.Context(), cc, msgs, sum))
	if !st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER forbid_reply_to_update`)
		require.NoError(t, err)
	}
	assert.Equal(t, 5, sum.MessagesAdded)
	assert.Nil(t, imp.res.page, "page participant cache must clear after processPage")

	ids, err := st.MessageExistsBatch(source.ID, []string{
		"C01:100.000001", "C01:101.000001", "C01:102.000001", "C01:103.000001", "C01:104.000001",
	})
	require.NoError(t, err)
	require.Len(t, ids, 5)
	var replyTo sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT reply_to_message_id FROM messages WHERE id = ?`), ids["C01:102.000001"]).Scan(&replyTo))
	assert.True(t, replyTo.Valid)
	assert.Equal(t, ids["C01:100.000001"], replyTo.Int64, "cross-chunk reply must link to root written in earlier chunk")

	// A failure in batch 2 rolls back batch 2 while keeping committed batch 1.
	releaseFailure := installAttachmentInsertFailure(t, st)
	batch2Fail := []Message{
		{Type: "message", TS: "200.000001", User: "UA", Text: "batch1-a", Raw: []byte(`{"type":"message","ts":"200.000001"}`)},
		{Type: "message", TS: "201.000001", User: "UB", Text: "batch1-b", Raw: []byte(`{"type":"message","ts":"201.000001"}`)},
		{Type: "message", TS: "202.000001", User: "UA", Text: "batch2-a", Raw: []byte(`{"type":"message","ts":"202.000001"}`)},
		{Type: "message", TS: "203.000001", User: "UB", Text: "batch2-bad", Raw: []byte(`{"type":"message","ts":"203.000001"}`), Files: []File{{ID: "F02", URLPrivate: "https://files.slack.com/files-pri/F02"}}},
	}
	failSum := &ImportSummary{}
	require.Error(t, imp.processPage(t.Context(), cc, batch2Fail, failSum))
	assert.Equal(t, 2, failSum.MessagesAdded)
	assert.Equal(t, 2, failSum.MessagesProcessed)
	assert.Contains(t, failSum.processedMessageIDs, "C01:200.000001")
	assert.Contains(t, failSum.processedMessageIDs, "C01:201.000001")
	assert.NotContains(t, failSum.processedMessageIDs, "C01:202.000001")
	assert.NotContains(t, failSum.processedMessageIDs, "C01:203.000001")
	assert.Nil(t, imp.res.page)
	afterFail, err := st.MessageExistsBatch(source.ID, []string{
		"C01:200.000001", "C01:201.000001", "C01:202.000001", "C01:203.000001",
	})
	require.NoError(t, err)
	assert.Contains(t, afterFail, "C01:200.000001")
	assert.Contains(t, afterFail, "C01:201.000001")
	assert.NotContains(t, afterFail, "C01:202.000001")
	assert.NotContains(t, afterFail, "C01:203.000001")

	// Retrying with the same ImportSummary must count the previously
	// rolled-back messages without double-counting committed batch 1.
	releaseFailure()
	require.NoError(t, imp.processPage(t.Context(), cc, batch2Fail, failSum))
	assert.Equal(t, 4, failSum.MessagesAdded)
	assert.Equal(t, 4, failSum.MessagesProcessed)
	healed, err := st.MessageExistsBatch(source.ID, []string{
		"C01:200.000001", "C01:201.000001", "C01:202.000001", "C01:203.000001",
	})
	require.NoError(t, err)
	assert.Len(t, healed, 4)
}

func TestProcessPageCommitsEarlyOnBatchBudget(t *testing.T) {
	prevSize := pageWriteBatchSize
	prevBudget := pageWriteBatchBudget
	pageWriteBatchSize = 10
	pageWriteBatchBudget = 100 * time.Millisecond
	t.Cleanup(func() {
		pageWriteBatchSize = prevSize
		pageWriteBatchBudget = prevBudget
	})

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{Email: "ua@example.com", DisplayName: "Alice"}}

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sum := &ImportSummary{}
	// Advance virtual time strictly with completed messages rather than clock reads.
	imp.now = func() time.Time {
		return base.Add(time.Duration(sum.MessagesAdded) * 60 * time.Millisecond)
	}

	releaseFailure := installAttachmentInsertFailure(t, st)
	defer releaseFailure()
	if st.IsPostgreSQL() {
		// On PostgreSQL, eligible small messages run as one bulk batch and halve
		// batchSize once a batch exceeds the budget: 4 msgs (240ms >= 150ms)
		// halves 4 -> 2; 2 msgs (120ms < 150ms) stays at 2, so batch 3 rolls back.
		pageWriteBatchSize = 4
		pageWriteBatchBudget = 150 * time.Millisecond
		msgs := []Message{
			{Type: "message", TS: "300.000001", User: "UA", Text: "b1-a", Raw: []byte(`{"type":"message","ts":"300.000001"}`)},
			{Type: "message", TS: "301.000001", User: "UA", Text: "b1-b", Raw: []byte(`{"type":"message","ts":"301.000001"}`)},
			{Type: "message", TS: "302.000001", User: "UA", Text: "b1-c", Raw: []byte(`{"type":"message","ts":"302.000001"}`)},
			{Type: "message", TS: "303.000001", User: "UA", Text: "b1-d", Raw: []byte(`{"type":"message","ts":"303.000001"}`)},
			{Type: "message", TS: "304.000001", User: "UA", Text: "b2-a", Raw: []byte(`{"type":"message","ts":"304.000001"}`)},
			{Type: "message", TS: "305.000001", User: "UA", Text: "b2-b", Raw: []byte(`{"type":"message","ts":"305.000001"}`)},
			{Type: "message", TS: "306.000001", User: "UA", Text: "b3-a", Raw: []byte(`{"type":"message","ts":"306.000001"}`)},
			{Type: "message", TS: "307.000001", User: "UA", Text: "b3-bad", Raw: []byte(`{"type":"message","ts":"307.000001"}`), Files: []File{{ID: "F03", URLPrivate: "https://files.slack.com/files-pri/F03"}}},
		}
		require.Error(t, imp.processPage(t.Context(), cc, msgs, sum))
		assert.Equal(t, 6, sum.MessagesAdded)
		ids, err := st.MessageExistsBatch(source.ID, []string{
			"C01:304.000001", "C01:305.000001", "C01:306.000001", "C01:307.000001",
		})
		require.NoError(t, err)
		assert.Contains(t, ids, "C01:304.000001")
		assert.Contains(t, ids, "C01:305.000001")
		assert.NotContains(t, ids, "C01:306.000001")
		assert.NotContains(t, ids, "C01:307.000001")
		return
	}
	msgs := []Message{
		{Type: "message", TS: "300.000001", User: "UA", Text: "batch1-a", Raw: []byte(`{"type":"message","ts":"300.000001"}`)},
		{Type: "message", TS: "301.000001", User: "UA", Text: "batch1-b", Raw: []byte(`{"type":"message","ts":"301.000001"}`)},
		{Type: "message", TS: "302.000001", User: "UA", Text: "batch2-a", Raw: []byte(`{"type":"message","ts":"302.000001"}`)},
		{Type: "message", TS: "303.000001", User: "UA", Text: "batch2-bad", Raw: []byte(`{"type":"message","ts":"303.000001"}`), Files: []File{{ID: "F03", URLPrivate: "https://files.slack.com/files-pri/F03"}}},
	}
	require.Error(t, imp.processPage(t.Context(), cc, msgs, sum))
	assert.Equal(t, 2, sum.MessagesAdded)
	ids, err := st.MessageExistsBatch(source.ID, []string{
		"C01:300.000001", "C01:301.000001", "C01:302.000001", "C01:303.000001",
	})
	require.NoError(t, err)
	assert.Contains(t, ids, "C01:300.000001")
	assert.Contains(t, ids, "C01:301.000001")
	assert.NotContains(t, ids, "C01:302.000001")
	assert.NotContains(t, ids, "C01:303.000001")
}

func TestResolveIdentityFailsClosedDuringPageWrite(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	imp := NewImporter(st, nil, "T01")
	imp.res.page = map[string]int64{"UA": 42}

	pid, err := imp.res.resolveID(t.Context(), "UA", conv)
	require.NoError(t, err)
	assert.Equal(t, int64(42), pid)

	pid, err = imp.res.resolveID(t.Context(), "UMISSING", conv)
	require.ErrorContains(t, err, "was not resolved before page write")
	assert.Zero(t, pid)

	var participants int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants`).Scan(&participants))
	assert.Zero(t, participants)
}

func TestProcessPageSetsIsFromMeForOwnerIdentity(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(source.ID, "owner@example.com", "manual"))
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UME"] = User{ID: "UME", Profile: UserProfile{Email: "owner@example.com", DisplayName: "Owner"}}
	imp.res.users["UOTHER"] = User{ID: "UOTHER", Profile: UserProfile{Email: "other@example.com", DisplayName: "Other"}}

	msgs := []Message{
		{Type: "message", TS: "400.000001", User: "UME", Text: "from owner", Raw: []byte(`{"type":"message","ts":"400.000001"}`)},
		{Type: "message", TS: "401.000001", User: "UOTHER", Text: "from other", Raw: []byte(`{"type":"message","ts":"401.000001"}`)},
	}
	require.NoError(t, imp.processPage(t.Context(), cc, msgs, &ImportSummary{}))

	var ownerFromMe, otherFromMe bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_from_me FROM messages WHERE source_id = ? AND source_message_id = ?`),
		source.ID, "C01:400.000001").Scan(&ownerFromMe))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_from_me FROM messages WHERE source_id = ? AND source_message_id = ?`),
		source.ID, "C01:401.000001").Scan(&otherFromMe))
	assert.True(t, ownerFromMe)
	assert.False(t, otherFromMe)
}

func TestThreadDrainChunksLargeReplyPage(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail reply 4 in chunk 2")
	prevSize := pageWriteBatchSize
	prevBudget := pageWriteBatchBudget
	pageWriteBatchSize = 2
	pageWriteBatchBudget = 0
	t.Cleanup(func() {
		pageWriteBatchSize = prevSize
		pageWriteBatchBudget = prevBudget
	})

	f := newFakeSlack(t)
	f.pageSize = 10
	var repliesCalls int
	f.onReplies = func(string, string) { repliesCalls++ }
	f.users = []map[string]any{{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}}}
	rootTS := ts(0)
	f.convs = []*fakeConv{{ID: "C01", Name: "test", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{{
		TS: rootTS, User: "UME", Text: "root", Replies: []fakeMsg{
			{TS: ts(1), ThreadTS: rootTS, User: "UME", Text: "r1"},
			{TS: ts(2), ThreadTS: rootTS, User: "UME", Text: "r2"},
			{TS: ts(3), ThreadTS: rootTS, User: "UME", Text: "r3"},
			{TS: ts(4), ThreadTS: rootTS, User: "UME", Text: "r4"},
			{TS: ts(5), ThreadTS: rootTS, User: "UME", Text: "r5"},
		},
	}}}}
	imp, opts := testImporter(t, f)
	limited := opts
	limited.Limit = 1
	_, err := imp.Import(t.Context(), limited)
	require.NoError(t, err)
	src, err := imp.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(t, err)
	repliesCalls = 0

	_, err = imp.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_fourth_reply BEFORE INSERT ON message_raw
		WHEN (SELECT source_message_id FROM messages WHERE id = NEW.message_id) = 'C01:`+ts(4)+`'
		BEGIN SELECT RAISE(ABORT, 'failed fourth reply'); END`)
	require.NoError(t, err)
	sum, err := imp.Import(t.Context(), opts)
	require.ErrorContains(t, err, "failed fourth reply")
	assert.Equal(t, 1, repliesCalls, "all five replies must arrive in a single API response")
	assert.Equal(t, 2, sum.RepliesFetched, "chunk 1 replies committed while chunk 2 rolled back")
	state := requireResumeState(t, imp, src.ID).EnsureConv("C01")
	require.Len(t, state.PendingThreads, 1)
	assert.Equal(t, ts(2), state.PendingThreads[0].DrainedTo, "resume point must sit at the last committed chunk")

	_, err = imp.store.DB().ExecContext(t.Context(), `DROP TRIGGER fail_fourth_reply`)
	require.NoError(t, err)
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 3, sum.RepliesFetched)
	ids, err := imp.store.MessageExistsBatch(src.ID, []string{
		"C01:" + ts(1), "C01:" + ts(2), "C01:" + ts(3), "C01:" + ts(4), "C01:" + ts(5),
	})
	require.NoError(t, err)
	assert.Len(t, ids, 5)
}

type funcRoundTripper func(*http.Request) (*http.Response, error)

func (fn funcRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestProcessPageReResolvesParticipantsAcrossBatches(t *testing.T) {
	prevSize := pageWriteBatchSize
	prevBudget := pageWriteBatchBudget
	pageWriteBatchSize = 1
	pageWriteBatchBudget = 0
	t.Cleanup(func() {
		pageWriteBatchSize = prevSize
		pageWriteBatchBudget = prevBudget
	})

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	targetID, err := st.EnsureParticipant("target@example.com", "Target", "example.com")
	require.NoError(t, err)
	memberTargetID, err := st.EnsureParticipant("member-target@example.com", "Member Target", "example.com")
	require.NoError(t, err)

	imp := NewImporter(st, nil, "T01")
	// Leave UA and UC without emails so merging their bare Slack participants
	// into targetID/memberTargetID keeps the surviving IDs on batch 2.
	imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{DisplayName: "Alice"}}
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "ub@example.com", DisplayName: "Bob"}}
	imp.res.users["UC"] = User{ID: "UC", Profile: UserProfile{DisplayName: "Carol"}}
	uaInitID, err := imp.res.resolveID(t.Context(), "UA", conv)
	require.NoError(t, err)
	ucInitID, err := imp.res.resolveID(t.Context(), "UC", conv)
	require.NoError(t, err)

	var merged bool
	client := NewClient("", "xoxp-test")
	client.mediaTransport = funcRoundTripper(func(r *http.Request) (*http.Response, error) {
		// Merge UA (sender) and UC (non-sender direct recipient) during the
		// post-commit media download window between batch 1 and batch 2.
		if err := st.MergeParticipantsContext(r.Context(), uaInitID, targetID); err != nil {
			return nil, err
		}
		if err := st.MergeParticipantsContext(r.Context(), ucInitID, memberTargetID); err != nil {
			return nil, err
		}
		merged = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("bytes")),
			Request:    r,
		}, nil
	})
	imp.client = client

	cc := &convScope{
		sourceID:  source.ID,
		convID:    conv,
		channelID: "C01",
		toRecipients: []messageRecipient{
			{id: uaInitID, name: "Alice", userID: "UA"},
			{id: ucInitID, name: "Carol", userID: "UC"},
		},
		opts: ImportOptions{AttachmentsDir: t.TempDir()},
	}
	msgs := []Message{
		{
			Type:  "message",
			TS:    "500.000001",
			User:  "UA",
			Text:  "batch 1 with media",
			Raw:   []byte(`{"type":"message","ts":"500.000001"}`),
			Files: []File{{ID: "F50", Name: "f.txt", Size: 5, URLPrivate: "https://files.slack.com/files-pri/F50"}},
		},
		{
			Type: "message",
			TS:   "501.000001",
			User: "UA",
			Text: "batch 2 after participant merge",
			Raw:  []byte(`{"type":"message","ts":"501.000001"}`),
		},
		{
			Type: "message",
			TS:   "502.000001",
			User: "UB",
			Text: "batch 3 with distinct sender after re-resolution",
			Raw:  []byte(`{"type":"message","ts":"502.000001"}`),
		},
	}
	require.NoError(t, imp.processPage(t.Context(), cc, msgs, &ImportSummary{}))
	require.True(t, merged, "media download must trigger inter-batch participant merge")

	for _, smid := range []string{"C01:500.000001", "C01:501.000001"} {
		var senderID int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`),
			source.ID, smid).Scan(&senderID))
		assert.Equal(t, targetID, senderID, "message %s must point to surviving merged participant", smid)
	}
	// Batch 2 (sent by UA -> targetID) must exclude targetID from "to" and use surviving memberTargetID for UC.
	var batch2To []int64
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT mr.participant_id FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_id = ? AND m.source_message_id = ? AND mr.recipient_type = 'to'`),
		source.ID, "C01:501.000001")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid int64
		require.NoError(t, rows.Scan(&pid))
		batch2To = append(batch2To, pid)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{memberTargetID}, batch2To, "direct recipients must refresh to surviving merged IDs and exclude merged sender")
	var batch3Sender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		source.ID, "C01:502.000001").Scan(&batch3Sender))
	assert.Positive(t, batch3Sender, "batch 3 sender must stay resolved after mid-page refresh")
}

func TestResolvePageNormalizesCachedIDAfterBatchMerge(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	emailTargetID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(t, err)

	imp := NewImporter(st, nil, "T01")
	// Pre-admit two Slack identifiers (U1 and U2) onto the same bare participant.
	imp.res.users["U1"] = User{ID: "U1", Profile: UserProfile{DisplayName: "Alice"}}
	imp.res.users["U2"] = User{ID: "U2", Profile: UserProfile{DisplayName: "Alice"}}
	bareID, err := imp.res.resolveID(t.Context(), "U1", conv)
	require.NoError(t, err)
	_, err = st.AssociateParticipantIdentifierContext(t.Context(), "slack", "T01:U2", bareID)
	require.NoError(t, err)
	// Resolve U2 once so it is fully admitted on bareID and hits the batch fast path.
	u2Before, err := imp.res.resolveID(t.Context(), "U2", conv)
	require.NoError(t, err)
	require.Equal(t, bareID, u2Before)

	// Now U1 learns Alice's email, which merges bareID into emailTargetID while
	// U2's fast-path entry in the same batch initially saw bareID.
	imp.res.users["U1"] = User{ID: "U1", Profile: UserProfile{Email: "alice@example.com", DisplayName: "Alice"}}
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	msgs := []Message{
		{Type: "message", TS: "600.000001", User: "U1", Text: "first triggers merge", Raw: []byte(`{"type":"message","ts":"600.000001"}`)},
		{Type: "message", TS: "601.000001", User: "U2", Text: "second shared bare participant", Raw: []byte(`{"type":"message","ts":"601.000001"}`)},
	}
	require.NoError(t, imp.processPage(t.Context(), cc, msgs, &ImportSummary{}))

	for _, smid := range []string{"C01:600.000001", "C01:601.000001"} {
		var senderID int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`),
			source.ID, smid).Scan(&senderID))
		assert.Equal(t, emailTargetID, senderID, "message %s must reference surviving merged participant", smid)
	}
}

func TestResolvePagePreservesCommittedMergeOnPartialConflict(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)

	mergeTargetID, err := st.EnsureParticipant("merge-target@example.com", "Alice", "example.com")
	require.NoError(t, err)
	conflictEmailID, err := st.EnsureParticipant("conflict@example.com", "Bob", "example.com")
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipantContext(t.Context(), conflictEmailID)
	require.NoError(t, err)

	imp := NewImporter(st, nil, "T01")
	imp.res.users["UMERGE"] = User{ID: "UMERGE", Profile: UserProfile{DisplayName: "Alice"}}
	imp.res.users["UCONFLICT"] = User{ID: "UCONFLICT", Profile: UserProfile{DisplayName: "Bob"}}
	oldMergeID, err := imp.res.resolveID(t.Context(), "UMERGE", conv)
	require.NoError(t, err)
	conflictBareID, err := imp.res.resolveID(t.Context(), "UCONFLICT", conv)
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipantContext(t.Context(), conflictBareID)
	require.NoError(t, err)

	// UMERGE now triggers a committed merge into mergeTargetID, while UCONFLICT
	// hits ErrPersonBindingConflict against conflictEmailID in the same batch.
	imp.res.users["UMERGE"] = User{ID: "UMERGE", Profile: UserProfile{Email: "merge-target@example.com", DisplayName: "Alice"}}
	imp.res.users["UCONFLICT"] = User{ID: "UCONFLICT", Profile: UserProfile{Email: "conflict@example.com", DisplayName: "Bob"}}
	cc := &convScope{
		sourceID:  source.ID,
		convID:    conv,
		channelID: "C01",
		// Simulate Slackdump / direct-chat cached recipient without userID refresh.
		toRecipients: []messageRecipient{{id: oldMergeID, name: "Alice"}},
		opts:         ImportOptions{NoMedia: true},
	}
	msgs := []Message{
		{Type: "message", TS: "700.000001", User: "UMERGE", Text: "merges first", Raw: []byte(`{"type":"message","ts":"700.000001"}`)},
		{Type: "message", TS: "701.000001", User: "UCONFLICT", Text: "conflicts second", Raw: []byte(`{"type":"message","ts":"701.000001"}`)},
	}
	require.NoError(t, imp.processPage(t.Context(), cc, msgs, &ImportSummary{}))
	assert.Equal(t, mergeTargetID, imp.res.currentID(oldMergeID), "committed merge must be recorded even when a later batch participant conflicts")

	var toPID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mr.participant_id FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_id = ? AND m.source_message_id = ? AND mr.recipient_type = 'to'`),
		source.ID, "C01:701.000001").Scan(&toPID))
	assert.Equal(t, mergeTargetID, toPID)
}

func TestProcessPageSequentialFallbackHonorsBatchBudget(t *testing.T) {
	cases := []struct {
		name  string
		first Message
	}{
		{
			name: "tombstone",
			first: Message{
				Type: "message", Subtype: "tombstone", TS: "800.000001", User: "UA",
				Text: "tombstone triggers sequential", Raw: []byte(`{"type":"message","ts":"800.000001"}`),
			},
		},
		{
			name: "oversized_rendered_attachment",
			first: Message{
				Type: "message", TS: "800.000001", BotID: "B01", Username: "Bot",
				Text:        "",
				Attachments: []LegacyAttachment{{Text: strings.Repeat("a", 17000)}},
				Raw:         []byte(`{"type":"message","ts":"800.000001","bot_id":"B01"}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevSize := pageWriteBatchSize
			prevBudget := pageWriteBatchBudget
			pageWriteBatchSize = 10
			pageWriteBatchBudget = 100 * time.Millisecond
			t.Cleanup(func() {
				pageWriteBatchSize = prevSize
				pageWriteBatchBudget = prevBudget
			})

			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("slack", "T01:UME")
			require.NoError(t, err)
			conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
			require.NoError(t, err)
			cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
			imp := NewImporter(st, nil, "T01")
			imp.res.users["UA"] = User{ID: "UA", Profile: UserProfile{Email: "ua@example.com", DisplayName: "Alice"}}

			base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			sum := &ImportSummary{}
			// Advance virtual time strictly per completed message so pre-write clock
			// reads cannot satisfy the budget assertion.
			imp.now = func() time.Time {
				return base.Add(time.Duration(sum.MessagesAdded) * 60 * time.Millisecond)
			}
			releaseFailure := installAttachmentInsertFailure(t, st)
			defer releaseFailure()

			msgs := []Message{
				tc.first,
				{Type: "message", TS: "801.000001", User: "UA", Text: "second in chunk 1", Raw: []byte(`{"type":"message","ts":"801.000001"}`)},
				{Type: "message", TS: "802.000001", User: "UA", Text: "chunk 2 ok", Raw: []byte(`{"type":"message","ts":"802.000001"}`)},
				{Type: "message", TS: "803.000001", User: "UA", Text: "chunk 2 bad", Raw: []byte(`{"type":"message","ts":"803.000001"}`), Files: []File{{ID: "F80", URLPrivate: "https://files.slack.com/files-pri/F80"}}},
			}
			require.Error(t, imp.processPage(t.Context(), cc, msgs, sum))
			assert.Equal(t, 2, sum.MessagesAdded)
			ids, err := st.MessageExistsBatch(source.ID, []string{"C01:800.000001", "C01:801.000001", "C01:802.000001", "C01:803.000001"})
			require.NoError(t, err)
			assert.Contains(t, ids, "C01:800.000001")
			assert.Contains(t, ids, "C01:801.000001")
			assert.NotContains(t, ids, "C01:802.000001")
			assert.NotContains(t, ids, "C01:803.000001")
		})
	}
}
