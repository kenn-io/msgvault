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
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"x.jpg"}]`), jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"y.jpg"}]`))
	importFixture(t, st, root)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	require.Len(t, before, 2)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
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

func TestImportDYI_HTMLSecondsRemainDistinct(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	write := func(messages ...string) {
		writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+strings.Join(messages, "")+`</body></html>`)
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

func TestImportDYI_LegacyNarrowPhotoExportKeepsAttachments(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"}]`)
	b := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_AmbiguousSenderlessMessagePreservesReactions(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	love := `,"reactions":[{"reaction":"love","actor":"Alice"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "ok", like), jsonMessage(0, "Bob", "ok", love))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, jsonMessage(0, "", "ok", `,"reactions":[{"reaction":"wow","actor":"Bob"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 3)
	assert.Equal(t, before, after[:2])
}

func TestImportDYI_SameFilenamePhotosKeepOriginalMessages(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"a/photo.jpg"}]`)
	b := jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"b/photo.jpg"}]`)
	writeJSON(t, root, a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_LegacySameFilenamePhotosKeepOriginalMessages(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a/photo.jpg"}]`)
	b := jsonMessage(0, "Alice", "", `,"photos":[{"uri":"b/photo.jpg"}]`)
	writeJSON(t, root, a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_LegacyNarrowCaptionedPhotosKeepOriginalMessages(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	a := jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"a.jpg"}]`)
	b := jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, a, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__' || CAST(id - (SELECT MIN(id) FROM messages) AS TEXT)`)
	require.NoError(t, err)
	before := messageDetails(t, st)
	writeJSON(t, root, b)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, before, messageDetails(t, st))
}

func TestImportDYI_SenderlessCaptionedPhotoKeepsOriginalMessage(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "ok", `,"photos":[{"uri":"a.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, jsonMessage(0, "", "ok", `,"photos":[{"uri":"b.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 2)
	assert.Equal(t, before, after[:1])
}

func TestImportDYI_AttachmentSubsetReplay(t *testing.T) {
	for _, mode := range []string{"keyed", "legacy", "senderless"} {
		for _, tc := range []struct {
			name, initial, incoming, deleted  string
			wantMessages, originalAttachments int
		}{
			{"empty", `[{"uri":"a.jpg"}]`, `[{"uri":"a.jpg"}]`, "a.jpg", 1, 1},
			{"partial", `[{"uri":"a.jpg"},{"uri":"b.jpg"}]`, `[{"uri":"a.jpg"},{"uri":"b.jpg"}]`, "b.jpg", 1, 2},
			{"reordered", `[{"uri":"a.jpg"},{"uri":"b.jpg"}]`, `[{"uri":"b.jpg"},{"uri":"a.jpg"}]`, "", 1, 2},
			{"missing path", `[{"uri":"photos/a.jpg"}]`, `[{"uri":"photos/a.jpg"}]`, "", 1, 1},
			{"replacement", `[{"uri":"a.jpg"}]`, `[{"uri":"b.jpg"}]`, "", 2, 1},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				st, root := testutil.NewTestStore(t), t.TempDir()
				writeJSON(t, root, jsonMessage(0, "Alice", "ok", `,"photos":`+tc.initial))
				require.False(t, importFixture(t, st, root).HardErrors)
				var id int64
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
				if mode == "legacy" {
					_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
					require.NoError(t, err)
				}
				if tc.deleted != "" {
					_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM attachments WHERE source_attachment_id = ?`), tc.deleted)
					require.NoError(t, err)
				}
				if tc.name == "missing path" {
					_, err := st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL`)
					require.NoError(t, err)
				}
				sender := "Alice"
				if mode == "senderless" {
					sender = ""
				}
				writeJSON(t, root, jsonMessage(0, sender, "ok", `,"photos":`+tc.incoming))
				require.False(t, importFixture(t, st, root).HardErrors)
				assert.Equal(t, tc.wantMessages, countMessages(t, st, ""))
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), id).Scan(&count))
				assert.Equal(t, tc.originalAttachments, count)
				before := messageDetails(t, st)
				require.False(t, importFixture(t, st, root).HardErrors)
				assert.Equal(t, before, messageDetails(t, st))
			})
		}
	}
}

func TestImportDYI_PhotoOnlyAttachmentGainsPath(t *testing.T) {
	for _, mode := range []string{"keyed", "legacy", "senderless"} {
		t.Run(mode, func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			writeJSON(t, root, jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"}]`))
			require.False(t, importFixture(t, st, root).HardErrors)
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			if mode == "legacy" {
				_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
				require.NoError(t, err)
			}
			sender := "Alice"
			if mode == "senderless" {
				sender = ""
			}
			writeJSON(t, root, jsonMessage(0, sender, "", `,"photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]`))
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, 1, countMessages(t, st, ""))
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), id).Scan(&count))
			assert.Equal(t, 2, count)
			before := messageDetails(t, st)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, before, messageDetails(t, st))
		})
	}
}

func TestImportDYI_PhotoOnlyCrossKeyMatching(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		incoming                       []string
		wantMessages, firstAttachments int
	}{
		{"unchanged", []string{`[{"uri":"a.jpg"}]`, `[{"uri":"b.jpg"}]`}, 2, 1},
		{"one expands", []string{`[{"uri":"a.jpg"},{"uri":"c.jpg"}]`, `[{"uri":"b.jpg"}]`}, 2, 2},
		{"ambiguous", []string{`[{"uri":"a.jpg"},{"uri":"b.jpg"}]`}, 3, 1},
		{"replacement", []string{`[{"uri":"c.jpg"}]`}, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			write := func(photos []string) {
				var messages []string
				for _, photo := range photos {
					messages = append(messages, jsonMessage(0, "Alice", "", `,"photos":`+photo))
				}
				writeJSON(t, root, messages...)
			}
			write([]string{`[{"uri":"a.jpg"}]`, `[{"uri":"b.jpg"}]`})
			require.False(t, importFixture(t, st, root).HardErrors)
			var firstID, secondID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT MIN(id), MAX(id) FROM messages`).Scan(&firstID, &secondID))
			write(tc.incoming)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, tc.wantMessages, countMessages(t, st, ""))
			var first, second int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), firstID).Scan(&first))
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), secondID).Scan(&second))
			assert.Equal(t, tc.firstAttachments, first)
			assert.Equal(t, 1, second)
			before := messageDetails(t, st)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, before, messageDetails(t, st))
		})
	}
}

func TestImportDYI_PhotoOnlyInterruptedAttachments(t *testing.T) {
	for _, deleted := range []string{"all", "b.jpg"} {
		t.Run(deleted, func(t *testing.T) {
			st, root := testutil.NewTestStore(t), t.TempDir()
			writeJSON(t, root, jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]`))
			require.False(t, importFixture(t, st, root).HardErrors)
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			query := `DELETE FROM attachments`
			if deleted != "all" {
				query += ` WHERE source_attachment_id = 'b.jpg'`
			}
			_, err := st.DB().ExecContext(t.Context(), query)
			require.NoError(t, err)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, 1, countMessages(t, st, ""))
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), id).Scan(&count))
			assert.Equal(t, 2, count)
			before := messageDetails(t, st)
			require.False(t, importFixture(t, st, root).HardErrors)
			assert.Equal(t, before, messageDetails(t, st))
		})
	}
}

func TestImportDYI_PhotoOnlyReplacementKeepsOriginal(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeJSON(t, root, jsonMessage(0, "Alice", "", `,"photos":[{"uri":"a.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	before := messageDetails(t, st)
	writeJSON(t, root, jsonMessage(0, "Alice", "", `,"photos":[{"uri":"b.jpg"}]`))
	require.False(t, importFixture(t, st, root).HardErrors)
	after := messageDetails(t, st)
	require.Len(t, after, 2)
	assert.Equal(t, before, after[:1])
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, after, messageDetails(t, st))
}

func TestImportDYI_InterruptedReactionRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	like := `,"reactions":[{"reaction":"like","actor":"Bob"}]`
	writeJSON(t, root, jsonMessage(0, "Alice", "same", like), jsonMessage(0, "Alice", "same", ""))
	importFixture(t, st, root)
	var reactedID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions`).Scan(&reactedID))
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM reactions`)
	require.NoError(t, err)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&n))
	assert.Equal(t, 1, n)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), reactedID).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestImportDYI_InterruptedAttachmentRetry(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	photo := jsonMessage(1000, "Alice", "photo", `,"photos":[{"uri":"b.jpg"}]`)
	writeJSON(t, root, photo)
	require.False(t, importFixture(t, st, root).HardErrors)
	var photoID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&photoID))
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	writeJSON(t, root, jsonMessage(0, "Alice", "earlier", ""), photo)
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), photoID).Scan(&count))
	assert.Equal(t, 1, count)
	body, err := st.GetMessageBodyText(t.Context(), photoID)
	require.NoError(t, err)
	assert.Equal(t, "photo", body)
}

func TestImportDYI_IdenticalMessageDetails(t *testing.T) {
	t.Run("add", func(t *testing.T) {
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
	})
	t.Run("drop", func(t *testing.T) {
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
	})
	t.Run("change", func(t *testing.T) {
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
	})
}

func TestImportDYI_LegacyHTMLAttachmentWithoutSourceID(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	writeExport(t, root, "alice_T/message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>ok</div><img src="photos/x.jpg"><div>Sep 13, 2020, 12:26 PM</div></body></html>`)
	require.False(t, importFixture(t, st, root).HardErrors)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_T__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL, source_part_key = NULL, content_hash = NULL`)
	require.NoError(t, err)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	require.False(t, importFixture(t, st, root).HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var attachmentMessageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments`).Scan(&attachmentMessageID))
	assert.Equal(t, id, attachmentMessageID)
}
