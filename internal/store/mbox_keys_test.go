package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMboxKeyByHash(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "a@example.com")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("mbox", "b@example.com")
	require.NoError(t, err)
	add := func(source int64, key string) {
		t.Helper()
		conv, err := st.EnsureConversation(t.Context(), source, key, key)
		require.NoError(t, err)
		_, err = st.UpsertMessage(&store.Message{ConversationID: conv, SourceID: source, SourceMessageID: key, MessageType: "email"})
		require.NoError(t, err)
	}
	a, d := strings.Repeat("a", 64), strings.Repeat("c", 64)
	add(src.ID, "mbox-"+a+"-12")
	add(src.ID, "mbox-"+a+"-1")
	add(src.ID, "mbox-"+strings.Repeat("a", 63)+"c-1")
	add(other.ID, "mbox-"+d+"-1")
	for hash, want := range map[string]string{
		a:                             "mbox-" + a + "-12",
		d:                             "",
		strings.Repeat("a", 63) + "b": "",
	} {
		got, err := st.MboxKeyByHash(t.Context(), src.ID, hash)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, hash := range []string{"", strings.Repeat("g", 64)} {
		_, err := st.MboxKeyByHash(t.Context(), src.ID, hash)
		require.Error(t, err)
	}
	assert.Equal(t, "mbox-"+a+"-12", store.MboxMessageKey(a, 12))
}

func TestMboxKeyByHashPostgresCollation(t *testing.T) {
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	_, err := st.DB().ExecContext(t.Context(), `CREATE COLLATION mbox_test_collation (provider = icu, locale = 'und', rules = '& b < a')`)
	require.NoError(t, err)
	// PostgreSQL requires dependent triggers to be dropped before changing the column's collation.
	var triggers []string
	for _, name := range []string{"trg_messages_content_changed_at", "trg_person_sweep_changes_message_update"} {
		var definition string
		err = st.DB().QueryRowContext(t.Context(), `SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgrelid = 'messages'::regclass AND tgname = $1`, name).Scan(&definition)
		require.NoError(t, err)
		triggers = append(triggers, definition)
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER `+name+` ON messages`)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE messages ALTER COLUMN source_message_id TYPE text COLLATE mbox_test_collation`)
	require.NoError(t, err)
	for _, definition := range triggers {
		_, err = st.DB().ExecContext(t.Context(), definition)
		require.NoError(t, err)
	}
	src, err := st.GetOrCreateSource("mbox", "collation@example.com")
	require.NoError(t, err)
	hash := strings.Repeat("a", 64)
	key := "mbox-" + hash + "-1"
	conv, err := st.EnsureConversation(t.Context(), src.ID, key, key)
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{ConversationID: conv, SourceID: src.ID, SourceMessageID: key, MessageType: "email"})
	require.NoError(t, err)
	got, err := st.MboxKeyByHash(t.Context(), src.ID, hash)
	require.NoError(t, err)
	assert.Equal(t, key, got)
}
