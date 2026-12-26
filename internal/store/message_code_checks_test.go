package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const signInCode = "Your verification code is 482913"

func TestMessageCodeChecksFollowTheMessage(t *testing.T) {
	t.Run("new archive", func(t *testing.T) { testMessageCodeChecks(t, testutil.NewTestStore(t)) })
	t.Run("upgraded archive", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		drop := []string{`DROP FUNCTION recheck_message_codes CASCADE`}
		if !st.IsPostgreSQL() {
			drop = nil
			for _, name := range []string{"subject", "body_insert", "body_update", "title", "attachments_insert", "attachments_update", "attachments_delete",
				"voice_transcripts_insert", "voice_transcripts_update", "voice_transcripts_delete"} {
				drop = append(drop, `DROP TRIGGER trg_message_code_checks_`+name)
			}
		}
		// The previous version had all other triggers already.
		for _, statement := range append(drop, `DROP TABLE message_code_checks`,
			`UPDATE applied_migrations SET name = 'message_and_attachment_triggers_v12' WHERE name = 'message_and_attachment_triggers_v13'`,
			`UPDATE archive_metadata SET value = '85' WHERE key = 'schema_version'`) {
			_, err := st.DB().ExecContext(t.Context(), statement)
			require.NoError(t, err, statement)
		}
		require.NoError(t, st.InitSchemaContext(t.Context()))
		testMessageCodeChecks(t, st)
	})
}

func testMessageCodeChecks(t *testing.T, st *store.Store) {
	t.Helper()
	source, err := st.GetOrCreateSource("gmail", "work@example.com")
	require.NoError(t, err)
	persist := func(key, subject, body string) int64 {
		t.Helper()
		id, err := st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: source.ID, SourceMessageID: key, MessageType: "email", Subject: sql.NullString{String: subject, Valid: true}},
			BodyText:     sql.NullString{String: body, Valid: true},
			Conversation: &store.ConversationPersistData{SourceConversationID: key, Title: subject},
		})
		require.NoError(t, err)
		return id
	}
	check := func() {
		t.Helper()
		settleFeedClock(t, st) // changes of the current instant are not listed yet
		for more := true; more; {
			var err error
			_, more, err = st.CheckMessageCodesContext(t.Context(), 2)
			require.NoError(t, err)
		}
	}
	plain := persist("plain", "Lunch", "At noon?")
	persist("code", "Sign in", signInCode)
	other := persist("other", "Report", "Attached.")
	free := func() []int64 {
		t.Helper()
		rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id FROM messages m WHERE `+sourcescope.CodeFreeCondition("m")+` ORDER BY m.id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var got []int64
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			got = append(got, id)
		}
		require.NoError(t, rows.Err())
		return got
	}
	assert.Empty(t, free(), "no message counts before it was checked")
	check()
	require.Equal(t, []int64{plain, other}, free())

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name         string
		change, undo func()
	}{
		{"body", func() { exec(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`, signInCode, plain) },
			func() { exec(`UPDATE message_bodies SET body_text = 'At noon?' WHERE message_id = ?`, plain) }},
		{"subject", func() { exec(`UPDATE messages SET subject = ? WHERE id = ?`, signInCode, plain) },
			func() { exec(`UPDATE messages SET subject = 'Lunch' WHERE id = ?`, plain) }},
		{"conversation title", func() {
			exec(`UPDATE conversations SET title = ? WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`, signInCode, plain)
		}, func() {
			exec(`UPDATE conversations SET title = 'Lunch' WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`, plain)
		}},
		{"attachment", func() {
			exec(`INSERT INTO attachments (message_id, filename, storage_path) VALUES (?, ?, '')`, plain, signInCode+".txt")
		}, func() { exec(`DELETE FROM attachments WHERE message_id = ?`, plain) }},
		{"voice transcript", func() {
			exec(`INSERT INTO voice_transcripts (message_id, attachment_id, vault_uid, source_id, source_version_id, content_version_id, transcript_text)
				VALUES (?, 1, 'v', 's', 'sv', 'cv', ?)`, plain, signInCode)
		}, func() { exec(`DELETE FROM voice_transcripts WHERE message_id = ?`, plain) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settleFeedClock(t, st)
			tc.change()
			assert.Equal(t, []int64{other}, free(), "a changed message does not count before the next check")
			check()
			assert.Equal(t, []int64{other}, free())
			settleFeedClock(t, st)
			tc.undo()
			check()
			assert.Equal(t, []int64{plain, other}, free())
		})
	}

	if !st.IsPostgreSQL() {
		// The clock of SQLite can show the same time for a check and the next change.
		for name, change := range map[string]string{
			"body":    `UPDATE message_bodies SET body_text = body_text || '!' WHERE message_id = ?`,
			"subject": `UPDATE messages SET subject = subject || '!' WHERE id = ?`,
			"preview": `UPDATE messages SET snippet = COALESCE(snippet, '') || '!' WHERE id = ?`,
		} {
			exec(change, plain)
			var pending bool
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT content_changed_at IS NULL FROM message_code_checks WHERE message_id = ?`, plain).Scan(&pending))
			assert.True(t, pending, name)
			check()
			require.Equal(t, []int64{plain, other}, free())
		}
	}

	exec(`UPDATE archive_metadata SET value = '0|' || value WHERE key = 'message_code_check'`)
	_, _, err = st.CheckMessageCodesContext(t.Context(), 1)
	require.NoError(t, err)
	assert.Less(t, len(free()), 2, "new rules start over with every message")
	check()
	assert.Equal(t, []int64{plain, other}, free())
}

// On PostgreSQL a writer can change a message for a while before others see it.
func TestMessageCodeCheckWaitsForWriters(t *testing.T) {
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("SQLite has only one writer at a time")
	}
	_, message, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "work@example.com", "message", "Lunch", "At noon?")
	require.NoError(t, err)
	settleFeedClock(t, st)
	var free bool
	isFree := func() bool {
		t.Helper()
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM messages m WHERE `+sourcescope.CodeFreeCondition("m")+`)`).Scan(&free))
		return free
	}
	writer, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()
	_, err = writer.ExecContext(t.Context(), `INSERT INTO attachments (message_id, filename, storage_path) VALUES ($1, $2, '')`, message, signInCode+".txt")
	require.NoError(t, err)
	_, _, err = st.CheckMessageCodesContext(t.Context(), 10)
	require.NoError(t, err)
	assert.False(t, isFree(), "a check now would miss the new attachment")
	require.NoError(t, writer.Commit())
	_, _, err = st.CheckMessageCodesContext(t.Context(), 10)
	require.NoError(t, err)
	assert.False(t, isFree())
	var checked int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_code_checks WHERE has_code`).Scan(&checked))
	assert.Equal(t, 1, checked)
}
