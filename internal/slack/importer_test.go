package slack

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// tsBase anchors test message times ~25h in the past: recent enough that
// thread roots stay inside the 30-day tracking lookback, old enough that
// offsets up to a few hours never land in the future.
var tsBase = time.Now().Add(-25 * time.Hour).UTC().Truncate(time.Second)

func TestSplitSlackIdentifier(t *testing.T) {
	tests := []struct {
		in         string
		team, user string
		ok         bool
	}{
		{"T01:UME", "T01", "UME", true},
		{"T01:", "T01", "", false},
		{":UME", "", "UME", false},
		{"T01", "T01", "", false},
		{"", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			team, user, ok := SplitIdentifier(tt.in)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.team, team)
				assert.Equal(t, tt.user, user)
			}
		})
	}
}

func TestImporterScopesParticipantResolver(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeSlack, "team-a:user-a")
	requirements.NoError(err)
	runID, err := st.StartSync(source.ID, sourceTypeSlack)
	requirements.NoError(err)
	scoped := NewImporter(st, nil, "team-a").scopedToSync(source.ID, runID)
	requirements.NoError(st.FailSync(runID, "worker stopped"))

	_, err = scoped.res.resolveID(t.Context(), "user-a", 0)
	requirements.ErrorIs(err, store.ErrSyncRunSuperseded)
}

// ts renders a Slack ts for offset minutes after tsBase.
func ts(minutes int) string {
	return strconv.FormatInt(tsBase.Add(time.Duration(minutes)*time.Minute).Unix(), 10) + ".000100"
}

// tsFresh renders a Slack ts for a message created "now": strictly after any
// backfill pin or sweep watermark taken earlier in the test, and before the
// start of any sweep that runs later (real replies are created at post time,
// never back-dated or in the future). The stamp keeps microsecond precision
// so it needs no lead over the clock. A lead would let the stamp cross UTC
// midnight while a sweep starting before it searches only the earlier day.
// Larger seq values order later; each step is one microsecond.
func tsFresh(seq int) string {
	return tsFormat(time.Now().Add(time.Duration(1+seq) * time.Microsecond))
}

// testWorkspace builds a fake workspace exercising every persist path:
// channels with threads, reactions, mentions, edits, bot messages, a group
// DM, and a 1:1 DM.
func testWorkspace(t *testing.T) *fakeSlack {
	t.Helper()
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "real_name": "Test User",
			"profile": map[string]any{"email": "me@example.com", "display_name": "Me"}},
		{"id": "UALICE", "name": "alice", "real_name": "Alice Example",
			"profile": map[string]any{"email": "alice@example.com", "display_name": "Alice"}},
		{"id": "UBOB", "name": "bob", "real_name": "Bob Example",
			"profile": map[string]any{}}, // no email: resolves by bare ID
	}
	general := &fakeConv{
		ID: "C01", Name: "general", Kind: "public",
		Members: []string{"UME", "UALICE", "UBOB"},
	}
	for i := range 8 {
		general.Msgs = append(general.Msgs, fakeMsg{TS: ts(i), User: "UALICE", Text: "hello " + strconv.Itoa(i)})
	}
	general.Msgs[1].Text = "ping <@UME> see <https://example.com|the docs>"
	general.Msgs[2].Reactions = []map[string]any{
		{"name": "thumbsup", "users": []string{"UME", "UBOB"}, "count": 2},
	}
	general.Msgs[3].Edited = true
	general.Msgs[4].User = ""
	general.Msgs[4].BotID = "B042"
	general.Msgs[4].Username = "deploybot"
	general.Msgs[4].Text = ""
	general.Msgs[4].LegacyAttachments = []map[string]any{
		{"fallback": "Build #42 failed on main"},
	}
	general.Msgs[5].Replies = []fakeMsg{
		{TS: ts(100), ThreadTS: general.Msgs[5].TS, User: "UBOB", Text: "reply one"},
		{TS: ts(101), ThreadTS: general.Msgs[5].TS, User: "UME", Text: "reply two"},
	}
	f.convs = []*fakeConv{
		general,
		{ID: "C02", Name: "secrets", Kind: "private",
			Members: []string{"UME", "UALICE"},
			Msgs:    []fakeMsg{{TS: ts(30), User: "UALICE", Text: "private hi"}}},
		{ID: "G01", Name: "mpdm-me--alice--bob-1", Kind: "mpim",
			Members: []string{"UME", "UALICE", "UBOB"},
			Msgs:    []fakeMsg{{TS: ts(10), User: "UME", Text: "group hi"}}},
		{ID: "D01", Kind: "im", IMUser: "UALICE",
			Msgs: []fakeMsg{{TS: ts(20), User: "UALICE", Text: "dm hi"}}},
	}
	return f
}

// totalWorkspaceMessages is the archived-row count for the full test
// workspace: 8 channel + 1 private + 1 mpim + 1 im top-level, plus 2 thread
// replies (the root re-upserts in place).
const totalWorkspaceMessages = 13

func TestImportPublicChannelsWithoutSearch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		limit     int
		runs      int
		wantCount int
	}{
		{name: "unlimited", runs: 1, wantCount: 12},
		{name: "limited thread walk", limit: 3, runs: 20, wantCount: 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			f := testWorkspace(t)
			f.scopes = "channels:read,channels:history,users:read,users:read.email"
			f.searchMissingScope = true
			f.onSearch = func(string, int) { assertions.Fail("token without search scope must not search") }
			f.convs = append(f.convs, &fakeConv{
				ID: "C03", Name: "announcements", Kind: "public", NotMember: true,
				Members: []string{"UALICE"},
				Msgs:    []fakeMsg{{TS: ts(40), User: "UALICE", Text: "public announcement"}},
			})
			imp, opts := testImporter(t, f)
			now := tsBase.Add(24 * time.Hour)
			imp.now = func() time.Time { return now }

			sum, err := imp.Import(t.Context(), opts)
			requirements.NoError(err)
			assertions.Equal(2, sum.ConversationsProcessed)
			var count int
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(11, count, "public messages and replies, including an unjoined channel")
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations WHERE source_conversation_id IN ('C02', 'G01', 'D01')`).Scan(&count))
			assertions.Zero(count, "private conversations must not enter the archive")

			// The first reply to an old, previously unthreaded message cannot be
			// found through an incremental history window. It requires a new walk.
			f.convs[0].Msgs[0].Replies = []fakeMsg{{TS: ts(1500), ThreadTS: ts(0), User: "UALICE", Text: "late public reply"}}
			if tc.limit > 0 {
				f.convs[0].Msgs = append(f.convs[0].Msgs, fakeMsg{TS: ts(1501), User: "UALICE", Text: "new root"})
			}
			now = now.Add(2 * time.Hour)
			opts.Limit = tc.limit
			for range tc.runs {
				sum, err = imp.Import(t.Context(), opts)
				requirements.NoError(err)
			}
			if tc.limit == 0 {
				assertions.Positive(sum.RepliesFetched)
			}
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(tc.wantCount, count, "resumed thread walks must leave room for new channel messages")

			_, err = imp.Import(t.Context(), opts)
			requirements.NoError(err)
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(tc.wantCount, count, "re-reading threads must not duplicate messages")
		})
	}
}

func testImporter(t *testing.T, f *fakeSlack) (*Importer, ImportOptions) {
	t.Helper()

	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	require.Equal(t, defaultCheckpointMinInterval, imp.checkpointMinInterval)
	imp.checkpointMinInterval = 0
	return imp, ImportOptions{TeamID: "T01", UserID: "UME", NoMedia: true}
}

func TestIncludeConversationSelectionPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		conv Conversation
		opts ImportOptions
		want bool
	}{
		{name: "default dm", conv: Conversation{IsIM: true}, want: true},
		{name: "excluded dm", conv: Conversation{IsIM: true}, opts: ImportOptions{ExcludeDMs: true}},
		{name: "default group dm", conv: Conversation{IsMpim: true}, want: true},
		{name: "excluded group dm", conv: Conversation{IsMpim: true}, opts: ImportOptions{ExcludeGroupDMs: true}},
		{name: "included channel", conv: Conversation{Name: "general"}, opts: ImportOptions{IncludeChannels: []string{"general"}}, want: true},
		{name: "excluded channel", conv: Conversation{Name: "general"}, opts: ImportOptions{ExcludeChannels: []string{"general"}}},
		{name: "private channel unaffected by dm toggle", conv: Conversation{Name: "private", IsPrivate: true}, opts: ImportOptions{ExcludeDMs: true, ExcludeGroupDMs: true}, want: true},
		{name: "dm ignores channel names", conv: Conversation{Name: "general", IsIM: true}, opts: ImportOptions{IncludeChannels: []string{"general"}, ExcludeDMs: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, includeConversation(&tt.conv, &tt.opts))
		})
	}
}

func TestImportPrivateChannelsAndDMsAreIndependent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		excludeDMs bool
		want       []string
	}{
		{name: "keep DMs", want: []string{"C01", "D01", "G01"}},
		{name: "public only", excludeDMs: true, want: []string{"C01"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			f := testWorkspace(t)
			imp, opts := testImporter(t, f)
			opts.ExcludePrivateChannels = true
			opts.ExcludeDMs = tt.excludeDMs
			opts.ExcludeGroupDMs = tt.excludeDMs
			_, err := imp.Import(t.Context(), opts)
			requirements.NoError(err)
			var ids []string
			rows, err := imp.store.DB().QueryContext(t.Context(), `SELECT source_conversation_id FROM conversations ORDER BY source_conversation_id`)
			requirements.NoError(err)
			defer func() { requirements.NoError(rows.Close()) }()
			for rows.Next() {
				var id string
				requirements.NoError(rows.Scan(&id))
				ids = append(ids, id)
			}
			requirements.NoError(rows.Err())
			assert.Equal(t, tt.want, ids)
		})
	}
}

func TestExcludedDMRetainsResumeStateAndThreadDebt(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
		{"id": "UALICE", "name": "alice", "profile": map[string]any{"email": "alice@example.com"}},
	}
	rootTS := ts(0)
	f.convs = []*fakeConv{{
		ID: "D01", Kind: "im", IMUser: "UALICE",
		Msgs: []fakeMsg{{
			TS: rootTS, User: "UALICE", Text: "root",
			Replies: []fakeMsg{
				{TS: ts(1), ThreadTS: rootTS, User: "UME", Text: "reply one"},
				{TS: ts(2), ThreadTS: rootTS, User: "UALICE", Text: "reply two"},
			},
		}},
	}}
	imp, opts := testImporter(t, f)
	limited := opts
	limited.Limit = 1
	_, err := imp.Import(t.Context(), limited)
	requirements.NoError(err)
	src, err := imp.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	requirements.NoError(err)
	before := requireResumeState(t, imp, src.ID).Conversations["D01"]
	requirements.NotNil(before)
	requirements.NotEmpty(before.PendingThreads)
	beforeCopy := *before
	beforeCopy.PendingThreads = append([]PendingThread(nil), before.PendingThreads...)

	f.mu.Lock()
	f.historyCalls = 0
	f.mu.Unlock()
	excluded := opts
	excluded.ExcludeDMs = true
	sum, err := imp.Import(t.Context(), excluded)
	requirements.NoError(err)
	assertions.Zero(sum.ConversationsProcessed)
	assertions.Zero(f.historyCalls)
	after := requireResumeState(t, imp, src.ID).Conversations["D01"]
	requirements.NotNil(after)
	assertions.Equal(beforeCopy, *after)
}

func TestReincludedDMRepaysThreadDebt(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
		{"id": "UALICE", "name": "alice", "profile": map[string]any{"email": "alice@example.com"}},
	}
	rootTS := ts(0)
	f.convs = []*fakeConv{{
		ID: "D01", Kind: "im", IMUser: "UALICE",
		Msgs: []fakeMsg{{
			TS: rootTS, User: "UALICE", Text: "root",
			Replies: []fakeMsg{{TS: ts(1), ThreadTS: rootTS, User: "UME", Text: "reply"}},
		}},
	}}
	imp, opts := testImporter(t, f)
	limited := opts
	limited.Limit = 1
	_, err := imp.Import(t.Context(), limited)
	requirements.NoError(err)

	excluded := opts
	excluded.ExcludeDMs = true
	_, err = imp.Import(t.Context(), excluded)
	requirements.NoError(err)

	sum, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.Equal(1, sum.ConversationsProcessed)
	src, err := imp.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	requirements.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	assertions.Empty(state.Conversations["D01"].PendingThreads)
	var replies int
	requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "D01:"+ts(1)).Scan(&replies))
	assertions.Equal(1, replies)
}

func TestImportMissingDirectoryUsers(t *testing.T) {
	t.Parallel()
	f := testWorkspace(t)
	f.userInfo = map[string]map[string]any{"UALICE": f.users[1]}
	f.users = f.users[:1]
	f.convs = []*fakeConv{f.convs[3], {
		ID: "C01", Name: "shared", Kind: "public", Members: []string{"UME", "UBOB"},
		Msgs: []fakeMsg{{TS: ts(1), User: "UEXT", Text: "hi"}, {TS: ts(2), User: "UEXT", Text: "again"}},
	}}
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"UALICE", "UBOB", "UEXT"}, f.infoCalls)
	var title, name, email sql.NullString
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), `
		SELECT c.title, p.display_name, p.email_address FROM conversations c
		JOIN messages m ON m.conversation_id = c.id JOIN participants p ON p.id = m.sender_id
		WHERE c.source_conversation_id = 'D01'`).Scan(&title, &name, &email))
	assert.Equal(t, "Alice", title.String)
	assert.Equal(t, "Alice", name.String)
	assert.Equal(t, "alice@example.com", email.String)
}

func TestImportKeepsGuestNameAfterFailedRefresh(t *testing.T) {
	t.Parallel()
	f := testWorkspace(t)
	f.userInfo = map[string]map[string]any{"UALICE": f.users[1], "UBOB": f.users[2]}
	f.users = f.users[:1]
	f.convs = []*fakeConv{f.convs[3], {
		ID: "D02", Kind: "im", IMUser: "UBOB",
		Msgs: []fakeMsg{{TS: ts(21), User: "UBOB", Text: "hello"}},
	}}
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)

	f.mu.Lock()
	f.userInfo = nil
	for i, dm := range f.convs {
		dm.Msgs = append(dm.Msgs, fakeMsg{TS: tsFresh(i), User: dm.IMUser, Text: "follow-up"})
	}
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"UALICE", "UBOB", "UALICE", "UBOB"}, f.infoCalls)
	for id, want := range map[string]string{"D01": "Alice", "D02": "Bob Example"} {
		var count int
		require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`
			SELECT COUNT(*) FROM conversations c
			JOIN messages m ON m.conversation_id = c.id
			JOIN message_recipients mr ON mr.message_id = m.id
			WHERE c.source_conversation_id = ? AND c.title = ?
			AND mr.recipient_type = 'from' AND mr.display_name = ?`), id, want, want).Scan(&count))
		assert.Equal(t, 2, count, id)
	}
}

func TestImportEndToEnd(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(4, sum.ConversationsProcessed)
	assert.Equal(2, sum.RepliesFetched)
	assert.Zero(sum.FetchErrors)

	var msgCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&msgCount))
	assert.Equal(totalWorkspaceMessages, msgCount)

	// Conversation types and titles.
	var title, convType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT title, conversation_type FROM conversations WHERE source_conversation_id = ?`), "C01").
		Scan(&title, &convType))
	assert.Equal("#general", title)
	assert.Equal("channel", convType)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT title, conversation_type FROM conversations WHERE source_conversation_id = ?`), "D01").
		Scan(&title, &convType))
	assert.Equal("Alice", title)
	assert.Equal("direct_chat", convType)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT title, conversation_type FROM conversations WHERE source_conversation_id = ?`), "C02").
		Scan(&title, &convType))
	assert.Equal("#secrets", title, "private channels archive like channels")
	assert.Equal("channel", convType)
	var privateMsgs int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages m JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = ?`), "C02").Scan(&privateMsgs))
	assert.Equal(1, privateMsgs)

	// Email-based identity: Alice deduped against mail archives by address.
	var aliceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM participants WHERE email_address = ?`), "alice@example.com").Scan(&aliceID))

	// Thread replies linked to their root.
	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = ? AND parent.source_message_id = ?`),
		"C01:"+ts(100), "C01:"+ts(5)).Scan(&linked))
	assert.Equal(1, linked)

	// Reactions: two users on message 2.
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ? AND r.reaction_value = 'thumbsup'`), "C01:"+ts(2)).Scan(&reactions))
	assert.Equal(2, reactions)

	// Mention row for <@UME>, with mrkdwn rendered in the body.
	var mentions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'mention'`), "C01:"+ts(1)).Scan(&mentions))
	assert.Equal(1, mentions)
	var fromRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(DISTINCT m.id)
		FROM messages m
		JOIN message_recipients mr ON mr.message_id = m.id
		WHERE m.message_type = 'slack' AND mr.recipient_type = 'from'`).Scan(&fromRows))
	assert.Equal(totalWorkspaceMessages, fromRows,
		"every Slack sender must use the shared from-recipient model as well as messages.sender_id")
	var directRecipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*)
		FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = ? AND mr.recipient_type = 'to'`), "D01").Scan(&directRecipients))
	assert.Equal(1, directRecipients, "a direct message must address the other member")
	var groupRecipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*)
		FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = ? AND mr.recipient_type = 'to'`), "G01").Scan(&groupRecipients))
	assert.Equal(2, groupRecipients, "a group DM must address every member except its sender")
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id
		WHERE m.source_message_id = ?`), "C01:"+ts(1)).Scan(&body))
	assert.Equal("ping @Me see the docs (https://example.com)", body)

	// Edited flag, bot sender, raw archive format.
	var edited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_edited FROM messages WHERE source_message_id = ?`), "C01:"+ts(3)).Scan(&edited))
	assert.True(edited)
	var botSender string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT p.display_name FROM messages m JOIN participants p ON p.id = m.sender_id
		WHERE m.source_message_id = ?`), "C01:"+ts(4)).Scan(&botSender))
	assert.Equal("deploybot", botSender)
	// The bot message's content lives in a legacy attachment (empty text);
	// its fallback must be the searchable body.
	var botBody string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), "C01:"+ts(4)).Scan(&botBody))
	assert.Equal("Build #42 failed on main", botBody)
	var rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mr.raw_format FROM message_raw mr JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ?`), "C01:"+ts(0)).Scan(&rawFormat))
	assert.Equal("slack_json", rawFormat)

	// Membership recorded.
	var members int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		WHERE c.source_conversation_id = ?`), "C01").Scan(&members))
	assert.Equal(3, members)
}

func TestImportKeepsSlackIdentityWhenEmailMergeConflicts(t *testing.T) {
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store
	previous, err := st.EnsureParticipantByIdentifierContext(t.Context(), "slack", "T01:UALICE", "Alice")
	require.NoError(t, err)
	byEmail, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(t, err)
	for _, participant := range []int64{previous, byEmail} { // the owner keeps two profiles
		_, _, err = st.CreatePersonFromParticipant(participant)
		require.NoError(t, err)
	}

	summary, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, summary.FetchErrors)
	owner, _, err := st.ParticipantByIdentifierContext(t.Context(), "slack", "T01:UALICE")
	require.NoError(t, err)
	assert.Equal(t, previous, owner)
	var messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE sender_id = ?`), previous).Scan(&messages))
	assert.Positive(t, messages)
}

func TestImportUsesNextCursorWhenHasMoreIsFalse(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	f.forceHasMoreFalse = true
	imp, opts := testImporter(t, f)

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(t, totalWorkspaceMessages, sum.MessagesAdded,
		"a non-empty next_cursor must continue history and reply pagination regardless of has_more")
}

func TestImportIncrementalCatchesNewMessagesAndLateReplies(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A new top-level message and a late reply to the (old) thread root —
	// both created "now" (real arrivals are never back-dated); the clock
	// warps forward so the next run's window pins past them.
	newTop := tsFresh(0)
	f.mu.Lock()
	general := f.conv("C01")
	general.Msgs = append(general.Msgs, fakeMsg{TS: newTop, User: "UBOB", Text: "fresh news"})
	lateReply := tsFresh(1)
	root := general.findRoot(ts(5))
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: root.TS, User: "UALICE", Text: "late reply"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, sum.RepliesFetched, "only the late reply is new; earlier replies are behind the thread cursor")

	for _, id := range []string{"C01:" + newTop, "C01:" + lateReply} {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), id).Scan(&n))
		assert.Equal(1, n, id)
	}
}

func TestReplySweepPersistsDirectChatRecipients(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	dmReply := tsFresh(0)
	mpimReply := tsFresh(1)
	f.mu.Lock()
	dmRoot := f.conv("D01").findRoot(ts(20))
	dmRoot.Replies = append(dmRoot.Replies,
		fakeMsg{TS: dmReply, ThreadTS: dmRoot.TS, User: "UME", Text: "late DM reply"})
	mpimRoot := f.conv("G01").findRoot(ts(10))
	mpimRoot.Replies = append(mpimRoot.Replies,
		fakeMsg{TS: mpimReply, ThreadTS: mpimRoot.TS, User: "UALICE", Text: "late group reply"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var dmRecipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'to'`),
		"D01:"+dmReply).Scan(&dmRecipients))
	assert.Equal(t, 1, dmRecipients, "late DM reply addresses the other member")

	var mpimRecipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'to'`),
		"G01:"+mpimReply).Scan(&mpimRecipients))
	assert.Equal(t, 2, mpimRecipients, "late MPIM reply addresses every member except its sender")
}

func TestImportIncrementalMidWindowFailureDoesNotAdvanceCursor(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Five new messages arriving "now": an incremental window of two pages
	// (fake pageSize 3, newest-first). Page one serves the newest three;
	// page two dies.
	burst := make([]string, 5)
	f.mu.Lock()
	general := f.conv("C01")
	for i := range 5 {
		burst[i] = tsFresh(i)
		general.Msgs = append(general.Msgs, fakeMsg{TS: burst[i], User: "UBOB", Text: "burst " + strconv.Itoa(i)})
	}
	f.failHistoryContinuations = true
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "a run with fetch errors must not report success")

	// The cursor must not have advanced past the unfetched older page: after
	// healing, ALL five burst messages are archived exactly once.
	f.mu.Lock()
	f.failHistoryContinuations = false
	f.mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	for i := range 5 {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+burst[i]).Scan(&n))
		assert.Equal(t, 1, n, "burst message %d", i)
	}
}

func TestBackfillThreadFetchFailureParksDrainDebt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// Backfill records each root as drain debt before its page's cursor
	// advances; a reply-fetch failure parks the debt entry at its resume
	// point, and the run must not report success.
	f.failReplies[ts(5)] = true
	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "a run with fetch errors must not report success")
	assert.Positive(sum.FetchErrors)

	// The replies never landed.
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(100)).Scan(&n))
	assert.Zero(n)

	// Healed: the resumed backfill refetches the page and its threads.
	f.mu.Lock()
	delete(f.failReplies, ts(5))
	f.mu.Unlock()
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(2, sum.RepliesFetched)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(100)).Scan(&n))
	assert.Equal(1, n)
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total, "page refetch after thread failure must not duplicate")
}

func TestImportHistoryFailureLeavesConversationResumable(t *testing.T) {
	t.Parallel()
	for _, refusal := range []bool{false, true} {
		name := "internal_error"
		if refusal {
			name = "not_in_channel"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			imp, opts := testImporter(t, f)
			st := imp.store
			if refusal {
				f.notInChannel["C01"] = true
			} else {
				f.failHistory["C01"] = true
			}
			sum, err := imp.Import(t.Context(), opts)
			require.Error(err)
			if refusal {
				message := "#general: Slack refused access because the connected account isn't in this channel; add it to the channel and sync again."
				assert.Equal([]string{message}, sum.RefusedChannels)
				var count int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM sync_run_items WHERE status = 'error' AND error_message = ?`), message).Scan(&count))
				assert.Equal(1, count)
			}
			var n int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "D01:"+ts(20)).Scan(&n))
			assert.Equal(1, n)
			f.mu.Lock()
			delete(f.notInChannel, "C01")
			delete(f.failHistory, "C01")
			f.mu.Unlock()
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			var total int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
			assert.Equal(totalWorkspaceMessages, total)
		})
	}
}

func TestImportInterruptResumesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// Cancel partway through the first run when the fake serves the second
	// history page, mid-conversation-walk.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	historyCalls := 0
	f.mu.Lock()
	f.onHistory = func(string) {
		historyCalls++
		if historyCalls == 2 {
			cancel()
		}
	}
	f.mu.Unlock()
	_, _ = imp.Import(ctx, opts)
	f.mu.Lock()
	f.onHistory = nil
	f.mu.Unlock()

	// Resume to completion: every message exactly once.
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(totalWorkspaceMessages, total)
	assert.Equal(distinct, total)
}

func TestImportFullReUpsertsInPlace(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	first, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Equal(totalWorkspaceMessages, first.MessagesAdded)
	require.Zero(first.MessagesUpdated)

	// An old message is edited at the source; only --full re-walks it.
	f.mu.Lock()
	f.conv("C01").Msgs[0].Text = "hello 0 (edited)"
	f.mu.Unlock()

	full := opts
	full.Full = true
	second, err := imp.Import(t.Context(), full)
	require.NoError(err)
	assert.Zero(second.MessagesAdded)
	assert.Equal(totalWorkspaceMessages, second.MessagesUpdated)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), "C01:"+ts(0)).Scan(&body))
	assert.Equal("hello 0 (edited)", body)
	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	assert.Equal(totalWorkspaceMessages, total, "full run must upsert, not duplicate")
}

func TestImportLimitLeavesBackfillResumable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// A cap below #general's 8 top-level messages: the first run must stop
	// early without marking the conversation complete or advancing past
	// unfetched pages.
	limited := opts
	limited.Limit = 4
	limited.NoThreads = true
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)
	var partial int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&partial))
	assert.Less(partial, 11, "limited run must stop before all top-level messages are archived")

	// An uncapped run completes the backfill: every message exactly once.
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(totalWorkspaceMessages, total, "limited first run must not lose messages")
	assert.Equal(distinct, total)
}

// oldThreadWorkspace builds a workspace whose only thread root is ~10 days
// old — far older than any recent-activity window, so reply capture can only
// come from mechanisms that key on the REPLY's creation time.
func oldThreadWorkspace(t *testing.T) (*fakeSlack, string) {
	t.Helper()
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	rootTS := ts(-14400) // ~10 days before tsBase
	f.convs = []*fakeConv{{
		ID: "C09", Name: "archive", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: rootTS, User: "UME", Text: "ancient root",
				Replies: []fakeMsg{{TS: ts(-14390), ThreadTS: rootTS, User: "UME", Text: "ancient reply"}}},
			{TS: ts(0), User: "UME", Text: "recent chatter"},
		},
	}}
	return f, rootTS
}

func TestSweepFindsLateReplyToAncientThread(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A NEW reply lands on the ~10-day-old thread after backfill. No
	// lookback window applies: the sweep discovers by the reply's creation
	// time, so root age is irrelevant (the old design's documented LB-3
	// blind spot).
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = ? AND parent.source_message_id = ?`),
		"C09:"+lateReply, "C09:"+rootTS).Scan(&linked))
	assert.Equal(t, 1, linked, "the sweep must archive and link a late reply to an ancient root")
}

// A failed canonical fetch parks the sweep's discovery as drain debt: the
// boundary may advance (the debt entry owns recovery), the run stays
// partial, and the next run's drain-first step archives the reply.
func TestSweepFetchFailureParksAsDrainDebt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	// The drain anchors its replies call at the thread's parsed ROOT ts.
	f.failReplies[rootTS] = true
	f.mu.Unlock()

	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "a sweep with a failed canonical fetch must not report success")
	assert.Positive(sum.FetchErrors)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Zero(n)

	// Healed: the watermark parked before the failed hit, so the next sweep
	// re-discovers and archives it — exactly once.
	f.mu.Lock()
	delete(f.failReplies, rootTS)
	f.mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	assert.Equal(1, n)
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total)
}

func TestSweepOverlapRecoversLateIndexedReplies(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A reply lands, but the search index has not served it yet when the
	// next sweep runs: the watermark (this sweep's pin) advances PAST its
	// creation time. The stored boundary means "archived through boundary
	// minus the lag margin", and the next sweep's floor overlaps back by
	// that margin — without the overlap, the late-indexed reply would sit
	// below the floor forever.
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	f.searchIndexedThrough = tsMinusMicro(lateReply) // index lag: hit not served yet
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Zero(n, "test setup: the reply must be invisible to search on this run")
	state := requireResumeState(t, imp, sum.SourceID)
	require.True(tsLess(lateReply, state.SweepWatermark),
		"test setup: the watermark must have advanced past the unindexed reply")

	// The index catches up; the overlapped floor must recover the reply.
	f.mu.Lock()
	f.searchIndexedThrough = ""
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Equal(1, n, "the overlapped floor must re-cover replies the index served late")
}

func TestCanonicalThreadAuditRecoversReplyNeverServedBySearch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The reply remains absent from search well beyond the overlap margin.
	// Search is useful discovery, but it cannot be the only durable
	// completeness mechanism because Slack publishes no indexing-lag bound.
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "never indexed"})
	f.searchIndexedThrough = tsMinusMicro(lateReply)
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Zero(n, "test setup: search must still hide the reply when the periodic audit is scheduled")

	imp.now = func() time.Time { return time.Now().Add(8*24*time.Hour + time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Equal(1, n,
		"a canonical history/thread audit must eventually recover replies regardless of search indexing lag")
}

// A canonical walk already fetched every thread whole, so the next one only
// owes threads that gained a reply since. Re-fetching the rest made each
// audit of a busy channel re-read its entire reply history.
func TestCanonicalThreadAuditSkipsThreadsSettledBeforeLastAudit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	quietRoot := ts(-14300)
	f.conv("C09").Msgs = append(f.conv("C09").Msgs, fakeMsg{
		TS: quietRoot, User: "UME", Text: "quiet root",
		Replies: []fakeMsg{
			{TS: ts(-14290), ThreadTS: quietRoot, User: "UME", Text: "quiet reply one"},
			{TS: ts(-14280), ThreadTS: quietRoot, User: "UME", Text: "quiet reply two"},
		},
	})
	imp, opts := testImporter(t, f)

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Equal(3, sum.RepliesFetched, "test setup: the initial walk fetches every reply")

	// One thread gains a reply that search never serves; the other is quiet.
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "never indexed"})
	f.searchIndexedThrough = tsMinusMicro(lateReply)
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Zero(sum.RepliesFetched, "test setup: this run only schedules the audit")

	imp.now = func() time.Time { return time.Now().Add(8*24*time.Hour + time.Minute) }
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(2, sum.RepliesFetched,
		"the audit must fetch the thread with a new reply and skip the quiet one")
	var n int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	assert.Equal(1, n, "the audit must still recover the reply search never served")
}

// An audit attempt that finds the conversation unreadable fetched no thread,
// so it must not count as coverage. Without search, the audit is the only
// reply discovery: a reply posted while access was lost has to be fetched
// once access returns.
func TestCanonicalThreadAuditOwesRepliesPostedWhileConversationUnreadable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	imp, opts := testImporter(t, f)
	start := time.Now()
	at := func(d time.Duration) { imp.now = func() time.Time { return start.Add(d) } }

	at(0)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Access is lost, and a reply lands an hour before the next sync.
	missed := tsFormat(start.Add(time.Hour))
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: missed, ThreadTS: rootTS, User: "UME", Text: "posted while unreadable"})
	f.handleGhost(f.conv("C09"))
	f.mu.Unlock()
	for _, d := range []time.Duration{2 * time.Hour, 2*time.Hour + time.Minute} {
		at(d)
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}

	f.mu.Lock()
	f.ghosts = nil
	f.mu.Unlock()
	for _, d := range []time.Duration{3 * time.Hour, 3*time.Hour + time.Minute, 3*time.Hour + 2*time.Minute} {
		at(d)
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}
	var n int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+missed).Scan(&n))
	require.Equal(1, n, "the audit after access returns must fetch the reply posted while unreadable")
}

// An audit can finish its history walk while --limit leaves threads queued.
// If access is lost before they are fetched, the drain drops them, so the
// walk's pin no longer proves those threads were fetched. Without search,
// the audit after access returns is the only way to find their replies.
func TestCanonicalThreadAuditOwesThreadsDroppedWhileConversationUnreadable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	imp, opts := testImporter(t, f)
	start := time.Now()
	at := func(d time.Duration) { imp.now = func() time.Time { return start.Add(d) } }
	count := func(sourceMessageID string) int {
		var n int
		require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), sourceMessageID).Scan(&n))
		return n
	}

	at(0)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	missed := tsFormat(start.Add(time.Hour))
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: missed, ThreadTS: rootTS, User: "UME", Text: "queued, never fetched"})
	f.mu.Unlock()

	// The audit reads its only history page, then the limit stops the
	// drain before it fetches the thread.
	limited := opts
	limited.Limit = 2
	at(2 * time.Hour)
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	require.Zero(count("C09:"+missed), "test setup: the limit must leave the thread queued")

	f.mu.Lock()
	f.handleGhost(f.conv("C09"))
	f.mu.Unlock()
	at(2*time.Hour + time.Minute)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	f.mu.Lock()
	f.ghosts = nil
	f.mu.Unlock()
	for _, d := range []time.Duration{3 * time.Hour, 3*time.Hour + time.Minute, 3*time.Hour + 2*time.Minute} {
		at(d)
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}
	require.Equal(1, count("C09:"+missed), "the audit after access returns must fetch the thread the drain dropped")
}

// Access can be lost after a walk reads its last history page but before it
// fetches that page's threads. The walk must not then certify coverage it
// never fetched: without search, the threads it dropped would be skipped as
// settled by every later audit.
func TestWalkStopsWhenRepliesFindConversationUnreadable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// lose runs the sync that loses reply access and returns the
		// reply that must be archived once access returns.
		lose func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, start time.Time) string
	}{
		{
			name: "initial walk",
			lose: func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, _ time.Time) string {
				t.Helper()
				_, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				return f.conv("C09").findRoot(rootTS).Replies[0].TS
			},
		},
		{
			name: "audit walk",
			lose: func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, start time.Time) string {
				t.Helper()
				f.mu.Lock()
				f.unreadableReplies = nil
				f.mu.Unlock()
				_, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				missed := tsFormat(start.Add(time.Hour))
				f.mu.Lock()
				root := f.conv("C09").findRoot(rootTS)
				root.Replies = append(root.Replies, fakeMsg{TS: missed, ThreadTS: rootTS, User: "UME", Text: "posted before access was lost"})
				f.unreadableReplies = map[string]bool{"C09": true}
				f.mu.Unlock()
				imp.now = func() time.Time { return start.Add(2 * time.Hour) }
				_, err = imp.Import(t.Context(), opts)
				require.NoError(t, err)
				return missed
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			f, rootTS := oldThreadWorkspace(t)
			f.scopes = "channels:read,channels:history,users:read,users:read.email"
			f.unreadableReplies = map[string]bool{"C09": true}
			imp, opts := testImporter(t, f)
			start := time.Now()
			imp.now = func() time.Time { return start }

			want := tc.lose(t, f, imp, opts, rootTS, start)
			count := func() int {
				var n int
				require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
					`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+want).Scan(&n))
				return n
			}
			require.Zero(count(), "test setup: the reply fetch must fail while access is lost")

			f.mu.Lock()
			f.unreadableReplies = nil
			f.mu.Unlock()
			for _, d := range []time.Duration{3 * time.Hour, 3*time.Hour + time.Minute, 3*time.Hour + 2*time.Minute} {
				imp.now = func() time.Time { return start.Add(d) }
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
			}
			require.Equal(1, count(), "the reply must be archived once access returns")
		})
	}
}

// --limit can stop a walk with threads queued from a page its cursor has
// already passed. If the next run drops them because the conversation is
// unreadable, the walk must revisit their roots once access returns instead
// of resuming past them and certifying coverage it never fetched.
func TestWalkRevisitsThreadsDroppedWhileConversationUnreadable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// queue runs the limited sync that leaves the thread queued and
		// returns the reply that must be archived once access returns.
		queue func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, start time.Time) string
	}{
		{
			name: "initial walk",
			queue: func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, _ time.Time) string {
				t.Helper()
				_, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				return f.conv("C09").findRoot(rootTS).Replies[0].TS
			},
		},
		{
			name: "audit walk",
			queue: func(t *testing.T, f *fakeSlack, imp *Importer, opts ImportOptions, rootTS string, start time.Time) string {
				t.Helper()
				unlimited := opts
				unlimited.Limit = 0
				_, err := imp.Import(t.Context(), unlimited)
				require.NoError(t, err)
				missed := tsFormat(start.Add(time.Hour))
				f.mu.Lock()
				root := f.conv("C09").findRoot(rootTS)
				root.Replies = append(root.Replies, fakeMsg{TS: missed, ThreadTS: rootTS, User: "UME", Text: "queued, then dropped"})
				f.mu.Unlock()
				imp.now = func() time.Time { return start.Add(2 * time.Hour) }
				_, err = imp.Import(t.Context(), opts)
				require.NoError(t, err)
				return missed
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			f, rootTS := oldThreadWorkspace(t)
			f.scopes = "channels:read,channels:history,users:read,users:read.email"
			// An older message puts a second history page behind the root.
			c := f.conv("C09")
			c.Msgs = append([]fakeMsg{{TS: ts(-15000), User: "UME", Text: "older chatter"}}, c.Msgs...)
			imp, opts := testImporter(t, f)
			start := time.Now()
			imp.now = func() time.Time { return start }
			limited := opts
			limited.Limit = 2

			want := tc.queue(t, f, imp, limited, rootTS, start)
			count := func() int {
				var n int
				require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
					`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+want).Scan(&n))
				return n
			}
			require.Zero(count(), "test setup: the limit must leave the thread queued")

			f.mu.Lock()
			f.unreadableReplies = map[string]bool{"C09": true}
			f.mu.Unlock()
			imp.now = func() time.Time { return start.Add(2*time.Hour + time.Minute) }
			_, err := imp.Import(t.Context(), opts)
			require.NoError(err)

			f.mu.Lock()
			f.unreadableReplies = nil
			f.mu.Unlock()
			for _, d := range []time.Duration{3 * time.Hour, 3*time.Hour + time.Minute, 3*time.Hour + 2*time.Minute} {
				imp.now = func() time.Time { return start.Add(d) }
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
			}
			require.Equal(1, count(), "the dropped thread's reply must be archived once access returns")
		})
	}
}

// A backfill begun under --no-threads and finished by a threaded run stamps
// AuditedThrough without having fetched its early threads; its catch-up walk
// owes them. If that catch-up finds the conversation unreadable, the stamp
// proves nothing, so the audit after access returns must fetch every thread.
func TestCatchUpAbandonedWhileUnreadableDoesNotCertifyThreads(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	// The root leads the first history page; older chatter fills the second.
	c := f.conv("C09")
	c.Msgs = []fakeMsg{{TS: ts(-15000), User: "UME", Text: "older chatter"}, *c.findRoot(rootTS)}
	reply := c.Msgs[1].Replies[0].TS
	imp, opts := testImporter(t, f)
	start := time.Now()
	at := func(d time.Duration) { imp.now = func() time.Time { return start.Add(d) } }
	count := func() int {
		var n int
		require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+reply).Scan(&n))
		return n
	}

	threadless := opts
	threadless.Limit, threadless.NoThreads = 1, true
	at(0)
	_, err := imp.Import(t.Context(), threadless)
	require.NoError(err)
	limited := opts
	limited.Limit = 1
	at(time.Minute)
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	require.Zero(count(), "test setup: the root's thread must still be owed to catch-up")

	f.mu.Lock()
	f.handleGhost(f.conv("C09"))
	f.mu.Unlock()
	at(2 * time.Minute)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	f.mu.Lock()
	f.ghosts = nil
	f.mu.Unlock()
	for _, d := range []time.Duration{3 * time.Hour, 3*time.Hour + time.Minute, 3*time.Hour + 2*time.Minute} {
		at(d)
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}
	require.Equal(1, count(), "the reply catch-up never fetched must be archived once access returns")
}

func TestWindowOverlapAbsorbsClockSkew(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// Run 1's clock runs 5 minutes AHEAD of Slack's: the window pin (our
	// clock) lands above message ts values (Slack's clock) that don't exist
	// yet. A message then arrives with a ts BELOW the stored pin.
	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	skewed := tsFresh(0) // real-clock ts, below run 1's skewed pin
	f.mu.Lock()
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: skewed, User: "UBOB", Text: "skewed arrival"})
	f.mu.Unlock()

	// The next window's floor overlaps back by the lag margin, so a
	// message hidden under the pin by clock skew is still fetched.
	imp.now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+skewed).Scan(&n))
	require.Equal(1, n, "a message below the pin by clock skew must be recovered by the window overlap")
}

func TestLoadResumeStateNewestBlobWins(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, _ := testImporter(t, f)
	st := imp.store

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)

	// Run A: a --limit run that SUCCEEDED mid-window — its success blob
	// carries a live (page cursor, pin) pair.
	midWindow := NewSyncState()
	mcs := midWindow.EnsureConv("C01")
	mcs.Done = true
	mcs.Cursor = "100.000001"
	mcs.BackfillCursor = "opaque-page-3"
	mcs.BackfillLatest = "150.000001"
	runA, err := st.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(st.CompleteSync(runA, mustMarshal(t, midWindow)))

	// Run B: completed that window (cleared the pair, advanced Cursor to
	// the pin) but FAILED later — it exists only as a checkpoint.
	cleared := NewSyncState()
	ccs := cleared.EnsureConv("C01")
	ccs.Done = true
	ccs.Cursor = "150.000001"
	runB, err := st.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(runB, &store.Checkpoint{PageToken: mustMarshal(t, cleared)}))
	require.NoError(st.FailSync(runB, "unrelated fetch failure"))

	// Resume must take the newest blob WHOLESALE. Blending would let run
	// A's stale page cursor and pin survive B's clears — an advanced
	// Cursor paired with a foreign page cursor and an inverted window.
	state := requireResumeState(t, imp, src.ID)
	got := state.EnsureConv("C01")
	assert.Equal("150.000001", got.Cursor)
	assert.Empty(got.BackfillCursor, "a completed window's cleared page cursor must not be resurrected")
	assert.Empty(got.BackfillLatest, "a completed window's cleared pin must not be resurrected")
}

func TestImportRejectsMalformedNewestResumeState(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	src, err := st.GetOrCreateSource("slack", opts.TeamID+":"+opts.UserID)
	require.NoError(err)
	runID, err := st.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(runID, &store.Checkpoint{PageToken: `{"version":`}))
	require.NoError(st.FailSync(runID, "interrupted"))

	_, err = imp.Import(t.Context(), opts)
	require.Error(err)
	assert.Contains(t, err.Error(), "load Slack resume state")
}

func TestFullImportRepairsMalformedNewestResumeState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		blob string
	}{
		{name: "invalid JSON", blob: `{"version":`},
		{name: "null conversation", blob: `{"conversations":{"C01":null}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			imp, opts := testImporter(t, f)
			st := imp.store

			src, err := st.GetOrCreateSource("slack", opts.TeamID+":"+opts.UserID)
			require.NoError(err)
			runID, err := st.StartSync(src.ID, "slack")
			require.NoError(err)
			require.NoError(st.UpdateSyncCheckpoint(runID, &store.Checkpoint{PageToken: tt.blob}))
			require.NoError(st.FailSync(runID, "interrupted"))

			opts.Full = true
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err, "--full must replace malformed durable state with a fresh repair session")

			var messages int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&messages))
			assert.Positive(messages, "the repair must traverse and archive the workspace")
		})
	}
}

func TestLoadResumeStateSurfacesDatabaseReadFailure(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	src, err := st.GetOrCreateSource("slack", opts.TeamID+":"+opts.UserID)
	require.NoError(err)
	require.NoError(st.DB().Close())

	_, err = imp.loadResumeState(t.Context(), src.ID)
	require.Error(err)
	assert.ErrorContains(err, "read latest Slack checkpoint")
}

func TestImportRestartsExpiredPersistedWindowCursorAtPinnedBound(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{{
		"id": "UME", "name": "me", "real_name": "Test User",
		"profile": map[string]any{"email": "me@example.com"},
	}}
	f.convs = []*fakeConv{{
		ID: "C01", Name: "general", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: ts(0), User: "UME", Text: "inside pinned window"},
			{TS: ts(2), User: "UME", Text: "above pinned window"},
		},
	}}
	f.invalidHistoryCursors["expired-window"] = true
	imp, opts := testImporter(t, f)
	opts.NoThreads = true

	pin := ts(1)
	state := NewSyncState()
	cs := state.EnsureConv("C01")
	cs.Done = true
	cs.Cursor = ts(-1)
	cs.BackfillCursor = "expired-window"
	cs.BackfillLatest = pin
	src, err := imp.store.GetOrCreateSource("slack", opts.TeamID+":"+opts.UserID)
	require.NoError(err)
	runID, err := imp.store.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(imp.store.CompleteSync(runID, mustMarshal(t, state)))

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Zero(sum.FetchErrors)

	got := requireResumeState(t, imp, src.ID).EnsureConv("C01")
	assert.Equal(pin, got.Cursor, "restarted pagination must retain the original window pin")
	assert.Empty(got.BackfillCursor)
	assert.Empty(got.BackfillLatest)

	var inside, above int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(0)).Scan(&inside))
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(2)).Scan(&above))
	assert.Equal(1, inside)
	assert.Zero(above, "restarting an expired page cursor must not widen the pinned window")
}

func TestImportRestartsExpiredPersistedCatchUpCursorAtPinnedBound(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{{
		"id": "UME", "name": "me", "real_name": "Test User",
		"profile": map[string]any{"email": "me@example.com"},
	}}
	rootTS := ts(-100)
	replyTS := ts(-50)
	f.convs = []*fakeConv{{
		ID: "C01", Name: "general", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{{
			TS: rootTS, User: "UME", Text: "old root",
			Replies: []fakeMsg{{TS: replyTS, ThreadTS: rootTS, User: "UME", Text: "owed reply"}},
		}},
	}}
	f.invalidHistoryCursors["expired-catch-up"] = true
	imp, opts := testImporter(t, f)

	pin := ts(0)
	state := NewSyncState()
	cs := state.EnsureConv("C01")
	cs.Done = true
	cs.Cursor = pin
	cs.ThreadsPending = true
	cs.CatchUpCursor = "expired-catch-up"
	cs.CatchUpLatest = pin
	cs.SweptThrough = tsFormat(imp.now())
	src, err := imp.store.GetOrCreateSource("slack", opts.TeamID+":"+opts.UserID)
	require.NoError(err)
	runID, err := imp.store.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(imp.store.CompleteSync(runID, mustMarshal(t, state)))

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Zero(sum.FetchErrors)

	got := requireResumeState(t, imp, src.ID).EnsureConv("C01")
	assert.Equal(pin, got.AuditedThrough, "restarted pagination must retain the original catch-up pin")
	assert.False(got.ThreadsPending)
	assert.Empty(got.CatchUpCursor)
	assert.Empty(got.CatchUpLatest)

	var replies int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+replyTS).Scan(&replies))
	assert.Equal(1, replies)
}

func TestImportSurfacesInvalidCursorWithoutPersistedPageCursor(t *testing.T) {
	t.Parallel()
	f := newFakeSlack(t)
	f.users = []map[string]any{{
		"id": "UME", "name": "me", "real_name": "Test User",
		"profile": map[string]any{"email": "me@example.com"},
	}}
	f.convs = []*fakeConv{{
		ID: "C01", Name: "general", Kind: "public", Members: []string{"UME"},
	}}
	f.invalidHistoryCursors[""] = true
	imp, opts := testImporter(t, f)
	opts.NoThreads = true

	sum, err := imp.Import(t.Context(), opts)
	require.Error(t, err)
	require.ErrorContains(t, err, "partial Slack sync")
	assert.Positive(t, sum.FetchErrors, "cursorless invalid_cursor must remain a visible fetch failure")
}

func mustMarshal(t *testing.T, s *SyncState) string {
	t.Helper()
	blob, err := s.Marshal()
	require.NoError(t, err)
	return blob
}

func requireResumeState(t *testing.T, imp *Importer, sourceID int64) *SyncState {
	t.Helper()
	state, err := imp.loadResumeState(t.Context(), sourceID)
	require.NoError(t, err)
	return state
}

func TestBackfillMediaReportsInvalidRaw(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_RAWBAD", "name": "b.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_RAWBAD/b.png",
			"permalink":   "https://testers.slack.com/files/F_RAWBAD"},
	}
	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	// Import with media deferred: the file becomes a pending marker.
	opts := ImportOptions{TeamID: "T01", UserID: "UME", NoMedia: true, AttachmentsDir: t.TempDir()}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The archived raw JSON is corrupted at rest. The media backfill must
	// report the run as PARTIAL with the pending work still counted — not
	// silently skip the message and report a clean, zero-pending sweep.
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "C01:"+ts(6)).Scan(&messageID))
	require.NoError(st.UpsertMessageRawWithFormat(messageID, []byte("{not json"), "slack_json"))

	opts.NoMedia = false
	sum, err := imp.BackfillMedia(t.Context(), opts)
	require.Error(err, "invalid archived raw must fail the media backfill as partial, not report success")
	require.Positive(sum.AttachmentsPending, "the skipped message's markers must stay in the pending count")

	// The marker remains discoverable for the next attempt (after --full).
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	require.Len(pending, 1)
}

func TestBackfillMediaReportsMissingRaw(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_RAWMISSING", "name": "missing.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_RAWMISSING/missing.png",
			"permalink":   "https://testers.slack.com/files/F_RAWMISSING"},
	}
	imp, opts := testImporter(t, f)
	st := imp.store
	opts.NoMedia = true
	opts.AttachmentsDir = t.TempDir()

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "C01:"+ts(6)).Scan(&messageID))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), messageID)
	require.NoError(err)

	sum, err := imp.BackfillMedia(t.Context(), opts)
	require.Error(err, "missing archived raw must report a partial media backfill")
	require.Positive(sum.AttachmentsPending,
		"missing raw is a per-item repair condition and must retain/count its pending marker")
}

func TestSweepDebtSurvivesDeletedAnchorReply(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Two late replies are discovered together; the budget defers their
	// drain to a later run. Between discovery and drain, the FIRST reply
	// is deleted at the source. The debt entry must anchor at the thread's
	// root — anchored at the (now dead) hit, the drain would drop the
	// whole entry as thread-gone and lose the surviving sibling below the
	// already-advanced watermark.
	r1, r2 := tsFresh(0), tsFresh(1)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies,
		fakeMsg{TS: r1, ThreadTS: rootTS, User: "UME", Text: "first"},
		fakeMsg{TS: r2, ThreadTS: rootTS, User: "UME", Text: "second"})
	f.mu.Unlock()

	// Discovery run: --limit 1 exhausts on the day-charge, so the debt is
	// recorded but undrained; the watermark advances well past both hits.
	imp.now = func() time.Time { return time.Now().Add(15 * time.Minute) }
	limited := opts
	limited.Limit = 1
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+r2).Scan(&n))
	require.Zero(n, "test setup: the drain must have been deferred")

	// The first reply is deleted at the source; later sweeps cannot help
	// (their overlapped floor is already above both hits).
	f.mu.Lock()
	root = f.conv("C09").findRoot(rootTS)
	root.Replies = root.Replies[:len(root.Replies)-2]
	root.Replies = append(root.Replies, fakeMsg{TS: r2, ThreadTS: rootTS, User: "UME", Text: "second"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(16 * time.Minute) }
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(17 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+r2).Scan(&n))
	require.Equal(1, n, "the surviving sibling must be drained via the root anchor despite the deleted hit")
}

func TestGapRecoveryResetsInFlightCatchUp(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	// A legacy G-prefixed channel (non-C: gap recovery uses the catch-up
	// walk) big enough that a limited catch-up stays mid-flight for
	// several runs, plus a channel keeping the watermark moving.
	oldRoot := fakeMsg{TS: ts(0), User: "UME", Text: "old root",
		Replies: []fakeMsg{{TS: ts(1), ThreadTS: ts(0), User: "UME", Text: "old reply"}}}
	legacy := &fakeConv{ID: "G05", Name: "legacy", Kind: "private", Members: []string{"UME"}, Msgs: []fakeMsg{oldRoot}}
	for i := range 12 {
		legacy.Msgs = append(legacy.Msgs, fakeMsg{TS: ts(100 + i), User: "UME", Text: "top " + strconv.Itoa(i)})
	}
	f.convs = []*fakeConv{legacy,
		{ID: "C11", Name: "keep", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(2), User: "UME", Text: "keep hi"}}}}
	imp, opts := testImporter(t, f)
	st := imp.store

	// --no-threads backfill leaves catch-up debt; one limited threaded run
	// starts the walk and leaves it MID-FLIGHT under its original pin.
	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)
	limited := opts
	limited.Limit = 4
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)

	// A new root arrives ABOVE the walk's pin and is archived by a window
	// walk whose own pin lands well past it — so later windows' overlap
	// floors (cursor − margin) sit above the root and never re-fetch it,
	// exactly like a months-old root in production. Then, while the
	// channel is excluded, it gains a reply and the watermark certifies
	// past it.
	newRoot := tsFresh(0)
	f.mu.Lock()
	f.conv("G05").Msgs = append(f.conv("G05").Msgs, fakeMsg{TS: newRoot, User: "UME", Text: "root above pin"})
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)

	gapReply := tsFresh(5)
	f.mu.Lock()
	f.conv("G05").findRoot(newRoot).Replies = []fakeMsg{{TS: gapReply, ThreadTS: newRoot, User: "UME", Text: "reply while excluded"}}
	f.mu.Unlock()
	excluded := opts
	excluded.ExcludeChannels = []string{"legacy"}
	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	_, err = imp.Import(t.Context(), excluded)
	require.NoError(err)

	// Re-entry: gap recovery fires while the old walk is still mid-flight.
	// It must RESET the walk — resumed under its original pin, the walk
	// would never anchor the new root, then clear the flag as if done,
	// and the stamped-forward boundary would certify the reply covered.
	imp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(3 * time.Hour) }
	for range 8 {
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "G05:"+gapReply).Scan(&n))
	require.Equal(1, n, "gap recovery must re-pin an in-flight catch-up walk so absence-era replies to post-pin roots are anchored")
}

func TestFileWithoutPermalinkKeepsPendingMarker(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	// Slack serves a hosted file with NO permalink: the marker row must
	// still land (the store silently skips empty-storage-path rows, which
	// would make the file invisible to backfill forever, with no error).
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_NOPERM", "name": "n.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_NOPERM/n.png"},
	}
	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	client.mediaTransport = &recordingTransport{body: "png07"}
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	opts := ImportOptions{TeamID: "T01", UserID: "UME", NoMedia: true, AttachmentsDir: t.TempDir()}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	require.Len(pending, 1, "a permalink-less file must still leave a durable pending marker")

	// And the backfill can pay it.
	opts.NoMedia = false
	sum, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	require.Equal(1, sum.AttachmentsDownloaded)
}

func TestCatchUpDebtNotStarvedBySaturatedWindows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	oldRoot := fakeMsg{TS: ts(0), User: "UME", Text: "old root"}
	for i := range 3 {
		oldRoot.Replies = append(oldRoot.Replies,
			fakeMsg{TS: ts(i + 1), ThreadTS: oldRoot.TS, User: "UME", Text: "old reply " + strconv.Itoa(i)})
	}
	conv := &fakeConv{ID: "C70", Name: "busy", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{oldRoot}}
	for i := range 5 {
		conv.Msgs = append(conv.Msgs, fakeMsg{TS: ts(100 + i), User: "UME", Text: "old top " + strconv.Itoa(i)})
	}
	f.convs = []*fakeConv{conv}
	imp, opts := testImporter(t, f)
	st := imp.store

	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)

	// Top-level traffic saturates the --limit budget EVERY run. Catch-up
	// debt is finite; junior to the window walk it would get zero budget
	// forever, while the windows keep up and the run looks healthy.
	limited := opts
	limited.Limit = 4
	for k := 1; k <= 8; k++ {
		f.mu.Lock()
		for i := range 4 {
			arrival := tsFormat(time.Now().Add(time.Duration(k-1)*time.Minute + time.Duration(10+i)*time.Second))
			f.conv("C70").Msgs = append(f.conv("C70").Msgs, fakeMsg{TS: arrival, User: "UME", Text: "arrival"})
		}
		f.mu.Unlock()
		warp := time.Duration(k) * time.Minute
		imp.now = func() time.Time { return time.Now().Add(warp) }
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
	}

	for i := range 3 {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C70:"+ts(i+1)).Scan(&n))
		require.Equal(1, n, "catch-up debt must converge even when windows saturate the budget (reply %d)", i)
	}
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	require.False(requireResumeState(t, imp, src.ID).EnsureConv("C70").ThreadsPending,
		"the finite catch-up debt must clear; it is senior to new window work")
}

func TestCrashBeforeSweepStampsCoverage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// The very first (threaded) run completes #general's initial walk but
	// dies at the LAST conversation — BEFORE the sweep phase ever runs, so
	// no adoption happens. The completing walk must have stamped its own
	// coverage: later runs advance Cursor with every window, and a
	// boundary guessed from Cursor would sit past the interval.
	imp.checkpointMinInterval = time.Hour
	f.mu.Lock()
	f.onHistory = func(channelID string) {
		if channelID == "D01" {
			_ = dropReactionsTable(t.Context(), st.DB())
		}
	}
	f.mu.Unlock()
	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "the store failure at the last conversation is fatal")
	state := requireResumeState(t, imp, sum.SourceID)
	require.True(state.EnsureConv("C01").Done, "the first conversation's walk completed")
	require.NotEmpty(state.EnsureConv("C01").SweptThrough,
		"a completing threaded initial walk must stamp its own reply coverage")

	// A reply lands in the crash-to-restart interval; the healed run, 20
	// minutes later, must sweep it — its floor derives from the stamp, not
	// from the Cursor the new window is about to advance.
	intervalReply := tsFresh(0)
	f.mu.Lock()
	f.onHistory = nil
	root := f.conv("C01").findRoot(ts(5))
	root.Replies = append(root.Replies, fakeMsg{TS: intervalReply, ThreadTS: ts(5), User: "UALICE", Text: "interval reply"})
	f.mu.Unlock()
	require.NoError(st.InitSchema())

	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+intervalReply).Scan(&n))
	require.Equal(1, n, "a reply created between a crash-before-sweep and the restart must not fall below the boundary")
}

func TestLegacyStampLessStateTriggersCatchUp(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// A legacy blob: conversation done, Cursor advanced by many windows,
	// NO SweptThrough stamp (written before completion-stamping existed).
	// The reply below Cursor − margin is invisible to any sweep whose
	// boundary is guessed from Cursor; only a conservative catch-up walk
	// can recover it.
	legacyReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: legacyReply, ThreadTS: rootTS, User: "UME", Text: "pre-stamp reply"})
	f.mu.Unlock()

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	legacy := NewSyncState()
	lcs := legacy.EnsureConv("C09")
	lcs.Done = true
	lcs.Cursor = tsFormat(time.Now().Add(30 * time.Minute))
	runA, err := st.StartSync(src.ID, "slack")
	require.NoError(err)
	require.NoError(st.CompleteSync(runA, mustMarshal(t, legacy)))

	imp.now = func() time.Time { return time.Now().Add(31 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(32 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+legacyReply).Scan(&n))
	require.Equal(1, n, "a stamp-less legacy state must recover via the conservative catch-up walk, not a Cursor-guessed boundary")
}

func TestMaintenanceRepairsReplyEdits(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A REPLY is edited at the source. Plain runs ignore post-capture
	// mutations; --maintenance promises to repair recent messages —
	// replies included, which history alone can never serve.
	f.mu.Lock()
	f.conv("C09").findRoot(rootTS).Replies[0].Text = "ancient reply (stealth edit)"
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	replyID := "C09:" + f.conv("C09").findRoot(rootTS).Replies[0].TS
	readBody := func() string {
		var body string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT mb.body_text FROM message_bodies mb
			JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), replyID).Scan(&body))
		return body
	}
	assert.Equal("ancient reply", readBody(), "plain runs ignore post-capture reply edits")

	maint := opts
	maint.Maintenance = true
	_, err = imp.Import(t.Context(), maint)
	require.NoError(err)
	assert.Equal("ancient reply (stealth edit)", readBody(), "--maintenance must repair reply edits, not only top-level messages")
}

func TestMaintenanceNotInChannelReplies(t *testing.T) {
	t.Parallel()
	f, _ := oldThreadWorkspace(t)
	f.convs = nil
	for i := range 2 {
		c := &fakeConv{ID: fmt.Sprintf("C%02d", i), Name: fmt.Sprintf("channel%d", i), Kind: "public", Members: []string{"UME"}}
		for j := range 12 {
			root := ts(j + 1)
			c.Msgs = append(c.Msgs, fakeMsg{TS: root, User: "UME", Text: "root", Replies: []fakeMsg{{TS: ts(j + 100), ThreadTS: root, User: "UME", Text: "reply"}}})
		}
		f.convs = append(f.convs, c)
	}
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	f.mu.Lock()
	f.onReplies = func(channel, _ string) { f.notInChannel[channel] = true }
	f.mu.Unlock()
	opts.Maintenance = true
	sum, err := imp.Import(t.Context(), opts)
	require.Error(t, err)
	assert.Equal(t, 26, sum.FetchErrors)
	require.Len(t, sum.RefusedChannels, 2)
	var count int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_run_items WHERE sync_run_id = (SELECT MAX(id) FROM sync_runs) AND status = 'error' AND phase = 'fetch'`).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestMaintenanceNoThreadsRepairsOnlyTopLevelMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	f.mu.Lock()
	f.conv("C01").Msgs[7].Text = "hello 7 (maintenance edit)"
	f.conv("C01").Msgs[5].Replies[0].Text = "reply one (maintenance edit)"
	f.mu.Unlock()

	combined := opts
	combined.Maintenance = true
	combined.NoThreads = true
	_, err = imp.Import(t.Context(), combined)
	require.NoError(err)

	readBody := func(sourceMessageID string) string {
		var body string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT mb.body_text FROM message_bodies mb
			JOIN messages m ON m.id = mb.message_id
			WHERE m.source_message_id = ?`), sourceMessageID).Scan(&body))
		return body
	}
	assert.Equal("hello 7 (maintenance edit)", readBody("C01:"+ts(7)),
		"--maintenance must still repair top-level messages")
	assert.Equal("reply one", readBody("C01:"+ts(100)),
		"--no-threads must suppress maintenance reply traversal")
}

func TestFirstReplyToUnthreadedMessageRecoveredByCatchUp(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	// A channel with NO threads at all when the --no-threads backfill runs.
	f.convs = []*fakeConv{{
		ID: "C60", Name: "quiet", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: ts(0), User: "UME", Text: "plain old message"},
			{TS: ts(1), User: "UME", Text: "another plain one"},
		},
	}}
	imp, opts := testImporter(t, f)
	st := imp.store

	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)

	// The old message gains its FIRST reply, and further --no-threads
	// windows advance Cursor well past it. The conversation has never been
	// swept, so the first threaded run's boundary adoption falls back to
	// Cursor — the reply sits below every future sweep floor. Only an
	// unconditionally-flagged catch-up walk (which re-reads history at ITS
	// OWN time, when the message reports reply_count) can recover it.
	firstReply := tsFresh(0)
	f.mu.Lock()
	f.conv("C60").findRoot(ts(0)).Replies = []fakeMsg{{TS: firstReply, ThreadTS: ts(0), User: "UME", Text: "first ever reply"}}
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	_, err = imp.Import(t.Context(), noThreads)
	require.NoError(err)

	imp.now = func() time.Time { return time.Now().Add(21 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = ? AND parent.source_message_id = ?`),
		"C60:"+firstReply, "C60:"+ts(0)).Scan(&linked))
	require.Equal(1, linked, "a first reply to a message that was unthreaded during a --no-threads backfill must be recovered")
}

func TestFailedRunPersistsFinalState(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	before := requireResumeState(t, imp, sum.SourceID)

	// Fresh work lands in TWO conversations; the store breaks between them
	// (the fake drops the reactions table just before serving the LAST
	// conversation's history, so the first conversation's window completes
	// and the last one's persist fails fatally). With throttled flushes
	// suppressed, the ONLY record of the first conversation's completed
	// window is the failure-path checkpoint — a plain FailSync would
	// resume from the pre-run baseline and silently discard that progress.
	imp.checkpointMinInterval = time.Hour
	okMsg, badMsg := tsFresh(0), tsFresh(1)
	f.mu.Lock()
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: okMsg, User: "UALICE", Text: "fine"})
	f.conv("D01").Msgs = append(f.conv("D01").Msgs, fakeMsg{TS: badMsg, User: "UALICE", Text: "plain"})
	f.onHistory = func(channelID string) {
		if channelID == "D01" {
			_ = dropReactionsTable(t.Context(), st.DB())
		}
	}
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "the reactions write failure is fatal")

	after := requireResumeState(t, imp, sum.SourceID)
	assert.True(tsLess(before.EnsureConv("C01").Cursor, after.EnsureConv("C01").Cursor),
		"the failure-path checkpoint must persist the completed first conversation's progress")

	f.mu.Lock()
	f.onHistory = nil
	f.mu.Unlock()
	require.NoError(st.InitSchema())
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	require.Equal(distinct, total)
}

func TestInitialWalkPinPersistsAcrossResumedRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	// The initial walk spans several limited runs. Its pin must be the
	// FIRST run's instant, persisted across resumes: on completion Cursor
	// becomes that pin, and the sweep-boundary adoption stamps it — a pin
	// refreshed per resume would stamp a later instant, and a reply
	// created mid-backfill to an already-walked root would land below the
	// adopted floor forever.
	limited := opts
	limited.Limit = 2
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)

	midBackfillReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: midBackfillReply, ThreadTS: rootTS, User: "UME", Text: "mid-backfill reply"})
	f.mu.Unlock()

	// Later resumes run 20+ minutes on: a refreshed pin would place the
	// adopted boundary (minus the overlap margin) above the reply.
	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	for range 8 {
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	imp.now = func() time.Time { return time.Now().Add(21 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+midBackfillReply).Scan(&n))
	require.Equal(1, n, "a reply created mid-backfill must stay above the adopted sweep boundary (original pin)")
}

func TestStoreWriteFailureHoldsCursorAndResumes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A new message arrives carrying reactions, and the reactions table is
	// gone (standing in for any sick-database write failure). The run must
	// FAIL with the cursor held — counting the failure and advancing would
	// permanently omit the rows while reporting success.
	fresh := tsFresh(0)
	f.mu.Lock()
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: fresh, User: "UALICE", Text: "reacted",
		Reactions: []map[string]any{{"name": "tada", "users": []string{"UME", "UBOB"}, "count": 2}}})
	f.mu.Unlock()
	err = dropReactionsTable(t.Context(), st.DB())
	require.NoError(err)

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "a failed auxiliary store write must fail the run, not count and continue")

	// The database heals (InitSchema is idempotent); the held cursor makes
	// the next run refetch the message and persist everything exactly once.
	require.NoError(st.InitSchema())
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "C01:"+fresh).Scan(&reactions))
	require.Equal(2, reactions, "the held cursor must let the healed run recover the lost rows")
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	require.Equal(distinct, total)
}

func TestAttachmentRowFailureFailsRun(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A new message carries a file, and the attachment rows cannot be
	// written. This is THE permanent-loss vector: without a durable pending
	// marker the file is invisible to backfill-slack-media forever, so the
	// run must stop rather than advance past it.
	fresh := tsFresh(0)
	f.mu.Lock()
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: fresh, User: "UALICE", Text: "with file",
		Files: []map[string]any{{"id": "F_HELD", "name": "h.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_HELD/h.png",
			"permalink":   "https://testers.slack.com/files/F_HELD"}}})
	f.mu.Unlock()
	releaseFailure := installAttachmentInsertFailure(t, st)

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "a failed attachment row write must fail the run — the marker was never durable")

	releaseFailure()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var marker int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM attachments WHERE source_attachment_id = ?`), "slack:F_HELD").Scan(&marker))
	require.Equal(1, marker, "the healed run must persist the (pending) attachment row exactly once")
}

// installAttachmentInsertFailure makes the real database reject attachment
// inserts until the returned function removes the trigger.
func installAttachmentInsertFailure(t *testing.T, st *store.Store) func() {
	t.Helper()
	require := require.New(t)

	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_slack_attachment_insert()
			RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'forced attachment insert failure';
			END;
			$$`)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_slack_attachment_insert
			BEFORE INSERT ON attachments
			FOR EACH ROW EXECUTE FUNCTION fail_slack_attachment_insert()`)
		require.NoError(err)
		return func() {
			_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_slack_attachment_insert ON attachments`)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `DROP FUNCTION IF EXISTS fail_slack_attachment_insert()`)
			require.NoError(err)
		}
	}

	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_slack_attachment_insert
		BEFORE INSERT ON attachments
		FOR EACH ROW BEGIN
			SELECT RAISE(ABORT, 'forced attachment insert failure');
		END`)
	require.NoError(err)
	return func() {
		_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_slack_attachment_insert`)
		require.NoError(err)
	}
}

func TestMembershipFetchFailureMarksRunPartial(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	f.failMembers["C01"] = true
	imp, opts := testImporter(t, f)
	st := imp.store

	// Membership failures stay ISOLATED (message archiving proceeds) but
	// honest: the run reports partial instead of success.
	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "a members-listing outage is a fetch failure; the run must not report success")
	require.Positive(sum.FetchErrors)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(0)).Scan(&n))
	require.Equal(1, n, "isolation: the channel's messages still archive despite the membership failure")
}

func TestMPIMMembershipFailureHoldsHistoryUntilRecipientsAvailable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.failMembers["G01"] = true
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "an MPIM membership outage must leave the run partial")
	require.Positive(sum.FetchErrors)

	var messages int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = ?`), "G01").Scan(&messages))
	assert.Zero(messages, "MPIM history must not advance without the recipient snapshot")

	state := requireResumeState(t, imp, sum.SourceID).EnsureConv("G01")
	assert.False(state.Done)
	assert.Empty(state.Cursor)

	f.failMembers["G01"] = false
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var recipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'to'`),
		"G01:"+ts(10)).Scan(&recipients))
	assert.Equal(2, recipients, "the retry archives MPIM history with complete recipients")
}

func TestLimitedSweepDrainsBigTailAcrossRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A swept thread grows a 30-reply tail. A limited sweep must not fetch
	// it wholesale — the tail becomes drain debt, paid in budget-sized,
	// reply-granular pages across runs.
	tail := make([]string, 30)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	for i := range tail {
		tail[i] = tsFresh(i)
		root.Replies = append(root.Replies, fakeMsg{TS: tail[i], ThreadTS: rootTS, User: "UME", Text: "tail " + strconv.Itoa(i)})
	}
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	limited := opts
	limited.Limit = 4
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	// Count just the tail replies present after one limited run.
	tailIDs := make([]string, len(tail))
	for i, ts := range tail {
		tailIDs[i] = "C09:" + ts
	}
	tailCount := func() int {
		archived, err := st.ArchivedSourceMessageIDs(t.Context(), sum.SourceID, tailIDs)
		require.NoError(err)
		return len(archived)
	}
	count := tailCount()
	assert.LessOrEqual(count, 8, "a --limit 4 run must not fetch a 30-reply tail wholesale")

	runs := 0
	for ; runs < 15 && count < 30; runs++ {
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
		count = tailCount()
	}
	require.Equal(30, count, "the tail must drain within 15 further limited runs")
	t.Logf("tail drained in %d limited runs after the first", runs)
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	assert.Equal(30, tailCount(), "a further limited import keeps the tail complete")
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total)
}

func TestRepairCompletesDespiteDepartedConversations(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A repair session starts and partially walks #general…
	full := opts
	full.Full = true
	full.Limit = 3
	_, err = imp.Import(t.Context(), full)
	require.NoError(err)

	// …then #general is excluded from scope. Completion is a question
	// about the currently ELIGIBLE set: the unreachable conversation must
	// not wedge the session open forever (its generation-reset Done flag
	// already guarantees a fresh walk if it ever re-enters).
	excluded := opts
	excluded.ExcludeChannels = []string{"general"}
	for range 3 {
		_, err = imp.Import(t.Context(), excluded)
		require.NoError(err)
	}

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	assert.False(state.RepairPending,
		"a conversation that left the eligible set must not hold the repair session open")
}

func TestLimitOneSweepConverges(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	f.mu.Unlock()

	// Guaranteed-first-unit rule: at --limit 1 the sweep's day-charge alone
	// exhausts the budget, so without the progress guarantee every run
	// would park at the same boundary before its first fetch, forever.
	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	limited := opts
	limited.Limit = 1
	for range 3 {
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Equal(1, n, "--limit 1 sweeps must still make durable progress every run")
}

func TestFullRepairSurvivesInterruption(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// An old message is edited at the source; --full is the repair path.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	historyCalls := 0
	f.mu.Lock()
	f.conv("C01").Msgs[0].Text = "hello 0 (repaired)"
	f.onHistory = func(string) {
		historyCalls++
		if historyCalls == 2 {
			cancel()
		}
	}
	f.mu.Unlock()

	// The repair run dies mid-walk. Its generation-stamped checkpoint must
	// SUPERSEDE the pre-repair success blob — field-wise blending would OR
	// the old Done flags over the fresh partial cursors and silently
	// abandon the repair half-done.
	full := opts
	full.Full = true
	_, _ = imp.Import(ctx, full)
	f.mu.Lock()
	f.onHistory = nil
	f.mu.Unlock()

	// A PLAIN run continues (and completes) the repair session.
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), "C01:"+ts(0)).Scan(&body))
	assert.Equal("hello 0 (repaired)", body, "an interrupted --full must be finished by later runs, not abandoned")
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total)

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	assert.False(state.RepairPending, "the repair session clears once everything is walked and paid")
}

func TestScopedFullRepairConverges(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The OLDEST message is edited: a --full that restarts at the newest
	// page on every invocation would never reach it under a small --limit.
	f.mu.Lock()
	f.conv("C01").Msgs[0].Text = "hello 0 (deep repair)"
	f.mu.Unlock()

	full := opts
	full.Full = true
	full.Limit = 3
	for range 12 {
		_, err = imp.Import(t.Context(), full)
		require.NoError(err)
	}

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), "C01:"+ts(0)).Scan(&body))
	assert.Equal("hello 0 (deep repair)", body, "repeated --full --limit runs must converge on the repair, not restart it")

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	assert.False(state.RepairPending)
}

func TestSweepProcessesUnarchivedParent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, _ := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A brand-new root gets an instant reply, and the window walk that
	// would archive the root FAILS this run. The sweep still discovers the
	// reply; the canonical fetch must process the (missing) parent so the
	// thread link resolves — skipping it unconditionally would persist the
	// reply with a permanently NULL parent link.
	newRoot, newReply := tsFresh(0), tsFresh(1)
	f.mu.Lock()
	f.conv("C09").Msgs = append(f.conv("C09").Msgs, fakeMsg{TS: newRoot, User: "UME", Text: "instant root",
		Replies: []fakeMsg{{TS: newReply, ThreadTS: newRoot, User: "UME", Text: "instant reply"}}})
	f.failHistory["C09"] = true
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "the failed window walk keeps the run partial")

	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = ? AND parent.source_message_id = ?`),
		"C09:"+newReply, "C09:"+newRoot).Scan(&linked))
	require.Equal(1, linked, "the sweep must archive AND link a reply whose root it is first to see")
}

func TestSoloSweepEntryReanchorsToTrueRoot(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, _ := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A brand-new root gets an instant reply, the window walk that would
	// archive the root FAILS, and the hit's permalink carries no thread_ts
	// — so the sweep records a SOLO entry anchored at the reply. Probed
	// live: replies(ts=<reply>) serves ONLY that reply, so the drain must
	// re-anchor at the reply's own thread_ts and re-serve it after the
	// parent — otherwise the parent is never fetched and the reply keeps a
	// NULL thread link forever.
	newRoot, newReply := tsFresh(0), tsFresh(1)
	f.mu.Lock()
	f.conv("C09").Msgs = append(f.conv("C09").Msgs, fakeMsg{TS: newRoot, User: "UME", Text: "solo root",
		Replies: []fakeMsg{{TS: newReply, ThreadTS: newRoot, User: "UME", Text: "solo reply"}}})
	f.failHistory["C09"] = true
	f.searchOmitThreadTS = true
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "the failed window walk keeps the run partial")

	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = ? AND parent.source_message_id = ?`),
		"C09:"+newReply, "C09:"+newRoot).Scan(&linked))
	require.Equal(1, linked, "a solo drain entry must re-anchor at the true root and link the reply")
}

func TestSweepFetchDoesNotRefreshArchivedParent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A reaction lands on the archived root, then a late reply arrives.
	// The sweep's canonical fetch must skip the already-archived parent:
	// refreshing its content and reactions is post-capture mutation repair,
	// which belongs to --maintenance, not the sweep.
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Reactions = []map[string]any{{"name": "eyes", "users": []string{"UME"}, "count": 1}}
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	require.Equal(1, n, "the late reply itself is archived")
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "C09:"+rootTS).Scan(&reactions))
	assert.Zero(reactions, "a sweep fetch must not refresh the archived parent's reactions outside --maintenance")
}

func TestSweepTruncatedDayFailsOnceAndConvergesViaCatchUp(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The day gains a reachable reply and — on a DIFFERENT thread — one
	// beyond the ceiling (hidden from search entirely, so no drain entry
	// can reach it). The day persistently reports >10k results.
	reachable, unreachable := tsFresh(0), tsFresh(5)
	f.mu.Lock()
	f.conv("C09").findRoot(rootTS).Replies = append(f.conv("C09").findRoot(rootTS).Replies,
		fakeMsg{TS: reachable, ThreadTS: rootTS, User: "UME", Text: "reachable reply"})
	other := f.conv("C09").findRoot(ts(0))
	other.Replies = append(other.Replies, fakeMsg{TS: unreachable, ThreadTS: ts(0), User: "UME", Text: "beyond the ceiling"})
	f.searchHidden[unreachable] = true
	f.searchTruncateDays[tsTime(unreachable).UTC().Format("2006-01-02")] = true
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	sum, err := imp.Import(t.Context(), opts)
	require.Error(err, "a truncated sweep day must fail the run loudly")
	assert.Positive(sum.FetchErrors)
	// The reachable results (the day's earliest, ascending) were archived,
	// and the unreachable tail became durable catch-up debt.
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+reachable).Scan(&n))
	assert.Equal(1, n)
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	require.True(requireResumeState(t, imp, src.ID).EnsureConv("C09").ThreadsPending,
		"the unreachable tail must be recorded as thread catch-up debt")

	// Once the day is over, the persisted debt marker lets the overlap
	// certify it without re-querying, and the catch-up walk recovers the
	// reply search could never serve. The tool converges with NO manual
	// --full.
	imp.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err, "the converted day must not fail again on its overlap retry")
	imp.now = func() time.Time { return time.Now().Add(26 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err, "past the truncated day the sweep must converge without --full")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+unreachable).Scan(&n))
	assert.Equal(1, n, "the catch-up walk must recover the reply beyond the search ceiling")
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total)
}

func TestSweepLimitOneConvergesPastTruncatedDayOverlap(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	unreachable := tsFresh(5)
	f.mu.Lock()
	f.conv("C09").findRoot(rootTS).Replies = append(f.conv("C09").findRoot(rootTS).Replies,
		fakeMsg{TS: unreachable, ThreadTS: rootTS, User: "UME", Text: "beyond the ceiling"})
	f.searchHidden[unreachable] = true
	truncatedDay := tsTime(unreachable).UTC().Format("2006-01-02")
	f.searchTruncateDays[truncatedDay] = true
	truncatedDayQueries := 0
	f.onSearch = func(query string, page int) {
		if page == 1 && strings.Contains(query, "on:"+truncatedDay) {
			truncatedDayQueries++
		}
	}
	f.mu.Unlock()

	limited := opts
	limited.Limit = 1
	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err = imp.Import(t.Context(), limited)
	require.Error(err, "the first truncated search must remain caller-visible")

	dayStart := time.Date(
		tsTime(unreachable).UTC().Year(),
		tsTime(unreachable).UTC().Month(),
		tsTime(unreachable).UTC().Day(),
		0, 0, 0, 0, time.UTC,
	)
	nextDay := dayStart.AddDate(0, 0, 1)
	firstRetryNow := nextDay.Add(time.Hour)
	imp.now = func() time.Time { return firstRetryNow }
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err, "overlap retries must not re-report a truncation already converted to catch-up debt")

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	cs := state.EnsureConv("C09")
	assert.NotEmpty(cs.CatchUpCursor, "the limited canonical walk must retain its page progress")
	assert.NotEmpty(cs.CatchUpLatest, "the limited canonical walk must retain its original pin")
	assert.True(tsLess(tsFormat(nextDay), state.SweepWatermark),
		"certification must advance beyond the truncated day's next boundary")

	converged := false
	for run := 2; run <= 10; run++ {
		runNow := nextDay.Add(time.Duration(run) * time.Hour)
		imp.now = func() time.Time { return runNow }
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err, "overlap retries must not re-report a truncation already converted to catch-up debt")

		var archived int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+unreachable).Scan(&archived))
		if archived == 1 {
			converged = true
			break
		}
	}
	assert.True(converged, "a standing Limit: 1 schedule must finish the persisted catch-up walk")
	assert.Equal(1, truncatedDayQueries, "the overlap must not spend each run re-querying the converted day")

	state = requireResumeState(t, imp, src.ID)
	assert.False(state.EnsureConv("C09").ThreadsPending)
	assert.Empty(state.EnsureConv("C09").CatchUpCursor)
	assert.Empty(state.EnsureConv("C09").CatchUpLatest)
}

func TestTruncatedSweepDuringRepairUnwedgesSession(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A repair session overlaps a persistently truncated day. The session
	// can only close on a clean pass, and --full refuses to reset one in
	// flight — so if the sweep re-truncates on the same day forever, the
	// tool is wedged permanently. Recording the tail as catch-up debt and
	// advancing the boundary past the day must unwedge it.
	reachable, unreachable := tsFresh(0), tsFresh(5)
	f.mu.Lock()
	f.conv("C09").findRoot(rootTS).Replies = append(f.conv("C09").findRoot(rootTS).Replies,
		fakeMsg{TS: reachable, ThreadTS: rootTS, User: "UME", Text: "reachable reply"})
	other := f.conv("C09").findRoot(ts(0))
	other.Replies = append(other.Replies, fakeMsg{TS: unreachable, ThreadTS: ts(0), User: "UME", Text: "beyond the ceiling"})
	f.searchHidden[unreachable] = true
	f.searchTruncateDays[tsTime(unreachable).UTC().Format("2006-01-02")] = true
	f.mu.Unlock()

	full := opts
	full.Full = true
	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err = imp.Import(t.Context(), full)
	require.Error(err, "the truncated day fails the repair run loudly")
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	require.True(requireResumeState(t, imp, src.ID).RepairPending, "the failed pass must not close the session")

	// Plain runs continue the session. Once the truncated day is behind
	// the boundary, a clean pass pays the catch-up debt and closes it.
	imp.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	_, _ = imp.Import(t.Context(), opts)
	imp.now = func() time.Time { return time.Now().Add(26 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err, "the session must converge; a permanently re-truncating sweep wedges RepairPending forever")
	state := requireResumeState(t, imp, src.ID)
	assert.False(state.RepairPending, "the clean pass closes the repair session")
	assert.False(state.EnsureConv("C09").ThreadsPending)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+unreachable).Scan(&n))
	assert.Equal(1, n)
}

func TestSweepRecoversGapForReIncludedChannel(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	// A second channel that stays included throughout, so sweeps keep
	// advancing the workspace watermark while #archive is excluded.
	f.convs = append(f.convs, &fakeConv{
		ID: "C11", Name: "keep", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "keep hi"}},
	})
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// While #archive is excluded, a reply lands on its ancient thread, and
	// enough (warped) time passes that the workspace watermark certifies
	// past the reply's creation time.
	gapReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: gapReply, ThreadTS: rootTS, User: "UME", Text: "reply while excluded"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	excluded := opts
	excluded.ExcludeChannels = []string{"archive"}
	_, err = imp.Import(t.Context(), excluded)
	require.NoError(err)

	state := requireResumeState(t, imp, sum.SourceID)
	require.True(tsLess(gapReply, state.SweepWatermark),
		"test setup: the watermark must have certified past the excluded channel's reply")
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+gapReply).Scan(&n))
	require.Zero(n, "test setup: the reply must not be archived while its channel is excluded")

	// Re-included: the channel re-enters certified behind the watermark; a
	// channel-scoped gap sweep must recover the reply that the workspace
	// sweep — floored at the watermark — will never revisit.
	imp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+gapReply).Scan(&n))
	assert.Equal(t, 1, n, "a reply created while its channel was excluded must be recovered on re-entry")
}

func TestStandingLimitConvergesThroughThreadDebt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	// The OLDEST message is a root with more replies than the standing
	// limit; several newer top-levels sit above it. Newest-first pagination
	// reaches the root last, so the drain must carry the thread across runs.
	busyRoot := fakeMsg{TS: ts(0), User: "UME", Text: "busy root"}
	for i := range 12 {
		busyRoot.Replies = append(busyRoot.Replies,
			fakeMsg{TS: ts(i + 1), ThreadTS: busyRoot.TS, User: "UME", Text: "reply " + strconv.Itoa(i)})
	}
	conv := &fakeConv{ID: "C30", Name: "steady", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{busyRoot}}
	for i := range 5 {
		conv.Msgs = append(conv.Msgs, fakeMsg{TS: ts(100 + i), User: "UME", Text: "top " + strconv.Itoa(i)})
	}
	f.convs = []*fakeConv{conv}
	imp, opts := testImporter(t, f)
	st := imp.store

	// A standing --limit cron must converge to a complete archive BY
	// ITSELF: each run makes durable progress (history pages, then reply
	// drain resumed from the per-thread drained-to ts) — no unlimited run
	// required, no stall.
	limited := opts
	limited.Limit = 4
	for range 12 {
		_, err := imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(18, total, "repeated limited runs must drain the whole archive, thread included")
	assert.Equal(distinct, total)
}

func TestImportLimitBoundsThreadRepliesThenConverges(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	// The root has more replies than the standing limit, so the drain
	// must carry the thread across runs.
	busyRoot := fakeMsg{TS: ts(0), User: "UME", Text: "busy root"}
	for i := range 12 {
		busyRoot.Replies = append(busyRoot.Replies,
			fakeMsg{TS: ts(i + 1), ThreadTS: busyRoot.TS, User: "UME", Text: "reply " + strconv.Itoa(i)})
	}
	conv := &fakeConv{ID: "C30", Name: "steady", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{busyRoot}}
	f.convs = []*fakeConv{conv}
	imp, opts := testImporter(t, f)
	st := imp.store
	now := tsBase.Add(time.Hour)
	imp.now = func() time.Time { return now }

	// One discovered thread must stay within the reply budget.
	limited := opts
	limited.Limit = 3
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)
	var partial int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&partial))
	assert.Positive(partial)
	assert.LessOrEqual(partial, 4, "--limit 3 must bound thread replies, not just top-level history")

	// Newer top-level messages must also be recovered while replies drain.
	f.mu.Lock()
	for i := range 5 {
		conv.Msgs = append(conv.Msgs, fakeMsg{TS: ts(100 + i), User: "UME", Text: "top " + strconv.Itoa(i)})
	}
	f.mu.Unlock()
	now = now.Add(time.Hour)

	// A standing --limit cron must converge to a complete archive BY
	// ITSELF: each run makes durable progress (history pages, then reply
	// drain resumed from the per-thread drained-to ts) — no unlimited run
	// required, no stall.
	for range 12 {
		_, err := imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(18, total, "repeated limited runs must drain the whole archive, thread included")
	assert.Equal(distinct, total)
}

func TestGapCatchUpCoversPostBackfillRoots(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	// A legacy G-prefixed private channel (name-filterable, but outside the
	// probed in:<#C…> search-scope form, so its gap recovery runs through
	// the thread catch-up walk) plus a channel that keeps the workspace
	// watermark advancing while it is excluded.
	f.convs = append(f.convs,
		&fakeConv{ID: "G05", Name: "legacy", Kind: "private", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(2), User: "UME", Text: "legacy hi"}}},
		&fakeConv{ID: "C11", Name: "keep", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "keep hi"}}},
	)
	_ = rootTS
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// While #legacy is excluded, a NEW thread starts there — root AND reply
	// both created after the channel's backfill pin — and the watermark
	// certifies past them. A catch-up walk bounded by the original pin
	// would never anchor this root, losing the reply permanently.
	gapRoot, gapReply := tsFresh(0), tsFresh(1)
	f.mu.Lock()
	f.conv("G05").Msgs = append(f.conv("G05").Msgs, fakeMsg{TS: gapRoot, User: "UME", Text: "root while excluded",
		Replies: []fakeMsg{{TS: gapReply, ThreadTS: gapRoot, User: "UME", Text: "reply while excluded"}}})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	excluded := opts
	excluded.ExcludeChannels = []string{"legacy"}
	_, err = imp.Import(t.Context(), excluded)
	require.NoError(err)

	state := requireResumeState(t, imp, sum.SourceID)
	require.True(tsLess(gapReply, state.SweepWatermark),
		"test setup: the watermark must have certified past the excluded channel's reply")

	// Re-entry flags the gap as thread debt; the following run's catch-up
	// walk must cover roots created AFTER the original backfill pin.
	imp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(3 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "G05:"+gapReply).Scan(&n))
	require.Equal(1, n, "gap recovery must anchor threads rooted after the backfill pin")
}

func TestStandingLimitPaysCatchUpDebt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	busyRoot := fakeMsg{TS: ts(0), User: "UME", Text: "busy root"}
	for i := range 10 {
		busyRoot.Replies = append(busyRoot.Replies,
			fakeMsg{TS: ts(i + 1), ThreadTS: busyRoot.TS, User: "UME", Text: "reply " + strconv.Itoa(i)})
	}
	conv := &fakeConv{ID: "C40", Name: "debtor", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{busyRoot}}
	for i := range 6 {
		conv.Msgs = append(conv.Msgs, fakeMsg{TS: ts(100 + i), User: "UME", Text: "top " + strconv.Itoa(i)})
	}
	f.convs = []*fakeConv{conv}
	imp, opts := testImporter(t, f)
	st := imp.store

	// A --no-threads backfill leaves conversation-level thread debt…
	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)

	// …which repeated LIMITED threaded runs must pay by themselves: the
	// catch-up walk checkpoints its page cursor and drains through the
	// shared pending-thread machinery, so a standing --limit schedule
	// converges instead of skipping the walk forever.
	limited := opts
	limited.Limit = 4
	for range 14 {
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(17, total, "limited runs must pay --no-threads debt without an unlimited run")
	assert.Equal(distinct, total)

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	state := requireResumeState(t, imp, src.ID)
	assert.False(state.EnsureConv("C40").ThreadsPending, "the debt flag clears once the walk finishes clean")
}

func TestCatchUpClearsDebtForGoneConversation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)

	// Build conversation-level thread debt, then delete the channel at the
	// source. The catch-up walk must treat the gone channel as skipped
	// work and CLEAR the debt — a retryable error here would wedge every
	// future workspace sync into partial failure, permanently.
	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)

	f.mu.Lock()
	f.handleGhost(f.conv("C01"))
	f.mu.Unlock()

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err, "a gone conversation with catch-up debt must not fail the run")
	assert.Zero(sum.FetchErrors)

	state := requireResumeState(t, imp, sum.SourceID)
	assert.False(state.EnsureConv("C01").ThreadsPending, "debt for a gone conversation clears — there is nothing left to fetch")
}

func TestSweepDayBoundariesFollowHistoricalDST(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	require.NotNil(ny)

	// Search files messages by the user's IANA zone with HISTORICAL DST
	// rules (probed live against a corpus spanning transitions: winter
	// boundary at EST midnight even when queried in summer; the spring-
	// forward day served as a 23-hour span). Certification boundaries must
	// match, or an interrupted per-day sweep could certify an hour the
	// day's query never served.
	jan15 := time.Date(2026, 1, 15, 0, 0, 0, 0, ny)
	assert.Equal("2026-01-16T05:00:00Z", nextDayStart(jan15, ny).UTC().Format(time.RFC3339),
		"winter boundary is EST midnight (-5), regardless of the current offset")
	jun15 := time.Date(2026, 6, 15, 0, 0, 0, 0, ny)
	assert.Equal("2026-06-16T04:00:00Z", nextDayStart(jun15, ny).UTC().Format(time.RFC3339),
		"summer boundary is EDT midnight (-4)")
	mar8 := time.Date(2026, 3, 8, 0, 0, 0, 0, ny)
	assert.Equal("2026-03-08T05:00:00Z", mar8.UTC().Format(time.RFC3339))
	assert.Equal("2026-03-09T04:00:00Z", nextDayStart(mar8, ny).UTC().Format(time.RFC3339),
		"the spring-forward day is 23 hours (probed live: on:2026-03-08 served exactly this span)")

	// The resolver serves the IANA zone when it loads; sweeping with the
	// flat current offset instead would put winter boundaries an hour off.
	r := &participantResolver{users: map[string]User{
		"UNY":  {ID: "UNY", TZ: "America/New_York", TZOffset: -4 * 3600},
		"UBAD": {ID: "UBAD", TZ: "Not/AZone", TZOffset: 7200},
	}}
	winter := time.Date(2026, 1, 16, 5, 0, 0, 0, time.UTC).In(r.tzLocation("UNY"))
	assert.Equal(0, winter.Hour(), "sweep-day arithmetic must apply the historical winter offset, not the current one")
	_, off := time.Date(2026, 1, 15, 0, 0, 0, 0, r.tzLocation("UBAD")).Zone()
	assert.Equal(7200, off, "an unloadable zone name falls back to the fixed current offset")
}

func TestSweepSkipsNotDoneConversations(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	// A second conversation that cannot finish backfilling: its search hits
	// must be ignored — the backfill owns not-done conversations.
	f.convs = append(f.convs, &fakeConv{
		ID: "C10", Name: "stuck", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: ts(-100), User: "UME", Text: "stuck root",
				Replies: []fakeMsg{{TS: tsFresh(4), ThreadTS: ts(-100), User: "UME", Text: "stuck late reply"}}},
		},
	})
	f.failHistory["C10"] = true
	stuckReply := f.convs[len(f.convs)-1].Msgs[0].Replies[0].TS
	imp, opts := testImporter(t, f)
	st := imp.store

	// C09 completes and gets a late reply; C10 never finishes backfill.
	_, err := imp.Import(t.Context(), opts)
	require.Error(err) // C10's history failure keeps the run partial
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "late reply"})
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	require.Error(err) // still partial: C10 still failing
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	assert.Equal(1, n, "done conversations are swept even while others are stuck")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C10:"+stuckReply).Scan(&n))
	assert.Zero(n, "not-done conversations are owned by backfill, never the sweep")

	// C10 heals: its backfill fetches root AND replies inline.
	f.mu.Lock()
	delete(f.failHistory, "C10")
	f.mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C10:"+stuckReply).Scan(&n))
	assert.Equal(1, n)
}

func TestImportLimitBoundsProcessedMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	limited := opts
	limited.Limit = 1
	limited.NoThreads = true
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)

	// Page requests are sized to the remaining budget, so each conversation
	// processes at most its limit — not a full server page.
	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	assert.LessOrEqual(total, 4, "--limit 1 must not fetch whole pages per conversation")
	assert.Positive(total)
}

func TestImportLimitedRunsDrainIncrementalBacklog(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A 9-message backlog arriving "now" against a standing --limit 2:
	// without the persisted window page cursor, every limited run would
	// restart from the newest page and the backlog would never drain.
	backlog := make([]string, 9)
	f.mu.Lock()
	general := f.conv("C01")
	for i := range 9 {
		backlog[i] = tsFresh(i)
		general.Msgs = append(general.Msgs, fakeMsg{TS: backlog[i], User: "UBOB", Text: "backlog " + strconv.Itoa(i)})
	}
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	limited := opts
	limited.Limit = 2
	limited.NoThreads = true
	for range 8 {
		_, err = imp.Import(t.Context(), limited)
		require.NoError(err)
	}
	for i := range 9 {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+backlog[i]).Scan(&n))
		assert.Equal(t, 1, n, "backlog message %d must be drained by repeated limited runs", i)
	}
}

func TestImportDiscoversFirstReplyToOlderMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS := oldThreadWorkspace(t)
	// The 10-day-old message starts with NO replies: it is archived as a
	// plain message, not tracked as a thread root.
	f.mu.Lock()
	f.conv("C09").findRoot(rootTS).Replies = nil
	f.mu.Unlock()
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// First reply arrives long after archiving. The reply sweep must
	// discover it by creation time — the parent's age is irrelevant.
	lateReply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = []fakeMsg{{TS: lateReply, ThreadTS: rootTS, User: "UME", Text: "first ever reply"}}
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+lateReply).Scan(&n))
	assert.Equal(t, 1, n, "a first reply to an older message must be swept in without --full")
}

func TestMaintenanceRescanIsExplicit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Edit the NEWEST archived message: archives ignore post-capture
	// mutations by default, so plain incremental runs must not see it.
	// The explicit --maintenance rescan repairs it (its inclusive upper
	// bound covers the cursor message itself).
	f.mu.Lock()
	last := len(f.conv("C01").Msgs) - 1
	f.conv("C01").Msgs[last].Text = "hello 7 (stealth edit)"
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var body string
	readBody := func() string {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT mb.body_text FROM message_bodies mb
			JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), "C01:"+ts(7)).Scan(&body))
		return body
	}
	assert.Equal("hello 7", readBody(), "plain runs ignore post-capture edits")

	maint := opts
	maint.Maintenance = true
	_, err = imp.Import(t.Context(), maint)
	require.NoError(err)
	assert.Equal("hello 7 (stealth edit)", readBody(), "--maintenance repairs edits")
}

func TestImportGoneConversationIsSkippedNotFatal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	// Enumerated but unreadable: history answers channel_not_found (observed
	// live with a sandbox provisioning-bot DM). The fake 404s any channel it
	// has no record of, so listing a ghost entry reproduces it exactly.
	f.convs = append(f.convs, &fakeConv{ID: "D_GONE", Kind: "im", IMUser: "UALICE"})
	ghost := f.convs[len(f.convs)-1]
	f.handleGhost(ghost)
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err, "a permanently-gone conversation must not fail the run")
	assert.Zero(sum.FetchErrors)

	// Everything else archived normally.
	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	assert.Equal(totalWorkspaceMessages, total)
}

func TestImportChannelFilters(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	opts.ExcludeChannels = []string{"general"}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversations WHERE source_conversation_id = ?`), "C01").Scan(&n))
	assert.Zero(n, "excluded channel must not be archived")
	// Name filters never apply to DMs or group DMs.
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversations WHERE source_conversation_id = ?`), "D01").Scan(&n))
	assert.Equal(1, n)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversations WHERE source_conversation_id = ?`), "G01").Scan(&n))
	assert.Equal(1, n)
}

func TestSweepRecoversGapForReEnabledDM(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
		{"id": "UALICE", "name": "alice", "profile": map[string]any{"email": "alice@example.com"}},
	}
	rootTS := ts(-14400)
	f.convs = []*fakeConv{
		{ID: "D09", Kind: "im", IMUser: "UALICE", Msgs: []fakeMsg{{
			TS: rootTS, User: "UALICE", Text: "ancient root",
			Replies: []fakeMsg{{TS: ts(-14390), ThreadTS: rootTS, User: "UME", Text: "ancient reply"}},
		}, {TS: ts(0), User: "UALICE", Text: "recent chatter"}}},
		{ID: "C11", Name: "keep", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "keep hi"}}},
	}
	imp, opts := testImporter(t, f)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	gapReply := tsFresh(0)
	f.mu.Lock()
	f.conv("D09").findRoot(rootTS).Replies = append(f.conv("D09").findRoot(rootTS).Replies,
		fakeMsg{TS: gapReply, ThreadTS: rootTS, User: "UME", Text: "reply while excluded"})
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(time.Hour) }
	excluded := opts
	excluded.ExcludeDMs = true
	_, err = imp.Import(t.Context(), excluded)
	require.NoError(err)
	state := requireResumeState(t, imp, sum.SourceID)
	require.True(tsLess(gapReply, state.SweepWatermark),
		"test setup: the watermark must have certified past the excluded DM reply")
	var n int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "D09:"+gapReply).Scan(&n))
	require.Zero(n, "the reply must not be archived while its DM is excluded")

	// The first run's sweep flags the gap; the next run performs the catch-up walk.
	imp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(3 * time.Hour) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "D09:"+gapReply).Scan(&n))
	assert.Equal(1, n, "a reply created while a DM was excluded must be recovered on re-entry")
}

func TestFullRepairWithExcludedDMsCoversSelectedConversations(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	historyCalls := map[string]int{}
	f.onHistory = func(channelID string) { historyCalls[channelID]++ }
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	var beforeMessages int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&beforeMessages))

	full := opts
	full.Full = true
	full.ExcludeDMs = true
	historyCalls["D01"] = 0

	sum, err := imp.Import(t.Context(), full)
	require.NoError(err)
	assert.Equal(3, sum.ConversationsProcessed)
	assert.Zero(historyCalls["D01"])
	var afterExcludedMessages int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&afterExcludedMessages))
	assert.Equal(beforeMessages, afterExcludedMessages, "full repair must retain archived messages for an excluded DM")

	state := requireResumeState(t, imp, sum.SourceID)
	assert.False(state.RepairPending)
	assert.NotContains(state.Conversations, "D01")
	for _, id := range []string{"C01", "C02", "G01"} {
		assert.True(state.Conversations[id].Done, id)
	}

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	state = requireResumeState(t, imp, sum.SourceID)
	assert.Contains(state.Conversations, "D01")
	var afterReentryMessages int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&afterReentryMessages))
	assert.Equal(beforeMessages, afterReentryMessages, "re-entry must not duplicate archived messages")
}

// tsAgo renders a Slack ts for a moment shortly in the past — close enough
// to "now" that the next run's clock-skew window overlap re-covers it.
func tsAgo(d time.Duration) string {
	return strconv.FormatInt(time.Now().Add(-d).Unix(), 10) + ".000100"
}

// tombstoneWorkspace is a channel whose root (reactions, a reply) sits
// minutes below the first run's pin, inside every later trigger surface:
// the incremental window's clock-skew overlap, --full, and --maintenance.
func tombstoneWorkspace(t *testing.T) (*fakeSlack, string, string) {
	t.Helper()
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	rootTS := tsAgo(5 * time.Minute)
	replyTS := tsAgo(4 * time.Minute)
	f.convs = []*fakeConv{{
		ID: "C80", Name: "keep", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{{
			TS: rootTS, User: "UME", Text: "the original words",
			Reactions: []map[string]any{{"name": "wave", "users": []string{"UME"}, "count": 1}},
			Replies:   []fakeMsg{{TS: replyTS, ThreadTS: rootTS, User: "UME", Text: "kept reply"}},
		}},
	}}
	return f, rootTS, replyTS
}

func TestTombstoneNeverOverwritesArchivedOriginal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS, _ := tombstoneWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The root is deleted at the source. Slack keeps serving the row as a
	// tombstone (probed live), so every re-read path would upsert it over
	// the archived original — the archive promises deleted messages stay.
	f.mu.Lock()
	f.conv("C80").tombstone(rootTS)
	f.mu.Unlock()

	rootID := "C80:" + rootTS
	checkIntact := func(path string) {
		t.Helper()
		var body string
		var msgID int64
		var deletedAt sql.NullTime
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT m.id, mb.body_text, m.deleted_from_source_at FROM messages m
			JOIN message_bodies mb ON mb.message_id = m.id
			WHERE m.source_message_id = ?`), rootID).Scan(&msgID, &body, &deletedAt))
		assert.Equal("the original words", body, "%s must not overwrite the archived body with the tombstone", path)
		assert.True(deletedAt.Valid, "%s must mark the archived message deleted at Slack", path)
		var reactions int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM reactions WHERE message_id = ?`), msgID).Scan(&reactions))
		assert.Equal(1, reactions, "%s must not wipe archived reactions with the tombstone's empty set", path)
		raw, err := st.GetMessageRaw(msgID)
		require.NoError(err)
		assert.Contains(string(raw), "the original words", "%s must not replace the archived raw JSON", path)
	}

	// Incremental: the window's clock-skew overlap re-serves the root.
	imp.now = func() time.Time { return time.Now().Add(1 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	checkIntact("incremental overlap")

	full := opts
	full.Full = true
	imp.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	_, err = imp.Import(t.Context(), full)
	require.NoError(err)
	checkIntact("--full")

	maint := opts
	maint.Maintenance = true
	imp.now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	_, err = imp.Import(t.Context(), maint)
	require.NoError(err)
	checkIntact("--maintenance")
}

func TestTombstonePlaceholderKeepsOrphanedReplies(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS, replyTS := tombstoneWorkspace(t)
	// Deleted BEFORE ever being archived: the tombstone is the only parent
	// Slack will ever serve. It must be persisted as a placeholder so the
	// orphaned replies (probed: they survive deletion) archive with a
	// resolvable thread link.
	f.conv("C80").tombstone(rootTS)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	var body string
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text, m.deleted_from_source_at FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = ?`), "C80:"+rootTS).Scan(&body, &deletedAt))
	assert.Equal("This message was deleted.", body)
	assert.True(deletedAt.Valid, "a tombstone placeholder must be excluded from active-message queries")
	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages
		WHERE source_message_id = ? AND reply_to_message_id IS NOT NULL`), "C80:"+replyTS).Scan(&linked))
	assert.Equal(1, linked, "the orphaned reply must link to the tombstone placeholder")

	// Re-reads of the placeholder skip like any other archived tombstone.
	imp.now = func() time.Time { return time.Now().Add(1 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C80:"+rootTS).Scan(&n))
	assert.Equal(1, n)
}

func TestTombstonePageRetriesAfterFailedPersistence(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS, _ := tombstoneWorkspace(t)
	f.conv("C80").tombstone(rootTS)
	imp, opts := testImporter(t, f)
	st := imp.store

	// Break the final auxiliary snapshot write so the tombstone needs a retry.
	err := dropReactionsTable(t.Context(), st.DB())
	require.NoError(err)
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "the auxiliary store failure must abort the run")

	rootID := "C80:" + rootTS
	var rows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), rootID).Scan(&rows))
	require.Zero(rows)

	// Once the store heals, the held cursor re-serves the tombstone. A row
	// after the failed page must be processed on the next attempt.
	require.NoError(st.InitSchema())
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Positive(sum.MessagesProcessed)

	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), rootID).Scan(&messageID))
	raw, err := st.GetMessageRaw(messageID)
	require.NoError(err)
	assert.Contains(string(raw), `"subtype":"tombstone"`)
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE id = ?`), messageID).Scan(&deletedAt))
	assert.True(deletedAt.Valid)
}

func TestMessageReappearanceClearsSlackTombstone(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f, rootTS, _ := tombstoneWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	rootID := "C80:" + rootTS
	require.NoError(st.MarkMessageDeleted(sum.SourceID, rootID))

	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), rootID).Scan(&deletedAt))
	assert.False(t, deletedAt.Valid, "a live message re-served by Slack must clear its stale tombstone")
}

func TestParentArchivedRequiresRawCompletionMarker(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	imp, _ := testImporter(t, f)
	st := imp.store

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "C80", "channel", "#keep")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "C80:123.000100",
		MessageType:     "slack",
	})
	require.NoError(err)

	archived, err := imp.parentArchived(t.Context(), src.ID, "C80", "123.000100")
	require.NoError(err)
	assert.False(archived,
		"a partial row must remain eligible when a replies response re-serves its parent")

	require.NoError(st.UpsertMessageRawWithFormat(messageID, []byte(`{"type":"message"}`), "slack_json"))
	archived, err = imp.parentArchived(t.Context(), src.ID, "C80", "123.000100")
	require.NoError(err)
	assert.True(archived,
		"row plus raw archive is a complete parent snapshot")

	_, err = st.DB().ExecContext(t.Context(), "DROP TABLE email_calendar_pending")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE message_raw`)
	require.NoError(err)
	_, err = imp.parentArchived(t.Context(), src.ID, "C80", "123.000100")
	require.Error(err, "a failed completion probe must hold thread debt instead of refreshing the parent")
}

func TestLateIndexedReplyMovesParkedDrainBackward(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Two replies land; R1 is indexed LATE (out of order), so the first
	// sweep sees only R2 and seeds the drain entry just below it. The
	// fetch failure parks that entry — and a parked entry must not anchor
	// the thread's coverage above a hit discovered later.
	r1, r2 := tsFresh(0), tsFresh(5)
	f.mu.Lock()
	root := f.conv("C09").findRoot(rootTS)
	root.Replies = append(root.Replies,
		fakeMsg{TS: r1, ThreadTS: rootTS, User: "UME", Text: "late-indexed reply"},
		fakeMsg{TS: r2, ThreadTS: rootTS, User: "UME", Text: "promptly-indexed reply"})
	f.searchHidden[r1] = true
	f.failReplies[rootTS] = true
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "the parked drain is a fetch failure; the run must not report success")

	// R1 surfaces in the next sweep's overlap pass while the entry is
	// still parked: its resume point must move BACKWARD below R1.
	f.mu.Lock()
	delete(f.searchHidden, r1)
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.Error(err)

	// By now the certified boundary is far above R1 — no future sweep will
	// re-serve it. Only the merged-back entry can recover it.
	f.mu.Lock()
	delete(f.failReplies, rootTS)
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(40 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+r1).Scan(&n))
	assert.Equal(1, n, "late-indexed reply below the parked entry's resume point must still be fetched")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+r2).Scan(&n))
	assert.Equal(1, n)
}

func TestCatchUpFullDrainOverridesParkedTailSeed(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	rootTS := ts(0)
	f.convs = []*fakeConv{{
		ID: "C90", Name: "debtor", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: rootTS, User: "UME", Text: "unthreaded-era root",
				Replies: []fakeMsg{
					{TS: ts(100), ThreadTS: rootTS, User: "UME", Text: "old reply one"},
					{TS: ts(101), ThreadTS: rootTS, User: "UME", Text: "old reply two"},
				}},
			{TS: ts(1), User: "UME", Text: "filler one"},
			{TS: ts(2), User: "UME", Text: "filler two"},
		},
	}}
	imp, opts := testImporter(t, f)
	st := imp.store
	f.failReplies[rootTS] = true

	// A --no-threads era leaves the root's old replies as catch-up debt.
	noThreads := opts
	noThreads.NoThreads = true
	_, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)

	// A NEW reply lands; saturated threaded runs let the sweep record a
	// TAIL entry (seeded just below the new reply) that the failing drain
	// parks. The catch-up walk then re-encounters the root: its full-drain
	// claim must override the parked mid-thread seed, or the old replies
	// are skipped forever while the flag clears as paid.
	r3 := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C90").findRoot(rootTS)
	root.Replies = append(root.Replies, fakeMsg{TS: r3, ThreadTS: rootTS, User: "UME", Text: "fresh reply"})
	f.mu.Unlock()

	limited := opts
	limited.Limit = 1
	for i := range 4 {
		imp.now = func() time.Time { return time.Now().Add(time.Duration(5+i) * time.Minute) }
		// Partial failures are expected while the drain fetch fails; every
		// run still persists its state (FailSyncWithCheckpoint).
		_, _ = imp.Import(t.Context(), limited)
	}

	f.mu.Lock()
	delete(f.failReplies, rootTS)
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	for _, tsWant := range []string{ts(100), ts(101), r3} {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C90:"+tsWant).Scan(&n))
		assert.Equal(1, n, "reply %s must be archived after catch-up", tsWant)
	}
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	cs := requireResumeState(t, imp, src.ID).EnsureConv("C90")
	assert.False(cs.ThreadsPending, "catch-up debt is paid")
	assert.Empty(cs.PendingThreads, "drain debt is paid")
}

func TestSweepSmallPagesBeyondWalkBoundRecordedAsDebt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	imp, opts := testImporter(t, f)
	st := imp.store
	// Start at noon UTC on the day after the fixture messages. Keep the
	// importer and new replies on one clock so the burst cannot cross midnight.
	start := tsBase.Truncate(24 * time.Hour).Add(36 * time.Hour)
	now := start
	imp.now = func() time.Time { return now }

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The server serves ONE hit per page, so a 102-hit day claims 102
	// pages while its total sits far below the 10k ceiling — the pager's
	// 100-page walk cannot consume it. The unserved tail (the day's
	// NEWEST hits, ascending order) lands on a second thread that gets no
	// drain entry from the served hits, so only recorded catch-up debt
	// can ever recover it.
	f.mu.Lock()
	f.searchPageSize = 1
	bigRoot := f.conv("C09").findRoot(rootTS)
	for i := range 101 {
		bigRoot.Replies = append(bigRoot.Replies,
			fakeMsg{TS: tsFormat(start.Add(time.Duration(2+i) * time.Second)), ThreadTS: rootTS, User: "UME", Text: "burst " + strconv.Itoa(i)})
	}
	beyondWalk := tsFormat(start.Add(112 * time.Second))
	other := f.conv("C09").findRoot(ts(0))
	other.Replies = append(other.Replies, fakeMsg{TS: beyondWalk, ThreadTS: ts(0), User: "UME", Text: "past the page walk"})
	f.mu.Unlock()

	now = start.Add(5 * time.Minute)
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "a day the pager cannot fully consume must fail loudly, not certify past unserved hits")
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	require.True(requireResumeState(t, imp, src.ID).EnsureConv("C09").ThreadsPending,
		"the unserved tail must be recorded as thread catch-up debt")

	// The catch-up walk recovers the reply the pager could never serve;
	// once the day is behind the boundary the sweep runs clean again.
	now = start.Add(25 * time.Hour)
	_, _ = imp.Import(t.Context(), opts)
	now = start.Add(26 * time.Hour)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+beyondWalk).Scan(&n))
	assert.Equal(1, n, "the reply beyond the 100-page walk must be recovered via catch-up")
	var total, distinct int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='slack'`).Scan(&total))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT source_message_id) FROM messages WHERE message_type='slack'`).Scan(&distinct))
	assert.Equal(distinct, total)
}

func TestBackfillMediaDownloadsDespiteNoMediaConfig(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_CFGOFF", "name": "c.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_CFGOFF/c.png",
			"permalink":   "https://testers.slack.com/files/F_CFGOFF"},
	}
	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	client.mediaTransport = &recordingTransport{body: "png03"}
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	// [slack].media = false shapes the options with NoMedia set — for the
	// sync AND, via the shared options builder, for backfill-slack-media.
	// The sync defers the file as a pending marker; the explicit backfill
	// must download it anyway: it IS the payment for that deferral, and
	// honoring the flag would no-op the exact workflow the config
	// documents (defer now, backfill later).
	opts := ImportOptions{TeamID: "T01", UserID: "UME", NoMedia: true, AttachmentsDir: t.TempDir()}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	bsum, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, bsum.AttachmentsDownloaded, "backfill-slack-media must download even when [slack].media=false shaped its options")
	assert.Zero(bsum.AttachmentsPending)
	var hash string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(a.content_hash,'') FROM attachments a
		WHERE a.source_attachment_id = ?`), "slack:F_CFGOFF").Scan(&hash))
	assert.NotEmpty(hash)
}

func TestSweepPagesServeOneSnapshotDespiteMidWalkDeletion(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f, rootTS := oldThreadWorkspace(t)
	f.convs[0].Msgs = append(f.convs[0].Msgs, fakeMsg{TS: ts(1), User: "UME", Text: "third thread seed"})
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Three fresh replies on three separate threads, one search page each.
	// Between page 1 and page 2 the page-1 reply is DELETED at the source:
	// a fresh index query per page would shift the ascending offsets down
	// and silently skip the middle reply while the walk still exhausts the
	// claimed pages — only a stable query string (one nonce per attempt,
	// probed: responses are cached by query string) keeps the walk on the
	// snapshot page 1 was served from.
	rA, rB, rC := tsFresh(0), tsFresh(5), tsFresh(10)
	f.mu.Lock()
	f.searchPageSize = 1
	f.conv("C09").findRoot(rootTS).Replies = append(f.conv("C09").findRoot(rootTS).Replies,
		fakeMsg{TS: rA, ThreadTS: rootTS, User: "UME", Text: "first hit"})
	f.conv("C09").findRoot(ts(0)).Replies = append(f.conv("C09").findRoot(ts(0)).Replies,
		fakeMsg{TS: rB, ThreadTS: ts(0), User: "UME", Text: "middle hit"})
	f.conv("C09").findRoot(ts(1)).Replies = append(f.conv("C09").findRoot(ts(1)).Replies,
		fakeMsg{TS: rC, ThreadTS: ts(1), User: "UME", Text: "last hit"})
	f.onSearch = func(query string, page int) {
		if page == 2 {
			if root := f.conv("C09").findRoot(rootTS); len(root.Replies) > 1 {
				root.Replies = root.Replies[:1] // delete rA mid-walk (keep the ancient reply)
			}
		}
	}
	f.mu.Unlock()

	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+rB).Scan(&n))
	assert.Equal(1, n, "a mid-walk deletion must not shift the middle hit out of the page walk")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C09:"+rC).Scan(&n))
	assert.Equal(1, n)
}

func TestMaintenanceRepairsRecentReplyUnderAncientRoot(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	// The root predates the maintenance rescan window by a wide margin:
	// selecting threads through the history window alone can never reach
	// it, even though its reply — and the reply's later edit — are recent.
	ancientRoot := ts(-57600) // ~40 days before tsBase
	f.convs = []*fakeConv{{
		ID: "C95", Name: "annals", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: ancientRoot, User: "UME", Text: "forty-day-old root"},
			{TS: ts(0), User: "UME", Text: "recent chatter"},
		},
	}}
	imp, opts := testImporter(t, f)
	st := imp.store

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A fresh reply lands on the ancient thread and is archived by the
	// sweep; runs advance the watermark past it so no overlap re-fetch
	// can mask the repair path.
	reply := tsFresh(0)
	f.mu.Lock()
	root := f.conv("C95").findRoot(ancientRoot)
	root.Replies = append(root.Replies, fakeMsg{TS: reply, ThreadTS: ancientRoot, User: "UME", Text: "recent reply"})
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	imp.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	// The reply is edited at the source. Plain runs ignore post-capture
	// mutations (the reply sits below every sweep floor now).
	f.mu.Lock()
	f.conv("C95").findRoot(ancientRoot).Replies[0].Text = "recent reply (stealth edit)"
	f.mu.Unlock()
	replyID := "C95:" + reply
	readBody := func() string {
		var body string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT mb.body_text FROM message_bodies mb
			JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), replyID).Scan(&body))
		return body
	}
	imp.now = func() time.Time { return time.Now().Add(31 * time.Minute) }
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal("recent reply", readBody(), "plain runs ignore post-capture reply edits")

	// --maintenance repairs it: the reply is a RECENT message, and the
	// contract keys on message age — the root's age must not matter.
	maint := opts
	maint.Maintenance = true
	imp.now = func() time.Time { return time.Now().Add(32 * time.Minute) }
	_, err = imp.Import(t.Context(), maint)
	require.NoError(err)
	assert.Equal("recent reply (stealth edit)", readBody(),
		"--maintenance must repair a recent reply even when its thread root predates the rescan window")
}

// dropReactionsTable breaks reaction writes on both backends; PostgreSQL
// refuses to drop reactions while reaction_source_events references it.
func dropReactionsTable(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS reaction_source_events`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DROP TABLE reactions`)
	return err
}

func TestIdleSyncRetainsOnlyNeededCursors(t *testing.T) {
	f := testWorkspace(t)
	f.convs = f.convs[:3]
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	opts.AttachmentsDir = t.TempDir()
	_, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	src, err := imp.store.GetSourceByIdentifier(t.Context(), "T01:UME")
	require.NoError(t, err)
	state, err := imp.loadResumeState(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Len(t, state.Conversations, 3)
}

func TestFullSyncRetriesMissingMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail deletion marking")
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	c := f.conv("C01")
	f.mu.Lock()
	c.Msgs = c.Msgs[1:]
	f.mu.Unlock()

	db := imp.store.DB()
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_mark BEFORE UPDATE OF deleted_from_source_at ON messages
		WHEN NEW.deleted_from_source_at IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'failed deletion mark'); END`)
	require.NoError(t, err)
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	require.ErrorContains(t, err, "failed deletion mark")
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER fail_mark")
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)

	var marked sql.NullTime
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?", "C01:"+ts(0)).Scan(&marked))
	assert.True(t, marked.Valid)
}

func TestFullSyncMarksMessagesMissingFromSlack(t *testing.T) {
	t.Parallel()
	f := testWorkspace(t)
	f.convs = f.convs[:1]
	c := f.conv("C01")
	c.Msgs[2].Replies = []fakeMsg{{TS: ts(102), ThreadTS: ts(2), User: "UME", Text: "only reply"}}
	imp, opts := testImporter(t, f)
	sync := func() {
		t.Helper()
		_, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
	}
	sync()
	f.mu.Lock()
	c.Msgs[2].Replies = nil
	c.Msgs[5].Replies = c.Msgs[5].Replies[1:]
	removed := c.Msgs[0]
	c.Msgs = c.Msgs[1:]
	f.mu.Unlock()
	opts.Full = true
	sync()

	check := func(offset int, wantBody string, deleted bool) {
		t.Helper()
		var body string
		var marked sql.NullTime
		require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`
 SELECT mb.body_text, m.deleted_from_source_at FROM messages m
 JOIN message_bodies mb ON mb.message_id = m.id
 WHERE m.source_message_id = ?`), "C01:"+ts(offset)).Scan(&body, &marked))
		assert.Equal(t, wantBody, body)
		assert.Equal(t, deleted, marked.Valid, "message %d", offset)
	}
	check(0, "hello 0", true)
	check(100, "reply one", true)
	check(102, "only reply", true)
	check(101, "reply two", false)
	check(2, "hello 2", false)
	check(5, "hello 5", false)
	check(7, "hello 7", false)
	f.mu.Lock()
	c.Msgs = append([]fakeMsg{removed}, c.Msgs...)
	f.mu.Unlock()
	sync()
	check(0, "hello 0", false)

	f.mu.Lock()
	c.Msgs = append(c.Msgs[:6], c.Msgs[7:]...)
	f.mu.Unlock()
	imp.now = func() time.Time { return tsTime(ts(6)) }
	sync()
	check(6, "hello 6", true)
	check(7, "hello 7", false)
}

func TestIncompleteFullSyncDoesNotMarkMissingMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		wantErr bool
	}{
		{"history failure", true},
		{"reply failure", true},
		{"unreadable", false},
		{"limit", false},
		{"no threads", false},
		{"limited history", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := testWorkspace(t)
			f.convs = f.convs[:1]
			imp, opts := testImporter(t, f)
			_, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			opts.Full = true
			f.mu.Lock()
			c := f.conv("C01")
			c.Msgs = c.Msgs[1:]
			switch tc.name {
			case "history failure":
				f.failHistoryContinuations = true
			case "reply failure":
				f.pageSize = len(c.Msgs)
				f.failReplies[ts(5)] = true
			case "unreadable":
				f.handleGhost(c)
			case "limit":
				opts.Limit = 2
			case "no threads":
				opts.NoThreads = true
			case "limited history":
				f.historyLimited = true
			}
			f.mu.Unlock()
			checkActive := func() {
				t.Helper()
				var n int
				require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NOT NULL`).Scan(&n))
				assert.Zero(t, n)
			}
			_, err = imp.Import(t.Context(), opts)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			checkActive()
			if tc.name == "history failure" {
				f.mu.Lock()
				f.failHistoryContinuations = false
				f.mu.Unlock()
				_, err = imp.Import(t.Context(), opts)
				require.NoError(t, err)
				checkActive()
			}
		})
	}
}
