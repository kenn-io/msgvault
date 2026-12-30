package cmd

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/scheduler/applejob"
	"go.kenn.io/msgvault/internal/testutil"
)

// Exercise the reported path: real chat.db import followed by a full cache build.
func TestBuildCacheAfterIMessageSentinelDates(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	tmp := t.TempDir()
	chatPath, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `
 INSERT INTO chat VALUES ('any;-;synthetic', NULL, 'peer@example.test');
 INSERT INTO chat_handle_join VALUES (1,1);
 `)
	require.NoError(err)
	for i, date := range []int64{math.MinInt64, math.MaxInt64, 725760000000000000, 725846400000000000} {
		var body any
		if i >= 2 {
			body = "Synthetic message"
		}
		_, err = chat.ExecContext(t.Context(), `INSERT INTO message VALUES ('synthetic', ?, NULL, ?, ?, 'SMS', 0, 1)`, body, date, i%2)
		require.NoError(err)
		_, err = chat.ExecContext(t.Context(), `INSERT INTO chat_message_join VALUES (1,?)`, i+1)
		require.NoError(err)
	}
	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := applejob.ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))
	c, err := imessage.NewClient(t.Context(), chatPath, imessage.WithOwnerHandle("owner@example.test"))
	require.NoError(err)
	t.Cleanup(func() { _ = c.Close() })
	summary, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(4, summary.MessagesImported)
	assert.Zero(summary.Skipped)
	var total, undated int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&total))
	assert.Equal(4, total)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE sent_at IS NULL AND internal_date IS NULL`).Scan(&undated))
	assert.Equal(2, undated)
	require.NoError(st.Close())
	analyticsDir := filepath.Join(tmp, "analytics")
	result, err := cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err, "sentinel placeholders must not break identity validation")
	assert.False(result.Skipped)

	// Undated rows stay archived; the dated analytics contain only real dates.
	analytics, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { _ = analytics.Close() })
	var exported int
	require.NoError(analytics.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true)`,
		filepath.Join(analyticsDir, "messages", "**", "*.parquet")).Scan(&exported))
	assert.Equal(2, exported)
}

// A cleared date keeps its message ID, so only a forced re-export removes the
// message from the dated analytics. The real cache child does it.
func TestReimportClearedIMessageDateRebuildsExistingCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "reads the analytics cache of a SQLite archive")
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	f.runCacheChildren(t)
	runChild := buildCacheAfterDaemonImport
	buildCacheAfterDaemonImport = func(ctx context.Context, mode buildCacheMode, emit func(api.CLICacheBuildEvent) error) error {
		f.modes = append(f.modes, mode)
		return runChild(ctx, mode, emit)
	}
	path := writeTwoIMessages(t)
	run := func() string {
		stdout, stderr, err := f.run(t.Context(), "import-imessage", "--no-attachments", "--db-path="+path)
		require.NoError(err, stderr)
		return stdout
	}
	cachedMessages := func(sourceMessageID string) int {
		analytics, err := sql.Open("duckdb", "")
		require.NoError(err)
		defer func() { _ = analytics.Close() }()
		var count int
		require.NoError(analytics.QueryRowContext(t.Context(), `
 SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true)
 WHERE source_message_id = ?`, filepath.Join(f.cfg.AnalyticsDir(), "messages", "**", "*.parquet"), sourceMessageID).Scan(&count))
		return count
	}
	assert.Contains(run(), "2 imported, 2 added, 0 updated")
	assert.Equal(1, cachedMessages("1"), "initial cache should contain the dated message")

	chat, err := sql.Open("sqlite3", path)
	require.NoError(err)
	t.Cleanup(func() { _ = chat.Close() })
	_, err = chat.ExecContext(t.Context(), `UPDATE message SET date = ? WHERE ROWID = 1`, int64(math.MaxInt64))
	require.NoError(err)
	f.modes = nil
	assert.Contains(run(), "Dates cleared:    1")
	assert.Equal(1, f.count(t, "messages WHERE sent_at IS NULL AND internal_date IS NULL"))
	assert.Equal([]buildCacheMode{buildCacheModeMessages}, f.modes)
	assert.Equal(0, cachedMessages("1"), "the cache must drop the message whose date was cleared")
	assert.Equal(1, cachedMessages("2"))
}

func TestImportImessageAppliesContactsAndRetitlesChats(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	path, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `
		INSERT INTO chat VALUES ('any;-;peer@example.test', NULL, 'peer@example.test');
		INSERT INTO chat_handle_join VALUES (1, 1);
		INSERT INTO message VALUES ('synthetic-1', 'hello', NULL, 725760000000000000, 0, 'SMS', 0, 1);
		INSERT INTO chat_message_join VALUES (1, 1);
	`)
	require.NoError(err)
	var handle string
	require.NoError(chat.QueryRowContext(t.Context(), `SELECT id FROM handle WHERE ROWID = 1`).Scan(&handle))
	field := "TEL"
	if strings.Contains(handle, "@") {
		field = "EMAIL"
	}
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "contacts.vcf", []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Synthetic Person\r\n"+field+":"+handle+"\r\nEND:VCARD\r\n"))
	stdout, stderr, err := f.runIn(t.Context(), dir, "import-imessage", "--no-attachments", "--contacts=contacts.vcf", "--db-path="+path)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Contacts applied:\n  Source:           contacts.vcf (1 entries)")
	assert.Equal(1, f.count(t, "participants WHERE display_name = 'Synthetic Person'"))
	assert.Equal(1, f.count(t, "conversations WHERE title = 'Synthetic Person'"))
	if !f.store.IsPostgreSQL() {
		assert.Equal([]buildCacheMode{buildCacheModeMessages}, f.modes)
	}
}
