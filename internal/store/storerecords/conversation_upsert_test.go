package storerecords_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEnsureUnchangedAndroidConversationPreservesSequence(t *testing.T) {
	s := testutil.NewSQLiteTestStore(t)
	src, err := s.GetOrCreateSource("synctech_sms", "backup")
	require.NoError(t, err)
	syncID, err := s.StartSync(src.ID, "synctech_sms")
	require.NoError(t, err)
	s = s.ScopedToSync(src.ID, syncID)
	ensure := func(kind, title string) int64 {
		t.Helper()
		id, err := s.EnsureConversationWithTypeContext(t.Context(), src.ID, "room", kind, title)
		require.NoError(t, err)
		return id
	}
	id := ensure("direct_chat", "Alex")
	sequence := func() int64 {
		t.Helper()
		var n int64
		require.NoError(t, s.DB().QueryRowContext(t.Context(), "SELECT seq FROM sqlite_sequence WHERE name = 'conversations'").Scan(&n))
		return n
	}
	before := sequence()
	assert.Equal(t, id, ensure("direct_chat", "Alex"))
	assert.Equal(t, id, ensure("direct_chat", ""))
	assert.Equal(t, before, sequence())

	assert.Equal(t, id, ensure("direct_chat", "Sam"))
	assert.Equal(t, id, ensure("group_chat", ""))
	var kind, title string
	require.NoError(t, s.DB().QueryRowContext(t.Context(), "SELECT conversation_type, title FROM conversations WHERE id = ?", id).Scan(&kind, &title))
	assert.Equal(t, "group_chat", kind)
	assert.Equal(t, "Sam", title)
}
