package fbmessenger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_StableKeysAcrossExports(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(times ...int64) {
		t.Helper()
		var messages []map[string]any
		for _, ts := range times {
			m := map[string]any{"sender_name": "Alice", "timestamp_ms": ts, "content": fmt.Sprintf("message %d", ts), "type": "Generic"}
			if ts == 1600000001000 {
				m["reactions"] = []map[string]any{{"reaction": "x", "actor": "Alice"}}
				m["photos"] = []map[string]any{{"uri": "missing.jpg"}}
			}
			messages = append(messages, m)
		}
		data, err := json.Marshal(map[string]any{"participants": []map[string]any{{"name": "Alice"}}, "title": "Alice", "messages": messages})
		require.NoError(t, err)
		writeMessengerFile(t, dir, "message_1.json", string(data))
	}
	idFor := func(ts int64) int64 {
		t.Helper()
		var id int64
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT m.id FROM messages m JOIN message_bodies b ON b.message_id=m.id WHERE b.body_text LIKE ?`), fmt.Sprintf("message %d%%", ts)).Scan(&id)
		require.NoError(t, err)
		return id
	}
	write(1600000001000, 1600000002000)
	importFixture(t, st, root)
	b := idFor(1600000001000)
	c := idFor(1600000002000)
	write(1600000000000, 1600000001000, 1600000002000)
	importFixture(t, st, root)
	assert.Equal(t, 3, countMessages(t, st, ""))
	assert.Equal(t, b, idFor(1600000001000))
	var reactions, attachments int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT (SELECT COUNT(*) FROM reactions WHERE message_id=?), (SELECT COUNT(*) FROM attachments WHERE message_id=?)`), b, b).Scan(&reactions, &attachments))
	assert.Equal(t, 1, reactions)
	assert.Equal(t, 1, attachments)
	a := idFor(1600000000000)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT (SELECT COUNT(*) FROM reactions WHERE message_id=?), (SELECT COUNT(*) FROM attachments WHERE message_id=?)`), a, a).Scan(&reactions, &attachments))
	assert.Zero(t, reactions)
	assert.Zero(t, attachments)
	write(1600000000000, 1600000002000)
	importFixture(t, st, root)
	assert.Equal(t, 3, countMessages(t, st, ""))
	assert.Equal(t, b, idFor(1600000001000))
	assert.Equal(t, c, idFor(1600000002000))
}

func usePositionalKeys(t *testing.T, st *store.Store) {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id ORDER BY c.source_conversation_id, m.sent_at, m.id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	type row struct {
		id     int64
		thread string
	}
	var old []row
	for rows.Next() {
		var r row
		require.NoError(t, rows.Scan(&r.id, &r.thread))
		old = append(old, r)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	counts := map[string]int{}
	for _, r := range old {
		key := fmt.Sprintf("%s__%d", r.thread, counts[r.thread])
		counts[r.thread]++
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id=? WHERE id=?`), key, r.id)
		require.NoError(t, err)
	}
}

func TestImportDYI_SameBodyDifferentSenders(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(messages string) {
		t.Helper()
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(messages))
	}
	alice := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"yes"}`
	bob := `{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"yes"}`
	write(alice + "," + bob)
	importFixture(t, st, root)
	var before int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id FROM messages m JOIN message_recipients r ON r.message_id=m.id WHERE r.recipient_type='from' AND r.display_name='Bob'`).Scan(&before))
	write(bob)
	importFixture(t, st, root)
	var after int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id FROM messages m JOIN message_recipients r ON r.message_id=m.id WHERE r.recipient_type='from' AND r.display_name='Bob'`).Scan(&after))
	assert.Equal(t, before, after)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func identicalLegacyMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	data := `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="a.jpg"><div>Sep 13, 2020, 12:26 PM</div><div>Alice</div><div>ok</div><img src="b.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`
	writeMessengerFile(t, dir, "message_1.html", data)
	importFixture(t, st, root)
	before := attachmentRows(t, st)
	usePositionalKeys(t, st)
	importFixture(t, st, root)
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Len(t, before, 2)
	assert.Equal(t, before, attachmentRows(t, st))
}

func attachmentRows(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT message_id, COALESCE(source_attachment_id, ''), COALESCE(filename, '') FROM attachments ORDER BY message_id, source_attachment_id, filename`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var result []string
	for rows.Next() {
		var id int64
		var source, filename string
		require.NoError(t, rows.Scan(&id, &source, &filename))
		result = append(result, fmt.Sprintf("%d:%s:%s", id, source, filename))
	}
	require.NoError(t, rows.Err())
	return result
}

func TestImportDYI_IdenticalMessageAttachmentReplay(t *testing.T) {
	t.Run("HTML positional", identicalLegacyMessages)
	t.Run("JSON content key", identicalMessageAttachmentReplay)
}

func identicalMessageAttachmentReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(messages string) {
		t.Helper()
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(messages))
	}
	a := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`
	b := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"b.jpg"}]}`
	write(a + "," + b)
	importFixture(t, st, root)
	before := attachmentRows(t, st)
	require.Len(t, before, 2)
	write(b)
	for range 2 {
		importFixture(t, st, root)
		assert.Equal(t, 2, countMessages(t, st, ""))
		assert.Equal(t, before, attachmentRows(t, st))
	}
}

func TestMessageKeySenderlessChangedReaction(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := func(sender string) string {
		return "thread__" + contentKeyVersion + messageContentKey(1000, sender, "ok", nil) + "-0"
	}
	archived := func(sender string) archivedMessage {
		return archivedMessage{stamp: 1000, key: key(sender), sender: sender, body: "ok\n\n[reacted: x (Alice)]", bodyFound: true}
	}
	incoming := Message{SentAt: stamp, Body: "ok\n\n[reacted: y (Alice)]", IdentityBody: "ok"}
	t.Run("unique", func(t *testing.T) {
		keys, err := assignMessageKeys([]Message{incoming}, []archivedMessage{archived("Alice")}, "thread__")
		require.NoError(t, err)
		assert.Equal(t, key("Alice"), keys[0])
	})
	t.Run("multiple saved messages", func(t *testing.T) {
		keys, err := assignMessageKeys([]Message{incoming}, []archivedMessage{archived("Alice"), archived("Bob")}, "thread__")
		require.NoError(t, err)
		assert.NotEqual(t, key("Alice"), keys[0])
		assert.NotEqual(t, key("Bob"), keys[0])
	})
	t.Run("multiple incoming messages", func(t *testing.T) {
		keys, err := assignMessageKeys([]Message{incoming, incoming}, []archivedMessage{archived("Alice")}, "thread__")
		require.NoError(t, err)
		assert.NotContains(t, keys, key("Alice"))
	})
}

func messengerThreadDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	return root, dir
}

func writeMessengerFile(t *testing.T, dir, filename, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644))
}

func messengerJSON(messages string) string {
	return `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
}

func importMessengerFixture(t *testing.T, st *store.Store, root, format string) {
	t.Helper()
	summary := importFixtureFormat(t, st, root, format, true)
	require.False(t, summary.HardErrors)
}

func TestImportDYI_SameTimestampKeepsPriorDetails(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"first","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importMessengerFixture(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"second"}`))
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Contains(t, body, "first")
	var reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), id).Scan(&reactions))
	assert.Equal(t, 1, reactions)
	var secondID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE id <> ?`), id).Scan(&secondID))
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"third"}`))
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 3, countMessages(t, st, ""))
	body, err = st.GetMessageBodyText(t.Context(), secondID)
	require.NoError(t, err)
	assert.Equal(t, "second", body)
}

func TestArchivedMessagesFiltersTimestamps(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"first"},{"sender_name":"Alice","timestamp_ms":1600000001000,"content":"second"}`))
	importMessengerFixture(t, st, root, "json")
	var sourceID, convID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id, conversation_id FROM messages LIMIT 1`).Scan(&sourceID, &convID))
	old, err := archivedMessages(t.Context(), st, sourceID, convID, "inbox/alice_TEST__", map[int64]bool{1600000000000: true})
	require.NoError(t, err)
	require.Len(t, old, 1)
	assert.Equal(t, "first", old[0].body)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = REPLACE(source_message_id, '__v1:', '__v2:') WHERE id <> ?`), old[0].id)
	require.NoError(t, err)
	_, err = archivedMessages(t.Context(), st, sourceID, convID, "inbox/alice_TEST__", map[int64]bool{1600000000000: true})
	require.ErrorContains(t, err, "unknown message key")
}

func TestImportDYI_JSONDoesNotOverwriteHTML(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>html message</div><div>Sep 13, 2020, 12:27 PM</div></body></html>`)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"}`))
	importMessengerFixture(t, st, root, "both")
	var id int64
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id, b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id LIKE '%__html_%'`).Scan(&id, &body))
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"},{"timestamp_ms":1600000020000}`))
	importMessengerFixture(t, st, root, "both")
	var after string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&after))
	assert.Equal(t, body, after)
	assert.Equal(t, 3, countMessages(t, st, ""))
}

func TestImportDYI_SenderlessChangedReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importMessengerFixture(t, st, root, "json")
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"y","actor":"Alice"}]}`))
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 1, countMessages(t, st, ""))
	var sender string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT display_name FROM message_recipients WHERE recipient_type = 'from'`).Scan(&sender))
	assert.Equal(t, "Alice", sender)
}

func TestImportDYI_IdenticalLegacyMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message+","+message))
	importMessengerFixture(t, st, root, "json")
	usePositionalKeys(t, st)
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestSenderlessChangedReactionAttachmentCollation(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	st.DB().SetMaxOpenConns(1)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"Z.jpg"},{"uri":"a.jpg"}],"reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importMessengerFixture(t, st, root, "json")
	var sourceID, convID int64
	var key string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id, conversation_id, source_message_id FROM messages`).Scan(&sourceID, &convID, &key))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TEMP VIEW attachments AS SELECT message_id, source_attachment_id COLLATE NOCASE AS source_attachment_id FROM main.attachments`)
	require.NoError(t, err)
	old, err := archivedMessages(t.Context(), st, sourceID, convID, "inbox/alice_TEST__", map[int64]bool{1600000000000: true})
	require.NoError(t, err)
	require.Len(t, old, 1)
	incoming := Message{SentAt: time.UnixMilli(1600000000000), Body: "ok\n\n[reacted: y (Alice)]", IdentityBody: "ok", Attachments: []Attachment{{URI: "Z.jpg"}, {URI: "a.jpg"}}}
	keys, err := assignMessageKeys([]Message{incoming}, old, "inbox/alice_TEST__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[0])
}
