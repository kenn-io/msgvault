package indextest

import (
	"database/sql"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestConversationPolicyEmbeddingScanCoverageAndHydration(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, policyErr := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, policyErr)
	src, err := s.GetOrCreateSource("beeper", "embedding-policy")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), src.ID, "room", "Room")
	requirements.NoError(err)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper"})
	requirements.NoError(err)
	ids, err := s.ScanForEmbedding(t.Context(), 1, 0, 100)
	requirements.NoError(err)
	assertions.Empty(ids)
	live, stamped, _, _, err := s.CoverageCounts(t.Context(), 1)
	requirements.NoError(err)
	assertions.Zero(live)
	assertions.Zero(stamped)
	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{id}, 1))
	var stamp any
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), id).Scan(&stamp))
	assertions.Nil(stamp, "cold messages cannot be stamped covered")
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	ids, err = s.ScanForEmbedding(t.Context(), 1, 0, 100)
	requirements.NoError(err)
	assertions.Equal([]int64{id}, ids)
}

func TestColdRoomRecipientDoesNotInvalidateSharedContext(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(strconv.FormatBool(batch), func(t *testing.T) {
			s := testutil.NewTestStore(t)
			if batch && !s.IsPostgreSQL() {
				t.Skip("PostgreSQL batch persistence")
			}
			require.NoError(t, s.EnableEmbeddingChangeJournal(t.Context()))
			source, err := s.GetOrCreateSource("beeper", "cold-recipient-context")
			require.NoError(t, err)
			cold, err := s.EnsureConversation(t.Context(), source.ID, "cold", "Cold")
			require.NoError(t, err)
			target, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
			require.NoError(t, err)
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "cold", conversationpolicy.Cold))
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))
			participant, err := s.EnsureParticipant("shared@example.test", "Shared", "example.test")
			require.NoError(t, err)
			require.NoError(t, s.EnsureConversationParticipantContext(t.Context(), target, participant, "member"))
			message, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper"})
			require.NoError(t, err)
			require.NoError(t, s.UpsertMessageBodyContext(t.Context(), message, sql.NullString{String: "Text", Valid: true}, sql.NullString{}))
			require.NoError(t, s.SetEmbedGen(t.Context(), []int64{message}, 37))
			recipient := store.RecipientSet{Type: "mention", ParticipantIDs: []int64{participant}, DisplayNames: []string{"Shared"}}
			sequence := latestEmbeddingChangeSequence(t, s)
			if batch {
				messages := []*store.MessagePersistData{
					{Message: &store.Message{SourceID: source.ID, ConversationID: cold, SourceMessageID: "first", MessageType: "beeper"}, PreserveLabels: true, Recipients: []store.RecipientSet{recipient}},
					{Message: &store.Message{SourceID: source.ID, ConversationID: cold, SourceMessageID: "second", MessageType: "beeper"}, PreserveLabels: true},
				}
				require.True(t, s.CanBatchPersistMessages(messages))
				_, err = s.PersistMessagesContext(t.Context(), messages)
			} else {
				var id int64
				id, err = s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: cold, SourceMessageID: "envelope", MessageType: "beeper"})
				require.NoError(t, err)
				err = s.ReplaceMessageRecipientSetContext(t.Context(), id, recipient)
			}
			require.NoError(t, err)
			changes := embeddingChangesAfter(t, s, sequence)
			assert.False(t, slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
				return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == target
			}), "cold recipient evidence must not schedule the shared room")
			var generation sql.NullInt64
			require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), message).Scan(&generation))
			assert.True(t, generation.Valid, "cold recipient evidence must not invalidate the shared room")
		})
	}
}

func TestPostgresBatchRecipientInvalidatesSharedContext(t *testing.T) {
	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL batch persistence")
	}
	require.NoError(t, s.EnableEmbeddingChangeJournal(t.Context()))
	source, err := s.GetOrCreateSource("beeper", "batch-recipient-context")
	require.NoError(t, err)
	changed, err := s.EnsureConversation(t.Context(), source.ID, "batch-changed", "Changed")
	require.NoError(t, err)
	target, err := s.EnsureConversation(t.Context(), source.ID, "batch-target", "Target")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "batch-changed", conversationpolicy.Full))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "batch-target", conversationpolicy.Full))
	participant, err := s.EnsureParticipant("shared@example.test", "Shared", "example.test")
	require.NoError(t, err)
	require.NoError(t, s.EnsureConversationParticipantContext(t.Context(), target, participant, "member"))
	message, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper"})
	require.NoError(t, err)
	require.NoError(t, s.UpsertMessageBodyContext(t.Context(), message, sql.NullString{String: "Text", Valid: true}, sql.NullString{}))
	require.NoError(t, s.SetEmbedGen(t.Context(), []int64{message}, 37))
	batch := []*store.MessagePersistData{
		{Message: &store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "first", MessageType: "beeper"}, PreserveLabels: true, Recipients: []store.RecipientSet{{Type: "mention", ParticipantIDs: []int64{participant}, DisplayNames: []string{"Shared"}}}},
		{Message: &store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "second", MessageType: "beeper"}, PreserveLabels: true},
	}
	require.True(t, s.CanBatchPersistMessages(batch))
	sequence := latestEmbeddingChangeSequence(t, s)
	_, err = s.PersistMessagesContext(t.Context(), batch)
	require.NoError(t, err)
	changes := embeddingChangesAfter(t, s, sequence)
	assert.True(t, slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == target
	}), "batch recipient support must schedule the shared room")
	var generation sql.NullInt64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), message).Scan(&generation))
	assert.False(t, generation.Valid, "batch recipient support must invalidate the old context")
}

func TestRecipientEnvelopeInvalidatesSharedParticipantContext(t *testing.T) {
	s := testutil.NewTestStore(t)
	require.NoError(t, s.EnableEmbeddingChangeJournal(t.Context()))
	source, err := s.GetOrCreateSource("beeper", "recipient-context")
	require.NoError(t, err)
	changed, err := s.EnsureConversation(t.Context(), source.ID, "changed", "Changed")
	require.NoError(t, err)
	target, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Full))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))
	participant, err := s.EnsureParticipant("shared@example.test", "Shared", "example.test")
	require.NoError(t, err)
	require.NoError(t, s.EnsureConversationParticipantContext(t.Context(), target, participant, "member"))
	message, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper"})
	require.NoError(t, err)
	require.NoError(t, s.UpsertMessageBodyContext(t.Context(), message, sql.NullString{String: "Text", Valid: true}, sql.NullString{}))
	require.NoError(t, s.SetEmbedGen(t.Context(), []int64{message}, 37))
	envelope, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "envelope", MessageType: "beeper"})
	require.NoError(t, err)
	sequence := latestEmbeddingChangeSequence(t, s)
	require.NoError(t, s.ReplaceMessageRecipientsContext(t.Context(), envelope, "to", []int64{participant}, []string{"Shared"}))
	rebuildsTarget := func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == target
	}
	changes := embeddingChangesAfter(t, s, sequence)
	assert.True(t, slices.ContainsFunc(changes, rebuildsTarget), "the shared room needs a rebuild after its participant's envelope changes")
	var generation sql.NullInt64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), message).Scan(&generation))
	assert.False(t, generation.Valid, "the previous context must be invalidated")
	require.NoError(t, s.SetEmbedGen(t.Context(), []int64{message}, 37))
	duplicate, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "duplicate-envelope", MessageType: "beeper"})
	require.NoError(t, err)
	sequence = latestEmbeddingChangeSequence(t, s)
	require.NoError(t, s.ReplaceMessageRecipientsContext(t.Context(), duplicate, "to", []int64{participant}, []string{"Shared"}))
	changes = embeddingChangesAfter(t, s, sequence)
	assert.False(t, slices.ContainsFunc(changes, rebuildsTarget), "duplicate support should not schedule a rebuild")
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), message).Scan(&generation))
	assert.True(t, generation.Valid, "duplicate support should not invalidate context")

	require.NoError(t, s.MarkMessagesDeletedBatch(t.Context(), source.ID, []string{"envelope", "duplicate-envelope"}))
	replacement, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "replacement-envelope", MessageType: "beeper"})
	require.NoError(t, err)
	sequence = latestEmbeddingChangeSequence(t, s)
	require.NoError(t, s.ReplaceMessageRecipientsContext(t.Context(), replacement, "to", []int64{participant}, []string{"Shared"}))
	changes = embeddingChangesAfter(t, s, sequence)
	assert.True(t, slices.ContainsFunc(changes, rebuildsTarget), "deleted messages should not count as support for the name")
}

func TestRecipientEnvelopeKeepsBodylessRoomStamped(t *testing.T) {
	s := testutil.NewTestStore(t)
	require.NoError(t, s.EnableEmbeddingChangeJournal(t.Context()))
	source, err := s.GetOrCreateSource("beeper", "recipient-bodyless")
	require.NoError(t, err)
	changed, err := s.EnsureConversation(t.Context(), source.ID, "changed", "Changed")
	require.NoError(t, err)
	target, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Full))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))
	participant, err := s.EnsureParticipant("shared@example.test", "Shared", "example.test")
	require.NoError(t, err)
	require.NoError(t, s.EnsureConversationParticipantContext(t.Context(), target, participant, "member"))
	message, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper"})
	require.NoError(t, err)
	require.NoError(t, s.SetEmbedGen(t.Context(), []int64{message}, 37))
	envelope, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: changed, SourceMessageID: "envelope", MessageType: "beeper"})
	require.NoError(t, err)
	sequence := latestEmbeddingChangeSequence(t, s)
	require.NoError(t, s.ReplaceMessageRecipientsContext(t.Context(), envelope, "to", []int64{participant}, []string{"Shared"}))
	changes := embeddingChangesAfter(t, s, sequence)
	assert.False(t, slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == target
	}), "a room with no context block should not be queued")
	var generation sql.NullInt64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), message).Scan(&generation))
	assert.True(t, generation.Valid, "a room with no bodied message has no context block for the worker to rebuild")
}

func TestConversationPolicyChangeInvalidatesSharedParticipantContextEmbeddings(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	requirements.NoError(s.EnableEmbeddingChangeJournal(t.Context()))
	source, err := s.GetOrCreateSource("beeper", "contextual-embedding-policy")
	requirements.NoError(err)
	changedRoom, err := s.EnsureConversation(t.Context(), source.ID, "changed", "Synthetic changed room")
	requirements.NoError(err)
	targetRoom, err := s.EnsureConversation(t.Context(), source.ID, "target", "Synthetic target room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))

	identity := store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:shared-member", DisplayName: "Synthetic Shared Member",
	}
	shared, err := s.ResolveConversationParticipantContext(t.Context(), changedRoom, identity)
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), changedRoom, shared.ParticipantID, "member"))
	targetMember, err := s.ResolveConversationParticipantContext(t.Context(), targetRoom, identity)
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), targetRoom, targetMember.ParticipantID, "member"))
	assertions.Equal(shared.ParticipantID, targetMember.ParticipantID)

	messageID, err := s.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: targetRoom,
		SourceMessageID: "target-context-message", MessageType: "beeper",
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), messageID, sql.NullString{String: "Synthetic text", Valid: true}, sql.NullString{}))
	secondID, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: targetRoom, SourceMessageID: "second-context-message", MessageType: "beeper"})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), secondID, sql.NullString{String: "More synthetic text", Valid: true}, sql.NullString{}))
	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{messageID}, 37))
	var before sql.NullInt64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), messageID).Scan(&before))
	assertions.True(before.Valid)
	assertions.Equal(int64(37), before.Int64)
	var beforeRevision int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&beforeRevision))

	beforeSequence := latestEmbeddingChangeSequence(t, s)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Cold))
	changes := embeddingChangesAfter(t, s, beforeSequence)
	assertions.True(slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == targetRoom
	}), "the context worker must revisit the other room")
	count := 0
	for _, change := range changes {
		if change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == targetRoom {
			count++
		}
	}
	assertions.Equal(1, count, "one journal entry covers the room")
	var after sql.NullInt64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), messageID).Scan(&after))
	assertions.False(after.Valid, "a Full message with changed roster context must be re-embedded")
	var afterRevision int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&afterRevision))
	assertions.Greater(afterRevision, beforeRevision, "a stale contextual vector must fail the publication revision check")
	beforeSequence = latestEmbeddingChangeSequence(t, s)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Full))
	changes = embeddingChangesAfter(t, s, beforeSequence)
	assertions.True(slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == targetRoom
	}), "a second invalidation before rebuilding must also be journaled")
	ids, err := s.ScanForEmbedding(t.Context(), 37, 0, 10)
	requirements.NoError(err)
	assertions.Contains(ids, messageID, "the invalidated message must be discoverable by the embed worker")
}

func TestConversationPolicyChangeInvalidatesDepartedSenderContextEmbeddings(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	requirements.NoError(s.EnableEmbeddingChangeJournal(t.Context()))
	source, err := s.GetOrCreateSource("beeper", "contextual-embedding-policy")
	requirements.NoError(err)
	changedRoom, err := s.EnsureConversation(t.Context(), source.ID, "changed", "Synthetic changed room")
	requirements.NoError(err)
	targetRoom, err := s.EnsureConversation(t.Context(), source.ID, "target", "Synthetic target room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))

	identity := store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:shared-member", DisplayName: "Synthetic Shared Member",
	}
	shared, err := s.ResolveConversationParticipantContext(t.Context(), changedRoom, identity)
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), changedRoom, shared.ParticipantID, "member"))
	targetMember, err := s.ResolveConversationParticipantContext(t.Context(), targetRoom, identity)
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), targetRoom, targetMember.ParticipantID, "member"))
	assertions.Equal(shared.ParticipantID, targetMember.ParticipantID)

	messageID, err := s.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: targetRoom,
		SourceMessageID: "target-context-message", MessageType: "beeper",
		SenderID: sql.NullInt64{Int64: shared.ParticipantID, Valid: true},
	})
	requirements.NoError(err)
	// The latest block still contains this sender after they leave the roster.
	requirements.NoError(s.ReplaceConversationParticipantsContext(t.Context(), targetRoom, nil))
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), messageID, sql.NullString{String: "Synthetic text", Valid: true}, sql.NullString{}))
	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{messageID}, 37))
	var before sql.NullInt64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), messageID).Scan(&before))
	assertions.True(before.Valid)
	assertions.Equal(int64(37), before.Int64)
	var beforeRevision int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&beforeRevision))

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "changed", conversationpolicy.Cold))
	var after sql.NullInt64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), messageID).Scan(&after))
	assertions.False(after.Valid, "a Full message with changed roster context must be re-embedded")
	var afterRevision int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&afterRevision))
	assertions.Greater(afterRevision, beforeRevision, "a stale contextual vector must fail the publication revision check")
	ids, err := s.ScanForEmbedding(t.Context(), 37, 0, 10)
	requirements.NoError(err)
	assertions.Contains(ids, messageID, "the invalidated message must be discoverable by the embed worker")
}

func TestConversationPolicyPromotionBackfillsBelowWatermark(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	src, err := s.GetOrCreateSource("beeper", "promotion-policy")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), src.ID, "room", "Room")
	requirements.NoError(err)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "old", MessageType: "beeper"})
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	ctx, err := s.CaptureConversationPolicyWork(t.Context())
	requirements.NoError(err)
	requirements.NoError(s.SetEmbedGen(ctx, []int64{id}, 1))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	requirements.ErrorIs(s.SetEmbedGen(ctx, []int64{id}, 1), store.ErrConversationPolicyStale)
	ids, err := s.ScanForEmbedding(t.Context(), 1, 0, 10)
	requirements.NoError(err)
	assertions.Equal([]int64{id}, ids)
}

// Only the newest context block of another Full room renders participant names
// filtered by room policy; older blocks render senders by ID and keep their
// vectors when a shared member's room changes tier.
func TestConversationPolicyTierChangeKeepsOtherRoomVectors(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	requirements.NoError(s.EnableEmbeddingChangeJournal(t.Context()))
	src, err := s.GetOrCreateSource("beeper", "shared-member-rooms")
	requirements.NoError(err)
	changing, err := s.EnsureConversation(t.Context(), src.ID, "changing", "Changing")
	requirements.NoError(err)
	other, err := s.EnsureConversation(t.Context(), src.ID, "other", "Other")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "changing", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "other", conversationpolicy.Full))
	shared, err := s.EnsureParticipantByIdentifier("beeper", "synthetic:shared-member", "Synthetic Shared Member")
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), changing, shared, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), other, shared, "member"))

	changingMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: changing, MessageType: "beeper",
		SourceMessageID: "message-changing",
		SenderID:        sql.NullInt64{Int64: shared, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), changingMsg, sql.NullString{String: "changing", Valid: true}, sql.NullString{}))

	var otherIDs []int64
	for i := range store.ChatContextBlockMessages + 8 {
		id, err := s.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: other, MessageType: "beeper",
			SourceMessageID: "message-other-" + strconv.Itoa(i),
			SenderID:        sql.NullInt64{Int64: shared, Valid: true},
		})
		requirements.NoError(err)
		requirements.NoError(s.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "other", Valid: true}, sql.NullString{}))
		otherIDs = append(otherIDs, id)
	}
	otherOlder := otherIDs[0]
	otherNewest := otherIDs[len(otherIDs)-1]
	blockStart := (otherNewest-1)/store.ChatContextBlockMessages*store.ChatContextBlockMessages + 1
	requirements.Less(otherOlder, blockStart, "other room spans more than one context block")

	allIDs := append([]int64{changingMsg}, otherIDs...)
	requirements.NoError(s.SetEmbedGen(t.Context(), allIDs, 73))
	stamp := func(id int64) (sql.NullInt64, int64) {
		var generation sql.NullInt64
		var revision int64
		requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
			`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), id).Scan(&generation, &revision))
		return generation, revision
	}
	_, changingBefore := stamp(changingMsg)
	_, otherOlderBefore := stamp(otherOlder)
	_, otherNewestBefore := stamp(otherNewest)

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "changing", conversationpolicy.Cold))

	generation, revision := stamp(changingMsg)
	assertions.False(generation.Valid, "the room that turned Cold loses its vectors")
	assertions.Greater(revision, changingBefore)
	generation, revision = stamp(otherOlder)
	assertions.Equal(int64(73), generation.Int64, "a Full room's older block keeps its vectors")
	assertions.Equal(otherOlderBefore, revision)
	generation, revision = stamp(otherNewest)
	assertions.False(generation.Valid, "a Full room's newest block rebuilds for policy-filtered participant names")
	assertions.Greater(revision, otherNewestBefore)
}

func TestConversationPolicyColdChatKeepsOtherRoomsWhenContextualJournalDisabled(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	src, err := s.GetOrCreateSource("beeper", "plain-per-message-policy")
	requirements.NoError(err)
	group, err := s.EnsureConversation(t.Context(), src.ID, "group", "Group")
	requirements.NoError(err)
	dm, err := s.EnsureConversation(t.Context(), src.ID, "dm", "Direct")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "group", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "dm", conversationpolicy.Full))

	owner, err := s.EnsureParticipantByIdentifier("beeper", "synthetic:owner", "Owner")
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), group, owner, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), dm, owner, "member"))

	groupMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: group, MessageType: "beeper",
		SourceMessageID: "group-msg", SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), groupMsg, sql.NullString{String: "group text", Valid: true}, sql.NullString{}))

	dmMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: dm, MessageType: "beeper",
		SourceMessageID: "dm-msg", SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), dmMsg, sql.NullString{String: "direct text", Valid: true}, sql.NullString{}))

	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{groupMsg, dmMsg}, 73))
	stamp := func(id int64) (sql.NullInt64, int64) {
		var gen sql.NullInt64
		var rev int64
		requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
			`SELECT embed_gen, embedding_revision FROM messages WHERE id=?`), id).Scan(&gen, &rev))
		return gen, rev
	}
	_, groupRevBefore := stamp(groupMsg)
	_, dmRevBefore := stamp(dmMsg)

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "group", conversationpolicy.Cold))

	groupGen, groupRev := stamp(groupMsg)
	assertions.False(groupGen.Valid, "cold group loses its own embeddings")
	assertions.Greater(groupRev, groupRevBefore)

	dmGen, dmRev := stamp(dmMsg)
	assertions.Equal(int64(73), dmGen.Int64, "unrelated full chat keeps its embeddings when contextual journal is disabled")
	assertions.Equal(dmRevBefore, dmRev)
}

func TestConversationPolicyColdChatSkipsUnchangedSelfParticipantInContextualMode(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	requirements.NoError(s.EnableEmbeddingChangeJournal(t.Context()))
	src, err := s.GetOrCreateSource("beeper", "contextual-self-policy")
	requirements.NoError(err)
	group, err := s.EnsureConversation(t.Context(), src.ID, "group", "Group")
	requirements.NoError(err)
	dm, err := s.EnsureConversation(t.Context(), src.ID, "dm", "Direct")
	requirements.NoError(err)
	sharedRoom, err := s.EnsureConversation(t.Context(), src.ID, "shared", "Shared")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "group", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "dm", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "shared", conversationpolicy.Full))

	ownerIdentity := store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:owner", DisplayName: "Account Owner",
	}
	ownerGroup, err := s.ResolveConversationParticipantContext(t.Context(), group, ownerIdentity)
	requirements.NoError(err)
	ownerDM, err := s.ResolveConversationParticipantContext(t.Context(), dm, ownerIdentity)
	requirements.NoError(err)
	requirements.Equal(ownerGroup.ParticipantID, ownerDM.ParticipantID)
	owner := ownerGroup.ParticipantID

	aliceIdentity := store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:alice", DisplayName: "Alice",
	}
	aliceGroup, err := s.ResolveConversationParticipantContext(t.Context(), group, aliceIdentity)
	requirements.NoError(err)
	aliceShared, err := s.ResolveConversationParticipantContext(t.Context(), sharedRoom, aliceIdentity)
	requirements.NoError(err)
	requirements.Equal(aliceGroup.ParticipantID, aliceShared.ParticipantID)
	alice := aliceGroup.ParticipantID

	carol, err := s.ResolveConversationParticipantContext(t.Context(), dm, store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:carol", DisplayName: "Carol",
	})
	requirements.NoError(err)

	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), group, owner, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), group, alice, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), dm, owner, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), dm, carol.ParticipantID, "member"))
	requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), sharedRoom, alice, "member"))

	groupMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: group, MessageType: "beeper",
		SourceMessageID: "group-msg", SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), groupMsg, sql.NullString{String: "group text", Valid: true}, sql.NullString{}))

	dmMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: dm, MessageType: "beeper",
		SourceMessageID: "dm-msg", SenderID: sql.NullInt64{Int64: carol.ParticipantID, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), dmMsg, sql.NullString{String: "dm text", Valid: true}, sql.NullString{}))

	sharedMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: sharedRoom, MessageType: "beeper",
		SourceMessageID: "shared-msg", SenderID: sql.NullInt64{Int64: alice, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.UpsertMessageBodyContext(t.Context(), sharedMsg, sql.NullString{String: "shared text", Valid: true}, sql.NullString{}))

	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{groupMsg, dmMsg, sharedMsg}, 73))
	stamp := func(id int64) (sql.NullInt64, int64) {
		var gen sql.NullInt64
		var rev int64
		requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
			`SELECT embed_gen, embedding_revision FROM messages WHERE id=?`), id).Scan(&gen, &rev))
		return gen, rev
	}
	_, dmRevBefore := stamp(dmMsg)
	_, sharedRevBefore := stamp(sharedMsg)
	beforeSeq := latestEmbeddingChangeSequence(t, s)

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "group", conversationpolicy.Cold))

	dmGen, dmRev := stamp(dmMsg)
	assertions.Equal(int64(73), dmGen.Int64, "DM sharing only unchanged self participant keeps its contextual vectors")
	assertions.Equal(dmRevBefore, dmRev)

	sharedGen, sharedRev := stamp(sharedMsg)
	assertions.False(sharedGen.Valid, "room sharing a non-self participant still invalidates")
	assertions.Greater(sharedRev, sharedRevBefore)

	changes := embeddingChangesAfter(t, s, beforeSeq)
	assertions.False(slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == dm
	}), "DM sharing only unchanged self participant must not be queued for rebuild")
	assertions.True(slices.ContainsFunc(changes, func(change store.EmbeddingChange) bool {
		return change.Kind == store.EmbeddingChangeConversationParticipant && change.NewConversationID.Valid && change.NewConversationID.Int64 == sharedRoom
	}), "room sharing a non-self participant must be queued for rebuild")
}
