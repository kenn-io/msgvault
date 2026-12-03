package teams

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolveParticipant_EmailUserUsesIDAsEmail(t *testing.T) {
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st, nil)
	id := &Identity{ID: "alice@outlook.com", DisplayName: "Alice", UserIdentityType: "emailUser"}
	pid, err := r.resolve(t.Context(), id)
	require.NoError(t, err)
	assert.NotZero(t, pid)
}

func TestResolveParticipantPreservesSharedEmailHistory(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	a := &Identity{ID: "a", UserIdentityType: "aadUser"}
	b := &Identity{ID: "b", UserIdentityType: "aadUser"}
	r := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"a": "shared@example.com", "b": "shared@example.com"}})
	shared, err := r.resolve(ctx, a)
	require.NoError(t, err)
	other, err := r.resolve(ctx, b)
	require.NoError(t, err)
	require.Equal(t, shared, other)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "chat", "oneOnOne", "Chat")
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: "teams", SenderID: sql.NullInt64{Int64: shared, Valid: true}})
	require.NoError(t, err)
	r = newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"a": "new@example.com", "b": "shared@example.com"}})
	newID, err := r.resolve(ctx, a)
	require.NoError(t, err)
	assert.NotEqual(t, shared, newID)
	ownerA, _, err := st.ParticipantByIdentifierContext(ctx, "teams", "a")
	require.NoError(t, err)
	ownerB, _, err := st.ParticipantByIdentifierContext(ctx, "teams", "b")
	require.NoError(t, err)
	assert.Equal(t, newID, ownerA)
	assert.Equal(t, shared, ownerB)
	var sender int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), message).Scan(&sender))
	assert.Equal(t, shared, sender)
}

func TestResolveParticipant_AADUserResolvesMail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	fake := &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}
	r := newParticipantResolver(st, fake)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	pid, err := r.resolve(t.Context(), id)
	require.NoError(err)
	assert.NotZero(pid)

	_, err = r.resolve(t.Context(), id) // cache hit
	require.NoError(err)
	assert.Equal(1, fake.calls)
}

func TestResolveParticipantCachesAlternatingUsers(t *testing.T) {
	st := testutil.NewTestStore(t)
	lookup := &fakeUserLookup{mail: map[string]string{"a": "alice@example.com", "b": "bob@example.com"}}
	r := newParticipantResolver(st, lookup)
	for _, id := range []string{"a", "b", "a", "b"} {
		_, err := r.resolve(t.Context(), &Identity{ID: id, UserIdentityType: "aadUser"})
		require.NoError(t, err)
	}
	assert.Equal(t, 2, lookup.calls)
}

func TestResolveParticipant_NilReturnsZero(t *testing.T) {
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st, nil)
	pid, err := r.resolve(t.Context(), nil)
	require.NoError(t, err)
	assert.Zero(t, pid)
}

type fakeUserLookup struct {
	mail  map[string]string
	calls int
}

func (f *fakeUserLookup) GetUser(_ context.Context, id string) (*GraphUser, error) {
	f.calls++
	return &GraphUser{ID: id, Mail: f.mail[id]}, nil
}

func TestResolveParticipantLookupRecovers(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	fallback, err := newParticipantResolver(st, nil).resolve(t.Context(), id)
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "chat", "oneOnOne", "Chat")
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: "teams", SenderID: sql.NullInt64{Int64: fallback, Valid: true}})
	require.NoError(t, err)
	emailID, err := st.EnsureParticipantContext(t.Context(), "bob@example.com", "Bob", "example.com")
	require.NoError(t, err)
	require.NotEqual(t, fallback, emailID)
	resolved, err := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}).resolve(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
	var sender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), message).Scan(&sender))
	assert.Equal(t, emailID, sender)
	resolved, err = newParticipantResolver(st, nil).resolve(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
}

func TestResolveParticipantRefreshesCachedAliasAfterMerge(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	r := newParticipantResolver(st, nil)
	fallback, err := r.resolve(ctx, &Identity{ID: "first", UserIdentityType: "aadUser"})
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(ctx, fallback, "teams", "alias"))
	alias, err := r.resolve(ctx, &Identity{ID: "alias", UserIdentityType: "aadUser"})
	require.NoError(t, err)
	require.Equal(t, fallback, alias)
	survivor, err := r.resolveMember(ctx, ChatMember{UserID: "first", Email: "bob@example.com"})
	require.NoError(t, err)
	require.NotEqual(t, fallback, survivor)
	alias, err = r.resolve(ctx, &Identity{ID: "alias", UserIdentityType: "aadUser"})
	require.NoError(t, err)
	assert.Equal(t, survivor, alias)
}

func TestResolveParticipantRepairsOtherSourceCounts(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	identity := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	fallback, err := newParticipantResolver(st, nil).resolve(ctx, identity)
	require.NoError(t, err)
	emailID, err := st.EnsureParticipantContext(ctx, "bob@example.com", "Bob", "example.com")
	require.NoError(t, err)
	first, err := st.GetOrCreateSource("teams", "first@example.com")
	require.NoError(t, err)
	second, err := st.GetOrCreateSource("teams", "second@example.com")
	require.NoError(t, err)
	var conversations []int64
	for i, src := range []int64{first.ID, second.ID} {
		conv, err := st.EnsureConversationWithType(src, "chat", "group", "Chat")
		require.NoError(t, err)
		require.NoError(t, st.ReplaceConversationParticipants(conv, []store.ConversationParticipantRef{{ParticipantID: fallback}, {ParticipantID: emailID}}))
		if i == 1 {
			require.NoError(t, st.RecomputeConversationStatsContext(ctx, src))
		}
		conversations = append(conversations, conv)
	}
	slack, err := st.GetOrCreateSource("slackdump", "workspace")
	require.NoError(t, err)
	slackConv, err := st.EnsureConversationWithType(slack.ID, "channel", "group", "Channel")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceConversationParticipants(slackConv, []store.ConversationParticipantRef{{ParticipantID: fallback}, {ParticipantID: emailID}}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE conversations SET participant_count = 10 WHERE id = ?`), slackConv)
	require.NoError(t, err)
	slackExact, err := st.EnsureConversationWithType(slack.ID, "exact", "group", "Channel")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceConversationParticipants(slackExact, []store.ConversationParticipantRef{{ParticipantID: fallback}, {ParticipantID: emailID}}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE conversations SET participant_count = 2 WHERE id = ?`), slackExact)
	require.NoError(t, err)
	_, err = newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}).resolve(ctx, identity)
	require.NoError(t, err)
	require.NoError(t, st.RecomputeConversationStatsContext(ctx, second.ID))
	for _, conv := range conversations {
		var count int
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT participant_count FROM conversations WHERE id = ?`), conv).Scan(&count))
		assert.Equal(t, 1, count)
	}
	var slackCount int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT participant_count FROM conversations WHERE id = ?`), slackConv).Scan(&slackCount))
	assert.Equal(t, 10, slackCount)
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT participant_count FROM conversations WHERE id = ?`), slackExact).Scan(&slackCount))
	assert.Equal(t, 1, slackCount)
}

func TestResolveMemberReconcilesCachedFallback(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	r := newParticipantResolver(st, nil)
	member := ChatMember{UserID: "obj-1", DisplayName: "Bob"}
	fallback, err := r.resolveMember(ctx, member)
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "chat", "oneOnOne", "Chat")
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: "teams", SenderID: sql.NullInt64{Int64: fallback, Valid: true}})
	require.NoError(t, err)
	emailID, err := st.EnsureParticipantContext(ctx, "bob@example.com", "Bob", "example.com")
	require.NoError(t, err)
	require.NotEqual(t, fallback, emailID)

	member.Email = "bob@example.com"
	resolved, err := r.resolveMember(ctx, member)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
	sender, err := r.resolve(ctx, &Identity{ID: member.UserID, UserIdentityType: "aadUser"})
	require.NoError(t, err)
	assert.Equal(t, emailID, sender)
	var storedSender int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), message).Scan(&storedSender))
	assert.Equal(t, emailID, storedSender)
}

func TestResolveParticipantConflictingPersons(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	fallback, err := newParticipantResolver(st, nil).resolve(t.Context(), id)
	require.NoError(t, err)
	emailID, err := st.EnsureParticipantContext(t.Context(), "bob@example.com", "Bob", "example.com")
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipant(fallback)
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipant(emailID)
	require.NoError(t, err)
	resolved, err := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}).resolve(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
	owner, _, err := st.ParticipantByIdentifierContext(t.Context(), "teams", "obj-1")
	require.NoError(t, err)
	assert.Equal(t, fallback, owner)
	resolved, err = newParticipantResolver(st, nil).resolveMember(t.Context(), ChatMember{UserID: "obj-1", Email: "bob@example.com", DisplayName: "Bob"})
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
}
