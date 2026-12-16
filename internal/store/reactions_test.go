package store_test

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestReplaceParticipantReactions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSourceContext(ctx, "discord", "200")
	require.NoError(err)
	conversation, err := st.EnsureConversationWithType(source.ID, "300", "channel", "Example")
	require.NoError(err)
	message := insertStoreTestMessage(t, st, source.ID, conversation, "101")
	last := insertStoreTestMessage(t, st, source.ID, conversation, "601")
	other, err := st.GetOrCreateSourceContext(ctx, "discord", "201")
	require.NoError(err)
	otherConversation, err := st.EnsureConversationWithType(other.ID, "301", "channel", "Other")
	require.NoError(err)
	otherMessage := insertStoreTestMessage(t, st, other.ID, otherConversation, "101")
	a, err := st.EnsureParticipantByIdentifierContext(ctx, "discord_user_id", "700", "")
	require.NoError(err)
	b, err := st.EnsureParticipantByIdentifierContext(ctx, "discord_user_id", "701", "")
	require.NoError(err)
	require.NoError(st.ReplaceReactionsContext(ctx, message, []store.ReactionRef{
		{ParticipantID: a, Type: "emoji", Value: "👍"},
		{ParticipantID: a, Type: "emoji", Value: "party:401"},
		{ParticipantID: a, Type: "emoji", Value: "🔥"},
		{ParticipantID: a, Type: "like", Value: "like"},
		{ParticipantID: b, Type: "emoji", Value: "🎉"},
	}))
	require.NoError(st.UpsertReaction(ctx, last, a, "emoji", "👀", time.Now()))
	require.NoError(st.UpsertReaction(ctx, otherMessage, a, "emoji", "⭐", time.Now()))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE reactions SET removed_at = ? WHERE message_id = ? AND reaction_value = ?`), time.Now(), message, "🔥")
	require.NoError(err)
	ids := make([]string, 501) // The last message falls in the second query chunk.
	for i := range ids {
		ids[i] = strconv.Itoa(101 + i)
	}
	values := func(participant int64) map[string][]string {
		t.Helper()
		got, err := st.ParticipantReactionValuesContext(ctx, source.ID, participant, ids)
		require.NoError(err)
		return got
	}
	assert.Equal(map[string][]string{"101": {"party:401", "👍"}, "601": {"👀"}}, values(a))
	require.Error(st.ReplaceParticipantReactionsContext(ctx, message, 0, nil))
	require.Error(st.ReplaceParticipantReactionsContext(ctx, message, a, []store.ReactionRef{
		{ParticipantID: b, Type: "emoji", Value: "🔥"},
	}))
	run, err := st.StartSyncContext(ctx, source.ID, "discord")
	require.NoError(err)
	scoped := st.ScopedToSync(source.ID, run)
	require.ErrorContains(scoped.ReplaceParticipantReactionsContext(ctx, otherMessage, a, nil), "scoped to source")
	require.NoError(scoped.ReplaceParticipantReactionsContext(ctx, message, a, []store.ReactionRef{
		{ParticipantID: a, Type: "emoji", Value: "🔥"},
	}))
	assert.Equal(map[string][]string{"101": {"🔥"}, "601": {"👀"}}, values(a))
	require.NoError(scoped.ReplaceParticipantReactionsContext(ctx, message, a, nil))
	assert.Equal(map[string][]string{"601": {"👀"}}, values(a))
	assert.Equal(map[string][]string{"101": {"🎉"}}, values(b))
}

func TestReplaceReactionsPreservesKnownTimestampAndStoresUnknownAsNull(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("inline", "api.inline.chat:user:42")
	requires.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat:123", "group_chat", "Example group")
	requires.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "chat:123:message:7")
	participantID, err := st.EnsureParticipantByIdentifier("inline", "api.inline.chat:user:99", "Example participant")
	requires.NoError(err)
	known := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	requires.NoError(st.ReplaceReactions(messageID, []store.ReactionRef{
		{ParticipantID: participantID, Type: "emoji", Value: "👍", CreatedAt: known},
		{ParticipantID: participantID, Type: "emoji", Value: "👀"},
	}))
	var gotKnown, gotUnknown sql.NullTime
	requires.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT created_at FROM reactions WHERE message_id = ? AND reaction_value = ?`), messageID, "👍").Scan(&gotKnown))
	requires.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT created_at FROM reactions WHERE message_id = ? AND reaction_value = ?`), messageID, "👀").Scan(&gotUnknown))
	requires.True(gotKnown.Valid)
	assertions.Equal(known, gotKnown.Time.UTC())
	assertions.False(gotUnknown.Valid, "a source without reaction time must not fabricate one")

	updated := known.Add(24 * time.Hour)
	requires.NoError(st.ReplaceReactions(messageID, []store.ReactionRef{
		{ParticipantID: participantID, Type: "emoji", Value: "👍", CreatedAt: updated},
		{ParticipantID: participantID, Type: "emoji", Value: "👀"},
	}))
	requires.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT created_at FROM reactions WHERE message_id = ? AND reaction_value = ?`), messageID, "👍").Scan(&gotKnown))
	requires.True(gotKnown.Valid)
	assertions.Equal(updated, gotKnown.Time.UTC())
}

func TestReplaceReactionsRestoresRemovedReaction(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("inline", "api.inline.chat:user:42")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat:123", "group_chat", "Example group")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "chat:123:message:7")
	participantID, err := st.EnsureParticipantByIdentifier("inline", "api.inline.chat:user:99", "Example participant")
	require.NoError(err)
	known := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	reactions := []store.ReactionRef{{ParticipantID: participantID, Type: "emoji", Value: "👍", CreatedAt: known}}
	require.NoError(st.ReplaceReactions(messageID, reactions))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE reactions SET removed_at = ? WHERE message_id = ?`), known.Add(time.Hour), messageID)
	require.NoError(err)

	// The source snapshot includes the reaction again with its original time.
	require.NoError(st.ReplaceReactions(messageID, reactions))
	var createdAt, removedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT created_at, removed_at FROM reactions WHERE message_id = ?`), messageID).Scan(&createdAt, &removedAt))
	require.True(createdAt.Valid)
	assert.Equal(known, createdAt.Time.UTC())
	assert.False(removedAt.Valid, "a reaction in the current snapshot is active")
}

func TestReplaceReactionsAndMetadataRollback(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("inline", "fixture")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat:123", "group_chat", "Example group")
	require.NoError(t, err)
	id := insertStoreTestMessage(t, st, source.ID, conversationID, "message:1")
	participantID, err := st.EnsureParticipantByIdentifier("inline", "example:user", "Example participant")
	require.NoError(t, err)
	original := sql.NullString{String: `{"unrelated":true}`, Valid: true}
	require.NoError(t, st.SetMessageMetadata(id, original))
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_tapback BEFORE INSERT ON reactions BEGIN SELECT RAISE(ABORT, 'injected reaction failure'); END`)
	require.NoError(t, err)
	err = st.ReplaceReactionsAndMetadataContext(t.Context(), id, []store.ReactionRef{{ParticipantID: participantID, Type: "tapback", Value: "love"}}, sql.NullString{String: `{"evidence":true}`, Valid: true})
	require.ErrorContains(t, err, "injected reaction failure")
	metadata, err := st.GetMessageMetadataContext(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, original, metadata)
	reactions, err := st.MessageReactionsBatchContext(t.Context(), []int64{id})
	require.NoError(t, err)
	assert.Empty(t, reactions[id])
}
