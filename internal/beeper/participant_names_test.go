package beeper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
	const saved = "+12025550123"
	input.IdentifierValue = saved
	input.Phone = "+12025550124"
	resolve(first, "", "")
	updated, err := s.UpdateParticipantDisplayNameByPhone(ctx, input.Phone, saved)
	require.NoError(t, err)
	require.True(t, updated)
	resolve(first, "Dana Reed", saved)
	input.IdentifierValue = "no-phone"
	input.Phone = ""
	resolve(first, "Jamie", "Jamie")
	resolve(first, "Jamie Green", "Jamie Green")
}
