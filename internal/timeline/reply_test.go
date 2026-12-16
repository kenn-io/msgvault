package timeline_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	owner = storetest.OwnerAddress
	peer  = "peer@example.com"
	other = "other@example.com"
)

func projectReplies(t *testing.T, f *storetest.Fixture) timeline.Sources {
	t.Helper()
	p, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = p.RunOnce(t.Context())
	require.NoError(t, err)
	return timeline.Sources{Store: f.Store}
}

func replyRequest(id int64) timeline.Request {
	return timeline.Request{Mode: "reply", Around: fmt.Sprintf("conv:%d", id), Scope: timeline.Scope{Owner: true}}
}

func TestReplyContextPerson(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "current", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "previous", From: peer, To: []string{owner}, Body: "email", SentAt: at.Add(-time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "unrelated", From: other, To: []string{owner}, Body: "unrelated", SentAt: at})
	alias, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "signal", "peer-id", "Peer")
	require.NoError(t, err)
	participant := f.EnsureParticipant(peer, "", "example.com")
	_, _, err = f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	_, err = f.Store.LinkParticipants(participant, alias)
	require.NoError(t, err)
	src, err := f.Store.GetOrCreateSource("signal_export", "signal-test")
	require.NoError(t, err)
	// Native Signal exports identify the owner on sent messages but don't
	// require an account identity on received messages.
	me, err := f.Store.EnsureParticipantByIdentifierContext(t.Context(), "signal", "self-id", "Self")
	require.NoError(t, err)
	dm := replyChat(t, f, src, "dm", "direct_chat", at.Add(-time.Minute), me, alias)
	older := replyChat(t, f, src, "older", "direct_chat", at.Add(-time.Hour*2), me, alias)
	replyChat(t, f, src, "channel", "channel", at, me, alias)
	replyChat(t, f, src, "generic", "chat", at, me, alias)
	replyChat(t, f, src, "group", "group_chat", at, me, alias, f.EnsureParticipant(other, "", "example.com"))
	f.PersistEmail(storetest.EmailSpec{Thread: "multiple", From: peer, To: []string{owner, other}, Body: "group email", SentAt: at})
	archive := projectReplies(t, f)
	out, err := timeline.Build(t.Context(), archive, replyRequest(f.ConvID))
	require.NoError(t, err)
	assert.Equal(t, "person", out.Reply.Key)
	require.Len(t, out.History, 3)
	assert.Equal(t, "dm response", out.History[0].Message.Snippet.Text)
	assert.Equal(t, "email", out.History[1].Message.Snippet.Text)
	assert.Equal(t, "older response", out.History[2].Message.Snippet.Text)
	assert.Empty(t, out.Reply.Examples)
	assert.Equal(t, "insufficient_examples", out.Reply.ExamplesReason)

	out, err = timeline.Build(t.Context(), archive, replyRequest(dm))
	require.NoError(t, err)
	require.Len(t, out.Reply.Examples, 2)
	assert.Equal(t, "dm response", out.Reply.Examples[0].Text.Text)
	assert.Equal(t, "older response", out.Reply.Examples[1].Text.Text)
	assert.Equal(t, "chat", out.Reply.Channel)

	// An inbound-only chat must resolve the native sender too.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		"UPDATE messages SET hidden_text_present=TRUE WHERE conversation_id=? AND source_is_from_me=TRUE"), older)
	require.NoError(t, err)
	out, err = timeline.Build(t.Context(), archive, replyRequest(older))
	require.NoError(t, err)
	assert.Equal(t, "person", out.Reply.Key)
	require.Len(t, out.History, 3)
	assert.Equal(t, "current", out.History[0].Message.Snippet.Text)
	assert.Equal(t, "dm response", out.History[1].Message.Snippet.Text)
	assert.Equal(t, "email", out.History[2].Message.Snippet.Text)

	scoped := sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID})
	out, err = timeline.Build(scoped, archive, replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.History, 1)
	assert.Equal(t, "email", out.History[0].Message.Snippet.Text)
	_, err = timeline.Build(scoped, archive, replyRequest(dm))
	require.ErrorIs(t, err, timeline.ErrUnknownReference)
}

func replyChat(t *testing.T, f *storetest.Fixture, source *store.Source, key, kind string, at time.Time, me, sender int64, members ...int64) int64 {
	t.Helper()
	id, err := f.Store.EnsureConversationWithTypeContext(t.Context(), source.ID, key, kind, key)
	require.NoError(t, err)
	roster := append([]int64{me, sender}, members...)
	for _, participant := range roster {
		require.NoError(t, f.Store.EnsureConversationParticipantContext(t.Context(), id, participant, "member"))
	}
	if kind != "direct_chat" {
		require.NoError(t, f.Store.SetConversationMemberCountContext(t.Context(), id, len(roster)))
	}
	messageType := "signal"
	if source.SourceType == "teams" {
		messageType = "teams"
	}
	for i, from := range []int64{sender, me} {
		to := me
		if from == me {
			to = sender
		}
		text := key + " question"
		if i == 1 {
			text = key + " response"
		}
		_, err = f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: id, SourceMessageID: fmt.Sprintf("%s-%d", key, i),
				MessageType: messageType, SenderID: sql.NullInt64{Int64: from, Valid: true}, IsFromMe: from == me,
				SentAt: sql.NullTime{Time: at.Add(time.Duration(i) * time.Second), Valid: true},
			},
			Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{from}}, {Type: "to", ParticipantIDs: []int64{to}}},
			BodyText:   sql.NullString{String: text, Valid: true},
		})
		require.NoError(t, err)
	}
	return id
}

func TestReplyContextGroups(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	me := f.EnsureParticipant(owner, "", "example.com")
	a := f.EnsureParticipant(peer, "", "example.com")
	b := f.EnsureParticipant(other, "", "example.com")
	c := f.EnsureParticipant("third@example.com", "", "example.com")
	src, err := f.Store.GetOrCreateSource("teams", "test-team")
	require.NoError(t, err)
	require.NoError(t, f.Store.AddAccountIdentity(src.ID, owner, "manual"))
	current := replyChat(t, f, src, "current", "group_chat", at, me, a, b)
	equal := replyChat(t, f, src, "equal", "group_chat", at.Add(-time.Minute), me, b, a)
	replyChat(t, f, src, "subset", "group_chat", at, me, a)
	replyChat(t, f, src, "superset", "group_chat", at, me, a, b, c)
	replyChat(t, f, src, "different", "group_chat", at, me, a, c)
	replyChat(t, f, src, "dm", "direct_chat", at, me, a)
	channel := replyChat(t, f, src, "channel", "channel", at, me, a)
	replyChat(t, f, src, "another", "channel", at, me, a)
	unknown := replyChat(t, f, src, "incomplete", "group_chat", at, me, a, b)
	require.NoError(t, f.Store.MarkConversationMemberCountUnknownContext(t.Context(), unknown))
	repair := replyChat(t, f, src, "repair", "direct_chat", at, me, a)
	require.NoError(t, f.Store.SetConversationRosterRepairPendingContext(t.Context(), repair, true))

	currentMail := f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner, other}, Body: "current", SentAt: at})
	// Some archives keep the sender only in messages.sender_id.
	require.NoError(t, f.Store.ReplaceMessageRecipients(currentMail, "from", nil, nil))
	f.PersistEmail(storetest.EmailSpec{Thread: "same", From: other, To: []string{peer, owner}, Body: "same", SentAt: at.Add(-2 * time.Minute)})
	f.PersistEmail(storetest.EmailSpec{Thread: "same", From: owner, To: []string{other, peer}, Body: "email response", SentAt: at.Add(-time.Minute)})
	f.PersistEmail(storetest.EmailSpec{Thread: "subset", From: peer, To: []string{owner}, Body: "subset", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "superset", From: peer, To: []string{owner, other}, Bcc: []string{"third@example.com"}, Body: "superset", SentAt: at})

	archive := projectReplies(t, f)
	for id, want := range map[int64]string{current: "equal response", f.ConvID: "email response"} {
		out, err := timeline.Build(t.Context(), archive, replyRequest(id))
		require.NoError(t, err)
		assert.Equal(t, "group", out.Reply.Key)
		require.Len(t, out.History, 1)
		assert.Equal(t, want, out.History[0].Message.Snippet.Text)
		if id == current {
			require.Len(t, out.Reply.Examples, 2)
			assert.Equal(t, "current response", out.Reply.Examples[0].Text.Text)
			assert.Equal(t, want, out.Reply.Examples[1].Text.Text)
		} else {
			require.Len(t, out.Reply.Examples, 1)
			assert.Equal(t, want, out.Reply.Examples[0].Text.Text)
		}
	}
	for _, id := range []int64{channel, unknown, repair} {
		out, err := timeline.Build(t.Context(), archive, replyRequest(id))
		require.NoError(t, err)
		assert.Equal(t, "group", out.Reply.Key)
		assert.Empty(t, out.History)
		if id == repair {
			assert.Equal(t, "no_group_history", out.Reply.HistoryReason)
			assert.Equal(t, "no_group_history", out.Reply.ExamplesReason)
			assert.Empty(t, out.Reply.Examples)
		} else {
			assert.Equal(t, "no_history", out.Reply.HistoryReason)
			assert.Equal(t, "insufficient_examples", out.Reply.ExamplesReason)
			require.Len(t, out.Reply.Examples, 1)
		}
	}

	require.NoError(t, f.Store.SetConversationPolicyOverride(t.Context(), src.ID, "equal", conversationpolicy.Cold))
	_, err = timeline.Build(t.Context(), archive, replyRequest(equal))
	require.ErrorIs(t, err, timeline.ErrUnknownReference)
	out, err := timeline.Build(t.Context(), archive, replyRequest(current))
	require.NoError(t, err)
	assert.Empty(t, out.History)
	require.Len(t, out.Reply.Examples, 1)
	assert.Equal(t, "current response", out.Reply.Examples[0].Text.Text)
	assert.Equal(t, "activity_pending", out.Reply.HistoryReason)
}

func TestReplyContextBoundsAndText(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	incoming := func(thread string, when time.Time, body string) int64 {
		return f.PersistEmail(storetest.EmailSpec{Thread: thread, From: peer, To: []string{owner}, Body: body, SentAt: when})
	}
	outgoing := func(thread string, when time.Time, body string) int64 {
		return f.PersistEmail(storetest.EmailSpec{Thread: thread, From: owner, To: []string{peer}, Body: body, SentAt: when})
	}
	incoming("", at, "current")
	outgoing("", at.Add(time.Hour), "current reply")
	outgoing("standalone", at, "standalone")
	conv, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "busy", "")
	require.NoError(t, err)
	for i := 5; i > 0; i-- {
		incoming("busy", at.Add(-time.Duration(i)*24*time.Hour), "older")
	}
	long := strings.Repeat("界", 650)
	for i, body := range []string{"oldest", "first\n-- \nSignature", "second\nOn Tuesday, Peer wrote:\n> quoted", long} {
		when := at.Add(time.Duration(i-5) * time.Minute)
		parent := incoming("busy", when, "question")
		id := outgoing("busy", when.Add(time.Second), body)
		require.NoError(t, f.Store.SetMessageReplyContext(t.Context(), id, parent))
	}
	incoming("other", at.Add(-time.Hour), "other conversation")
	out, err := timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
	require.NoError(t, err)
	assert.Equal(t, "participant", out.Reply.Key)
	require.Len(t, out.History, 3)
	assert.Equal(t, "standalone", out.History[0].Message.Snippet.Text)
	assert.Equal(t, strings.Repeat("界", 240)+"…", out.History[1].Message.Snippet.Text)
	assert.True(t, out.History[1].Message.Snippet.Truncated)
	assert.Equal(t, "other conversation", out.History[2].Message.Snippet.Text)
	require.Len(t, out.Reply.Examples, 3)
	assert.Empty(t, out.Reply.ExamplesReason)
	for i, want := range []string{"current reply", strings.Repeat("界", 600) + "…", "second"} {
		ex := out.Reply.Examples[i]
		if i == 0 {
			assert.Equal(t, f.ConvID, ex.ConversationID)
		} else {
			assert.Equal(t, conv, ex.ConversationID)
		}
		assert.Equal(t, "2026-01-10", ex.Date)
		assert.Equal(t, want, ex.Text.Text)
		assert.Equal(t, i == 1, ex.Text.Truncated)
	}

	for i := range 12 {
		incoming(fmt.Sprintf("thread-%d", i), at, fmt.Sprintf("item %d", i))
	}
	out, err = timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.History, 10)
	for i, entry := range out.History {
		assert.Equal(t, fmt.Sprintf("item %d", 11-i), entry.Message.Snippet.Text)
	}
}

func TestReplyContextVisibility(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	incoming := func(thread string) int64 {
		return f.PersistEmail(storetest.EmailSpec{Thread: thread, From: peer, To: []string{owner}, Body: "question", SentAt: at})
	}
	current := f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "question", SentAt: at.Add(time.Hour)})
	var ids []int64
	for i, body := range []string{"dedup", "source deleted", "draft", "hidden", "password: Example123!", "\n> only quote", "allowed"} {
		thread := fmt.Sprintf("previous-%d", i)
		incoming(thread)
		id := f.PersistEmail(storetest.EmailSpec{Thread: thread, From: owner, To: []string{peer}, Body: body, SentAt: at.Add(time.Duration(10-i) * time.Minute)})
		ids = append(ids, id)
	}
	src := projectReplies(t, f)
	// Change live flags without letting activity projection catch up.
	for i, set := range []string{"deleted_at=CURRENT_TIMESTAMP", "deleted_from_source_at=CURRENT_TIMESTAMP", "is_sent=FALSE", "hidden_text_present=TRUE"} {
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET "+set+" WHERE id=?"), ids[i])
		require.NoError(t, err)
	}
	out, err := timeline.Build(t.Context(), src, replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.Reply.Examples, 1)
	assert.Equal(t, "allowed", out.Reply.Examples[0].Text.Text)
	require.Len(t, out.History, 7)
	assert.Equal(t, "allowed", out.History[0].Message.Snippet.Text)
	for _, entry := range out.History[1:] {
		assert.Equal(t, "question", entry.Message.Snippet.Text)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET hidden_text_present=TRUE WHERE id=?"), current)
	require.NoError(t, err)
	_, err = timeline.Build(t.Context(), src, replyRequest(f.ConvID))
	require.ErrorIs(t, err, timeline.ErrUnknownReference)
}

func TestReplyContextEmpty(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "current", SentAt: at})
	self, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "self", "")
	require.NoError(t, err)
	f.PersistEmail(storetest.EmailSpec{Thread: "self", From: owner, To: []string{owner}, Body: "note", SentAt: at})
	unsupported, err := f.Store.EnsureConversationWithTypeContext(t.Context(), f.Source.ID, "unsupported", "other", "")
	require.NoError(t, err)
	_, err = f.Store.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: f.Source.ID, ConversationID: unsupported, SourceMessageID: "unsupported", MessageType: "other",
		SentAt: sql.NullTime{Time: at, Valid: true},
	})
	require.NoError(t, err)
	src := projectReplies(t, f)
	out, err := timeline.Build(t.Context(), src, replyRequest(unsupported))
	require.NoError(t, err)
	assert.Equal(t, "unsupported_channel", out.Reply.HistoryReason)
	assert.Equal(t, "unsupported_channel", out.Reply.ExamplesReason)
	out, err = timeline.Build(t.Context(), src, replyRequest(f.ConvID))
	require.NoError(t, err)
	assert.Empty(t, out.History)
	assert.Empty(t, out.Reply.Examples)
	assert.Equal(t, "no_history", out.Reply.HistoryReason)
	assert.Equal(t, "insufficient_examples", out.Reply.ExamplesReason)
	out, err = timeline.Build(t.Context(), src, replyRequest(self))
	require.NoError(t, err)
	assert.Equal(t, "no_counterparty", out.Reply.HistoryReason)
	assert.Equal(t, "no_counterparty", out.Reply.ExamplesReason)
	req := replyRequest(f.ConvID)
	req.Scope.Owner = false
	_, err = timeline.Build(t.Context(), src, req)
	require.ErrorIs(t, err, timeline.ErrForbidden)
	f.PersistEmail(storetest.EmailSpec{Thread: "pending", From: peer, To: []string{owner}, Body: "pending", SentAt: at})
	out, err = timeline.Build(t.Context(), src, replyRequest(f.ConvID))
	require.NoError(t, err)
	assert.True(t, out.ActivityPending)
	assert.Equal(t, "activity_pending", out.Reply.HistoryReason)
	assert.Equal(t, "activity_pending", out.Reply.ExamplesReason)
}

func TestReplyContextReviewRegressions(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "question", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{From: owner, To: []string{peer}, Body: "prior reply", SentAt: at.Add(time.Minute)})
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "anchor", SentAt: at.Add(2 * time.Minute)})
	f.PersistEmail(storetest.EmailSpec{Thread: "future", From: peer, To: []string{owner}, Body: "future question", SentAt: at.Add(3 * time.Minute)})
	f.PersistEmail(storetest.EmailSpec{Thread: "future", From: owner, To: []string{peer}, Body: "future reply", SentAt: at.Add(4 * time.Minute)})
	f.PersistEmail(storetest.EmailSpec{Thread: "older", From: peer, To: []string{owner}, Body: "usable history", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "older", From: peer, To: []string{owner}, Body: "\n> quoted only", SentAt: at.Add(time.Minute)})
	me := f.EnsureParticipant(owner, "", "example.com")
	a := f.EnsureParticipant(peer, "", "example.com")
	src, err := f.Store.GetOrCreateSource("teams", "test-team-review")
	require.NoError(t, err)
	require.NoError(t, f.Store.AddAccountIdentity(src.ID, owner, "manual"))
	channel := replyChat(t, f, src, "review-channel", "channel", at, me, a)
	replyChat(t, f, src, "other-review-channel", "channel", at, me, a)
	// Make the latest channel message an inbound anchor, leaving the prior reply usable.
	_, err = f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: src.ID, ConversationID: channel, SourceMessageID: "channel-anchor", MessageType: "teams", SenderID: sql.NullInt64{Int64: a, Valid: true}, SentAt: sql.NullTime{Time: at.Add(time.Minute), Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{a}}, {Type: "to", ParticipantIDs: []int64{me}}}, BodyText: sql.NullString{String: "anchor", Valid: true}})
	require.NoError(t, err)
	archive := projectReplies(t, f)
	out, err := timeline.Build(t.Context(), archive, replyRequest(f.ConvID))
	require.NoError(t, err)
	if assert.Len(t, out.History, 2) {
		assert.Equal(t, "usable history", out.History[1].Message.Snippet.Text)
	}
	if assert.Len(t, out.Reply.Examples, 2) {
		assert.Equal(t, "future reply", out.Reply.Examples[0].Text.Text)
		assert.Equal(t, "prior reply", out.Reply.Examples[1].Text.Text)
	}
	out, err = timeline.Build(t.Context(), archive, replyRequest(channel))
	require.NoError(t, err)
	assert.Empty(t, out.History)
	if assert.Len(t, out.Reply.Examples, 1) {
		assert.Equal(t, "review-channel response", out.Reply.Examples[0].Text.Text)
	}
	pending := f.PersistEmail(storetest.EmailSpec{Thread: "unindexed", From: peer, To: []string{owner}, Body: "pending", SentAt: at})
	var pendingConv int64
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind("SELECT conversation_id FROM messages WHERE id=?"), pending).Scan(&pendingConv))
	out, err = timeline.Build(t.Context(), archive, replyRequest(pendingConv))
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, "activity_pending", out.Reply.HistoryReason)
	assert.Equal(t, "activity_pending", out.Reply.ExamplesReason)
	data, err := json.Marshal(out.Reply)
	require.NoError(t, err)
	var generatedReply generated.TimelineReplyContext
	require.NoError(t, json.Unmarshal(data, &generatedReply))
	require.NoError(t, generatedReply.Validate())
	assert.Equal(t, "unknown", generatedReply.Channel)
	scoped := sourcescope.WithSourceIDs(t.Context(), []int64{src.ID})
	_, err = timeline.Build(scoped, archive, replyRequest(pendingConv))
	assert.ErrorIs(t, err, timeline.ErrUnknownReference)
}

func TestReplyContextSingleConnection(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "current", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "other", From: peer, To: []string{owner}, Body: "history", SentAt: at})
	src := projectReplies(t, f)
	f.Store.DB().SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := timeline.Build(ctx, src, replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.History, 1)
	assert.Equal(t, "history", out.History[0].Message.Snippet.Text)
}

func TestReplyContextCandidateLimits(t *testing.T) {
	t.Run("history per conversation", func(t *testing.T) {
		f := storetest.New(t)
		at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "anchor", SentAt: at})
		f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "usable", SentAt: at})
		for i := 0; i < 9; i++ {
			f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "> quoted", SentAt: at.Add(time.Duration(i+1) * time.Minute)})
		}
		out, err := timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
		require.NoError(t, err)
		require.Len(t, out.History, 1)
		assert.Equal(t, "usable", out.History[0].Message.Snippet.Text)
		f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "> quoted", SentAt: at.Add(10 * time.Minute)})
		out, err = timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
		require.NoError(t, err)
		assert.Empty(t, out.History)
		assert.Equal(t, "candidate_limit", out.Reply.HistoryReason)
	})
	t.Run("history conversations and examples", func(t *testing.T) {
		f := storetest.New(t)
		at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "anchor", SentAt: at})
		f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "old question", SentAt: at})
		f.PersistEmail(storetest.EmailSpec{Thread: "old", From: owner, To: []string{peer}, Body: "old answer", SentAt: at.Add(time.Second)})
		for i := 0; i < 50; i++ {
			thread := fmt.Sprintf("recent-%d", i)
			when := at.Add(time.Duration(i+1) * time.Minute)
			f.PersistEmail(storetest.EmailSpec{Thread: thread, From: peer, To: []string{owner}, Body: "> quoted", SentAt: when})
			f.PersistEmail(storetest.EmailSpec{Thread: thread, From: owner, To: []string{peer}, Body: "> quoted", SentAt: when.Add(time.Second)})
		}
		out, err := timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
		require.NoError(t, err)
		assert.Empty(t, out.History)
		assert.Empty(t, out.Reply.Examples)
		assert.Equal(t, "candidate_limit", out.Reply.HistoryReason)
		assert.Equal(t, "candidate_limit", out.Reply.ExamplesReason)
	})
}

func TestReplyContextBodySnapshot(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "anchor", SentAt: at})
	id := f.PersistEmail(storetest.EmailSpec{Thread: "other", From: peer, To: []string{owner}, Body: "before", SentAt: at})
	src := projectReplies(t, f)
	ctx, release, err := f.Store.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	var pinned string
	require.NoError(t, store.ReadDBContext(ctx, f.Store.DB()).QueryRowContext(ctx, f.Store.Rebind("SELECT body_text FROM message_bodies WHERE message_id=?"), id).Scan(&pinned))
	require.Equal(t, "before", pinned)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE message_bodies SET body_text=? WHERE message_id=?"), "after", id)
	require.NoError(t, err)
	out, err := timeline.Build(ctx, src, replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.History, 1)
	assert.Equal(t, "before", out.History[0].Message.Snippet.Text)
}

func TestReplyContextAudienceFreshness(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "direct", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "private", SentAt: at})
	src := projectReplies(t, f)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner, other}, Body: "new group", SentAt: at.Add(time.Minute)})
	out, err := timeline.Build(t.Context(), src, replyRequest(f.ConvID))
	require.NoError(t, err)
	assert.Empty(t, out.History)
	assert.Empty(t, out.Reply.Examples)
	assert.Equal(t, "activity_pending", out.Reply.HistoryReason)
}

func TestReplyContextDirectEligibilityBeforeLimit(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "current", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "old", From: peer, To: []string{owner}, Body: "question", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "old", From: owner, To: []string{peer}, Body: "answer", SentAt: at.Add(time.Second)})
	for i := range 51 {
		thread := fmt.Sprintf("group-%d", i)
		when := at.Add(time.Duration(i+1) * time.Minute)
		f.PersistEmail(storetest.EmailSpec{Thread: thread, From: peer, To: []string{owner, other}, Body: "group question", SentAt: when})
		f.PersistEmail(storetest.EmailSpec{Thread: thread, From: owner, To: []string{peer, other}, Body: "group answer", SentAt: when.Add(time.Second)})
	}
	out, err := timeline.Build(t.Context(), projectReplies(t, f), replyRequest(f.ConvID))
	require.NoError(t, err)
	require.Len(t, out.History, 1)
	assert.Equal(t, "answer", out.History[0].Message.Snippet.Text)
	require.Len(t, out.Reply.Examples, 1)
	assert.Equal(t, "answer", out.Reply.Examples[0].Text.Text)
}

func TestReplyContextIncompleteGroupLocalExample(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	me := f.EnsureParticipant(owner, "", "example.com")
	a := f.EnsureParticipant(peer, "", "example.com")
	b := f.EnsureParticipant(other, "", "example.com")
	src, err := f.Store.GetOrCreateSource("signal_export", "signal-test-incomplete")
	require.NoError(t, err)
	current := replyChat(t, f, src, "incomplete", "group_chat", at, me, a, b)
	replyChat(t, f, src, "unrelated", "group_chat", at, me, a, b)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE conversations SET metadata=NULL WHERE id=?"), current)
	require.NoError(t, err)
	out, err := timeline.Build(t.Context(), projectReplies(t, f), replyRequest(current))
	require.NoError(t, err)
	assert.Empty(t, out.History)
	require.Len(t, out.Reply.Examples, 1)
	assert.Equal(t, "incomplete response", out.Reply.Examples[0].Text.Text)
}

func TestReplyContextPendingProjectionStates(t *testing.T) {
	for _, kind := range []string{"unscanned", "conversation"} {
		t.Run(kind, func(t *testing.T) {
			f := storetest.New(t)
			at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
			id := f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{owner}, Body: "current", SentAt: at})
			archive := projectReplies(t, f)
			convID := f.ConvID
			if kind == "unscanned" {
				id = f.PersistEmail(storetest.EmailSpec{Thread: "unscanned", From: peer, To: []string{owner}, Body: "new", SentAt: at})
				require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT conversation_id FROM messages WHERE id=?`), id).Scan(&convID))
			}
			_, err := f.Store.DB().ExecContext(t.Context(), `DELETE FROM activity_projection_queue`)
			require.NoError(t, err)
			_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM activity_projection_conversation_queue`)
			require.NoError(t, err)
			switch kind {
			case "conversation":
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO activity_projection_conversation_queue (conversation_id) VALUES (?)`), convID)
				require.NoError(t, err)
			}
			out, err := timeline.Build(t.Context(), archive, replyRequest(convID))
			if assert.NoError(t, err) {
				assert.True(t, out.ActivityPending)
				assert.Equal(t, "activity_pending", out.Reply.HistoryReason)
				assert.Equal(t, "unknown", out.Reply.Channel)
				assert.Empty(t, out.History)
			}
			otherSource, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
			require.NoError(t, err)
			ctx := sourcescope.WithSourceIDs(t.Context(), []int64{otherSource.ID})
			_, err = timeline.Build(ctx, archive, replyRequest(convID))
			assert.ErrorIs(t, err, timeline.ErrUnknownReference)
			for _, set := range []string{"hidden_text_present=TRUE", "deleted_at=CURRENT_TIMESTAMP", "deleted_from_source_at=CURRENT_TIMESTAMP"} {
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET `+set+` WHERE id=?`), id)
				require.NoError(t, err)
				_, err = timeline.Build(t.Context(), archive, replyRequest(convID))
				assert.ErrorIs(t, err, timeline.ErrUnknownReference, set)
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET hidden_text_present=FALSE, deleted_at=NULL, deleted_from_source_at=NULL WHERE id=?`), id)
				require.NoError(t, err)
			}
		})
	}
}
