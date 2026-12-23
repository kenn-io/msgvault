package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func usePositionalKeys(t *testing.T, st *store.Store) {
	t.Helper()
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
}

func messengerThreadDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "your_activity_across_facebook/messages/inbox/alice_TEST")
	require.NoError(t, os.MkdirAll(dir, 0755))
	return root, dir
}

func writeMessengerFile(t *testing.T, dir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(content), 0644))
}

func messengerJSON(messages string) string {
	return `{"participants":[{"name":"Alice"},{"name":"Bob"}],"messages":[` + messages + `]}`
}

func TestImportDYI_JSONAndHTMLUseSeparateMessageKeys(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "photos"), 0755))
	photo := filepath.Join(dir, "photos", "a.jpg")
	require.NoError(t, os.WriteFile(photo, []byte("photo"), 0644))
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"caption","photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/photos/a.jpg"}],"reactions":[{"reaction":"x","actor":"Alice"}]}`))
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.NoError(t, os.Remove(photo))
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>caption</div><img src="your_activity_across_facebook/messages/inbox/alice_TEST/photos/a.jpg"><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	opts.Format = "html"
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, countMessages(t, st, ""))
}

func TestImportDYI_NarrowedTwinsKeepDetails(t *testing.T) {
	for _, positional := range []bool{false, true} {
		t.Run(fmt.Sprintf("positional=%t", positional), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			first := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"x","actor":"Alice"}]}`
			second := `{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"y","actor":"Bob"}]}`
			writeMessengerFile(t, dir, messengerJSON(first+","+second))
			importFixture(t, st, root)
			if positional {
				usePositionalKeys(t, st)
			}
			type details struct {
				id                             int64
				sender, photo, reaction, actor string
			}
			snapshot := func() []details {
				t.Helper()
				rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, mr.display_name, a.source_attachment_id, r.reaction_value, p.email_address
			FROM messages m JOIN message_recipients mr ON mr.message_id=m.id AND mr.recipient_type='from'
			JOIN attachments a ON a.message_id=m.id JOIN reactions r ON r.message_id=m.id
			JOIN participants p ON p.id=r.participant_id ORDER BY m.id`)
				require.NoError(t, err)
				defer func() { _ = rows.Close() }()
				var result []details
				for rows.Next() {
					var d details
					require.NoError(t, rows.Scan(&d.id, &d.sender, &d.photo, &d.reaction, &d.actor))
					result = append(result, d)
				}
				require.NoError(t, rows.Err())
				return result
			}
			before := snapshot()
			require.Len(t, before, 2)
			assert.Equal(t, details{id: before[0].id, sender: "Alice", photo: "a.jpg", reaction: "x", actor: Address("Alice").Email}, before[0])
			assert.Equal(t, details{id: before[1].id, sender: "Bob", photo: "a.jpg", reaction: "y", actor: Address("Bob").Email}, before[1])
			importFixture(t, st, root)
			assert.Equal(t, before, snapshot())
			survivor := `{"timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"y","actor":"Bob"}]}`
			writeMessengerFile(t, dir, messengerJSON(survivor))
			importFixture(t, st, root)
			assert.Equal(t, 2, countMessages(t, st, ""))
			assert.Equal(t, before, snapshot())
		})
	}
}

func TestReimportWidenedExportKeepsMissingPhotoOnItsMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	for _, folder := range []string{"a", "b"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, folder), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, folder, "photo.jpg"), []byte(folder), 0o644))
	}
	message := func(folder, reaction string) string {
		return fmt.Sprintf(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"your_activity_across_facebook/messages/inbox/alice_TEST/%s/photo.jpg"}],"reactions":[{"reaction":"%s","actor":"Alice"}]}`, folder, reaction)
	}
	writeMessengerFile(t, dir, messengerJSON(message("b", "y")))
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var originalID int64
	var originalHash, originalPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id, content_hash, storage_path FROM attachments`).Scan(&originalID, &originalHash, &originalPath))
	require.NotEmpty(t, originalHash)
	require.NotEmpty(t, originalPath)
	require.NoError(t, os.Remove(filepath.Join(dir, "b", "photo.jpg")))
	writeMessengerFile(t, dir, messengerJSON(message("a", "x")+","+message("b", "y")))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, countMessages(t, st, ""))
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, a.source_attachment_id, a.content_hash, a.storage_path, r.reaction_value FROM messages m JOIN attachments a ON a.message_id=m.id JOIN reactions r ON r.message_id=m.id ORDER BY a.source_attachment_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	type details struct {
		id                            int64
		path, hash, storage, reaction string
	}
	var got []details
	for rows.Next() {
		var d details
		require.NoError(t, rows.Scan(&d.id, &d.path, &d.hash, &d.storage, &d.reaction))
		got = append(got, d)
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, 2)
	assert.Contains(t, got[0].path, "/a/photo.jpg")
	assert.Equal(t, "x", got[0].reaction)
	assert.Contains(t, got[1].path, "/b/photo.jpg")
	assert.Equal(t, originalID, got[1].id)
	assert.Equal(t, originalHash, got[1].hash)
	assert.Equal(t, originalPath, got[1].storage)
	assert.Equal(t, "y", got[1].reaction)
}

// Answered calls without a duration used to be archived as missed calls, so
// each reimport must correct the row that body was keyed under.
func TestImportDYI_AnsweredCallReimportUpdatesInPlace(t *testing.T) {
	// The key earlier releases stored: the digest is the SHA-256 prefix of
	// "[call: missed, 0s]". Changing it would duplicate archived calls.
	const archivedKey = "inbox/alice_TEST__c1600000000000-c3bee3e03ab9-0"
	for _, duration := range []string{"", `,"call_duration":0`} {
		t.Run("fields="+duration, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
			call := func(missed string) string {
				return messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"type":"Call","content":"The video call ended.","missed":` + missed + duration + `}`)
			}
			missedHits := func() int64 {
				t.Helper()
				_, total, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"missed"}}, 0, 10)
				require.NoError(err)
				return total
			}

			writeMessengerFile(t, dir, call("true"))
			_, err := ImportDYI(t.Context(), st, opts)
			require.NoError(err)
			require.EqualValues(1, missedHits())
			var originalID int64
			var key string
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id, source_message_id FROM messages").Scan(&originalID, &key))
			require.Equal(archivedKey, key)

			writeMessengerFile(t, dir, call("false"))
			for range 2 {
				_, err = ImportDYI(t.Context(), st, opts)
				require.NoError(err)
				assert.Equal(1, countMessages(t, st, ""))
				body, err := st.GetMessageBodyText(t.Context(), originalID)
				require.NoError(err)
				assert.NotContains(body, "missed")
				assert.Zero(missedHits())
			}
		})
	}
}

func TestImportDYI_PartialFolderMove(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	opts := ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
	const first = `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`
	writeMessengerFile(t, dir, messengerJSON(first+`,{"sender_name":"Bob","timestamp_ms":1600000001000,"content":"bye"}`))
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var source, id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT source_id, id FROM messages LIMIT 1").Scan(&source, &id))
	label, err := st.EnsureLabel(t.Context(), source, "saved", "Saved", "user")
	require.NoError(t, err)
	require.NoError(t, st.LinkMessageLabel(t.Context(), id, label))
	moved := filepath.Join(filepath.Dir(filepath.Dir(dir)), "archived_threads", filepath.Base(dir))
	require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0755))
	require.NoError(t, os.Rename(dir, moved))
	writeMessengerFile(t, moved, messengerJSON(first))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	rows, err := st.DB().QueryContext(t.Context(), "SELECT name FROM labels JOIN message_labels ON labels.id = label_id")
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var labels []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		labels = append(labels, name)
	}
	require.NoError(t, rows.Err())
	assert.ElementsMatch(t, []string{"Messenger", "Messenger", "Messenger / Archived", "Messenger / Archived", "Saved"}, labels)
}

func TestImportDYI_ChatChangesFolder(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: Address("Bob").Email, AttachmentsDir: t.TempDir(), NoResume: true}
	for _, section := range []string{"e2ee_cutover", "inbox"} {
		opts.RootDir = t.TempDir()
		path := "your_activity_across_facebook/messages/" + section + "/alice_TEST"
		dir := filepath.Join(opts.RootDir, path)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("photo"), 0600))
		writeMessengerFile(t, dir, messengerJSON(fmt.Sprintf(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"},{"sender_name":"Bob","timestamp_ms":1600000001000,"photos":[{"uri":"%s/a.jpg"}]}`, path)))
		summary, err := ImportDYI(t.Context(), st, opts)
		require.NoError(t, err)
		require.False(t, summary.HardErrors)
		counts := snapshotRowCounts(t, st)
		assert.Equal(t, 1, counts["conversations"])
		assert.Equal(t, 2, counts["messages"])
		assert.Equal(t, 1, counts["attachments"])
	}
}

func TestImportDYI_SameNameSeparateThreads(t *testing.T) {
	for _, name := range []string{"two folders", "flat encrypted file"} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			opts := ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
			body := messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`)
			messages := filepath.Dir(filepath.Dir(dir))
			if name == "two folders" {
				writeMessengerFile(t, dir, body)
				_, err := ImportDYI(t.Context(), st, opts)
				require.NoError(t, err)
				dir = filepath.Join(messages, "archived_threads", filepath.Base(dir))
				require.NoError(t, os.MkdirAll(dir, 0755))
			} else {
				data, err := os.ReadFile("testdata/e2ee_simple/your_activity_across_facebook/messages/alice_1.json")
				require.NoError(t, err)
				file := filepath.Join(messages, filepath.Base(dir)+".json")
				require.NoError(t, os.WriteFile(file, data, 0600))
				_, err = ImportDYI(t.Context(), st, opts)
				require.NoError(t, err)
				require.NoError(t, os.Remove(file))
			}
			writeMessengerFile(t, dir, body)
			_, err := ImportDYI(t.Context(), st, opts)
			require.NoError(t, err)
			assert.Equal(t, 2, snapshotRowCounts(t, st)["conversations"])
		})
	}
}

func TestImportDYI_FolderMoveBesideFlatFile(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	opts := ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
	messages := filepath.Dir(filepath.Dir(dir))
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	data, err := os.ReadFile("testdata/e2ee_simple/your_activity_across_facebook/messages/alice_1.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(messages, filepath.Base(dir)+".json"), data, 0600))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	before := snapshotRowCounts(t, st)
	require.Equal(t, 2, before["conversations"])

	moved := filepath.Join(messages, "archived_threads", filepath.Base(dir))
	require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0755))
	require.NoError(t, os.Rename(dir, moved))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	after := snapshotRowCounts(t, st)
	assert.Equal(t, before["conversations"], after["conversations"])
	assert.Equal(t, before["messages"], after["messages"])
}

func TestImportDYI_AmbiguousFolderKeepsOwnChat(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, inbox := messengerThreadDir(t)
	opts := ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
	messages := filepath.Dir(filepath.Dir(inbox))
	archived := filepath.Join(messages, "archived_threads", filepath.Base(inbox))
	require.NoError(t, os.MkdirAll(archived, 0755))
	body := messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`)
	writeMessengerFile(t, inbox, body)
	writeMessengerFile(t, archived, body)
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	require.Equal(t, 2, snapshotRowCounts(t, st)["conversations"])

	filtered := filepath.Join(messages, "filtered_threads", filepath.Base(inbox))
	require.NoError(t, os.MkdirAll(filepath.Dir(filtered), 0755))
	require.NoError(t, os.Rename(inbox, filtered))
	require.NoError(t, os.RemoveAll(archived))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 3, snapshotRowCounts(t, st)["conversations"])
}

func TestImportDYI_LimitedThreadLabels(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"},{"sender_name":"Bob","timestamp_ms":1600000001000,"content":"bye"}`))
	_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), Limit: 1})
	require.NoError(t, err)
	require.Equal(t, 1, countMessages(t, st, ""))
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM labels JOIN message_labels ON labels.id = label_id WHERE name IN ('Messenger', 'Messenger / Inbox')").Scan(&n))
	assert.Equal(t, 2, n)
}

func TestImportDYI_CutoverCollision(t *testing.T) {
	for section, label := range map[string]string{"inbox": "Messenger / Inbox", "archived_threads": "Messenger / Archived"} {
		t.Run(section, func(t *testing.T) {
			testCutoverCollision(t, section, label)
		})
	}
}

func testCutoverCollision(t *testing.T, section, label string) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	opts := ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
	old := filepath.Join(filepath.Dir(filepath.Dir(dir)), "e2ee_cutover", filepath.Base(dir))
	require.NoError(t, os.MkdirAll(old, 0755))
	writeMessengerFile(t, old, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	dir = filepath.Join(filepath.Dir(filepath.Dir(dir)), section, filepath.Base(dir))
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.Rename(filepath.Join(old, "message_1.json"), filepath.Join(dir, "message_1.json")))
	require.NoError(t, os.Remove(old))
	data, err := os.ReadFile("testdata/e2ee_simple/your_activity_across_facebook/messages/alice_1.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)+".json"), data, 0600))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, snapshotRowCounts(t, st)["conversations"])
	const labeled = " AND id IN (SELECT message_id FROM message_labels JOIN labels ON labels.id = label_id WHERE name = '%s')"
	assert.Equal(t, 1, countMessages(t, st, "snippet = 'hello'"+fmt.Sprintf(labeled, label)))
	encrypted := countMessages(t, st, "snippet <> 'hello'")
	require.Positive(t, encrypted)
	assert.Equal(t, encrypted, countMessages(t, st, "snippet <> 'hello'"+fmt.Sprintf(labeled, "Messenger / E2EE")))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, encrypted+1, countMessages(t, st, ""))
}

func TestThreadLabelRevision(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello"}`))
	_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Bob").Email, RootDir: root, AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	var source, conv int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT source_id, conversation_id FROM messages").Scan(&source, &conv))
	label, err := st.EnsureLabel(t.Context(), source, "saved", "Saved", "user")
	require.NoError(t, err)
	before, err := st.DerivedDataRevision()
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, setThreadLabels(t.Context(), st, source, conv, "inbox", map[string]int64{"Messenger": label}))
		after, err := st.DerivedDataRevision()
		require.NoError(t, err)
		assert.Equal(t, before+1, after)
	}
}
