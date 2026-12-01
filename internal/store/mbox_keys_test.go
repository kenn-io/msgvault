package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolveMboxKeys(t *testing.T) {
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
	a, b, c := "mbox-"+strings.Repeat("a", 64), "mbox-"+strings.Repeat("b", 64), "mbox-"+strings.Repeat("c", 64)
	add(src.ID, a+"-7")
	add(src.ID, a+"-2")
	add(src.ID, b+"-3")
	add(src.ID, b)
	add(src.ID, c+"-bad")
	add(src.ID, c+"-")
	add(other.ID, c+"-1")
	add(src.ID, "eml-"+strings.Repeat("c", 64)+"-1")
	got, err := st.ResolveMboxKeys(t.Context(), src.ID, []string{a, b, c})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{a: a + "-7", b: b}, got)
	got, err = st.ResolveMboxKeys(t.Context(), src.ID, nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}
