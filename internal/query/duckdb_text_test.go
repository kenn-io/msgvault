package query

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestDuckDBTextSnapshotRevisionUsesCommittedCacheMarker(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSourceWithType("owner@chat.test", "imessage")
	participantID := b.AddPhoneParticipant("+15550000011", "Alice")
	messageID := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: sourceID, SenderID: &participantID})
	b.AddFrom(messageID, participantID, "Alice")

	analyticsDir, cleanup := b.Build()
	t.Cleanup(cleanup)
	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })

	filter := TextFilter{
		SourceID:       &sourceID,
		ParticipantIDs: []int64{participantID},
		Pagination:     Pagination{Limit: 1, Offset: 100},
		SortField:      TextSortByLastMessage,
		SortDirection:  SortDesc,
	}
	first, err := engine.TextSnapshotRevision(t.Context(), TextSnapshotScope{Filter: filter})
	require.NoError(err)
	assert.NotEmpty(first)

	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	state.PublishedAt = state.PublishedAt.Add(time.Second)
	data, err := json.Marshal(state)
	require.NoError(err)
	require.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))

	rows, second, err := engine.ListConversationsSnapshot(t.Context(), filter)
	require.NoError(err)
	assert.Empty(rows)
	assert.NotEqual(first, second)

	filter.Pagination = Pagination{Limit: 500, Offset: 0}
	sameLogicalRequest, err := engine.TextSnapshotRevision(t.Context(), TextSnapshotScope{Filter: filter})
	require.NoError(err)
	assert.Equal(second, sameLogicalRequest)
}

func TestDuckDBTextSnapshotRevisionTracksHybridSQLiteTimeline(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSourceWithType("owner@chat.test", "whatsapp")
	participantID := b.AddPhoneParticipant("+15550000011", "Alice")
	b.AddMessage(parquettest.MessageOpt{
		MessageType:    "whatsapp",
		SourceID:       sourceID,
		SenderID:       &participantID,
		ConversationID: 701,
	})
	analyticsDir, cleanup := b.Build()
	t.Cleanup(cleanup)

	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := tdb.DB.ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (7, 'whatsapp', 'owner@chat.test');
		INSERT INTO participants (id, phone_number, display_name) VALUES (11, '+15550000011', 'Alice');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (701, 7, 'chat-701', 'direct_chat', 'Alpha');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, snippet, sender_id)
			VALUES (801, 701, 7, 'message-801', 'whatsapp', '2026-08-20 10:00:00', 'first', 11);
	`)
	require.NoError(err)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", tdb.DB)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })

	conversationID := int64(701)
	scope := TextSnapshotScope{
		ConversationID: &conversationID,
		Filter: TextFilter{
			SortDirection: SortAsc,
			Pagination:    Pagination{Limit: 25},
		},
	}
	before, err := engine.TextSnapshotRevision(t.Context(), scope)
	require.NoError(err)

	_, err = tdb.DB.ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, snippet, sender_id)
			VALUES (802, 701, 7, 'message-802', 'whatsapp', '2026-08-20 11:00:00', 'second', 11)
	`)
	require.NoError(err)

	rows, after, err := engine.ListConversationMessagesSnapshot(
		t.Context(), conversationID, scope.Filter,
	)
	require.NoError(err)
	require.Len(rows, 2)
	assert.Equal([]int64{801, 802}, []int64{rows[0].ID, rows[1].ID})
	assert.NotEqual(before, after)
}

func TestDuckDBListConversationMessagesUsesIDTiebreakerForEqualTimestamps(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSourceWithType("owner@chat.test", "whatsapp")
	participantID := b.AddPhoneParticipant("+15550000011", "Alice")
	for range 3 {
		messageID := b.AddMessage(parquettest.MessageOpt{
			MessageType:    "whatsapp",
			SourceID:       sourceID,
			SenderID:       &participantID,
			ConversationID: 701,
			SentAt:         time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC),
		})
		b.AddFrom(messageID, participantID, "Alice")
	}
	engine := BuildEngine(b)

	for _, tc := range []struct {
		name      string
		direction SortDirection
		want      []int64
	}{
		{name: "ascending", direction: SortAsc, want: []int64{1, 2, 3}},
		{name: "descending", direction: SortDesc, want: []int64{3, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make([]int64, 0, 3)
			for offset := range 3 {
				rows, err := engine.ListConversationMessages(t.Context(), 701, TextFilter{
					SortDirection: tc.direction,
					Pagination:    Pagination{Limit: 1, Offset: offset},
				})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				got = append(got, rows[0].ID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// buildTextContactsEngine builds a DuckDB engine over a small Parquet dataset
// shaped like real text data: an iMessage source, phone/email participants, and
// messages whose sender is recorded on messages.sender_id (iMessage/SMS shape)
// or only on a message_recipients row of type 'from' (Messenger shape). It also
// includes an email message that must be excluded from text aggregates.
func buildTextContactsEngine(t *testing.T) *DuckDBEngine {
	t.Helper()
	b := parquettest.NewBuilder(t)

	smsSrc := b.AddSourceWithType("me@imessage.local", "imessage")
	emailSrc := b.AddSourceWithType("me@gmail.com", "gmail")

	alice := b.AddPhoneParticipant("+14155550001", "Alice")
	bob := b.AddPhoneParticipant("+14155550002", "Bob")
	emailSender := b.AddParticipant("carol@example.com", "example.com", "Carol")

	// Two iMessages from Alice, sender on messages.sender_id (direct shape).
	m1 := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: smsSrc, SenderID: &alice})
	m2 := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: smsSrc, SenderID: &alice})
	b.AddFrom(m1, alice, "Alice")
	b.AddFrom(m2, alice, "Alice")

	// One SMS from Bob, sender recorded ONLY via the 'from' recipient row
	// (no messages.sender_id) — exercises the COALESCE fallback.
	m3 := b.AddMessage(parquettest.MessageOpt{MessageType: "sms", SourceID: smsSrc})
	b.AddFrom(m3, bob, "Bob")

	// One email — must NOT appear in the text contacts aggregate.
	m4 := b.AddMessage(parquettest.MessageOpt{MessageType: "email", SourceID: emailSrc, SenderID: &emailSender})
	b.AddFrom(m4, emailSender, "Carol")

	return BuildEngine(b)
}

// TestDuckDBTextAggregate_Contacts guards the DuckDB text Contacts aggregate.
// A prior implementation embedded a correlated scalar subquery in the JOIN ON
// clause, which DuckDB could not optimize over a large messages dataset; this
// asserts the view returns the expected non-email contacts.
func TestDuckDBTextAggregate_Contacts(t *testing.T) {
	t.Parallel()
	engine := buildTextContactsEngine(t)
	ctx := t.Context()

	tests := []struct {
		name     string
		view     TextViewType
		wantKeys map[string]int64 // key -> message count
		absent   string           // key that must not appear (the email sender)
	}{
		{
			name: "contacts (phone/email key)",
			view: TextViewContacts,
			wantKeys: map[string]int64{
				"+14155550001": 2, // Alice, via sender_id
				"+14155550002": 1, // Bob, via 'from' recipient fallback
			},
			absent: "carol@example.com",
		},
		{
			name: "contact names (display name key)",
			view: TextViewContactNames,
			wantKeys: map[string]int64{
				"Alice": 2,
				"Bob":   1,
			},
			absent: "Carol",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			rows, err := engine.TextAggregate(ctx, tc.view, TextAggregateOptions{})
			require.NoError(err)
			require.NotEmpty(rows, "contacts aggregate must not be empty")

			got := make(map[string]int64, len(rows))
			for _, r := range rows {
				got[r.Key] = r.Count
			}
			for key, count := range tc.wantKeys {
				assert.Equal(count, got[key], "count for %q", key)
			}
			_, present := got[tc.absent]
			assert.False(present, "email sender %q must be excluded from text aggregate", tc.absent)
		})
	}
}

// TestDuckDBListConversationsParticipantMembership ensures the participant
// filter uses the conversation roster rather than the latest message sender.
// In particular, an owner-authored latest message must not hide a conversation
// that contains a selected cluster member.
func TestDuckDBListConversationsParticipantMembership(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	b := parquettest.NewBuilder(t)
	sourceID := b.AddSourceWithType("owner@chat.test", "imessage")
	otherSourceID := b.AddSourceWithType("owner@other.test", "imessage")

	aliceID := b.AddPhoneParticipant("+15550000011", "Alice Cluster")
	aliceAliasID := b.AddPhoneParticipant("+15550000014", "Alice Alias")
	ownerID := b.AddPhoneParticipant("+15550000015", "Owner")
	sameNameID := b.AddPhoneParticipant("+15550000016", "Alice Cluster")

	const (
		receivedConversationID        = int64(701)
		ownerConversationID           = int64(702)
		sameNameConversationID        = int64(703)
		otherSourceConvID             = int64(704)
		senderFallbackConversationID  = int64(705)
		recipientFallbackConversation = int64(706)
		unrelatedFallbackConversation = int64(707)
	)

	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: receivedConversationID, MessageType: "imessage", SenderID: &aliceID})
	b.AddConversationParticipant(receivedConversationID, aliceID)

	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: ownerConversationID, MessageType: "imessage", SenderID: &aliceAliasID})
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: ownerConversationID, MessageType: "imessage", SenderID: &ownerID})
	b.AddConversationParticipant(ownerConversationID, aliceAliasID)
	b.AddConversationParticipant(ownerConversationID, ownerID)

	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: sameNameConversationID, MessageType: "imessage", SenderID: &sameNameID})
	b.AddConversationParticipant(sameNameConversationID, sameNameID)

	b.AddMessage(parquettest.MessageOpt{SourceID: otherSourceID, ConversationID: otherSourceConvID, MessageType: "imessage", SenderID: &aliceID})
	b.AddConversationParticipant(otherSourceConvID, aliceID)

	// Direct chats imported without conversation_participants must still be
	// discoverable through sender and recipient edges. Once an edge matches,
	// the filter keeps the complete conversation rather than only that message.
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: senderFallbackConversationID, MessageType: "imessage", SenderID: &aliceID})
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: senderFallbackConversationID, MessageType: "imessage", SenderID: &ownerID})

	recipientMatchMessageID := b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: recipientFallbackConversation, MessageType: "imessage", SenderID: &ownerID})
	b.AddTo(recipientMatchMessageID, aliceAliasID, "Alice Alias")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: recipientFallbackConversation, MessageType: "imessage", SenderID: &ownerID})

	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: unrelatedFallbackConversation, MessageType: "imessage", SenderID: &sameNameID})
	b.AddTo(b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, ConversationID: unrelatedFallbackConversation, MessageType: "imessage", SenderID: &ownerID}), sameNameID, "Alice Cluster")

	engine := BuildEngine(b)
	rows, err := engine.ListConversations(t.Context(), TextFilter{
		SourceID:       &sourceID,
		ParticipantIDs: []int64{aliceID, aliceAliasID},
	})
	require.NoError(err)
	require.Len(rows, 4)

	conversationIDs := make([]int64, len(rows))
	byID := make(map[int64]ConversationRow, len(rows))
	for i, row := range rows {
		conversationIDs[i] = row.ConversationID
		byID[row.ConversationID] = row
	}
	assert.ElementsMatch([]int64{
		receivedConversationID,
		ownerConversationID,
		senderFallbackConversationID,
		recipientFallbackConversation,
	}, conversationIDs)
	assert.Equal(int64(2), byID[senderFallbackConversationID].MessageCount)
	assert.Equal(int64(2), byID[recipientFallbackConversation].MessageCount)
}

func TestDuckDBHybridUnnamedLINEParticipants(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("owner", "line")
	participant := b.AddParticipant("", "", "")
	b.AddParticipantIdentifier(participant, "line", "line-id", "line-id", true)
	b.AddMessage(parquettest.MessageOpt{MessageType: "line", SourceID: source, SenderID: &participant, ConversationID: 701, ConversationType: "direct_chat"})
	analyticsDir, cleanup := b.Build()
	t.Cleanup(cleanup)
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := tdb.DB.ExecContext(t.Context(), `
 INSERT INTO sources (id, source_type, identifier) VALUES (7, 'line', 'owner');
 INSERT INTO participants (id) VALUES (11);
 INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value) VALUES (11, 'line', 'line-id');
 INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES (701, 7, 'chat', 'direct_chat');
 INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, snippet, sender_id) VALUES (801, 701, 7, 'message', 'line', '2026-08-20 10:00:00', 'hello', 11);
 INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (801, 11, 'from'), (801, 11, 'to');
 `)
	require.NoError(err)
	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", tdb.DB)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })
	messages, err := engine.ListConversationMessages(t.Context(), 701, TextFilter{})
	require.NoError(err)
	require.Len(messages, 1)
	assert.Equal("line-id", messages[0].FromName)
	detail, err := engine.GetMessage(t.Context(), 801)
	require.NoError(err)
	require.Len(detail.To, 1)
	assert.Equal("line-id", detail.To[0].Name)
}

// TestTextDrillNarrowsAggregatesAndStats checks that both engines count only
// the drilled rows, so grouped counts match the conversation list.
func TestTextDrillNarrowsAggregatesAndStats(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	imessage := b.AddSourceWithType("me@imessage.local", "imessage")
	sms := b.AddSourceWithType("+14155550000", "sms")
	alice := b.AddPhoneParticipant("+14155550001", "Alice")
	bob := b.AddPhoneParticipant("+14155550002", "Bob")
	work := b.AddLabel("Work")
	jan := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	feb := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	m1 := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: imessage, SenderID: &alice, SentAt: jan})
	// Alice is recorded only on the 'from' row.
	m2 := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: imessage, SentAt: jan})
	b.AddFrom(m2, alice, "Alice")
	m3 := b.AddMessage(parquettest.MessageOpt{MessageType: "sms", SourceID: sms, SenderID: &bob, SentAt: feb})
	// The sender column wins over a 'from' row naming someone else.
	b.AddFrom(m3, alice, "Alice")
	b.AddMessageLabel(m1, work)
	b.AddMessageLabel(m3, work)
	duck := BuildEngine(b)

	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := tdb.DB.ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES
			(1, 'imessage', 'me@imessage.local'), (2, 'sms', '+14155550000');
		INSERT INTO participants (id, phone_number, display_name) VALUES
			(1, '+14155550001', 'Alice'), (2, '+14155550002', 'Bob');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
			(1, 1, 'c1', 'direct_chat'), (2, 2, 'c2', 'direct_chat');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sender_id, message_type, sent_at) VALUES
			(1, 1, 1, 'm1', 1, 'imessage', '2026-01-01 10:00:00'),
			(2, 1, 1, 'm2', NULL, 'imessage', '2026-01-02 10:00:00'),
			(3, 2, 2, 'm3', 2, 'sms', '2026-02-01 10:00:00');
		INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES
			(2, 1, 'from'), (3, 1, 'from');
		INSERT INTO labels (id, source_id, source_label_id, name) VALUES (1, 1, 'work', 'Work');
		INSERT INTO message_labels (message_id, label_id) VALUES (1, 1), (3, 1);
	`)
	require.NoError(t, err)

	drills := []struct {
		name  string
		drill TextDrill
		want  int64
	}{
		{"contact name", TextDrill{ContactName: "Alice"}, 2},
		{"contact phone", TextDrill{ContactPhone: "+14155550001"}, 2},
		{"other phone", TextDrill{ContactPhone: "+14155550002"}, 1},
		{"source", TextDrill{SourceType: "sms"}, 1},
		{"label", TextDrill{Label: "Work"}, 2},
		{"label and contact", TextDrill{Label: "Work", ContactName: "Alice"}, 1},
		{"month", TextDrill{TimePeriod: "2026-01"}, 2},
		{"no such period", TextDrill{TimePeriod: "1999-01"}, 0},
	}
	for name, engine := range map[string]TextEngine{"duckdb": duck, "sqlite": NewSQLiteEngine(tdb.DB)} {
		for _, tc := range drills {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)

				rows, err := engine.TextAggregate(t.Context(), TextViewSources, TextAggregateOptions{Drill: tc.drill})
				require.NoError(err)
				var counted int64
				for _, row := range rows {
					counted += row.Count
				}
				assert.Equal(tc.want, counted)

				stats, err := engine.GetTextStats(t.Context(), TextStatsOptions{Drill: tc.drill})
				require.NoError(err)
				assert.Equal(tc.want, stats.MessageCount)
			})
		}
	}
}

// drilledCount sums the messages of the conversations a drill lists.
func drilledCount(t *testing.T, engine TextEngine, drill TextDrill) int64 {
	t.Helper()
	convs, err := engine.ListConversations(t.Context(), drill.Filter())
	require.NoError(t, err)
	var n int64
	for _, c := range convs {
		n += c.MessageCount
	}
	return n
}

// A message with no sender ID and two 'from' rows is grouped under one of
// them, so only that one's drill may list it.
func TestDuckDBTextContactDrillMatchesItsGroup(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("me@imessage.local", "imessage")
	alice := b.AddPhoneParticipant("+14155550001", "Alice")
	bob := b.AddPhoneParticipant("+14155550002", "Bob")
	msg := b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", SourceID: source})
	b.AddFrom(msg, bob, "Bob")
	b.AddFrom(msg, alice, "Alice")
	engine := BuildEngine(b)

	for view, drill := range map[TextViewType]func(string) TextDrill{
		TextViewContacts:     func(key string) TextDrill { return TextDrill{ContactPhone: key} },
		TextViewContactNames: func(key string) TextDrill { return TextDrill{ContactName: key} },
	} {
		rows, err := engine.TextAggregate(t.Context(), view, TextAggregateOptions{})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		keys := []string{"+14155550001", "+14155550002"}
		if view == TextViewContactNames {
			keys = []string{"Alice", "Bob"}
		}
		for _, key := range keys {
			var want int64
			if key == rows[0].Key {
				want = 1
			}
			assert.Equal(t, want, drilledCount(t, engine, drill(key)), "%s %s", view, key)
		}
	}
}

func TestDuckDBListConversationsNamesUntitledDirectWhatsAppChats(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	wa := b.AddSourceWithType("+15551234567", "whatsapp")
	im := b.AddSourceWithType("+15551234567", "imessage")
	owner := b.AddPhoneParticipant("+15551234567", "Me")
	lena := b.AddPhoneParticipant("+15558880001", "Lena Fischer")
	phoneOnly := b.AddPhoneParticipant("+15558880002", "")
	mira := b.AddParticipant("", "", "Mira")
	rod := b.AddParticipant("", "", "Rod")

	add := func(convID, srcID int64, msgType, convType, title string, members ...int64) {
		b.AddMessage(parquettest.MessageOpt{
			SourceID: srcID, ConversationID: convID, MessageType: msgType,
			ConversationType: convType, ConversationTitle: title, SenderID: &members[0],
		})
		for _, pid := range members {
			b.AddConversationParticipant(convID, pid)
		}
	}
	add(101, wa, "whatsapp", "direct_chat", "", owner, lena)
	add(102, wa, "whatsapp", "direct_chat", "", owner, phoneOnly)
	add(103, wa, "whatsapp", "direct_chat", "", rod, mira)
	add(104, wa, "whatsapp", "direct_chat", "", owner)
	add(105, wa, "whatsapp", "direct_chat", "Stored Title", owner, lena)
	add(106, wa, "whatsapp", "group_chat", "", owner, lena)
	add(107, im, "imessage", "direct_chat", "", owner, lena)
	add(108, wa, "whatsapp", "direct_chat", "", b.AddParticipant("", "", "Rod"), b.AddParticipant("", "", "Mira"), b.AddParticipant("", "", "Alex"))

	rows, err := BuildEngine(b).ListConversations(t.Context(), TextFilter{
		SortField: TextSortByName, SortDirection: SortAsc,
	})
	require.NoError(t, err)
	require.Len(t, rows, 8)

	got := make(map[int64]string, len(rows))
	titles := make([]string, len(rows))
	for i, r := range rows {
		got[r.ConversationID] = r.Title
		titles[i] = r.Title
	}
	assert.Equal(t, map[int64]string{
		101: "Lena Fischer",
		102: "+15558880002",
		103: "Mira, Rod",
		104: "",
		105: "Stored Title",
		106: "",
		107: "",
		108: "Alex, Mira, Rod",
	}, got)
	assert.Equal(t, []string{"", "", "", "+15558880002", "Alex, Mira, Rod", "Lena Fischer", "Mira, Rod", "Stored Title"}, titles)
}

func TestDuckDBTextContactsWithoutPhoneOrEmail(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	assert := assert.New(t)

	b := parquettest.NewBuilder(t)
	src := b.AddSourceWithDisplayName("signal-acct", "beeper", "Beeper Signal")
	phoneUser := b.AddPhoneParticipant("+15550000201", "Phone Person")
	nameOnly := b.AddParticipant("", "", "Maya NameOnly")
	usernameOnly := b.AddParticipant("", "", "")
	b.AddParticipantIdentifier(usernameOnly, "username", "handle_one", "@handle_one", true)
	unnamed := b.AddParticipant("", "", "")

	b.AddMessage(parquettest.MessageOpt{SourceID: src, ConversationID: 401, MessageType: "signal", SenderID: &phoneUser, ConversationTitle: "Phone Chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: src, ConversationID: 402, MessageType: "signal", SenderID: &nameOnly, ConversationTitle: "Maya Chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: src, ConversationID: 403, MessageType: "signal", SenderID: &usernameOnly, ConversationTitle: "Handle Chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: src, ConversationID: 404, MessageType: "signal", SenderID: &unnamed, ConversationTitle: "Unnamed Chat"})

	engine := BuildEngine(b)
	rows, err := engine.TextAggregate(t.Context(), TextViewContacts, TextAggregateOptions{})
	req.NoError(err)

	got := make(map[string]int64, len(rows))
	for _, r := range rows {
		assert.NotEmpty(r.Key, "Contacts view must never merge nameless senders into an empty row")
		got[r.Key] = r.Count
	}
	assert.Equal(map[string]int64{
		"+15550000201":  1,
		"Maya NameOnly": 1,
		"@handle_one":   1,
	}, got)

	for key, wantConvID := range map[string]int64{
		"Maya NameOnly": 402,
		"@handle_one":   403,
	} {
		convs, err := engine.ListConversations(t.Context(), TextFilter{ContactPhone: key})
		req.NoError(err)
		req.Len(convs, 1, "drill for %q must match only that contact", key)
		assert.Equal(wantConvID, convs[0].ConversationID)
	}
}

func TestDuckDBTextSourcesShowDisplayName(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	assert := assert.New(t)

	b := parquettest.NewBuilder(t)
	sigSrc := b.AddSourceWithDisplayName("signal-acct", "beeper", "Beeper Signal")
	waSrc := b.AddSourceWithDisplayName("whatsapp-acct", "beeper", "Beeper WhatsApp")
	imsgSrc := b.AddSourceWithType("owner@chat.test", "imessage")
	alice := b.AddPhoneParticipant("+15550000301", "Alice")

	b.AddMessage(parquettest.MessageOpt{SourceID: sigSrc, ConversationID: 501, MessageType: "signal", SenderID: &alice, ConversationTitle: "Signal Chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: waSrc, ConversationID: 502, MessageType: "whatsapp", SenderID: &alice, ConversationTitle: "WhatsApp Chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: imsgSrc, ConversationID: 503, MessageType: "imessage", SenderID: &alice, ConversationTitle: "iMessage Chat"})

	engine := BuildEngine(b)

	convs, err := engine.ListConversations(t.Context(), TextFilter{})
	req.NoError(err)
	req.Len(convs, 3)
	byConv := make(map[int64]string, len(convs))
	for _, c := range convs {
		byConv[c.ConversationID] = c.SourceType
	}
	assert.Equal(map[int64]string{
		501: "Beeper Signal",
		502: "Beeper WhatsApp",
		503: "imessage",
	}, byConv)

	sources, err := engine.TextAggregate(t.Context(), TextViewSources, TextAggregateOptions{})
	req.NoError(err)
	got := make(map[string]int64, len(sources))
	for _, r := range sources {
		got[r.Key] = r.Count
	}
	assert.Equal(map[string]int64{
		"Beeper Signal":   1,
		"Beeper WhatsApp": 1,
		"imessage":        1,
	}, got)

	drilled, err := engine.ListConversations(t.Context(), TextFilter{SourceType: "Beeper Signal"})
	req.NoError(err)
	req.Len(drilled, 1)
	assert.Equal(int64(501), drilled[0].ConversationID)
}
