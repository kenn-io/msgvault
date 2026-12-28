package teams

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolveParticipant_EmailUserUsesIDAsEmail(t *testing.T) {
	st := testutil.NewTestStore(t)
	room := participantResolverTestRoom(t, st)
	r := newParticipantResolver(st, nil)
	id := &Identity{ID: "synthetic@example.test", DisplayName: "Synthetic", UserIdentityType: "emailUser"}
	pid, err := r.resolve(t.Context(), id, room)
	require.NoError(t, err)
	assert.NotZero(t, pid)
}

func TestResolveParticipantPreservesSharedEmailHistory(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	room := participantResolverTestRoom(t, st)
	a := &Identity{ID: "a", UserIdentityType: "aadUser"}
	b := &Identity{ID: "b", UserIdentityType: "aadUser"}
	r := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"a": "shared@example.com", "b": "shared@example.com"}})
	shared, err := r.resolve(ctx, a, room)
	require.NoError(t, err)
	other, err := r.resolve(ctx, b, room)
	require.NoError(t, err)
	require.Equal(t, shared, other)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "chat", "oneOnOne", "Chat")
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: "teams", SenderID: sql.NullInt64{Int64: shared, Valid: true}})
	require.NoError(t, err)
	r = newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"a": "new@example.com", "b": "shared@example.com"}})
	newID, err := r.resolve(ctx, a, room)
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
	room := participantResolverTestRoom(t, st)
	fake := &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}
	r := newParticipantResolver(st, fake)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	pid, err := r.resolve(t.Context(), id, room)
	require.NoError(err)
	assert.NotZero(pid)

	_, err = r.resolve(t.Context(), id, room) // cache hit
	require.NoError(err)
	assert.Equal(1, fake.calls)
}

func TestResolveParticipant_NilReturnsZero(t *testing.T) {
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st, nil)
	pid, err := r.resolve(t.Context(), nil, 0)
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
	room := participantResolverTestRoom(t, st)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	fallback, err := newParticipantResolver(st, nil).resolve(t.Context(), id, room)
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
	resolved, err := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}).resolve(t.Context(), id, room)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
	var sender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), message).Scan(&sender))
	assert.Equal(t, emailID, sender)
	resolved, err = newParticipantResolver(st, nil).resolve(t.Context(), id, room)
	require.NoError(t, err)
	assert.Equal(t, emailID, resolved)
}

func TestResolveParticipantConflictingPersons(t *testing.T) {
	st := testutil.NewTestStore(t)
	room := participantResolverTestRoom(t, st)
	id := &Identity{ID: "obj-1", DisplayName: "Bob", UserIdentityType: "aadUser"}
	fallback, err := newParticipantResolver(st, nil).resolve(t.Context(), id, room)
	require.NoError(t, err)
	emailID, err := st.EnsureParticipantContext(t.Context(), "bob@example.com", "Bob", "example.com")
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipant(fallback)
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipant(emailID)
	require.NoError(t, err)
	resolved, err := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"obj-1": "bob@example.com"}}).resolve(t.Context(), id, room)
	require.NoError(t, err)
	assert.Equal(t, fallback, resolved)
	owner, _, err := st.ParticipantByIdentifierContext(t.Context(), "teams", "obj-1")
	require.NoError(t, err)
	assert.Equal(t, fallback, owner)
	resolved, err = newParticipantResolver(st, nil).resolveMember(t.Context(), ChatMember{UserID: "obj-1", Email: "bob@example.com", DisplayName: "Bob"}, room)
	require.NoError(t, err)
	assert.Equal(t, fallback, resolved)
}

func participantResolverTestRoom(t *testing.T, st *store.Store) int64 {
	t.Helper()
	source, err := st.GetOrCreateSource("teams", "owner@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "resolver-room", "Synthetic")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source.ID, "resolver-room", conversationpolicy.Full))
	return room
}

func TestResolveContactIgnoresColdOnlyEmail(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("teams", "owner@example.test")
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(ctx, source.ID, "cold-room", "Cold Room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, "cold-room", conversationpolicy.Full))
	fullRoom, err := st.EnsureConversation(ctx, source.ID, "full-meeting", "Full Meeting")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, "full-meeting", conversationpolicy.Full))

	id := &Identity{ID: "aad-cold-1", DisplayName: "Cold Member", UserIdentityType: "aadUser"}
	pid, err := newParticipantResolver(st, &fakeUserLookup{mail: map[string]string{"aad-cold-1": "cold-only@example.test"}}).resolve(ctx, id, coldRoom)
	require.NoError(t, err)
	require.NotZero(t, pid)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, "cold-room", conversationpolicy.Cold))

	// When directory lookup returns no email in a Full meeting, resolveContact
	// must not reuse or reactivate the email supported only by the Cold room.
	resolved, err := newParticipantResolver(st, nil).resolveContact(ctx, &Identity{ID: "aad-cold-1", UserIdentityType: "aadUser"}, fullRoom)
	require.NoError(t, err)
	assert.Equal(t, pid, resolved.id)
	assert.Empty(t, resolved.email)
	assert.Empty(t, resolved.phone)
}

func TestMembersOfOtherOrganizationsAreNotJoinedByEmail(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = io.WriteString(w, `{"value":[{"id":"chat","chatType":"group"}]}`)
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = io.WriteString(w, `{"value":[
				{"userId":"outside-1","tenantId":"other","email":"Me@example.com","displayName":"One"},
				{"userId":"outside-2","tenantId":"other","email":"alice@example.com","displayName":"Two"},
				{"userId":"user-0","tenantId":"HOME","email":"me@example.com","displayName":"Me"},
				{"userId":"unknown-org","email":"carol@example.com","displayName":"Three"},
				{"userId":"colleague","tenantId":"home","email":"bob@example.com","displayName":"Bob"}]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = io.WriteString(w, `{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
				"from":{"user":{"id":"outside-1","displayName":"One","userIdentityType":"aadUser"}},"body":{"contentType":"text","content":"hello"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(source.ID, "me@example.com", "manual"))
	contacts := map[string]int64{}
	for _, email := range []string{"me@example.com", "alice@example.com", "bob@example.com", "carol@example.com"} {
		contacts[email], err = st.EnsureParticipant(email, "", "example.com")
		require.NoError(err)
	}
	for range 2 {
		imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
		_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
		require.NoError(err)
	}

	member := func(id string) int64 {
		pid, _, err := st.ParticipantByIdentifierContext(t.Context(), "teams", id)
		require.NoError(err)
		require.NotZero(pid, id)
		return pid
	}
	assert.Equal(contacts["me@example.com"], member("user-0"))
	assert.Equal(contacts["bob@example.com"], member("colleague"))
	for id, email := range map[string]string{"outside-1": "me@example.com", "outside-2": "alice@example.com", "unknown-org": "carol@example.com"} {
		pid := member(id)
		assert.NotEqual(contacts[email], pid, id)
		observed, err := st.ListParticipantObservationsContext(t.Context(), pid, true)
		require.NoError(err)
		var addresses []string
		for _, observation := range observed {
			if observation.AddressKind == store.ContactAddressEmail {
				addresses = append(addresses, observation.NormalizedValue)
			}
		}
		assert.Equal([]string{email}, addresses, "the reported address is kept as evidence")
	}
	var sender int64
	var fromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id, is_from_me FROM messages`).Scan(&sender, &fromMe))
	assert.Equal(member("outside-1"), sender)
	assert.False(fromMe)
}

type directory map[string]string

func (d directory) GetUser(_ context.Context, id string) (*GraphUser, error) {
	if mail, ok := d[id]; ok {
		return &GraphUser{ID: id, Mail: mail}, nil
	}
	return nil, errors.New("not found")
}

func TestOnlyTheOwnOrganizationConfirmsAnAddress(t *testing.T) {
	const address = "alice@example.com"
	home := ChatMember{UserID: "user-0", TenantID: "home"}
	for _, tc := range []struct {
		name   string
		roster []ChatMember
		member ChatMember
		listed bool
		joined bool
	}{
		{"colleague", []ChatMember{home}, ChatMember{UserID: "m", TenantID: "HOME"}, false, true},
		{"other organization", []ChatMember{home}, ChatMember{UserID: "m", TenantID: "other"}, true, false},
		{"no organization", []ChatMember{home}, ChatMember{UserID: "m"}, false, false},
		{"no organization, in the directory", []ChatMember{home}, ChatMember{UserID: "m"}, true, true},
		{"own organization not known yet", nil, ChatMember{UserID: "m", TenantID: "home"}, false, false},
		{"own organization not known yet, in the directory", nil, ChatMember{UserID: "m", TenantID: "home"}, true, true},
		{"after the chat with oneself", []ChatMember{home, {UserID: "user-0"}}, ChatMember{UserID: "m"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(t, err)
			room, err := st.EnsureConversationWithType(source.ID, "chat", "group_chat", "Chat")
			require.NoError(t, err)
			contact, err := st.EnsureParticipant(address, "Alice", "example.com")
			require.NoError(t, err)
			users := directory{}
			if tc.listed {
				users["m"] = address
			}
			resolver := newParticipantResolver(st, users)
			resolver.self = "user-0"
			for _, member := range tc.roster {
				resolver.noteRoster([]ChatMember{member})
			}
			tc.member.Email, tc.member.DisplayName = address, "Somebody"
			pid, err := resolver.resolveMember(t.Context(), tc.member, room)
			require.NoError(t, err)
			assert.Equal(t, tc.joined, pid == contact)
		})
	}
}
