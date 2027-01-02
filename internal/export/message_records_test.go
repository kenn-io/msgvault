package export

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// exportedRecords is a record stream read back from its JSON Lines form.
type exportedRecords struct {
	phases        []string
	sources       []messagesSourceRecord
	conversations []messagesConversationRecord
	messages      []messagesMessageRecord
}

func exportRecords(ctx context.Context, st *store.Store, filter messageFilter) (exportedRecords, messagesCounts, error) {
	var records exportedRecords
	var stream bytes.Buffer
	counts, err := writeMessageRecords(ctx, st, filter, jsontext.NewEncoder(&stream))
	if err != nil {
		return records, counts, err
	}
	for line := range bytes.Lines(stream.Bytes()) {
		var kind struct {
			RecordType string `json:"record_type"`
		}
		if err := json.Unmarshal(line, &kind); err != nil {
			return records, counts, err
		}
		records.phases = append(records.phases, kind.RecordType)
		switch kind.RecordType {
		case "source":
			err = appendRecord(&records.sources, line)
		case "conversation":
			err = appendRecord(&records.conversations, line)
		case "message":
			err = appendRecord(&records.messages, line)
		default:
			err = fmt.Errorf("unexpected record type %q", kind.RecordType)
		}
		if err != nil {
			return records, counts, err
		}
	}
	return records, counts, nil
}

func appendRecord[T any](records *[]T, line []byte) error {
	var record T
	if err := json.Unmarshal(line, &record); err != nil {
		return err
	}
	*records = append(*records, record)
	return nil
}

func TestExportMessagesInMemory(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, err := store.Open(":memory:")
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	requirements.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("text", "fixture")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(t, st, source.ID, "conversation", "", "direct_chat", `{}`)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"c", "a", "b"} {
		messageID := insertMessageExportMessage(t, st, source.ID, conversationID, id, "text", start, "Body "+id, "", 0, false, false)
		switch id {
		case "b":
			_, err = st.DB().ExecContext(t.Context(), `UPDATE message_bodies SET body_text = NULL WHERE message_id = ?`, messageID)
			requirements.NoError(err)
		case "c":
			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies WHERE message_id = ?`, messageID)
			requirements.NoError(err)
		}
	}

	// Bound a blocked connection acquisition so a regression cannot hang the suite.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sink, counts, err := exportRecords(ctx, st, messageFilter{start: start, end: start.Add(time.Hour)})
	requirements.NoError(err)
	assertions.Equal(messagesCounts{Sources: 1, Conversations: 1, Messages: 3}, counts)
	requirements.Len(sink.messages, 3)
	type messageBody struct{ id, text string }
	assertions.Equal([]messageBody{{"a", "Body a"}, {"b", ""}, {"c", ""}}, []messageBody{
		{sink.messages[0].ID, sink.messages[0].Text},
		{sink.messages[1].ID, sink.messages[1].Text},
		{sink.messages[2].ID, sink.messages[2].Text},
	})
}

// A webhook run applies single changes between polling syncs, so the source's
// last successful sync stays the polling sync's.
func TestExportMessagesSourceSyncLeavesOutWebhookRuns(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("facebook_comments", "app:1:page:2")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for _, run := range []struct {
		syncType  string
		completed time.Time
	}{
		{"incremental", start},
		{store.SyncTypeWebhook, start.Add(2 * time.Hour)},
	} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
			INSERT INTO sync_runs (source_id, sync_type, started_at, completed_at, status)
			VALUES (?, ?, ?, ?, 'completed')
		`), source.ID, run.syncType, run.completed.Add(-time.Minute), run.completed)
		requirements.NoError(err)
	}
	conversation := insertMessageExportConversation(t, st, source.ID, "post-1", "Post", "thread", `{}`)
	insertMessageExportMessage(t, st, source.ID, conversation, "comment-1", "facebook_comment", start.Add(time.Hour), "Comment body", "", 0, false, false)

	sink, _, err := exportRecords(t.Context(), st, messageFilter{start: start, end: start.Add(24 * time.Hour)})
	requirements.NoError(err)
	requirements.Len(sink.sources, 1)
	requirements.NotNil(sink.sources[0].LastSuccessfulSyncAt)
	assertions.Equal(start, *sink.sources[0].LastSuccessfulSyncAt)
}

func TestExportMessagesStreamsDeterministicPhases(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	gmail, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	discord, err := st.GetOrCreateSource("discord", "guild-1")
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceDisplayName(discord.ID, "Example Guild"))

	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO sync_runs (
			source_id, started_at, completed_at, status
		) VALUES (?, ?, ?, 'completed')
	`), discord.ID, start.Add(-time.Hour), start)
	requirements.NoError(err)
	discordConversation := insertMessageExportConversation(
		t, st, discord.ID, "200", "general", "channel", `{}`,
	)
	gmailConversation := insertMessageExportConversation(
		t, st, gmail.ID, "100", "Subject", "email_thread", `{}`,
	)
	insertMessageExportMessage(
		t, st, gmail.ID, gmailConversation, "m-2", "email",
		start.Add(2*time.Hour), "Mail body", "Mail subject", 0, false, false,
	)
	insertMessageExportMessage(
		t, st, discord.ID, discordConversation, "m-1", "discord",
		start.Add(time.Hour), "Chat body", "", 0, false, false,
	)

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(24 * time.Hour),
	})
	requirements.NoError(err)

	assertions.Equal(messagesCounts{
		Sources: 2, Conversations: 2, Messages: 2,
	}, counts)
	assertions.Equal([]string{"source", "source", "conversation", "conversation", "message", "message"},
		sink.phases,
	)
	requirements.Len(sink.sources, 2)
	assertions.Equal("discord", sink.sources[0].SourceType)
	assertions.Equal("guild-1", sink.sources[0].Identifier)
	assertions.Equal("Example Guild", sink.sources[0].DisplayName)
	requirements.NotNil(sink.sources[0].LastSuccessfulSyncAt)
	assertions.Equal(start, *sink.sources[0].LastSuccessfulSyncAt)
	assertions.Equal("gmail", sink.sources[1].SourceType)
	assertions.Nil(sink.sources[1].LastSuccessfulSyncAt)

	requirements.Len(sink.conversations, 2)
	assertions.Equal("discord", sink.conversations[0].SourceType)
	assertions.Equal("200", sink.conversations[0].ID)
	assertions.Equal("channel", sink.conversations[0].ConversationType)
	assertions.Equal("gmail", sink.conversations[1].SourceType)

	requirements.Len(sink.messages, 2)
	assertions.Equal("discord", sink.messages[0].SourceType)
	assertions.Equal("m-1", sink.messages[0].ID)
	assertions.Equal("Chat body", sink.messages[0].Text)
	assertions.Equal(start.Add(time.Hour), sink.messages[0].OccurredAt)
	assertions.Equal("gmail", sink.messages[1].SourceType)
	assertions.Equal("Mail subject", sink.messages[1].Subject)
}

func TestExportMessagesUsesHalfOpenEffectiveTimestampWindow(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("text", "fixture")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(
		t, st, source.ID, "conversation", "", "direct_chat", `{}`,
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)

	sentID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "sent", "text",
		start, "sent", "", 0, false, false,
	)
	receivedID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "received", "text",
		start.Add(time.Hour), "received", "", 0, false, false,
	)
	internalID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "internal", "text",
		start.Add(2*time.Hour), "internal", "", 0, false, false,
	)
	endID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "end", "text",
		start.Add(3*time.Hour), "end", "", 0, false, false,
	)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages SET sent_at = NULL WHERE id IN (?, ?)
	`), receivedID, internalID)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages SET sent_at = NULL, received_at = NULL, internal_date = ?
		WHERE id = ?
	`), start.Add(2*time.Hour), internalID)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages SET sent_at = NULL, received_at = NULL, internal_date = NULL
		WHERE id = ?
	`), sentID)
	requirements.NoError(err)

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(3 * time.Hour),
	})
	requirements.NoError(err)
	assertions.Equal(2, counts.Messages)
	requirements.Len(sink.messages, 2)
	assertions.Equal([]string{"received", "internal"}, []string{
		sink.messages[0].ID, sink.messages[1].ID,
	})
	assertions.Equal(start.Add(time.Hour), sink.messages[0].OccurredAt)
	assertions.Equal(start.Add(2*time.Hour), sink.messages[1].OccurredAt)

	var endCount int
	requirements.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE id = ?`), endID,
	).Scan(&endCount))
	assertions.Equal(1, endCount)
}

func TestExportMessagesFiltersSourcesAndMessageTypes(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSource("text", "first")
	requirements.NoError(err)
	second, err := st.GetOrCreateSource("text", "second")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	firstConversation := insertMessageExportConversation(
		t, st, first.ID, "first-conversation", "", "direct_chat", `{}`,
	)
	secondConversation := insertMessageExportConversation(
		t, st, second.ID, "second-conversation", "", "direct_chat", `{}`,
	)
	insertMessageExportMessage(
		t, st, first.ID, firstConversation, "first-text", "text",
		start, "included", "", 0, false, false,
	)
	insertMessageExportMessage(
		t, st, first.ID, firstConversation, "first-sms", "sms",
		start, "wrong type", "", 0, false, false,
	)
	insertMessageExportMessage(
		t, st, second.ID, secondConversation, "second-text", "text",
		start, "wrong source", "", 0, false, false,
	)

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start:        start,
		end:          start.Add(time.Hour),
		sourceIDs:    []int64{first.ID},
		messageTypes: []string{"text"},
	})
	requirements.NoError(err)
	assertions.Equal(messagesCounts{
		Sources: 1, Conversations: 1, Messages: 1,
	}, counts)
	requirements.Len(sink.messages, 1)
	assertions.Equal("first-text", sink.messages[0].ID)
}

func TestExportMessagesEmitsExplicitEmptySources(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("text", "empty")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start:     start,
		end:       start.Add(time.Hour),
		sourceIDs: []int64{source.ID},
	})
	requirements.NoError(err)
	assertions.Equal(messagesCounts{Sources: 1}, counts)
	requirements.Len(sink.sources, 1)
	assertions.Equal("empty", sink.sources[0].Identifier)
	assertions.Empty(sink.conversations)
	assertions.Empty(sink.messages)
}

func TestExportMessagesNormalizesConversationsAuthorsAndDeletion(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "guild")
	requirements.NoError(err)
	threadID := insertMessageExportConversation(
		t, st, source.ID, "thread", "A thread", "channel",
		`{"discord_channel_type":11,"parent_channel_id":"parent"}`,
	)
	channelID := insertMessageExportConversation(
		t, st, source.ID, "channel", "A channel", "channel",
		`{"discord_channel_type":0}`,
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	threadMessageID := insertMessageExportMessage(
		t, st, source.ID, threadID, "thread-message", "discord",
		start, "thread body", "", 0, true, false,
	)
	hidden := insertMessageExportMessage(
		t, st, source.ID, channelID, "hidden", "discord",
		start, "hidden body", "", 0, false, true,
	)
	actor := insertMessageExportParticipant(t, st, "actor@example.test", "Actor")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET is_edited=TRUE, reply_to_message_id=? WHERE id=?"), hidden, threadMessageID)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO reactions(message_id,participant_id,reaction_type,reaction_value,removed_at) VALUES (?,?,'emoji','👍',NULL),(?,?,'emoji','👎',CURRENT_TIMESTAMP),(?,?,'emoji','❤️',NULL)`), threadMessageID, actor, threadMessageID, actor, threadMessageID, actor)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO attachments(message_id,filename,mime_type,size,storage_path) VALUES (?,'b.pdf','application/pdf',10,'synthetic'),(?,'a.pdf','application/pdf',20,'synthetic')`), threadMessageID, threadMessageID)
	requirements.NoError(err)
	requirements.NoError(st.SetMessageMetadata(
		threadMessageID,
		sql.NullString{String: `{"author_display_name":"Example User"}`, Valid: true},
	))

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	assertions.Equal(messagesCounts{
		Sources: 1, Conversations: 1, Messages: 1,
	}, counts)
	requirements.Len(sink.conversations, 1)
	assertions.Equal("thread", sink.conversations[0].ConversationType)
	requirements.NotNil(sink.conversations[0].ParentID)
	assertions.Equal("parent", *sink.conversations[0].ParentID)
	requirements.Len(sink.messages, 1)
	assertions.True(sink.messages[0].DeletedFromSource)
	assertions.Nil(sink.messages[0].ReplyToID)
	assertions.True(sink.messages[0].Edited)
	assertions.Equal([]string{"b.pdf", "a.pdf"}, sink.messages[0].AttachmentNames)
	assertions.Equal([]store.MessageReaction{{Type: "emoji", Value: "👍"}, {Type: "emoji", Value: "❤️"}}, sink.messages[0].Reactions)
	marks, err := st.LoadMessageMarks(t.Context(), []int64{threadMessageID})
	requirements.NoError(err)
	detail := marks[threadMessageID]
	assertions.Nil(detail.ReplyToMessageID)
	assertions.Equal(sink.messages[0].Reactions, detail.Reactions)
	assertions.Equal(sink.messages[0].AttachmentNames, detail.AttachmentNames)
	assertions.True(detail.IsEdited)
	requirements.NotNil(sink.messages[0].Author)
	assertions.Equal("Example User", sink.messages[0].Author.DisplayName)
	assertions.Empty(sink.messages[0].Author.Address)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET deleted_at=NULL, deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?"), hidden)
	requirements.NoError(err)
	sink, _, err = exportRecords(t.Context(), st, messageFilter{start: start, end: start.Add(time.Hour)})
	requirements.NoError(err)
	requirements.Len(sink.messages, 2)
	for _, msg := range sink.messages {
		if msg.ID == "thread-message" {
			requirements.NotNil(msg.ReplyToID)
			assertions.Equal("hidden", *msg.ReplyToID)
		}
	}
}

func TestExportMessagesUsesClosedConversationVocabulary(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("fixture", "source")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		id      string
		rawType string
		want    string
	}{
		{"calendar", "calendar_event", "calendar"},
		{"direct", "oneOnOne", "direct_chat"},
		{"email", "email_thread", "email_thread"},
		{"group", "group_chat", "group_chat"},
		{"meeting", "meeting", "meeting"},
		{"other", "provider_specific", "other"},
	}
	for i, tc := range cases {
		conversationID := insertMessageExportConversation(
			t, st, source.ID, tc.id, "", tc.rawType, `{}`,
		)
		insertMessageExportMessage(
			t, st, source.ID, conversationID, "message-"+tc.id, "fixture",
			start.Add(time.Duration(i)*time.Minute), "", "", 0, false, false,
		)
	}

	sink, _, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	requirements.Len(sink.conversations, len(cases))
	for i, tc := range cases {
		assertions.Equal(tc.id, sink.conversations[i].ID)
		assertions.Equal(tc.want, sink.conversations[i].ConversationType)
	}
}

func TestExportMessagesNormalizesParticipantAuthor(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(
		t, st, source.ID, "conversation", "", "email_thread", `{}`,
	)
	var participantID int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO participants (email_address, display_name)
		VALUES (?, ?)
		RETURNING id
	`), "author@example.test", "Example Author").Scan(&participantID)
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	insertMessageExportMessage(
		t, st, source.ID, conversationID, "message", "email",
		start, "", "", participantID, false, false,
	)

	sink, _, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	requirements.Len(sink.messages, 1)
	requirements.NotNil(sink.messages[0].Author)
	assertions.Equal("Example Author", sink.messages[0].Author.DisplayName)
	assertions.Equal("author@example.test", sink.messages[0].Author.Address)
}

func TestExportMessagesPrefersDiscordMessageAuthorName(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "guild")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(
		t, st, source.ID, "channel", "", "channel", `{}`,
	)
	participantID := insertMessageExportParticipant(
		t, st, "user@example.test", "Stored Participant Name",
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	messageID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "message", "discord",
		start, "", "", participantID, false, false,
	)
	requirements.NoError(st.SetMessageMetadata(
		messageID,
		sql.NullString{
			String: `{"author_display_name":"Message Author Name"}`,
			Valid:  true,
		},
	))

	sink, _, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	requirements.Len(sink.messages, 1)
	requirements.NotNil(sink.messages[0].Author)
	assertions.Equal("Message Author Name", sink.messages[0].Author.DisplayName)
	assertions.Equal("user@example.test", sink.messages[0].Author.Address)
}

func TestRelayedFromAddressSurvivesContactLink(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	requirements.NoError(err)
	conversation := insertMessageExportConversation(t, st, source.ID, "thread", "", "email_thread", `{}`)
	author, err := st.EnsureParticipantByIdentifier("github", "alice", "Alice")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	id := insertMessageExportMessage(t, st, source.ID, conversation, "message", "email", start, "body", "subject", author, false, false)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed) VALUES (?, ?, 'from', ?, ?, TRUE)`), id, author, "Alice", "notifications@github.com")
	requirements.NoError(err)
	alias, err := st.EnsureParticipant("old@example.test", "Alice", "example.test")
	requirements.NoError(err)
	ordinary := insertMessageExportMessage(t, st, source.ID, conversation, "ordinary", "email", start, "body", "subject", alias, false, false)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', ?)`), ordinary, alias, "old@example.test")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'to', ?)`), ordinary, alias, "old@example.test")
	requirements.NoError(err)
	contact, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.MergeParticipants(author, contact))
	requirements.NoError(st.MergeParticipants(alias, contact))
	sink, _, err := exportRecords(t.Context(), st, messageFilter{start: start, end: start.Add(time.Hour)})
	requirements.NoError(err)
	addresses := make(map[string]string)
	for _, message := range sink.messages {
		requirements.NotNil(message.Author)
		addresses[message.ID] = message.Author.Address
	}
	assertions.Equal(map[string]string{"message": "notifications@github.com", "ordinary": "alice@example.test"}, addresses)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET size_estimate = 0`)
	requirements.NoError(err)
	for messageID, address := range map[int64]string{id: "notifications@github.com", ordinary: "alice@example.test"} {
		message, err := st.GetMessage(messageID)
		requirements.NoError(err)
		assertions.Equal("Alice <"+address+">", message.From)
		assertions.Equal(address, message.FromEmail)
		if messageID == ordinary {
			assertions.Equal([]string{"Alice <alice@example.test>"}, message.To)
		}
	}
}

func TestExportMessagesUsesLegacyFromRecipientAuthor(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(
		t, st, source.ID, "conversation", "", "email_thread", `{}`,
	)
	participantID := insertMessageExportParticipant(
		t, st, "author@example.test", "Stored Participant Name",
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	messageID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "message", "email",
		start, "", "", 0, false, false,
	)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_recipients (
			message_id, participant_id, recipient_type, display_name
		) VALUES (?, ?, 'from', ?)
	`), messageID, participantID, "Message Author Name")
	requirements.NoError(err)

	sink, _, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	requirements.Len(sink.messages, 1)
	requirements.NotNil(sink.messages[0].Author)
	assertions.Equal("Message Author Name", sink.messages[0].Author.DisplayName)
	assertions.Equal("author@example.test", sink.messages[0].Author.Address)
}

func TestExportMessagesPrefersCanonicalSenderOverStaleFromRecipient(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	conversationID := insertMessageExportConversation(
		t, st, source.ID, "conversation", "", "email_thread", `{}`,
	)
	canonicalID := insertMessageExportParticipant(
		t, st, "canonical@example.test", "Canonical Author",
	)
	staleID := insertMessageExportParticipant(
		t, st, "stale@example.test", "Stale Participant",
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	messageID := insertMessageExportMessage(
		t, st, source.ID, conversationID, "message", "email",
		start, "", "", canonicalID, false, false,
	)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_recipients (
			message_id, participant_id, recipient_type, display_name
		) VALUES (?, ?, 'from', ?)
	`), messageID, staleID, "Stale Message Author")
	requirements.NoError(err)

	sink, _, err := exportRecords(t.Context(), st, messageFilter{
		start: start,
		end:   start.Add(time.Hour),
	})
	requirements.NoError(err)
	requirements.Len(sink.messages, 1)
	requirements.NotNil(sink.messages[0].Author)
	assertions.Equal("Canonical Author", sink.messages[0].Author.DisplayName)
	assertions.Equal("canonical@example.test", sink.messages[0].Author.Address)
}

func TestExportMessagesOrdersByIdentityKey(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	gmail, err := st.GetOrCreateSource("gmail", "a@example.test")
	requirements.NoError(err)
	discord, err := st.GetOrCreateSource("discord", "z-guild")
	requirements.NoError(err)
	firstDiscord, err := st.GetOrCreateSource("discord", "a-guild")
	requirements.NoError(err)
	sources := []store.Source{*firstDiscord, *discord, *gmail}
	var conversations []int64
	for _, source := range sources {
		second := insertMessageExportConversation(t, st, source.ID, "b", "", "channel", `{}`)
		first := insertMessageExportConversation(t, st, source.ID, "a", "", "channel", `{}`)
		conversations = append(conversations, first, second)
	}

	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	const messageCount = 24
	type identity struct {
		sourceType, sourceIdentifier, conversationID, messageID string
	}
	want := make([]identity, messageCount)
	for i := range messageCount {
		source := sources[i/4/2]
		want[i] = identity{
			sourceType: source.SourceType, sourceIdentifier: source.Identifier,
			conversationID: []string{"a", "b"}[i/4%2],
			messageID:      fmt.Sprintf("message-%d-%s", i/4, []string{"z-0", "z-1", "a-0", "a-1"}[i%4]),
		}
	}
	// Interleave sources, conversations, timestamps, and message IDs on insert.
	for n := range messageCount {
		i := n * 5 % messageCount
		source := sources[i/4/2]
		insertMessageExportMessage(
			t, st, source.ID, conversations[i/4], want[i].messageID, "text",
			start.Add(time.Duration(i%4/2)*time.Minute), "", "", 0, false, false,
		)
	}

	sink, counts, err := exportRecords(t.Context(), st, messageFilter{
		start: start, end: start.Add(24 * time.Hour),
	})
	requirements.NoError(err)
	assertions.Equal(messageCount, counts.Messages)
	got := make([]identity, len(sink.messages))
	for i, message := range sink.messages {
		got[i] = identity{
			sourceType: message.SourceType, sourceIdentifier: message.SourceIdentifier,
			conversationID: message.ConversationID, messageID: message.ID,
		}
	}
	assertions.Equal(want, got)
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestExportMessagesStopsWhenSinkFails(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("text", "source")
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)

	sentinel := errors.New("write stopped")
	_, err = writeMessageRecords(t.Context(), st, messageFilter{
		start: start, end: start.Add(time.Hour), sourceIDs: []int64{source.ID},
	}, jsontext.NewEncoder(failingWriter{err: sentinel}))
	requirements.ErrorIs(err, sentinel)
}

func TestExportMessagesRejectsInvalidFilter(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	tests := []messageFilter{
		{start: start, end: start},
		{start: start, end: start.Add(time.Hour), sourceIDs: []int64{0}},
		{start: start, end: start.Add(time.Hour), messageTypes: []string{""}},
	}
	for _, filter := range tests {
		_, _, err := exportRecords(t.Context(), st, filter)
		requirements.Error(err)
	}
}

func insertMessageExportConversation(
	t *testing.T,
	st *store.Store,
	sourceID int64,
	sourceConversationID, title, conversationType, metadata string,
) int64 {
	t.Helper()
	requirements := require.New(t)
	var id int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO conversations (
			source_id, source_conversation_id, conversation_type, title
		) VALUES (?, ?, ?, ?)
		RETURNING id
	`), sourceID, sourceConversationID, conversationType, title).Scan(&id)
	requirements.NoError(err)
	requirements.NoError(st.SetConversationMetadata(
		id, sql.NullString{String: metadata, Valid: true},
	))
	return id
}

func insertMessageExportParticipant(
	t *testing.T, st *store.Store, address, displayName string,
) int64 {
	t.Helper()
	var id int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO participants (email_address, display_name)
		VALUES (?, ?)
		RETURNING id
	`), address, displayName).Scan(&id)
	require.NoError(t, err)
	return id
}

func insertMessageExportMessage(
	t *testing.T,
	st *store.Store,
	sourceID, conversationID int64,
	sourceMessageID, messageType string,
	sentAt time.Time,
	body, subject string,
	senderID int64,
	sourceDeleted, hidden bool,
) int64 {
	t.Helper()
	requirements := require.New(t)
	var sender any
	if senderID != 0 {
		sender = senderID
	}
	var deletedFromSource any
	if sourceDeleted {
		deletedFromSource = sentAt.Add(time.Hour)
	}
	var deletedAt any
	if hidden {
		deletedAt = sentAt.Add(time.Hour)
	}
	var messageID int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO messages (
			conversation_id, source_id, source_message_id, message_type,
			sent_at, received_at, sender_id, subject,
			deleted_from_source_at, deleted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id
	`), conversationID, sourceID, sourceMessageID, messageType,
		sentAt, sentAt, sender, subject, deletedFromSource, deletedAt).Scan(&messageID)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)
	`), messageID, body)
	requirements.NoError(err)
	return messageID
}

func TestExportMessagesPersonAuthorAndScope(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	requirements.NoError(err)
	alice := insertMessageExportParticipant(t, st, "alice@example.com", "Alice Observed")
	bob := insertMessageExportParticipant(t, st, "bob@example.com", "Bob Observed")
	person, _, err := st.CreatePersonFromParticipant(alice)
	requirements.NoError(err)
	name := "Alice Curated"
	_, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &name)
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for i, id := range []int64{alice, bob} {
		key := strconv.Itoa(i)
		conv := insertMessageExportConversation(t, st, source.ID, key, "Test", "email_thread", `{}`)
		insertMessageExportMessage(t, st, source.ID, conv, key, "email", start, "body", "subject", id, false, false)
	}
	filter := messageFilter{start: start, end: start.Add(time.Hour)}
	sink, _, err := exportRecords(t.Context(), st, filter)
	requirements.NoError(err)
	requirements.Len(sink.messages, 2)
	assertions.Equal(&messagesAuthorRecord{DisplayName: name, Address: "alice@example.com"}, sink.messages[0].Author)
	assertions.Equal(&messagesAuthorRecord{DisplayName: "Bob Observed", Address: "bob@example.com"}, sink.messages[1].Author)
	for _, ids := range [][]int64{{alice}, {}, {-1}} {
		filter.personScope = &personscope.Scope{ParticipantIDs: ids, Directions: []personscope.Direction{personscope.FromPerson}}
		filter.sourceIDs = []int64{source.ID}
		sink, counts, err := exportRecords(t.Context(), st, filter)
		if len(ids) > 0 && ids[0] < 0 {
			requirements.Error(err)
			assertions.Empty(sink.phases)
			continue
		}
		requirements.NoError(err)
		assertions.Equal(messagesCounts{Sources: len(ids), Conversations: len(ids), Messages: len(ids)}, counts)
	}
}

func TestExportMessagesCalendarCancellationPreservesInstructions(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("ics", "local-cal")
	requirements.NoError(err)

	ics := func(seq int, status, description string) []byte {
		return []byte(fmt.Sprintf(
			"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example//test//EN\r\n"+
				"BEGIN:VEVENT\r\nUID:visit-1@example.test\r\nDTSTAMP:20260110T090000Z\r\n"+
				"SEQUENCE:%d\r\nSTATUS:%s\r\nDTSTART:20260115T100000Z\r\nDTEND:20260115T110000Z\r\n"+
				"SUMMARY:Site visit\r\nDESCRIPTION:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
			seq, status, description,
		))
	}
	window := messageFilter{
		start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		end:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	exportJSON := func() ([]byte, messagesMessageRecord) {
		var stream bytes.Buffer
		_, err := writeMessageRecords(t.Context(), st, window, jsontext.NewEncoder(&stream))
		requirements.NoError(err)
		var msgLine []byte
		var rec messagesMessageRecord
		for line := range bytes.Lines(stream.Bytes()) {
			var kind struct {
				RecordType string `json:"record_type"`
			}
			requirements.NoError(json.Unmarshal(line, &kind))
			if kind.RecordType == "message" {
				msgLine = bytes.Clone(line)
				requirements.NoError(json.Unmarshal(line, &rec))
			}
		}
		requirements.NotEmpty(msgLine)
		return msgLine, rec
	}

	persist := func(raw []byte) {
		prepared, err := store.PrepareICalendar(raw)
		requirements.NoError(err)
		_, err = st.PersistICalendarContext(t.Context(), source.ID, prepared)
		requirements.NoError(err)
	}

	persist(ics(1, "CONFIRMED", "Report to West"))
	_, seq1 := exportJSON()
	assertions.Contains(seq1.Text, "Report to West")
	requirements.NotNil(seq1.Calendar)
	requirements.NotNil(seq1.Calendar.Status)
	assertions.Equal("confirmed", *seq1.Calendar.Status)
	requirements.NotNil(seq1.Calendar.Sequence)
	assertions.Equal(int64(1), *seq1.Calendar.Sequence)

	persist(ics(2, "CONFIRMED", "Report to East"))
	seq2Line, seq2 := exportJSON()
	assertions.Contains(seq2.Text, "Report to East")
	requirements.NotNil(seq2.Calendar)
	assertions.Equal("confirmed", *seq2.Calendar.Status)
	assertions.Equal(int64(2), *seq2.Calendar.Sequence)

	persist(ics(3, "CANCELLED", "Cancelled"))
	seq3Line, seq3 := exportJSON()
	assertions.NotEqual(string(seq2Line), string(seq3Line), "cancelled revision must differ from confirmed revision")
	assertions.Contains(seq3.Text, "Report to East", "original instructions stay intact on cancellation")
	requirements.NotNil(seq3.Calendar)
	requirements.NotNil(seq3.Calendar.Status)
	assertions.Equal("cancelled", *seq3.Calendar.Status)
	requirements.NotNil(seq3.Calendar.Sequence)
	assertions.Equal(int64(3), *seq3.Calendar.Sequence)

	// Non-calendar messages omit the calendar field.
	mailSource, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	conv := insertMessageExportConversation(t, st, mailSource.ID, "thread", "Mail", "email_thread", `{}`)
	insertMessageExportMessage(t, st, mailSource.ID, conv, "mail-1", "email", time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), "Hello", "Hi", 0, false, false)

	// Sparse all-day cancellation pulls original_start_date from calendar_events.
	sparseConv := insertMessageExportConversation(t, st, source.ID, "sparse", "Sparse", "calendar_event", `{}`)
	sparseID := insertMessageExportMessage(t, st, source.ID, sparseConv, "sparse-cancel", "calendar_event", time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC), "", "Canceled day", 0, false, false)
	requirements.NoError(st.SetMessageMetadata(sparseID, sql.NullString{String: `{"status":"cancelled","all_day":false}`, Valid: true}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO calendar_events (message_id, projection_version, content_hash, provider_event_id, kind, original_start_date, status, all_day, calendar_time_zone, recurrence_json)
		VALUES (?, 1, 'fixture', 'sparse-cancel', 'exception', '2026-01-16', 'cancelled', TRUE, 'UTC', '[]')
	`), sparseID)
	requirements.NoError(err)

	var stream bytes.Buffer
	_, err = writeMessageRecords(t.Context(), st, window, jsontext.NewEncoder(&stream))
	requirements.NoError(err)
	var sawMail, sawSparse bool
	for line := range bytes.Lines(stream.Bytes()) {
		var raw map[string]any
		requirements.NoError(json.Unmarshal(line, &raw))
		if raw["record_type"] != "message" {
			continue
		}
		switch raw["id"] {
		case "mail-1":
			sawMail = true
			assertions.NotContains(raw, "calendar")
		case "sparse-cancel":
			sawSparse = true
			cal, ok := raw["calendar"].(map[string]any)
			requirements.True(ok)
			assertions.Equal("cancelled", cal["status"])
			assertions.Equal("2026-01-16", cal["start"])
			assertions.Equal(true, cal["all_day"])
		}
	}
	assertions.True(sawMail)
	assertions.True(sawSparse)
}

func TestExportMessagesComparesOffsetTimestampsAsInstants(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("teams", "handover@example.test")
	requirements.NoError(err)
	conv := insertMessageExportConversation(t, st, source.ID, "handover-room", "Handovers", "channel", `{}`)

	plusTwo := time.FixedZone("UTC+2", 2*3600)
	utcHandover := time.Date(2026, 6, 1, 23, 30, 0, 0, time.UTC)
	offsetSameInstant := time.Date(2026, 6, 2, 1, 30, 0, 0, plusTwo)
	offsetEarlier := time.Date(2026, 6, 2, 1, 25, 0, 0, plusTwo)

	idUTC := insertMessageExportMessage(t, st, source.ID, conv, "handover-a-utc", "teams", utcHandover, "UTC handover", "", 0, false, false)
	idOffset := insertMessageExportMessage(t, st, source.ID, conv, "handover-b-offset", "teams", offsetSameInstant, "Offset handover", "", 0, false, false)
	idEarlier := insertMessageExportMessage(t, st, source.ID, conv, "handover-c-earlier", "teams", offsetEarlier, "Earlier offset handover", "", 0, false, false)

	if !st.IsPostgreSQL() {
		// Store literal RFC3339 strings with mixed UTC offsets as SQLite archives hold them.
		_, err = st.DB().ExecContext(t.Context(), `
			UPDATE messages
			SET sent_at = CASE id
				WHEN ? THEN '2026-06-01T23:30:00Z'
				WHEN ? THEN '2026-06-02T01:30:00+02:00'
				WHEN ? THEN '2026-06-02T01:25:00+02:00'
			END,
			received_at = NULL
			WHERE id IN (?, ?, ?)
		`, idUTC, idOffset, idEarlier, idUTC, idOffset, idEarlier)
		requirements.NoError(err)
	}

	june1Start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	june2Start := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	june3Start := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)

	june1, counts1, err := exportRecords(t.Context(), st, messageFilter{start: june1Start, end: june2Start})
	requirements.NoError(err)
	assertions.Equal(3, counts1.Messages)
	requirements.Len(june1.messages, 3)
	assertions.Equal([]string{"handover-c-earlier", "handover-a-utc", "handover-b-offset"}, []string{
		june1.messages[0].ID, june1.messages[1].ID, june1.messages[2].ID,
	})
	for _, msg := range june1.messages {
		assertions.False(msg.OccurredAt.Before(june1Start), "emitted timestamp must be >= start")
		assertions.True(msg.OccurredAt.Before(june2Start), "emitted timestamp must be < end")
	}

	june2, counts2, err := exportRecords(t.Context(), st, messageFilter{start: june2Start, end: june3Start})
	requirements.NoError(err)
	assertions.Zero(counts2.Messages)
	assertions.Empty(june2.messages)
}

func TestExportMessagesMarksUnsentDistinctFromSent(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	window := messageFilter{start: start, end: start.Add(time.Hour)}

	smsSrc, err := st.GetOrCreateSource("synctech_sms", "+15550000001")
	requirements.NoError(err)
	smsConv := insertMessageExportConversation(t, st, smsSrc.ID, "sms-thread", "Gate", "direct_chat", `{}`)
	mmsID := insertMessageExportMessage(t, st, smsSrc.ID, smsConv, "mms-1", "mms", start, "Meet at gate two", "", 0, false, false)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = FALSE WHERE id = ?`), mmsID)
	requirements.NoError(err)

	gmailSrc, err := st.GetOrCreateSource("gmail", "person@example.test")
	requirements.NoError(err)
	mailConv := insertMessageExportConversation(t, st, gmailSrc.ID, "mail-thread", "Drafts", "email_thread", `{}`)
	draftID := insertMessageExportMessage(t, st, gmailSrc.ID, mailConv, "mail-draft", "email", start, "Unsent draft", "Subj", 0, false, false)
	sentWithDraftLabelID := insertMessageExportMessage(t, st, gmailSrc.ID, mailConv, "mail-sent", "email", start, "Sent copy", "Subj", 0, false, false)
	draftLabel, err := st.EnsureLabel(t.Context(), gmailSrc.ID, "DRAFT", "DRAFT", "system")
	requirements.NoError(err)
	sentLabel, err := st.EnsureLabel(t.Context(), gmailSrc.ID, "SENT", "SENT", "system")
	requirements.NoError(err)
	requirements.NoError(st.AddMessageLabels(t.Context(), draftID, []int64{draftLabel}))
	requirements.NoError(st.AddMessageLabels(t.Context(), sentWithDraftLabelID, []int64{draftLabel, sentLabel}))

	first, _, err := exportRecords(t.Context(), st, window)
	requirements.NoError(err)
	unsentByID := make(map[string]bool)
	for _, msg := range first.messages {
		unsentByID[msg.ID] = msg.Unsent
	}
	assertions.Equal(map[string]bool{
		"mms-1":      true,
		"mail-draft": true,
		"mail-sent":  false,
	}, unsentByID)

	// Marking the failed MMS as sent flips unsent from true to false.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE id = ?`), mmsID)
	requirements.NoError(err)
	second, _, err := exportRecords(t.Context(), st, window)
	requirements.NoError(err)
	for _, msg := range second.messages {
		if msg.ID == "mms-1" {
			assertions.False(msg.Unsent)
		}
	}
}

func TestExportMessagesPreservesWhatsAppSequenceForTiedTimestamps(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	start := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)

	waSrc, err := st.GetOrCreateSource("whatsapp", "+15550100100")
	requirements.NoError(err)
	waConv := insertMessageExportConversation(t, st, waSrc.ID, "chat-1", "Dispatch", "direct_chat", `{}`)
	// First archived message has a lexicographically larger content hash ID than the second.
	insertMessageExportMessage(t, st, waSrc.ID, waConv, "whatsapp_txt:ffff:0", "whatsapp", start, "Hold the shipment", "", 0, false, false)
	insertMessageExportMessage(t, st, waSrc.ID, waConv, "whatsapp_txt:0000:0", "whatsapp", start, "Release the shipment", "", 0, false, false)

	// Non-WhatsApp sources still break timestamp ties by source_message_id.
	otherSrc, err := st.GetOrCreateSource("text", "other")
	requirements.NoError(err)
	otherConv := insertMessageExportConversation(t, st, otherSrc.ID, "chat-2", "Other", "direct_chat", `{}`)
	insertMessageExportMessage(t, st, otherSrc.ID, otherConv, "msg-z", "text", start, "Second by ID", "", 0, false, false)
	insertMessageExportMessage(t, st, otherSrc.ID, otherConv, "msg-a", "text", start, "First by ID", "", 0, false, false)

	sink, _, err := exportRecords(t.Context(), st, messageFilter{start: start, end: start.Add(time.Hour)})
	requirements.NoError(err)
	var waTexts, otherIDs []string
	for _, msg := range sink.messages {
		switch msg.SourceType {
		case "whatsapp":
			waTexts = append(waTexts, msg.Text)
		case "text":
			otherIDs = append(otherIDs, msg.ID)
		}
	}
	assertions.Equal([]string{"Hold the shipment", "Release the shipment"}, waTexts)
	assertions.Equal([]string{"msg-a", "msg-z"}, otherIDs)
}
