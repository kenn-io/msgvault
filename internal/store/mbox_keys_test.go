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
	a, b, d := strings.Repeat("a", 64), strings.Repeat("9", 64), strings.Repeat("c", 64)
	add(src.ID, "mbox-"+a+"-12")
	add(src.ID, "mbox-"+b+"-3")
	add(other.ID, "mbox-"+d+"-1")
	for hash, want := range map[string]string{
		a:                       "mbox-" + a + "-12",
		b:                       "mbox-" + b + "-3",
		d:                       "",
		strings.Repeat("b", 64): "",
	} {
		got, err := st.MboxKeyByHash(t.Context(), src.ID, hash)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestMboxKeyByHashPostgresCollation(t *testing.T) {
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	st.DB().SetMaxOpenConns(1)
	_, err := st.DB().ExecContext(t.Context(), `CREATE COLLATION mbox_test_collation (provider = icu, locale = 'und', rules = '& b < a')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TEMP TABLE messages (id bigint, source_id bigint, source_message_id text COLLATE mbox_test_collation)`)
	require.NoError(t, err)
	hash := strings.Repeat("a", 64)
	key := "mbox-" + hash + "-1"
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages VALUES (1, 1, $1)`, key)
	require.NoError(t, err)
	got, err := st.MboxKeyByHash(t.Context(), 1, hash)
	require.NoError(t, err)
	assert.Equal(t, key, got)
}
