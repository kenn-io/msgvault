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
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	photo := func(uri string) string { return `,"photos":[{"uri":"` + uri + `"}]` }
	a, b := jsonMessage(0, "Alice", "a", ""), jsonMessage(1000, "Alice", "b", like+photo("b.jpg"))
	c, ok := jsonMessage(2000, "Alice", "c", ""), jsonMessage(0, "Alice", "ok", "")
	one, two := jsonMessage(0, "Alice", "ok", photo("1.jpg")), jsonMessage(0, "Alice", "ok", photo("2.jpg")+like)
	liked := jsonMessage(0, "Alice", "ok", like)
	for _, tc := range []struct {
		name          string
		first, second []string
		added         int
		ambiguous     bool
	}{
		{name: "adds earlier message", first: []string{b, c}, second: []string{a, b, c}, added: 1},
		{name: "drops message", first: []string{a, b, c}, second: []string{b, c}},
		{name: "reorders photos", first: []string{one, two}, second: []string{two, one}},
		{name: "drops photo", first: []string{one, two}, second: []string{two}},
		{name: "identical messages", first: []string{ok, ok}, second: []string{ok, ok, ok}, added: 1},
		{name: "reactions tell messages apart", first: []string{ok, liked}, second: []string{liked}},
		{name: "full timestamps differ", first: []string{ok}, second: []string{jsonMessage(1, "Alice", "ok", "")}, added: 1},
		{name: "edited body beside a drop", first: []string{a, b}, second: []string{jsonMessage(1000, "Alice", "edited", like+photo("b.jpg"))}},
		{name: "renamed sender", first: []string{a, b}, second: []string{jsonMessage(1000, "Alice B", "b", like+photo("b.jpg"))}},
		{name: "missing sender", first: []string{a, b}, second: []string{jsonMessage(1000, "", "b", like+photo("b.jpg"))}},
		{name: "two fields changed", first: []string{a}, second: []string{jsonMessage(0, "Bob", "z", "")}, added: 1},
		{name: "edit fits two rows", first: []string{a, jsonMessage(0, "Alice", "z", "")}, second: []string{jsonMessage(0, "Alice", "edited", ""), c}, ambiguous: true},
		{name: "lost reaction fits two rows", first: []string{ok, liked}, second: []string{ok, c}, ambiguous: true},
	} {
		for _, positional := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/positional=%v", tc.name, positional), func(t *testing.T) {
				st, root := testutil.NewTestStore(t), t.TempDir()
				writeJSON(t, root, "alice_T", tc.first...)
				importFixture(t, st, root)
				if positional { // as origin/main stored them
					_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || (id - (SELECT MIN(id) FROM messages))`)
					require.NoError(t, err)
				}
				before := messageDetails(t, st)
				require.Len(t, before, len(tc.first))
				writeJSON(t, root, "alice_T", tc.second...)
				for range 2 {
					assert.Equal(t, tc.ambiguous, importFixture(t, st, root).HardErrors)
					after := messageDetails(t, st)
					require.Len(t, after, len(before)+tc.added)
					assert.Equal(t, before, after[:len(before)])
				}
			})
		}
	}
}

func TestImportDYI_PositionalRowWithExtraAttachmentIsNotCopied(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "a", `,"photos":[{"uri":"b.jpg"}]`))
	importFixture(t, st, root)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.Len(t, before, 1)
	var attachments int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachments))
	require.Equal(t, 1, attachments)
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "a", ""))
	assert.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_AmbiguousHTMLKeepsJSONAndLaterThreads(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "both"}
	old := jsonMessage(0, "Alice", "ok", "")
	writeJSON(t, root, "alice_T", old)
	writeHTML(t, root, "alice_T", "12:26 PM", "12:26 PM")
	for range 2 {
		_, err := ImportDYI(t.Context(), st, opts)
		require.NoError(t, err)
		require.Equal(t, 1, countMessages(t, st, "source_message_id NOT LIKE '%__html_%'"))
		require.Equal(t, 2, countMessages(t, st, "source_message_id LIKE '%__html_%'"))
		var raws int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_raw`).Scan(&raws))
		require.Equal(t, 2, raws)
	}
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value)
		SELECT MAX(id), MAX(sender_id), 'emoji', 'like' FROM messages`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, "alice_T", old, jsonMessage(1000, "Alice", "new", ""))
	writeHTML(t, root, "alice_T", "12:26 PM")
	writeJSON(t, root, "bob_T", jsonMessage(0, "Bob", "later thread", ""))
	for range 2 {
		summary, err := ImportDYI(t.Context(), st, opts)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Errors)
		assert.False(t, summary.WasResumed)
		after := messageDetails(t, st)
		require.Len(t, after, 5, "the JSON pass and the later thread each add a message")
		assert.Equal(t, before, after[:3])
	}
}

func TestImportDYI_FormatSwitchKeepsTimeAndRaw(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, "alice_T", jsonMessage(0, "Alice", "ok", ""))
	importFixture(t, st, root)
	before, id := messageDetails(t, st), messageIDAt(t, st, "inbox/alice_T", 0)
	raw, err := st.GetMessageRaw(id)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_T/message_1.json")))
	for _, step := range []struct {
		stamps []string
		rows   int
	}{{[]string{"12:26 PM"}, 1}, {[]string{"12:26 PM"}, 1}, {[]string{"12:26:00 PM"}, 2}, {[]string{"12:26:05 PM"}, 3}} {
		writeHTML(t, root, "alice_T", step.stamps...)
		assert.False(t, importFixture(t, st, root).HardErrors)
		after := messageDetails(t, st)
		require.Len(t, after, step.rows)
		assert.Equal(t, before[0], after[0])
		kept, err := st.GetMessageRaw(id)
		require.NoError(t, err)
		assert.Equal(t, raw, kept)
	}
}
