package fbmessenger

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestReviewNamedMatchPrecedesSenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "Alice", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok\n\n[reacted: x]", bodyFound: true}}
	messages := []Message{
		{SentAt: stamp, Body: old[0].body, IdentityBody: old[0].body},
		{SentAt: stamp, SenderName: "Alice", Body: "ok\n\n[reacted: y]", IdentityBody: "ok"},
	}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[1])
	assert.NotEqual(t, key, keys[0])
}

func TestReviewSenderlessCandidateAppearsOnce(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok", bodyFound: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[0])
}

func reviewThreadDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	return root, dir
}

func reviewWrite(t *testing.T, dir, filename, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644))
}

func reviewJSON(messages string) string {
	return `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
}

func reviewImport(t *testing.T, st *store.Store, root, format string) {
	t.Helper()
	summary := importFixtureFormat(t, st, root, format, true)
	require.False(t, summary.HardErrors)
}

func TestReviewAmbiguousReactionsLeaveThreadUnchanged(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	message := func(reaction string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	reviewWrite(t, dir, "message_1.json", reviewJSON(message("a")+","+message("b")))
	reviewImport(t, st, root, "json")
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Bob","timestamp_ms":1599999999000,"content":"new"},`+message("c")))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.False(t, summary.HardErrors)
	assert.Equal(t, 3, countMessages(t, st, ""))
	var reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value = 'c'`).Scan(&reactions))
	assert.Zero(t, reactions)
}

func TestReviewUnknownMessageKeyStopsImport(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	reviewImport(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = REPLACE(source_message_id, '__v1:', '__v2:')`)
	require.NoError(t, err)
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestReviewWiderExportReplacesRawSnapshot(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	a := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"A"}`
	b := `{"sender_name":"Alice","timestamp_ms":1600000001000,"content":"B"}`
	c := `{"sender_name":"Alice","timestamp_ms":1600000002000,"content":"C"}`
	reviewWrite(t, dir, "message_1.json", reviewJSON(b+","+c))
	reviewImport(t, st, root, "json")
	wider := reviewJSON(a + "," + b + "," + c)
	reviewWrite(t, dir, "message_1.json", wider)
	reviewImport(t, st, root, "json")
	var count int
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MAX(message_id) FROM message_raw`).Scan(&count, &id))
	assert.Equal(t, 1, count)
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	assert.JSONEq(t, "["+wider+"]", string(raw))
}

func TestReviewIncompletePositionalMessageStopsRetry(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	reviewImport(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	summary := importFixtureFormat(t, st, root, "json", true)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestReviewAttachmentRecovery(t *testing.T) {
	t.Run("missing text body does not claim a photo", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
		require.NoError(t, err)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`))
		reviewImport(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
	t.Run("complete text stays separate", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		write := func(extra string) {
			reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"`+extra+`}`))
		}
		write("")
		reviewImport(t, st, root, "json")
		write(`,"photos":[{"uri":"a.jpg"}]`)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
	t.Run("partial attachment write is retried", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE source_attachment_id = 'b.jpg'`)
		require.NoError(t, err)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
		assert.Len(t, attachmentRows(t, st), 2)
	})
	t.Run("partial positional attachment write is retried", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE source_attachment_id = 'b.jpg'`)
		require.NoError(t, err)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
		assert.Len(t, attachmentRows(t, st), 2)
	})
}

func TestReviewEditedMessageKeepsRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	write := func(body string) {
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"`+body+`"}`))
	}
	write("before")
	reviewImport(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	write("after")
	reviewImport(t, st, root, "json")
	assert.Equal(t, 1, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "after", body)
}

func TestReviewHTMLSecondsStayOnOriginalRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	first := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:05 PM</div>`
	second := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:30 PM</div>`
	write := func(messages string) {
		reviewWrite(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+messages+`</body></html>`)
	}
	write(first + second)
	reviewImport(t, st, root, "html")
	var firstID int64
	var before time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id, sent_at FROM messages ORDER BY sent_at LIMIT 1`).Scan(&firstID, &before))
	write(second)
	reviewImport(t, st, root, "html")
	var after time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sent_at FROM messages WHERE id = ?`), firstID).Scan(&after))
	assert.Equal(t, before, after)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestReviewJSONDoesNotOverwriteHTML(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>html message</div><div>Sep 13, 2020, 12:27 PM</div></body></html>`)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"}`))
	reviewImport(t, st, root, "both")
	var id int64
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id, b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id LIKE '%__html_%'`).Scan(&id, &body))
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"},{"timestamp_ms":1600000020000}`))
	reviewImport(t, st, root, "both")
	var after string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&after))
	assert.Equal(t, body, after)
	assert.Equal(t, 3, countMessages(t, st, ""))
}

func TestReviewRepeatedAttachmentReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"a.jpg"}]}`))
	reviewImport(t, st, root, "json")
	for range 2 {
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
		assert.Len(t, attachmentRows(t, st), 1)
	}
}
