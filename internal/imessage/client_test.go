package imessage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	internalmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/textimport"
)

func TestNewClientResolvesSymlinkBeforeParentDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix path resolution")
	}
	other, _ := testutil.NewIMessageChatDB(t)
	target, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (guid, date) VALUES ('target', 700000000)`)
	require.NoError(t, err)
	sub := filepath.Join(filepath.Dir(target), "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	link := filepath.Join(filepath.Dir(other), "link")
	require.NoError(t, os.Symlink(sub, link))

	// filepath.Join would discard the link and select the other chat.db.
	client, err := NewClient(t.Context(), link+"/../chat.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.ResumeAfter(t.Context(), 1, "target")
	assert.Equal(t, "target", client.afterGUID)
}

func TestNewClientUnreadableChatDBHintsFullDiskAccess(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
	_, err := os.Stat(path)
	require.NoError(t, err)
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}

	client, err := NewClient(t.Context(), path)
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	require.ErrorContains(t, err, "Full Disk Access")
	require.ErrorContains(t, err, "msgvault daemon restart")
}

func TestNewClientImportsEscapedChatDBWithoutWAL(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `
		PRAGMA journal_mode=DELETE;
		INSERT INTO message (date, text, is_from_me) VALUES (700000000, 'hello', 1)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	dir := filepath.Join(filepath.Dir(path), "Messages # %41")
	require.NoError(t, os.Mkdir(dir, 0o700))
	escaped := filepath.Join(dir, "chat.db")
	require.NoError(t, os.Rename(path, escaped))

	client, err := NewClient(t.Context(), escaped)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	var mode string
	require.NoError(t, client.db.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&mode))
	assert.Equal(t, "delete", mode)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.MessagesAdded)
}

func TestNewClientRejectsMissingChatTable(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `DROP TABLE chat_message_join`)
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	require.ErrorContains(t, err, "chat_message_join")
	assert.NotContains(t, err.Error(), "Full Disk Access")
	assert.Nil(t, client)
}

func TestResumeAfterChecksMessageIdentity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rowID int64
		guid  string
		want  int
	}{
		{name: "matching message", rowID: 1, guid: "first", want: 1},
		{name: "reused row", rowID: 1, guid: "old", want: 2},
		{name: "replacement database", rowID: 3, guid: "old", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('first', 700000000, 'first'), ('second', 700000001, 'second')`)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			client.ResumeAfter(t.Context(), tc.rowID, tc.guid)
			summary, err := client.ImportWithProgress(t.Context(), st, src.ID, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, summary.MessagesImported)
		})
	}
}

func TestResumeAfterAdvancesCursorAcrossPages(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES
		('first', 700000000, 'first'),
		('second', 700000001, 'second'),
		('third', 700000002, 'third')`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)

	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.pageSize = 2

	first, err := client.ImportWithProgress(t.Context(), st, src.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, first.MessagesImported)
	assert.Equal(t, int64(3), first.LastROWID)
	assert.Equal(t, "third", first.LastGUID)

	client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	idle, err := client.ImportWithProgress(t.Context(), st, src.ID, nil)
	require.NoError(t, err)
	assert.Zero(t, idle.MessagesImported)
	assert.Equal(t, int64(3), idle.LastROWID)
	assert.Equal(t, "third", idle.LastGUID)

	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES
		('fourth', 100, 'fourth'),
		('fifth', 101, 'fifth')`)
	require.NoError(t, err)
	client.pageSize = 1
	client.ResumeAfter(t.Context(), idle.LastROWID, idle.LastGUID)
	next, err := client.ImportWithProgress(t.Context(), st, src.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, next.MessagesImported)
	assert.Equal(t, int64(5), next.LastROWID)
	assert.Equal(t, "fifth", next.LastGUID)
}

func TestImportCanceledAfterPageKeepsConversationCount(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'one'), (725760001,'two');
INSERT INTO chat VALUES ('any;-;one', '', 'peer@example.test');
INSERT INTO chat_message_join VALUES (1,1), (1,2)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.pageSize = 1
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	summary, err := client.ImportWithProgress(ctx, st, src.ID, func(ImportSummary) { cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, summary.MessagesAdded)
	var messages, count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations LIMIT 1`).Scan(&count))
	assert.Equal(t, 1, messages)
	assert.Equal(t, messages, count)
}

func TestImportAdvancesPastAFullPageOfFailures(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	require := require.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date, text) VALUES (725760000, 'one'), (725760001, 'two'), (725760002, 'three')`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	client.pageSize = 2
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	summary, err := client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Equal(t, 3, summary.Skipped)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_message`)
	require.NoError(err)
	retried, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(t, 3, retried.MessagesAdded)
	assert.Zero(t, retried.Skipped)
}

func TestImportRecordsUnreadableMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO chat VALUES ('any;-;peer', NULL, 'peer@example.test'), (NULL, 'Example group', 'group@example.test')`)
	require.NoError(t, err)
	for i := 1; i <= 12; i++ {
		_, err = db.ExecContext(t.Context(), `INSERT INTO message (date, attributedBody) VALUES (725760000, ?); INSERT INTO chat_message_join VALUES (1, ?)`, []byte("invalid"), i)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `UPDATE chat_message_join SET chat_id = 2 WHERE message_id = 2`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_message BEFORE INSERT ON messages WHEN NEW.source_message_id = '1' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 12, summary.BodiesUndecoded)
	assert.Equal(t, 1, summary.Skipped)
	assert.Equal(t, 12, summary.Errors())
	require.Len(t, summary.Unreadable, 10)
	assert.Equal(t, int64(1), summary.Unreadable[0].RowID)
	assert.Equal(t, int64(10), summary.Unreadable[9].RowID)
	assert.Equal(t, "peer@example.test", summary.Unreadable[0].ChatName)
	assert.Equal(t, "Example group", summary.Unreadable[1].ChatName)
	assert.Equal(t, appleTimestampToTime(725760000), summary.Unreadable[0].Date)
}

func TestImportCountsUnreadableAttachmentFailuresOnce(t *testing.T) {
	for _, fatal := range []bool{false, true} {
		name := "attachment capture failure"
		if fatal {
			name = "attachment archive failure"
		}
		t.Run(name, func(t *testing.T) {
			client, chat, st, source, _, dest := attachmentFixture(t, attachmentpolicy.Policy{})
			_, err := chat.ExecContext(t.Context(), `UPDATE message SET text = NULL, attributedBody = ? WHERE ROWID = 1`, []byte("invalid"))
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(dest))
			require.NoError(t, os.WriteFile(dest, []byte("synthetic blocker"), 0600))
			if fatal {
				trigger := `CREATE TRIGGER fail_attachment BEFORE INSERT ON attachments BEGIN SELECT RAISE(ABORT, 'synthetic archive failure'); END`
				if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
					trigger = `CREATE FUNCTION fail_attachment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic archive failure'; END $$; CREATE TRIGGER fail_attachment BEFORE INSERT ON attachments FOR EACH ROW EXECUTE FUNCTION fail_attachment()`
				}
				_, err = st.DB().ExecContext(t.Context(), trigger)
				require.NoError(t, err)
			}
			summary, err := client.Import(t.Context(), st, source)
			require.ErrorIs(t, err, ErrAttachmentImport)
			if fatal {
				require.ErrorContains(t, err, "synthetic archive failure")
				assert.Equal(t, 1, summary.Errors())
			} else {
				assert.Equal(t, 2, summary.Errors())
			}
		})
	}
}

// Not parallel: CancelAfterCommit replaces the process-wide slog default.
func TestImportCanceledAfterSaveKeepsMessagesSearchable(t *testing.T) {
	require := require.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000, 'savedmarker'), (725760001, 'savedmarker'), (725760002, 'savedmarker')`)
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() && !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(st.DB().QueryRowContext(context.WithoutCancel(t.Context()), `SELECT COUNT(*) FROM messages`).Scan(&count))
		return count > 0
	})
	_, err = client.Import(ctx, st, src.ID)
	require.ErrorIs(err, context.Canceled)
	ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"savedmarker"}}, 10)
	require.NoError(err)
	require.Len(ids, 3)
}

func TestImportIndexesMessageBodies(t *testing.T) {
	for _, tt := range []struct {
		name string
		text any
		term string
	}{
		{name: "incoming SMS", text: strings.Repeat("padding ", 20) + "oldmarker", term: "oldmarker"},
		{name: "NULL", term: "peer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := t.Context()
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text,cache_has_attachments) VALUES (725760000, ?, 1)`, tt.text)
			require.NoError(err)
			client, err := NewClient(t.Context(), path)
			require.NoError(err)
			t.Cleanup(func() { _ = client.Close() })
			st := testutil.NewTestStore(t)
			if !st.FTS5Available() {
				t.Skip("FTS5 not available")
			}
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(err)
			summary, err := client.Import(ctx, st, src.ID)
			require.NoError(err)
			assert.Equal(1, summary.MessagesImported)
			assert.Zero(summary.Skipped)
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), src.ID).Scan(&id))
			ids, total, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{tt.term}}, 10)
			require.NoError(err)
			assert.Equal(int64(1), total)
			assert.Equal([]int64{id}, ids)
			if tt.text == nil {
				return
			}
			_, err = st.RebuildFTSContext(t.Context(), nil)
			require.NoError(err)
			_, err = db.ExecContext(t.Context(), `UPDATE message SET text = ?`, strings.Repeat("padding ", 20)+"newmarker")
			require.NoError(err)
			_, err = client.Import(ctx, st, src.ID)
			require.NoError(err)
			ids, total, err = st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"newmarker"}}, 10)
			require.NoError(err)
			assert.Equal(int64(1), total)
			assert.Equal([]int64{id}, ids)
			ids, total, err = st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"oldmarker"}}, 10)
			require.NoError(err)
			assert.Zero(total)
			assert.Empty(ids)
		})
	}
}

func TestImportPreservesArchivedBodyWhenAttributedBodyCannotBeDecoded(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	const originalBody = "Synthetic archived body oldmarker"
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000, ?)`, originalBody)
	require.NoError(err)
	var logs bytes.Buffer
	client, err := NewClient(t.Context(), path, WithImessageLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	summary, err := client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesImported)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&id))

	_, err = db.ExecContext(t.Context(), `UPDATE message SET text = NULL, attributedBody = ? WHERE ROWID = 1`, []byte("not a valid attributed body"))
	require.NoError(err)
	summary, err = client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesImported)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal(originalBody, body)
	ids, total, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"oldmarker"}}, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	assert.Equal([]int64{id}, ids)
	assert.Equal(1, summary.BodiesUndecoded)
	assert.Contains(logs.String(), `level=WARN msg="failed to decode attributed body" rowid=1 archived_text_kept=true`)
}

func TestArchivedMessageBodyKeepsAttachmentMarkers(t *testing.T) {
	assert.Equal(t, "\uFFFC", archivedMessageBody([]byte(`{"body":"\uFFFC"}`), ""))
}

func TestArchivedMessageBodyKeepsStoredTextOnMismatch(t *testing.T) {
	const stored = "A\ufffdB"
	assert.Equal(t, stored, archivedMessageBody([]byte(`{"body":"A\u0000C"}`), stored))
	assert.Equal(t, stored, archivedMessageBody([]byte(`{"body":"A\u0000B"`), stored))
}

func TestImportUTF16AttributedBody(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	withNUL := makeStreamtypedBlob("\xfe\xff\x00A\x00\x00\x00B\x00 \x00a\x00m\x00b\x00e\x00r")
	invalid := makeStreamtypedBlob("\xfe\xff\xdc\x00")
	// Synthetic 0x83 length includes the BOM and the surrogate pair in "Orbit🚀".
	repaired := []byte(streamtypedPrefix + "\x83\x10\x00\x00\x00\x00\x00\x00\x00" +
		"\xff\xfeO\x00r\x00b\x00i\x00t\x00\x3d\xd8\x80\xde\x86")
	_, err := db.ExecContext(ctx, `INSERT INTO message (date, service, attributedBody)
		VALUES (725760000, 'iMessage', ?)`, withNUL)
	require.NoError(err)
	client, err := NewClient(ctx, path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	checkImport := func(blob []byte, original, projected, term string, unreadable, updated int) {
		t.Helper()
		summary, err := client.Import(ctx, st, src.ID)
		require.NoError(err)
		assert.Equal(1, summary.MessagesImported)
		assert.Equal(updated, summary.MessagesUpdated)
		assert.Equal(unreadable, summary.BodiesUndecoded)
		assert.Equal(unreadable, summary.Errors())
		require.Len(summary.Unreadable, unreadable)
		if unreadable > 0 {
			assert.Equal(int64(1), summary.Unreadable[0].RowID)
		}

		stored, err := st.StoredMessagesContext(ctx, src.ID, rawFormatIMessage, []string{"1"})
		require.NoError(err)
		msg := stored["1"]
		body, err := st.GetMessageBodyText(ctx, msg.ID)
		require.NoError(err)
		assert.Equal(projected, body)
		assert.Equal(projected, msg.Snippet.String)
		assert.Equal(int64(len(projected)), msg.SizeEstimate)
		var raw struct {
			Body           string `json:"body"`
			AttributedBody []byte `json:"attributed_body"`
		}
		require.NoError(json.Unmarshal(msg.Raw, &raw))
		assert.Equal(original, raw.Body)
		assert.Equal(blob, raw.AttributedBody)
		ids, _, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{term}}, 10)
		require.NoError(err)
		assert.Equal([]int64{msg.ID}, ids)
	}

	const original, projected = "A\x00B amber", "A\ufffdB amber"
	checkImport(withNUL, original, projected, "amber", 0, 0)
	checkImport(withNUL, original, projected, "amber", 0, 0)
	_, err = db.ExecContext(ctx, `UPDATE message SET attributedBody = ? WHERE ROWID = 1`, invalid)
	require.NoError(err)
	checkImport(invalid, original, projected, "amber", 1, 1)
	checkImport(invalid, original, projected, "amber", 1, 0)
	_, err = db.ExecContext(ctx, `UPDATE message SET attributedBody = ? WHERE ROWID = 1`, repaired)
	require.NoError(err)
	checkImport(repaired, "Orbit🚀", "Orbit🚀", "orbit", 0, 1)
	checkImport(repaired, "Orbit🚀", "Orbit🚀", "orbit", 0, 0)
	ids, _, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"amber"}}, 10)
	require.NoError(err)
	assert.Empty(ids)
}

func TestImportRepairsTruncatedLongAttributedBody(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	full := strings.Repeat("é", 146) + " tailmarker."
	// 0x0130 is the 304-byte length; earlier releases read only its low byte, 48.
	blob := []byte(streamtypedPrefix + "\x81\x30\x01" + full + "\x86")
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,attributedBody) VALUES (725760000, ?)`, blob)
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	_, err = client.Import(ctx, st, src.ID)
	require.NoError(err)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), src.ID).Scan(&id))
	require.NoError(st.UpsertMessageBody(id, sql.NullString{String: full[:48], Valid: true}, sql.NullString{}))

	summary, err := client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Zero(summary.BodiesUndecoded)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal(full, body)
	ids, _, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"tailmarker"}}, 10)
	require.NoError(err)
	assert.Equal([]int64{id}, ids)
}

func TestImportFTSFailureContinues(t *testing.T) {
	testutil.SkipIfPostgres(t, "drops the SQLite FTS5 table")
	assert, require := assert.New(t), require.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000, 'Synthetic body'), (725760001, 'Subsequent body')`)
	require.NoError(err)
	var logs bytes.Buffer
	client, err := NewClient(t.Context(), path, WithImessageLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE messages_fts`)
	require.NoError(err)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, summary.MessagesImported)
	assert.Zero(summary.Skipped)
	assert.Contains(logs.String(), "failed to index message for search")
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), src.ID).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Synthetic body", body)
	raw, err := st.GetMessageRaw(id)
	require.NoError(err)
	assert.NotEmpty(raw)
	var recipients, labels int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE message_id = ?`, id).Scan(&recipients))
	assert.Equal(2, recipients)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels WHERE message_id = ?`, id).Scan(&labels))
	assert.Equal(1, labels)
}

func TestReceivedMessageActivity(t *testing.T) {
	for _, tc := range []struct {
		owner, guid string
		want        activityrecord.Direction
	}{
		{"+12025550100", "any;-;peer", activityrecord.DirectionInbound},
		{"me@example.test", "any;-;peer", activityrecord.DirectionInbound},
		{"", "any;-;peer", activityrecord.DirectionInbound},
		{"", "any;+;group", activityrecord.DirectionObserved},
	} {
		t.Run(tc.owner+tc.guid, func(t *testing.T) {
			f := newChatFixture(t)
			f.addChatMessage(t, 1)
			_, err := f.chat.ExecContext(t.Context(), "INSERT INTO chat VALUES (?, '', 'peer')", tc.guid)
			require.NoError(t, err)
			_, err = f.chat.ExecContext(t.Context(), "INSERT INTO chat_message_join VALUES (1,1); INSERT INTO chat_handle_join VALUES (1,1)")
			require.NoError(t, err)
			f.importChat(t, f.client(t, WithOwnerHandle(tc.owner)))
			candidates, err := activityrepo.New(f.st).ScanAllActivityCandidatesContext(t.Context(), 0, 10)
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			assert.Equal(t, tc.want, activityrecord.Classify(candidates[0], 0).Direction)
			ids, err := f.st.ListAccountIdentities(f.srcID)
			require.NoError(t, err)
			if tc.owner == "" {
				assert.Empty(t, ids)
			} else {
				require.Len(t, ids, 1)
				assert.Equal(t, tc.owner, ids[0].Address)
			}
		})
	}
}

func TestGroupReimportUsesConfirmedHandle(t *testing.T) {
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO chat VALUES ('any;+;group', '', 'group');
		INSERT INTO chat_message_join VALUES (1,1); INSERT INTO chat_handle_join VALUES (1,1)`)
	require.NoError(t, err)
	f.importChat(t, f.client(t, WithOwnerHandle("me@example.test")))
	f.importChat(t, f.client(t))
	assert.Equal(t, activityrecord.DirectionInbound, testutil.MessageDirection(t, f.st, "message 1"))
}

func TestMissingChatDoesNotInferRecipient(t *testing.T) {
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	f.importChat(t, f.client(t))
	assert.Equal(t, activityrecord.DirectionObserved, testutil.MessageDirection(t, f.st, "message 1"))
}

func TestReimportRepairsReceivedActivity(t *testing.T) {
	ctx := t.Context()
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	_, err := f.chat.ExecContext(ctx, `INSERT INTO chat VALUES ('any;-;peer', '', 'peer');
		INSERT INTO chat_message_join VALUES (1,1); INSERT INTO chat_handle_join VALUES (1,1)`)
	require.NoError(t, err)
	f.importChat(t, f.client(t))
	projector, err := activity.NewProjector(activityrepo.New(f.st), activity.Options{})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)
	// Restore the earlier projection and simulate opening the old archive.
	_, err = f.st.DB().ExecContext(ctx, "UPDATE activity_events SET direction = 'observed', owner_source_id = NULL")
	require.NoError(t, err)
	_, err = f.st.DB().ExecContext(ctx, "DELETE FROM applied_migrations WHERE name = 'apple_direct_activity'")
	require.NoError(t, err)
	require.NoError(t, f.st.InitSchema())
	f.importChat(t, f.client(t))
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)
	var direction string
	require.NoError(t, f.st.DB().QueryRowContext(ctx, "SELECT direction FROM activity_events").Scan(&direction))
	assert.Equal(t, "inbound", direction)
}

func TestImportIgnoresOwnerName(t *testing.T) {
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	_, err := f.chat.ExecContext(t.Context(), "UPDATE message SET is_from_me=1")
	require.NoError(t, err)
	f.importChat(t, f.client(t, WithOwnerHandle("Rod")))
	var missing bool
	require.NoError(t, f.st.DB().QueryRowContext(t.Context(), "SELECT sender_id IS NULL FROM messages").Scan(&missing))
	assert.True(t, missing)
}

func TestImportShortCodeAndNamedSenders(t *testing.T) {
	for _, handle := range []string{"72404", "ParcelDesk"} {
		t.Run(handle, func(t *testing.T) {
			ctx := t.Context()
			f := newChatFixture(t)
			f.addChatMessage(t, 1)
			_, err := f.chat.ExecContext(ctx, "UPDATE handle SET id=?", handle)
			require.NoError(t, err)
			_, err = f.chat.ExecContext(ctx, `INSERT INTO chat SELECT 'SMS;-;' || id, '', id FROM handle;
				INSERT INTO chat_message_join VALUES (1,1);
				INSERT INTO chat_handle_join VALUES (1,1);`)
			require.NoError(t, err)
			var dialect querydialect.Dialect = querydialect.SQLite{}
			if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
				dialect = querydialect.PostgreSQL{}
			}
			engine := query.NewEngineWithDialect(f.st.DB(), dialect)
			for range 2 {
				f.importChat(t, f.client(t))

				var messageID int64
				var name string
				require.NoError(t, f.st.DB().QueryRowContext(ctx, f.st.Rebind(`
				SELECT m.id, p.display_name FROM messages m
				JOIN participants p ON p.id=m.sender_id
				JOIN conversation_participants cp ON cp.conversation_id=m.conversation_id AND cp.participant_id=p.id
				WHERE m.source_id=?`), f.srcID).Scan(&messageID, &name))
				assert.Equal(t, handle, name)

				rows, err := engine.TextAggregate(ctx, query.TextViewContactNames, query.TextAggregateOptions{})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, handle, rows[0].Key)
				assert.Equal(t, int64(1), rows[0].Count)

				ids, _, err := f.st.SearchMessageIDsQueryContext(ctx, search.Parse("from:"+handle), 10)
				require.NoError(t, err)
				assert.Equal(t, []int64{messageID}, ids)
			}
		})
	}
}

func TestImportEmailHandlesKeepSourceEvidenceAndRecipientAddresses(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (?,?)`, 725760000, "Synthetic email handle message")
	requirements.NoError(err)
	client, err := NewClient(t.Context(), path, WithOwnerHandle("owner@example.test"))
	requirements.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("apple_messages", "synthetic-email-handles")
	requirements.NoError(err)
	preexisting, err := st.EnsureParticipantsBatch(t.Context(), []internalmime.Address{{Email: "peer@example.test"}})
	requirements.NoError(err)
	preexistingPeerID := preexisting["peer@example.test"]
	requirements.NotZero(preexistingPeerID)

	for range 2 {
		summary, err := client.Import(t.Context(), st, source.ID)
		requirements.NoError(err)
		assertions.Equal(1, summary.MessagesImported)
	}

	var peerID, messageID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM participants WHERE email_address=?`), "peer@example.test").Scan(&peerID))
	assertions.Equal(preexistingPeerID, peerID,
		"native import must recover provenance for participant rows created by an older import")
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_id=? AND source_message_id='1'`), source.ID).Scan(&messageID))
	var fromEmail string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT email_address
		FROM message_recipients WHERE message_id=? AND recipient_type='from' AND participant_id=?`),
		messageID, peerID).Scan(&fromEmail))
	assertions.Equal("peer@example.test", fromEmail,
		"native message recipients must retain the exact email envelope address")
	var ownerEmail string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT email_address
		FROM message_recipients WHERE message_id=? AND recipient_type='to'`), messageID).Scan(&ownerEmail))
	assertions.Equal("owner@example.test", ownerEmail)

	observations, err := st.ListParticipantObservationsContext(t.Context(), peerID, true)
	requirements.NoError(err)
	requirements.Len(observations, 1,
		"reimporting the same native handle must reuse its source-qualified email evidence")
	assertions.NotNil(observations[0].SourceID)
	assertions.Equal(source.ID, *observations[0].SourceID)
	requirements.NotNil(observations[0].Envelope.SourceRef)
	assertions.Contains(*observations[0].Envelope.SourceRef, "imessage:handle:")

	chatSource, err := st.GetOrCreateSource("beeper", "synthetic-cold-email-evidence")
	requirements.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chatSource.ID, "cold-room", "Cold room")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(t.Context(), chatSource.ID, "cold-room", conversationpolicy.Cold))
	requirements.NoError(st.EnsureConversationParticipantContext(t.Context(), room, peerID, "member"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_recipients
		SET email_address=NULL WHERE participant_id=?`), peerID)
	requirements.NoError(err)
	var eligible bool
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT `+
		store.FullParticipantValueWhere("p.id", "'email'", "p.email_address")+
		` FROM participants p WHERE p.id=?`), peerID).Scan(&eligible))
	assertions.True(eligible,
		"the independently imported iMessage observation must keep the email eligible after a Cold chat is linked")
}

func TestImportInvalidDatesRetainsMessages(t *testing.T) {
	cases := []struct {
		name        string
		date        int64
		text        any
		attributed  []byte
		attachments int
		wantBody    string
	}{
		{name: "minimum sentinel with body", date: math.MinInt64, text: "Synthetic message", wantBody: "Synthetic message"},
		{name: "maximum sentinel attributed body", date: math.MaxInt64, attributed: []byte("\x04\x0bstreamtyped\x84\x01+\x09Synthetic"), wantBody: "Synthetic"},
		{name: "empty placeholder", date: math.MinInt64},
		{name: "attachment only", date: math.MaxInt64, attachments: 1},
		{name: "zero timestamp", date: 0, text: "No date", wantBody: "No date"},
		{name: "calendar overflow", date: 252423993600, text: "No date", wantBody: "No date"},
		{name: "calendar underflow", date: -63113904001},
		{name: "Go zero instant", date: -63113904000},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := t.Context()
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text,attributedBody,cache_has_attachments) VALUES (?,?,?,?)`, tt.date, tt.text, tt.attributed, tt.attachments)
			require.NoError(err)
			c, err := NewClient(t.Context(), path)
			require.NoError(err)
			t.Cleanup(func() { _ = c.Close() })
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(err)
			var originalID int64
			for run := range 2 {
				summary, err := c.Import(ctx, st, src.ID)
				require.NoError(err)
				assert.Equal(1, summary.MessagesImported)
				wantDatesCleared := 0
				if run == 1 {
					wantDatesCleared = 1
				}
				assert.Equal(wantDatesCleared, summary.DatesCleared)
				assert.Zero(summary.Skipped)
				var id int64
				var sent, internal sql.NullTime
				var hasAttachments bool
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id,sent_at,internal_date,has_attachments FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&id, &sent, &internal, &hasAttachments))
				assert.False(sent.Valid)
				assert.False(internal.Valid)
				assert.Equal(tt.attachments != 0, hasAttachments)
				if run == 0 {
					originalID = id
				} else {
					assert.Equal(originalID, id)
				}
				raw, err := st.GetMessageRaw(id)
				require.NoError(err)
				var evidence struct {
					Date int64  `json:"date"`
					Body string `json:"body"`
				}
				require.NoError(json.Unmarshal(raw, &evidence))
				assert.Equal(tt.date, evidence.Date)
				assert.Equal(tt.wantBody, evidence.Body)
				if tt.wantBody != "" {
					body, err := st.GetMessageBodyText(t.Context(), id)
					require.NoError(err)
					assert.Equal(tt.wantBody, body)
				}
				var recipients, labels int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM message_recipients WHERE message_id = ?`), id).Scan(&recipients))
				assert.Equal(2, recipients)
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM message_labels WHERE message_id = ?`), id).Scan(&labels))
				assert.Equal(1, labels)
				if run == 0 {
					// Reproduce a previously poisoned archive row; an unfiltered rerun must clear it.
					badDate := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
					_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at = ?,internal_date = ? WHERE id = ?`), badDate, badDate, id)
					require.NoError(err)
				}
			}
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
			assert.Equal(1, count)
		})
	}
}

func TestImportDateFilters(t *testing.T) {
	cutoff := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)
	after := time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC)
	before := time.Date(2017, 6, 1, 0, 0, 0, 0, time.UTC)
	dates := []int64{
		timeToAppleTimestamp(time.Date(2014, 1, 1, 0, 0, 0, 0, time.UTC), false),
		timeToAppleTimestamp(time.Date(2014, 6, 1, 0, 0, 0, 0, time.UTC), true),
		timeToAppleTimestamp(time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC), false),
		timeToAppleTimestamp(time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC), true),
		0, math.MinInt64, math.MaxInt64, 252_423_993_600, -63_113_904_000,
	}
	for _, tt := range []struct {
		name      string
		opts      []ClientOption
		importIDs []string
	}{
		{"mixed after", []ClientOption{WithAfterDate(cutoff)}, []string{"3", "4"}},
		{"mixed before", []ClientOption{WithBeforeDate(cutoff)}, []string{"1", "2"}},
		{"both cutoffs", []ClientOption{WithAfterDate(after), WithBeforeDate(before)}, []string{"3", "4"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			path, db := testutil.NewIMessageChatDB(t)
			for _, date := range dates {
				_, err := db.ExecContext(ctx, `INSERT INTO message (date,text) VALUES (?, 'Synthetic message')`, date)
				require.NoError(t, err)
			}
			c, err := NewClient(ctx, path, tt.opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			assert.Equal(t, int64(len(tt.importIDs)), c.CountFilteredMessages(ctx))
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(t, err)
			_, err = c.Import(ctx, st, src.ID)
			require.NoError(t, err)
			rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? ORDER BY source_message_id`), src.ID)
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			var ids []string
			for rows.Next() {
				var id string
				require.NoError(t, rows.Scan(&id))
				ids = append(ids, id)
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, tt.importIDs, ids)
		})
	}
}

func TestNewClientDoesNotRequireHomeWhenAttachmentCaptureIsDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves the home directory from USERPROFILE")
	}
	path, _ := testutil.NewIMessageChatDB(t)
	t.Setenv("HOME", "")
	client, err := NewClient(t.Context(), path, WithAttachments("", "", attachmentpolicy.Policy{}))
	require.NoError(t, err)
	require.NoError(t, client.Close())
}

func TestImportClearsSearchIndexWhenMessageTextIsRemoved(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000, 'Synthetic oldmarker body')`)
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	summary, err := client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesImported)
	var id int64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), src.ID).Scan(&id))
	ids, total, err := st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"oldmarker"}}, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	assert.Equal([]int64{id}, ids)

	_, err = db.ExecContext(t.Context(), `UPDATE message SET text = NULL`)
	require.NoError(err)
	summary, err = client.Import(ctx, st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesImported)
	assert.Equal(1, summary.MessagesUpdated)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Empty(body)
	ids, total, err = st.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"oldmarker"}}, 10)
	require.NoError(err)
	assert.Zero(total)
	assert.Empty(ids)
}

func TestImportCancellationIsNotAnAttachmentFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, st, source := importOnlyFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	// The source attachment query runs after the message commit has returned.
	// Cancel there so the archive driver's commit cannot race the cancellation.
	c.db.SetMaxOpenConns(1)
	conn, err := c.db.Conn(t.Context())
	require.NoError(err)
	require.NoError(conn.Raw(func(raw any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(raw)
		require.True(ok)
		sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
			if action == sqlite3.SQLITE_READ && table == "attachment" {
				cancel()
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(conn.Close())
	summary, err := c.Import(ctx, st, source)
	require.ErrorIs(err, context.Canceled)
	require.NotErrorIs(err, ErrAttachmentImport)
	assert.Equal(1, summary.MessagesAdded)
	assert.Equal(summary.MessagesAdded+summary.MessagesUpdated, summary.MessagesImported)
	assert.Zero(summary.AttachmentFailures)
	var messages, attachments int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachments))
	assert.Equal(1, messages)
	assert.Zero(attachments)
}

func TestImportRerunWritesOnlyChanges(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'one'), (725760001,'two'), (725760002,'three')`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(3, first.MessagesAdded)
	// Pin a past modification time so even same-tick rewrites are observable.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET last_modified = '2020-01-01 00:00:00'`)
	require.NoError(err)
	var before, after time.Time
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT last_modified FROM messages ORDER BY last_modified DESC LIMIT 1`).Scan(&before))
	idle, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Zero(idle.MessagesAdded)
	assert.Zero(idle.MessagesUpdated)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT last_modified FROM messages ORDER BY last_modified DESC LIMIT 1`).Scan(&after))
	assert.Equal(before, after)
	_, err = db.ExecContext(t.Context(), `UPDATE message SET text = 'edited' WHERE ROWID = 2;
 INSERT INTO message (date,text) VALUES (723168000,'late arrival')`)
	require.NoError(err)
	edited, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, edited.MessagesAdded)
	assert.Equal(1, edited.MessagesUpdated)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = (SELECT id FROM messages WHERE source_id = ? AND source_message_id = '2')`), src.ID).Scan(&body))
	assert.Equal("edited", body)
}

func addRevisionColumns(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
		ALTER TABLE message ADD COLUMN date_edited INTEGER;
		ALTER TABLE message ADD COLUMN date_retracted INTEGER;
		ALTER TABLE message ADD COLUMN message_summary_info BLOB`)
	require.NoError(t, err)
}

func revisionFixture(t *testing.T) (*sql.DB, *store.Store, func() *ImportSummary) {
	t.Helper()
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(ctx, `INSERT INTO message (date, service, text) VALUES (725760000, 'iMessage', 'archived')`)
	require.NoError(t, err)
	client, err := NewClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	return db, st, func() *ImportSummary {
		t.Helper()
		summary, err := client.Import(ctx, st, src.ID)
		require.NoError(t, err)
		require.Equal(t, 1, summary.MessagesImported)
		return summary
	}
}

func TestImportRevisionOnlyRerun(t *testing.T) {
	ctx := t.Context()
	db, st, run := revisionFixture(t)
	require.Equal(t, 1, run().MessagesAdded)
	addRevisionColumns(t, db)
	assert.Zero(t, run().MessagesUpdated)

	// Absent and NULL columns must also match archives written before revision support.
	var id int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages`).Scan(&id))
	raw, err := st.GetMessageRawContext(ctx, id)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	assert.NotContains(t, fields, "date_edited")
	assert.NotContains(t, fields, "date_retracted")
	assert.NotContains(t, fields, "message_summary_info")

	blob := revisionBlob(t, originalParts{"0": {"lo": 0, "le": 8}}, editHistory{"0": {{"t": makeStreamtypedBlob("archived")}}})
	_, err = db.ExecContext(ctx, `UPDATE message SET message_summary_info = ?`, blob)
	require.NoError(t, err)
	updated := run()
	assert.Equal(t, 1, updated.MessagesUpdated)
	assert.Zero(t, updated.BodiesUndecoded)
	var edited bool
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT is_edited FROM messages`).Scan(&edited))
	assert.True(t, edited)
	assert.Zero(t, run().MessagesUpdated)

	_, err = db.ExecContext(ctx, `UPDATE message SET date_edited = 123, date_retracted = 456`)
	require.NoError(t, err)
	assert.Equal(t, 1, run().MessagesUpdated)
	raw, err = st.GetMessageRawContext(ctx, id)
	require.NoError(t, err)
	var evidence struct {
		Edited    int64  `json:"date_edited"`
		Retracted int64  `json:"date_retracted"`
		Summary   []byte `json:"message_summary_info"`
		Body      string `json:"body"`
	}
	require.NoError(t, json.Unmarshal(raw, &evidence))
	assert.Equal(t, int64(123), evidence.Edited)
	assert.Equal(t, int64(456), evidence.Retracted)
	assert.Equal(t, blob, evidence.Summary)
	assert.Equal(t, "archived", evidence.Body)
}

func TestImportRetractionDateAlone(t *testing.T) {
	ctx := t.Context()
	db, st, run := revisionFixture(t)
	require.Equal(t, 1, run().MessagesAdded)
	addRevisionColumns(t, db)
	_, err := db.ExecContext(ctx, `UPDATE message SET date_retracted = 456`)
	require.NoError(t, err)
	assert.Equal(t, 1, run().MessagesUpdated)
	var id int64
	var edited bool
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id, is_edited FROM messages`).Scan(&id, &edited))
	assert.False(t, edited)
	body, err := st.GetMessageBodyText(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "archived", body)

	// A missing edit column must not hide the retraction date.
	_, err = db.ExecContext(ctx, `ALTER TABLE message DROP COLUMN date_edited`)
	require.NoError(t, err)
	assert.Zero(t, run().MessagesUpdated)
}

func TestImportRevisionText(t *testing.T) {
	parts := originalParts{"0": {"lo": 0, "le": 3}, "1": {"lo": 3, "le": 6}}
	replace := editHistory{"0": {{"t": makeStreamtypedBlob("new")}}}
	edit := revisionBlob(t, parts, replace)
	mixed := revisionBlob(t, originalParts{
		"0": {"lo": 0, "le": 2}, "1": {"lo": 2, "le": 3}, "2": {"lo": 5, "le": 6},
	}, replace, 1)
	recoverable := revisionBlob(t, parts, editHistory{"1": replace["0"]}, 0)
	bad := revisionBlob(t, parts, editHistory{"0": {{"t": []byte("invalid")}}})
	partial := revisionBlob(t, parts, nil, 0)
	full := revisionBlob(t, parts, nil, 0, 1)
	current := makeAttributedBodyBlob("current")
	unverified := makeAttributedBodyBlob("unverified")
	for _, tc := range []struct {
		name             string
		text             any
		attributed, blob []byte
		dateEdited       int64
		archived, edited bool
		wantSnippet      string
		want             string
		unreadable       int
	}{
		{name: "attachment only", text: "\uFFFC"},
		{name: "multiple attachments", attributed: makeAttributedBodyBlob("\uFFFC\n\uFFFC")},
		{name: "caption", wantSnippet: "see here", text: "see \uFFFC here", want: "see \uFFFC here"},
		{name: "edit without date", edited: true, text: "oldmarker", blob: edit, want: "newmarker"},
		{name: "edit and retraction at UTF-16 offsets", edited: true, text: "😀oldmarker", blob: mixed, archived: true, want: "newmarker"},
		{name: "partial retraction", edited: true, text: "oldmarker", blob: partial, want: "marker"},
		{name: "current attributed body", edited: true, attributed: current, blob: partial, want: "current"},
		{name: "empty edited text", edited: true, text: "", attributed: current, blob: edit, want: "current"},
		{name: "empty unedited text", text: "", attributed: current},
		{name: "valid edit with both bodies", edited: true, text: "oldmarker", attributed: unverified, blob: edit, want: "newmarker"},
		{name: "invalid edit with both bodies", edited: true, text: "oldmarker", attributed: unverified, blob: bad, archived: true, want: "archived", unreadable: 1},
		{name: "unreadable body with complete edits", edited: true, attributed: []byte("invalid"), blob: recoverable, archived: true, want: "new"},
		{name: "unreadable body with incomplete edits", edited: true, attributed: []byte("invalid"), blob: edit, archived: true, want: "archived", unreadable: 1},
		{name: "invalid edit without date", edited: true, text: "oldmarker", blob: bad, archived: true, want: "archived", unreadable: 1},
		{name: "invalid edit on first import", edited: true, text: "oldmarker", blob: bad, unreadable: 1},
		{name: "dated without revisions", edited: true, text: "oldmarker", blob: revisionBlob(t, parts, nil), dateEdited: 1, archived: true, want: "archived", unreadable: 1},
		{name: "date only", edited: true, text: "oldmarker", dateEdited: 1, unreadable: 1},
		{name: "unrelated summary", text: "oldmarker", blob: revisionBlob(t, parts, nil), want: "oldmarker"},
		{name: "retracted plain text", edited: true, text: "oldmarker", blob: full, archived: true},
		{name: "retracted attributed body", edited: true, attributed: makeStreamtypedBlob("oldmarker"), blob: full, archived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, st, run := revisionFixture(t)
			addRevisionColumns(t, db)
			if tc.archived {
				require.Equal(t, 1, run().MessagesAdded)
			}
			_, err := db.ExecContext(ctx, `UPDATE message SET text = ?, attributedBody = ?, message_summary_info = ?, date_edited = ?`,
				tc.text, tc.attributed, tc.blob, tc.dateEdited)
			require.NoError(t, err)
			summary := run()
			assert.Equal(t, tc.unreadable, summary.BodiesUndecoded)
			assert.Len(t, summary.Unreadable, tc.unreadable)
			var id int64
			var edited bool
			var snippet sql.NullString
			require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id, is_edited, snippet FROM messages`).Scan(&id, &edited, &snippet))
			assert.Equal(t, tc.edited, edited)
			if tc.wantSnippet != "" {
				assert.Equal(t, tc.wantSnippet, snippet.String)
			} else {
				assert.Equal(t, tc.want, snippet.String)
			}
			body, err := st.GetMessageBodyText(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, tc.want, body)
		})
	}
}

func TestImportRCS(t *testing.T) {
	ctx := t.Context()
	db, st, run := revisionFixture(t)
	_, err := db.ExecContext(ctx, `UPDATE message SET service = 'RCS'`)
	require.NoError(t, err)
	require.Equal(t, 1, run().MessagesAdded)
	var id, sourceID int64
	var typ string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id, source_id, message_type FROM messages`).Scan(&id, &sourceID, &typ))
	assert.Equal(t, "rcs", typ)
	rcs, err := st.EnsureLabel(ctx, sourceID, "RCS", "RCS", "user")
	require.NoError(t, err)
	labels, err := st.MessageLabelIDsContext(ctx, id)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{rcs}, labels)

	// Recreate an older import with the correct raw service but the wrong type and label.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET message_type = 'imessage' WHERE id = ?`), id)
	require.NoError(t, err)
	require.NoError(t, st.RemoveMessageLabels(ctx, id, []int64{rcs}))
	old, err := st.EnsureLabel(ctx, sourceID, "iMessage", "iMessage", "user")
	require.NoError(t, err)
	require.NoError(t, st.LinkMessageLabel(ctx, id, old))
	custom, err := st.EnsureLabel(ctx, sourceID, "custom", "custom", "user")
	require.NoError(t, err)
	require.NoError(t, st.LinkMessageLabel(ctx, id, custom))
	assert.Equal(t, 1, run().MessagesUpdated)
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT message_type FROM messages WHERE id = ?`), id).Scan(&typ))
	assert.Equal(t, "rcs", typ)
	labels, err = st.MessageLabelIDsContext(ctx, id)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{rcs, custom}, labels)
	assert.Zero(t, run().MessagesUpdated)

	sms, err := st.EnsureLabel(ctx, sourceID, "SMS", "SMS", "user")
	require.NoError(t, err)
	for _, change := range []struct {
		service string
		label   int64
	}{{"SMS", sms}, {"RCS", rcs}} {
		_, err = db.ExecContext(ctx, `UPDATE message SET service = ?`, change.service)
		require.NoError(t, err)
		require.Equal(t, 1, run().MessagesUpdated)
		labels, err = st.MessageLabelIDsContext(ctx, id)
		require.NoError(t, err)
		assert.ElementsMatch(t, []int64{change.label, custom}, labels)
	}
}

func TestImportRepairsMissingProviderLabel(t *testing.T) {
	for _, service := range []string{"iMessage", "SMS"} {
		t.Run(service, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text,service) VALUES (725760000,'hello',?)`, service)
			require.NoError(err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(err)
			client, err := NewClient(t.Context(), path)
			require.NoError(err)
			t.Cleanup(func() { _ = client.Close() })
			_, err = client.Import(t.Context(), st, src.ID)
			require.NoError(err)
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), src.ID).Scan(&id))
			provider, err := st.EnsureLabel(t.Context(), src.ID, service, service, "user")
			require.NoError(err)
			custom, err := st.EnsureLabel(t.Context(), src.ID, "custom", "custom", "user")
			require.NoError(err)
			require.NoError(st.LinkMessageLabel(t.Context(), id, custom))
			// Older imports committed body and raw data before linking the provider label.
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_labels WHERE message_id = ? AND label_id = ?`), id, provider)
			require.NoError(err)
			summary, err := client.Import(t.Context(), st, src.ID)
			require.NoError(err)
			labels, err := st.MessageLabelIDsContext(t.Context(), id)
			require.NoError(err)
			assert.ElementsMatch([]int64{custom, provider}, labels)
			assert.Equal(1, summary.MessagesUpdated)
			idle, err := client.Import(t.Context(), st, src.ID)
			require.NoError(err)
			assert.Zero(idle.MessagesUpdated)
		})
	}
}

func TestImportLimitAdvancesPastDuplicateChatRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'one'), (725760001,'two'), (725760002,'three');
		INSERT INTO chat (guid) VALUES ('any;-;one'), ('any;-;two');
		INSERT INTO chat_message_join VALUES (1,1), (2,1)`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	client, err := NewClient(t.Context(), path, WithLimit(2))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, summary.MessagesAdded)
	var count int
	var lastID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*), MAX(source_message_id) FROM messages WHERE source_id = ?`), src.ID).Scan(&count, &lastID))
	assert.Equal(2, count)
	assert.Equal("2", lastID)
}

func TestImportMultipleChatAssociationsStayStable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'shared');
		INSERT INTO chat (guid) VALUES ('any;-;one'), ('any;-;two');
		INSERT INTO chat_message_join VALUES (1,1), (2,1)`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, first.MessagesAdded)
	assert.Zero(first.MessagesUpdated)
	for _, pageSize := range []int{client.pageSize, 1} {
		client.pageSize = pageSize
		idle, err := client.Import(t.Context(), st, src.ID)
		require.NoError(err)
		assert.Zero(idle.MessagesAdded)
		assert.Zero(idle.MessagesUpdated, "page size %d", pageSize)
	}
}

func TestImportFailedRecipientResolutionPreservesArchive(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	for _, tt := range []struct {
		name          string
		isFromMe      int
		recipientType string
		failOwner     bool
	}{
		{name: "outgoing", isFromMe: 1, recipientType: "to"},
		{name: "incoming", isFromMe: 0, recipientType: "from"},
		{name: "default owner", isFromMe: 0, recipientType: "to", failOwner: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text,is_from_me) VALUES (725760000,'message',?);
 INSERT INTO chat VALUES ('any;-;synthetic', '', 'peer@example.test');
 INSERT INTO chat_message_join VALUES (1,1);
 INSERT INTO chat_handle_join VALUES (1,1)`, tt.isFromMe)
			require.NoError(err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(err)
			client, err := NewClient(t.Context(), path)
			require.NoError(err)
			t.Cleanup(func() { _ = client.Close() })
			if tt.failOwner {
				// Leave the default owner absent so the retry must create it.
				client.ownerHandle = "first@example.test"
			}
			_, err = client.Import(t.Context(), st, src.ID)
			require.NoError(err)
			query := `SELECT p.email_address FROM message_recipients r JOIN participants p ON p.id = r.participant_id WHERE r.recipient_type = ?`
			var recipient string
			require.NoError(st.DB().QueryRowContext(t.Context(), query, tt.recipientType).Scan(&recipient))
			originalRecipient := "peer@example.test"
			if tt.failOwner {
				originalRecipient = "first@example.test"
				_, err = st.RemoveAccountIdentity(src.ID, originalRecipient)
				require.NoError(err)
				client.ownerHandle = ""
			}
			require.Equal(originalRecipient, recipient)
			_, err = db.ExecContext(t.Context(), `UPDATE handle SET id = 'new-peer@example.test'`)
			require.NoError(err)
			trigger := `CREATE TRIGGER fail_participant BEFORE INSERT ON participants WHEN NEW.email_address = 'new-peer@example.test' BEGIN SELECT RAISE(ABORT, 'synthetic recipient failure'); END`
			if tt.failOwner {
				trigger = `CREATE TRIGGER fail_participant BEFORE INSERT ON participants WHEN NEW.email_address = 'me@imessage.local' BEGIN SELECT RAISE(ABORT, 'synthetic recipient failure'); END`
			}
			_, err = st.DB().ExecContext(t.Context(), trigger)
			require.NoError(err)
			summary, err := client.Import(t.Context(), st, src.ID)
			if tt.failOwner {
				require.ErrorContains(err, "resolve default owner")
			} else {
				require.NoError(err)
				assert.Equal(1, summary.Skipped)
			}
			require.NoError(st.DB().QueryRowContext(t.Context(), query, tt.recipientType).Scan(&recipient))
			assert.Equal(originalRecipient, recipient)
			_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_participant`)
			require.NoError(err)
			retried, err := client.Import(t.Context(), st, src.ID)
			require.NoError(err)
			assert.Zero(retried.Skipped)
			assert.Equal(1, retried.MessagesUpdated)
			require.NoError(st.DB().QueryRowContext(t.Context(), query, tt.recipientType).Scan(&recipient))
			if tt.failOwner {
				assert.Equal("me@imessage.local", recipient)
			} else {
				assert.Equal("new-peer@example.test", recipient)
			}
		})
	}
}

func TestImportOwnerChangeRefreshesRecipients(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'incoming')`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	client.ownerHandle = "owner@example.test"
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesUpdated)
	var recipient string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT p.email_address FROM message_recipients r JOIN participants p ON p.id = r.participant_id WHERE r.recipient_type = 'to'`).Scan(&recipient))
	assert.Equal("owner@example.test", recipient)
	idle, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Zero(idle.MessagesUpdated)
}

func TestImportIgnoresSavedLabelAsOwnerHandle(t *testing.T) {
	require := require.New(t)
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text,is_from_me) VALUES (725760000,'sent',1)`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	require.NoError(st.AddAccountIdentityContext(t.Context(), src.ID, "my-label", "manual"))
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	var sender string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT p.email_address FROM messages m JOIN participants p ON p.id = m.sender_id`).Scan(&sender))
	assert.Equal(t, defaultOwnerEmail, sender)
}

func TestImportChangedMessageRollsBackOnRawFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'original')`)
	require.NoError(err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	label, err := st.EnsureLabel(t.Context(), src.ID, "custom", "custom", "user")
	require.NoError(err)
	require.NoError(st.LinkMessageLabel(t.Context(), id, label))
	_, err = db.ExecContext(t.Context(), `UPDATE message SET text = 'edited'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_raw BEFORE UPDATE ON message_raw BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.Skipped)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("original", body)
	var snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE id = ?`, id).Scan(&snippet))
	assert.Equal("original", snippet)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_raw`)
	require.NoError(err)
	summary, err = client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, summary.MessagesUpdated)
	body, err = st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("edited", body)
	labels, err := st.MessageLabelIDsContext(t.Context(), id)
	require.NoError(err)
	assert.Contains(labels, label)
}

func TestResolveParticipantExistingIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, address, kind, scenario string
	}{
		{"phone primary", "+12025550123", "phone", "primary"},
		{"phone merged alias", "+12025550124", "phone", "merged"},
		{"email merged alias", "alias@example.test", "email", "merged"},
		{"phone ambiguous", "+12025550123", "phone", "ambiguous"},
		{"email ambiguous", "shared@example.test", "email", "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			ensure := func(address string) int64 {
				var id int64
				var err error
				if tc.kind == "phone" {
					id, err = st.EnsureParticipantByPhone(t.Context(), address, "", "other_service")
				} else {
					id, err = st.EnsureParticipant(address, "", "example.test")
				}
				require.NoError(t, err)
				return id
			}
			primary := ensure(tc.address)
			switch tc.scenario {
			case "merged":
				primaryAddress := "+12025550123"
				if tc.kind == "email" {
					primaryAddress = "peer@example.test"
				}
				alias := primary
				primary = ensure(primaryAddress)
				require.NoError(t, st.MergeParticipants(alias, primary))
			case "ambiguous":
				other, err := st.EnsureParticipant("other@example.test", "", "example.test")
				require.NoError(t, err)
				require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), other, "apple_id", tc.address))
			}
			client := &Client{}
			summary := &ImportSummary{}
			phone, email, _ := resolveHandle(tc.address)
			resolved, err := client.resolveParticipant(t.Context(), st, phone, email, map[string]int64{}, map[string]int64{}, summary)
			require.NoError(t, err)
			assert.Equal(t, primary, resolved)
			assert.Equal(t, 1, summary.ParticipantsResolved)
			var count int
			switch tc.scenario {
			case "primary":
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT count(*) FROM participant_identifiers WHERE participant_id = ? AND identifier_type = ? AND identifier_value = ?`), primary, "imessage", tc.address).Scan(&count))
				assert.Equal(t, 1, count)
			case "merged":
				column := "phone_number"
				if tc.kind == "email" {
					column = "email_address"
				}
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT count(*) FROM participants WHERE `+column+` = ?`), tc.address).Scan(&count))
				assert.Zero(t, count, "absorbed participant must not be recreated")
			}
		})
	}
}

func TestImportOutgoingFirstDirectChatTitle(t *testing.T) {
	ctx := t.Context()
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(ctx, `
 INSERT INTO message (guid,date,text,is_from_me,handle_id) VALUES
 ('sent',700000000,'Hello',1,NULL),('reply',700000001,'Hi',0,1);
 INSERT INTO chat VALUES ('any;-;peer@example.test','', 'peer@example.test');
 INSERT INTO chat_message_join VALUES (1,1),(1,2);
 INSERT INTO chat_handle_join VALUES (1,1);`)
	require.NoError(t, err)
	client, err := NewClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("apple_messages", "outgoing-first")
	require.NoError(t, err)

	for i := range 2 {
		if i == 1 {
			// Simulate an archive imported before the title fallback.
			_, err = st.DB().ExecContext(ctx, "UPDATE conversations SET title = ''")
			require.NoError(t, err)
		}
		_, err = client.Import(ctx, st, source.ID)
		require.NoError(t, err)
		var title string
		require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COALESCE(title, '') FROM conversations").Scan(&title))
		assert.Equal(t, "peer@example.test", title)
	}
}

func TestImportRetractionClearsRawHistory(t *testing.T) {
	parts := originalParts{"0": {"lo": 0, "le": 3}, "1": {"lo": 3, "le": 6}}
	for _, tc := range []struct {
		name      string
		edit      bool
		retracted []int
	}{
		{"full", false, []int{0, 1}},
		{"partial", false, []int{0}},
		{"after edit", true, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, st, run := revisionFixture(t)
			addRevisionColumns(t, db)
			_, err := db.ExecContext(ctx, "UPDATE message SET text = 'oldmarker'")
			require.NoError(t, err)
			run()
			checkHistory := func(want int) {
				t.Helper()
				var count int
				require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM message_raw_history").Scan(&count))
				require.Equal(t, want, count)
			}
			if tc.edit {
				edit := revisionBlob(t, parts, editHistory{"0": {{"t": makeStreamtypedBlob("new")}}})
				_, err = db.ExecContext(ctx, "UPDATE message SET message_summary_info = ?", edit)
				require.NoError(t, err)
				run()
				checkHistory(1)
			}
			_, err = db.ExecContext(ctx, "UPDATE message SET message_summary_info = ?", revisionBlob(t, parts, nil, tc.retracted...))
			require.NoError(t, err)
			run()
			checkHistory(0)
		})
	}
}

func TestImportRetractionKeepsLaterEdits(t *testing.T) {
	ctx := t.Context()
	db, st, run := revisionFixture(t)
	addRevisionColumns(t, db)
	parts := originalParts{"0": {"lo": 0, "le": 3}, "1": {"lo": 3, "le": 6}}
	_, err := db.ExecContext(ctx, "UPDATE message SET text = 'oldmarker'")
	require.NoError(t, err)
	run()
	edits := editHistory{}
	for _, text := range []string{"", "first", "second"} {
		if text != "" {
			edits["1"] = append(edits["1"], map[string]any{"t": makeStreamtypedBlob(text)})
		}
		_, err = db.ExecContext(ctx, "UPDATE message SET message_summary_info = ?", revisionBlob(t, parts, edits, 0))
		require.NoError(t, err)
		run()
	}
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM message_raw_history").Scan(&count))
	require.Equal(t, 2, count)
}

func TestImportRetractionSwitchesParts(t *testing.T) {
	ctx := t.Context()
	db, st, run := revisionFixture(t)
	addRevisionColumns(t, db)
	parts := originalParts{"0": {"lo": 0, "le": 3}, "1": {"lo": 3, "le": 6}}
	for _, part := range []int{0, 1} {
		_, err := db.ExecContext(ctx, "UPDATE message SET text = 'oldmarker', message_summary_info = ?", revisionBlob(t, parts, nil, part))
		require.NoError(t, err)
		run()
	}
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM message_raw_history").Scan(&count))
	require.Zero(t, count)
}

func TestImportLimitCountsSuccessfulRowsAfterBatchRetry(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injection")
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO message (date, text) VALUES (725760000, 'one'), (725760001, 'two'), (725760002, 'three'), (725760003, 'four'), (725760004, 'five')`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_second BEFORE INSERT ON messages WHEN NEW.source_message_id = '2' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path, WithLimit(3))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Skipped)
	assert.Equal(t, 3, summary.MessagesAdded)
	assert.Equal(t, 3, summary.MessagesImported)
	assert.EqualValues(t, 4, summary.LastROWID)
	var ids string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT group_concat(source_message_id, ',' ORDER BY source_message_id) FROM messages`).Scan(&ids))
	assert.Equal(t, "1,3,4", ids)
}

func TestNewClientUnreadableMessagesRootNamesDaemon(t *testing.T) {
	require := require.New(t)
	parent := filepath.Join(t.TempDir(), "locked")
	root := filepath.Join(parent, "Messages")
	require.NoError(os.MkdirAll(root, 0o700))
	chatDB, db := testutil.NewIMessageChatDB(t)
	require.NoError(db.Close())
	require.NoError(os.Chmod(parent, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(parent, 0o700)) })
	if _, err := os.Stat(root); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}

	client, err := NewClient(t.Context(), chatDB, WithAttachments(t.TempDir(), root, attachmentpolicy.Policy{}))
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	require.ErrorIs(err, os.ErrPermission)
	require.ErrorContains(err, "msgvault daemon restart")
}

func TestImportRenamedChatGUIDKeepsColdPolicy(t *testing.T) {
	const (
		oldGUID = "iMessage;-;+15555550102"
		newGUID = "any;-;+15555550102"
	)
	for _, tc := range []struct {
		name                           string
		saved, resumed, after, dstFull bool
	}{
		{"saved", true, false, false, false},
		{"configured", false, false, false, false},
		{"saved, resumed", true, true, false, false},
		{"configured, resumed", false, true, false, false},
		{"saved, date filtered", true, false, true, false},
		{"configured, date filtered", false, false, true, false},
		{"date filtered preserves explicit full", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `
				UPDATE handle SET id = '+15555550102' WHERE ROWID = 1;
				INSERT INTO chat (ROWID, guid, chat_identifier, display_name) VALUES (1, ?, '+15555550102', '');
				INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1);
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service)
					VALUES (1, 'msg-1', 'first cold message', 725760000000000000, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1);
				-- A reaction is not archived as a message.
				ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
				ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service, associated_message_type, associated_message_guid)
					VALUES (2, 'tapback-1', 'Loved', 725760030000000000, 0, 1, 'iMessage', 2000, 'p:0/msg-1');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 2);
			`, oldGUID)
			require.NoError(t, err)

			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(t, err)

			client1, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			first, err := client1.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			require.NoError(t, client1.Close())

			settings := conversationpolicy.DefaultSettings()
			if tc.saved {
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, oldGUID, conversationpolicy.Cold))
			} else {
				settings.Overrides = []conversationpolicy.Override{{
					SourceType:       "apple_messages",
					SourceIdentifier: src.Identifier,
					ConversationID:   oldGUID,
					Tier:             conversationpolicy.Cold,
				}}
				_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
				require.NoError(t, err)
			}

			// Simulate macOS 26 renaming the chat GUID from iMessage;-;... to any;-;...
			_, err = db.ExecContext(t.Context(), `
				UPDATE chat SET guid = ? WHERE ROWID = 1;
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service)
					VALUES (3, 'msg-2', 'second cold message', 725760060000000000, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 3);
			`, newGUID)
			require.NoError(t, err)

			if tc.dstFull {
				_, err = st.EnsureConversationWithTypeContext(t.Context(), src.ID, newGUID, "direct_chat", "")
				require.NoError(t, err)
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, newGUID, conversationpolicy.Full))
			}

			var clientOpts []ClientOption
			if tc.after {
				// Message 1 is at 725760000s after Apple epoch (2001-01-01); message 3 is 60s later.
				clientOpts = append(clientOpts, WithAfterDate(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Add(725760045*time.Second)))
			}
			client2, err := NewClient(t.Context(), path, clientOpts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client2.Close() })
			wantConv1 := newGUID
			if tc.resumed || tc.after {
				wantConv1 = oldGUID
			}
			if tc.resumed {
				client2.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
			}
			_, err = client2.Import(t.Context(), st, src.ID)
			require.NoError(t, err)

			tierOf := func(sourceMsgID string) (string, string) {
				t.Helper()
				var convKey, tier string
				err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT c.source_conversation_id, COALESCE(p.effective_tier, 'full')
					FROM messages m
					JOIN conversations c ON c.id = m.conversation_id
					LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id
					WHERE m.source_id = ? AND m.source_message_id = ?`), src.ID, sourceMsgID).Scan(&convKey, &tier)
				require.NoError(t, err)
				return convKey, tier
			}

			wantTier2 := "cold"
			if tc.dstFull {
				wantTier2 = "full"
			}
			conv1, tier1 := tierOf("1")
			conv2, tier2 := tierOf("3")
			assert.Equal(t, wantConv1, conv1)
			assert.Equal(t, newGUID, conv2)
			assert.Equal(t, "cold", tier1)
			assert.Equal(t, wantTier2, tier2)

			_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			require.NoError(t, err)
			_, tier1After := tierOf("1")
			_, tier2After := tierOf("3")
			assert.Equal(t, "cold", tier1After)
			assert.Equal(t, wantTier2, tier2After)
		})
	}
}

// A recent-first import archives the newest messages. After a rename, a later
// import of older history reads nothing that is archived already.
func TestImportOlderHistoryOfRenamedChatKeepsColdPolicy(t *testing.T) {
	const newGUID = "any;-;+15555550102"
	for _, tc := range []struct {
		name string
		opts []ClientOption
		want map[string]string
	}{
		{"limited", []ClientOption{WithLimit(1)}, map[string]string{"1": "cold", "3": "cold"}},
		{"before a date", []ClientOption{WithBeforeDate(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))}, map[string]string{"1": "cold", "2": "cold", "3": "cold"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			stamp := func(day int) int64 {
				return time.Date(2024, 1, day, 0, 0, 0, 0, time.UTC).Sub(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)).Nanoseconds()
			}
			_, err := db.ExecContext(t.Context(), `
				UPDATE handle SET id = '+15555550102' WHERE ROWID = 1;
				INSERT INTO chat (ROWID, guid, chat_identifier, display_name) VALUES (1, 'iMessage;-;+15555550102', '+15555550102', '');
				INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1);
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service) VALUES
					(1, 'msg-1', 'oldest', ?, 0, 1, 'iMessage'),
					(2, 'msg-2', 'older', ?, 0, 1, 'iMessage'),
					(3, 'msg-3', 'newest', ?, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1), (1, 2), (1, 3);
			`, stamp(1), stamp(1), stamp(3))
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(t, err)
			runImport := func(opts ...ClientOption) {
				t.Helper()
				client, err := NewClient(t.Context(), path, opts...)
				require.NoError(t, err)
				defer func() { _ = client.Close() }()
				client.pageSize = 1
				_, err = client.Import(t.Context(), st, src.ID)
				require.NoError(t, err)
			}

			runImport(WithAfterDate(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)))
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "iMessage;-;+15555550102", conversationpolicy.Cold))
			_, err = db.ExecContext(t.Context(), `UPDATE chat SET guid = ? WHERE ROWID = 1`, newGUID)
			require.NoError(t, err)
			runImport(tc.opts...)

			rows, err := st.DB().QueryContext(t.Context(), `
				SELECT m.source_message_id, COALESCE(p.effective_tier, 'full') FROM messages m
				LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id`)
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			got := map[string]string{}
			for rows.Next() {
				var id, tier string
				require.NoError(t, rows.Scan(&id, &tier))
				got[id] = tier
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, tc.want, got)
		})
	}
}

// A message in two chats is archived under the higher-numbered one. It must not
// decide the policy of the other chat.
func TestImportSharedMessageKeepsChatPoliciesApart(t *testing.T) {
	for _, tc := range []struct {
		name, coldGUID, wantOwn, wantShared string
	}{
		{"renamed chat is cold", "iMessage;+;chat-a", "cold", "full"},
		{"other chat is cold", "iMessage;+;chat-b", "full", "cold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `
				INSERT INTO chat (ROWID, guid, chat_identifier, display_name) VALUES
					(1, 'iMessage;+;chat-a', 'chat-a', 'A'), (2, 'iMessage;+;chat-b', 'chat-b', 'B');
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service) VALUES
					(1, 'msg-1', 'only in A', 725760000000000000, 0, 1, 'iMessage'),
					(3, 'msg-3', 'in both', 725760060000000000, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1), (1, 3), (2, 3);
			`)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(t, err)
			first, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			_, err = first.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			require.NoError(t, first.Close())
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, tc.coldGUID, conversationpolicy.Cold))

			_, err = db.ExecContext(t.Context(), `
				UPDATE chat SET guid = 'any;+;chat-a' WHERE ROWID = 1;
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service)
					VALUES (2, 'msg-2', 'late, only in A', 725760030000000000, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 2);
			`)
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			client.ResumeAfter(t.Context(), 1, "msg-1")
			_, err = client.Import(t.Context(), st, src.ID)
			require.NoError(t, err)

			for id, want := range map[string]string{"2": tc.wantOwn, "3": tc.wantShared} {
				var tier string
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT COALESCE(p.effective_tier, 'full') FROM messages m
					LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id
					WHERE m.source_id = ? AND m.source_message_id = ?`), src.ID, id).Scan(&tier))
				assert.Equal(t, want, tier, "message %s", id)
			}
		})
	}
}

// A message of a cold chat is added to another chat after it was archived. That
// does not make the other chat cold.
func TestImportLaterSharedMessageKeepsOtherChatFull(t *testing.T) {
	for _, tc := range []struct {
		name             string
		resumed, renamed bool
	}{{name: "full import"}, {name: "resumed import", resumed: true}, {name: "full import after chat A got a new GUID", renamed: true}} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `
				INSERT INTO chat (ROWID, guid, chat_identifier, display_name) VALUES
					(1, 'iMessage;+;chat-a', 'chat-a', 'A'), (2, 'iMessage;+;chat-b', 'chat-b', 'B');
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service)
					VALUES (1, 'msg-1', 'archived in A', 725760000000000000, 1, NULL, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1);
				INSERT INTO handle (ROWID, id) VALUES (2, 'other@example.test');
				INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1), (2, 2);`)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "local")
			require.NoError(t, err)
			first, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			_, err = first.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			require.NoError(t, first.Close())
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "iMessage;+;chat-a", conversationpolicy.Cold))

			_, err = db.ExecContext(t.Context(), `
				INSERT INTO message (ROWID, guid, text, date, is_from_me, handle_id, service)
					VALUES (2, 'msg-2', 'new in B', 725760060000000000, 0, 1, 'iMessage');
				INSERT INTO chat_message_join (chat_id, message_id) VALUES (2, 1), (2, 2);`)
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			if tc.renamed {
				_, err = db.ExecContext(t.Context(), `UPDATE chat SET guid = 'iMessage;+;chat-a-new' WHERE ROWID = 1`)
				require.NoError(t, err)
			}
			if tc.resumed {
				client.ResumeAfter(t.Context(), 1, "msg-1")
			}
			_, err = client.Import(t.Context(), st, src.ID)
			require.NoError(t, err)

			var tier string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(p.effective_tier, 'full') FROM messages m
				LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id
				WHERE m.source_id = ? AND m.source_message_id = '2'`), src.ID).Scan(&tier))
			assert.Equal(t, "full", tier)
			var archivedIn string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id = m.conversation_id
				WHERE m.source_id = ? AND m.source_message_id = '1'`), src.ID).Scan(&archivedIn))
			assert.Equal(t, "iMessage;+;chat-a", archivedIn, "the text stays in the cold chat")
			var recipient string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT p.email_address FROM messages m JOIN message_recipients r ON r.message_id = m.id JOIN participants p ON p.id = r.participant_id
				WHERE m.source_id = ? AND m.source_message_id = '1' AND r.recipient_type = 'to'`), src.ID).Scan(&recipient))
			assert.Equal(t, "peer@example.test", recipient)
			var id int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&id))
			raw, err := st.GetMessageRawContext(t.Context(), id)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"chat_identifier":"chat-a"`)
		})
	}
}

func TestImportUsesHandleCountryForNationalPhoneNumbers(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `
		DELETE FROM chat_message_join;
		DELETE FROM chat_handle_join;
		DELETE FROM message;
		DELETE FROM chat;
		DELETE FROM handle;
		ALTER TABLE handle ADD COLUMN country TEXT;
		INSERT INTO handle (ROWID, id, country) VALUES
			(1, '+447700900123', 'gb'),
			(2, '07700900123', 'gb'),
			(3, '7700900123', 'gb');
		INSERT INTO chat (ROWID, guid, chat_identifier) VALUES
			(1, 'SMS;-;+447700900123', '+447700900123'),
			(2, 'SMS;-;07700900123', '07700900123');
		INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1), (2, 2);
		INSERT INTO message (ROWID, guid, text, handle_id, date, is_from_me, service) VALUES
			(1, 'm-1', 'from E.164', 1, 700000000, 0, 'SMS'),
			(2, 'm-2', 'from leading zero', 2, 700000001, 0, 'SMS'),
			(3, 'm-3', 'from bare national', 3, 700000002, 0, 'SMS');
		INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1), (2, 2), (2, 3);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "uk-fixture")
	require.NoError(t, err)

	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, summary.MessagesAdded)

	// Verify all non-owner participants (including any without phone_number)
	// collapsed to the single +447700900123 participant.
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT id, COALESCE(phone_number, '')
		FROM participants
		WHERE COALESCE(email_address, '') != ?
		ORDER BY id
	`, defaultOwnerEmail)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var senderID int64
	var phones []string
	for rows.Next() {
		var id int64
		var p string
		require.NoError(t, rows.Scan(&id, &p))
		senderID = id
		phones = append(phones, p)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"+447700900123"}, phones)

	// Every imported message must share that single sender participant.
	msgRows, err := st.DB().QueryContext(t.Context(), `SELECT COALESCE(sender_id, 0) FROM messages ORDER BY id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, msgRows.Close()) }()
	var msgSenders []int64
	for msgRows.Next() {
		var sid int64
		require.NoError(t, msgRows.Scan(&sid))
		msgSenders = append(msgSenders, sid)
	}
	require.NoError(t, msgRows.Err())
	assert.Equal(t, []int64{senderID, senderID, senderID}, msgSenders)

	// Both chats must have identical rosters pointing to that single participant.
	rosterRows, err := st.DB().QueryContext(t.Context(), `
		SELECT c.source_conversation_id, cp.participant_id
		FROM conversations c
		JOIN conversation_participants cp ON cp.conversation_id = c.id
		ORDER BY c.source_conversation_id, cp.participant_id
	`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rosterRows.Close()) }()
	rosters := map[string][]int64{}
	for rosterRows.Next() {
		var guid string
		var pid int64
		require.NoError(t, rosterRows.Scan(&guid, &pid))
		rosters[guid] = append(rosters[guid], pid)
	}
	require.NoError(t, rosterRows.Err())
	assert.Equal(t, map[string][]int64{
		"SMS;-;+447700900123": {senderID},
		"SMS;-;07700900123":   {senderID},
	}, rosters)
}

func TestImportRejectsLeadingZeroOwnerHandle(t *testing.T) {
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	_, err := f.chat.ExecContext(t.Context(), "UPDATE message SET is_from_me=1")
	require.NoError(t, err)

	_, err = f.client(t, WithOwnerHandle("07700900123")).Import(t.Context(), f.st, f.srcID)
	require.ErrorIs(t, err, textimport.ErrMissingCountryCode)
}

func TestImportOutgoingFirstDirectChatTitleUsesHandleCountry(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `
		DELETE FROM chat_message_join;
		DELETE FROM chat_handle_join;
		DELETE FROM message;
		DELETE FROM chat;
		DELETE FROM handle;
		ALTER TABLE handle ADD COLUMN country TEXT;
		INSERT INTO handle (ROWID, id, country) VALUES
			(1, '7700900123', 'gb'),
			(2, '07700900123', 'gb'),
			(3, '5551234567', '');
		INSERT INTO chat (ROWID, guid, chat_identifier) VALUES
			(1, 'SMS;-;7700900123', '7700900123'),
			(2, 'SMS;-;07700900123', '07700900123'),
			(3, 'SMS;-;5551234567', '5551234567');
		INSERT INTO chat_handle_join (chat_id, handle_id) VALUES (1, 1), (2, 2), (3, 3);
		INSERT INTO message (ROWID, guid, text, handle_id, date, is_from_me, service) VALUES
			(1, 'out-bare', 'hello bare', 0, 700000000, 1, 'SMS'),
			(2, 'out-zero', 'hello zero', 0, 700000001, 1, 'SMS'),
			(3, 'out-fallback', 'hello fallback', 0, 700000002, 1, 'SMS');
		INSERT INTO chat_message_join (chat_id, message_id) VALUES (1, 1), (2, 2), (3, 3);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "outgoing-first-fixture")
	require.NoError(t, err)

	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)

	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_conversation_id, title FROM conversations ORDER BY source_conversation_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	titles := map[string]string{}
	for rows.Next() {
		var guid, title string
		require.NoError(t, rows.Scan(&guid, &title))
		titles[guid] = title
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{
		"SMS;-;7700900123":  "+447700900123",
		"SMS;-;07700900123": "+447700900123",
		"SMS;-;5551234567":  "+15551234567",
	}, titles)
}
