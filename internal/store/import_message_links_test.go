package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
)

func TestImportLinksHideClaimsFromRestrictedSenders(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sender-links.db")
	st, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())
	src, err := st.GetOrCreateSource("message_import", "restricted")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, src.ID, "orders", "Orders")
	require.NoError(t, err)
	put := func(id, address string) int64 {
		message, err := st.UpsertMessage(&Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: id, MessageType: "order"})
		require.NoError(t, err)
		participant, err := st.EnsureParticipant(address, "", "example.test")
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, `INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES (?,?,'from',?)`, message, participant, address)
		require.NoError(t, err)
		return message
	}
	live := put("live", "allowed@example.test")
	peer := put("peer", "allowed@example.test")
	hidden := put("hidden", "denied@example.test")
	_, err = st.DB().ExecContext(ctx, `INSERT INTO import_message_links(message_id,target_source,target_id) VALUES (?,?,?)`, hidden, "restricted", "peer")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET deleted_at=CURRENT_TIMESTAMP,delete_batch_id='test-batch' WHERE id=?`, hidden)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO meeting_copy_survivors(message_id,survivor_message_id) VALUES (?,?)`, hidden, live)
	require.NoError(t, err)
	scoped := sourcescope.WithIncomingSenders(ctx, map[int64][]string{src.ID: {"allowed@example.test"}})
	allowed := sourcescope.WithIncomingSenders(ctx, map[int64][]string{src.ID: {"allowed@example.test", "denied@example.test"}})
	check := func(archive *Store) {
		t.Helper()
		for id, other := range map[int64]int64{live: peer, peer: live} {
			msg, err := archive.GetMessageContext(scoped, id)
			require.NoError(t, err)
			assert.Empty(t, msg.LinkedMessageIDs)
			for _, reader := range []context.Context{ctx, allowed} {
				msg, err = archive.GetMessageContext(reader, id)
				require.NoError(t, err)
				assert.Equal(t, []int64{other}, msg.LinkedMessageIDs)
			}
		}
	}
	checkSubset := func() {
		t.Helper()
		dir := t.TempDir()
		_, err := CopySubset(ctx, path, dir, 10, false)
		require.NoError(t, err)
		copied, err := Open(filepath.Join(dir, "msgvault.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, copied.Close()) })
		check(copied)
	}
	check(st)
	checkSubset()
	_, err = st.DeleteDedupedBatchesContext(ctx, []string{"test-batch"})
	require.NoError(t, err)
	check(st)
	checkSubset()
	// A later purge resolves the link from the earlier pin, not the deleted owner.
	later := put("later", "allowed@example.test")
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET deleted_at=CURRENT_TIMESTAMP,delete_batch_id='later-batch' WHERE id=?`, later)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO meeting_copy_survivors(message_id,survivor_message_id) VALUES (?,?)`, later, live)
	require.NoError(t, err)
	_, _, err = st.DeleteAllDedupedContext(ctx)
	require.NoError(t, err)
	check(st)
}

type linkPlanReader struct {
	SQLReader

	details []string
}

func (r *linkPlanReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := r.SQLReader.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		r.details = append(r.details, detail)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return r.SQLReader.QueryContext(ctx, query, args...) //nolint:sqlclosecheck // The caller closes the returned rows.
}

func TestImportLinksQueryUsesIndexes(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "plan.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())
	src, err := st.GetOrCreateSource("message_import", "plan")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "orders", "Orders")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "a", MessageType: "order"})
	require.NoError(t, err)
	r := &linkPlanReader{SQLReader: st.DB()}
	_, err = resolveImportLinks(t.Context(), r, st.Rebind, st.dialect.UnicodeLowerExpression, "", []int64{id})
	require.NoError(t, err)
	plan := strings.Join(r.details, "\n")
	assert.Contains(t, plan, "idx_meeting_copy_survivors_survivor")
	assert.Contains(t, plan, "idx_source_merge_messages_survivor")
	for _, line := range r.details {
		// SQLite currently scans a covering index for owner.
		assert.NotRegexp(t, `\bSCAN owner$`, line)
		for _, alias := range []string{"m", "h", "t", "l"} {
			assert.NotRegexp(t, `\bSCAN `+alias+`(?:\s|$)`, line)
		}
	}
}
