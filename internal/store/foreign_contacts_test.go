package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestForeignContactValues(t *testing.T) {
	st := testutil.NewTestStore(t)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
		require.NoError(t, err)
	}
	source := func(kind, account string) int64 {
		t.Helper()
		s, err := st.GetOrCreateSource(kind, account)
		require.NoError(t, err)
		return s.ID
	}
	granted, chat, private := source("gmail", "work@example.com"), source("whatsapp", "work-phone"), source("gmail", "home@example.com")
	persist := func(sourceID int64, key string, sender int64, name string) int64 {
		t.Helper()
		id, err := st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: key, MessageType: "email", SenderID: sql.NullInt64{Int64: sender, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: key},
			Recipients:   []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{name}}},
		})
		require.NoError(t, err)
		return id
	}
	contact := func(address string) int64 {
		t.Helper()
		id, err := st.EnsureParticipant(address, "", "example.net")
		require.NoError(t, err)
		return id
	}
	shared, phones := contact("alice@example.net"), "+15550100"
	exec(`UPDATE participants SET display_name = 'Alice Private', phone_number = ? WHERE id = ?`, phones, shared)
	unnamed := persist(granted, "unnamed", shared, "")
	persist(private, "private", shared, "Alice Private")

	named := contact("bob@example.net")
	exec(`UPDATE participants SET display_name = 'Bob' WHERE id = ?`, named)
	bob := persist(granted, "bob", named, "")
	persist(granted, "bob-named", named, "Bob")
	persist(private, "bob-private", named, "Bob")

	only := contact("carol@example.net")
	exec(`UPDATE participants SET display_name = 'Carol' WHERE id = ?`, only)
	carol := persist(granted, "carol", only, "")

	// Another Alice, whose name comes from a granted account.
	namesake := contact("alice@example.org")
	exec(`UPDATE participants SET display_name = 'Alice Private' WHERE id = ?`, namesake)
	caller, err := st.EnsureParticipant("", "Alice Private", "")
	require.NoError(t, err)
	exec(`UPDATE participants SET display_name = 'Alice Private', phone_number = '+15550199' WHERE id = ?`, caller)
	list, err := st.EnsureParticipant("list@example.org", "Mailing list", "example.org")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipients(unnamed, "to", []int64{namesake, caller, list}, nil))
	recorded := contact("al@example.net")
	exec(`UPDATE participants SET display_name = 'Al' WHERE id = ?`, recorded)
	persist(private, "recorded-private", recorded, "Al")
	require.NoError(t, st.ReplaceMessageRecipients(unnamed, "cc", []int64{recorded}, []string{"Alice Private"}))

	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{granted, chat})
	ids := []int64{unnamed, bob, carol}
	values, err := st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	require.Len(t, values, 1, "Bob's name is on a granted message, and Carol is known only from granted accounts")
	type details struct{ name, address string }
	clean := func(name, address string) details {
		name, address = values[unnamed].Clean(name, address)
		return details{name, address}
	}
	assert.Equal(t, details{"", "alice@example.net"}, clean("Alice Private", "alice@example.net"))
	assert.Equal(t, details{"", "relay@example.com"}, clean("Alice Private\u00a0", "relay@example.com"))
	assert.Equal(t, details{"Alice Private", "alice@example.org"}, clean("Alice Private", "alice@example.org"), "only one of the two names is foreign")
	assert.Equal(t, details{"Alice Private", "+15550199"}, clean("Alice Private", "+15550199"), "a contact with only a phone number")
	assert.Equal(t, details{"Alice Private", "al@example.net"}, clean("Alice Private", "al@example.net"), "the message itself has this name")
	assert.Equal(t, details{"", "list@example.org"}, clean("Alice Private", "list@example.org"), "a list can be shown as the address of its authors")
	assert.Equal(t, details{"", ""}, clean(phones, phones), "a number can stand in for the name and the address")
	assert.Equal(t, details{"Someone else", "x@example.com"}, clean("Someone else", "x@example.com"))

	persist(chat, "chat", shared, "")
	values, err = st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	assert.Equal(t, details{"", phones}, clean("Alice Private", phones), "a granted phone account knows the number")

	values, err = st.ForeignContactValuesContext(t.Context(), ids)
	require.NoError(t, err)
	assert.Empty(t, values, "the owner has no scope")
}
