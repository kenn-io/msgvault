package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportTextWithoutAttachmentWrites(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_media_stats() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'unexpected attachment stats write'; END $$`)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_media_stats BEFORE UPDATE OF attachment_count ON messages FOR EACH ROW EXECUTE FUNCTION fail_media_stats()`)
		require.NoError(err)
	} else {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_media_stats BEFORE UPDATE OF attachment_count ON messages BEGIN SELECT RAISE(ABORT, 'unexpected attachment stats write'); END`)
		require.NoError(err)
	}
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"only text"}]}`))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(err)
	assert.EqualValues(t, 1, summary.MessagesAdded)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT attachment_count FROM messages").Scan(&count))
	assert.Zero(t, count)
}

func TestImportPeerCollision(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":555,"type":"personal_chat","messages":[{"id":1,"type":"message","from_id":"user1","text":"direct","date_unixtime":"1610909872"}]},{"id":555,"type":"private_supergroup","messages":[{"id":1,"type":"message","from_id":"user2","text":"group","date_unixtime":"1610909872"}]}]}}`))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(err)
	assert.EqualValues(2, summary.MessagesAdded)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM conversations").Scan(&n))
	assert.Equal(2, n)
	for _, key := range []string{"user555:1", "channel555:1"} {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT count(*) FROM messages WHERE source_message_id = ?"), key).Scan(&n))
		assert.Equal(1, n)
	}
}

func TestImportConversationPerExportedChat(t *testing.T) {
	for _, messages := range []string{`[]`, `[{"id":1,"type":"service"}]`} {
		t.Run(messages, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"name":"Example chat","type":"personal_chat","messages":`+messages+`}`))
			opts := ImportOptions{RootDir: root, Me: "1"}
			var originalID int64
			for range 2 {
				summary, err := Import(t.Context(), st, opts)
				require.NoError(err)
				assert.Zero(summary.MessagesAdded)
				var id int64
				var title, kind string
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id, title, conversation_type FROM conversations WHERE source_conversation_id = 'user2'").Scan(&id, &title, &kind))
				assert.Equal("Example chat", title)
				assert.Equal("direct_chat", kind)
				if originalID == 0 {
					originalID = id
				}
				assert.Equal(originalID, id)
			}
		})
	}
}

func TestImportCrossPeerAndLaterReplies(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":7,"type":"private_supergroup","messages":[{"id":-999999999,"type":"message","text":"wrong parent","date_unixtime":"1610909872"},{"id":2,"type":"message","reply_to_message_id":-999999999,"reply_to_peer_id":"channel9","date_unixtime":"1610909872","text":""},{"id":3,"type":"message","reply_to_message_id":4,"date_unixtime":"1610909872","text":""}]},{"id":9,"type":"public_channel","messages":[{"id":-999999999,"type":"message","text":"correct parent","date_unixtime":"1610909872"}]}]}}`))
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(err)
	var parent string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT p.source_message_id FROM messages m JOIN messages p ON p.id = m.reply_to_message_id WHERE m.source_message_id = ?"), "channel7:2").Scan(&parent))
	assert.Equal("channel9:-999999999", parent)
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":7,"type":"private_supergroup","messages":[{"id":4,"type":"message","text":"later parent","date_unixtime":"1610909872"}]},{"id":8,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"invalid","text":""}]}]}}`))
	_, err = Import(t.Context(), st, ImportOptions{RootDir: root})
	require.ErrorContains(err, "date_unixtime")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT p.source_message_id FROM messages m JOIN messages p ON p.id = m.reply_to_message_id WHERE m.source_message_id = ?"), "channel7:3").Scan(&parent))
	assert.Equal("channel7:4", parent)
}

func TestImportSingleOwnerAndUnknownType(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	_, err := Import(t.Context(), st, ImportOptions{RootDir: "testdata/single"})
	require.ErrorIs(err, ErrNoOwner)
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: "testdata/single", Me: "123"})
	require.NoError(err)
	assert.Positive(summary.MessagesAdded)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":4,"type":"future_chat","messages":[]}`))
	summary, err = Import(t.Context(), st, ImportOptions{RootDir: root, Me: "123"})
	require.NoError(err)
	assert.Equal(1, summary.ChatsSkipped)
}

// cancelWriter interrupts after the first chat has been stored.
type cancelWriter struct{ cancel context.CancelFunc }

func (w cancelWriter) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }

func TestImportCancelledAfterChatResumes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","text":"first","date_unixtime":"1610909872","reply_to_message_id":2},{"id":2,"type":"message","text":"parent","date_unixtime":"1610909872"}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","text":"second","date_unixtime":"1610909872"}]}]}}`))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	summary, err := Import(ctx, st, ImportOptions{RootDir: root, Logger: slog.New(slog.NewTextHandler(cancelWriter{cancel}, nil))})
	require.ErrorIs(err, context.Canceled)
	assert.EqualValues(2, summary.MessagesAdded)
	var parent string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT p.source_message_id FROM messages m JOIN messages p ON p.id = m.reply_to_message_id WHERE m.source_message_id = 'user2:1'").Scan(&parent))
	assert.Equal("user2:2", parent)
	summary, err = Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Equal(1, summary.ChatsProcessed)
}

func TestImportReplacementExportAfterFailure(t *testing.T) {
	t.Run("changed size, same mtime after failed run", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"invalid","text":""}]}]}}`))
		_, err := Import(t.Context(), st, ImportOptions{RootDir: root})
		require.ErrorContains(err, "date_unixtime")
		info, err := os.Stat(filepath.Join(root, resultFile))
		require.NoError(err)
		testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""},{"id":2,"type":"message","text":"new in completed chat","date_unixtime":"1610909872"}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""}]}]}}`))
		require.NoError(os.Chtimes(filepath.Join(root, resultFile), info.ModTime(), info.ModTime()))
		summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
		require.NoError(err)
		assert.False(summary.WasResumed)
		assert.EqualValues(2, summary.MessagesAdded)
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE source_message_id = 'user2:2'").Scan(&n))
		assert.Equal(1, n)
	})
	t.Run("same size, same mtime, new message in completed chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		newMessage := `,{"id":2,"type":"message","date_unixtime":"1610909872","text":""}`
		data := `{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""}]}]}}` + strings.Repeat(" ", len(newMessage))
		testutil.WriteFile(t, root, "result.json", []byte(data))
		info, err := os.Stat(filepath.Join(root, resultFile))
		require.NoError(err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err = Import(ctx, st, ImportOptions{RootDir: root, Logger: slog.New(slog.NewTextHandler(cancelWriter{cancel}, nil))})
		require.ErrorIs(err, context.Canceled)
		replacement := strings.Replace(strings.TrimRight(data, " "), `"text":""}]`, `"text":""}`+newMessage+`]`, 1)
		require.Len(replacement, len(data))
		testutil.WriteFile(t, root, "result.json", []byte(replacement))
		require.NoError(os.Chtimes(filepath.Join(root, resultFile), info.ModTime(), info.ModTime()))
		summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
		require.NoError(err)
		assert.False(summary.WasResumed)
		assert.EqualValues(2, summary.MessagesAdded)
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE source_message_id IN ('user2:1', 'user2:2')").Scan(&n))
		assert.Equal(2, n)
	})
}

func TestImportMediaFilenameContainsWarningWords(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","file":"files/(File not included).txt","date_unixtime":"1610909872","text":""}]}`))
	require.NoError(os.Mkdir(filepath.Join(root, "files"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "(File not included).txt"), []byte("attachment bytes"), 0600))
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
	var path string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT storage_path FROM attachments").Scan(&path))
	data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
	require.NoError(err)
	assert.Equal("attachment bytes", string(data))
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT attachment_count FROM messages").Scan(&n))
	assert.Equal(1, n)
}

func TestImportRepeatedLimitAdvances(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","text":""},{"id":2,"type":"message","date_unixtime":"1610909872","text":""},{"id":3,"type":"message","date_unixtime":"1610909872","text":""}]}`))
	for i := range 3 {
		summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1", Limit: 1})
		require.NoError(err)
		assert.EqualValues(1, summary.MessagesAdded)
		assert.Equal(i < 2, summary.LimitReached)
	}
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&n))
	assert.Equal(3, n)
	st = testutil.NewTestStore(t)
	writeChatExport(t, root, batchMessages(batchSize+2)...)
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1", Limit: batchSize + 1})
	require.NoError(err)
	assert.EqualValues(batchSize+1, summary.MessagesAdded)
	assert.True(summary.LimitReached)
	assert.Equal(batchSize+1, countMessages(t, st))
}

func TestImportDuplicateMessageIDInChat(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"first"},{"id":1,"type":"message","date_unixtime":"1","text":"again"},{"id":2,"type":"message","date_unixtime":"2","text":"second"}]}`))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, summary.MessagesAdded)
	assert.EqualValues(t, 1, summary.MessagesSkipped)
	var snippet string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_message_id = 'user2:1'`).Scan(&snippet))
	assert.Equal(t, "first", snippet)
}

func TestImportFullExportPreservesMessagesWithoutEditMarkers(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	reader, err := OpenExport(t.Context(), "testdata/full")
	require.NoError(err)
	var chats []*Chat
	require.NoError(reader.Chats(t.Context(), func(c *Chat) error { chats = append(chats, c); return nil }))
	require.NoError(reader.Close())
	chats[0].Messages[0].Edited = "2021-01-18T00:00:00"
	for _, m := range []Message{
		{ID: 105, Type: "message", File: "sticker.webp", MediaType: "sticker", Thumbnail: "thumb.jpg"},
		{ID: 106, Type: "message", File: "(File not included. Change data exporting settings to download.)"},
		{ID: 107, Type: "message", Photo: "missing.jpg"},
		{ID: 108, Type: "unsupported"},
	} {
		m.DateUnixtime = "1610909872"
		m.RawText = jsontext.Value(`""`)
		chats[0].Messages = append(chats[0].Messages, m)
	}
	root := t.TempDir()
	data := struct {
		Owner struct {
			ID    int64  `json:"user_id"`
			First string `json:"first_name"`
			Last  string `json:"last_name"`
		} `json:"personal_information"`
		Chats struct {
			List []*Chat `json:"list"`
		} `json:"chats"`
	}{}
	data.Owner.ID = 7000000000000123456
	data.Owner.First = "Test"
	data.Owner.Last = "Owner"
	data.Chats.List = chats
	encoded, err := json.Marshal(data)
	require.NoError(err)
	testutil.WriteFile(t, root, "result.json", encoded)
	for _, path := range []string{"photos/photo_1@01-01-2020_12-00-00.jpg", "voice_messages/voice_message_1@01-01-2020_12-00-00.ogg", "sticker.webp", "thumb.jpg"} {
		dest := filepath.Join(root, path)
		require.NoError(os.MkdirAll(filepath.Dir(dest), 0700))
		require.NoError(os.WriteFile(dest, []byte(path), 0600))
	}
	opts := ImportOptions{RootDir: root, AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(14, summary.MessagesAdded)
	assert.EqualValues(1, summary.ServiceMessagesSkipped)
	assert.EqualValues(1, summary.UnsupportedEntriesSkipped)
	assert.Equal(4, summary.AttachmentsStored)
	assert.Equal(4, summary.AttachmentsMissing)
	assert.Equal(6, summary.ParticipantsResolved)
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"SELECT count(*) FROM conversations", 4},
		{"SELECT count(*) FROM messages WHERE is_edited = TRUE", 1},
		{"SELECT count(*) FROM messages WHERE is_from_me = TRUE", 1},
		{"SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'", 7},
		{"SELECT count(*) FROM attachments WHERE attachment_role IN ('sticker','thumbnail')", 2},
		{"SELECT count(*) FROM messages WHERE sender_id IS NULL", 4},
		{"SELECT count(*) FROM conversations WHERE message_count > 0", 4},
	} {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), tc.query).Scan(&n))
		assert.Equal(tc.want, n, tc.query)
	}
	var text string
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages WHERE source_message_id = 'user7000000000000555555:102'").Scan(&messageID))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT body_text FROM message_bodies WHERE message_id = ?"), messageID).Scan(&text))
	assert.Equal("see https://example.org/docs and @alice", text)
	// Fully stored rows must survive a re-import even if copying is impossible.
	require.NoError(os.Remove(filepath.Join(root, "sticker.webp")))
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesAdded)
	assert.EqualValues(14, summary.MessagesSkipped)
	assert.Zero(summary.AttachmentsStored)
	chats[0].Messages[0].RawText = jsontext.Value(`"replacement"`)
	chats[0].Messages[0].Edited = ""
	chats[0].Messages[2].Photo = "different.jpg"
	chats[0].Messages = append(chats[0].Messages, Message{ID: 109, Type: "message", DateUnixtime: "1610909872", RawText: jsontext.Value(`"new arrival"`)})
	encoded, err = json.Marshal(data)
	require.NoError(err)
	testutil.WriteFile(t, root, "result.json", encoded)
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages WHERE source_message_id = 'user7000000000000555555:101'").Scan(&messageID))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT body_text FROM message_bodies WHERE message_id = ?"), messageID).Scan(&text))
	assert.Equal("Plain string hello", text)
	var edited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT is_edited FROM messages WHERE id = ?"), messageID).Scan(&edited))
	assert.True(edited)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM attachments WHERE filename = 'different.jpg'").Scan(&n))
	assert.Zero(n)
}

func TestImportUpdatesEditedMessageOnReimport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1"}
	writeChatExport(t, root, `{"id":1,"type":"message","from_id":"user2","from":"Example Sender","date_unixtime":"1610909872","text":"original","forwarded_from":"Example Channel"}`)
	summary, err := Import(ctx, st, opts)
	require.NoError(err)
	require.EqualValues(1, summary.MessagesAdded)
	original, _, err := st.SearchMessagesContext(ctx, "original", 0, 1)
	require.NoError(err)
	require.Len(original, 1)
	label, err := st.EnsureLabel(ctx, summary.SourceID, "keep", "Keep", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(ctx, original[0].ID, []int64{label}))

	// Deliberately change the sender and date to detect overwrites of archived fields.
	const revisedJSON = `{"id":1,"type":"message","from_id":"user1","from":"Example Owner","date_unixtime":"1610909873","text":"revised","edited_unixtime":"1610909932"}`
	writeChatExport(t, root, revisedJSON)
	summary, err = Import(ctx, st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesUpdated)
	assert.Zero(summary.MessagesSkipped)
	assert.Equal(1, countMessages(t, st))

	stored, err := st.StoredMessagesContext(ctx, summary.SourceID, exportRawFormat, []string{"user2:1"})
	require.NoError(err)
	row := stored["user2:1"]
	assert.Equal(original[0].ID, row.ID)
	body, err := st.GetMessageBodyText(ctx, row.ID)
	require.NoError(err)
	assert.Equal("revised", body)
	assert.Equal("revised", row.Snippet.String)
	assert.EqualValues(len("revised"), row.SizeEstimate)
	assert.JSONEq(revisedJSON, string(row.Raw))
	assert.Equal(original[0].ConversationID, row.ConversationID)
	assert.EqualValues(1610909872, row.SentAt.Time.Unix())
	assert.False(row.SourceIsFromMe.Bool)
	var edited, fromMe bool
	var metadata, from, to string
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT m.is_edited, m.is_from_me, m.metadata, f.display_name, pi.identifier_value FROM messages m
		JOIN message_recipients f ON f.message_id = m.id AND f.recipient_type = 'from' AND f.participant_id = m.sender_id
		JOIN message_recipients r ON r.message_id = m.id AND r.recipient_type = 'to'
		JOIN participant_identifiers pi ON pi.participant_id = r.participant_id AND pi.identifier_type = 'telegram'`).
		Scan(&edited, &fromMe, &metadata, &from, &to))
	assert.True(edited)
	assert.False(fromMe)
	assert.JSONEq(`{"forwarded_from":"Example Channel"}`, metadata)
	assert.Equal("Example Sender", from)
	assert.Equal("user1", to)

	revised, total, err := st.SearchMessagesContext(ctx, "revised", 0, 1)
	require.NoError(err)
	assert.EqualValues(1, total)
	require.Len(revised, 1)
	assert.Contains(revised[0].Labels, "Keep")

	before, after := testutil.SearchAroundFTSRebuild(t, st, "Sender", "Owner")
	assert.Equal(map[string][]string{"Sender": {"user2:1"}}, before, "an edit keeps the archived sender")
	assert.Equal(before, after)
}

func writeChatExport(t *testing.T, root string, messages ...string) {
	t.Helper()
	testutil.WriteFile(t, root, resultFile, []byte(`{"id":2,"type":"personal_chat","messages":[`+strings.Join(messages, ",")+`]}`))
}

func TestImportEditOrdering(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: t.TempDir(), Me: "1"}
	for _, tc := range []struct {
		edit, text, want string
		updates          int64
	}{
		{`"edited_unixtime":"20"`, "first", "first", 0},
		{`"edited_unixtime":"30"`, "newer", "newer", 1},
		{`"edited_unixtime":"40"`, "newer", "newer", 1},
		{`"edited_unixtime":"35"`, "older", "newer", 0},
		{`"edited_unixtime":"40"`, "equal", "equal", 1},
		{`"edited":"2021-01-18T00:00:00"`, "unknown", "equal", 0},
	} {
		writeChatExport(t, opts.RootDir, `{"id":1,"type":"message","date_unixtime":"1",`+tc.edit+`,"text":"`+tc.text+`"}`)
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(tc.updates, summary.MessagesUpdated, tc.text)
		var snippet string
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT snippet FROM messages").Scan(&snippet))
		assert.Equal(tc.want, snippet, tc.text)
	}
}

func TestImportEditsFromLegacyCheckpoint(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: t.TempDir(), Me: "1"}
	const unchanged = `{"id":2,"type":"message","date_unixtime":"2","text":"already edited","edited_unixtime":"40"}`
	writeChatExport(t, opts.RootDir, `{"id":1,"type":"message","date_unixtime":"1","text":"original"}`, unchanged)
	first, err := Import(ctx, st, opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, "DELETE FROM message_raw")
	require.NoError(err)
	const edited = `{"id":1,"type":"message","date_unixtime":"1","text":"corrected","edited":"2021-01-18T00:00:00"}`
	testutil.WriteFile(t, opts.RootDir, resultFile, []byte(`{"personal_information":{"user_id":1},"chats":{"list":[
		{"id":2,"type":"personal_chat","messages":[`+edited+`,`+unchanged+`]},
		{"id":3,"type":"personal_chat","messages":[{"id":3,"type":"message","date_unixtime":"3","text":"next chat"}]}
	]}}`))
	reader, err := OpenExport(ctx, opts.RootDir)
	require.NoError(err)
	require.NoError(reader.Close())
	// Version 2 could checkpoint the first chat without applying the edit.
	cursor, err := json.Marshal(telegramCheckpoint{Version: 2, RootDir: opts.RootDir, ExportSHA256: reader.Digest(), NextChat: 1})
	require.NoError(err)
	run, err := st.StartSyncContext(ctx, first.SourceID, syncType)
	require.NoError(err)
	require.NoError(st.PauseSyncWithCheckpoint(ctx, run, &store.Checkpoint{PageToken: string(cursor)}))
	summary, err := Import(ctx, st, opts)
	require.NoError(err)
	assert.False(summary.WasResumed)
	assert.EqualValues(2, summary.MessagesUpdated)
	stored, err := st.StoredMessagesContext(ctx, first.SourceID, exportRawFormat, []string{"user2:1", "user2:2"})
	require.NoError(err)
	assert.JSONEq(edited, string(stored["user2:1"].Raw))
	assert.JSONEq(unchanged, string(stored["user2:2"].Raw))
	summary, err = Import(ctx, st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesUpdated)
	assert.EqualValues(3, summary.MessagesSkipped)
}

func TestImportDuplicateExportEdits(t *testing.T) {
	const (
		original = `{"id":1,"type":"message","date_unixtime":"1","text":"original"}`
		stale    = `{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"35","text":"older"}`
		archived = `{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"40","text":"archived"}`
		newest   = `{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"50","text":"newest"}`
		undated  = `{"id":1,"type":"message","date_unixtime":"1","edited":"2021-01-18T00:00:00","text":"first edit"}`
	)
	for _, tc := range []struct {
		name     string
		existing bool
		messages []string
		want     string
	}{
		{"fresh unmarked first", false, []string{original, stale, newest}, newest},
		{"stale first", true, []string{stale, newest}, newest},
		{"newest first", true, []string{newest, archived, stale}, newest},
		{"no Unix times", false, []string{original, undated, strings.Replace(undated, "first", "second", 1)}, undated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			opts := ImportOptions{RootDir: t.TempDir(), Me: "1"}
			if tc.existing {
				writeChatExport(t, opts.RootDir, archived)
				_, err := Import(ctx, st, opts)
				require.NoError(err)
			}
			writeChatExport(t, opts.RootDir, tc.messages...)
			summary, err := Import(ctx, st, opts)
			require.NoError(err)
			assert.EqualValues(len(tc.messages)-1, summary.MessagesSkipped)
			stored, err := st.StoredMessagesContext(ctx, summary.SourceID, exportRawFormat, []string{"user2:1"})
			require.NoError(err)
			assert.JSONEq(tc.want, string(stored["user2:1"].Raw))
			if tc.existing {
				assert.EqualValues(1, summary.MessagesUpdated)
			} else {
				assert.EqualValues(1, summary.MessagesAdded)
				assert.Zero(summary.MessagesUpdated)
			}
			replay, err := Import(ctx, st, opts)
			require.NoError(err)
			assert.Zero(replay.MessagesUpdated)
			assert.Zero(replay.MessagesAdded)
			assert.EqualValues(len(tc.messages), replay.MessagesSkipped)
		})
	}
}

func TestImportEditsDoNotCountTowardLimit(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: t.TempDir(), Me: "1", Limit: 1}
	writeChatExport(t, opts.RootDir, `{"id":1,"type":"message","date_unixtime":"1","text":"original"}`)
	_, err := Import(ctx, st, opts)
	require.NoError(err)
	writeChatExport(t, opts.RootDir,
		`{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"3","text":"corrected"}`,
		`{"id":2,"type":"message","date_unixtime":"2","text":"second"}`,
		`{"id":3,"type":"message","date_unixtime":"3","text":"third"}`)
	summary, err := Import(ctx, st, opts)
	require.NoError(err)
	assert.True(summary.LimitReached)
	assert.EqualValues(1, summary.MessagesUpdated)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Zero(summary.MessagesSkipped)
	var processed, added int64
	require.NoError(st.DB().QueryRowContext(ctx, "SELECT messages_processed, messages_added FROM sync_runs WHERE status = 'paused'").Scan(&processed, &added))
	assert.EqualValues(2, processed)
	assert.EqualValues(1, added)
	summary, err = Import(ctx, st, opts)
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.Zero(summary.MessagesUpdated)
	assert.EqualValues(1, summary.MessagesAdded)
	var snippet string
	require.NoError(st.DB().QueryRowContext(ctx, "SELECT snippet FROM messages WHERE source_message_id = 'user2:1'").Scan(&snippet))
	assert.Equal("corrected", snippet)
}

func TestImportLiveWriterSkipsEdits(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	live, err := st.GetOrCreateSourceContext(ctx, "telegram_sync", "user1")
	require.NoError(err)
	writer, err := NewWriter(ctx, st, live.ID, "user1", "")
	require.NoError(err)
	chat := &Chat{ID: 2, Type: "personal_chat", Messages: []Message{{
		ID: 1, Type: "message", Text: "live", EditedUnixtime: "2", RawFormat: "telegram_tl_layer_1", RawPayload: []byte("live"),
	}}}
	_, err = writer.WriteChat(ctx, chat, 0)
	require.NoError(err)
	chat.Messages[0].Text = "changed"
	chat.Messages[0].RawPayload = []byte("changed")
	_, err = writer.WriteChat(ctx, chat, 0)
	require.NoError(err)
	assert.Zero(writer.Summary.MessagesUpdated)
	assert.EqualValues(1, writer.Summary.MessagesSkipped)
	var snippet string
	require.NoError(st.DB().QueryRowContext(ctx, "SELECT snippet FROM messages").Scan(&snippet))
	assert.Equal("live", snippet)
}

func TestImportFillsMissingMediaSlots(t *testing.T) {
	for _, initial := range []string{"(File not included. Change data exporting settings to download.)", "old-name.jpg"} {
		t.Run(initial, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			data := `{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","from_id":"user2","text":"original","photo":"` + initial + `"}]}`
			testutil.WriteFile(t, root, "result.json", []byte(data))
			opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: t.TempDir()}
			summary, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(1, summary.AttachmentsMissing)
			require.NoError(os.WriteFile(filepath.Join(root, "new-name.jpg"), []byte("photo bytes"), 0600))
			data = strings.Replace(data, initial, "new-name.jpg", 1)
			data = strings.Replace(data, `"text":"original"`, `"text":"changed","edited":"2021-01-18T00:00:00","from_id":"user3"`, 1)
			// Keep from_id unique in the JSON object.
			data = strings.Replace(data, `"from_id":"user2",`, "", 1)
			testutil.WriteFile(t, root, "result.json", []byte(data))
			summary, err = Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Zero(summary.MessagesAdded)
			assert.EqualValues(1, summary.MessagesUpdated)
			assert.Equal(1, summary.AttachmentsStored)
			var n int
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM attachments").Scan(&n))
			assert.Equal(1, n)
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT attachment_count FROM messages").Scan(&n))
			assert.Equal(1, n)
			var sender string
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT pi.identifier_value FROM participant_identifiers pi JOIN messages m ON m.sender_id = pi.participant_id WHERE pi.identifier_type = 'telegram'").Scan(&sender))
			assert.Equal("user2", sender)
			var path string
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT storage_path FROM attachments").Scan(&path))
			bytes, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
			require.NoError(err)
			assert.Equal("photo bytes", string(bytes))
			require.NoError(os.Remove(filepath.Join(root, "new-name.jpg")))
			summary, err = Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Zero(summary.AttachmentsStored)
		})
	}
}

func TestImportStaleEditCannotFillMissingPhoto(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: t.TempDir(), Me: "1", AttachmentsDir: t.TempDir()}
	const current = `{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"40","photo":"current.jpg","text":"current"}`
	const stale = `{"id":1,"type":"message","date_unixtime":"1","edited_unixtime":"30","photo":"old.jpg","text":"old"}`
	writeChatExport(t, opts.RootDir, current)
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.Equal(1, summary.AttachmentsMissing)

	testutil.WriteFile(t, opts.RootDir, "old.jpg", []byte("obsolete"))
	writeChatExport(t, opts.RootDir, stale)
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesSkipped)
	assert.Zero(summary.AttachmentsStored)

	// Replaying the same edit can still repair the missing photo.
	testutil.WriteFile(t, opts.RootDir, "current.jpg", []byte("correct"))
	writeChatExport(t, opts.RootDir, stale, current)
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesUpdated)
	assert.Equal(1, summary.AttachmentsStored)
	var path string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT storage_path FROM attachments").Scan(&path))
	data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
	require.NoError(err)
	assert.Equal("correct", string(data))
}

func TestImportMediaFailureIsRetryable(t *testing.T) {
	for _, kind := range []string{"directory", "symlink", "linked folder", "storage", "escape", "absolute"} {
		t.Run(kind, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			media := filepath.Join(root, "photo.jpg")
			path := "photo.jpg"
			opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: filepath.Join(t.TempDir(), "attachments")}
			switch kind {
			case "directory":
				require.NoError(os.Mkdir(media, 0700))
			case "symlink":
				target := filepath.Join(t.TempDir(), "photo.jpg")
				require.NoError(os.WriteFile(target, []byte("photo"), 0600))
				require.NoError(os.Symlink(target, media))
			case "linked folder":
				outside := t.TempDir()
				require.NoError(os.WriteFile(filepath.Join(outside, "photo.jpg"), []byte("photo"), 0600))
				require.NoError(os.Symlink(outside, filepath.Join(root, "files")))
				path, media = "files/photo.jpg", filepath.Join(root, "files", "photo.jpg")
			case "storage":
				require.NoError(os.WriteFile(media, []byte("photo"), 0600))
				require.NoError(os.WriteFile(opts.AttachmentsDir, []byte("blocked"), 0600))
			case "escape":
				path = "../outside.jpg"
			case "absolute":
				path = media
			}
			encodedPath, err := json.Marshal(path)
			require.NoError(err)
			testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"","photo":`+string(encodedPath)+`}]}`))
			var warnings bytes.Buffer
			opts.Logger = slog.New(slog.NewTextHandler(&warnings, nil))
			summary, err := Import(t.Context(), st, opts)
			if kind == "escape" || kind == "absolute" {
				assert.Contains(warnings.String(), "level=WARN")
				assert.Contains(warnings.String(), "media path must be local to the export")
				var missing int
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM attachments WHERE source_part_key = 'photo' AND (content_hash IS NULL OR content_hash = '')").Scan(&missing))
				assert.Equal(1, missing)
			}
			if reason := map[string]string{
				"directory": "not a regular file", "symlink": "path escapes from parent", "linked folder": "path escapes from parent",
			}[kind]; reason != "" {
				assert.Contains(warnings.String(), "level=WARN")
				assert.Contains(warnings.String(), media)
				assert.Contains(warnings.String(), reason)
			}
			sourceMissing := kind != "storage"
			if sourceMissing {
				require.NoError(err)
				assert.EqualValues(1, summary.MessagesAdded)
				assert.Equal(1, summary.AttachmentsMissing)
			} else {
				require.Error(err)
				var n int
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&n))
				assert.Zero(n)
			}
			if kind == "escape" || kind == "absolute" {
				testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"","photo":"photo.jpg"}]}`))
				require.NoError(os.WriteFile(media, []byte("photo"), 0600))
			} else if sourceMissing {
				if kind == "linked folder" {
					require.NoError(os.Remove(filepath.Dir(media)))
					require.NoError(os.Mkdir(filepath.Dir(media), 0700))
				} else {
					require.NoError(os.Remove(media))
				}
				require.NoError(os.WriteFile(media, []byte("photo"), 0600))
			} else {
				require.NoError(os.Remove(opts.AttachmentsDir))
			}
			summary, err = Import(t.Context(), st, opts)
			require.NoError(err)
			if sourceMissing {
				assert.Zero(summary.MessagesAdded)
			} else {
				assert.EqualValues(1, summary.MessagesAdded)
			}
			assert.Equal(1, summary.AttachmentsStored)
		})
	}
}

func setFutureCheckpoint(t *testing.T, st *store.Store) {
	t.Helper()
	cursor, err := json.Marshal(telegramCheckpoint{Version: checkpointVersion + 1})
	require.NoError(t, err)
	result, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_before = ? WHERE status = 'paused'`), string(cursor))
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

func TestImportFutureCheckpointRefused(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":""},{"id":2,"type":"message","date_unixtime":"1","text":""}]}`))
	opts := ImportOptions{RootDir: root, Me: "1", Limit: 1}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	setFutureCheckpoint(t, st)
	_, err = Import(t.Context(), st, opts)
	require.ErrorContains(err, "--no-resume")
	opts.NoResume = true
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
}

func TestImportCompletionErrorsReported(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"hello"}]}`))
	// Refuse only sync finalization, after the message transaction succeeds.
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_sync_completion() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'completion unavailable'; END $$`)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_sync_completion BEFORE UPDATE OF status ON sync_runs FOR EACH ROW WHEN (NEW.status = 'completed') EXECUTE FUNCTION fail_sync_completion()`)
		require.NoError(err)
	} else {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_sync_completion BEFORE UPDATE OF status ON sync_runs WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'completion unavailable'); END`)
		require.NoError(err)
	}
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.ErrorContains(err, "completion unavailable")
	assert.EqualValues(1, summary.MessagesAdded)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&n))
	assert.Equal(1, n)
}

func TestImportUnsupportedAndEmptyText(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"before"},{"id":2,"type":"message","date_unixtime":"1","rich_message":{"blocks":[]}},{"type":"future_record"},{"id":3,"type":"message","date_unixtime":"1"}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"after"}]}]}}`))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(err)
	assert.EqualValues(3, summary.MessagesAdded)
	assert.EqualValues(2, summary.UnsupportedEntriesSkipped)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE source_message_id = 'user2:3' AND snippet IS NULL").Scan(&n))
	assert.Equal(1, n)
}

func TestImportContactVCard(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"","contact_vcard":"contact.vcard"}]}`))
	const vcard = "BEGIN:VCARD\nVERSION:3.0\nFN:Example Contact\nEND:VCARD\n"
	require.NoError(os.WriteFile(filepath.Join(root, "contact.vcard"), []byte(vcard), 0600))
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
	var path string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT storage_path FROM attachments WHERE source_part_key = 'contact_vcard'").Scan(&path))
	data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
	require.NoError(err)
	assert.Equal(vcard, string(data))
}

func TestImportUnsupportedStructuredEntries(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"","poll":{"question":"Lunch?"}},{"id":2,"type":"message","date_unixtime":"1","text":"","location_information":{"latitude":0,"longitude":0}},{"id":3,"type":"message","date_unixtime":"1","text":"","contact_information":{"first_name":"Example","phone_number":""}},{"id":4,"type":"message","date_unixtime":"1","text":"forwarded text","forwarded_from":"Example Channel"},{"id":5,"type":"message","date_unixtime":"1","text":"caption","poll":{"question":"Lunch?"}},{"id":6,"type":"message","date_unixtime":"1","text":"","contact_information":{"first_name":"Example"},"contact_vcard":"contact.vcard"}]}`))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(err)
	assert.EqualValues(3, summary.UnsupportedEntriesSkipped)
	assert.EqualValues(3, summary.MessagesAdded)
	rows, err := st.DB().QueryContext(t.Context(), "SELECT source_message_id FROM messages ORDER BY source_message_id")
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var keys []string
	for rows.Next() {
		var key string
		require.NoError(rows.Scan(&key))
		keys = append(keys, key)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"user2:4", "user2:5", "user2:6"}, keys)
	var metadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT metadata FROM messages WHERE source_message_id = 'user2:4'").Scan(&metadata))
	assert.JSONEq(`{"forwarded_from":"Example Channel"}`, metadata)
}

func TestImportParticipantNameBackfill(t *testing.T) {
	for _, sender := range []string{"user1", "user3"} {
		t.Run(sender, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","from_id":"`+sender+`","text":"first"},{"id":2,"type":"message","date_unixtime":"2","from_id":"`+sender+`","from":"Example Sender","text":"second"}]}`))
			_, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
			require.NoError(err)
			var name string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT p.display_name FROM participants p JOIN participant_identifiers pi ON pi.participant_id = p.id WHERE pi.identifier_type = 'telegram' AND pi.identifier_value = ?"), sender).Scan(&name))
			assert.Equal("Example Sender", name)
			before, after := testutil.SearchAroundFTSRebuild(t, st, "Sender")
			assert.Equal([]string{"user2:1", "user2:2"}, before["Sender"], "the export names the sender only once")
			assert.Equal(before, after)
		})
	}
}

func TestImportSearchMatchesRebuiltIndex(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.EnsureParticipantByIdentifierContext(t.Context(), "telegram", "user3", "Senderneedle")
	require.NoError(err)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"name":"Chatneedle","type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","from_id":"user3","from":"Senderneedle","text":"Bodyneedle"}]}`))
	_, err = Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(err)
	for _, rebuilt := range []bool{false, true} {
		if rebuilt {
			_, err = st.RebuildFTS(nil)
			require.NoError(err)
		}
		for _, tc := range []struct {
			term string
			want int64
		}{{"Chatneedle", 0}, {"Senderneedle", 1}, {"Bodyneedle", 1}} {
			_, total, err := st.SearchMessages(tc.term, 0, 100)
			require.NoError(err)
			assert.Equal(tc.want, total, "term %s, rebuilt %t", tc.term, rebuilt)
		}
	}
}

func TestImportIgnoresOtherSyncTypeCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"first"},{"id":2,"type":"message","date_unixtime":"1","text":"second"}]}`))
	opts := ImportOptions{RootDir: root, Me: "1", Limit: 1}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	foreignSync, err := st.StartSyncContext(t.Context(), summary.SourceID, "sync-telegram")
	require.NoError(err)
	require.NoError(st.PauseSyncWithCheckpoint(t.Context(), foreignSync, &store.Checkpoint{PageToken: `{"version":999}`}))
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.EqualValues(1, summary.MessagesAdded)
}

func TestImportLinksPreviouslyArchivedSenders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: "testdata/full", AttachmentsDir: t.TempDir()}
	first, err := Import(t.Context(), st, opts)
	require.NoError(err)
	// An export imported before identity linking has participants and messages only.
	_, err = st.DB().ExecContext(t.Context(), "DELETE FROM participant_contact_observations")
	require.NoError(err)
	bridge, err := st.EnsureParticipantByIdentifier("beeper", "bridge-user", "Bob Sample")
	require.NoError(err)
	recordBridgeTelegramIdentity(t, st, bridge, "provider:8:telegram:7:service:0::19:7000000000000666666")

	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesAdded)
	assert.Equal(first.MessagesAdded, summary.MessagesSkipped)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT count(*) FROM participant_contact_observations WHERE source_id = ?"), first.SourceID).Scan(&count))
	assert.Equal(4, count, "every export user's identity is recorded again")
	participant, err := st.EnsureParticipantByIdentifier("telegram", "user7000000000000666666", "Bob Sample")
	require.NoError(err)
	members, err := st.ClusterMembers(participant)
	require.NoError(err)
	assert.ElementsMatch([]int64{participant, bridge}, members)
}

func TestImportLinksArchivedPeerWithoutMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"name":"Alice Example","type":"personal_chat","messages":[{"id":1,"type":"message","from_id":"user1","date_unixtime":"1610909872","text":"hello"}]}]}}`))
	opts := ImportOptions{RootDir: root}
	first, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(1, first.MessagesAdded)
	// Older imports archived the peer as a recipient without identity observations.
	_, err = st.DB().ExecContext(t.Context(), "DELETE FROM participant_contact_observations")
	require.NoError(err)
	peer, err := st.EnsureParticipantByIdentifier("telegram", "user2", "Alice Example")
	require.NoError(err)
	bridge, err := st.EnsureParticipantByIdentifier("beeper", "bridge-user", "Alice Example")
	require.NoError(err)
	recordBridgeTelegramIdentity(t, st, bridge, "provider:8:telegram:7:service:0::1:2")

	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesSkipped)
	members, err := st.ClusterMembers(peer)
	require.NoError(err)
	assert.ElementsMatch([]int64{peer, bridge}, members)
}

func TestImportIdentityFailureIsRetryable(t *testing.T) {
	for _, table := range []string{"participant_contact_observations", "participant_links"} {
		t.Run(table, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			ctx := t.Context()
			bridge, err := st.EnsureParticipantByIdentifier("beeper", "bridge-user", "Alice Example")
			require.NoError(err)
			participant, err := st.EnsureParticipantByIdentifier("telegram", "user2", "Alice Example")
			require.NoError(err)
			recordBridgeTelegramIdentity(t, st, bridge, "provider:8:telegram:7:service:0::1:2")
			// Fail only this sender's identity so the import reaches its message.
			condition := "NEW.participant_id = " + strconv.FormatInt(participant, 10)
			if table == "participant_links" {
				condition = "TRUE"
			}
			if st.IsPostgreSQL() {
				_, err = st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_telegram_identity() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'forced identity failure'; END $$`)
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_telegram_identity BEFORE INSERT ON `+table+`
					FOR EACH ROW WHEN (`+condition+`) EXECUTE FUNCTION fail_telegram_identity()`)
			} else {
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_telegram_identity BEFORE INSERT ON `+table+`
					WHEN `+condition+` BEGIN SELECT RAISE(ABORT, 'forced identity failure'); END`)
			}
			require.NoError(err)
			root := t.TempDir()
			testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","from_id":"user2","date_unixtime":"1610909872","text":"hello"}]}]}}`))
			summary, err := Import(ctx, st, ImportOptions{RootDir: root})
			require.ErrorContains(err, "forced identity failure")
			assert.Zero(summary.MessagesAdded)
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&count))
			assert.Zero(count)
			members, err := st.ClusterMembers(participant)
			require.NoError(err)
			assert.NotContains(members, bridge)

			drop := "DROP TRIGGER fail_telegram_identity"
			if st.IsPostgreSQL() {
				drop += " ON " + table
			}
			_, err = st.DB().ExecContext(t.Context(), drop)
			require.NoError(err)
			summary, err = Import(ctx, st, ImportOptions{RootDir: root})
			require.NoError(err)
			assert.EqualValues(1, summary.MessagesAdded)
			members, err = st.ClusterMembers(participant)
			require.NoError(err)
			assert.ElementsMatch([]int64{participant, bridge}, members)
		})
	}
}

func batchMessages(size int) []string {
	msgs := make([]string, size)
	for i := range msgs {
		msgs[i] = `{"id":` + strconv.Itoa(i+1) + `,"type":"message","date_unixtime":"1","text":"message"}`
	}
	return msgs
}

func countMessages(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&n))
	return n
}

func TestImportFailedBatchRetriesChat(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := ImportOptions{RootDir: t.TempDir(), Me: "1"}
	msgs := batchMessages(60)
	writeChatExport(t, opts.RootDir, msgs[50])
	_, err := Import(t.Context(), st, opts)
	require.NoError(t, err)
	// The edit is in the batch that rolls back, after 50 committed inserts.
	msgs[50] = `{"id":51,"type":"message","date_unixtime":"1","text":"revised","edited_unixtime":"2"}`
	msgs[54] = `{"id":55,"type":"message","date_unixtime":"1","text":"fail-me"}`
	writeChatExport(t, opts.RootDir, msgs...)
	if st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_batch_import() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'forced failure'; END $$`)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_batch_import BEFORE INSERT ON messages
			FOR EACH ROW WHEN (NEW.snippet = 'fail-me') EXECUTE FUNCTION fail_batch_import()`)
	} else {
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_batch_import BEFORE INSERT ON messages
			WHEN NEW.snippet = 'fail-me' BEGIN SELECT RAISE(ABORT, 'forced failure'); END`)
	}
	require.NoError(t, err)
	failed, err := Import(t.Context(), st, opts)
	require.ErrorContains(t, err, "forced failure")
	assert.Zero(t, failed.MessagesUpdated)
	assert.Equal(t, 51, countMessages(t, st))
	drop := "DROP TRIGGER fail_batch_import"
	if st.IsPostgreSQL() {
		drop += " ON messages"
	}
	_, err = st.DB().ExecContext(t.Context(), drop)
	require.NoError(t, err)
	summary, err := Import(t.Context(), st, opts)
	require.NoError(t, err)
	assert.True(t, summary.WasResumed)
	assert.EqualValues(t, 9, summary.MessagesAdded)
	assert.EqualValues(t, 1, summary.MessagesUpdated)
	assert.EqualValues(t, 50, summary.MessagesSkipped)
	assert.Equal(t, 60, countMessages(t, st))
}

func TestImportNoResumeLimitPauses(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1","text":"first"}]},{"id":3,"type":"personal_chat","messages":[{"id":2,"type":"message","date_unixtime":"2","text":"second"}]},{"id":4,"type":"personal_chat","messages":[{"id":3,"type":"message","date_unixtime":"3","text":"third"}]}]}}`))
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1", Limit: 1})
	require.NoError(err)
	setFutureCheckpoint(t, st)
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1", Limit: 1, NoResume: true})
	require.NoError(err)
	require.True(summary.LimitReached)
	var status, cursor string
	var processed, added int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, COALESCE(cursor_before, ''), messages_processed, messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &cursor, &processed, &added))
	assert.Equal("paused", status)
	assert.NotEmpty(cursor)
	assert.EqualValues(2, processed)
	assert.EqualValues(1, added)
	summary, err = Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1", Limit: 1})
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.Equal(1, summary.ChatsProcessed)
}

func TestImportFreshCancellationReplacesCheckpoint(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","text":"first","date_unixtime":"1"}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","text":"second","date_unixtime":"1"}]}]}}`))
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root, Limit: 1})
	require.NoError(err)
	setFutureCheckpoint(t, st)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = Import(ctx, st, ImportOptions{RootDir: root, NoResume: true, Logger: slog.New(slog.NewTextHandler(cancelWriter{cancel}, nil))})
	require.ErrorIs(err, context.Canceled)
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Equal(1, summary.ChatsProcessed)
}

func TestImportMarksBotChatMessagesAutomatedForTopicRanking(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{
		"personal_information": {"user_id": 1},
		"chats": {
			"list": [
				{
					"id": 2,
					"type": "personal_chat",
					"name": "Alice Human",
					"messages": [
						{"id": 10, "type": "message", "date_unixtime": "1700000000", "from": "Alice Human", "from_id": "user2", "text": "kubernetes ingress notes"}
					]
				},
				{
					"id": 99,
					"type": "bot_chat",
					"name": "Deploy Bot",
					"messages": [
						{"id": 20, "type": "message", "date_unixtime": "1700000010", "from": "Owner", "from_id": "user1", "text": "/status kubernetes"},
						{"id": 21, "type": "message", "date_unixtime": "1700000020", "from": "Deploy Bot", "from_id": "user99", "text": "kubernetes deploy complete"}
					]
				},
				{
					"id": 500,
					"type": "private_group",
					"name": "Infra Group",
					"messages": [
						{"id": 30, "type": "message", "date_unixtime": "1700000030", "from": "Deploy Bot", "from_id": "user99", "text": "kubernetes alert in group"},
						{"id": 31, "type": "message", "date_unixtime": "1700000040", "from": "Alice Human", "from_id": "user2", "text": "kubernetes group note"}
					]
				}
			]
		}
	}`))

	_, err := Import(ctx, st, ImportOptions{RootDir: root})
	require.NoError(err)

	var humanMsgID, ownerBotChatMsgID, botMsgID, botGroupMsgID, humanGroupMsgID int64
	var humanMeta, ownerBotChatMeta, botMeta, botGroupMeta string
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id, COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE source_message_id = 'user2:10'`).Scan(&humanMsgID, &humanMeta))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id, COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE source_message_id = 'user99:20'`).Scan(&ownerBotChatMsgID, &ownerBotChatMeta))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id, COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE source_message_id = 'user99:21'`).Scan(&botMsgID, &botMeta))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id, COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE source_message_id = 'chat500:30'`).Scan(&botGroupMsgID, &botGroupMeta))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'chat500:31'`).Scan(&humanGroupMsgID))
	assert.JSONEq(`{}`, humanMeta)
	assert.JSONEq(`{}`, ownerBotChatMeta)
	assert.JSONEq(`{"automated":true}`, botMeta)
	assert.JSONEq(`{}`, botGroupMeta)

	// Existing telegram participant identities stay unchanged.
	var botPID, humanPID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'telegram' AND identifier_value = 'user99'`).Scan(&botPID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'telegram' AND identifier_value = 'user2'`).Scan(&humanPID))

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	authors, err := st.TopicAuthorsContext(ctx, []int64{humanMsgID, ownerBotChatMsgID, botMsgID, botGroupMsgID, humanGroupMsgID}, owner)
	require.NoError(err)
	assert.True(authors[humanMsgID].Counts)
	assert.True(authors[humanGroupMsgID].Counts)
	assert.False(authors[ownerBotChatMsgID].Counts)
	assert.False(authors[botMsgID].Counts)
	assert.False(authors[botGroupMsgID].Counts, "bot group messages must be excluded via sender-wide automation")

	// Declared ask_me_about values also exclude the bot person while keeping the human person.
	humanPerson, _, err := st.CreatePersonFromParticipantContext(ctx, humanPID)
	require.NoError(err)
	botPerson, _, err := st.CreatePersonFromParticipantContext(ctx, botPID)
	require.NoError(err)
	topic := "kubernetes"
	for _, personID := range []int64{humanPerson.ID, botPerson.ID} {
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugAskMeAbout,
			Value: store.AttributeValue{Type: store.AttributeValueText, Text: &topic}, Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}
	values, truncated, err := st.AskMeAboutValuesContext(ctx, owner, nil)
	require.NoError(err)
	assert.False(truncated)
	require.Len(values, 1)
	assert.Equal(humanPerson.ID, values[0].PersonID)
}

func TestImportNoResumeBackfillsBotChatAutomationMetadata(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{
		"personal_information": {"user_id": 1},
		"chats": {
			"list": [
				{
					"id": 2,
					"type": "personal_chat",
					"name": "Alice Human",
					"messages": [
						{"id": 10, "type": "message", "date_unixtime": "1700000000", "from": "Alice Human", "from_id": "user2", "text": "kubernetes ingress notes"}
					]
				},
				{
					"id": 99,
					"type": "bot_chat",
					"name": "Deploy Bot",
					"messages": [
						{"id": 20, "type": "message", "date_unixtime": "1700000010", "from": "Owner", "from_id": "user1", "text": "/status kubernetes"},
						{"id": 21, "type": "message", "date_unixtime": "1700000020", "from": "Deploy Bot", "from_id": "user99", "forwarded_from": "Legacy Channel", "text": "kubernetes deploy complete"}
					]
				}
			]
		}
	}`))

	_, err := Import(ctx, st, ImportOptions{RootDir: root})
	require.NoError(err)

	var humanMsgID, botMsgID, ownerBotChatMsgID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'user2:10'`).Scan(&humanMsgID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'user99:20'`).Scan(&ownerBotChatMsgID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'user99:21'`).Scan(&botMsgID))

	// Simulate an older archive imported before automated metadata was written,
	// preserving its existing forwarded_from metadata and body.
	require.NoError(st.SetMessageMetadataContext(ctx, botMsgID, sql.NullString{String: `{"forwarded_from":"Legacy Channel"}`, Valid: true}))

	var botPID, humanPID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'telegram' AND identifier_value = 'user99'`).Scan(&botPID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'telegram' AND identifier_value = 'user2'`).Scan(&humanPID))
	humanPerson, _, err := st.CreatePersonFromParticipantContext(ctx, humanPID)
	require.NoError(err)
	botPerson, _, err := st.CreatePersonFromParticipantContext(ctx, botPID)
	require.NoError(err)
	topic := "kubernetes"
	for _, personID := range []int64{humanPerson.ID, botPerson.ID} {
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugAskMeAbout,
			Value: store.AttributeValue{Type: store.AttributeValueText, Text: &topic}, Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	beforeAuthors, err := st.TopicAuthorsContext(ctx, []int64{botMsgID}, owner)
	require.NoError(err)
	require.True(beforeAuthors[botMsgID].Counts, "precondition: unmarked legacy bot message is not yet filtered")

	summary, err := Import(ctx, st, ImportOptions{RootDir: root, NoResume: true})
	require.NoError(err)
	assert.EqualValues(0, summary.MessagesAdded)
	assert.EqualValues(3, summary.MessagesSkipped)

	var botMeta, ownerMeta, humanMeta string
	metaQuery := st.Rebind(`SELECT COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE id = ?`)
	require.NoError(st.DB().QueryRowContext(ctx, metaQuery, botMsgID).Scan(&botMeta))
	require.NoError(st.DB().QueryRowContext(ctx, metaQuery, ownerBotChatMsgID).Scan(&ownerMeta))
	require.NoError(st.DB().QueryRowContext(ctx, metaQuery, humanMsgID).Scan(&humanMeta))
	assert.JSONEq(`{"forwarded_from":"Legacy Channel","automated":true}`, botMeta)
	assert.JSONEq(`{}`, ownerMeta)
	assert.JSONEq(`{}`, humanMeta)

	body, err := st.GetMessageBodyText(ctx, botMsgID)
	require.NoError(err)
	assert.Equal("kubernetes deploy complete", body)

	var botPIDAfter int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'telegram' AND identifier_value = 'user99'`).Scan(&botPIDAfter))
	assert.Equal(botPID, botPIDAfter)

	afterAuthors, err := st.TopicAuthorsContext(ctx, []int64{humanMsgID, ownerBotChatMsgID, botMsgID}, owner)
	require.NoError(err)
	assert.True(afterAuthors[humanMsgID].Counts)
	assert.False(afterAuthors[ownerBotChatMsgID].Counts)
	assert.False(afterAuthors[botMsgID].Counts)

	values, truncated, err := st.AskMeAboutValuesContext(ctx, owner, nil)
	require.NoError(err)
	assert.False(truncated)
	require.Len(values, 1)
	assert.Equal(humanPerson.ID, values[0].PersonID)
}

// recordBridgeTelegramIdentity records a Beeper bridge user's Telegram ID from
// a Full room. Chat evidence supports matches only from Full rooms.
func recordBridgeTelegramIdentity(t *testing.T, st *store.Store, bridge int64, key string) {
	t.Helper()
	source, err := st.GetOrCreateSource("beeper", "telegram")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "bridge-room", "Bridge")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source.ID, "bridge-room", conversationpolicy.Full))
	_, err = st.RecordContactObservationContext(t.Context(), bridge, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressProviderIdentity, ServiceSlug: new("telegram"),
		ProviderUserID: &key, OriginalValue: key, SourceID: &source.ID, ConversationID: &room,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
}

func TestImportOmittedFileKeepsSuppliedFilename(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	writeChatExport(t, root,
		`{"id":1,"type":"message","date_unixtime":"1610909872","text":"draft","file":"files/Lease-draft.pdf","file_name":"Lease-draft.pdf","media_type":"document"}`,
		`{"id":2,"type":"message","date_unixtime":"1610909873","text":"signed","file":"(File exceeds maximum size. Change data exporting settings to download.)","file_name":"Lease-signed.pdf","media_type":"document"}`,
	)
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: t.TempDir()}
	for range 2 {
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(summary.AttachmentsStored)
	}
	rows, err := st.DB().QueryContext(t.Context(), "SELECT filename FROM attachments ORDER BY filename")
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"Lease-draft.pdf", "Lease-signed.pdf"}, names)
	found, _, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("filename:Lease-signed.pdf"), 0, 10)
	require.NoError(err)
	require.Len(found, 1)
	assert.Equal("signed", found[0].Snippet)
	found, _, err = st.SearchMessagesQueryContext(t.Context(), search.Parse("filename:Lease"), 0, 10)
	require.NoError(err)
	assert.Len(found, 2)
}

func TestImportUnnamedForward(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	writeChatExport(t, root,
		`{"id":1,"type":"message","date_unixtime":"1","text":"Question?","forwarded_from":null,"forwarded_from_id":"channel42"}`,
		`{"id":2,"type":"message","date_unixtime":"2","text":"Question?","forwarded_from":"","forwarded_from_id":"user3"}`)
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(t, err)
	for id, want := range map[string]string{"user2:1": `{"forwarded_from":"channel42"}`, "user2:2": `{"forwarded_from":"user3"}`} {
		var metadata string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT metadata FROM messages WHERE source_message_id = ?"), id).Scan(&metadata))
		assert.JSONEq(t, want, metadata)
	}
}

func TestImportEditIntroducesNewMediaSlot(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: attDir}

	// Step 1: Import text-only message 17.
	writeChatExport(t, root,
		`{"id":17,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","text":"Budget to follow"}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(1, s.MessagesAdded)

	// Step 2: Re-import edited message 17 with newly attached budget.txt.
	require.NoError(os.MkdirAll(filepath.Join(root, "files"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "budget.txt"), []byte("Q4 budget figures"), 0600))
	writeChatExport(t, root,
		`{"id":17,"type":"message","date_unixtime":"1700000100","edited":"2023-11-14T22:18:20","edited_unixtime":"1700000300","from":"Alice","from_id":"user2","file":"files/budget.txt","file_name":"budget.txt","mime_type":"text/plain","text":"Budget attached"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)

	var hasAtt bool
	var attCount int
	var storagePath, contentHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.has_attachments, m.attachment_count, a.storage_path, a.content_hash
		FROM messages m JOIN attachments a ON a.message_id = m.id
		WHERE m.source_message_id = 'user2:17'`).Scan(&hasAtt, &attCount, &storagePath, &contentHash))
	assert.True(hasAtt)
	assert.Equal(1, attCount)
	assert.NotEmpty(contentHash)
	gotBytes, err := os.ReadFile(filepath.Join(attDir, storagePath))
	require.NoError(err)
	assert.Equal("Q4 budget figures", string(gotBytes))

	// Step 3: Later edit referencing a different file preserves already-archived bytes.
	require.NoError(os.WriteFile(filepath.Join(root, "files", "budget_v2.txt"), []byte("replaced bytes"), 0600))
	writeChatExport(t, root,
		`{"id":17,"type":"message","date_unixtime":"1700000100","edited":"2023-11-14T22:20:00","edited_unixtime":"1700000400","from":"Alice","from_id":"user2","file":"files/budget_v2.txt","file_name":"budget_v2.txt","mime_type":"text/plain","text":"Budget revised"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.AttachmentsStored)
	var afterHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT content_hash FROM attachments`).Scan(&afterHash))
	assert.Equal(contentHash, afterHash)
}

func TestImportUneditedReplayDoesNotFillEditedMissingSlot(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: attDir}

	// Step 1: Import edited message with missing north.txt.
	writeChatExport(t, root,
		`{"id":18,"type":"message","date_unixtime":"1700000100","edited":"2023-11-14T22:18:20","edited_unixtime":"1700000300","from":"Alice","from_id":"user2","file":"files/north.txt","file_name":"north.txt","mime_type":"text/plain","text":"Use Northgate"}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(1, s.MessagesAdded)
	require.Equal(1, s.AttachmentsMissing)

	// Step 2: Load unedited original export containing south.txt.
	require.NoError(os.MkdirAll(filepath.Join(root, "files"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "south.txt"), []byte("Use Southgate"), 0600))
	writeChatExport(t, root,
		`{"id":18,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","file":"files/south.txt","file_name":"south.txt","mime_type":"text/plain","text":"Use Southgate"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.AttachmentsStored, "unedited export must not fill missing slot of an archived edit")

	// Step 3: Load complete corrected export with north.txt present.
	require.NoError(os.WriteFile(filepath.Join(root, "files", "north.txt"), []byte("Use Northgate"), 0600))
	writeChatExport(t, root,
		`{"id":18,"type":"message","date_unixtime":"1700000100","edited":"2023-11-14T22:18:20","edited_unixtime":"1700000300","from":"Alice","from_id":"user2","file":"files/north.txt","file_name":"north.txt","mime_type":"text/plain","text":"Use Northgate"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)

	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&storagePath))
	gotBytes, err := os.ReadFile(filepath.Join(attDir, storagePath))
	require.NoError(err)
	assert.Equal("Use Northgate", string(gotBytes))
}

func TestImportDesktopReactions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1"}

	// Message 2 was sent before a spring DST transition (2024-03-09T23:00:00
	// UTC-6, unix 1710046800) with:
	// - Alice reacting across DST using Telegram Desktop's naive local "date"
	//   (no offset or date_unixtime -> stored as NULL / zero time rather than
	//   shifting by 1h using the message's pre-DST offset),
	// - Bob supplying date_unixtime (exact UTC),
	// - Carol supplying an offset-qualified RFC3339 date (exact UTC).
	writeChatExport(t, root,
		`{"id":1,"type":"message","date":"2024-03-09T22:55:00","date_unixtime":"1710046500","from":"Alice","from_id":"user2","text":"Hello"}`,
		`{"id":2,"type":"message","date":"2024-03-09T23:00:00","date_unixtime":"1710046800","from":"Owner","from_id":"user1","text":"Sounds good","reactions":[{"type":"emoji","emoji":"👍","count":3,"recent":[{"from":"Alice","from_id":"user2","date":"2024-03-10T10:00:00"},{"from":"Bob","from_id":"user3","date":"2024-03-10T10:01:00","date_unixtime":"1710082860"},{"from":"Carol","from_id":"user4","date":"2024-03-10T10:02:00-05:00"}]}]}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)
	assert.Equal(3, s.ReactionsAdded)

	var msg1ID, msg2ID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:1'`).Scan(&msg1ID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:2'`).Scan(&msg2ID))
	rx, err := st.MessageReactionsBatchContext(t.Context(), []int64{msg2ID})
	require.NoError(err)
	require.Len(rx[msg2ID], 3)

	var unknownCount int
	var gotKnown []time.Time
	for _, r := range rx[msg2ID] {
		assert.Equal("emoji", r.Type)
		assert.Equal("👍", r.Value)
		if r.CreatedAt.IsZero() {
			unknownCount++
		} else {
			gotKnown = append(gotKnown, r.CreatedAt.UTC())
		}
	}
	assert.Equal(1, unknownCount, "naive local reaction date must leave created_at unknown")
	assert.ElementsMatch([]time.Time{
		time.Unix(1710082860, 0).UTC(),
		time.Date(2024, time.March, 10, 15, 2, 0, 0, time.UTC),
	}, gotKnown)

	var nullCreatedAt int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ? AND created_at IS NULL`), msg2ID).Scan(&nullCreatedAt))
	assert.Equal(1, nullCreatedAt)

	// Unchanged replay reports zero new reactions.
	sReplay, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(sReplay.ReactionsAdded)

	// Re-importing adds newly exported reactions to previously archived message 1 without duplicating message 2's reactions.
	writeChatExport(t, root,
		`{"id":1,"type":"message","date":"2024-03-09T22:55:00","date_unixtime":"1710046500","from":"Alice","from_id":"user2","text":"Hello","reactions":[{"type":"emoji","emoji":"❤️","count":1,"recent":[{"from":"Owner","from_id":"user1","date":"2024-03-10T10:05:00"}]}]}`,
		`{"id":2,"type":"message","date":"2024-03-09T23:00:00","date_unixtime":"1710046800","from":"Owner","from_id":"user1","text":"Sounds good","reactions":[{"type":"emoji","emoji":"👍","count":3,"recent":[{"from":"Alice","from_id":"user2","date":"2024-03-10T10:00:00"},{"from":"Bob","from_id":"user3","date":"2024-03-10T10:01:00","date_unixtime":"1710082860"},{"from":"Carol","from_id":"user4","date":"2024-03-10T10:02:00-05:00"}]}]}`)
	sAdded, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, sAdded.ReactionsAdded)
	rx, err = st.MessageReactionsBatchContext(t.Context(), []int64{msg1ID, msg2ID})
	require.NoError(err)
	require.Len(rx[msg1ID], 1)
	assert.Equal("❤️", rx[msg1ID][0].Value)
	assert.True(rx[msg1ID][0].CreatedAt.IsZero())
	assert.Len(rx[msg2ID], 3)
}

func TestImportChecklistsInvoicesAndGiveaways(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	// Use Telegram Desktop's real field shapes: todo_list.answers and
	// string-serialized invoice_information.
	writeChatExport(t, root,
		`{"id":1,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","text":"","todo_list":{"title":"Trip","answers":[{"text":"Buy tickets","id":1},{"text":"Book hotel","id":2}]}}`,
		`{"id":2,"type":"message","date_unixtime":"1700000200","from":"ShopBot","from_id":"user3","text":"","invoice_information":"{\"title\":\"Order #42\",\"description\":\"Express shipping\",\"currency\":\"USD\",\"amount\":1500}"}`,
		`{"id":3,"type":"message","date_unixtime":"1700000300","from":"Promo","from_id":"channel9","text":"","giveaway_information":{"quantity":5,"months":3}}`)
	s, err := Import(t.Context(), st, ImportOptions{RootDir: root, Me: "1"})
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)
	assert.EqualValues(1, s.UnsupportedEntriesSkipped)

	var checklistID, invoiceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:1'`).Scan(&checklistID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:2'`).Scan(&invoiceID))

	checklistBody, err := st.GetMessageBodyText(t.Context(), checklistID)
	require.NoError(err)
	assert.Equal("Trip\n- Buy tickets\n- Book hotel", checklistBody)

	invoiceBody, err := st.GetMessageBodyText(t.Context(), invoiceID)
	require.NoError(err)
	assert.Equal("Order #42\nExpress shipping", invoiceBody)

	_, hits, err := st.SearchMessagesContext(t.Context(), "tickets", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, hits)
}

func TestImportRenumberedPhotoRepairsMissingSlot(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: attDir}

	// Export 1: photo_1 is missing on disk.
	writeChatExport(t, root,
		`{"id":25,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","photo":"photos/photo_1@14-11-2023_22-15-00.jpg","text":"Sunset"}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.Equal(1, s.AttachmentsMissing)

	// Export 2: Telegram Desktop renumbered the same photo to photo_12 and included the file.
	require.NoError(os.MkdirAll(filepath.Join(root, "photos"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "photos", "photo_12@14-11-2023_22-15-00.jpg"), []byte("sunset jpeg"), 0600))
	writeChatExport(t, root,
		`{"id":25,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","photo":"photos/photo_12@14-11-2023_22-15-00.jpg","text":"Sunset"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)
	assert.Zero(s.AttachmentsMissing)
	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&storagePath))
	gotBytes, err := os.ReadFile(filepath.Join(attDir, storagePath))
	require.NoError(err)
	assert.Equal("sunset jpeg", string(gotBytes))
}

func TestImportCustomEmojiReactions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1"}

	writeChatExport(t, root,
		`{"id":1,"type":"message","date":"2023-11-14T22:16:40","date_unixtime":"1700000200","from":"Owner","from_id":"user1","text":"Custom react","reactions":[{"type":"custom_emoji","document_id":"5368324170671202286","count":1,"recent":[{"from":"Alice","from_id":"user2","date":"2023-11-14T22:17:40"}]}]}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.ReactionsAdded)

	var msgID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:1'`).Scan(&msgID))
	rx, err := st.MessageReactionsBatchContext(t.Context(), []int64{msgID})
	require.NoError(err)
	require.Len(rx[msgID], 1)
	assert.Equal("custom_emoji", rx[msgID][0].Type)
	assert.Equal("5368324170671202286", rx[msgID][0].Value)
}

func TestImportBackfillsPreFixBlankChecklistsAndInvoices(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1"}

	// Seed previously archived checklist and invoice with blank bodies/snippets
	// (matching archives created before checklist/invoice text extraction).
	writeChatExport(t, root,
		`{"id":1,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","text":"","todo_list":{"title":"Trip","answers":[{"text":"Buy tickets","id":1}]}}`,
		`{"id":2,"type":"message","date_unixtime":"1700000200","from":"ShopBot","from_id":"user3","text":"","invoice_information":"{\"title\":\"Order #42\",\"description\":\"Express shipping\"}"}`)
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET snippet = NULL, size_estimate = 0`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_bodies SET body_text = NULL`)
	require.NoError(err)

	// Replaying the unedited export backfills both bodies and FTS.
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, s.MessagesUpdated)

	var checklistID, invoiceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:1'`).Scan(&checklistID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:2'`).Scan(&invoiceID))

	checklistBody, err := st.GetMessageBodyText(t.Context(), checklistID)
	require.NoError(err)
	assert.Equal("Trip\n- Buy tickets", checklistBody)
	invoiceBody, err := st.GetMessageBodyText(t.Context(), invoiceID)
	require.NoError(err)
	assert.Equal("Order #42\nExpress shipping", invoiceBody)

	// Replaying again is a no-op.
	s2, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s2.MessagesUpdated)
}

func TestImportLocalEditMediaRevisionRules(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: attDir}

	// Case 1: Identical local-only edit repairs a renumbered photo.
	writeChatExport(t, root,
		`{"id":30,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:16:00","from":"Alice","from_id":"user2","photo":"photos/photo_1@14-11-2023_16-15-00.jpg","text":"Edited"}`)
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.Equal(1, s.AttachmentsMissing)

	require.NoError(os.MkdirAll(filepath.Join(root, "photos"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "photos", "photo_9@14-11-2023_16-15-00.jpg"), []byte("renumbered edit photo"), 0600))
	writeChatExport(t, root,
		`{"id":30,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:16:00","from":"Alice","from_id":"user2","photo":"photos/photo_9@14-11-2023_16-15-00.jpg","text":"Edited"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)

	// Case 2: Local-only edit without edited_unixtime cannot overwrite text,
	// fill a missing slot, or introduce an obsolete new slot on a timestamped
	// edit — and a subsequent newer edit can still attach the real file.
	writeChatExport(t, root,
		`{"id":31,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:20:00","edited_unixtime":"1700000400","from":"Alice","from_id":"user2","file":"files/newer.txt","file_name":"newer.txt","text":"Newer"}`,
		`{"id":33,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:20:00","edited_unixtime":"1700000400","from":"Alice","from_id":"user2","text":"Newer text only"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	require.Equal(1, s.AttachmentsMissing)

	require.NoError(os.MkdirAll(filepath.Join(root, "files"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "older.txt"), []byte("stale older bytes"), 0600))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "obsolete.txt"), []byte("obsolete attachment"), 0600))
	writeChatExport(t, root,
		`{"id":31,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:17:00","from":"Alice","from_id":"user2","file":"files/older.txt","file_name":"older.txt","text":"Older"}`,
		`{"id":33,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:17:00","from":"Alice","from_id":"user2","file":"files/obsolete.txt","file_name":"obsolete.txt","text":"Older with obsolete file"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesUpdated)
	assert.Zero(s.AttachmentsStored)

	var msg31ID, msg33ID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:31'`).Scan(&msg31ID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:33'`).Scan(&msg33ID))
	body31, err := st.GetMessageBodyText(t.Context(), msg31ID)
	require.NoError(err)
	assert.Equal("Newer", body31)
	atts, err := st.MessageMIMEAttachmentsContext(t.Context(), msg31ID)
	require.NoError(err)
	require.Len(atts, 1)
	assert.Empty(atts[0].ContentHash)

	body33, err := st.GetMessageBodyText(t.Context(), msg33ID)
	require.NoError(err)
	assert.Equal("Newer text only", body33)
	atts33, err := st.MessageMIMEAttachmentsContext(t.Context(), msg33ID)
	require.NoError(err)
	assert.Empty(atts33, "unverified local-only edit must not introduce an obsolete attachment slot")

	// A subsequent newer edit with edited_unixtime can attach the real file.
	require.NoError(os.WriteFile(filepath.Join(root, "files", "correct.txt"), []byte("correct attachment"), 0600))
	writeChatExport(t, root,
		`{"id":33,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:25:00","edited_unixtime":"1700000500","from":"Alice","from_id":"user2","file":"files/correct.txt","file_name":"correct.txt","text":"Newest with correct file"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesUpdated)
	assert.Equal(1, s.AttachmentsStored)
	atts33, err = st.MessageMIMEAttachmentsContext(t.Context(), msg33ID)
	require.NoError(err)
	require.Len(atts33, 1)
	got33, err := os.ReadFile(filepath.Join(attDir, atts33[0].StoragePath))
	require.NoError(err)
	assert.Equal("correct attachment", string(got33))

	// Case 3: Different local-only edit without edited_unixtime cannot replace
	// another local-only edit's text or introduce an attachment.
	writeChatExport(t, root,
		`{"id":34,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:20:00","from":"Alice","from_id":"user2","text":"Archived local edit"}`)
	_, err = Import(t.Context(), st, opts)
	require.NoError(err)
	writeChatExport(t, root,
		`{"id":34,"type":"message","date":"2023-11-14T16:15:00","date_unixtime":"1700000100","edited":"2023-11-14T16:18:00","from":"Alice","from_id":"user2","file":"files/obsolete.txt","file_name":"obsolete.txt","text":"Unverified local edit"}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesUpdated)
	assert.Zero(s.AttachmentsStored)
	var msg34ID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:34'`).Scan(&msg34ID))
	body34, err := st.GetMessageBodyText(t.Context(), msg34ID)
	require.NoError(err)
	assert.Equal("Archived local edit", body34)
	atts34, err := st.MessageMIMEAttachmentsContext(t.Context(), msg34ID)
	require.NoError(err)
	assert.Empty(atts34)

	// Unedited text replay with reactions over an archived edit stays ignored consistently.
	writeChatExport(t, root,
		`{"id":32,"type":"message","date_unixtime":"1700000100","edited_unixtime":"1700000400","from":"Alice","from_id":"user2","text":"Edited text"}`)
	_, err = Import(t.Context(), st, opts)
	require.NoError(err)
	writeChatExport(t, root,
		`{"id":32,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","text":"Original text","reactions":[{"type":"emoji","emoji":"👍","count":1,"recent":[{"from":"Bob","from_id":"user3","date_unixtime":"1700000150"}]}]}`)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.ReactionsAdded)
}

func TestImportFailedEditDoesNotCommitNewAttachment(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	root, attDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{RootDir: root, Me: "1", AttachmentsDir: attDir}

	writeChatExport(t, root,
		`{"id":40,"type":"message","date_unixtime":"1700000100","from":"Alice","from_id":"user2","text":"Original"}`)
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)

	// Force message update failure to verify the edit's new attachment rolls back atomically.
	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER reject_edit_update BEFORE UPDATE OF snippet ON messages
		WHEN OLD.source_message_id = 'user2:40'
		BEGIN SELECT RAISE(ABORT, 'forced edit rollback'); END;`)
	require.NoError(err)

	require.NoError(os.MkdirAll(filepath.Join(root, "files"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "files", "added.txt"), []byte("edit attachment"), 0600))
	writeChatExport(t, root,
		`{"id":40,"type":"message","date_unixtime":"1700000100","edited_unixtime":"1700000300","from":"Alice","from_id":"user2","file":"files/added.txt","file_name":"added.txt","text":"Edited"}`)
	_, err = Import(t.Context(), st, opts)
	require.ErrorContains(err, "forced edit rollback")

	var msg40ID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'user2:40'`).Scan(&msg40ID))
	atts, err := st.MessageMIMEAttachmentsContext(t.Context(), msg40ID)
	require.NoError(err)
	assert.Empty(atts, "attachment from rolled-back edit must not be committed")
}
