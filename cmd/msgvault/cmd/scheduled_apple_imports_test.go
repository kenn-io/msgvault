package cmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestScheduledIMessageReportsUnreadableText(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("test eastern", -5*60*60)
	t.Cleanup(func() { time.Local = local })
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
INSERT INTO chat VALUES ('any;-;peer', 'Example group', 'peer@example.test');
INSERT INTO message (guid, date, attributedBody) VALUES ('old-message', 725853600, ?);
INSERT INTO chat_message_join VALUES (1,1)`, []byte("invalid"))
	require.NoError(err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	require.NoError(err)
	oldCursor, err := json.Marshal(imessage.SyncCursor{Version: 1, FullReadDay: time.Now().Format(time.DateOnly), ROWID: 1, GUID: "old-message"})
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(oldCursor)))
	for range 2 {
		require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		run, err := st.GetLatestSync(src.ID)
		require.NoError(err)
		assert.Equal(int64(1), run.ErrorsCount)
		items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
		require.NoError(err)
		require.Len(items, 1)
		assert.Equal("1", items[0].SourceMessageID)
		assert.Equal("Couldn't read the text of a message in Example group on 2024-01-01", items[0].ErrorMessage)
	}
	_, err = chat.ExecContext(t.Context(), `UPDATE message SET text = 'Repaired' WHERE ROWID = 1`)
	require.NoError(err)
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	run, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Zero(run.ErrorsCount)
	items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(err)
	assert.Empty(items)
	_, err = chat.ExecContext(t.Context(), `INSERT INTO message (date, attributedBody) VALUES (0, ?)`, []byte("invalid"))
	require.NoError(err)
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	run, err = st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(int64(1), run.ErrorsCount)
	items, err = st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(err)
	require.Len(items, 1)
	assert.Equal("Couldn't read the text of a message", items[0].ErrorMessage)
}

func TestRunScheduledIMessage(t *testing.T) {
	req := require.New(t)
	check := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	cfg.IMessage.Me = "owner@example.test"
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	req.NoError(err)
	_, err = chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
 INSERT INTO message (date,text) VALUES (?, 'recent'), (?, 'old')`,
		time.Now().Add(-time.Hour).Unix()-978307200, time.Now().Add(-30*24*time.Hour).Unix()-978307200)
	req.NoError(err)
	req.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	first, err := st.GetLastSuccessfulSyncByType(t.Context(), src.ID, "imessage_import")
	req.NoError(err)
	check.Equal("completed", first.Status)
	check.Equal(int64(2), first.MessagesAdded)
	src, err = st.GetSourceByID(src.ID)
	req.NoError(err)
	check.True(src.LastSyncAt.Valid)
	_, err = chat.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (?, 'late'), (?, 'older')`,
		time.Now().Add(-7*24*time.Hour).Unix()-978307200, time.Now().Add(-30*24*time.Hour).Unix()-978307200)
	req.NoError(err)
	req.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	var ids string
	req.NoError(st.DB().QueryRowContext(t.Context(), `SELECT group_concat(source_message_id, ',') FROM (SELECT source_message_id FROM messages ORDER BY source_message_id)`).Scan(&ids))
	check.Equal("1,2,3,4", ids)
	t.Run("retitling leaves the disabled cache stale", func(t *testing.T) {
		req := require.New(t)
		check := assert.New(t)
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.Analytics.AutoBuildCache = false
		path, chat := testutil.NewIMessageChatDB(t)
		cfg.IMessage.DBPath = path
		_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
	 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
	 INSERT INTO chat VALUES ('any;-;synthetic', NULL, 'peer@example.test');
	 INSERT INTO message (date,text) VALUES (725760000,'hello');
	 INSERT INTO chat_message_join VALUES (1,1)`)
		req.NoError(err)
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		req.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		_, err = buildCache(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
		req.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = 'Renamed peer' WHERE email_address = 'peer@example.test'`)
		req.NoError(err)
		req.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		var title string
		req.NoError(st.DB().QueryRowContext(t.Context(), `SELECT title FROM conversations`).Scan(&title))
		check.Equal("Renamed peer", title)
		stale := cacheNeedsBuildForScheduledRefresh(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir())
		check.True(stale.NeedsBuild)
		check.True(stale.HasConversationTypeDrift)
		check.False(stale.FullRebuild)
	})

	t.Run("scheduled import with automatic cache disabled", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.Analytics.AutoBuildCache = false
		path, chat := testutil.NewIMessageChatDB(t)
		cfg.IMessage.DBPath = path
		cfg.IMessage.Me = "owner@example.test"
		_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
	 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
	 INSERT INTO chat VALUES ('any;-;synthetic', NULL, 'peer@example.test');
	 INSERT INTO message (date, text) VALUES (?, 'Synthetic message');
	 INSERT INTO chat_message_join VALUES (1,1);`, time.Now().UnixNano()-978307200000000000)
		require.NoError(err)
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		src, err := resolveImessageSource(st)
		require.NoError(err)
		require.NoError(st.AddAccountIdentity(src.ID, cfg.IMessage.Me, "manual"))
		_, err = buildCache(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
		require.NoError(err)
		assert.False(cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild)
		_, err = chat.ExecContext(t.Context(), `UPDATE message SET text = 'Edited message'`)
		require.NoError(err)
		src, err = st.GetSourceByID(src.ID)
		require.NoError(err)
		var cursor imessage.SyncCursor
		require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &cursor))
		cursor.FullReadDay = "2000-01-01"
		encoded, err := json.Marshal(cursor)
		require.NoError(err)
		require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encoded)))
		require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		edited := cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir())
		assert.True(edited.NeedsBuild)
		assert.True(edited.FullRebuild)
		_, err = buildCache(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
		require.NoError(err)
		_, err = chat.ExecContext(t.Context(), `UPDATE message SET date = ?`, int64(math.MaxInt64))
		require.NoError(err)
		src, err = st.GetSourceByID(src.ID)
		require.NoError(err)
		require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &cursor))
		cursor.FullReadDay = "2000-01-01"
		encoded, err = json.Marshal(cursor)
		require.NoError(err)
		require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encoded)))
		require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		run, err := st.GetLastSuccessfulSyncByType(t.Context(), src.ID, "imessage_import")
		require.NoError(err)
		assert.Equal(int64(1), run.MessagesUpdated)
		stale := cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir())
		assert.True(stale.NeedsBuild)
		assert.True(stale.FullRebuild)
	})
}

func TestRunScheduledWhatsAppApple(t *testing.T) {
	req := require.New(t)
	check := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	source := config.WhatsAppAppleSource{Phone: "+15550000000", Path: createWhatsAppIdentityFixture(t, false, false)}
	req.NoError(runScheduledWhatsAppApple(ctx, st, source))
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), "whatsapp", source.Phone)
	req.NoError(err)
	run, err := st.GetLatestSync(src.ID)
	req.NoError(err)
	check.Equal("completed", run.Status)
	check.Equal(int64(1), run.MessagesAdded)
	identities, err := st.ListAccountIdentities(src.ID)
	req.NoError(err)
	req.Len(identities, 1)
	check.Equal(source.Phone, identities[0].Address)
	db, err := sql.Open("sqlite3", source.Path)
	req.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `UPDATE ZWAMESSAGE SET ZTEXT = 'Edited message'`)
	req.NoError(err)
	req.NoError(runScheduledWhatsAppApple(ctx, st, source))
	second, err := st.GetLatestSync(src.ID)
	req.NoError(err)
	check.Equal(int64(0), second.MessagesAdded)
	check.Equal(int64(1), second.MessagesUpdated)
	check.Greater(second.ID, run.ID)
}

// An archived Apple source whose database cannot be opened must show the
// failure, not the previous run's success, and must not force a full cache
// rebuild on every scheduled attempt.
func TestScheduledAppleImportFailingToOpenRecordsFailedRun(t *testing.T) {
	missing := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "missing.sqlite")
	}
	for _, tc := range []struct {
		name       string
		sourceType string
		run        func(ctx context.Context, st *store.Store, path string) error
		fixture    func(t *testing.T) string
	}{
		{
			name: "imessage", sourceType: sourceTypeAppleMessages,
			run: func(ctx context.Context, st *store.Store, path string) error {
				return runScheduledIMessage(ctx, st, config.IMessageConfig{DBPath: path})
			},
			fixture: func(t *testing.T) string {
				t.Helper()
				path, chat := testutil.NewIMessageChatDB(t)
				_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
 INSERT INTO message (date, text) VALUES (725760000, 'hello')`)
				require.NoError(t, err)
				return path
			},
		},
		{
			name: "whatsapp", sourceType: "whatsapp",
			run: func(ctx context.Context, st *store.Store, path string) error {
				return runScheduledWhatsAppApple(ctx, st, config.WhatsAppAppleSource{Phone: "+15550000000", Path: path})
			},
			fixture: func(t *testing.T) string {
				t.Helper()
				return createWhatsAppIdentityFixture(t, false, false)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cfg := config.NewDefaultConfig()
			cfg.Data.DataDir = t.TempDir()
			cfg.Analytics.AutoBuildCache = false
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			path := tc.fixture(t)
			require.NoError(tc.run(ctx, st, path))
			_, err := buildCache(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
			require.NoError(err)

			runErr := tc.run(ctx, st, missing(t))
			require.Error(runErr)

			sources, err := st.ListSourcesContext(t.Context(), tc.sourceType)
			require.NoError(err)
			require.Len(sources, 1)
			run, err := st.GetLatestSyncContext(t.Context(), sources[0].ID, 0)
			require.NoError(err)
			assert.Equal(store.SyncStatusFailed, run.Status)
			require.True(run.ErrorMessage.Valid)
			assert.Equal(runErr.Error(), run.ErrorMessage.String)
			assert.False(cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild,
				"an attempt that wrote nothing must not force a cache rebuild")

			require.NoError(tc.run(ctx, st, path))
			run, err = st.GetLatestSyncContext(t.Context(), sources[0].ID, 0)
			require.NoError(err)
			assert.Equal(store.SyncStatusCompleted, run.Status)
		})
	}

	t.Run("never imported", func(t *testing.T) {
		require := require.New(t)
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.Analytics.AutoBuildCache = false
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		require.Error(runScheduledIMessage(ctx, st, config.IMessageConfig{DBPath: missing(t)}))
		require.Error(runScheduledWhatsAppApple(ctx, st, config.WhatsAppAppleSource{Phone: "+15550000000", Path: missing(t)}))
		var runs int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
		assert.Zero(t, runs)
	})
}

func TestImportImessageRecordedPreservesCountersAfterCheckpointFailure(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	path, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'one'), (725760001,'two')`)
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	src, err := resolveImessageSource(st)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs
		WHEN NEW.status = 'running'
		BEGIN SELECT RAISE(ABORT, 'synthetic checkpoint failure'); END`)
	require.NoError(err)
	client, err := imessage.NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = importImessageRecorded(t.Context(), st, client, src.ID)
	require.ErrorContains(err, "synthetic checkpoint failure")
	run, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("failed", run.Status)
	assert.Equal(int64(2), run.MessagesProcessed)
	assert.Equal(int64(2), run.MessagesAdded)
}

func TestImportImessageRecordedPreservesPartialCounters(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `INSERT INTO message (date,text) VALUES (725760000,'one'), (725760001,'two'), (725760002,'three')`)
	require.NoError(err)
	root := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(root, "synthetic.txt"), []byte("synthetic attachment"), 0600))
	_, err = chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
 CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
 INSERT INTO attachment VALUES (?);
 INSERT INTO message_attachment_join VALUES (3,1);
 UPDATE message SET cache_has_attachments = 1 WHERE ROWID = 3`, filepath.Join(root, "synthetic.txt"))
	require.NoError(err)
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "msgvault.db"))
	src, err := resolveImessageSource(st)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_message BEFORE INSERT ON messages WHEN NEW.source_message_id = '2' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END; CREATE TRIGGER fail_attachment BEFORE INSERT ON attachments BEGIN SELECT RAISE(ABORT, 'synthetic fatal failure'); END`)
	require.NoError(err)
	client, err := imessage.NewClient(t.Context(), path, imessage.WithAttachments(t.TempDir(), root, config.IMessageConfig{}.MediaPolicy()))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = importImessageRecorded(t.Context(), st, client, src.ID)
	require.ErrorContains(err, "synthetic fatal failure")
	run, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("failed", run.Status)
	assert.Equal(int64(3), run.MessagesProcessed)
	assert.Equal(int64(2), run.MessagesAdded)
	assert.Equal(int64(2), run.ErrorsCount)
}

func TestRunScheduledIMessageFailureRequestsRefresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = true
	cfg.IMessage.DBPath, _ = testutil.NewIMessageChatDB(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	requested := make(chan string, 1)
	refresher := newBackgroundCacheRefresher(ctx, func(_ context.Context, id string) error {
		requested <- id
		return nil
	}, nil)
	previous := daemonCacheRefresher
	daemonCacheRefresher = refresher
	t.Cleanup(func() {
		require.NoError(refresher.Shutdown(context.WithoutCancel(t.Context())))
		daemonCacheRefresher = previous
	})
	// Opening the iMessage database honors the cancelled context, so this run
	// stops before it starts a sync run. It must still request the refresh.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(runScheduledIMessage(canceled, st, cfg.IMessage), context.Canceled)
	select {
	case id := <-requested:
		assert.Equal("apple-messages", id)
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("failed import did not request a refresh")
	}
}

func TestImportImessageRecordedRecordsWarningsAndFailures(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path, chat := testutil.NewIMessageAttachmentChatDB(t)
	home := t.TempDir()
	setTestHome(t, home)
	root := filepath.Join(home, "Library", "Messages")
	require.NoError(os.MkdirAll(filepath.Join(root, "Attachments"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "Attachments", "voice.caf"), []byte("caffSYNTHETIC"), 0600))
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	cfg.IMessage.DBPath = path
	dest := cfg.AttachmentsDir()
	require.NoError(os.WriteFile(dest, []byte("synthetic blocker"), 0600))
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	src, err := resolveImessageSource(st)
	require.NoError(err)
	client, err := imessage.NewClient(t.Context(), path, imessage.WithAttachments(dest, root, config.IMessageConfig{}.MediaPolicy()))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = importImessageRecorded(t.Context(), st, client, src.ID)
	require.ErrorIs(err, imessage.ErrAttachmentImport)
	run, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("completed", run.Status)
	assert.Equal(int64(2), run.ErrorsCount)
	src, err = st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.True(src.LastSyncAt.Valid)
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	run, err = st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("completed", run.Status)
	assert.Equal(int64(2), run.ErrorsCount)
	// Let attachment capture reach the archive write below.
	require.NoError(os.Remove(dest))
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	run, err = st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(int64(2), run.MessagesProcessed)
	// An archive write failure also carries ErrAttachmentImport, but fails the run.
	_, err = chat.ExecContext(t.Context(), `INSERT INTO message (date,text,cache_has_attachments) VALUES (700000002,'Third',1);
 INSERT INTO chat_message_join VALUES (1,3); INSERT INTO message_attachment_join VALUES (3,1)`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_attachment BEFORE INSERT ON attachments BEGIN SELECT RAISE(ABORT, 'synthetic archive failure'); END`)
	require.NoError(err)
	_, err = importImessageRecorded(t.Context(), st, client, src.ID)
	require.ErrorIs(err, imessage.ErrAttachmentImport)
	require.ErrorContains(err, "synthetic archive failure")
	run, err = st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("failed", run.Status)
}

func TestScheduledIMessageIncremental(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid,date,text) VALUES
			('msg-1', 725760000, 'original'),
			('msg-2', 725760000, 'original'),
			('msg-3', 725760000, 'original')`)
	require.NoError(err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	require.NoError(err)
	run := func(want int64) {
		t.Helper()
		require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
		latest, err := st.GetLatestSync(src.ID)
		require.NoError(err)
		assert.Equal(want, latest.MessagesProcessed)
	}
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))

	before, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	require.True(before.SyncCursor.Valid)
	client, err := imessage.NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	summary, err := importImessageRecorded(t.Context(), st, client, src.ID)
	require.NoError(err)
	assert.Equal(3, summary.MessagesImported+summary.Skipped)
	after, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(before.SyncCursor, after.SyncCursor)

	_, err = chat.ExecContext(t.Context(), `UPDATE message SET text='retry edit' WHERE ROWID=1; INSERT INTO message (guid,date,text) VALUES ('msg-4',100,'retry')`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_imessage BEFORE INSERT ON messages WHEN NEW.source_message_id = '4' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	run(1)
	after, err = st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(before.SyncCursor, after.SyncCursor)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_imessage`)
	require.NoError(err)
	run(1)
	run(0)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_message_id='1'`).Scan(&body))
	assert.Equal("original", body)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id='4'`).Scan(&count))
	assert.Equal(1, count)

	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_edit BEFORE UPDATE ON messages WHEN OLD.source_message_id = '1' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	src, err = st.GetSourceByID(src.ID)
	require.NoError(err)
	var cursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &cursor))
	cursor.FullReadDay = "2000-01-01"
	encoded, err := json.Marshal(cursor)
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encoded)))
	run(4)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_edit`)
	require.NoError(err)
	run(4)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_message_id='1'`).Scan(&body))
	assert.Equal("retry edit", body)
	run(0)
}

func TestScheduledIMessageCursorIdentity(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT); CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER); INSERT INTO message (guid, date, text) VALUES ('first', 700000000, 'first')`)
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	require.NoError(t, err)
	run := func(want int64) {
		t.Helper()
		require.NoError(t, runScheduledIMessage(ctx, st, cfg.IMessage))
		latest, err := st.GetLatestSync(src.ID)
		require.NoError(t, err)
		assert.Equal(t, want, latest.MessagesProcessed)
	}
	run(1)
	run(0)
	require.NoError(t, st.UpdateSourceSyncCursor(src.ID, `{invalid`))
	run(1)
	previousRun, err := st.GetLatestSync(src.ID)
	require.NoError(t, err)
	for _, cursor := range []string{
		`{"version":4,"full_read_day":"` + time.Now().Format(time.DateOnly) + `","rowid":1,"guid":"first"}`,
		`{"version":4,"rowid":"new format"}`,
	} {
		require.NoError(t, st.UpdateSourceSyncCursor(src.ID, cursor))
		require.ErrorContains(t, runScheduledIMessage(ctx, st, cfg.IMessage), "unsupported iMessage cursor version 4")
		after, err := st.GetSourceByID(src.ID)
		require.NoError(t, err)
		assert.Equal(t, cursor, after.SyncCursor.String)
		lastRun, err := st.GetLatestSync(src.ID)
		require.NoError(t, err)
		assert.Equal(t, "failed", lastRun.Status)
		assert.Greater(t, lastRun.ID, previousRun.ID)
		previousRun = lastRun
	}
}

func TestScheduledIMessageRefusesReplacedChatDB(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'first from A'), ('guid-a-2', 700000001, 'second from A')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))

	src, err := resolveImessageSource(st)
	require.NoError(err)
	var savedCursor imessage.SyncCursor
	require.True(src.SyncCursor.Valid)
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &savedCursor))
	assert.Equal(imessage.CursorVersion, savedCursor.Version)
	assert.Equal(int64(1), savedCursor.FirstROWID)
	assert.Equal("guid-a-1", savedCursor.FirstGUID)
	assert.Equal(int64(2), savedCursor.ROWID)
	assert.Equal("guid-a-2", savedCursor.GUID)
	cursorBefore := src.SyncCursor.String

	// Build a different chat.db with overlapping ROWIDs and different GUIDs.
	pathB, chatB := testutil.NewIMessageChatDB(t)
	_, err = chatB.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-b-1', 710000000, 'first from B'), ('guid-b-2', 710000001, 'second from B')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathB

	err = runScheduledIMessage(ctx, st, cfg.IMessage)
	require.ErrorIs(err, imessage.ErrSourceIdentityMismatch)
	assert.Contains(err.Error(), "guid-a-1")
	assert.Contains(err.Error(), "guid-b-1")

	failedRun, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, failedRun.Status)
	assert.Zero(failedRun.MessagesAdded)
	assert.Zero(failedRun.MessagesUpdated)

	afterSrc, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(cursorBefore, afterSrc.SyncCursor.String)

	var body1 string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id = '1'`).Scan(&body1))
	assert.Equal("first from A", body1)

	// Pointing back to the original chat.db resumes cleanly.
	cfg.IMessage.DBPath = pathA
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	okRun, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, okRun.Status)
}

func TestScheduledIMessageUpgradesVersion2CursorAndGuardsReplacedDB(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'from A')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	require.NoError(err)

	v2Cursor, err := json.Marshal(imessage.SyncCursor{
		Version:     2,
		FullReadDay: time.Now().Format(time.DateOnly),
		ROWID:       1,
		GUID:        "guid-a-1",
	})
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(v2Cursor)))

	// Even with only a v2 cursor (no archived messages yet), a different DB at ROWID 1 is refused.
	pathB, chatB := testutil.NewIMessageChatDB(t)
	_, err = chatB.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-b-1', 710000000, 'from B')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathB
	require.ErrorIs(runScheduledIMessage(ctx, st, cfg.IMessage), imessage.ErrSourceIdentityMismatch)

	// Running against the matching DB A upgrades the v2 cursor to v3 with FirstROWID/FirstGUID.
	cfg.IMessage.DBPath = pathA
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	updatedSrc, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	var upgraded imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(updatedSrc.SyncCursor.String), &upgraded))
	assert.Equal(imessage.CursorVersion, upgraded.Version)
	assert.Equal(int64(1), upgraded.FirstROWID)
	assert.Equal("guid-a-1", upgraded.FirstGUID)
}

func TestScheduledIMessageEmptyChatDBPreservesCursorAndDailyFullRead(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'original text')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))

	src, err := resolveImessageSource(st)
	require.NoError(err)
	// Simulate a new day where the daily full read has not run yet.
	var priorCursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &priorCursor))
	priorCursor.FullReadDay = "2000-01-01"
	encodedPrior, err := json.Marshal(priorCursor)
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encodedPrior)))

	// First run of the day reads an empty chat.db; cursor must stay untouched so
	// restoring the database still runs today's full read.
	emptyPath, emptyChat := testutil.NewIMessageChatDB(t)
	_, err = emptyChat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER)`)
	require.NoError(err)
	cfg.IMessage.DBPath = emptyPath
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))

	afterEmpty, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(string(encodedPrior), afterEmpty.SyncCursor.String)

	// Restore chatA with an edit on ROWID 1; the pending daily full read must pick it up.
	_, err = chatA.ExecContext(t.Context(), `UPDATE message SET text = 'edited after restore' WHERE ROWID = 1`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id = '1'`).Scan(&body))
	assert.Equal("edited after restore", body)

	afterRestore, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	var restoredCursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(afterRestore.SyncCursor.String), &restoredCursor))
	assert.Equal(time.Now().Format(time.DateOnly), restoredCursor.FullReadDay)
	assert.Equal(int64(1), restoredCursor.FirstROWID)
	assert.Equal("guid-a-1", restoredCursor.FirstGUID)

	// An empty chat.db also preserves an older v2 cursor without dropping ROWID/GUID.
	v2Raw := `{"version":2,"full_read_day":"2000-01-01","rowid":1,"guid":"guid-a-1"}`
	require.NoError(st.UpdateSourceSyncCursor(src.ID, v2Raw))
	cfg.IMessage.DBPath = emptyPath
	require.NoError(runScheduledIMessage(ctx, st, cfg.IMessage))
	afterV2Empty, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(v2Raw, afterV2Empty.SyncCursor.String)
}

// Evidence saves only after a run whose check read an archived GUID that chat.db
// confirms. An anchor that matches chat.db is no substitute.
func TestScheduledIMessageEvidenceGating(t *testing.T) {
	newEnv := func(t *testing.T, chatSQL string) (*config.Config, *store.Store, context.Context, *store.Source) {
		t.Helper()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.Analytics.AutoBuildCache = false
		path, chat := testutil.NewIMessageChatDB(t)
		cfg.IMessage.DBPath = path
		_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
			CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);`+chatSQL)
		require.NoError(t, err)
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		src, err := resolveImessageSource(st)
		require.NoError(t, err)
		return cfg, st, ctx, src
	}
	savedCursor := func(t *testing.T, st *store.Store, src *store.Source) imessage.SyncCursor {
		t.Helper()
		after, err := st.GetSourceByID(src.ID)
		require.NoError(t, err)
		cursor, _, err := imessage.ParseSyncCursor(after.SyncCursor.String)
		require.NoError(t, err)
		return cursor
	}

	t.Run("archive overlap saves evidence", func(t *testing.T) {
		cfg, st, ctx, src := newEnv(t, `INSERT INTO message (guid, date, text) VALUES ('first', 700000000, 'first')`)
		require.NoError(t, runScheduledIMessage(ctx, st, cfg.IMessage)) // imports
		require.NoError(t, runScheduledIMessage(ctx, st, cfg.IMessage)) // writes nothing
		cursor := savedCursor(t, st, src)
		assert.NotEmpty(t, cursor.CheckedDigest)
		assert.Positive(t, cursor.ArchiveRevision)
	})

	t.Run("anchor-only match saves none", func(t *testing.T) {
		cfg, st, ctx, src := newEnv(t, `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'g-1', 700000001, 'one'), (2, 'anchor-2', 700000002, 'two'), (100, 'g-100', 700000100, 'hundred')`)
		// Legacy archived payloads lack a GUID; the one readable GUID sits at ROWID 500,
		// which this chat.db lacks.
		conversationID, err := st.EnsureConversationWithType(src.ID, "chat", "direct_chat", "")
		require.NoError(t, err)
		for rowID, payload := range map[string]string{"600": `{"text":"old"}`, "500": `{"guid":"archived-500"}`} {
			_, err = st.PersistMessage(&store.MessagePersistData{
				Message: &store.Message{
					SourceID: src.ID, SourceMessageID: rowID, ConversationID: conversationID, MessageType: "imessage",
				},
				RawMIME:   []byte(payload),
				RawFormat: "imessage_json",
			})
			require.NoError(t, err)
		}
		require.NoError(t, st.UpdateSourceSyncCursor(src.ID, fmt.Sprintf(
			`{"version":3,"full_read_day":%q,"rowid":100,"guid":"g-100","first_rowid":2,"first_guid":"anchor-2"}`,
			time.Now().Format(time.DateOnly))))

		require.NoError(t, runScheduledIMessage(ctx, st, cfg.IMessage))
		assert.Empty(t, savedCursor(t, st, src).CheckedDigest)
	})
}

func TestScheduledIMessageAnchorOnlyMatchSavesNoEvidence(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'g-1', 700000001, 'one'), (2, 'anchor-2', 700000002, 'two'), (100, 'g-100', 700000100, 'hundred')`)
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	src, err := resolveImessageSource(st)
	require.NoError(t, err)

	// Legacy archived payloads lack a GUID; the one readable GUID sits at ROWID 500,
	// which this chat.db lacks.
	conversationID, err := st.EnsureConversationWithType(src.ID, "chat", "direct_chat", "")
	require.NoError(t, err)
	for rowID, payload := range map[string]string{"600": `{"text":"old"}`, "500": `{"guid":"archived-500"}`} {
		_, err = st.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID: src.ID, SourceMessageID: rowID, ConversationID: conversationID, MessageType: "imessage",
			},
			RawMIME:   []byte(payload),
			RawFormat: "imessage_json",
		})
		require.NoError(t, err)
	}
	require.NoError(t, st.UpdateSourceSyncCursor(src.ID, fmt.Sprintf(
		`{"version":3,"full_read_day":%q,"rowid":100,"guid":"g-100","first_rowid":2,"first_guid":"anchor-2"}`,
		time.Now().Format(time.DateOnly))))

	// Anchors match chat.db, so both runs pass; no archived GUID overlaps, so neither
	// saves evidence, and the archive stays as it was.
	for range 2 {
		require.NoError(t, runScheduledIMessage(ctx, st, cfg.IMessage))
		after, err := st.GetSourceByID(src.ID)
		require.NoError(t, err)
		cursor, _, err := imessage.ParseSyncCursor(after.SyncCursor.String)
		require.NoError(t, err)
		assert.Empty(t, cursor.CheckedDigest)
	}
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 2, count)
}
