package messagetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersistMessageAttachmentsAndReactions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	pid := f.EnsureParticipant("reactor@example.com", "Reactor", "example.com")
	reactions := []store.ReactionRef{{ParticipantID: pid, Type: "emoji", Value: "👍", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}
	data := &store.MessagePersistData{
		Message:     &store.Message{SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: "snapshot", MessageType: "signal", PreserveAttachmentStats: true},
		BodyText:    sql.NullString{String: "Original text", Valid: true},
		Attachments: []store.AttachmentWrite{{Filename: "photo.jpg", MIMEType: "image/jpeg", ContentHash: "photo-hash", StoragePath: "photo.jpg", Size: 11, SourcePartKey: "signal:attachment:photo-hash:0"}},
		Reactions:   &reactions,
	}
	id, err := f.Store.PersistMessageContext(t.Context(), data)
	require.NoError(err)
	assert.Equal(int64(1), data.ReactionsAdded)
	original, err := f.Store.GetMessage(id)
	require.NoError(err)
	require.Len(original.Attachments, 1)
	assert.Equal("photo.jpg", original.Attachments[0].Filename)
	assert.True(original.HasAttachments)
	var attachmentCount int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT attachment_count FROM messages WHERE id = ?`), id).Scan(&attachmentCount))
	assert.Equal(1, attachmentCount)
	readReactions := func() []string {
		t.Helper()
		rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`SELECT reaction_value FROM reactions WHERE message_id = ? ORDER BY reaction_value`), id)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		values := []string{}
		for rows.Next() {
			var value string
			require.NoError(rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(rows.Err())
		return values
	}
	assert.Equal([]string{"👍"}, readReactions())
	// A new timestamp must not count the same reaction as newly added.
	reactions[0].CreatedAt = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	_, err = f.Store.PersistMessageContext(t.Context(), data)
	require.NoError(err)
	assert.Zero(data.ReactionsAdded)

	// A reaction failure must roll back text and attachment additions together.
	data.BodyText.String = "Failed replacement"
	data.Attachments = []store.AttachmentWrite{{Filename: "new.jpg", MIMEType: "image/jpeg", ContentHash: "new-hash", StoragePath: "new.jpg", SourcePartKey: "signal:attachment:new:0"}}
	query := `CREATE TRIGGER fail_reaction_snapshot BEFORE INSERT ON reactions BEGIN SELECT RAISE(ABORT, 'reaction failure'); END`
	if f.Store.IsPostgreSQL() {
		_, err := f.Store.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_reaction_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'reaction failure'; END $$`)
		require.NoError(err)
		query = `CREATE TRIGGER fail_reaction_snapshot BEFORE INSERT ON reactions FOR EACH ROW EXECUTE FUNCTION fail_reaction_snapshot()`
	}
	_, err = f.Store.DB().ExecContext(t.Context(), query)
	require.NoError(err)
	reactions = []store.ReactionRef{{ParticipantID: pid, Type: "emoji", Value: "x"}}
	_, err = f.Store.PersistMessageContext(t.Context(), data)
	require.ErrorContains(err, "reaction failure")
	body, err := f.Store.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Original text", body)
	unchanged, err := f.Store.GetMessage(id)
	require.NoError(err)
	assert.Equal(original.Attachments, unchanged.Attachments)
	assert.Equal([]string{"👍"}, readReactions())

	data.BodyText.String = "Updated text"
	data.Attachments = nil
	data.Reactions = nil
	_, err = f.Store.PersistMessageContext(t.Context(), data)
	require.NoError(err)
	assert.Equal([]string{"👍"}, readReactions())
	final, err := f.Store.GetMessage(id)
	require.NoError(err)
	assert.Equal(original.Attachments, final.Attachments)
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT attachment_count FROM messages WHERE id = ?`), id).Scan(&attachmentCount))
	assert.Equal(1, attachmentCount)

	// A supplied empty snapshot clears reactions; a nil pointer leaves them.
	reactions = nil
	data.Reactions = &reactions
	_, err = f.Store.PersistMessageContext(t.Context(), data)
	require.NoError(err)
	assert.Empty(readReactions())
}

func TestPersistMessageIndexStoredFTS(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	recipientID := f.EnsureParticipant("indexstored@example.com", "Indexed Recipient", "example.com")
	data := &store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.Source.ID, ConversationID: f.ConvID,
			SourceMessageID: "indexed-stored-fts", MessageType: "signal",
		},
		BodyText: sql.NullString{String: "atomicsearchbody", Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "to", ParticipantIDs: []int64{recipientID}, DisplayNames: []string{"Indexed Recipient"}},
		},
		IndexStoredFTS: true,
	}
	id, err := f.Store.PersistMessageContext(t.Context(), data)
	require.NoError(err)
	messages, total, err := f.Store.SearchMessages("indexstored atomicsearchbody", 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(messages, 1)
	assert.Equal(id, messages[0].ID)
}
