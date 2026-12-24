package store_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// unindexableText returns text that is too long for a PostgreSQL index entry
// and does not compress to fit.
func unindexableText(seed string) string {
	var out strings.Builder
	for i := range 125 {
		digest := sha256.Sum256([]byte(seed + strconv.Itoa(i)))
		out.WriteString(hex.EncodeToString(digest[:]))
	}
	return out.String()
}

func TestPersistMessageWithTextPostgresCannotStore(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run("batch="+strconv.FormatBool(batch), func(t *testing.T) {
			check, req := assert.New(t), require.New(t)
			f := storetest.New(t)
			participant := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
			message := func(id string) *store.MessagePersistData {
				odd := func(s string) sql.NullString { return sql.NullString{String: s + "\x00\xff", Valid: true} }
				return &store.MessagePersistData{
					Message: &store.Message{
						SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: id, MessageType: "matrix",
						Subject: odd("subject"), Snippet: odd("snippet"),
					},
					BodyText: odd("body"), BodyHTML: odd("html"), RawMIME: []byte("raw\x00\xff"), RawFormat: "test",
					Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{participant},
						DisplayNames: []string{"Alice\x00"}, EmailAddresses: []string{""}}},
					Reactions:      &[]store.ReactionRef{{ParticipantID: participant, Type: "emoji", Value: "+1\x00"}},
					FTS:            &store.FTSDoc{Subject: "subject\x00", Body: "body\x00\xff"},
					PreserveLabels: true,
				}
			}
			ids := []string{"one\x00", "two\xff"}
			persist := func() []int64 {
				if batch {
					saved, err := f.Store.PersistMessagesContext(t.Context(), []*store.MessagePersistData{message(ids[0]), message(ids[1])})
					req.NoError(err)
					return saved
				}
				saved := make([]int64, len(ids))
				for i, id := range ids {
					var err error
					saved[i], err = f.Store.PersistMessageContext(t.Context(), message(id))
					req.NoError(err)
				}
				return saved
			}
			revision := func(id int64) (n int64) {
				req.NoError(f.Store.DB().QueryRowContext(t.Context(),
					f.Store.Rebind(`SELECT embedding_revision FROM messages WHERE id = ?`), id).Scan(&n))
				return n
			}

			first := persist()
			before := revision(first[0])
			check.Equal(first, persist(), "a second sync must find the same messages")
			check.Equal(before, revision(first[0]), "an unchanged body must not look edited")

			existing, err := f.Store.MessageExistsBatch(f.Source.ID, ids)
			req.NoError(err)
			for i, id := range ids {
				check.Equal(first[i], existing[id], "a message is found by the ID its source gave it")
			}

			raw, err := f.Store.GetMessageRaw(first[0])
			req.NoError(err)
			check.Equal([]byte("raw\x00\xff"), raw, "the raw payload keeps its exact bytes")

			req.NoError(f.Store.SetMessageMetadata(first[0], sql.NullString{String: `{"title":"a\u0000b"}`, Valid: true}))
		})
	}
}

func TestEnsureConversationWithOversizedThreadKey(t *testing.T) {
	check, req := assert.New(t), require.New(t)
	f := storetest.New(t)
	ensure := func(key string) int64 {
		id, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, key, "Subject")
		req.NoError(err)
		return id
	}
	first := ensure(unindexableText("a"))
	check.Equal(first, ensure(unindexableText("a")), "replies must join the same thread")
	check.NotEqual(first, ensure(unindexableText("b")))

	// A shorter key was always storable, so it must not change.
	long := unindexableText("c")[:2600]
	id := ensure(long)
	var stored string
	req.NoError(f.Store.DB().QueryRowContext(t.Context(),
		f.Store.Rebind(`SELECT source_conversation_id FROM conversations WHERE id = ?`), id).Scan(&stored))
	check.Equal(long, stored)
}

func TestPersistMessageJoinsConversationWithOversizedThreadKey(t *testing.T) {
	req := require.New(t)
	f := storetest.New(t)
	key := unindexableText("thread")
	conversation, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, key, "Subject")
	req.NoError(err)
	id, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message:      &store.Message{SourceID: f.Source.ID, SourceMessageID: "moved", MessageType: "email"},
		Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "email_thread", Title: "Subject"},
	})
	req.NoError(err)
	target, err := f.Store.GetMessageRelationTarget(t.Context(), id)
	req.NoError(err)
	assert.Equal(t, conversation, target.ConversationID)
}

func TestReplaceReactionsKeepsReactionWithUnstorableText(t *testing.T) {
	req := require.New(t)
	f := storetest.New(t)
	messageID := f.CreateMessage("reacted")
	participant := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	for range 3 {
		req.NoError(f.Store.ReplaceReactionsContext(t.Context(), messageID,
			[]store.ReactionRef{{ParticipantID: participant, Type: "emoji", Value: "ok\x00"}}))
		stored, err := f.Store.MessageReactionsBatchContext(t.Context(), []int64{messageID})
		req.NoError(err)
		req.Len(stored[messageID], 1)
	}
}

func TestRepeatedBodyWithUnstorableTextIsNoChange(t *testing.T) {
	f := storetest.New(t)
	id := f.CreateMessage("odd-body")
	text := sql.NullString{String: "before\x00after", Valid: true}
	html := sql.NullString{String: "<p>before\x00after</p>", Valid: true}
	revision := func() (value int64) {
		t.Helper()
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
			`SELECT COALESCE(embedding_revision, 0) FROM messages WHERE id = ?`), id).Scan(&value))
		return value
	}
	require.NoError(t, f.Store.UpsertMessageBodyContext(t.Context(), id, text, html))
	first := revision()
	require.NoError(t, f.Store.UpsertMessageBodyContext(t.Context(), id, text, html))
	assert.Equal(t, first, revision(), "the same body does not invalidate the embeddings")
	text.String += "!"
	require.NoError(t, f.Store.UpsertMessageBodyContext(t.Context(), id, text, html))
	assert.Greater(t, revision(), first)
}

func TestLookupsReturnTheRequestedID(t *testing.T) {
	check, req := assert.New(t), require.New(t)
	ctx := t.Context()
	f := storetest.New(t)
	const messageID, chatID = "message\x00one", "chat\x00one"
	chat, err := f.Store.EnsureConversation(ctx, f.Source.ID, chatID, "Lunch")
	req.NoError(err)
	id, err := f.Store.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.Source.ID, ConversationID: chat, SourceMessageID: messageID, MessageType: "beeper",
		},
		RawMIME: []byte("raw"), RawFormat: "test",
	})
	req.NoError(err)

	stored, err := f.Store.StoredMessagesContext(ctx, f.Source.ID, "test", []string{messageID})
	req.NoError(err)
	check.Len(stored, 1, "a caller that counts the entries sees one message")
	check.Equal(id, stored[messageID].ID)
	withRaw, err := f.Store.MessageExistsWithRawBatch(f.Source.ID, []string{messageID})
	req.NoError(err)
	check.Equal(id, withRaw[messageID])
	rawMetadata, err := f.Store.MessageMetadataWithRawBatch(ctx, f.Source.ID, []string{messageID})
	req.NoError(err)
	check.Equal(id, rawMetadata[messageID].ID)
	metadata, err := f.Store.MessageMetadataBatch(ctx, f.Source.ID, []string{messageID})
	req.NoError(err)
	check.Equal(id, metadata[messageID].ID)
	archived, err := f.Store.ArchivedSourceMessageIDs(ctx, f.Source.ID, []string{messageID})
	req.NoError(err)
	check.Contains(archived, messageID)
	titles, err := f.Store.ConversationTitlesBatchContext(ctx, f.Source.ID, []string{chatID})
	req.NoError(err)
	check.Equal("Lunch", titles[chatID])
	chats, err := f.Store.ConversationMetadataBatch(f.Source.ID, []string{chatID})
	req.NoError(err)
	check.Contains(chats, chatID)

	gone, err := f.Store.ReconcileSourceMessageSnapshot(ctx, f.Source.ID, map[string]struct{}{messageID: {}})
	req.NoError(err)
	check.Zero(gone, "the message is still at its source")

	req.NoError(f.Store.MarkMessageDeleted(f.Source.ID, messageID))
	marked, err := f.Store.MarkedSourceMessageIDsBatchContext(ctx, f.Source.ID, []string{messageID})
	req.NoError(err)
	check.Contains(marked, messageID)
}

func TestPersistMessageWithLongestStorableMessageID(t *testing.T) {
	f := storetest.New(t)
	// Hashes do not compress, so the index entry has the full length.
	longest := unindexableText("id")[:2600]
	require.Equal(t, longest, mime.StorableMessageID(longest))
	require.Empty(t, mime.StorableMessageID(longest+"a"))
	_, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{
		SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: "long-id", MessageType: "email",
		RFC822MessageID: sql.NullString{String: longest, Valid: true},
	}})
	require.NoError(t, err)
}
