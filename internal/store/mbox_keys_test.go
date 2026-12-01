package store_test

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMboxKeyByHash(t *testing.T) {
	testMboxKeyByHash(t)
}

func TestMboxKeyByHashPostgres(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("MSGVAULT_TEST_DB"), "postgres") {
		t.Skip("requires MSGVAULT_TEST_DB with PostgreSQL")
	}
	testMboxKeyByHash(t)
}

func testMboxKeyByHash(t *testing.T) {
	t.Helper()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "a@example.com")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("mbox", "b@example.com")
	require.NoError(t, err)
	date := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	add := func(source int64, key string, date time.Time) {
		t.Helper()
		conv, err := st.EnsureConversation(t.Context(), source, key, key)
		require.NoError(t, err)
		_, err = st.UpsertMessage(&store.Message{ConversationID: conv, SourceID: source, SourceMessageID: key, MessageType: "email", InternalDate: sql.NullTime{Time: date, Valid: !date.IsZero()}})
		require.NoError(t, err)
	}
	a, b, c, d := strings.Repeat("a", 64), strings.Repeat("9", 64), strings.Repeat("f", 64), strings.Repeat("c", 64)
	add(src.ID, "mbox-"+a+"-12", date)
	add(src.ID, "mbox-"+a+"-3", date.Add(time.Hour))
	add(src.ID, "mbox-"+b+"-3", time.Time{})
	add(src.ID, "mbox-"+c+"-1", time.Time{})
	add(other.ID, "mbox-"+d+"-1", time.Time{})
	for _, tc := range []struct {
		hash, want string
		date       time.Time
	}{
		{a, "mbox-" + a + "-12", date},
		{a, "mbox-" + a + "-12", date.Add(time.Hour)},
		{a, "mbox-" + a + "-12", time.Time{}},
		{b, "mbox-" + b + "-3", time.Time{}},
		{c, "mbox-" + c + "-1", time.Time{}},
		{d, "", time.Time{}},
		{strings.Repeat("b", 64), "", time.Time{}},
	} {
		got, err := st.MboxKeyByHash(t.Context(), src.ID, tc.hash)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}
