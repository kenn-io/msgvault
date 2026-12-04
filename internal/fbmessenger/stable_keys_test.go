package fbmessenger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.kenn.io/msgvault/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_StableKeysAcrossExports(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	write := func(reaction string, times ...int64) {
		t.Helper()
		var messages []map[string]any
		for _, ts := range times {
			m := map[string]any{"sender_name": "Alice", "timestamp_ms": ts, "content": fmt.Sprintf("message %d", ts), "type": "Generic"}
			if ts == 1600000001000 {
				m["reactions"] = []map[string]any{{"reaction": reaction, "actor": "Alice"}}
				m["photos"] = []map[string]any{{"uri": "missing.jpg"}}
			}
			messages = append(messages, m)
		}
		data, err := json.Marshal(map[string]any{"participants": []map[string]any{{"name": "Alice"}}, "title": "Alice", "messages": messages})
		require.NoError(t, err)
		writeMessengerFile(t, dir, string(data))
	}
	idFor := func(ts int64) int64 {
		t.Helper()
		var id int64
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT m.id FROM messages m JOIN message_bodies b ON b.message_id=m.id WHERE b.body_text LIKE ?`), fmt.Sprintf("message %d%%", ts)).Scan(&id)
		require.NoError(t, err)
		return id
	}
	write("x", 1600000001000, 1600000002000)
	importFixture(t, st, root)
	b := idFor(1600000001000)
	c := idFor(1600000002000)
	write("y", 1600000000000, 1600000001000, 1600000002000)
	importFixture(t, st, root)
	assert.Equal(t, 3, countMessages(t, st, ""))
	assert.Equal(t, b, idFor(1600000001000))
	var reactions, attachments int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT (SELECT COUNT(*) FROM reactions WHERE message_id=?), (SELECT COUNT(*) FROM attachments WHERE message_id=?)`), b, b).Scan(&reactions, &attachments))
	assert.Equal(t, 2, reactions)
	assert.Equal(t, 1, attachments)
	a := idFor(1600000000000)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT (SELECT COUNT(*) FROM reactions WHERE message_id=?), (SELECT COUNT(*) FROM attachments WHERE message_id=?)`), a, a).Scan(&reactions, &attachments))
	assert.Zero(t, reactions)
	assert.Zero(t, attachments)
	write("y", 1600000000000, 1600000002000)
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

func TestImportDYI_SameTimestampMessageReplay(t *testing.T) {
	cases := []struct {
		name, first, second string
	}{
		{"different senders", `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"yes"}`, `{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"yes"}`},
		{"different attachments", `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`, `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"b.jpg"}]}`},
		{"identical messages", `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`, `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, messengerJSON(tc.first+","+tc.second))
			importFixture(t, st, root)
			require.Equal(t, 2, countMessages(t, st, ""))
			before := snapshotRowCounts(t, st)
			attachments := attachmentRows(t, st)
			var aliceID, aliceSenderID, bobID int64
			if tc.name == "different senders" {
				err := st.DB().QueryRowContext(t.Context(), `SELECT m.id, m.sender_id FROM messages m JOIN message_recipients r ON r.message_id=m.id WHERE r.recipient_type='from' AND r.display_name='Alice'`).Scan(&aliceID, &aliceSenderID)
				require.NoError(t, err)
				err = st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM message_recipients WHERE recipient_type='from' AND display_name='Bob'`).Scan(&bobID)
				require.NoError(t, err)
				require.NotEqual(t, aliceID, bobID)
			}
			if tc.name == "different attachments" {
				require.Len(t, attachments, 2)
			}
			replay := tc.second
			if tc.first == tc.second {
				replay = tc.first + "," + tc.second
			}
			writeMessengerFile(t, dir, messengerJSON(replay))
			importFixture(t, st, root)
			assert.Equal(t, before, snapshotRowCounts(t, st))
			assert.Equal(t, attachments, attachmentRows(t, st))
			if tc.name == "different senders" {
				var senderID, recipientID int64
				var sender string
				err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT m.sender_id, r.participant_id, r.display_name FROM messages m JOIN message_recipients r ON r.message_id=m.id WHERE m.id=? AND r.recipient_type='from'`), aliceID).Scan(&senderID, &recipientID, &sender)
				require.NoError(t, err)
				assert.Equal(t, aliceSenderID, senderID)
				assert.Equal(t, aliceSenderID, recipientID)
				assert.Equal(t, "Alice", sender)
				err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id=? AND recipient_type='from'`), bobID).Scan(&sender)
				require.NoError(t, err)
				assert.Equal(t, "Bob", sender)
			}
		})
	}
}

func messengerThreadDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	return root, dir
}

func writeMessengerFile(t *testing.T, dir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(content), 0644))
}

func messengerJSON(messages string) string {
	return `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
}

func TestImportDYI_JSONPhotoSurvivesHTMLWithoutBytes(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "photos"), 0755))
	photo := filepath.Join(dir, "photos", "a.jpg")
	require.NoError(t, os.WriteFile(photo, []byte("photo"), 0644))
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/photos/a.jpg"}],"reactions":[{"reaction":"x","actor":"Alice"}]}`))
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var originalID int64
	var storagePath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id, storage_path FROM attachments`).Scan(&originalID, &storagePath))
	require.NoError(t, os.Remove(photo))
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><img src="photos/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	opts.Format = "html"
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var after string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT storage_path FROM attachments WHERE message_id=?`), originalID).Scan(&after))
	assert.Equal(t, storagePath, after)
	data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, after))
	require.NoError(t, err)
	assert.Equal(t, "photo", string(data))
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestImportDYI_PositionalInterruptedBodyRetry(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	summary := importFixture(t, st, root)
	assert.Equal(t, int64(1), summary.MessagesProcessed)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Zero(t, summary.MessagesSkipped)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
	assert.Equal(t, "hello", body)
}

func TestImportDYI_NarrowedTwinsKeepDetails(t *testing.T) {
	for _, photo := range []string{"a.jpg", "b.jpg"} {
		t.Run(photo, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			first := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"x","actor":"Alice"}]}`
			second := fmt.Sprintf(`{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":%q}],"reactions":[{"reaction":"y","actor":"Bob"}]}`, photo)
			writeMessengerFile(t, dir, messengerJSON(first+","+second))
			importFixture(t, st, root)
			type details struct {
				id                             int64
				sender, photo, reaction, actor string
			}
			snapshot := func() []details {
				t.Helper()
				rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, mr.display_name, a.source_attachment_id, r.reaction_value, p.email_address
			FROM messages m JOIN message_recipients mr ON mr.message_id=m.id AND mr.recipient_type='from'
			JOIN attachments a ON a.message_id=m.id JOIN reactions r ON r.message_id=m.id
			JOIN participants p ON p.id=r.participant_id ORDER BY m.id`)
				require.NoError(t, err)
				defer func() { _ = rows.Close() }()
				var result []details
				for rows.Next() {
					var d details
					require.NoError(t, rows.Scan(&d.id, &d.sender, &d.photo, &d.reaction, &d.actor))
					result = append(result, d)
				}
				require.NoError(t, rows.Err())
				return result
			}
			before := snapshot()
			require.Len(t, before, 2)
			assert.Equal(t, details{id: before[0].id, sender: "Alice", photo: "a.jpg", reaction: "x", actor: Address("Alice").Email}, before[0])
			assert.Equal(t, details{id: before[1].id, sender: "Bob", photo: photo, reaction: "y", actor: Address("Bob").Email}, before[1])
			survivor := fmt.Sprintf(`{"timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":%q}],"reactions":[{"reaction":"y","actor":"Bob"}]}`, photo)
			writeMessengerFile(t, dir, messengerJSON(survivor))
			importFixture(t, st, root)
			assert.Equal(t, 2, countMessages(t, st, ""))
			assert.Equal(t, before, snapshot())
		})
	}
}

func TestReimportWidenedExportKeepsMissingPhotoOnItsMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	for _, folder := range []string{"a", "b"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, folder), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, folder, "photo.jpg"), []byte(folder), 0o644))
	}
	message := func(folder, reaction string) string {
		return fmt.Sprintf(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/%s/photo.jpg"}],"reactions":[{"reaction":"%s","actor":"Alice"}]}`, folder, reaction)
	}
	writeMessengerFile(t, dir, messengerJSON(message("b", "y")))
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var originalID int64
	var originalHash, originalPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id, content_hash, storage_path FROM attachments`).Scan(&originalID, &originalHash, &originalPath))
	require.NotEmpty(t, originalHash)
	require.NotEmpty(t, originalPath)
	require.NoError(t, os.Remove(filepath.Join(dir, "b", "photo.jpg")))
	writeMessengerFile(t, dir, messengerJSON(message("a", "x")+","+message("b", "y")))
	check := func() {
		t.Helper()
		assert.Equal(t, 2, countMessages(t, st, ""))
		rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, a.source_attachment_id, a.content_hash, a.storage_path, r.reaction_value FROM messages m JOIN attachments a ON a.message_id=m.id JOIN reactions r ON r.message_id=m.id ORDER BY a.source_attachment_id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		type details struct {
			id                            int64
			path, hash, storage, reaction string
		}
		var got []details
		for rows.Next() {
			var d details
			require.NoError(t, rows.Scan(&d.id, &d.path, &d.hash, &d.storage, &d.reaction))
			got = append(got, d)
		}
		require.NoError(t, rows.Err())
		require.Len(t, got, 2)
		assert.Contains(t, got[0].path, "/a/photo.jpg")
		assert.Equal(t, "x", got[0].reaction)
		assert.Contains(t, got[1].path, "/b/photo.jpg")
		assert.Equal(t, originalID, got[1].id)
		assert.Equal(t, originalHash, got[1].hash)
		assert.Equal(t, originalPath, got[1].storage)
		assert.Equal(t, "y", got[1].reaction)
		assert.NotContains(t, got[1].hash, fbSyntheticAttachmentKeyPrefix)
		data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, originalPath))
		require.NoError(t, err)
		assert.Equal(t, "b", string(data))
	}
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	check()
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	check()
}
