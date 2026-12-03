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
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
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
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), data, 0644))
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
	write(1600000000000, 1600000002000)
	importFixture(t, st, root)
	assert.Equal(t, 3, countMessages(t, st, ""))
	assert.Equal(t, b, idFor(1600000001000))
	assert.Equal(t, c, idFor(1600000002000))
}

func TestImportDYI_ReimportPositionalKeys(t *testing.T) {
	t.Run("positional", reimportPositionalKeys)
	t.Run("identical legacy", identicalLegacyMessages)
	t.Run("reaction-shaped literal", reactionShapedLiteral)
	t.Run("ambiguous attachments", ambiguousLegacyAttachments)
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
	for _, r := range old {
		var key string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE id=?`), r.id).Scan(&key))
		assert.Regexp(t, `__[0-9a-f]{32}-[0-9]+$`, key)
	}
}

func sameTimestampKeys(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	fixture := `{"participants":[{"name":"Alice"}],"title":"Alice","messages":[{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"first"},{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"first"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(fixture), 0644))
	importFixture(t, st, root)
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestImportDYI_SameBodyDifferentSenders(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	write := func(messages string) {
		t.Helper()
		data := `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(data), 0644))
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

func TestImportDYI_BothFormatsReimport(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: "testdata/mixed", Format: "both", AttachmentsDir: t.TempDir()}
	first, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.False(t, first.HardErrors)
	count := countMessages(t, st, "")
	require.Positive(t, count)
	before := attachmentRows(t, st)
	for range 2 {
		second, err := ImportDYI(t.Context(), st, opts)
		require.NoError(t, err)
		assert.False(t, second.HardErrors)
		assert.Equal(t, count, countMessages(t, st, ""))
		assert.Equal(t, before, attachmentRows(t, st))
	}
}

func identicalLegacyMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	data := `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="a.jpg"><div>Sep 13, 2020, 12:26 PM</div><div>Alice</div><div>ok</div><img src="b.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(data), 0644))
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
	for _, id := range ids {
		var key string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE id=?`), id).Scan(&key))
		assert.Regexp(t, `__[0-9a-f]{32}-[0-9]+$`, key)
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

func TestImportDYI_LimitThenFullImport(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: "testdata/json_simple", Limit: 1, AttachmentsDir: t.TempDir()}
	first, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.False(t, first.HardErrors)
	require.Equal(t, 1, countMessages(t, st, ""))
	opts.Limit = 0
	full, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.False(t, full.HardErrors)
	count := countMessages(t, st, "")
	fresh := testutil.NewTestStore(t)
	importFixture(t, fresh, "testdata/json_simple")
	assert.Equal(t, countMessages(t, fresh, ""), count)
	again, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.False(t, again.HardErrors)
	assert.Equal(t, count, countMessages(t, st, ""))
}

func reactionShapedLiteral(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	data := `{"participants":[{"name":"Alice"}],"messages":[{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello\n\n[reacted: note]"},{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(data), 0644))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__' || (id - 1)`)
	require.NoError(t, err)
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestImportDYI_IdenticalMessageAttachmentReplay(t *testing.T) {
	t.Run("without attachments", sameTimestampKeys)
	t.Run("with attachments", identicalMessageAttachmentReplay)
}

func identicalMessageAttachmentReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	write := func(messages string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(`{"participants":[{"name":"Alice"}],"messages":[`+messages+`]}`), 0644))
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

func ambiguousLegacyAttachments(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	write := func(messages string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(`{"participants":[{"name":"Alice"}],"messages":[`+messages+`]}`), 0644))
	}
	a := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a/photo.jpg"}]}`
	b := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"b/photo.jpg"}]}`
	write(a + "," + b)
	importFixture(t, st, root)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__' || (id - 1)`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL`)
	require.NoError(t, err)
	before := attachmentRows(t, st)
	write(b)
	for range 2 {
		importFixture(t, st, root)
	}
	assert.Subset(t, attachmentRows(t, st), before)
}

func TestImportDYI_ReactionChangeKeepsMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	write := func(reaction string) {
		t.Helper()
		data := `{"participants":[{"name":"Alice"}],"messages":[{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}]}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(data), 0644))
	}
	write("like")
	importFixture(t, st, root)
	write("love")
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value = 'love'`).Scan(&count))
	assert.Equal(t, 1, count)
}
