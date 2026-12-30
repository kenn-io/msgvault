package cmd

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/scheduler/applejob"
	"go.kenn.io/msgvault/internal/store"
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

func TestReimportClearedIMessageDateRebuildsExistingCache(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	tmp := t.TempDir()
	chatPath, chat := testutil.NewIMessageChatDB(t)
	_, err := chat.ExecContext(t.Context(), `
 INSERT INTO chat VALUES ('any;-;synthetic', NULL, 'peer@example.test');
 INSERT INTO message VALUES ('synthetic-1', NULL, NULL, 725760000000000000, 0, 'SMS', 0, NULL);
 INSERT INTO message VALUES ('synthetic-2', NULL, NULL, 725846400000000000, 0, 'SMS', 0, NULL);
 INSERT INTO chat_message_join VALUES (1,1);
 INSERT INTO chat_message_join VALUES (1,2);
 `)
	require.NoError(err)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = tmp
	dbPath := cfg.DatabaseDSN()
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := applejob.ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))
	c, err := imessage.NewClient(t.Context(), chatPath)
	require.NoError(err)
	t.Cleanup(func() { _ = c.Close() })
	summary, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, summary.MessagesImported)
	assert.Zero(summary.Skipped)
	_ = retitleImessageChats(t.Context(), st)
	require.NoError(st.Close())
	result, err := cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err)
	assert.False(result.Skipped)

	cachedMessages := func(sourceMessageID string) int {
		analytics, err := sql.Open("duckdb", "")
		require.NoError(err)
		defer func() { _ = analytics.Close() }()
		var count int
		require.NoError(analytics.QueryRowContext(t.Context(), `
 SELECT COUNT(*) FROM read_parquet(?, hive_partitioning=true)
 WHERE source_message_id = ?`, filepath.Join(cfg.AnalyticsDir(), "messages", "**", "*.parquet"), sourceMessageID).Scan(&count))
		return count
	}
	assert.Equal(1, cachedMessages("1"), "initial cache should contain the dated message")

	st, err = store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	_, err = chat.ExecContext(t.Context(), `UPDATE message SET date = ? WHERE ROWID = 1`, int64(math.MaxInt64))
	require.NoError(err)
	summary, err = c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, summary.MessagesImported)
	var sentAt, internalDate sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `
 SELECT sent_at, internal_date FROM messages WHERE source_id = ? AND source_message_id = '1'`, src.ID).Scan(&sentAt, &internalDate))
	assert.False(sentAt.Valid)
	assert.False(internalDate.Valid)

	state := &invocation{cfg: cfg}
	require.Equal(1, summary.DatesCleared)
	// An interrupted import reaches finishImessageImport with its context
	// already cancelled; the cache refresh must still run.
	interrupted, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(finishImessageImport(interrupted, st, state, summary))
	assert.Equal(0, cachedMessages("1"), "the cache must drop the message whose date was cleared")
}

func TestFinishImessageImportSkipsCacheBuildForPostgres(t *testing.T) {
	useRealCacheRebuild(t)
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "msgvault.db"))
	src, err := applejob.ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	participantID, err := st.EnsureParticipant("peer@example.test", "Synthetic Person", "example.test")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		src.ID, "synthetic-chat", "direct_chat", "peer@example.test",
	)
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))

	cfg := config.NewDefaultConfig()
	cfg.Data.DatabaseURL = "postgres://user:pass@example.test:5432/msgvault"
	state := &invocation{cfg: cfg}
	require.NoError(finishImessageImport(t.Context(), st, state, &imessage.ImportSummary{}))
	var title string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT title FROM conversations WHERE id = ?`, conversationID).Scan(&title))
	assert.Equal("Synthetic Person", title)
}

func TestPrintImessageSummaryReportsCountersAndClearedDates(t *testing.T) {
	assert := assert.New(t)
	done := captureStdout(t)
	printImessageSummary(&imessage.ImportSummary{BodiesUndecoded: 2, DatesCleared: 2, MessagesImported: 3, MessagesAdded: 1, MessagesUpdated: 2}, time.Now())
	output := done()
	assert.Contains(output, "  Unreadable text:  2 errors\n")
	assert.Contains(output, "  Dates cleared:    2\n")
	assert.Contains(output, "3 imported, 1 added, 2 updated")

	done = captureStdout(t)
	printImessageSummary(&imessage.ImportSummary{}, time.Now())
	assert.NotContains(done(), "Dates cleared")
}

func TestPrintImessageSummaryUsesSingularError(t *testing.T) {
	done := captureStdout(t)
	printImessageSummary(&imessage.ImportSummary{BodiesUndecoded: 1}, time.Now())
	assert.Contains(t, done(), "  Unreadable text:  1 error\n")
}

func TestPrintImessageSummaryPointsAtMessagesRootForCustomDatabase(t *testing.T) {
	assert := assert.New(t)
	previousDB, previousRoot := importImessageDBPath, importImessageMessagesRoot
	t.Cleanup(func() { importImessageDBPath, importImessageMessagesRoot = previousDB, previousRoot })
	summary := &imessage.ImportSummary{AttachmentsUnavailable: 1}

	importImessageDBPath, importImessageMessagesRoot = "/copy/chat.db", ""
	done := captureStdout(t)
	printImessageSummary(summary, time.Now())
	output := done()
	assert.Contains(output, "--messages-root")
	assert.Contains(output, "msgvault daemon restart")

	importImessageDBPath, importImessageMessagesRoot = "", ""
	done = captureStdout(t)
	printImessageSummary(summary, time.Now())
	assert.NotContains(done(), "--messages-root")

	skipped := &imessage.ImportSummary{AttachmentsSkipped: 1}
	importImessageDBPath, importImessageMessagesRoot = "/copy/chat.db", ""
	done = captureStdout(t)
	printImessageSummary(skipped, time.Now())
	assert.Contains(done(), "--messages-root")

	importImessageDBPath, importImessageMessagesRoot = "/copy/chat.db", "/copy"
	done = captureStdout(t)
	printImessageSummary(skipped, time.Now())
	assert.NotContains(done(), "--messages-root")
}
