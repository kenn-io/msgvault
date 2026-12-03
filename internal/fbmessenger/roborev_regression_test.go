package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, Format: format, AttachmentsDir: t.TempDir(), NoResume: true})
	require.NoError(t, err)
	require.False(t, summary.HardErrors)
}

func TestReviewAttachmentRecovery(t *testing.T) {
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
	for _, n := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			messages := make([]Message, n)
			old := make([]archivedMessage, n)
			for i := range n {
				stamp := time.UnixMilli(int64(i + 1))
				messages[i] = Message{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok"}
				old[i] = archivedMessage{key: fmt.Sprintf("thread__%s-0", contentKey(stamp.UnixMilli(), "Alice", "ok")), stamp: stamp.UnixMilli(), body: "ok", bodyFound: true}
			}
			b.ResetTimer()
			for range b.N {
				assignMessageKeys(messages, old, "thread__", "json")
			}
		})
	}
}

func TestReviewMessageKeyReplayScales(t *testing.T) {
	makeThread := func(n int) ([]Message, []archivedMessage) {
		messages := make([]Message, n)
		old := make([]archivedMessage, n)
		for i := range n {
			stamp := time.UnixMilli(int64(i + 1))
			messages[i] = Message{SentAt: stamp, SenderName: "Alice", Body: "ok", IdentityBody: "ok"}
			old[i] = archivedMessage{key: fmt.Sprintf("thread__%s-0", contentKey(stamp.UnixMilli(), "Alice", "ok")), stamp: stamp.UnixMilli(), body: "ok", bodyFound: true}
		}
		return messages, old
	}
	small, smallOld := makeThread(2000)
	large, largeOld := makeThread(8000)
	var ratios []float64
	for range 3 {
		start := time.Now()
		keys, _ := assignMessageKeys(small, smallOld, "thread__", "json")
		smallTime := time.Since(start)
		require.Len(t, keys, len(small))
		start = time.Now()
		keys, _ = assignMessageKeys(large, largeOld, "thread__", "json")
		largeTime := time.Since(start)
		require.Len(t, keys, len(large))
		ratios = append(ratios, float64(largeTime)/float64(smallTime))
	}
	slices.Sort(ratios)
	assert.Less(t, ratios[1], 10.0, "four times as many messages should not take quadratic matching work; ratios: %v", ratios)
}
