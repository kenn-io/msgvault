package whatsapp

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/textutil"
)

func importTextForTest(ctx context.Context, imp *Importer, path string, opts TextOptions) (TextSummary, error) {
	input, err := LoadText(ctx, path, opts)
	if err != nil {
		return TextSummary{}, err
	}
	return imp.ImportText(ctx, input)
}

func textFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "chat.txt")
	require.NoError(t, os.WriteFile(p, []byte(text), 0600))
	return p
}
func textOptions() TextOptions {
	return TextOptions{Phone: "+12025550123", ChatID: "garden", ChatType: "group", DateOrder: "dmy", Timezone: "UTC"}
}
func textCount(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

func TestTextImportRepeatOverlap(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	a := "13/6/26, 10:00 - Mira: asters\n13/6/26, 10:01 - Ivo: water\n13/6/26, 10:02 - You changed the group description: flowers\n"
	s, err := importTextForTest(t.Context(), imp, textFile(t, a), opts)
	require.NoError(err)
	assert.Equal(3, s.Added)
	assert.Equal(1, s.Notices)
	var sourceID, labeledID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT source_id,id FROM messages WHERE snippet = 'asters'").Scan(&sourceID, &labeledID))
	labelID, err := st.EnsureLabel(t.Context(), sourceID, "saved", "Saved", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), labeledID, []int64{labelID}))
	s, err = importTextForTest(t.Context(), imp, textFile(t, a), opts)
	require.NoError(err)
	assert.Equal(0, s.Added)
	assert.Equal(3, s.Unchanged)
	var labels int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM message_labels WHERE message_id = ? AND label_id = ?"), labeledID, labelID).Scan(&labels))
	assert.Equal(1, labels, "re-import must not rewrite existing rows")
	s, err = importTextForTest(t.Context(), imp, textFile(t, "13/6/26, 10:03 - Mira: seedlings\n13/6/26, 10:01 - Ivo: water\n"), opts)
	require.NoError(err)
	assert.Equal(1, s.Added)
	assert.Equal(4, textCount(t, st, "messages"))
	assert.Equal(2, textCount(t, st, "participants"))
}

func TestTextImportUpdatesSourceFreshness(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	path, opts := textFile(t, "13/6/26, 10:00 - Mira: asters\n"), textOptions()
	summary, err := importTextForTest(t.Context(), imp, path, opts)
	require.NoError(err)
	source, err := st.GetSourceByID(summary.SourceID)
	require.NoError(err)
	assert.True(source.LastSyncAt.Valid)
	assert.False(source.SyncCursor.Valid)

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at = ?, sync_cursor = ? WHERE id = ?`), old, "existing-cursor", summary.SourceID)
	require.NoError(err)
	_, err = importTextForTest(t.Context(), imp, path, opts)
	require.NoError(err)
	source, err = st.GetSourceByID(summary.SourceID)
	require.NoError(err)
	require.True(source.LastSyncAt.Valid)
	assert.True(source.LastSyncAt.Time.After(old))
	assert.Equal("existing-cursor", source.SyncCursor.String)
	assert.True(source.SyncCursor.Valid)
}

func TestTextImportRefreshesOnlyTouchedChat(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	path := textFile(t, "13/6/26, 10:00 - Mira: one\n")
	_, err := importTextForTest(t.Context(), imp, path, opts)
	require.NoError(err)
	opts.ChatID = "other"
	_, err = importTextForTest(t.Context(), imp, path, opts)
	require.NoError(err)
	var sourceID, otherID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT source_id, id FROM conversations WHERE source_conversation_id = ?"), textChatKey("other")).Scan(&sourceID, &otherID))
	_, err = st.UpsertMessageContext(t.Context(), &store.Message{SourceID: sourceID, ConversationID: otherID, SourceMessageID: "pending", MessageType: "whatsapp"})
	require.NoError(err)
	opts.ChatID = "garden"
	_, err = importTextForTest(t.Context(), imp, textFile(t, "13/6/26, 10:01 - Mira: two\n"), opts)
	require.NoError(err)
	var touched, other int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_conversation_id = ?"), textChatKey("garden")).Scan(&touched))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_conversation_id = ?"), textChatKey("other")).Scan(&other))
	assert.Equal(2, touched)
	assert.Equal(1, other)
}

func TestTextImportMultiplicityAndEdits(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	row := "13/6/26, 10:00 - Mira: same\n"
	s, err := importTextForTest(t.Context(), imp, textFile(t, strings.Repeat(row, 3)), opts)
	require.NoError(err)
	assert.Equal(3, s.Added)
	assert.Equal(2, s.DuplicateAmbiguity)
	s, err = importTextForTest(t.Context(), imp, textFile(t, row), opts)
	require.NoError(err)
	assert.Equal(1, s.Unchanged)
	assert.Equal(3, textCount(t, st, "messages"))
	_, err = importTextForTest(t.Context(), imp, textFile(t, "13/6/26, 10:00 - Mira: edited\n"), opts)
	require.NoError(err)
	assert.Equal(4, textCount(t, st, "messages"))
}

func TestTextImportScopes(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	p := textFile(t, "3/6/26, 10:00 - Mira: same\n")
	_, err := importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	opts.ChatID = "other"
	_, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	opts.Phone = "+12025550124"
	_, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(3, textCount(t, st, "messages"))
	assert.Equal(3, textCount(t, st, "participants"))
}

func TestTextImportPreflight(t *testing.T) {
	path := textFile(t, "13/6/26, 10:00 - Mira: one\n")
	mediaFile := textFile(t, "fictional")
	for _, tc := range []struct {
		name, want string
		change     func(*TextOptions)
	}{
		{"chat", "--chat-id is required", func(o *TextOptions) { o.ChatID = "" }},
		{"type", "--chat-type must be", func(o *TextOptions) { o.ChatType = "unknown" }},
		{"phone", "--phone must be", func(o *TextOptions) { o.Phone = "Mira" }},
		{"order", "--date-order must be", func(o *TextOptions) { o.DateOrder = "" }},
		{"media-missing", "open media directory", func(o *TextOptions) {
			o.MediaDir = filepath.Join(t.TempDir(), "missing")
			o.AttachmentsDir = t.TempDir()
		}},
		{"media-file", "open media directory", func(o *TextOptions) { o.MediaDir = mediaFile; o.AttachmentsDir = t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := textOptions()
			tc.change(&opts)
			_, err := LoadText(t.Context(), path, opts)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestTextImportMediaCompletion(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	opts.AttachmentsDir = t.TempDir()
	p := textFile(t, "13/6/26, 10:00 - Mira: <attached: flower.txt>\ncaption\n")
	s, err := importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaMissing)
	assert.Zero(textCount(t, st, "attachments"))
	opts.MediaDir = t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(opts.MediaDir, "flower.txt"), []byte("fictional pressed flower"), 0600))
	s, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaStored)
	assert.Equal(1, s.Unchanged)
	assert.Equal(1, textCount(t, st, "attachments"))
	var originalHash, originalPath string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT content_hash,storage_path FROM attachments").Scan(&originalHash, &originalPath))
	before, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	s, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaStored, "repeat imports still count the stored reference")
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	assert.Equal(before, after, "an unchanged attachment must not invalidate the archive cache")
	require.NoError(os.WriteFile(filepath.Join(opts.MediaDir, "flower.txt"), []byte("fictional updated flower"), 0600))
	s, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaStored)
	assert.Equal(1, textCount(t, st, "attachments"))
	var hash, storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT content_hash,storage_path FROM attachments").Scan(&hash, &storagePath))
	assert.Equal(originalHash, hash)
	assert.Equal(originalPath, storagePath)
	stored, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, storagePath))
	require.NoError(err)
	assert.Equal("fictional pressed flower", string(stored))
	media := opts.MediaDir
	opts.MediaDir = ""
	s, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaStored)
	require.NoError(os.Remove(filepath.Join(opts.AttachmentsDir, storagePath)))
	opts.MediaDir = media
	s, err = importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.MediaMissing)
	count, items := testutil.LatestImportErrors(t, st, s.SourceID)
	assert.EqualValues(1, count)
	assert.Equal([]string{"flower.txt: differs from the archived file, which is missing"}, items)
}

func TestTextImportIPhoneDocument(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := textOptions()
	opts.MediaDir = t.TempDir()
	opts.AttachmentsDir = t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(opts.MediaDir, "00000010-Invoice.pdf"), []byte("fictional invoice"), 0600))
	text := "\u200e[13/06/2026, 10:00:00] Ann: \u200eInvoice.pdf • \u200e2 pages \u200e<attached: 00000010-Invoice.pdf> \u200e<This message was edited>\r\n" +
		"\u200e[13/06/2026, 10:01:00] Ann: \u200eMenu.pdf • \u200e1 page \u200e<attached: 00000011-Menu.pdf>\r\n" +
		"\u200e[13/06/2026, 10:02:00] Ann: \u200eMap.pdf \u200e<attached: 00000012-Map.pdf> trailing\r\n" +
		"[13/06/2026, 10:03:00] Ann: I typed <attached: 00000010-Invoice.pdf>\r\n" +
		"\u200e[13/06/2026, 10:04:00] Ann: \u200ePlan.pdf \u200e<attached 00000013-Plan.pdf>\r\n"
	s, err := importTextForTest(t.Context(), NewImporter(st, nil), textFile(t, text), opts)
	require.NoError(err)
	assert.Equal(1, s.MediaStored)
	assert.Equal(1, s.MediaMissing)
	assert.Equal(2, s.MediaSkipped, "unreadable export markers are counted")
	var filename string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT filename FROM attachments").Scan(&filename))
	assert.Equal("00000010-Invoice.pdf", filename)
}

func TestTextImportMediaContainment(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	opts.AttachmentsDir = t.TempDir()
	opts.MediaDir = t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(os.WriteFile(outside, []byte("fictional"), 0600))
	require.NoError(os.Symlink(outside, filepath.Join(opts.MediaDir, "escape.txt")))
	require.NoError(os.Mkdir(filepath.Join(opts.MediaDir, "directory"), 0700))
	require.NoError(os.WriteFile(filepath.Join(opts.MediaDir, "photo.jpg"), []byte("photo"), 0600))
	text := "13/6/26, 10:00 - Mira: <attached: ../outside.txt>\n13/6/26, 10:01 - Mira: <attached: dir\\outside.txt>\n13/6/26, 10:02 - Mira: <attached: escape.txt>\n13/6/26, 10:03 - Mira: <attached: directory>\n"
	text += "13/6/26, 10:04 - Mira: <attached: photo.jpg>\n13/6/26, 10:05 - Mira: <attached: absent.jpg>\n"
	s, err := importTextForTest(t.Context(), imp, textFile(t, text), opts)
	require.NoError(err)
	assert.Equal(4, s.MediaSkipped)
	assert.Equal(1, s.MediaMissing)
	assert.Equal(1, s.MediaStored)
	count, items := testutil.LatestImportErrors(t, st, s.SourceID)
	assert.EqualValues(4, count)
	require.Len(items, 4)
	assert.Contains(items, "../outside.txt: invalid export path")
	assert.Contains(items, "directory: not a regular file")
	assert.Equal(1, textCount(t, st, "attachments"))
	large, err := os.Create(filepath.Join(opts.MediaDir, "large.txt"))
	require.NoError(err)
	require.NoError(large.Truncate((100 << 20) + 1)) //nolint:kennlint // benchtest: sparse file above the size limit
	require.NoError(large.Close())
	s, err = importTextForTest(t.Context(), imp, textFile(t, "13/6/26, 10:06 - Mira: large.txt (file attached)"), opts)
	require.NoError(err)
	assert.Equal(1, s.MediaOversized)
	count, items = testutil.LatestImportErrors(t, st, s.SourceID)
	assert.EqualValues(1, count)
	assert.Equal([]string{"large.txt: exceeds 100 MiB"}, items)
}

func TestTextImportPartialCancelAndRetry(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	p := textFile(t, "13/6/26, 10:00 - Mira: first\n13/6/26, 10:01 - Ivo: second\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queryCtx := context.WithoutCancel(t.Context())
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(st.DB().QueryRowContext(queryCtx, "SELECT COUNT(*) FROM messages").Scan(&count))
		return count == 1
	})
	summary, err := importTextForTest(ctx, imp, p, opts)
	require.ErrorIs(err, context.Canceled)
	require.True(canceled())
	assert.Equal(1, summary.Records)
	assert.Equal(1, summary.Added)
	assert.Equal(1, textCount(t, st, "messages"))
	var status string
	var processed, added int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT status,messages_processed,messages_added FROM sync_runs ORDER BY id DESC LIMIT 1").Scan(&status, &processed, &added))
	assert.Equal("failed", status)
	assert.Equal(1, processed)
	assert.Equal(1, added)
	var counted int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT SUM(message_count) FROM conversations").Scan(&counted))
	assert.Equal(1, counted)
	s, err := importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.Added)
	assert.Equal(1, s.Unchanged)
	assert.Equal(2, textCount(t, st, "messages"))
	assert.Equal(2, textCount(t, st, "conversation_participants"))
}

func TestTextImportPartialAttachmentFailureAndRetry(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := textOptions()
	opts.MediaDir = t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(opts.MediaDir, "note.txt"), []byte("fictional"), 0600))
	p := textFile(t, "13/6/26, 10:00 - Mira: <attached: note.txt>")
	opts.AttachmentsDir = filepath.Join(t.TempDir(), "blocked")
	require.NoError(os.WriteFile(opts.AttachmentsDir, nil, 0600))
	_, err := importTextForTest(t.Context(), imp, p, opts)
	require.ErrorContains(err, "create attachments dir")

	opts.AttachmentsDir = t.TempDir()
	_, err = st.DB().ExecContext(t.Context(), "CREATE TRIGGER reject_text_attachment BEFORE INSERT ON attachments BEGIN SELECT RAISE(FAIL, 'synthetic attachment failure'); END")
	require.NoError(err)
	_, err = importTextForTest(t.Context(), imp, p, opts)
	require.ErrorContains(err, "synthetic attachment failure")
	assert.Equal(1, textCount(t, st, "messages"))
	assert.Zero(textCount(t, st, "attachments"))
	_, err = st.DB().ExecContext(t.Context(), "DROP TRIGGER reject_text_attachment")
	require.NoError(err)
	s, err := importTextForTest(t.Context(), imp, p, opts)
	require.NoError(err)
	assert.Equal(1, s.Unchanged)
	assert.Equal(1, s.MediaStored)
	assert.Equal(1, textCount(t, st, "attachments"))
}

func TestTextImportMeDirectionAndKeys(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := textOptions()
	opts.Me = "Mira"
	payload := "13/6/26, 10:00 - Mira: asters\n13/6/26, 10:01 - Ivo: water\n13/6/26, 10:02 - You changed the group description: garden\n"
	summary, err := importTextForTest(t.Context(), NewImporter(st, nil), textFile(t, payload), opts)
	require.NoError(err)
	assert.Equal(3, summary.Added)
	assert.Equal(1, summary.FromMe)
	assert.Equal(1, summary.Notices)

	type row struct {
		snippet  string
		fromMe   bool
		senderID int64
		hasSend  bool
	}
	var got []row
	rows, err := st.DB().QueryContext(t.Context(), "SELECT snippet, is_from_me, sender_id FROM messages ORDER BY sent_at")
	require.NoError(err)
	defer func() { assert.NoError(rows.Close()) }()
	for rows.Next() {
		var r row
		var sender sql.NullInt64
		require.NoError(rows.Scan(&r.snippet, &r.fromMe, &sender))
		r.senderID = sender.Int64
		r.hasSend = sender.Valid
		got = append(got, r)
	}
	require.NoError(rows.Err())
	require.Len(got, 3)
	assert.True(got[0].fromMe)
	assert.True(got[0].hasSend)
	assert.False(got[1].fromMe)
	assert.True(got[1].hasSend)
	assert.NotEqual(got[0].senderID, got[1].senderID)
	assert.False(got[2].fromMe)
	assert.False(got[2].hasSend)

	// Outgoing message uses the owner's WhatsApp phone participant; incoming
	// messages stay scoped under whatsapp_txt.
	var phone string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT phone_number FROM participants WHERE id = ?"), got[0].senderID).Scan(&phone))
	assert.Equal("+12025550123", phone)
	var idType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT identifier_type FROM participant_identifiers WHERE participant_id = ?"), got[1].senderID).Scan(&idType))
	assert.Equal("whatsapp_txt", idType)

	// Full-text search matches sender display name on initial import.
	found, _, err := st.SearchMessagesContext(t.Context(), "Ivo", 0, 10)
	require.NoError(err)
	assert.Len(found, 1)
}

func TestTextImportStoresBoundedSnippet(t *testing.T) {
	st := testutil.NewTestStore(t)
	first := strings.Repeat("a", 300)
	tail := "closing line about zinnias"
	body := first + "\nsecond line\n" + tail
	_, err := importTextForTest(t.Context(), NewImporter(st, nil), textFile(t, "13/6/26, 10:00 - Mira: "+body+"\n"), textOptions())
	require.NoError(t, err)
	var snippet, stored string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT m.snippet, b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id").Scan(&snippet, &stored))
	assert.Equal(t, textutil.SnippetFromBody(body), snippet)
	assert.LessOrEqual(t, len(snippet), 203, "the snippet must be a bounded preview")
	assert.NotContains(t, snippet, "\n")
	assert.Equal(t, body, stored)
	found, _, err := st.SearchMessagesContext(t.Context(), "zinnias", 0, 10)
	require.NoError(t, err)
	assert.Len(t, found, 1, "full-text search must still cover the full body")
}

func TestTextImportSavedContact(t *testing.T) {
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	load := func(body string) TextSummary {
		t.Helper()
		s, err := importTextForTest(t.Context(), imp, textFile(t, body), textOptions())
		require.NoError(t, err)
		return s
	}
	old := "13/6/26, 10:00 - +44 7700 900123: drive\n13/6/26, 10:00 - +44 7700 900123: station\n13/6/26, 10:01 - +44 7700 900123 added Sam\n13/6/26, 10:01 - Anna added Sam\n"
	load(old)
	next := "13/6/26, 10:02 - Ann: later\n"
	renamed := strings.ReplaceAll(old, "+44 7700 900123", "Ann") + next
	s := load(renamed)
	assert.Equal(t, 1, s.Added)
	assert.Equal(t, 4, s.Unchanged)
	assert.Equal(t, 1, load(renamed+next).Added)
	assert.Equal(t, 0, load(renamed+next).Added)
	assert.Equal(t, 1, textCount(t, st, "participants"))
	assert.Equal(t, 6, textCount(t, st, "messages"))
	assert.Equal(t, 2, load("13/6/26, 10:03 - +44 7700 900123: hello\n13/6/26, 10:03 - Ann: hello\n").Added)
}

func TestTextImportAmbiguousContact(t *testing.T) {
	a := "13/6/26, 10:00 - A: yes\n"
	b := "13/6/26, 10:01 - A: later\n"
	subject := "13/6/26, 10:02 - Bo changed the subject to Sam's walk\n"
	rename := func(s, name string) string { return strings.ReplaceAll(s, "A:", name+":") }
	for _, tc := range []struct {
		name, old, next string
		added           int
	}{
		{"shared archived line", a + b + "13/6/26, 10:02 - A: ok\n13/6/26, 10:02 - C: ok\n", rename(a+b, "B") + "13/6/26, 10:02 - B: ok\n", 0},
		{"same line twice", a + a, rename(a+a, "B"), 2},
		{"two old senders", a + b + rename(a+b, "C"), rename(a+b, "B"), 2},
		{"two new senders", a + b, rename(a+b, "B") + rename(a+b, "C"), 4},
		{"original name in subject", rename(a+b, "Sam") + subject, rename(a+b, "Sam Jones") + subject + "13/6/26, 10:03 - Sam Jones added Cy\n", 1},
		{"unlisted notice verb", a + b + "13/6/26, 10:02 - A pinned a message\n", rename(a+b, "B") + "13/6/26, 10:02 - B pinned a message\n", 0},
		{"original still present", a + b, rename(a+b, "B") + "13/6/26, 10:02 - A: ok\n", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp := NewImporter(testutil.NewTestStore(t), nil)
			_, err := importTextForTest(t.Context(), imp, textFile(t, tc.old), textOptions())
			require.NoError(t, err)
			s, err := importTextForTest(t.Context(), imp, textFile(t, tc.next), textOptions())
			require.NoError(t, err)
			assert.Equal(t, tc.added, s.Added)
		})
	}
}

func TestTextImportReusedName(t *testing.T) {
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	old := "13/6/26, 10:00 - +44 7700 900123: drive\n13/6/26, 10:01 - +44 7700 900123: station\n"
	saved := strings.ReplaceAll(old, "+44 7700 900123", "Priya") + "13/6/26, 10:02 - Priya: later\n"
	reused := strings.ReplaceAll(saved, "Priya:", "Priya S:") + "13/6/26, 10:03 - Priya: hello\n"
	for _, body := range []string{old, saved, reused} {
		_, err := importTextForTest(t.Context(), imp, textFile(t, body), textOptions())
		require.NoError(t, err)
	}
	assert.Equal(t, 4, textCount(t, st, "messages"))
	assert.Equal(t, 2, textCount(t, st, "participants"))
}

func TestTextImportNoticesAfterContactSave(t *testing.T) {
	imp := NewImporter(testutil.NewTestStore(t), nil)
	old := "13/6/26, 10:00 - +44 7700 900123: drive\n13/6/26, 10:01 - +44 7700 900123: station\n13/6/26, 10:02 - Ann Smith added Sam\n13/6/26, 10:03 - Sam changed the subject to Ann\n"
	old += "13/6/26, 10:04 - Ann Smith: welcome\n13/6/26, 10:05 - Ann Smith added +44 7700 900123\n"
	_, err := importTextForTest(t.Context(), imp, textFile(t, old), textOptions())
	require.NoError(t, err)
	saved := strings.ReplaceAll(old, "+44 7700 900123", "Ann")
	s, err := importTextForTest(t.Context(), imp, textFile(t, saved), textOptions())
	require.NoError(t, err)
	assert.Zero(t, s.Added)
}

func TestTextImportSenderSearchSurvivesFTSRebuild(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := textOptions()
	opts.Me = "Orla"
	_, err := importTextForTest(t.Context(), NewImporter(st, nil),
		textFile(t, "13/6/26, 10:00 - Bobbert: asters\n13/6/26, 10:01 - Orla: water\n"), opts)
	require.NoError(t, err)
	terms := []string{"Bobbert", "Orla", opts.Phone}
	before, after := testutil.SearchAroundFTSRebuild(t, st, terms...)
	for _, term := range terms {
		assert.Len(t, before[term], 1, "%s after import", term)
	}
	assert.Equal(t, before, after)
}

func TestTextImportKeepsOwnerLabelSearchableWhenOwnerIsNamed(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := textOptions()
	opts.Me = "Orla"
	_, err := st.EnsureParticipantByPhone(t.Context(), opts.Phone, "Alice", "whatsapp")
	require.NoError(err)
	_, err = importTextForTest(t.Context(), NewImporter(st, nil),
		textFile(t, "13/6/26, 10:00 - Bobbert: asters\n13/6/26, 10:01 - Orla: water\n"), opts)
	require.NoError(err)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Orla", opts.Phone)
	assert.Len(before["Orla"], 1)
	assert.Equal(before["Orla"], before[opts.Phone])
	assert.Equal(before, after)
}

func TestTextImportRenamedContactKeepsOriginalSenderSearchable(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	const phone = "+44 7700 900123"
	old := "13/6/26, 10:00 - " + phone + ": drive\n13/6/26, 10:01 - " + phone + ": station\n"
	saved := strings.ReplaceAll(old, phone, "Priya") + "13/6/26, 10:02 - Priya: later\n"
	for _, body := range []string{old, saved} {
		_, err := importTextForTest(t.Context(), imp, textFile(t, body), textOptions())
		require.NoError(err)
	}
	before, after := testutil.SearchAroundFTSRebuild(t, st, phone)
	assert.Len(before[phone], 3, "the message sent after the rename joins the original sender")
	assert.Equal(before, after)
}
