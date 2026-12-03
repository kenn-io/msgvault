package fbmessenger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_LegacyEditedMessageKeepsOriginal(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"old","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"new"}`))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies ORDER BY message_id LIMIT 1`).Scan(&body))
	assert.Contains(t, body, "old")
}

func TestImportDYI_ReactedPhotoAcrossFormats(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/photos/a.jpg"}],"reactions":[{"reaction":"x","actor":"Test User"}]}`))
	writeHTML := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><img src="photos/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(writeHTML), 0644))
	var originalID int64
	var before []string
	for _, format := range []string{"json", "html"} {
		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: format, AttachmentsDir: t.TempDir()})
		require.NoError(t, err)
		var reactionID int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions WHERE reaction_value='x'`).Scan(&reactionID))
		if format == "json" {
			originalID = reactionID
			before = attachmentRows(t, st)
			require.Len(t, before, 1)
		} else {
			assert.Equal(t, originalID, reactionID)
		}
	}
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Equal(t, before, attachmentRows(t, st))
}

func TestImportDYI_CrossFormatPhotoDirectories(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(folder string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"caption","photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/` + folder + `/a.jpg"}]}`
	}
	writeMessengerFile(t, dir, messengerJSON(message("one")+","+message("two")))
	data := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>caption</div><img src="two/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(data), 0644))
	var before []string
	var twoID int64
	for i, format := range []string{"json", "html"} {
		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("user-a@example.org").Email, RootDir: root, Format: format, AttachmentsDir: t.TempDir()})
		require.NoError(t, err)
		if i == 0 {
			before = attachmentRows(t, st)
			require.Len(t, before, 2)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments WHERE source_attachment_id LIKE '%/two/a.jpg'`).Scan(&twoID))
		}
	}
	assert.Equal(t, 2, countMessages(t, st, ""))
	var htmlID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments WHERE source_attachment_id LIKE '%/two/a.jpg'`).Scan(&htmlID))
	assert.Equal(t, twoID, htmlID)
}

func TestImportDYI_BodylessPositionalRetry(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		want       int
	}{
		{"same message", "old", 1},
		{"changed message", "new", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			message := func(body string) string {
				return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"` + body + `"}`
			}
			writeMessengerFile(t, dir, messengerJSON(message("old")))
			importFixture(t, st, root)
			usePositionalKeys(t, st)
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
			require.NoError(t, err)
			writeMessengerFile(t, dir, messengerJSON(message(tc.next)))
			importFixture(t, st, root)
			assert.Equal(t, tc.want, countMessages(t, st, ""))
			var snippet string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages ORDER BY id LIMIT 1`).Scan(&snippet))
			assert.Equal(t, "old", snippet)
		})
	}
}

func TestImportDYI_LiteralSuffixWithSavedReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	literal := "hello\n\n[reacted: note]"
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text=?`), literal)
	require.NoError(t, err)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies ORDER BY message_id LIMIT 1`).Scan(&body))
	assert.Equal(t, literal, body)
}

func TestImportDYI_RetryInterruptedAttachmentWrite(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`
	writeMessengerFile(t, dir, messengerJSON(message))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
		return count == 1
	})
	_, err := ImportDYI(ctx, st, ImportOptions{Me: Address("user-a@example.org").Email, RootDir: root, Format: formatAuto, AttachmentsDir: t.TempDir()})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, canceled())
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	require.Len(t, attachmentRows(t, st), 1)
	_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("user-a@example.org").Email, RootDir: root, Format: formatAuto, AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Equal(t, []string{fmt.Sprintf("%d:a.jpg:a.jpg", id), fmt.Sprintf("%d:b.jpg:b.jpg", id)}, attachmentRows(t, st))
}

func TestImportDYI_LiteralSuffixBeforeReactionReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello\n\n[reacted: note]","reactions":[{"reaction":"x","actor":"Alice"}]}`
	writeMessengerFile(t, dir, messengerJSON(message))
	importFixture(t, st, root)
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_LiteralSuffixEqualToSavedReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	importFixture(t, st, root)
	literal := "ok\n\n[reacted: x (Alice)]"
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text=?`), literal)
	require.NoError(t, err)
	html := "<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>" + literal + "</div><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
	assert.Equal(t, literal, body)
}

func TestImportDYI_LegacyAttachmentWithoutSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"photos/a.jpg"}]}`
	writeMessengerFile(t, dir, messengerJSON(message))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = NULL`)
	require.NoError(t, err)
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Len(t, attachmentRows(t, st), 1)
}

func TestImportDYI_IdenticalMessageGrowth(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`
	writeMessengerFile(t, dir, messengerJSON(message+","+message))
	importFixture(t, st, root)
	first := messageIDAt(t, st, "inbox/alice_TEST", 0)
	second := messageIDAt(t, st, "inbox/alice_TEST", 1)
	writeMessengerFile(t, dir, messengerJSON(message+","+message+","+message))
	summary := importFixture(t, st, root)
	assert.Equal(t, 3, countMessages(t, st, ""))
	assert.Zero(t, summary.MessagesSkipped)
	assert.Zero(t, summary.Errors)
	var existing int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE id IN (?, ?)`), first, second).Scan(&existing))
	assert.Equal(t, 2, existing)
}

func TestImportDYI_SenderRestored(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"timestamp_ms":1600000000000,"content":"hello"}`))
	importFixture(t, st, root)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var sender string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id=? AND recipient_type='from'`), id).Scan(&sender))
	assert.Equal(t, "Alice", sender)
}

func TestImportDYI_RetryInterruptedReactionWrite(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello","reactions":[{"reaction":"x","actor":"Alice"}]}`))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var bodies, reactions int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM message_bodies), (SELECT COUNT(*) FROM reactions)`).Scan(&bodies, &reactions))
		return bodies == 1 && reactions == 0
	})
	opts := ImportOptions{Me: Address("user-a@example.org").Email, RootDir: root, Format: formatAuto, AttachmentsDir: t.TempDir()}
	_, err := ImportDYI(ctx, st, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, canceled())
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, countMessages(t, st, ""))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value='x'`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportDYI_PartialPhotoDoesNotClaimShorter(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	long := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`
	short := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`
	writeMessengerFile(t, dir, messengerJSON(long))
	importFixture(t, st, root)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE source_attachment_id='b.jpg'`)
	require.NoError(t, err)
	writeMessengerFile(t, dir, messengerJSON(short+","+long))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	var idB int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments WHERE source_attachment_id='b.jpg'`).Scan(&idB))
	assert.Equal(t, id, idB)
}
