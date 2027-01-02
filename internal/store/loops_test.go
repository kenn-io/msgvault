package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

const (
	loopOwner = storetest.OwnerAddress
	loopAlex  = "alex@example.test"
	loopDay   = 24 * time.Hour
)

var loopNow = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

func loopAgo(d time.Duration) time.Time { return loopNow.Add(-d) }

func listLoops(t *testing.T, f *storetest.Fixture, at time.Time) []loops.Loop {
	t.Helper()
	result, err := loops.List(t.Context(), f.Store, loops.Options{}, at)
	require.NoError(t, err)
	return result.Loops
}

type loopBodyCountingStore struct {
	loops.Store

	bodyReads []int64
}

type loopChatMessage struct {
	fromOwner bool
	body      string
}

func persistLoopDirectChat(t *testing.T, f *storetest.Fixture, sourceConversation string, messages []loopChatMessage) []int64 {
	t.Helper()
	require := require.New(t)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, loopOwner, "manual"))
	owner := f.EnsureParticipant(loopOwner, "", "example.com")
	friend := f.EnsureParticipant(loopAlex, "", "example.test")
	conversation, err := f.Store.EnsureConversationWithType(f.Source.ID, sourceConversation, "direct_chat", "Long chat")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(conversation, owner, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(conversation, friend, "member"))

	ids := make([]int64, 0, len(messages))
	for i, message := range messages {
		sender := friend
		if message.fromOwner {
			sender = owner
		}
		id, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: f.Source.ID, ConversationID: conversation, MessageType: "whatsapp",
				SourceMessageID: sourceConversation + "-" + strconv.Itoa(i),
				SenderID:        sql.NullInt64{Int64: sender, Valid: true},
				SentAt:          sql.NullTime{Time: loopAgo(time.Duration(len(messages)-i) * 4 * loopDay), Valid: true},
			},
			BodyText: sql.NullString{String: message.body, Valid: true},
		})
		require.NoError(err)
		ids = append(ids, id)
	}
	return ids
}

func (s *loopBodyCountingStore) GetMessageBodyText(ctx context.Context, messageID int64) (string, error) {
	s.bodyReads = append(s.bodyReads, messageID)
	return s.Store.GetMessageBodyText(ctx, messageID)
}

func conversationOf(t *testing.T, f *storetest.Fixture, messageID int64) int64 {
	t.Helper()
	ref, err := f.Store.MessageConversation(t.Context(), messageID)
	require.NoError(t, err)
	return ref.ConversationID
}

func TestLoopConversationEvidence(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const version = 7
	save := func(id int64, facts store.LoopMessageEvidence) {
		t.Helper()
		_, token, hit, err := f.Store.LoopMessageEvidenceContext(ctx, id, version)
		require.NoError(t, err)
		require.False(t, hit)
		require.NoError(t, f.Store.SaveLoopMessageEvidenceContext(ctx, id, version, token, facts))
	}
	email := func(thread string) int64 {
		return f.PersistEmail(storetest.EmailSpec{Thread: thread, From: loopAlex, To: []string{loopOwner}, Body: "Update.", SentAt: loopAgo(3 * loopDay)})
	}
	heads := func(q store.LoopQuery) map[int64]bool {
		t.Helper()
		got := map[int64]bool{}
		for c, err := range f.Store.LoopConversationsContext(ctx, q) {
			require.NoError(t, err)
			got[c.ConversationID] = c.Unchecked
		}
		return got
	}
	q := store.LoopQuery{EvidenceVersion: version}
	plain := email("news")
	save(plain, store.LoopMessageEvidence{})
	ask := email("ask")
	save(ask, store.LoopMessageEvidence{Asks: true})
	want := map[int64]bool{conversationOf(t, f, ask): false}
	assert.Equal(t, want, heads(q))
	save(email("automated"), store.LoopMessageEvidence{Automated: true, Asks: true})
	unreadable := email("broken")
	save(unreadable, store.LoopMessageEvidence{Unreadable: true})
	want[conversationOf(t, f, unreadable)] = false
	chat := persistLoopDirectChat(t, f, "chat", []loopChatMessage{{body: "Hi"}})[0]
	save(chat, store.LoopMessageEvidence{})
	want[conversationOf(t, f, chat)] = false
	assert.Equal(t, want, heads(q))
	assert.True(t, heads(store.LoopQuery{EvidenceVersion: version + 1})[conversationOf(t, f, plain)])
	newID := f.PersistEmail(storetest.EmailSpec{Thread: "news", From: loopAlex, To: []string{loopOwner}, Body: "Can you help?", SentAt: loopAgo(2 * loopDay)})
	want[conversationOf(t, f, plain)] = true
	assert.Equal(t, want, heads(q))
	_, _, hit, err := f.Store.LoopMessageEvidenceContext(ctx, newID, version)
	require.NoError(t, err)
	require.False(t, hit)
	assert.Equal(t, want, heads(q), "an unfinished reservation still needs classification")
	q.UncheckedEmailOnly = true
	assert.Equal(t, map[int64]bool{conversationOf(t, f, chat): false, conversationOf(t, f, plain): true}, heads(q))
}

func TestLoopConversationWalksNewestFirstAcrossPages(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	gone := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: "Old news.", SentAt: loopAgo(10 * loopDay)})
	in := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Subject: "Contract", Body: "Can you send it?", SentAt: loopAgo(72 * time.Hour)})
	out := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, Body: "Sure.", FileName: "deck.pdf", SentAt: loopAgo(24 * time.Hour)})
	tie := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, Body: "And this.", ListID: "list.example.test", SentAt: loopAgo(24 * time.Hour)})
	between := f.PersistEmail(storetest.EmailSpec{From: "sam@example.test", To: []string{loopAlex}, Body: "Fyi", SentAt: loopAgo(2 * time.Hour)})
	more := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: "Thanks", SentAt: loopAgo(time.Hour)})
	deleted := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: "Gone?", SentAt: loopAgo(30 * time.Minute)})
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET deleted_at = ? WHERE id IN (?, ?)`), loopNow, deleted, gone)
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET deleted_from_source_at = ? WHERE id IN (?, ?)`), loopNow, in, out)
	requirements.NoError(err)
	draft := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, Body: "Draft?", SentAt: loopAgo(10 * time.Minute)})
	labels := f.EnsureLabels(map[string]string{"DRAFT": "Draft"}, "system")
	requirements.NoError(f.Store.LinkMessageLabel(t.Context(), draft, labels["DRAFT"]))

	older := make([]int64, 36)
	for i := len(older) - 1; i >= 0; i-- {
		// Tie timestamps across both page boundaries.
		sentAt := loopAgo(time.Duration(80+i/20) * time.Hour)
		older[i] = f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: "Earlier update.", SentAt: sentAt})
	}
	var got []store.LoopMessage
	var first, seen int
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversationOf(t, f, in)}) {
		requirements.NoError(err)
		seen++
		first = len(conv.Messages)
		for m, err := range conv.Walk() {
			requirements.NoError(err)
			got = append(got, m)
		}
	}
	requirements.Equal(1, seen)
	assertions.Equal(20, first)
	requirements.Len(got, 41, "locally deleted messages and a draft stay out; upstream-deleted questions and answers remain")
	var ids []int64
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	assertions.Equal(append([]int64{more, between, tie, out, in}, older...), ids, "newest first across the page boundary, ties by ID")
	assertions.Equal(activityrecord.DirectionObserved, got[1].Direction, "mail between two other people")
	assertions.Equal(activityrecord.DirectionOutbound, got[3].Direction)
	assertions.Equal(activityrecord.DirectionInbound, got[4].Direction)
	assertions.Equal(loopAlex, got[4].Sender.Address)
	assertions.True(got[4].Recipients[0].IsOwner)
	assertions.Equal("Contract", got[4].Subject)
	assertions.True(got[3].HasFileAttachment)
	assertions.False(got[4].HasFileAttachment)
	assertions.Equal("list.example.test", got[2].ListID)
}

func TestLoopWalkExcludesUnsentReplies(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	source, err := f.Store.GetOrCreateSource("synctech_sms", "+15550000001")
	require.NoError(err)
	owner, err := f.Store.EnsureParticipantByPhone(t.Context(), "+15550000001", "", "phone")
	require.NoError(err)
	friend, err := f.Store.EnsureParticipantByPhone(t.Context(), "+15551234567", "", "phone")
	require.NoError(err)
	conversation, err := f.Store.EnsureConversationWithType(source.ID, "direct", "direct_chat", "Direct chat")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(conversation, owner, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(conversation, friend, "member"))
	var question int64
	for i, message := range []struct {
		kind, body string
		sender     int64
		fromMe     bool
	}{
		{"sms", "Can you send the contract?", friend, false},
		{"sms", "Draft reply", owner, true},
	} {
		id, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{SourceID: source.ID, ConversationID: conversation, MessageType: message.kind,
				SourceMessageID: strconv.Itoa(i), SenderID: sql.NullInt64{Int64: message.sender, Valid: true}, IsFromMe: message.fromMe,
				SentAt: sql.NullTime{Time: loopAgo(time.Duration(5-i) * loopDay), Valid: true},
				IsSent: sql.NullBool{Bool: i == 0, Valid: true}},
			BodyText: sql.NullString{String: message.body, Valid: true},
		})
		require.NoError(err)
		if i == 0 {
			question = id
		}
	}
	var ids []int64
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversation}) {
		require.NoError(err)
		for message, err := range conv.Walk() {
			require.NoError(err)
			ids = append(ids, message.ID)
		}
	}
	assert.Equal([]int64{question}, ids, "the store walk excludes unsent drafts")
}

func TestLoopWalkKeepsSentCopiesThatRetainDraftEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(f *storetest.Fixture, id int64) error
	}{
		{"saved Sent origin", func(f *storetest.Fixture, id int64) error {
			return f.Store.SetMessageMetadata(id, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true})
		}},
		{"Sent label", func(f *storetest.Fixture, id int64) error {
			sent := f.EnsureLabels(map[string]string{"SENT": "Sent"}, "system")
			return f.Store.LinkMessageLabel(t.Context(), id, sent["SENT"])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			f := storetest.New(t)
			question := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Subject: "Contract", Body: "Can you send it?", SentAt: loopAgo(72 * time.Hour)})
			reply := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, Body: "Sent it.", SentAt: loopAgo(24 * time.Hour)})
			draft := f.EnsureLabels(map[string]string{"DRAFT": "Draft"}, "system")
			requirements.NoError(f.Store.LinkMessageLabel(t.Context(), reply, draft["DRAFT"]))
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET draft_authored = TRUE WHERE id = ?`), reply)
			requirements.NoError(err)
			requirements.NoError(tc.mark(f, reply))

			var ids []int64
			for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversationOf(t, f, question)}) {
				requirements.NoError(err)
				for m, err := range conv.Walk() {
					requirements.NoError(err)
					ids = append(ids, m.ID)
				}
			}
			assert.Equal(t, []int64{reply, question}, ids, "a confirmed sent copy settles the question despite retained draft markers")
		})
	}
}

func TestLoopStoredListIDExcludesLegacyMessages(t *testing.T) {
	for _, scenario := range []string{"opens question", "settles question"} {
		t.Run(scenario, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			var question int64
			if scenario == "settles question" {
				question = f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, Body: "Can you send the contract?", SentAt: loopAgo(5 * loopDay)})
			}
			body := "Can you send the contract?"
			if scenario == "settles question" {
				body = "I sent the contract."
			}
			id := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: body, SentAt: loopAgo(3 * loopDay),
				Raw: "From: " + loopAlex + "\r\nTo: " + loopOwner + "\r\nList-Id: Updates <updates.example.test>\r\n\r\n" + body})
			var listID string
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT COALESCE(list_id, '') FROM messages WHERE id = ?`), id).Scan(&listID))
			require.Empty(listID, "legacy rows have List-Id only in stored MIME")
			// The previous MIME rules cached this mailing-list message as human.
			const previousVersion = 2<<20 | preprocess.LoopEvidenceTextVersion<<10 | 1
			_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), id, previousVersion)
			require.NoError(err)
			require.False(hit)
			require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), id, previousVersion, token, store.LoopMessageEvidence{Asks: scenario == "opens question"}))

			got := listLoops(t, f, loopNow)
			if scenario == "opens question" {
				assert.Empty(got)
			} else {
				require.Len(got, 1)
				assert.Equal(question, got[0].Anchor.ID)
				assert.Equal(loops.AwaitingReply, got[0].Kind)
			}
		})
	}
}

func TestLoopEmojiAcknowledgementsDoNotSettleQuestions(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, scenario := range []struct {
		name       string
		questioner string
		responder  string
		ack        string
		kind       string
	}{
		{name: "other person acknowledges", questioner: loopOwner, responder: loopAlex, ack: "👍", kind: loops.AwaitingReply},
		{name: "owner acknowledges", questioner: loopAlex, responder: loopOwner, ack: "🙏", kind: loops.ReplyOwed},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			store.EmptyArchiveForTest(t, st)
			f := storetest.NewOn(t, st)
			question := f.PersistEmail(storetest.EmailSpec{
				From: scenario.questioner, To: []string{scenario.responder},
				Body: "Can you send the contract?", SentAt: loopAgo(5 * loopDay),
			})
			f.PersistEmail(storetest.EmailSpec{
				From: scenario.responder, To: []string{scenario.questioner},
				Body: scenario.ack, SentAt: loopAgo(3 * loopDay),
			})

			got := listLoops(t, f, loopNow)
			require.Len(got, 1)
			assert.Equal(question, got[0].Anchor.ID)
			assert.Equal(scenario.kind, got[0].Kind)
		})
	}
}

func TestLoopAutomationSignalsReadStoredRaw(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	auto := f.PersistEmail(storetest.EmailSpec{Thread: "a", From: loopAlex, To: []string{loopOwner}, Body: "Back Monday", SentAt: loopNow,
		Raw: "From: " + loopAlex + "\r\nTo: " + loopOwner + "\r\nAuto-Submitted: auto-replied\r\nSubject: Out of office\r\n\r\nBack Monday\r\n"})
	broken := f.PersistEmail(storetest.EmailSpec{Thread: "b", From: loopAlex, To: []string{loopOwner}, Body: "Back Monday", SentAt: loopNow,
		Raw: malformedAutoReply})
	quotedPlaceholder := f.PersistEmail(storetest.EmailSpec{Thread: "placeholder", From: loopAlex, To: []string{loopOwner}, SentAt: loopNow,
		Body: "[MIME parsing failed: expected slash after first token] is what the archive showed me. Can you send the contract?"})
	human := f.PersistEmail(storetest.EmailSpec{Thread: "c", From: loopAlex, To: []string{loopOwner}, Body: "Hi", SentAt: loopNow})
	noRaw := f.PersistEmail(storetest.EmailSpec{Thread: "d", From: loopAlex, To: []string{loopOwner}, Body: "Hi", SentAt: loopNow, NoRaw: true})

	corrupt := f.PersistEmail(storetest.EmailSpec{Thread: "e", From: loopAlex, To: []string{loopOwner}, Body: "Looks good to me.", SentAt: loopNow})
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = 'zlib' WHERE message_id = ?`), []byte("invalid zlib data"), corrupt)
	require.NoError(err)

	for _, tt := range []struct {
		name       string
		id         int64
		unreadable bool
		auto       bool
	}{
		{"auto-reply", auto, false, true},
		{"original that fails to parse", broken, true, false},
		{"human mail", human, false, false},
		{"human mail quoting the parse failure placeholder", quotedPlaceholder, false, false},
		{"no stored original", noRaw, false, false},
		{"invalid compressed original", corrupt, true, false},
	} {
		signals, _, unreadable, err := f.Store.LoopOriginalEvidenceContext(t.Context(), tt.id)
		require.NoError(err, tt.name)
		assert.Equal(tt.unreadable, unreadable, tt.name)
		assert.Equal(tt.auto, signals.AutoSubmitted, tt.name)
	}
}

// malformedAutoReply fails MIME parsing and names an automatic reply in a header.
const malformedAutoReply = "From: " + loopAlex + "\r\nTo: " + loopOwner + "\r\nAuto-Submitted: auto-replied\r\n" +
	"Subject: Out of office\r\nMIME-Version: 1.0\r\nContent-Type: multipart mixed; boundary=outer\r\n\r\n" +
	"--outer\r\nContent-Type: text/plain\r\n\r\nBack Monday\r\n--outer--\r\n"

func TestLoopIgnoresAddressesLinkedToTheOwner(t *testing.T) {
	const alias = "me@old.example.test"
	for _, account := range []bool{false, true} {
		name := "linked owner addresses"
		if account {
			name = "account identities"
		}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			if account {
				other, err := f.Store.GetOrCreateSource("gmail", alias)
				require.NoError(err)
				require.NoError(f.Store.AddAccountIdentity(other.ID, alias, "manual"))
			} else {
				owner := f.EnsureParticipant(loopOwner, "", "example.com")
				linked := f.EnsureParticipant(alias, "", "old.example.test")
				_, err := f.Store.LinkParticipants(owner, linked)
				require.NoError(err)
				_, _, err = f.Store.CreatePersonFromParticipant(owner)
				require.NoError(err)
			}
			toAlias := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{alias}, Body: "Can you review it?", SentAt: loopAgo(5 * loopDay)})
			fromAlias := f.PersistEmail(storetest.EmailSpec{From: alias, To: []string{loopOwner}, Body: "Can you send it?", SentAt: loopAgo(4 * loopDay)})
			question := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{alias}, Body: "Can you send the contract?", SentAt: loopAgo(3 * loopDay)})
			reply := f.PersistEmail(storetest.EmailSpec{From: alias, To: []string{loopAlex, loopOwner}, Body: "Sent, see attached.", SentAt: loopAgo(loopDay)})
			messages := map[int64]store.LoopMessage{}
			for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversationOf(t, f, question)}) {
				require.NoError(err)
				for m, err := range conv.Walk() {
					require.NoError(err)
					messages[m.ID] = m
				}
			}
			require.Len(messages, 4)
			for _, id := range []int64{toAlias, fromAlias, reply} {
				assert.True(messages[id].Sender.IsOwner, "sender of message %d", id)
			}
			assert.False(messages[question].Sender.IsOwner)
			for _, id := range []int64{toAlias, fromAlias, question} {
				require.Len(messages[id].Recipients, 1)
				assert.True(messages[id].Recipients[0].IsOwner, "recipient of message %d", id)
			}
			require.Len(messages[reply].Recipients, 2)
			for _, r := range messages[reply].Recipients {
				assert.Equal(r.Address == loopOwner, r.IsOwner, r.Address)
			}
		})
	}
}

func TestLoopDirectChatWalksPastFirstPage(t *testing.T) {
	f := storetest.New(t)
	ids := persistLoopDirectChat(t, f, "long-chat", make([]loopChatMessage, 9))
	var got []int64
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversationOf(t, f, ids[0])}) {
		require.NoError(t, err)
		assert.Len(t, conv.Messages, 4)
		for m, err := range conv.Walk() {
			require.NoError(t, err)
			got = append(got, m.ID)
		}
	}
	slices.Reverse(ids)
	assert.Equal(t, ids, got)
}

func TestLoopDirectChatStopsAtSubstantiveBoundaryAcrossPages(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, mode := range []string{"answer", "question", "beyond first page"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			store.EmptyArchiveForTest(t, st)
			f := storetest.NewOn(t, st)
			messages := make([]loopChatMessage, 0, 24)
			for i := range 12 {
				messages = append(messages,
					loopChatMessage{body: "Can you review draft " + strconv.Itoa(i) + "?"},
					loopChatMessage{fromOwner: true, body: "I reviewed the draft."},
				)
			}
			if mode != "answer" {
				messages[len(messages)-1].body = "Can you check the contract?"
			}
			window := 4
			if mode == "beyond first page" {
				messages = nil
				for range 24 {
					messages = append(messages, loopChatMessage{body: "The earlier report is ready."})
				}
				messages = append(messages, loopChatMessage{body: "The prior version is ready."}, loopChatMessage{fromOwner: true, body: "I reviewed the notes."}, loopChatMessage{fromOwner: true, body: "I sent the revised copy."}, loopChatMessage{fromOwner: true, body: "The date works for me."}, loopChatMessage{fromOwner: true, body: "Can you confirm the new date?"})
				window = 5
			}
			ids := persistLoopDirectChat(t, f, "long-chat", messages)
			counted := &loopBodyCountingStore{Store: f.Store}
			result, err := loops.List(t.Context(), counted, loops.Options{}, loopNow)
			require.NoError(err)
			if mode != "answer" {
				require.Len(result.Loops, 1)
				assert.Equal(ids[len(ids)-1], result.Loops[0].Anchor.ID)
				assert.Equal(activityrecord.ChannelChat, result.Loops[0].Channel)
				assert.Equal(loops.AwaitingReply, result.Loops[0].Kind)
			} else {
				assert.Empty(result.Loops)
			}
			newestPage := ids[len(ids)-window:]
			for _, id := range counted.bodyReads {
				assert.Contains(newestPage, id, "detection must not read bodies from older settled history")
			}
		})
	}
}

// bulkThreads archives one email thread per entry of ages. A thread is Alex's
// question to you, or with settled, your question to Alex and Alex's answer a
// minute later. It returns the ID of each thread's newest message, by direct
// inserts so thousands stay fast.
func bulkThreads(tb testing.TB, st *store.Store, sourceID int64, ages []time.Duration, settled bool) []int64 {
	tb.Helper()
	require := require.New(tb)
	require.NoError(st.AddAccountIdentity(sourceID, loopOwner, "manual"))
	owner, err := st.EnsureParticipant(loopOwner, "", "example.com")
	require.NoError(err)
	alex, err := st.EnsureParticipant(loopAlex, "", "example.test")
	require.NoError(err)
	tx, err := st.DB().BeginTx(tb.Context(), nil)
	require.NoError(err)
	add := func(conversation int64, key string, from, to int64, fromAddress, toAddress string, age time.Duration, body string) int64 {
		var message int64
		require.NoError(tx.QueryRowContext(tb.Context(), st.Rebind(`INSERT INTO messages (conversation_id, source_id, source_message_id, message_type, sender_id, sent_at)
			VALUES (?, ?, ?, 'email', ?, ?) RETURNING id`), conversation, sourceID, key, from, loopAgo(age)).Scan(&message))
		_, err = tx.ExecContext(tb.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address)
			VALUES (?, ?, 'from', ?), (?, ?, 'to', ?)`), message, from, fromAddress, message, to, toAddress)
		require.NoError(err)
		_, err = tx.ExecContext(tb.Context(), st.Rebind(`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`), message, body)
		require.NoError(err)
		return message
	}
	ids := make([]int64, 0, len(ages))
	for i, age := range ages {
		var conversation int64
		require.NoError(tx.QueryRowContext(tb.Context(), st.Rebind(`INSERT INTO conversations (source_id, source_conversation_id, conversation_type)
			VALUES (?, ?, 'email_thread') RETURNING id`), sourceID, "bulk-"+strconv.Itoa(i)).Scan(&conversation))
		if settled {
			add(conversation, "bulk-ask-"+strconv.Itoa(i), owner, alex, loopOwner, loopAlex, age+time.Minute, "Can you review it?")
			ids = append(ids, add(conversation, "bulk-answer-"+strconv.Itoa(i), alex, owner, loopAlex, loopOwner, age, "Looks good to me."))
			continue
		}
		ids = append(ids, add(conversation, "bulk-msg-"+strconv.Itoa(i), alex, owner, loopAlex, loopOwner, age, "Can you review it?"))
	}
	require.NoError(tx.Commit())
	return ids
}

func TestLoopListingUsesChronologicalKeysForMixedOffsetTimestamps(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)

	firstAnswer := f.PersistEmail(storetest.EmailSpec{
		Thread: "mixed-offset-first", From: loopOwner, To: []string{loopAlex},
		Body: "I sent the contract.", SentAt: loopAgo(4*loopDay - time.Hour),
	})
	firstQuestion := f.PersistEmail(storetest.EmailSpec{
		Thread: "mixed-offset-first", From: loopAlex, To: []string{loopOwner},
		Body: "Can you send the contract?", SentAt: loopAgo(4 * loopDay),
	})
	secondQuestion := f.PersistEmail(storetest.EmailSpec{
		Thread: "mixed-offset-second", From: loopAlex, To: []string{loopOwner},
		Body: "Can you send the budget?", SentAt: loopAgo(4*loopDay - 30*time.Minute),
	})
	secondAnswer := f.PersistEmail(storetest.EmailSpec{
		Thread: "mixed-offset-second", From: loopOwner, To: []string{loopAlex},
		Body: "I sent the budget.", SentAt: loopAgo(4*loopDay - 90*time.Minute),
	})
	oldQuestion := f.PersistEmail(storetest.EmailSpec{
		Thread: "mixed-offset-oldest", From: loopAlex, To: []string{loopOwner},
		Body: "Can you send the invoice?", SentAt: loopAgo(4 * loopDay),
	})

	setSentAt := func(id int64, value string) {
		t.Helper()
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET sent_at = ? WHERE id = ?`), value, id)
		require.NoError(err)
	}
	setSentAt(firstQuestion, "2026-10-15T08:00:00.000001+02:00") // 06:00:00.000001 UTC
	setSentAt(firstAnswer, "2026-10-15T06:00:00.000002Z")
	setSentAt(secondQuestion, "2026-10-15T08:30:00.000000000+02:00") // 06:30 UTC
	setSentAt(secondAnswer, "2026-10-15T07:30:00.000000000Z")
	setSentAt(oldQuestion, "2026-10-15T07:00:00.000000000+02:00") // 05:00 UTC

	for _, name := range []string{"mixed-offset-first", "mixed-offset-second"} {
		for _, hour := range []int{8, 9, 10, 11} {
			id := f.PersistEmail(storetest.EmailSpec{
				Thread: name, From: loopAlex, To: []string{loopOwner},
				Body: "Weekly update.", ListID: "updates.example.test",
				SentAt: time.Date(2026, 10, 15, hour, 0, 0, 0, time.UTC),
			})
			setSentAt(id, time.Date(2026, 10, 15, hour, 0, 0, 0, time.UTC).Format(time.RFC3339Nano))
		}
	}

	var heads []store.LoopConversation
	for conversation, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{}) {
		require.NoError(err)
		heads = append(heads, conversation)
	}
	require.Len(heads, 3)
	assert.Equal(conversationOf(t, f, oldQuestion), heads[0].ConversationID)
	assert.Equal(conversationOf(t, f, firstQuestion), heads[1].ConversationID)
	assert.Equal(conversationOf(t, f, secondQuestion), heads[2].ConversationID)

	result := listLoops(t, f, loopNow)
	require.Len(result, 1, "the two answered conversations must stay closed across page boundaries")
	assert.Equal(oldQuestion, result[0].Anchor.ID)
}

func persistLoopBeeperMessage(t *testing.T, st *store.Store, sourceID, conversationID, senderID int64, sourceMessageID, body string, sentAt time.Time) int64 {
	t.Helper()
	messageID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: sourceID, ConversationID: conversationID, SourceMessageID: sourceMessageID,
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			SentAt: sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
	})
	require.NoError(t, err)
	return messageID
}

// loopMark is one question's stored decision.
type loopMark struct {
	State string
	Until time.Time
}

func doneMark() loopMark { return loopMark{State: store.LoopStateDone} }

func snoozedUntil(until time.Time) loopMark {
	return loopMark{State: store.LoopStateSnoozed, Until: until}
}

func putLoopMark(t *testing.T, st *store.Store, id int64, m loopMark) {
	t.Helper()
	var err error
	if m.State == store.LoopStateDone {
		_, err = st.MarkLoopDoneContext(t.Context(), id, []store.LoopMessage{{ID: id}})
	} else {
		_, err = st.SnoozeLoopContext(t.Context(), id, m.Until, []store.LoopMessage{{ID: id}})
	}
	require.NoError(t, err)
}

func storedLoopMark(t *testing.T, st *store.Store, id int64) loopMark {
	t.Helper()
	var m loopMark
	var until sql.NullTime
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT state, snoozed_until FROM loop_decisions WHERE message_id = ?`), id).Scan(&m.State, &until))
	m.Until = until.Time.UTC()
	return m
}

// mergedMark is two copies of one message holding different marks. The mark
// that wins is the same whichever copy survives.
type mergedMark struct {
	name             string
	drop, keep, want loopMark
	undo             bool
}

func mergedMarkCases() []mergedMark {
	soon, later := loopNow.Add(2*loopDay), loopNow.Add(5*loopDay)
	return []mergedMark{
		{"done beats the survivor's snooze", doneMark(), snoozedUntil(soon), doneMark(), true},
		{"done beats the duplicate's snooze", snoozedUntil(soon), doneMark(), doneMark(), false},
		{"the duplicate's later snooze wins", snoozedUntil(later), snoozedUntil(soon), snoozedUntil(later), false},
		{"the survivor's later snooze stays", snoozedUntil(soon), snoozedUntil(later), snoozedUntil(later), false},
	}
}

func TestMergeDuplicatesKeepsTheStrongestLoopMark(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, tt := range mergedMarkCases() {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			store.EmptyArchiveForTest(t, st)
			f := storetest.NewOn(t, st)
			drop := f.PersistEmail(storetest.EmailSpec{Thread: "first", From: loopAlex, To: []string{loopOwner}, Body: "Can you send it?", SentAt: loopAgo(5 * loopDay)})
			keep := f.PersistEmail(storetest.EmailSpec{Thread: "second", From: loopAlex, To: []string{loopOwner}, Body: "Can you send it?", SentAt: loopAgo(5 * loopDay)})
			putLoopMark(t, f.Store, drop, tt.drop)
			putLoopMark(t, f.Store, keep, tt.keep)

			_, err := f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "batch-loop-marks")
			require.NoError(err)
			got := storedLoopMark(t, f.Store, keep)
			assert.Equal(tt.want.State, got.State)
			assert.Equal(tt.want.Until, got.Until)
			if tt.undo {
				restored, err := f.Store.UndoDedup(t.Context(), "batch-loop-marks")
				require.NoError(err)
				assert.Equal(int64(1), restored)
				marks, err := f.Store.LoopMarksContext(t.Context())
				require.NoError(err)
				assert.Equal(store.LoopStateDone, marks[drop].State)
				assert.Equal(store.LoopStateDone, marks[keep].State)
			}
		})
	}
}

// realisticMail uses the shared MIME builder, with distinct attachment bytes
// per message so the benchmark cannot compress them to a repeat.
func realisticMail(i int, body string, attachment []byte) []byte {
	message := email.NewMessage().From("Alex Example <"+loopAlex+">").To(loopOwner).
		Subject("Contract draft "+strconv.Itoa(i)).Date("Mon, 19 Oct 2026 09:00:00 +0000").
		Header("Message-ID", "<bench-"+strconv.Itoa(i)+"@example.test>").Body(body).CRLF()
	if attachment != nil {
		payload := append([]byte(nil), attachment...)
		binary.BigEndian.PutUint64(payload, uint64(i))
		message.WithAttachment("contract.pdf", "application/pdf", payload)
	}
	return message.Bytes()
}

// BenchmarkListLoops lists loops over 3,000 conversations active in the
// lookback, each with its stored original.
func BenchmarkListLoops(b *testing.B) {
	attachment := make([]byte, 96<<10)
	_, err := rand.NewChaCha8([32]byte{1}).Read(attachment)
	require.NoError(b, err)
	for _, tt := range []struct {
		name       string
		settled    bool
		attachment []byte
		wantLoops  int
		statements int
	}{
		{"open questions with 96 KiB attachments", false, attachment, loops.DefaultLimit, 0},
		{"answered threads, plain text", true, nil, 0, 0},
		{"answered threads with 96 KiB attachments", true, attachment, 0, 0},
		{"nothing asks", false, nil, 0, 3000},
		{"one question in a long thread", false, nil, 1, 1999},
	} {
		b.Run(tt.name, func(b *testing.B) {
			st, err := store.Open(filepath.Join(b.TempDir(), "loops.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, st.Close()) })
			require.NoError(b, st.InitSchema())
			source, err := st.GetOrCreateSource("gmail", loopOwner)
			require.NoError(b, err)
			count := 3000
			if tt.statements > 0 {
				count = tt.statements + tt.wantLoops
			}
			ages := make([]time.Duration, count)
			for i := range ages {
				ages[i] = loopDay + time.Duration(i+1)*time.Minute
			}
			body := "Can you review it?"
			if tt.settled {
				body = "Looks good to me."
			}
			ids := bulkThreads(b, st, source.ID, ages, tt.settled)
			const news = "News from the team."
			if tt.statements > 0 {
				_, err = st.DB().ExecContext(b.Context(), "UPDATE message_bodies SET body_text = ? WHERE message_id >= ?", news, ids[tt.wantLoops])
				require.NoError(b, err)
				if tt.wantLoops == 1 {
					_, err = st.DB().ExecContext(b.Context(), "UPDATE messages SET conversation_id = (SELECT conversation_id FROM messages WHERE id = ?)", ids[0])
					require.NoError(b, err)
				}
			}
			for i, id := range ids {
				if tt.statements > 0 && i == tt.wantLoops {
					body = news
				}
				require.NoError(b, st.UpsertMessageRaw(id, realisticMail(i, body, tt.attachment)))
			}
			require.NoError(b, loops.Warm(b.Context(), st, 0))
			b.ResetTimer()
			for b.Loop() {
				result, err := loops.List(b.Context(), st, loops.Options{}, loopNow)
				require.NoError(b, err)
				require.False(b, result.CoverageIncomplete)
				require.Len(b, result.Loops, tt.wantLoops)
			}
		})
	}
}

func TestLoopMultiFromUsesStoredSender(t *testing.T) {
	for _, missingSnapshot := range []bool{false, true} {
		t.Run(strconv.FormatBool(missingSnapshot), func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			f := storetest.New(t)
			question := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, Body: "Can you send the contract?", SentAt: loopAgo(5 * loopDay)})
			alexID := f.EnsureParticipant(loopAlex, "", "example.test")
			if missingSnapshot {
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), question)
				requirements.NoError(err)
			} else {
				samID := f.EnsureParticipant("sam@example.test", "", "example.test")
				requirements.NoError(f.Store.ReplaceMessageRecipients(question, "from", []int64{alexID, samID}, []string{loopAlex, "sam@example.test"}))
			}
			var messages []store.LoopMessage
			for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: conversationOf(t, f, question)}) {
				requirements.NoError(err)
				for message, err := range conv.Walk() {
					requirements.NoError(err)
					messages = append(messages, message)
				}
			}
			requirements.Len(messages, 1)
			assertions.Equal(question, messages[0].ID)
			assertions.Equal(alexID, messages[0].Sender.ParticipantID)
			assertions.Equal(loopAlex, messages[0].Sender.Address)
		})
	}
}

func TestSourceMergeKeepsEachKnownQuestionState(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, duplicate := range []bool{false, true} {
			t.Run(strconv.FormatBool(reverse)+"/duplicate="+strconv.FormatBool(duplicate), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				f := storetest.New(t)
				from, err := f.Store.GetOrCreateSource("beeper", "history@example.test")
				require.NoError(err)
				into, err := f.Store.GetOrCreateSource("beeper", "live@example.test")
				require.NoError(err)
				sender := f.EnsureParticipant(loopAlex, "", "example.test")
				left, err := f.Store.EnsureConversationWithType(from.ID, "!questions:example.test", "direct_chat", "Questions")
				require.NoError(err)
				right, err := f.Store.EnsureConversationWithType(into.ID, "!questions:example.test", "direct_chat", "Questions")
				require.NoError(err)
				done := persistLoopBeeperMessage(t, f.Store, from.ID, left, sender, "done", "Can you send the contract?", loopAgo(2*loopDay))
				_, err = loops.Done(t.Context(), f.Store, done, nil, loopNow)
				require.NoError(err)
				snoozed := persistLoopBeeperMessage(t, f.Store, into.ID, right, sender, "snoozed", "Can you send the budget?", loopAgo(5*loopDay))
				until := loopNow.Add(loopDay)
				_, err = loops.Snooze(t.Context(), f.Store, snoozed, nil, until, loopNow)
				require.NoError(err)
				laterSnooze := persistLoopBeeperMessage(t, f.Store, from.ID, left, sender, "later-snooze", "Can you send the forecast?", loopAgo(3*loopDay))
				_, err = loops.Snooze(t.Context(), f.Store, laterSnooze, nil, until.Add(2*loopDay), loopNow)
				require.NoError(err)
				open := persistLoopBeeperMessage(t, f.Store, into.ID, right, sender, "open", "Can you send the invoice?", loopAgo(4*loopDay))
				var shared int64
				if duplicate {
					shared = persistLoopBeeperMessage(t, f.Store, into.ID, right, sender, "done", "Can you send the contract?", loopAgo(2*loopDay))
				}
				if reverse {
					from, into = into, from
				}
				result, err := f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
				require.NoError(err)
				if duplicate {
					assert.Equal(int64(1), result.DuplicatesHidden)
				} else {
					assert.Zero(result.DuplicatesHidden)
				}
				marks, err := f.Store.LoopMarksContext(t.Context())
				require.NoError(err)
				assert.Equal(store.LoopStateDone, marks[done].State)
				require.NotNil(marks[snoozed].SnoozedUntil)
				assert.True(until.Equal(*marks[snoozed].SnoozedUntil), "the original snooze deadline survives")
				require.NotNil(marks[laterSnooze].SnoozedUntil)
				assert.True(until.Add(2 * loopDay).Equal(*marks[laterSnooze].SnoozedUntil))
				assert.NotContains(marks, open)
				if duplicate && !reverse {
					assert.Equal(store.LoopStateDone, marks[shared].State)
				}
			})
		}
	}
}

// A person is part of each conversation they wrote in, received, or belong to,
// through any of their addresses.
func TestLoopPersonConversations(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	work := f.EnsureParticipant(loopAlex, "", "example.test")
	home := f.EnsureParticipant("alex.home@example.test", "", "example.test")
	sam := f.EnsureParticipant("sam@example.test", "", "example.test")
	kim := f.EnsureParticipant("kim@example.test", "", "example.test")
	_, err := f.Store.LinkParticipants(work, home)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipant(work)
	require.NoError(err)
	age := 10
	thread := func(name string, sender, recipient int64) int64 {
		conversation, err := f.Store.EnsureConversationWithType(f.Source.ID, name, "email_thread", name)
		require.NoError(err)
		age--
		_, err = f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: f.Source.ID, ConversationID: conversation, MessageType: "email", SourceMessageID: name,
				SenderID: sql.NullInt64{Int64: sender, Valid: true},
				SentAt:   sql.NullTime{Time: loopAgo(time.Duration(age) * loopDay), Valid: true},
			},
			Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{recipient}, DisplayNames: []string{""}}},
		})
		require.NoError(err)
		return conversation
	}
	wrote := thread("wrote", work, sam)
	thread("unrelated", kim, sam)
	received := thread("received", sam, home)
	both := thread("both", home, work)
	belongs := thread("belongs", kim, sam)
	require.NoError(f.Store.EnsureConversationParticipant(belongs, home, "member"))

	var got []int64
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{PersonID: person.ID}) {
		require.NoError(err)
		got = append(got, conv.ConversationID)
	}
	assert.Equal(t, []int64{wrote, received, both, belongs}, got)
}

func TestLoopGroupMembershipClassifiesConversations(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	messages := []loopChatMessage{{body: "Can you send the contract?"}}
	ids := persistLoopDirectChat(t, f, "group", messages)
	ref, err := f.Store.MessageConversation(t.Context(), ids[0])
	require.NoError(err)
	extra := f.EnsureParticipant("sam@example.test", "", "example.test")
	require.NoError(f.Store.EnsureConversationParticipant(ref.ConversationID, extra, "member"))
	var groups int
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{}) {
		require.NoError(err)
		if conv.ConversationType == "direct_chat" {
			assert.True(conv.GroupChat)
			groups++
		}
	}
	assert.Equal(1, groups)
	first := f.EnsureParticipant(loopAlex, "", "example.test")
	second := f.EnsureParticipant("sam@example.test", "", "example.test")
	_, err = f.Store.LinkParticipants(first, second)
	require.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipant(first)
	require.NoError(err)
	var direct int
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{}) {
		require.NoError(err)
		assert.False(conv.GroupChat, "two addresses linked to one person form a direct chat")
		direct++
	}
	assert.Equal(1, direct)
}

func TestLoopConversationPagingSurvivesNewRecentConversation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	f.Store.SetLoopChunkConversationsForTest(5)
	original := make(map[int64]bool)
	for i := range 8 {
		id := f.PersistEmail(storetest.EmailSpec{Thread: "page-" + strconv.Itoa(i), From: loopAlex, To: []string{loopOwner}, Body: "Can you send it?", SentAt: loopAgo(3*loopDay + time.Duration(i)*time.Minute)})
		original[conversationOf(t, f, id)] = true
	}
	counts := make(map[int64]int)
	yields := 0
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{}) {
		require.NoError(err)
		counts[conv.ConversationID]++
		yields++
		if yields == 5 {
			f.PersistEmail(storetest.EmailSpec{Thread: "new-recent", From: loopAlex, To: []string{loopOwner}, Body: "Can you review it?", SentAt: loopAgo(2 * loopDay)})
		}
	}
	for id := range original {
		assert.Equal(1, counts[id], "original conversation %d must be visited exactly once", id)
	}
}

func TestLoopConversationPagingReadsHeadsOnce(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	original := make(map[int64]bool)
	f.Store.SetLoopChunkConversationsForTest(2)
	for i := range 3 {
		id := f.PersistEmail(storetest.EmailSpec{Thread: "head-" + strconv.Itoa(i), From: loopAlex, To: []string{loopOwner}, Body: "Can you send it?", SentAt: loopAgo(3*loopDay + time.Duration(i)*time.Minute)})
		original[conversationOf(t, f, id)] = true
	}
	require.Len(original, 3)

	var logs bytes.Buffer
	previous := slog.Default()
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	yielded := make(map[int64]bool)
	for conv, err := range f.Store.LoopConversationsContext(t.Context(), store.LoopQuery{}) {
		require.NoError(err)
		yielded[conv.ConversationID] = true
	}
	slog.SetDefault(previous)

	assert.Equal(original, yielded)
	aggregates, windows := 0, 0
	for line := range strings.Lines(logs.String()) {
		var record struct {
			Stmt string `json:"stmt"`
		}
		require.NoError(json.Unmarshal([]byte(line), &record))
		if strings.Contains(record.Stmt, "GROUP BY m.conversation_id, c.source_id, src.source_type, c.conversation_type") {
			aggregates++
		}
		if strings.Contains(record.Stmt, "ROW_NUMBER() OVER (PARTITION BY m.conversation_id") {
			windows++
		}
	}
	assert.Equal(2, windows, "conversation messages must load in two batches")
	assert.Equal(1, aggregates, "the grouped conversation-head aggregate runs once for both pages")
}
