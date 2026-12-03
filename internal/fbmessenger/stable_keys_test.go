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
	wider, err := os.ReadFile(filepath.Join(dir, "message_1.json"))
	require.NoError(t, err)
	var rawCount int
	var rawID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MAX(message_id) FROM message_raw`).Scan(&rawCount, &rawID))
	assert.Equal(t, 1, rawCount)
	raw, err := st.GetMessageRawContext(t.Context(), rawID)
	require.NoError(t, err)
	assert.JSONEq(t, "["+string(wider)+"]", string(raw))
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
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages ORDER BY id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, ids, 2)
	for i, id := range ids {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id=? WHERE id=?`), fmt.Sprintf("inbox/alice_TEST__%d", i), id)
		require.NoError(t, err)
	}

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

func TestMessageKeySenderMatching(t *testing.T) {
	t.Run("named first", namedMatchPrecedesSenderless)
	t.Run("senderless candidate once", senderlessCandidateAppearsOnce)
}

func namedMatchPrecedesSenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "Alice", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, sender: "Alice", body: "ok\n\n[reacted: x]", bodyFound: true}}
	messages := []Message{
		{SentAt: stamp, Body: old[0].body, IdentityBody: old[0].body},
		{SentAt: stamp, SenderName: "Alice", Body: "ok\n\n[reacted: y]", IdentityBody: "ok"},
	}
	keys, err := assignMessageKeys(messages, old, "thread__", true)
	require.NoError(t, err)
	assert.Equal(t, key, keys[1])
	assert.NotEqual(t, key, keys[0])
}

func senderlessCandidateAppearsOnce(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok", bodyFound: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, err := assignMessageKeys(messages, old, "thread__", true)
	require.NoError(t, err)
	assert.Equal(t, key, keys[0])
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

func TestImportDYI_SkipAmbiguousReactionsAndAddMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(reaction string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("a")+","+message("b")))
	importMessengerFixture(t, st, root, "json")
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Bob","timestamp_ms":1599999999000,"content":"new"},`+message("c")))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.False(t, summary.HardErrors)
	assert.Equal(t, 3, countMessages(t, st, ""))
	var reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value = 'c'`).Scan(&reactions))
	assert.Zero(t, reactions)
}

func TestImportDYI_UnknownMessageKeyStopsImport(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	importMessengerFixture(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = REPLACE(source_message_id, '__v1:', '__v2:')`)
	require.NoError(t, err)
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_IncompletePositionalMessageStopsRetry(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	importMessengerFixture(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	summary := importFixtureFormat(t, st, root, "json", true)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_AttachmentIdentity(t *testing.T) {
	t.Run("missing text body does not claim a photo", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := messengerThreadDir(t)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
		importMessengerFixture(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
		require.NoError(t, err)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`))
		importMessengerFixture(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
	t.Run("complete text stays separate", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := messengerThreadDir(t)
		write := func(extra string) {
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"`+extra+`}`))
		}
		write("")
		importMessengerFixture(t, st, root, "json")
		write(`,"photos":[{"uri":"a.jpg"}]`)
		importMessengerFixture(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
}

func TestImportDYI_EditedMessageKeepsRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(body string) {
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"`+body+`"}`))
	}
	write("before")
	importMessengerFixture(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	write("after")
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 1, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "after", body)
}

func TestImportDYI_HTMLChangedTextKeepsBothMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(body string) {
		t.Helper()
		writeMessengerFile(t, dir, "message_1.html", fmt.Sprintf(`<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>%s</div><div>Sep 13, 2020, 12:26 PM</div></body></html>`, body))
	}
	write("before")
	importMessengerFixture(t, st, root, "html")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	write("after")
	importMessengerFixture(t, st, root, "html")
	assert.Equal(t, 2, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "before", body)
}

func TestImportDYI_LegacySenderless(t *testing.T) {
	t.Run("unchanged senderless message", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := messengerThreadDir(t)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"timestamp_ms":1600000000000,"content":"system update"}`))
		importMessengerFixture(t, st, root, "json")
		usePositionalKeys(t, st)
		summary := importFixtureFormat(t, st, root, "json", true)
		assert.False(t, summary.HardErrors)
		assert.Equal(t, 1, countMessages(t, st, ""))
	})
	t.Run("missing sender retains saved sender", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := messengerThreadDir(t)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
		importMessengerFixture(t, st, root, "json")
		usePositionalKeys(t, st)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"timestamp_ms":1600000000000,"content":"hello"}`))
		summary := importFixtureFormat(t, st, root, "json", true)
		require.False(t, summary.HardErrors)
		assert.Equal(t, 1, countMessages(t, st, ""))
		var sender string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT display_name FROM message_recipients WHERE recipient_type='from'`).Scan(&sender))
		assert.Equal(t, "Alice", sender)
	})
	t.Run("sender metadata without name stays incomplete", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := messengerThreadDir(t)
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"timestamp_ms":1600000000000,"content":"hello"}`))
		importMessengerFixture(t, st, root, "json")
		usePositionalKeys(t, st)
		_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET sender_id = (SELECT id FROM participants WHERE display_name = '' LIMIT 1)`)
		require.NoError(t, err)
		summary := importFixtureFormat(t, st, root, "json", true)
		assert.True(t, summary.HardErrors)
		assert.Equal(t, 1, countMessages(t, st, ""))
	})
}

func TestMessageKeyAmbiguousLegacySenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}, {SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, err := assignMessageKeys(messages, old, "thread__", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"", ""}, keys)
	old = append(old, archivedMessage{key: "thread__1", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true})
	keys, err = assignMessageKeys(messages[:1], old, "thread__", true)
	require.NoError(t, err)
	assert.Equal(t, []string{""}, keys)
}

func TestMessageKeyLegacySenderlessCompetesWithNamed(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true, names: []string{"photo.jpg"}}}
	messages := []Message{
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
		{SentAt: stamp, Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
	}
	keys, err := assignMessageKeys(messages, old, "thread__", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "", ""}, keys)
}

func TestImportDYI_MissingTimestampKeepsBothMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(body string) {
		t.Helper()
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","content":"`+body+`"}`))
	}
	write("before")
	importMessengerFixture(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	write("after")
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "before", body)
}

func TestImportDYI_HTMLSecondsStayOnOriginalRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	first := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:05 PM</div>`
	second := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:30 PM</div>`
	write := func(messages string) {
		writeMessengerFile(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+messages+`</body></html>`)
	}
	write(first + second)
	importMessengerFixture(t, st, root, "html")
	var firstID int64
	var before time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id, sent_at FROM messages ORDER BY sent_at LIMIT 1`).Scan(&firstID, &before))
	write(second)
	importMessengerFixture(t, st, root, "html")
	var after time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sent_at FROM messages WHERE id = ?`), firstID).Scan(&after))
	assert.Equal(t, before, after)
	assert.Equal(t, 2, countMessages(t, st, ""))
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
