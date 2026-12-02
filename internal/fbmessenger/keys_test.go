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

func writeJSON(t *testing.T, root, thread string, messages ...string) {
	t.Helper()
	writeExport(t, root, thread+"/message_1.json", `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[`+strings.Join(messages, ",")+`]}`)
}

func writeHTML(t *testing.T, root, thread string, stamps ...string) {
	t.Helper()
	const sep = "</div><div>Alice</div><div>ok</div><div>Sep 13, 2020, "
	writeExport(t, root, thread+"/message_1.html", "<html><body><div>Participants: Alice, Bob"+sep+strings.Join(stamps, sep)+"</div></body></html>")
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
	writeJSON(t, root, "alice_T", b, c)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, "alice_T", a, b, c)
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 3)
	assert.Equal(t, before, after[:2])
	writeJSON(t, root, "alice_T", b, c)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, after, messageDetails(t, st))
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
					writeJSON(t, root, "alice_T", messages...)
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
			prefix := ""
			_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || ? || (id - (SELECT MIN(id) FROM messages))`, prefix)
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

func TestImportDYI_JSONEditKeepsKey(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "old", ""))
	importFixture(t, st, root)
	writeJSON(t, root, "alice_T", jsonMessage(0, "Bob", "new", ""))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_ExactMinuteDropKeepsReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	first := jsonMessage(20000, "Alice", "same", "")
	later := jsonMessage(40000, "Alice", "same", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, "alice_T", first, later)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, "alice_T", later)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_InterruptedReactionRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "same", like), jsonMessage(0, "Alice", "same", ""))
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
			writeJSON(t, root, "alice_T", first)
			importFixture(t, st, root)
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM reactions`)
			require.NoError(t, err)
			writeJSON(t, root, "alice_T", first, second)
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
	writeJSON(t, root, "alice_T", first, second)
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, "alice_T", second)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_AmbiguousSameMillisecondDrop(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "first", ""), jsonMessage(0, "Alice", "second", ""), jsonMessage(0, "Alice", "third", ""))
	importFixture(t, st, root)
	before := messageDetails(t, st)
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "second", ""), jsonMessage(0, "Alice", "third", ""))
	assert.True(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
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
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "first", like), jsonMessage(0, "Alice", "second", like))
	importFixture(t, st, root)
	before := messageDetails(t, st)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}
