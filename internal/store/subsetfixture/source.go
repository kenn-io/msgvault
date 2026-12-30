// Package subsetfixture seeds the source archive shared by the subset-copy
// tests. It must not import internal/store, whose own tests use it.
package subsetfixture

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/sqliteutil"
)

// SeedSource inserts one source, its participants, conversations, labels, and
// msgCount messages into the initialized SQLite archive at dbPath.
func SeedSource(t *testing.T, dbPath string, msgCount int) {
	t.Helper()
	require := require.New(t)

	db, err := sql.Open(sqliteutil.DriverName(), dbPath+"?_foreign_keys=OFF")
	require.NoError(err, "open db")
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(t.Context(), `INSERT INTO sources (id, source_type, identifier)
		VALUES (1, 'gmail', 'test@example.com')`)
	require.NoError(err, "insert source")

	_, err = db.ExecContext(t.Context(), `
		INSERT INTO participants
			(id, email_address, display_name, domain)
		VALUES
			(1, 'alice@example.com', 'Alice', 'example.com'),
			(2, 'bob@example.com', 'Bob', 'example.com'),
			(3, 'charlie@example.com', 'Charlie', 'example.com')`)
	require.NoError(err, "insert participants")

	_, err = db.ExecContext(t.Context(), `
		INSERT INTO participant_identifiers
			(id, participant_id, identifier_type, identifier_value)
		VALUES
			(1, 1, 'email', 'alice@example.com'),
			(2, 2, 'email', 'bob@example.com'),
			(3, 3, 'email', 'charlie@example.com')`)
	require.NoError(err, "insert participant_identifiers")

	_, err = db.ExecContext(t.Context(), `
		INSERT INTO conversations
			(id, source_id, conversation_type, title,
			 message_count, participant_count)
		VALUES
			(1, 1, 'email_thread', 'Thread 1', 5, 2),
			(2, 1, 'email_thread', 'Thread 2', 5, 2)`)
	require.NoError(err, "insert conversations")

	_, err = db.ExecContext(t.Context(), `
		INSERT INTO conversation_participants
			(conversation_id, participant_id)
		VALUES (1, 1), (1, 2), (2, 2), (2, 3)`)
	require.NoError(err, "insert conversation_participants")

	_, err = db.ExecContext(t.Context(), `
		INSERT INTO labels (id, source_id, name, label_type)
		VALUES
			(1, 1, 'INBOX', 'system'),
			(2, 1, 'SENT', 'system'),
			(3, 1, 'Work', 'user')`)
	require.NoError(err, "insert labels")

	for i := 1; i <= msgCount; i++ {
		convID := 1
		senderID := 1
		if i > msgCount/2 {
			convID = 2
			senderID = 2
		}

		_, err = db.ExecContext(t.Context(), `
			INSERT INTO messages
				(id, conversation_id, source_id, source_message_id,
				 message_type, sent_at, sender_id, subject)
			VALUES (?, ?, 1, ?,
				'email',
				datetime('2024-01-01', '+' || ? || ' hours'),
				?, ?)`,
			i, convID, fmt.Sprintf("msg_%d", i),
			i, senderID, "Subject "+string(rune('A'+i%26)))
		require.NoError(err, "insert message %d", i)

		_, err = db.ExecContext(
			t.Context(),
			`INSERT INTO message_bodies (message_id, body_text)
			 VALUES (?, ?)`,
			i, "Body of message "+string(rune('A'+i%26)))
		require.NoError(err, "insert message_body %d", i)

		_, err = db.ExecContext(
			t.Context(),
			`INSERT INTO message_recipients
				(message_id, participant_id, recipient_type)
			 VALUES (?, ?, 'from')`,
			i, senderID)
		require.NoError(err, "insert message_recipient from %d", i)

		toID := 2
		if senderID == 2 {
			toID = 3
		}
		_, err = db.ExecContext(
			t.Context(),
			`INSERT INTO message_recipients
				(message_id, participant_id, recipient_type)
			 VALUES (?, ?, 'to')`,
			i, toID)
		require.NoError(err, "insert message_recipient to %d", i)

		labelID := (i % 3) + 1
		_, err = db.ExecContext(
			t.Context(),
			`INSERT INTO message_labels (message_id, label_id)
			 VALUES (?, ?)`,
			i, labelID)
		require.NoError(err, "insert message_label %d", i)
	}
}
