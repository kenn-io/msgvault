package fbmessenger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestReviewMessageKeyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := assignMessageKeys(ctx, []Message{{}}, nil, "thread__")
	require.ErrorIs(t, err, context.Canceled)
}

type cancelDuringMatch struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelDuringMatch) Err() error {
	c.checks++
	if c.checks == 4 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestReviewMessageKeyCancellationDuringMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stamp := time.UnixMilli(1000)
	msg := Message{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok"}
	old := archivedMessage{stamp: 1000, key: "thread__" + contentKeyVersion + contentKey(1000, "Alice", "ok") + "-0", body: "ok", bodyFound: true}
	_, _, err := assignMessageKeys(&cancelDuringMatch{Context: ctx, cancel: cancel}, []Message{msg}, []archivedMessage{old}, "thread__")
	require.ErrorIs(t, err, context.Canceled)
}

func TestReviewNamedMatchPrecedesSenderless(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "Alice", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok\n\n[reacted: x]", bodyFound: true}}
	messages := []Message{
		{SentAt: stamp, Body: old[0].body, IdentityBody: old[0].body},
		{SentAt: stamp, SenderName: "Alice", Body: "ok\n\n[reacted: y]", IdentityBody: "ok"},
	}
	keys, _, err := assignMessageKeys(t.Context(), messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[1])
	assert.NotEqual(t, key, keys[0])
}

func TestReviewSenderlessCandidateAppearsOnce(t *testing.T) {
	stamp := time.UnixMilli(1000)
	key := "thread__" + contentKeyVersion + contentKey(1000, "", "ok") + "-0"
	old := []archivedMessage{{stamp: 1000, key: key, body: "ok", bodyFound: true}}
	messages := []Message{{SentAt: stamp, Body: "ok", IdentityBody: "ok"}}
	keys, _, err := assignMessageKeys(t.Context(), messages, old, "thread__")
	require.NoError(t, err)
	assert.Equal(t, key, keys[0])
}

func reviewThreadDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	return root, dir
}

func reviewWrite(t *testing.T, dir, filename, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644))
}

func reviewJSON(messages string) string {
	return `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
}

func reviewImport(t *testing.T, st *store.Store, root, format string) {
	t.Helper()
	summary := importFixtureFormat(t, st, root, format, true)
	require.False(t, summary.HardErrors)
}

func TestReviewAmbiguousReactionsLeaveThreadUnchanged(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	message := func(reaction string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	reviewWrite(t, dir, "message_1.json", reviewJSON(message("a")+","+message("b")))
	reviewImport(t, st, root, "json")
	var rawBefore []byte
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT raw_data FROM message_raw LIMIT 1`).Scan(&rawBefore))
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Bob","timestamp_ms":1599999999000,"content":"new"},`+message("c")))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.False(t, summary.HardErrors)
	assert.Equal(t, 3, countMessages(t, st, ""))
	var reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value = 'c'`).Scan(&reactions))
	assert.Zero(t, reactions)
	var rawAfter []byte
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT raw_data FROM message_raw LIMIT 1`).Scan(&rawAfter))
	assert.Equal(t, rawBefore, rawAfter)
}

func TestReviewUnknownMessageKeyStopsImport(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	reviewImport(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = REPLACE(source_message_id, '__v1:', '__v2:')`)
	require.NoError(t, err)
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: "json", AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestReviewIncompletePositionalMessageStopsRetry(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	reviewImport(t, st, root, "json")
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	summary := importFixtureFormat(t, st, root, "json", true)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestReviewAttachmentRecovery(t *testing.T) {
	t.Run("nullable saved attachment count", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET attachment_count = NULL`)
		require.NoError(t, err)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
	})
	t.Run("missing text body does not claim a photo", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
		require.NoError(t, err)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`))
		reviewImport(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
	t.Run("complete text stays separate", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		write := func(extra string) {
			reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"`+extra+`}`))
		}
		write("")
		reviewImport(t, st, root, "json")
		write(`,"photos":[{"uri":"a.jpg"}]`)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 2, countMessages(t, st, ""))
	})
	t.Run("partial attachment write is retried", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE source_attachment_id = 'b.jpg'`)
		require.NoError(t, err)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
		assert.Len(t, attachmentRows(t, st), 2)
	})
	t.Run("partial positional attachment write is retried", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root, dir := reviewThreadDir(t)
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`))
		reviewImport(t, st, root, "json")
		_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE source_attachment_id = 'b.jpg'`)
		require.NoError(t, err)
		reviewImport(t, st, root, "json")
		assert.Equal(t, 1, countMessages(t, st, ""))
		assert.Len(t, attachmentRows(t, st), 2)
	})
}

func TestReviewEditedMessageKeepsRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	write := func(body string) {
		reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"`+body+`"}`))
	}
	write("before")
	reviewImport(t, st, root, "json")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	write("after")
	reviewImport(t, st, root, "json")
	assert.Equal(t, 1, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "after", body)
}

func TestReviewHTMLSecondsStayOnOriginalRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	first := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:05 PM</div>`
	second := `<div>Alice</div><div>ok</div><div>Sep 13, 2020, 12:26:30 PM</div>`
	write := func(messages string) {
		reviewWrite(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div>`+messages+`</body></html>`)
	}
	write(first + second)
	reviewImport(t, st, root, "html")
	var firstID int64
	var before time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id, sent_at FROM messages ORDER BY sent_at LIMIT 1`).Scan(&firstID, &before))
	write(second)
	reviewImport(t, st, root, "html")
	var after time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sent_at FROM messages WHERE id = ?`), firstID).Scan(&after))
	assert.Equal(t, before, after)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestReviewJSONDoesNotOverwriteHTML(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	reviewWrite(t, dir, "message_1.html", `<html><body><div>Participants: Alice, Bob</div><div>Alice</div><div>html message</div><div>Sep 13, 2020, 12:27 PM</div></body></html>`)
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"}`))
	reviewImport(t, st, root, "both")
	var id int64
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id, b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id LIKE '%__html_%'`).Scan(&id, &body))
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"json"},{"timestamp_ms":1600000020000}`))
	reviewImport(t, st, root, "both")
	var after string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&after))
	assert.Equal(t, body, after)
	assert.Equal(t, 3, countMessages(t, st, ""))
}

func TestReviewSenderlessDoesNotClaimNamedSibling(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := reviewThreadDir(t)
	alice := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`
	bob := `{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"ok"}`
	reviewWrite(t, dir, "message_1.json", reviewJSON(alice+","+bob))
	reviewImport(t, st, root, "json")
	var aliceID, bobID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM message_recipients WHERE recipient_type = 'from' AND display_name = 'Alice'`).Scan(&aliceID))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM message_recipients WHERE recipient_type = 'from' AND display_name = 'Bob'`).Scan(&bobID))
	reviewWrite(t, dir, "message_1.json", reviewJSON(`{"timestamp_ms":1600000000000,"content":"ok"},`+alice))
	reviewImport(t, st, root, "json")
	assert.Equal(t, 2, countMessages(t, st, ""))
	var name string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from'`), bobID).Scan(&name))
	assert.Equal(t, "Bob", name)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from'`), aliceID).Scan(&name))
	assert.Equal(t, "Alice", name)
}

func TestReviewRepeatedAttachmentReplay(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "new archive"
		if legacy {
			name = "positional archive"
		}
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := reviewThreadDir(t)
			reviewWrite(t, dir, "message_1.json", reviewJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"a.jpg"}]}`))
			reviewImport(t, st, root, "json")
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			if legacy {
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = ? WHERE id = ?`), "inbox/alice_TEST__0", id)
				require.NoError(t, err)
			}
			for range 2 {
				reviewImport(t, st, root, "json")
				assert.Equal(t, 1, countMessages(t, st, ""))
				assert.Len(t, attachmentRows(t, st), 1)
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE id = ?`), id).Scan(&count))
				assert.Equal(t, 1, count)
			}
		})
	}
}

func BenchmarkReviewMessageKeyReplay(b *testing.B) {
	for _, sameStamp := range []bool{false, true} {
		for _, n := range []int{1000, 4000, 16000} {
			b.Run(fmt.Sprintf("same-stamp=%t/%d", sameStamp, n), func(b *testing.B) {
				messages := make([]Message, n)
				old := make([]archivedMessage, n)
				for i := range n {
					stamp := time.UnixMilli(int64(i + 1))
					if sameStamp {
						stamp = time.UnixMilli(1)
					}
					body := fmt.Sprint(i)
					messages[i] = Message{SentAt: stamp, SenderName: "Alice", Body: body, IdentityBody: body}
					old[i] = archivedMessage{key: fmt.Sprintf("thread__v1:%s-0", contentKey(stamp.UnixMilli(), "Alice", body)), stamp: stamp.UnixMilli(), body: body, bodyFound: true}
				}
				b.ResetTimer()
				for range b.N {
					_, _, err := assignMessageKeys(b.Context(), messages, old, "thread__")
					require.NoError(b, err)
				}
			})
		}
	}
	for _, n := range []int{500, 5000} {
		b.Run(fmt.Sprintf("identical/%d", n), func(b *testing.B) {
			messages := make([]Message, n)
			old := make([]archivedMessage, n)
			stamp := time.UnixMilli(1)
			hash := contentKey(1, "Alice", "ok")
			for i := range n {
				messages[i] = Message{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok"}
				old[i] = archivedMessage{key: fmt.Sprintf("thread__v1:%s-%d", hash, i), stamp: 1, body: "ok", bodyFound: true}
			}
			b.ResetTimer()
			for range b.N {
				_, _, err := assignMessageKeys(b.Context(), messages, old, "thread__")
				require.NoError(b, err)
			}
		})
	}
}
