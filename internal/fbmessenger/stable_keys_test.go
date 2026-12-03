package fbmessenger

import (
	"encoding/json"
	"fmt"
	"testing"

	"go.kenn.io/msgvault/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_StableKeysAcrossExports(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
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
		reviewWrite(t, dir, "message_1.json", string(data))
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

func TestImportDYI_ReimportPositionalKeys(t *testing.T) {
	t.Run("positional", reimportPositionalKeys)
	t.Run("identical legacy", identicalLegacyMessages)
}

func reimportPositionalKeys(t *testing.T) {
	st := testutil.NewTestStore(t)
	importFixture(t, st, "testdata/json_simple")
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
	importFixture(t, st, "testdata/json_simple")
	assert.Equal(t, len(old), countMessages(t, st, ""))

}

func TestImportDYI_SameBodyDifferentSenders(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	write := func(messages string) {
		t.Helper()
		reviewWrite(t, dir, "message_1.json", reviewJSON(messages))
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
	root, dir := reviewThreadDir(t)
	data := `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="a.jpg"><div>Sep 13, 2020, 12:26 PM</div><div>Alice</div><div>ok</div><img src="b.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`
	reviewWrite(t, dir, "message_1.html", data)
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
	t.Run("with attachments", identicalMessageAttachmentReplay)
}

func identicalMessageAttachmentReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	write := func(messages string) {
		t.Helper()
		reviewWrite(t, dir, "message_1.json", reviewJSON(messages))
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
