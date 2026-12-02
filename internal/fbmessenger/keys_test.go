package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func writeExport(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, "your_activity_across_facebook/messages/inbox", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func writeJSON(t *testing.T, root string, messages ...string) {
	t.Helper()
	writeExport(t, root, "alice_T/message_1.json", `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[`+strings.Join(messages, ",")+`]}`)
}

// jsonMessage is sent ms after 2020-09-13 12:26:40 UTC.
func jsonMessage(ms int, sender, body, extra string) string {
	return fmt.Sprintf(`{"sender_name":%q,"timestamp_ms":%d,"content":%q%s}`, sender, 1600000000000+ms, body, extra)
}

// messageDetails describes each message row, in row order.
func messageDetails(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, (SELECT COUNT(*) FROM reactions r WHERE r.message_id = m.id),
		(SELECT COUNT(*) FROM attachments a WHERE a.message_id = m.id),
		COALESCE((SELECT MIN(a.source_attachment_id) FROM attachments a WHERE a.message_id = m.id), ''), CAST(m.sent_at AS TEXT) FROM messages m ORDER BY m.id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, reactions, attachments int
		var uri, sent string
		require.NoError(t, rows.Scan(&id, &reactions, &attachments, &uri, &sent))
		details = append(details, fmt.Sprint(id, reactions, attachments, uri, " ", sent))
	}
	require.NoError(t, rows.Err())
	return details
}

func TestImportDYI_LaterExportKeepsMessageDetails(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "a", "")
	b := jsonMessage(1000, "Alice", "b", `,"reactions":[{"reaction":"like","actor":"Bob"}],"photos":[{"uri":"b.jpg"}]`)
	c := jsonMessage(2000, "Alice", "c", "")
	writeJSON(t, root, b, c)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, a, b, c)
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 3)
	assert.Equal(t, before, after[:2])
	var rawID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM message_raw`).Scan(&rawID))
	raw, err := st.GetMessageRawContext(t.Context(), rawID)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"content":"a"`)
	writeJSON(t, root, b, c)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, after, messageDetails(t, st))
	raw, err = st.GetMessageRawContext(t.Context(), rawID)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"content":"a"`)
	var rawCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_raw`).Scan(&rawCount))
	assert.Equal(t, 1, rawCount)
}

func TestImportDYI_OldKeysAndHTMLAttachments(t *testing.T) {
	for _, format := range []string{"json", "html"} {
		t.Run(format, func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			write := func(uris ...string) {
				if format == "json" {
					var messages []string
					for _, uri := range uris {
						messages = append(messages, jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"`+uri+`"}]`))
					}
					writeJSON(t, root, messages...)
				} else {
					var messages []string
					for _, uri := range uris {
						messages = append(messages, `<div>Alice</div><div>ok</div><img src="`+uri+`"><div>Sep 13, 2020, 12:26 PM</div>`)
					}
					writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+strings.Join(messages, "")+`</body></html>`)
				}
			}
			write("x.jpg", "y.jpg")
			importFixture(t, st, root)
			_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
			require.NoError(t, err)
			before := messageDetails(t, st)
			require.Len(t, before, 2)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, before, messageDetails(t, st))
			if format == "html" {
				write("z.jpg", "x.jpg", "y.jpg")
				require.False(t, importFixture(t, st, root).HardErrors)
				after := messageDetails(t, st)
				require.Len(t, after, 3)
				assert.Equal(t, before, after[:2])
				assert.Contains(t, after[2], "z.jpg")
			}
		})
	}
}

func TestImportDYI_ConflictingSingleMessageKeepsOriginal(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "old", ""))
	importFixture(t, st, root)
	writeJSON(t, root, jsonMessage(0, "Alice", "new", ""))
	require.True(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "old", body)
}

func TestImportDYI_ExactMinuteDropKeepsReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	first := jsonMessage(20000, "Alice", "same", "")
	later := jsonMessage(40000, "Alice", "same", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, first, later)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, later)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_InterruptedReactionRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "same", like), jsonMessage(0, "Alice", "same", ""))
	importFixture(t, st, root)
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM reactions`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestImportDYI_InterruptedFirstMessageReactionRetry(t *testing.T) {
	for _, secondReaction := range []string{``, `,"reactions":[{"reaction":"love","actor":"Bob"}]`} {
		t.Run(fmt.Sprintf("second reaction %t", secondReaction != ""), func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			first := jsonMessage(0, "Alice", "same", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
			second := jsonMessage(0, "Alice", "same", secondReaction)
			writeJSON(t, root, first)
			importFixture(t, st, root)
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM reactions`)
			require.NoError(t, err)
			writeJSON(t, root, first, second)
			require.False(t, importFixture(t, st, root).HardErrors)
			var reaction string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_value FROM reactions WHERE message_id = (SELECT MIN(id) FROM messages)`).Scan(&reaction))
			assert.Equal(t, "like", reaction)
			assert.Equal(t, 2, countMessages(t, st, ""))
		})
	}
}

func TestImportDYI_SameMillisecondDropKeepsReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	first := jsonMessage(0, "Alice", "first", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	second := jsonMessage(0, "Alice", "second", `,"reactions":[{"reaction":"love","actor":"Bob"}]`)
	writeJSON(t, root, first, second)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, second)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_AmbiguousSameMillisecondDrop(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "first", ""), jsonMessage(0, "Alice", "second", ""), jsonMessage(0, "Alice", "third", ""))
	importFixture(t, st, root)
	before := messageDetails(t, st)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT body_text FROM message_bodies ORDER BY message_id`)
	require.NoError(t, err)
	var bodies []string
	for rows.Next() {
		var body string
		require.NoError(t, rows.Scan(&body))
		bodies = append(bodies, body)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	writeJSON(t, root, jsonMessage(0, "Alice", "fourth", ""), jsonMessage(0, "Alice", "fifth", ""))
	assert.True(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
	rows, err = st.DB().QueryContext(t.Context(), `SELECT body_text FROM message_bodies ORDER BY message_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var afterBodies []string
	for rows.Next() {
		var body string
		require.NoError(t, rows.Scan(&body))
		afterBodies = append(afterBodies, body)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, bodies, afterBodies)
}

func TestImportDYI_InterruptedHTMLMessageRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="x.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_recipients WHERE recipient_type = 'from'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_IdenticalReactionsReplay(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "first", like), jsonMessage(0, "Alice", "second", like))
	importFixture(t, st, root)
	before := messageDetails(t, st)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_HTMLSecondPrecision(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	write := func(stamps ...string) {
		var messages []string
		for _, stamp := range stamps {
			messages = append(messages, `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:`+stamp+` PM</div>`)
		}
		writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+strings.Join(messages, "")+`</body></html>`)
	}
	write("01", "02")
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	write("02")
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_SameMillisecondReplacementPreservesMessages(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "first", ""), jsonMessage(0, "Alice", "second", ""))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	var ids []int64
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	writeJSON(t, root, jsonMessage(0, "Alice", "third", ""), jsonMessage(0, "Alice", "fourth", ""))
	require.True(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
	for i, want := range []string{"first", "second"} {
		body, err := st.GetMessageBodyText(t.Context(), ids[i])
		require.NoError(t, err)
		assert.Equal(t, want, body)
	}
}

func TestImportDYI_InterruptedMixedKeyReplay(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	first := jsonMessage(0, "Alice", "first", like)
	second := jsonMessage(0, "Alice", "second", like)
	writeJSON(t, root, first)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	writeJSON(t, root, first, second)
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM reactions WHERE message_id = (SELECT MIN(id) FROM messages)`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_SameMillisecondDropWithChangedReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	love := `,"reactions":[{"reaction":"love","actor":"Bob"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "first", like), jsonMessage(0, "Alice", "second", love))
	require.False(t, importFixture(t, st, root).HardErrors)
	writeJSON(t, root, jsonMessage(0, "Alice", "second", like))
	require.False(t, importFixture(t, st, root).HardErrors)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages ORDER BY id`)
	require.NoError(t, err)
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, ids, 2)
	first, err := st.GetMessageBodyText(t.Context(), ids[0])
	require.NoError(t, err)
	second, err := st.GetMessageBodyText(t.Context(), ids[1])
	require.NoError(t, err)
	assert.Contains(t, first, "first")
	assert.Contains(t, second, "second")
	for _, id := range ids {
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ? AND reaction_value = 'like'`), id).Scan(&count))
		assert.Equal(t, 1, count)
	}
}

func TestImportDYI_LegacyHTMLAttachmentWithoutSourceID(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="x.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL, source_part_key = NULL, content_hash = NULL`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_LegacyHTMLHashlessAmbiguousAttachments(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="one/x.jpg"><div>Sep 13, 2020, 12:26 PM</div><div>Alice</div><div>ok</div><img src="two/x.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL, source_part_key = NULL, content_hash = NULL`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	assert.True(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_LegacyHTMLHashlessDistinctAttachments(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="x.jpg"><div>Sep 13, 2020, 12:26 PM</div><div>Alice</div><div>ok</div><img src="y.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL, source_part_key = NULL, content_hash = NULL`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var names []string
	rows, err := st.DB().QueryContext(t.Context(), `SELECT filename FROM attachments ORDER BY message_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"x.jpg", "y.jpg"}, names)
}
