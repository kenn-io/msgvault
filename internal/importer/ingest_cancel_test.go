package importer

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestIngestRawMessage_CanceledAfterMessageCommitFinishesAttachmentSearchAndReplyParent(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("test", "owner@example.test")
	require.NoError(err, "get/create source")
	attachmentsDir := filepath.Join(t.TempDir(), "attachments")
	parent := email.NewMessage().
		From("owner@example.test").
		To("Sender Example <sender@example.test>").
		Subject("Question").
		Header("Message-ID", "<parent@example.test>").
		Bytes()
	require.NoError(IngestRawMessage(
		t.Context(), st,
		src.ID, "owner@example.test", attachmentsDir,
		nil, "source-msg-parent", "parenthash",
		parent, time.Time{}, slog.New(slog.DiscardHandler),
		nil))
	raw := email.NewMessage().
		From("Sender Example <sender@example.test>").
		To("owner@example.test").
		Subject("Cancel after commit").
		Header("Message-ID", "<reply@example.test>").
		Header("In-Reply-To", "<parent@example.test>").
		Body("postcommitimportneedle body.").
		WithAttachment("report.bin", "application/octet-stream", []byte("attachment bytes")).
		Bytes()

	db := st.DB()
	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(db.QueryRowContext(queryCtx,
			`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`, "source-msg-cancel").Scan(&count))
		return count > 0
	})

	err = IngestRawMessage(
		ctx, st,
		src.ID, "owner@example.test", attachmentsDir,
		nil, "source-msg-cancel", "fakehash",
		raw, time.Time{}, slog.New(slog.DiscardHandler),
		nil)
	require.NoError(err, "the message is complete, so the importer does not count it as failed")
	require.True(canceled(), "cancellation landed after the message commit")

	var messageID int64
	var hasAttachments bool
	var attachmentCount int
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT id, has_attachments, attachment_count FROM messages
		WHERE source_message_id = ?`, "source-msg-cancel",
	).Scan(&messageID, &hasAttachments, &attachmentCount))
	assert.True(hasAttachments, "has_attachments")
	assert.Equal(1, attachmentCount, "attachment_count")

	var storedAttachments int
	require.NoError(db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM attachments WHERE message_id = ?`, messageID,
	).Scan(&storedAttachments))
	assert.Equal(1, storedAttachments, "attachment rows")

	var indexed int
	require.NoError(db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'postcommitimportneedle'`,
	).Scan(&indexed))
	assert.Equal(1, indexed, "search index rows")

	// A later run skips this message because it is archived, so the reply
	// link can only come from what this run recorded.
	require.NoError(st.ResolveEmailReplyParentsContext(t.Context(), src.ID, 0, nil))
	var replyParent string
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT parent.source_message_id FROM messages reply
		JOIN messages parent ON parent.id = reply.reply_to_message_id
		WHERE reply.id = ?`, messageID,
	).Scan(&replyParent))
	assert.Equal("source-msg-parent", replyParent, "reply parent")
}
