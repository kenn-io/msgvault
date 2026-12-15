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

func TestImportLinksRespectBothEndpoints(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "sender-links.db"))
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
	owner := put("owner", "denied@example.test")
	peer := put("peer", "allowed@example.test")
	_, err = st.DB().ExecContext(ctx, `INSERT INTO import_message_links(message_id,target_source,target_id) VALUES (?,?,?)`, owner, "restricted", "peer")
	require.NoError(t, err)
	for id, other := range map[int64]int64{owner: peer, peer: owner} {
		msg, err := st.GetMessageContext(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, []int64{other}, msg.LinkedMessageIDs)
	}
	scoped := sourcescope.WithIncomingSenders(ctx, map[int64][]string{src.ID: {"allowed@example.test"}})
	msg, err := st.GetMessageContext(scoped, peer)
	require.NoError(t, err)
	assert.Empty(t, msg.LinkedMessageIDs)
	scoped = sourcescope.WithSourceIDs(ctx, []int64{})
	links, err := resolveImportLinks(scoped, st.DB(), st.Rebind, st.dialect.UnicodeLowerExpression, "", []int64{peer})
	require.NoError(t, err)
	assert.Empty(t, links)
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
	assert.Contains(t, plan, "idx_import_message_links_target")
	for _, line := range r.details {
		// SQLite currently scans a covering index for owner.
		assert.NotRegexp(t, `\bSCAN owner$`, line)
		for _, alias := range []string{"m", "h", "t", "l"} {
			assert.NotRegexp(t, `\bSCAN `+alias+`(?:\s|$)`, line)
		}
	}
}
