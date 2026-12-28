package identitytest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestConversationParticipantOriginTransaction(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	s.DB().SetMaxOpenConns(1)
	src, err := s.GetOrCreateSource("beeper", "origin@example.test")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), src.ID, "origin", "Synthetic")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "origin", conversationpolicy.Full))
	supportRoom, err := s.EnsureConversation(t.Context(), src.ID, "support-room", "Synthetic support room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "support-room", conversationpolicy.Full))
	weak, err := s.EnsureParticipantByIdentifier("beeper", "origin-user", "")
	requirements.NoError(err)
	mid, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "origin-message", MessageType: "beeper", SenderID: sql.NullInt64{Int64: weak, Valid: true}})
	requirements.NoError(err)
	input := store.ConversationParticipantIdentity{IdentifierType: "beeper", IdentifierValue: "origin-user", Email: "origin-user@example.test", DisplayName: "Synthetic profile"}
	got, err := s.ResolveConversationParticipantContext(t.Context(), room, input)
	requirements.NoError(err)
	assertions.NotEqual(weak, got.ParticipantID)
	assertions.Equal(weak, got.MergedParticipantID, "the rich sighting folds the weak participant")
	// Later sightings resolve the same participant and merge nothing.
	resolved := store.ConversationParticipantResolution{ParticipantID: got.ParticipantID, ByPhone: got.ByPhone}
	var sender int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT sender_id FROM messages WHERE id=?`), mid).Scan(&sender))
	assertions.Equal(got.ParticipantID, sender)
	supported, err := s.ResolveConversationParticipantContext(t.Context(), supportRoom, input)
	requirements.NoError(err)
	assertions.Equal(resolved, supported)
	// Drain the merge's deferred activity dirty hints before testing that a
	// repeat sighting writes no new policy invalidation or dirty hints.
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room, supportRoom}, time.Now())
	requirements.NoError(err)
	revision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM participant_contact_observation_conversations
		WHERE conversation_id=? AND observation_id IN (
			SELECT id FROM participant_contact_observations WHERE participant_id=? AND normalized_value=?)`), supportRoom, got.ParticipantID, input.Email)
	requirements.NoError(err)
	var missingSupport int
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT COUNT(*) FROM participant_contact_observation_conversations
		WHERE conversation_id=? AND observation_id IN (
			SELECT id FROM participant_contact_observations WHERE participant_id=? AND normalized_value=?)`), supportRoom, got.ParticipantID, input.Email).Scan(&missingSupport))
	assertions.Zero(missingSupport)
	logs := storetest.CaptureQueryLogs(t)
	again, err := s.ResolveConversationParticipantContext(t.Context(), supportRoom, input)
	requirements.NoError(err)
	assertions.Equal(resolved, again)
	assertions.NotContains(logs.String(), "SELECT c.id FROM conversations c JOIN sources src",
		"a stable sighting should not scan historical room provenance")
	var roomSupport int
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT COUNT(*) FROM participant_contact_observation_conversations
		WHERE conversation_id=? AND observation_id IN (
			SELECT id FROM participant_contact_observations WHERE participant_id=? AND normalized_value=?)`), supportRoom, got.ParticipantID, input.Email).Scan(&roomSupport))
	assertions.Equal(1, roomSupport, "a repeat sighting restores missing exact-room email support")
	after, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(revision, after, "unchanged sighting must not invalidate work")
	var dirty int
	requirements.NoError(s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`).Scan(&dirty))
	assertions.Zero(dirty)
	captured, err := s.CaptureConversationPolicyWork(t.Context())
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "origin", conversationpolicy.Cold))
	input.Phone = "+15550100994"
	stale, err := s.ResolveConversationParticipantContext(t.Context(), room, input)
	requirements.ErrorIs(err, store.ErrConversationPolicyStale)
	assertions.Zero(stale.ParticipantID)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "origin", conversationpolicy.Full))
	_, err = s.ResolveConversationParticipantContext(captured, room, input)
	requirements.ErrorIs(err, store.ErrConversationPolicyStale, "promotion must not refresh original authority")
	upgraded, err := s.ResolveConversationParticipantContext(t.Context(), room, input)
	requirements.NoError(err)
	assertions.True(upgraded.ByPhone)
	assertions.NotEqual(got.ParticipantID, upgraded.ParticipantID)
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT sender_id FROM messages WHERE id=?`), mid).Scan(&sender))
	assertions.Equal(upgraded.ParticipantID, sender)
}
