package store_test

import (
	"database/sql"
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

// A context document reads only its own room's messages, and participant
// names do not depend on room policy, so another room's tier change leaves
// its vectors current. Only the room that changed tier is re-embedded.
func TestConversationPolicyTierChangeKeepsOtherRoomVectors(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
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
	ids := map[int64]int64{}
	for _, room := range []int64{changing, other} {
		ids[room], err = s.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: room, MessageType: "beeper",
			SourceMessageID: "message-" + strconv.FormatInt(room, 10),
			SenderID:        sql.NullInt64{Int64: shared, Valid: true},
		})
		requirements.NoError(err)
	}
	requirements.NoError(s.SetEmbedGen(t.Context(), []int64{ids[changing], ids[other]}, 73))
	stamp := func(id int64) (sql.NullInt64, int64) {
		var generation sql.NullInt64
		var revision int64
		requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
			`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), id).Scan(&generation, &revision))
		return generation, revision
	}
	_, changingBefore := stamp(ids[changing])
	_, otherBefore := stamp(ids[other])

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "changing", conversationpolicy.Cold))

	generation, revision := stamp(ids[changing])
	assertions.False(generation.Valid, "the room that turned Cold loses its vectors")
	assertions.Greater(revision, changingBefore)
	generation, revision = stamp(ids[other])
	assertions.Equal(int64(73), generation.Int64, "a Full room sharing a member keeps its vectors")
	assertions.Equal(otherBefore, revision)
}
