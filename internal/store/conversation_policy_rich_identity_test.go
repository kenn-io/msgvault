package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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
	logs := captureAttachmentQueryLogs(t)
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

func TestBeeperMemberNameRefresh(t *testing.T) {
	ctx := t.Context()
	s := testutil.NewTestStore(t)
	room := func(account, chat string) int64 {
		src, err := s.GetOrCreateSource("beeper", account)
		require.NoError(t, err)
		id, err := s.EnsureConversation(ctx, src.ID, chat, "Example")
		require.NoError(t, err)
		require.NoError(t, s.SetConversationPolicyOverride(ctx, src.ID, chat, conversationpolicy.Full))
		return id
	}
	first, second := room("one", "chat"), room("two", "chat")
	input := store.ConversationParticipantIdentity{IdentifierType: "beeper", IdentifierValue: "one-user", Phone: "+12025550122", RefreshDisplayName: true}
	resolve := func(id int64, name, want string) int64 {
		input.DisplayName = name
		got, err := s.ResolveConversationParticipantContext(ctx, id, input)
		require.NoError(t, err)
		var stored string
		require.NoError(t, s.DB().QueryRowContext(ctx, s.Rebind("SELECT COALESCE(display_name,'') FROM participants WHERE id=?"), got.ParticipantID).Scan(&stored))
		assert.Equal(t, want, stored)
		return got.ParticipantID
	}
	resolve(first, input.Phone, input.Phone)
	resolve(first, "Dana", "Dana")
	pid := resolve(first, "Dana Fox", "Dana Fox")
	other := room("one", "work")
	before, err := s.ParticipantDisplayNameRevisionContext(ctx)
	require.NoError(t, err)
	for range 2 {
		assert.Equal(t, pid, resolve(other, "Dana (work)", "Dana Fox"))
		resolve(first, "Dana Fox", "Dana Fox")
	}
	after, err := s.ParticipantDisplayNameRevisionContext(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	resolve(first, input.Phone, "Dana Fox")
	input.RefreshDisplayName = false
	resolve(first, "Dana", "Dana Fox")
	input.RefreshDisplayName = true
	input.IdentifierValue = "two-user"
	assert.Equal(t, pid, resolve(second, "D. Fox", "Dana Fox"))
	input.IdentifierValue = "one-user"
	card, err := s.GetOrCreateSource("vcard", "address-book")
	require.NoError(t, err)
	_, err = s.DB().ExecContext(ctx, s.Rebind("INSERT INTO participant_contact_observations(participant_id,source_id,source,address_kind,original_value,normalized_value) VALUES(?,?,'vcard_import','display_name','Dana Fox','Dana Fox')"), pid, card.ID)
	require.NoError(t, err)
	resolve(first, "Dana Reed", "Dana Fox")
	for _, saved := range []string{"@Dana", "+12025550123"} {
		input.IdentifierValue = saved
		input.Phone = "+12025550124"
		if saved == "@Dana" {
			input.Phone = "+12025550125"
		}
		resolve(first, "", "")
		updated, err := s.UpdateParticipantDisplayNameByPhone(ctx, input.Phone, saved)
		require.NoError(t, err)
		require.True(t, updated)
		resolve(first, "Dana Reed", saved)
	}
	input.IdentifierValue = "no-phone"
	input.Phone = ""
	resolve(first, "Jamie", "Jamie")
	resolve(first, "Jamie Green", "Jamie Green")
}
