package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestIndexStoredMessageLeavesUnchangedEntry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	id := f.CreateMessage("unchanged")
	require.NoError(st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "orchard", Valid: true}, sql.NullString{}))
	require.NoError(st.IndexStoredMessageContext(t.Context(), id))
	// Observe database writes, so replacing an identical search row fails this test.
	query := `SELECT total_changes()`
	var args []any
	if st.IsPostgreSQL() {
		query = `SELECT xmin::text FROM messages WHERE id = $1`
		args = []any{id}
	} else {
		st.DB().SetMaxOpenConns(1)
	}
	var before, after string
	require.NoError(st.DB().QueryRowContext(t.Context(), query, args...).Scan(&before))
	require.NoError(st.IndexStoredMessageContext(t.Context(), id))
	require.NoError(st.DB().QueryRowContext(t.Context(), query, args...).Scan(&after))
	assert.Equal(before, after)

	// Restore a missing search entry without changing the stored body.
	clearDocument := `DELETE FROM messages_fts WHERE rowid = ?`
	if st.IsPostgreSQL() {
		clearDocument = `UPDATE messages SET search_fts = NULL WHERE id = ?`
	}
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(clearDocument), id)
	require.NoError(err)
	ctx := t.Context()
	searchQuery := &search.Query{TextTerms: []string{"orchard"}}
	ids, total, err := st.SearchMessageIDsQueryContext(ctx, searchQuery, 10)
	require.NoError(err)
	assert.Empty(ids)
	assert.Zero(total)
	require.NoError(st.IndexStoredMessageContext(ctx, id))
	ids, total, err = st.SearchMessageIDsQueryContext(ctx, searchQuery, 10)
	require.NoError(err)
	assert.Equal([]int64{id}, ids)
	assert.Equal(int64(1), total)
}

func TestRefreshPhoneSenderFTSReindexesEveryPage(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	st := f.Store
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	const phone = "+12025550142"
	sender, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "whatsapp")
	require.NoError(err)
	var want []int64
	for _, tc := range []struct {
		id, messageType string
	}{{"a", "whatsapp"}, {"b", "whatsapp"}, {"other", "sms"}, {"c", "whatsapp"}, {"d", "whatsapp"}} {
		id := f.CreateMessage(tc.id)
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET message_type = ?, sender_id = ? WHERE id = ?`), tc.messageType, sender, id)
		require.NoError(err)
		require.NoError(st.IndexStoredMessageContext(t.Context(), id))
		if tc.messageType == "whatsapp" {
			want = append(want, id)
		}
	}
	for _, call := range []struct {
		name  string
		named bool
	}{{"Bobbert", true}, {"Bobbert", false}, {"Replacement", false}} {
		id, named, err := st.EnsureNamedParticipantByPhone(t.Context(), phone, call.name, "whatsapp")
		require.NoError(err)
		assert.Equal(sender, id)
		assert.Equal(call.named, named, call.name)
	}
	// The last page is full, so the walk must also stop on an empty one.
	require.NoError(store.RefreshPhoneSenderFTSPagesForTest(t.Context(), st, phone, "whatsapp", 2))
	ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"Bobbert"}}, 10)
	require.NoError(err)
	assert.ElementsMatch(want, ids)
}
