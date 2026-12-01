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
