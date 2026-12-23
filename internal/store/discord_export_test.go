package store_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDiscordExportReturnsBoundedStableHistory(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "guild-1")
	require.NoError(err)
	other, err := st.GetOrCreateSource("discord", "guild-2")
	require.NoError(err)

	insertDiscordExportConversation(t, st, source.ID, "200", "later", `{"guild_id":"guild-1","discord_channel_type":11,"parent_channel_id":"20","thread":{"archived":true}}`)
	firstConversation := insertDiscordExportConversation(t, st, source.ID, "100", "general", `{"guild_id":"guild-1","discord_channel_type":0}`)
	otherConversation := insertDiscordExportConversation(t, st, other.ID, "100", "other", `{"guild_id":"guild-2","discord_channel_type":0}`)

	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	insertDiscordExportMessage(t, st, source.ID, firstConversation, "1001", start, "https://x.test/Title_(film) [link](https://x.test/A_(book)) (see https://x.test) [https://a.test](https://b.test)", "bob", true, false)
	insertDiscordExportMessage(t, st, source.ID, firstConversation, "1000", start, "Full rendered body https://example.test/a", "alice", false, false)
	insertDiscordExportMessage(t, st, source.ID, firstConversation, "0999", start.Add(-time.Nanosecond), "before", "alice", false, false)
	insertDiscordExportMessage(t, st, source.ID, firstConversation, "1002", end, "at end", "alice", false, false)
	insertDiscordExportMessage(t, st, source.ID, firstConversation, "1003", start.Add(time.Hour), "dedup hidden", "alice", false, true)
	insertDiscordExportMessage(t, st, other.ID, otherConversation, "1000", start, "other source", "mallory", false, false)

	got, err := st.DiscordExport(t.Context(), source.ID, start, end)
	require.NoError(err)
	require.Len(got, 2)
	assert.Equal([]string{"100", "200"}, []string{got[0].ID, got[1].ID})
	require.Len(got[0].Messages, 2)
	assert.Equal([]string{"1000", "1001"}, []string{got[0].Messages[0].ID, got[0].Messages[1].ID})
	assert.Equal("Full rendered body https://example.test/a", got[0].Messages[0].Content)
	assert.Equal("alice", got[0].Messages[0].AuthorHandle)
	assert.Equal([]string{"https://example.test/a"}, got[0].Messages[0].URLs)
	assert.Equal([]string{"https://x.test/Title_(film)", "https://x.test/A_(book)", "https://x.test", "https://a.test", "https://b.test"}, got[0].Messages[1].URLs)
	assert.True(got[0].Messages[1].Deleted)
	assert.Equal("channel", got[0].Kind)
	assert.False(got[0].Archived)
	assert.Equal("thread", got[1].Kind)
	assert.True(got[1].Archived)
	assert.Equal("20", got[1].ParentID)
}

func TestDiscordExportPagesMetadataAndLoadsBodiesByPrimaryKey(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "guild")
	requirements.NoError(err)
	conversationID := insertDiscordExportConversation(
		t, st, source.ID, "100", "general", `{"discord_channel_type":0}`,
	)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	const messageCount = 257
	for i := range messageCount {
		insertDiscordExportMessage(
			t, st, source.ID, conversationID, fmt.Sprintf("message-%03d", i), start,
			fmt.Sprintf("Full body %03d", i), "alice", false, false,
		)
	}

	store.ConfigureSQLLogging(store.SQLLogOptions{FullTrace: true})
	t.Cleanup(func() { store.ConfigureSQLLogging(store.SQLLogOptions{}) })
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(
		&logs, &slog.HandlerOptions{Level: slog.LevelDebug},
	)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	got, err := st.DiscordExport(
		t.Context(), source.ID, start, start.Add(time.Hour),
	)
	requirements.NoError(err)
	requirements.Len(got, 1)
	requirements.Len(got[0].Messages, messageCount)
	requirements.Equal("Full body 000", got[0].Messages[0].Content)
	requirements.Equal("Full body 256", got[0].Messages[messageCount-1].Content)

	var messageSelectionStatements []string
	var bodyLookupStatements []string
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		requirements.NoError(json.Unmarshal([]byte(line), &record))
		statement, _ := record["stmt"].(string)
		if strings.Contains(statement, "FROM messages m") {
			messageSelectionStatements = append(messageSelectionStatements, statement)
		}
		if strings.Contains(statement, "FROM message_bodies") {
			bodyLookupStatements = append(bodyLookupStatements, statement)
		}
	}
	requirements.Len(messageSelectionStatements, 2)
	for _, statement := range messageSelectionStatements {
		requirements.NotContains(statement, "message_bodies")
	}
	requirements.Len(bodyLookupStatements, messageCount)
	requirements.Contains(bodyLookupStatements[0], "WHERE message_id =")
}

func insertDiscordExportConversation(
	t *testing.T, st *store.Store, sourceID int64, id, name, metadata string,
) int64 {
	t.Helper()
	var conversationID int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO conversations (
			source_id, source_conversation_id, conversation_type, title
		) VALUES (?, ?, 'channel', ?)
		RETURNING id
	`), sourceID, id, name).Scan(&conversationID)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMetadata(
		conversationID,
		sql.NullString{String: metadata, Valid: true},
	))
	return conversationID
}

func insertDiscordExportMessage(
	t *testing.T,
	st *store.Store,
	sourceID, conversationID int64,
	id string,
	sentAt time.Time,
	body, author string,
	sourceDeleted, hidden bool,
) {
	t.Helper()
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
			sent_at, received_at, deleted_from_source_at, deleted_at
		) VALUES (?, ?, ?, 'discord', ?, ?, ?, ?)
		RETURNING id
	`), conversationID, sourceID, id, sentAt, sentAt,
		deletedFromSource, deletedAt).Scan(&messageID)
	require.NoError(t, err)
	require.NoError(t, st.SetMessageMetadata(
		messageID,
		sql.NullString{
			String: `{"author_display_name":"` + author + `"}`,
			Valid:  true,
		},
	))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)
	`), messageID, body)
	require.NoError(t, err)
}
