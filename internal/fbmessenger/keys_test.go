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

		})
	}
}

func TestImportDYI_ChangedTextKeepsOriginalAndImportsNew(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "old", ""))
	importFixture(t, st, root)
	writeJSON(t, root, jsonMessage(0, "Alice", "new", ""), jsonMessage(1000, "Alice", "later", ""))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 3, countMessages(t, st, ""))
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT MIN(id) FROM messages`).Scan(&id))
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
	assert.Equal(t, 2, countMessages(t, st, ""))
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&n))
	assert.Equal(t, 1, n)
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

func TestImportDYI_InterruptedAttachmentRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	photo := jsonMessage(1000, "Alice", "photo", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, photo)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	writeJSON(t, root, jsonMessage(0, "Alice", "earlier", ""), photo)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportDYI_SenderlessReplayDoesNotClaimNamedMessage(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	alice := `,"photos":[{"uri":"a.jpg"}]`
	bob := `,"photos":[{"uri":"b.jpg"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "same", alice), jsonMessage(0, "Bob", "same", bob))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	var first string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT r.display_name FROM messages m JOIN message_recipients r ON r.message_id = m.id WHERE r.recipient_type = 'from' ORDER BY m.source_message_id LIMIT 1`).Scan(&first))
	named, unnamed := alice, bob
	if first == "Bob" {
		named, unnamed = bob, alice
	}
	writeJSON(t, root, jsonMessage(0, "", "same", unnamed), jsonMessage(0, first, "same", named))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_DropSameMinutePhotos(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			write := func(photos ...string) {
				html := `<html><body><div>Participants: Alice, Bob</div>`
				for _, photo := range photos {
					html += `<div>Alice</div><img src="` + photo + `"><div>Sep 13, 2020, 12:26 PM</div>`
				}
				writeExport(t, root, "alice_T/message_1.html", html+`</body></html>`)
			}
			write("a.jpg", "b.jpg")
			require.False(t, importFixture(t, st, root).HardErrors)
			before := messageDetails(t, st)
			require.Len(t, before, 2)
			if legacy {
				_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
				require.NoError(t, err)
				require.False(t, importFixture(t, st, root).HardErrors)
				assert.Equal(t, before, messageDetails(t, st))
			}
			write("b.jpg")
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, before, messageDetails(t, st))
		})
	}
	t.Run("reordered attachments", func(t *testing.T) {
		st, root := testutil.NewTestStore(t), t.TempDir()
		write := func(first, second string) {
			writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><img src="`+first+`"><img src="`+second+`"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
		}
		write("a.jpg", "b.jpg")
		require.False(t, importFixture(t, st, root).HardErrors)
		before := messageDetails(t, st)
		require.Len(t, before, 1)
		write("b.jpg", "a.jpg")
		require.False(t, importFixture(t, st, root).HardErrors)
		assert.Equal(t, before, messageDetails(t, st))
	})
}

func TestImportDYI_LiteralReactionSuffix(t *testing.T) {
	for _, reaction := range []string{"", `,"reactions":[{"reaction":"like","actor":"Bob"}]`} {
		for _, sender := range []string{"Alice", ""} {
			t.Run(fmt.Sprintf("reaction=%t/sender=%t", reaction != "", sender != ""), func(t *testing.T) {
				st, root := testutil.NewTestStore(t), t.TempDir()
				writeJSON(t, root, jsonMessage(0, "Alice", "hello\n\n[reacted: note]", reaction))
				require.False(t, importFixture(t, st, root).HardErrors)
				writeJSON(t, root, jsonMessage(0, sender, "hello", reaction))
				require.False(t, importFixture(t, st, root).HardErrors)
				assert.Equal(t, 2, countMessages(t, st, ""))
				var id int64
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT MIN(id) FROM messages`).Scan(&id))
				body, err := st.GetMessageBodyText(t.Context(), id)
				require.NoError(t, err)
				assert.Contains(t, body, "hello\n\n[reacted: note]")
			})
		}
	}
}

func TestImportDYI_MessageGainsReaction(t *testing.T) {
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	love := `,"reactions":[{"reaction":"love","actor":"Bob"}]`
	for _, tc := range []struct {
		name, first, second, sender, want string
	}{
		{"gains reaction", "", like, "Alice", "like"},
		{"senderless reaction change", like, love, "", "love"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			writeJSON(t, root, jsonMessage(0, "Alice", "hello", tc.first))
			require.False(t, importFixture(t, st, root).HardErrors)
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			writeJSON(t, root, jsonMessage(0, tc.sender, "hello", tc.second))
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, 1, countMessages(t, st, ""))
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ? AND reaction_value = ?`), id, tc.want).Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestImportDYI_DropSameMillisecondJSONPhotos(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"}]`)
	b := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"b.jpg"}],"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	writeJSON(t, root, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_HTMLSecondsRemainDistinct(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	write := func(messages ...string) {
		var html string
		for _, message := range messages {
			html += message
		}
		writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+html+`</body></html>`)
	}
	a := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:01 PM</div>`
	b := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:02 PM</div>`
	write(a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	var times int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT sent_at) FROM messages`).Scan(&times))
	assert.Equal(t, 2, times)
	write(b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_SenderlessPhotoReactionChange(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	first := `,"photos":[{"uri":"b.jpg"}],"reactions":[{"reaction":"like","actor":"Bob"}]`
	second := `,"photos":[{"uri":"b.jpg"}],"reactions":[{"reaction":"love","actor":"Bob"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "", first))
	require.False(t, importFixture(t, st, root).HardErrors)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	writeJSON(t, root, jsonMessage(0, "", "", second))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ? AND reaction_value = ?`), id, "love").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportDYI_SenderlessDifferentPhotoStaysSeparate(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, jsonMessage(0, "", "", `,"photos":[{"uri":"b.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 2)
	assert.Equal(t, before, after[:1])
}

func TestImportDYI_LegacyLiteralReactionSuffixWhenNarrowed(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	literal := jsonMessage(0, "Alice", "hello\n\n[reacted: note]", `,"photos":[{"uri":"a.jpg"}]`)
	plain := jsonMessage(0, "Alice", "hello", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, literal, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	writeJSON(t, root, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT MIN(id) FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Contains(t, body, "hello\n\n[reacted: note]")
}

func TestImportDYI_LegacyGeneratedReactionSummaryReplays(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	message := jsonMessage(0, "Alice", "hello\n\n[reacted: note]", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, message)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_AddedIdenticalMessageKeepsOneReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	plain := jsonMessage(0, "Alice", "ok", "")
	reacted := jsonMessage(0, "Alice", "ok", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, plain, reacted)
	require.False(t, importFixture(t, st, root).HardErrors)
	var reactedID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions`).Scan(&reactedID))
	writeJSON(t, root, plain, plain, reacted)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 3, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), reactedID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportDYI_LegacyInterruptedReactionReplay(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "hello", `,"reactions":[{"reaction":"like","actor":"Bob"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM reactions`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportDYI_LegacyReactionDropKeepsPlainMessage(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	reacted := jsonMessage(0, "Alice", "hello", `,"photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"like","actor":"Bob"}]`)
	plain := jsonMessage(0, "Alice", "hello", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, reacted, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_DropIdenticalMessageKeepsArchivedReaction(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	plain := jsonMessage(0, "Alice", "ok", "")
	reacted := jsonMessage(0, "Alice", "ok", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	writeJSON(t, root, reacted, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	var reactedID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions`).Scan(&reactedID))
	body, err := st.GetMessageBodyText(t.Context(), reactedID)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
	afterBody, err := st.GetMessageBodyText(t.Context(), reactedID)
	require.NoError(t, err)
	assert.Equal(t, body, afterBody)
}

func TestImportDYI_ChangedReactionAmongIdenticalMessagesPreservesHistory(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	plain := jsonMessage(0, "Alice", "ok", "")
	like := jsonMessage(0, "Alice", "ok", `,"reactions":[{"reaction":"like","actor":"Bob"}]`)
	love := jsonMessage(0, "Alice", "ok", `,"reactions":[{"reaction":"love","actor":"Bob"}]`)
	writeJSON(t, root, like, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, love, plain)
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 3)
	assert.Equal(t, before, after[:2])
}

func TestImportDYI_LegacyOwnReactionChange(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "hello", `,"reactions":[{"reaction":"like","actor":"Test User"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	writeJSON(t, root, jsonMessage(0, "Alice", "hello", `,"reactions":[{"reaction":"like","actor":"Test User"},{"reaction":"love","actor":"Bob"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_ReimportIdenticalHTMLMessagesWithRepeatedPhoto(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	message := `<div>Alice</div><div>ok</div><img src="a.jpg"><img src="a.jpg"><div>Sep 13, 2020, 12:26 PM</div>`
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+message+message+`</body></html>`)
	for i := 0; i < 3; i++ {
		require.False(t, importFixture(t, st, root).HardErrors)
		assert.Equal(t, 2, countMessages(t, st, ""))
	}
}
