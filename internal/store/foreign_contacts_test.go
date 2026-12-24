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

	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{granted, chat})
	ids := []int64{unnamed, bob, carol}
	values, err := st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	assert.Equal(t, map[int64][]string{unnamed: {"Alice Private", phones}}, values,
		"Bob's name is on a granted message, and Carol is known only from granted accounts")

	persist(chat, "chat", shared, "")
	values, err = st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	assert.Equal(t, map[int64][]string{unnamed: {"Alice Private"}}, values, "a granted phone account knows the number")

	values, err = st.ForeignContactValuesContext(t.Context(), ids)
	require.NoError(t, err)
	assert.Empty(t, values, "the owner has no scope")
}
