package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMailKindInputReadsOneSnapshot(t *testing.T) {
	base := newRFC822IDBackfillBackendStore(t)
	ctx := t.Context()
	source, err := base.GetOrCreateSource("test", "reader@example.test")
	require.NoError(t, err)
	conversation, err := base.EnsureConversation(ctx, source.ID, "thread", "Synthetic")
	require.NoError(t, err)
	id, err := base.UpsertMessageContext(ctx, &Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "snapshot", MessageType: "email", Subject: sql.NullString{String: "Old subject", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, base.UpsertMessageBodyContext(ctx, id, sql.NullString{String: "Old body", Valid: true}, sql.NullString{}))

	replaced := false
	gate := &meetingProjectionGate{before: func(ctx context.Context, query string, _ []driver.NamedValue) error {
		if !replaced && strings.Contains(query, "FROM message_bodies WHERE message_id =") {
			replaced = true
			tx, err := base.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err = tx.ExecContext(ctx, `UPDATE messages SET subject = ? WHERE id = ?`, "New subject", id); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE message_bodies SET body_text = ? WHERE message_id = ?`, "New body", id); err != nil {
				return err
			}
			return tx.Commit()
		}
		return nil
	}}
	st := gatedMeetingProjectionStore(t, base, gate)
	in, _, err := st.MailKindInputContext(ctx, id)
	require.NoError(t, err)
	require.True(t, replaced, "the replacement must commit during the body query")
	assert.Equal(t, "Old subject", in.Subject)
	assert.Equal(t, "Old body", in.BodyText)
}
