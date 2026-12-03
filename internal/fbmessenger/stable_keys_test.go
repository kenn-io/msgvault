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

func TestMessageKeySenderMatching(t *testing.T) {
	t.Run("named first", namedMatchPrecedesSenderless)
	t.Run("senderless candidate once", senderlessCandidateAppearsOnce)
}

func namedMatchPrecedesSenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + messageContentKey(1000, "Alice", "ok", nil) + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, sender: "Alice", body: "ok\n\n[reacted: x]", bodyFound: true}}
	messages := []Message{
		{SentAt: stamp, Body: old[0].body, IdentityBody: "ok", Reactions: []Reaction{{Actor: "Alice", Reaction: "x"}}},
		{SentAt: stamp, SenderName: "Alice", Body: "ok\n\n[reacted: y]", IdentityBody: "ok"},
	}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[1])
	assert.NotEqual(t, key, keys[0])
}

func senderlessCandidateAppearsOnce(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + messageContentKey(1000, "", "ok", nil) + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok", bodyFound: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, err := assignMessageKeys(messages, old, "thread__")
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
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 3, countMessages(t, st, ""))
	var reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value = 'c'`).Scan(&reactions))
	assert.Zero(t, reactions)
}

func TestImportDYI_AttachmentIdentity(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"`
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message+`}`))
	importMessengerFixture(t, st, root, "json")
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message+`,"photos":[{"uri":"a.jpg"}]}`))
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestImportDYI_ChangedText(t *testing.T) {
	for _, tc := range []struct {
		name, file, format, template, body string
		rows                               int
	}{
		{"JSON changed text keeps both", "message_1.json", "json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"%s"}`), "before", 2},
		{"HTML minute keeps both", "message_1.html", "html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>%s</div><div>Sep 13, 2020, 12:26 PM</div></body></html>`, "before", 2},
		{"missing timestamp keeps both", "message_1.json", "json", messengerJSON(`{"sender_name":"Alice","content":"%s"}`), "before", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, tc.file, fmt.Sprintf(tc.template, "before"))
			importMessengerFixture(t, st, root, tc.format)
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			writeMessengerFile(t, dir, tc.file, fmt.Sprintf(tc.template, "after"))
			importMessengerFixture(t, st, root, tc.format)
			assert.Equal(t, tc.rows, countMessages(t, st, ""))
			body, err := st.GetMessageBodyText(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, tc.body, body)
		})
	}
}

func TestImportDYI_EditedMessageAndOriginalText(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(body string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"` + body + `"}`
	}
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("before")))
	importMessengerFixture(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "after", id)
	require.NoError(t, err)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("before")+","+message("after")))
	importMessengerFixture(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "after", body)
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

func TestImportDYI_PositionalRowRetry(t *testing.T) {
	named := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`
	unnamed := `{"timestamp_ms":1600000000000,"content":"hello"}`
	for _, tc := range []struct {
		name, first, damage, second string
		hardErrors                  bool
	}{
		{"unchanged senderless message", unnamed, "", unnamed, false},
		{"missing sender retains saved sender", named, "", unnamed, false},
		{"missing body stays incomplete", named, `DELETE FROM message_bodies`, named, true},
		{"sender metadata without name stays incomplete", unnamed, `UPDATE messages SET sender_id = (SELECT id FROM participants WHERE display_name = '' LIMIT 1)`, unnamed, true},
		{"unknown key stops import", named, `UPDATE messages SET source_message_id = REPLACE(source_message_id, '__', '__v2:')`, named, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(tc.first))
			importMessengerFixture(t, st, root, "json")
			usePositionalKeys(t, st)
			if tc.damage != "" {
				_, err := st.DB().ExecContext(t.Context(), tc.damage)
				require.NoError(t, err)
			}
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(tc.second))
			summary := importFixtureFormat(t, st, root, "json", true)
			assert.Equal(t, tc.hardErrors, summary.HardErrors)
			assert.Equal(t, 1, countMessages(t, st, ""))
			var alice int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE recipient_type='from' AND display_name='Alice'`).Scan(&alice))
			assert.Equal(t, tc.first == named, alice == 1, "saved sender")
		})
	}
}

func TestMessageKeyPartialAttachmentsDoNotMatchShorterMessage(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true, attachmentCount: 2, paths: []string{"a.jpg"}}}
	messages := []Message{
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "a.jpg"}}},
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "a.jpg"}, {URI: "b.jpg"}}},
	}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.NotEqual(t, old[0].key, keys[0])
	assert.Equal(t, old[0].key, keys[1])
}

func TestMessageKeyPartialAttachmentsDoNotMatchShorterStableMessage(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + messageContentKey(1000, "Alice", "ok", []string{"photos/b.jpg", "stickers/shared.png"}) + "-0"
	old := []archivedMessage{{key: key, stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, attachmentCount: 2, paths: []string{"stickers/shared.png"}}}
	messages := []Message{
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "stickers/shared.png"}}},
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "stickers/shared.png"}, {URI: "photos/b.jpg"}}},
	}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[1])
	assert.NotEqual(t, key, keys[0])
}

func TestImportDYI_JSONThenHTMLPhoto(t *testing.T) {
	for _, messagesDir := range []string{"messages", "your_activity_across_facebook/messages", "your_facebook_activity/messages"} {
		t.Run(messagesDir, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			jsonRoot := t.TempDir()
			jsonDir := filepath.Join(jsonRoot, messagesDir, "inbox/alice_TEST")
			require.NoError(t, os.MkdirAll(filepath.Join(jsonDir, "photos"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(jsonDir, "photos/a.jpg"), []byte("photo"), 0644))
			writeMessengerFile(t, jsonDir, "message_1.json", messengerJSON(fmt.Sprintf(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"caption","photos":[{"uri":%q}]}`, messagesDir+"/inbox/alice_TEST/photos/a.jpg")))
			importMessengerFixture(t, st, jsonRoot, "json")
			before := attachmentRows(t, st)
			require.Len(t, before, 1)
			htmlRoot, htmlDir := messengerThreadDir(t)
			require.NoError(t, os.MkdirAll(filepath.Join(htmlDir, "photos"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(htmlDir, "photos/a.jpg"), []byte("photo"), 0644))
			writeMessengerFile(t, htmlDir, "message_1.html", `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>caption</div><img src="photos/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`)
			importMessengerFixture(t, st, htmlRoot, "html")
			assert.Equal(t, 1, countMessages(t, st, ""))
			assert.Equal(t, before, attachmentRows(t, st))
		})
	}
}

func TestImportDYI_LegacyHTMLMissingPhoto(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.html", `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>caption</div><img src="photos/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`)
	importMessengerFixture(t, st, root, "html")
	legacyHash := fbAttachmentHash(Attachment{URI: "photos/a.jpg"}, 0)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET source_attachment_id = ?, content_hash = ?, source_part_key = ?`), "photos/a.jpg", legacyHash, legacyHash)
	require.NoError(t, err)
	importMessengerFixture(t, st, root, "html")
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Len(t, attachmentRows(t, st), 1)
}

func TestMessageKeyAmbiguousLegacySenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}, {SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, []string{"", ""}, keys)
	old = append(old, archivedMessage{key: "thread__1", index: 1, stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true})
	keys, err = assignMessageKeys(messages[:1], old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, []string{""}, keys)
}

func TestMessageKeyLegacySenderlessCompetesWithNamed(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true, names: []string{"photo.jpg"}, attachmentCount: 1}}
	messages := []Message{
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
		{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
		{SentAt: stamp, Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "photo.jpg"}}},
	}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, []string{"", "", ""}, keys)
}

func TestMessageKeyKnownAttachmentPathDoesNotMatchDifferentDirectory(t *testing.T) {
	stamp := time.UnixMilli(1000)
	old := []archivedMessage{{key: "thread__0", stamp: 1000, sender: "Alice", body: "ok", bodyFound: true, legacy: true, paths: []string{"a/photo.jpg"}, names: []string{"note.txt"}, attachmentCount: 2}}
	messages := []Message{{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok", Attachments: []Attachment{{URI: "b/photo.jpg"}, {URI: "note.txt"}}}}
	keys, err := assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.NotEqual(t, old[0].key, keys[0])
	messages[0].Attachments[0].URI = "a/photo.jpg"
	keys, err = assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, old[0].key, keys[0])

	old[0].names = []string{"photo.jpg"}
	messages[0].Attachments[1].URI = "b/photo.jpg"
	keys, err = assignMessageKeys(messages, old, "thread__")
	require.NoError(t, err)
	assert.NotEqual(t, old[0].key, keys[0])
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
