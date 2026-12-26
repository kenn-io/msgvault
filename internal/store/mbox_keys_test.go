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
	add(src.ID, store.MboxMessageKey(d, 7))
	got, err := st.MboxKeyByHash(t.Context(), src.ID, d)
	require.NoError(t, err)
	assert.Equal(t, store.MboxMessageKey(d, 7), got)
	assert.False(t, store.MboxKeyCoversBlankLine(got))
	assert.True(t, store.MboxKeyCoversBlankLine("mbox-"+a+"-12"))
	if !st.IsPostgreSQL() {
		return
	}
	_, err = st.DB().ExecContext(t.Context(), `CREATE COLLATION mbox_test_collation (provider = icu, locale = 'und', rules = '& b < a')`)
	require.NoError(t, err)
	// PostgreSQL requires dependent triggers to be dropped before changing the column's collation.
	rows, err := st.DB().QueryContext(t.Context(), `SELECT format('DROP TRIGGER %I ON messages', tgname), pg_get_triggerdef(oid) FROM pg_trigger WHERE tgrelid = 'messages'::regclass AND NOT tgisinternal`)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck // read-only cursor
	var drops, definitions []string
	for rows.Next() {
		var drop, definition string
		require.NoError(t, rows.Scan(&drop, &definition))
		drops = append(drops, drop)
		definitions = append(definitions, definition)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for _, drop := range drops {
		_, err = st.DB().ExecContext(t.Context(), drop)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE messages ALTER COLUMN source_message_id TYPE text COLLATE mbox_test_collation`)
	require.NoError(t, err)
	for _, definition := range definitions {
		_, err = st.DB().ExecContext(t.Context(), definition)
		require.NoError(t, err)
	}
	// Discard prepared statements compiled against the old column collation.
	st.DB().SetMaxIdleConns(0)
	got, err = st.MboxKeyByHash(t.Context(), src.ID, a)
	require.NoError(t, err)
	assert.Equal(t, "mbox-"+a+"-12", got)
}
