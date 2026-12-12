package store_test

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/verification"
)

func TestConversationWindowRoomLinksRequirePerson(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	requirements.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "room-reply", "Declined: Planning")
	requirements.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	requirements.NoError(err)
	room, err := st.EnsureParticipant("room@resource.calendar.google.com", "Room", "resource.calendar.google.com")
	requirements.NoError(err)
	otherRoom, err := st.EnsureParticipant("room2@resource.calendar.google.com", "Room 2", "resource.calendar.google.com")
	requirements.NoError(err)
	message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "room-reply", MessageType: "email", SenderID: sql.NullInt64{Int64: otherRoom, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC), Valid: true}})
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(message, "from", []int64{otherRoom}, []string{"Room 2"}))
	requirements.NoError(st.ReplaceMessageRecipients(message, "to", []int64{room, otherRoom, alice}, []string{"Room", "Room 2", "Alice"}))
	for _, phase := range []struct {
		name                    string
		link                    [2]int64
		wantRoom, wantOtherRoom int64
	}{
		{name: "unlinked"},
		{name: "linked_person", link: [2]int64{otherRoom, alice}, wantOtherRoom: otherRoom},
	} {
		if phase.link[0] != 0 {
			_, err := st.LinkParticipants(phase.link[0], phase.link[1])
			requirements.NoError(err)
		}
		t.Run(phase.name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			window, err := st.GetConversationWindow(conversation, message, 0, 0)
			requirements.NoError(err)
			requirements.Len(window.Messages, 1)
			row := window.Messages[0]
			assertions.Equal(phase.wantOtherRoom, row.FromParticipantID)
			assertions.Equal("room2@resource.calendar.google.com", row.FromEmail)
			assertions.Equal("Room 2 <room2@resource.calendar.google.com>", row.From)
			assertions.ElementsMatch([]store.ParticipantDisplay{
				{ParticipantID: phase.wantRoom, Display: "Room <room@resource.calendar.google.com>"},
				{ParticipantID: phase.wantOtherRoom, Display: "Room 2 <room2@resource.calendar.google.com>"},
				{ParticipantID: alice, Display: "Alice <alice@example.com>"},
			}, row.ToParticipants)
		})
	}
}

func TestPopulateMessageBodiesBoundsVerificationFields(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			if backend == "postgres" {
				if !store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
					t.Skip("PG-only: requires MSGVAULT_TEST_DB pointing at PostgreSQL")
				}
			} else {
				t.Setenv("MSGVAULT_TEST_DB", "")
			}
			const bodyBytes = 10 << 20
			st, conversationID, ids := seedBudgetConversation(t, []int{0})
			requirements.NoError(st.UpsertMessageBody(ids[0],
				sql.NullString{String: strings.Repeat("a", bodyBytes), Valid: true},
				sql.NullString{String: strings.Repeat("b", bodyBytes), Valid: true}))
			messages := []store.APIMessage{{ID: ids[0]}}
			requirements.NoError(st.PopulateMessageBodiesContext(t.Context(), messages))
			assertions.Len(messages[0].BodyText, verification.MaxFieldBytes)
			assertions.Len(messages[0].BodyHTML, verification.MaxFieldBytes)
			assertions.Equal(messages[0].BodyText, messages[0].Body)

			window, err := st.GetConversationWindowContext(t.Context(), conversationID, ids[0], 0, 0, nil, nil)
			requirements.NoError(err)
			requirements.Len(window.Messages, 1)
			assertions.Len(window.Messages[0].BodyText, bodyBytes)
			assertions.Len(window.Messages[0].BodyHTML, bodyBytes)
		})
	}
}

func TestConversationWindowHydratesParticipantsLabelsBodiesAndAttachments(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "portable-thread", "Portable thread")
	require.NoError(err)
	senderID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err)
	toID, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	require.NoError(err)
	ccID, err := st.EnsureParticipant("carol@example.com", "Carol", "example.com")
	require.NoError(err)
	bccID, err := st.EnsureParticipant("dave@example.com", "Dave", "example.com")
	require.NoError(err)

	var duplicateID, nameOnlyID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO participants (email_address, display_name) VALUES ($1, 'Bob') RETURNING id`, "Bob@example.com").Scan(&duplicateID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO participants (email_address, display_name) VALUES (NULL, 'Bob') RETURNING id`).Scan(&nameOnlyID))

	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "portable-message",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC), Valid: true},
		Subject:         sql.NullString{String: "Portable details", Valid: true},
		Snippet:         sql.NullString{String: "Complete portable fixture", Valid: true},
		SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
		IsFromMe:        true,
		SizeEstimate:    128,
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(messageID,
		sql.NullString{String: "Portable body", Valid: true},
		sql.NullString{String: "<p>Portable body</p>", Valid: true}))
	require.NoError(st.ReplaceMessageRecipients(messageID, "from", []int64{senderID}, []string{"Alice"}))
	require.NoError(st.ReplaceMessageRecipients(messageID, "to", []int64{toID, duplicateID, nameOnlyID}, []string{"Bob", "Bob", "Bob"}))
	require.NoError(st.ReplaceMessageRecipients(messageID, "cc", []int64{ccID}, []string{"Carol"}))
	require.NoError(st.ReplaceMessageRecipients(messageID, "bcc", []int64{bccID}, []string{"Dave"}))
	labelID, err := st.EnsureLabel(t.Context(), source.ID, "STARRED", "Starred", "system")
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(messageID, []int64{labelID}))
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "report.pdf", "application/pdf",
		"", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 42))
	require.NoError(st.RecomputeMessageAttachmentStats(messageID))

	window, err := st.GetConversationWindow(conversationID, messageID, 1, 1)
	require.NoError(err)
	require.Len(window.Messages, 1)
	message := window.Messages[0]
	assert.True(message.IsFromMe)
	assert.Equal("Alice <alice@example.com>", message.From)
	assert.Equal(senderID, message.FromParticipantID)
	assert.ElementsMatch([]store.ParticipantDisplay{{ParticipantID: toID, Display: "Bob <bob@example.com>"}, {ParticipantID: duplicateID, Display: "Bob <Bob@example.com>"}, {ParticipantID: nameOnlyID, Display: "Bob"}}, message.ToParticipants)
	assert.ElementsMatch([]string{"Bob <bob@example.com>", "Bob <Bob@example.com>", "Bob"}, message.To)
	assert.Equal([]string{"Carol <carol@example.com>"}, message.Cc)
	assert.Equal([]string{"Dave <dave@example.com>"}, message.Bcc)
	assert.Equal([]string{"Starred"}, message.Labels)
	assert.Equal("Portable body", message.BodyText)
	assert.Equal("<p>Portable body</p>", message.BodyHTML)
	require.Len(message.Attachments, 1)
	assert.Equal("report.pdf", message.Attachments[0].Filename)
	nameOnlyMessageID, err := st.UpsertMessage(&store.Message{ConversationID: conversationID, SourceID: source.ID, SourceMessageID: "name-only", MessageType: "whatsapp", SenderID: sql.NullInt64{Int64: nameOnlyID, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 7, 19, 13, 0, 0, 0, time.UTC), Valid: true}})
	require.NoError(err)
	window, err = st.GetConversationWindow(conversationID, nameOnlyMessageID, 0, 0)
	require.NoError(err)
	require.Len(window.Messages, 1)
	assert.Equal("Bob", window.Messages[0].From)
	assert.Equal(nameOnlyID, window.Messages[0].FromParticipantID)
}

func TestMessageReadsTreatMissingSenderAttributionAsNotFromMe(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)

	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "nullable-attribution-thread", "Nullable attribution")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "nullable-attribution-message",
		MessageType:     "email",
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET is_from_me = NULL WHERE id = ?"), messageID)
	require.NoError(err)

	message, err := st.GetMessage(messageID)
	require.NoError(err)
	assert.False(t, message.IsFromMe)

	window, err := st.GetConversationWindow(conversationID, messageID, 1, 1)
	require.NoError(err)
	require.Len(window.Messages, 1)
	assert.False(t, window.Messages[0].IsFromMe)
}

func TestConversationWindowContextScopesToTimeRange(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "ranged-thread", "Ranged thread")
	require.NoError(err)

	day1 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	sentTimes := []time.Time{
		day1, day1.Add(time.Minute), day1.Add(2 * time.Minute),
		day2, day2, day2.Add(time.Minute),
	}
	ids := make([]int64, 0, len(sentTimes))
	for i, sentAt := range sentTimes {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: fmt.Sprintf("ranged-message-%d", i),
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(err)
		ids = append(ids, id)
	}

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at = NULL, received_at = ? WHERE id = ?`), day2.Add(time.Minute), ids[5])
	require.NoError(err)

	start := day2
	end := day2.Add(2 * time.Minute)

	window, err := st.GetConversationWindowContext(t.Context(), conversationID, ids[4], 25, 25, &start, &end)
	require.NoError(err)
	require.NotNil(window)
	require.Len(window.Messages, 3)
	assert.Equal(int64(3), window.Total)
	assert.Equal([]int64{ids[3], ids[4], ids[5]}, []int64{
		window.Messages[0].ID, window.Messages[1].ID, window.Messages[2].ID,
	})
	assert.Equal(int64(2), window.AnchorPosition)

	_, err = st.GetConversationWindowContext(t.Context(), conversationID, ids[0], 25, 25, &start, &end)
	require.ErrorIs(err, store.ErrConversationAnchorOutsideRange)
}

// seedBudgetConversation creates a thread of messages with the given body-text
// sizes (0 means no body row) plus snippets, returning the store, conversation
// ID, and message IDs in chronological order.
func seedBudgetConversation(t *testing.T, bodySizes []int) (*store.Store, int64, []int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "budget-thread", "Budget thread")
	require.NoError(t, err)
	ids := make([]int64, 0, len(bodySizes))
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for i, size := range bodySizes {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: fmt.Sprintf("budget-message-%d", i),
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: base.Add(time.Duration(i) * time.Minute), Valid: true},
			Snippet:         sql.NullString{String: fmt.Sprintf("Preview %d", i), Valid: true},
		})
		require.NoError(t, err)
		if size > 0 {
			require.NoError(t, st.UpsertMessageBody(id,
				sql.NullString{String: strings.Repeat("a", size), Valid: true},
				sql.NullString{}))
		}
		ids = append(ids, id)
	}
	return st, conversationID, ids
}

func TestConversationWindowOmitsBodiesBeyondInlineBudget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	half := store.ConversationInlineBodyBudget / 2
	st, conversationID, ids := seedBudgetConversation(t, []int{half, half, half, 4})

	// Anchor is the third message: its body is always inlined (half), the
	// first message still fits (half), and the second and fourth exceed the
	// exhausted budget and are omitted with snippets intact.
	window, err := st.GetConversationWindow(conversationID, ids[2], 25, 25)
	require.NoError(err)
	require.Len(window.Messages, 4)

	inlineTotal := 0
	for _, message := range window.Messages {
		inlineTotal += len(message.BodyText) + len(message.BodyHTML)
	}
	assert.LessOrEqual(inlineTotal, store.ConversationInlineBodyBudget)

	assert.False(window.Messages[0].BodyOmitted)
	assert.Len(window.Messages[0].BodyText, half)
	assert.True(window.Messages[1].BodyOmitted)
	assert.Empty(window.Messages[1].Body)
	assert.Empty(window.Messages[1].BodyText)
	assert.Equal("Preview 1", window.Messages[1].Snippet)
	assert.False(window.Messages[2].BodyOmitted)
	assert.Len(window.Messages[2].BodyText, half)
	assert.True(window.Messages[3].BodyOmitted)
	assert.Equal("Preview 3", window.Messages[3].Snippet)
}

func TestConversationWindowAlwaysInlinesAnchorBodyEvenOverBudget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	oversized := store.ConversationInlineBodyBudget + 16
	st, conversationID, ids := seedBudgetConversation(t, []int{8, oversized, 8})

	window, err := st.GetConversationWindow(conversationID, ids[1], 25, 25)
	require.NoError(err)
	require.Len(window.Messages, 3)

	assert.False(window.Messages[1].BodyOmitted)
	assert.Len(window.Messages[1].BodyText, oversized)
	assert.Equal(window.Messages[1].BodyText, window.Messages[1].Body)
	assert.True(window.Messages[0].BodyOmitted)
	assert.True(window.Messages[2].BodyOmitted)
}

func TestConversationWindowInlinesAllBodiesWithinBudget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, conversationID, ids := seedBudgetConversation(t, []int{16, 0, 32})

	window, err := st.GetConversationWindow(conversationID, ids[0], 25, 25)
	require.NoError(err)
	require.Len(window.Messages, 3)
	for _, message := range window.Messages {
		assert.False(message.BodyOmitted)
	}
	assert.Len(window.Messages[0].BodyText, 16)
	assert.Empty(window.Messages[1].BodyText)
	assert.Len(window.Messages[2].BodyText, 32)
}

func TestConversationMetadataGetSetAndClear(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "123456789012345678")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "234567890123456789", "channel", "general",
	)
	require.NoError(err)

	metadata, err := st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.False(metadata.Valid)

	want := sql.NullString{
		String: `{"guild_id":"123456789012345678","nsfw":false}`,
		Valid:  true,
	}
	require.NoError(st.SetConversationMetadata(conversationID, want))

	metadata, err = st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.True(metadata.Valid)
	assert.JSONEq(want.String, metadata.String)

	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{}))
	metadata, err = st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.False(metadata.Valid)
}

func TestConversationMetadataBatchScopesSourceAndPreservesMissingMetadata(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "guild-1")
	require.NoError(err)
	otherSource, err := st.GetOrCreateSource("discord", "guild-2")
	require.NoError(err)
	withMetadata, err := st.EnsureConversationWithType(source.ID, "thread-1", "channel", "Thread")
	require.NoError(err)
	_, err = st.EnsureConversationWithType(source.ID, "channel-1", "channel", "Channel")
	require.NoError(err)
	otherConversation, err := st.EnsureConversationWithType(otherSource.ID, "thread-1", "channel", "Other")
	require.NoError(err)
	require.NoError(st.SetConversationMetadata(withMetadata, sql.NullString{
		String: `{"parent_channel_id":"parent-1","discord_channel_type":11}`, Valid: true,
	}))
	require.NoError(st.SetConversationMetadata(otherConversation, sql.NullString{
		String: `{"parent_channel_id":"wrong-source","discord_channel_type":11}`, Valid: true,
	}))

	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"thread-1", "channel-1", "missing"})
	require.NoError(err)
	require.Len(metadata, 2)
	assert.JSONEq(`{"parent_channel_id":"parent-1","discord_channel_type":11}`, metadata["thread-1"].String)
	assert.False(metadata["channel-1"].Valid)
	assert.NotContains(metadata, "missing")
}

func TestConversationTitlesBatchContext(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSource("beeper", "first")
	require.NoError(err)
	second, err := st.GetOrCreateSource("beeper", "second")
	require.NoError(err)
	_, err = st.EnsureConversation(t.Context(), first.ID, "shared", "First title")
	require.NoError(err)
	_, err = st.EnsureConversation(t.Context(), second.ID, "shared", "Second title")
	require.NoError(err)
	_, err = st.EnsureConversation(t.Context(), first.ID, "empty", "")
	require.NoError(err)
	titles, err := st.ConversationTitlesBatchContext(t.Context(), first.ID, []string{"shared", "empty", "missing"})
	require.NoError(err)
	assert.Equal(map[string]string{"shared": "First title", "empty": ""}, titles)
	titles, err = st.ConversationTitlesBatchContext(t.Context(), second.ID, []string{"shared"})
	require.NoError(err)
	assert.Equal(map[string]string{"shared": "Second title"}, titles)
	titles, err = st.ConversationTitlesBatchContext(t.Context(), first.ID, nil)
	require.NoError(err)
	assert.Empty(titles)
}

func TestConversationWindowOrderAndCounts(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "window@example.com")
	requirements.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "window-order", "Window order")
	requirements.NoError(err)
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	ids := make([]int64, 9)
	for i := range ids {
		message := &store.Message{ConversationID: conv, SourceID: source.ID, SourceMessageID: strconv.Itoa(i), MessageType: "email"}
		switch i {
		case 0, 1, 6, 7:
			message.SentAt = sql.NullTime{Time: base, Valid: true}
		case 2:
			message.ReceivedAt = sql.NullTime{Time: base.Add(time.Minute), Valid: true}
		case 5:
			message.InternalDate = sql.NullTime{Time: base.Add(2 * time.Minute), Valid: true}
		}
		ids[i], err = st.UpsertMessage(message)
		requirements.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_from_source_at = ? WHERE id = ?`), base, ids[5])
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_at = ? WHERE id = ?`), base, ids[6])
	requirements.NoError(err)
	// Importers can persist a zero timestamp as a non-NULL SQL value.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at = ? WHERE id = ?`), time.Time{}, ids[8])
	requirements.NoError(err)
	// A second timestamp tie remains visible after the hidden message.
	order := []int{3, 4, 8, 0, 1, 7, 2, 5}
	if st.IsPostgreSQL() {
		order = []int{8, 0, 1, 7, 2, 5, 3, 4}
	}
	for pos, anchor := range order {
		for _, limits := range []struct{ before, after int }{{0, 0}, {1, 1}, {25, 25}, {0, 25}, {25, 0}} {
			t.Run(fmt.Sprintf("anchor%d/%d/%d", anchor, limits.before, limits.after), func(t *testing.T) {
				requirements := require.New(t)
				assertions := assert.New(t)
				window, err := st.GetConversationWindow(conv, ids[anchor], limits.before, limits.after)
				requirements.NoError(err)
				want := []int64{}
				for _, i := range order[max(0, pos-limits.before):min(len(order), pos+limits.after+1)] {
					want = append(want, ids[i])
				}
				got := []int64{}
				for _, message := range window.Messages {
					got = append(got, message.ID)
				}
				assertions.Equal(want, got)
				assertions.Equal(int64(8), window.Total)
				assertions.Equal(int64(pos+1), window.AnchorPosition)
			})
		}
	}
	for _, anchor := range []int64{ids[6], ids[7] + 1000} {
		window, err := st.GetConversationWindow(conv, anchor, 25, 25)
		requirements.NoError(err)
		assertions.Empty(window.Messages)
		assertions.Zero(window.Total)
	}
}

func TestConversationMetadataAndStatsWritesSkipUnchangedRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	source, err := st.GetOrCreateSourceContext(ctx, "beeper", "noop-account")
	require.NoError(err)
	otherSource, err := st.GetOrCreateSourceContext(ctx, "beeper", "other-account")
	require.NoError(err)
	convID, err := st.EnsureConversationWithTypeContext(ctx, source.ID, "chat-1", "group_chat", "Team")
	require.NoError(err)
	otherConvID, err := st.EnsureConversationWithTypeContext(ctx, otherSource.ID, "chat-2", "group_chat", "Other")
	require.NoError(err)
	msgID, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID:        source.ID,
		ConversationID:  convID,
		SourceMessageID: "m1",
		MessageType:     "beeper",
		Snippet:         sql.NullString{String: "hello", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)

	// Track physical row rewrites on both backends: PostgreSQL ctid changes on
	// every physical UPDATE (even HOT), and SQLite AFTER UPDATE triggers fire
	// on every modified row.
	var sqliteConvUpdates, sqliteMsgUpdates int
	if !st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(ctx, `
			CREATE TABLE test_update_counts (tbl TEXT PRIMARY KEY, n INTEGER NOT NULL);
			INSERT INTO test_update_counts VALUES ('conversations', 0), ('messages', 0);
			CREATE TRIGGER trg_test_conv_upd AFTER UPDATE ON conversations
			BEGIN UPDATE test_update_counts SET n = n + 1 WHERE tbl = 'conversations'; END;
			CREATE TRIGGER trg_test_msg_upd AFTER UPDATE ON messages
			BEGIN UPDATE test_update_counts SET n = n + 1 WHERE tbl = 'messages'; END;
		`)
		require.NoError(err)
	}
	convVersion := func() string {
		if st.IsPostgreSQL() {
			var ctid string
			require.NoError(st.DB().QueryRowContext(ctx, `SELECT ctid::text FROM conversations WHERE id = $1`, convID).Scan(&ctid))
			return ctid
		}
		require.NoError(st.DB().QueryRowContext(ctx, `SELECT n FROM test_update_counts WHERE tbl = 'conversations'`).Scan(&sqliteConvUpdates))
		return strconv.Itoa(sqliteConvUpdates)
	}
	msgVersion := func() string {
		if st.IsPostgreSQL() {
			var ctid string
			require.NoError(st.DB().QueryRowContext(ctx, `SELECT ctid::text FROM messages WHERE id = $1`, msgID).Scan(&ctid))
			return ctid
		}
		require.NoError(st.DB().QueryRowContext(ctx, `SELECT n FROM test_update_counts WHERE tbl = 'messages'`).Scan(&sqliteMsgUpdates))
		return strconv.Itoa(sqliteMsgUpdates)
	}

	// SetConversationMetadata skips no-op writes (including JSONB formatting variants on PG).
	require.NoError(st.SetConversationMetadataContext(ctx, convID, sql.NullString{String: `{"a":1,"b":2}`, Valid: true}))
	v := convVersion()
	require.NoError(st.SetConversationMetadataContext(ctx, convID, sql.NullString{String: `{"a":1,"b":2}`, Valid: true}))
	assert.Equal(v, convVersion(), "identical metadata must not rewrite the conversation row")
	if st.IsPostgreSQL() {
		require.NoError(st.SetConversationMetadataContext(ctx, convID, sql.NullString{String: `{ "b": 2, "a": 1 }`, Valid: true}))
		assert.Equal(v, convVersion(), "semantically identical JSONB must not rewrite the conversation row")
	}

	// SetConversationMemberCount skips unchanged counts.
	require.NoError(st.SetConversationMemberCountContext(ctx, convID, 5))
	v = convVersion()
	require.NoError(st.SetConversationMemberCountContext(ctx, convID, 5))
	assert.Equal(v, convVersion(), "unchanged member_count must not rewrite the conversation row")

	// SetConversationMessagingRouteEvidence skips unchanged route evidence.
	evidence := store.MessagingRouteEvidence{
		ChatID:             "chat-1",
		MembershipComplete: true,
		ParticipantIDs:     []int64{10, 20},
		SelfParticipantIDs: []int64{10},
	}
	require.NoError(st.SetConversationMessagingRouteEvidence(ctx, convID, evidence))
	v = convVersion()
	require.NoError(st.SetConversationMessagingRouteEvidence(ctx, convID, evidence))
	assert.Equal(v, convVersion(), "unchanged messaging_route must not rewrite the conversation row")

	// InvalidateConversationMessagingRouteEvidence skips repeated invalidations.
	require.NoError(st.InvalidateConversationMessagingRouteEvidence(ctx, convID))
	v = convVersion()
	require.NoError(st.InvalidateConversationMessagingRouteEvidence(ctx, convID))
	assert.Equal(v, convVersion(), "already-invalidated messaging_route must not rewrite the conversation row")

	// MarkConversationMemberCountUnknown skips repeated calls once already unknown.
	require.NoError(st.MarkConversationMemberCountUnknownContext(ctx, convID))
	v = convVersion()
	require.NoError(st.MarkConversationMemberCountUnknownContext(ctx, convID))
	assert.Equal(v, convVersion(), "repeated MarkConversationMemberCountUnknown must not rewrite the conversation row")

	// SetConversationRosterRepairPending skips repeated calls.
	require.NoError(st.SetConversationRosterRepairPendingContext(ctx, convID, true))
	v = convVersion()
	require.NoError(st.SetConversationRosterRepairPendingContext(ctx, convID, true))
	assert.Equal(v, convVersion(), "repeated roster_repair_pending=true must not rewrite the conversation row")
	require.NoError(st.SetConversationRosterRepairPendingContext(ctx, convID, false))
	v = convVersion()
	require.NoError(st.SetConversationRosterRepairPendingContext(ctx, convID, false))
	assert.Equal(v, convVersion(), "repeated roster_repair_pending=false must not rewrite the conversation row")

	// RecomputeConversationStats skips unchanged rows.
	require.NoError(st.RecomputeConversationStatsContext(ctx, source.ID))
	v = convVersion()
	require.NoError(st.RecomputeConversationStatsContext(ctx, source.ID))
	assert.Equal(v, convVersion(), "unchanged conversation stats must not rewrite the conversation row")
	require.NoError(st.RecomputeConversationStatsForConversationContext(ctx, convID))
	assert.Equal(v, convVersion(), "unchanged single-conversation stats must not rewrite the conversation row")

	// RecomputeMessageAttachmentStats skips unchanged messages.
	require.NoError(st.RecomputeMessageAttachmentStatsContext(ctx, msgID))
	mv := msgVersion()
	require.NoError(st.RecomputeMessageAttachmentStatsContext(ctx, msgID))
	assert.Equal(mv, msgVersion(), "unchanged attachment stats must not rewrite the message row")

	// ListConversationMetadataContext returns only the requested source's rows in ID order.
	require.NoError(st.SetConversationMetadataContext(ctx, otherConvID, sql.NullString{String: `{"other":true}`, Valid: true}))
	rows, err := st.ListConversationMetadataContext(ctx, source.ID)
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(convID, rows[0].ID)
	assert.True(rows[0].Metadata.Valid)
	assert.Contains(rows[0].Metadata.String, `"member_count_unknown"`)
}

// Metadata edits outside a sync (feed follows, manual edits) read the old
// metadata before writing it. Overlapping edits must wait their turn instead
// of failing the SQLite snapshot upgrade with "database is locked".
func TestSetConversationMetadataOverlappingWritesSucceed(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "team:self")
	require.NoError(t, err)
	const workers = 4
	rooms := make([]int64, workers)
	for i := range rooms {
		rooms[i], err = st.EnsureConversation(t.Context(), source.ID, "room"+strconv.Itoa(i), "Room")
		require.NoError(t, err)
	}
	errs := make([][]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range 100 {
				metadata := sql.NullString{String: fmt.Sprintf(`{"n":%d}`, i), Valid: true}
				if err := st.SetConversationMetadataContext(t.Context(), rooms[w], metadata); err != nil {
					errs[w] = append(errs[w], err)
				}
			}
		})
	}
	wg.Wait()
	for w := range workers {
		assert.Empty(t, errs[w], "worker %d", w)
		got, err := st.GetConversationMetadataContext(t.Context(), rooms[w])
		require.NoError(t, err)
		assert.JSONEq(t, `{"n":99}`, got.String)
	}
}

func TestListConversationSummaries(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("telegram_sync", "user1")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("telegram_sync", "user2")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), source.ID, "chat456", "group_chat", "Book club")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), source.ID, "user11", "direct_chat", "Ada Example")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), other.ID, "chat999", "group_chat", "Other account")
	requirements.NoError(err)
	_, err = st.EnsureParticipantByIdentifierContext(t.Context(), telegram.SourceType, "user11", "Ada Example")
	requirements.NoError(err)
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "chat456", "book_club"))
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "user11", "ada_old"))
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "user11", "ada"))

	got, err := st.ListConversationSummariesContext(t.Context(), source.ID, telegram.SourceType)
	requirements.NoError(err)
	assert.Equal(t, []store.ConversationSummary{
		{SourceConversationID: "chat456", Title: "Book club", ConversationType: "group_chat", Username: "book_club"},
		{SourceConversationID: "user11", Title: "Ada Example", ConversationType: "direct_chat", Username: "ada"},
	}, got)
}
