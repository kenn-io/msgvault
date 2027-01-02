package dbtest

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// SeedLiveMessages inserts n messages (one source, conversation, participant,
// and a 'from' recipient each) so ListMessages exercises its real joins. Every
// other message is marked deleted_from_source so the live-messages predicate is
// selective, mirroring an archive that retains source-deleted messages.
func SeedLiveMessages(tb testing.TB, db *sql.DB, n int) {
	tb.Helper()
	ctx := tb.Context()
	_, err := db.ExecContext(ctx,
		`INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'bench@example.com')`)
	require.NoError(tb, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
		 VALUES (1, 1, 'conv1', 'email')`)
	require.NoError(tb, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO participants (id, email_address, display_name) VALUES (1, 'sender@example.com', 'Sender')`)
	require.NoError(tb, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(tb, err)
	defer func() { _ = tx.Rollback() }()
	msgStmt, err := tx.PrepareContext(ctx, `INSERT INTO messages
		(id, conversation_id, source_id, source_message_id, message_type,
		 sent_at, subject, snippet, size_estimate, deleted_from_source_at)
		VALUES (?, 1, 1, ?, 'email', ?, ?, ?, ?, ?)`)
	require.NoError(tb, err)
	defer func() { _ = msgStmt.Close() }()
	recStmt, err := tx.PrepareContext(ctx, `INSERT INTO message_recipients
		(message_id, participant_id, recipient_type) VALUES (?, 1, 'from')`)
	require.NoError(tb, err)
	defer func() { _ = recStmt.Close() }()

	base := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= n; i++ {
		sentAt := base.Add(time.Duration(i) * time.Minute)
		var deleted any
		if i%2 == 0 {
			deleted = sentAt
		}
		_, err = msgStmt.ExecContext(ctx, i, fmt.Sprintf("m%d", i), sentAt,
			fmt.Sprintf("Subject %d", i), fmt.Sprintf("snippet %d", i), 1000+i, deleted)
		require.NoError(tb, err)
		_, err = recStmt.ExecContext(ctx, i)
		require.NoError(tb, err)
	}
	require.NoError(tb, tx.Commit())
}
