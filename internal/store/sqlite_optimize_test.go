package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/sqliteplanner"
	"go.kenn.io/msgvault/internal/testutil/logtest"
)

type plannerMaintenanceSignalHandler struct {
	slog.Handler

	interrupted chan struct{}
	once        sync.Once
}

func (h *plannerMaintenanceSignalHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "SQLite planner statistics maintenance interrupted" {
		h.once.Do(func() { close(h.interrupted) })
	}
	if err := h.Handler.Handle(ctx, record); err != nil {
		return fmt.Errorf("handle planner maintenance log: %w", err)
	}
	return nil
}

func TestOptimizeSQLiteCancellationLogsDebug(t *testing.T) {
	// The pool wait blocks on channels, so the bubble's clock jumps to the deadline.
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
		s.db.SetMaxOpenConns(1)
		s.db.SetMaxIdleConns(1)
		blocker, err := s.db.Conn(t.Context())
		require.NoError(err)
		t.Cleanup(func() { _ = blocker.Close() })

		buf := logtest.Capture(t)
		s.optimizeSQLiteBestEffort(t.Context(), "cancellation proof", false)

		records := logtest.PlannerRecords(t, buf)
		require.Len(records, 1)
		assert.Equal("DEBUG", records[0]["level"])
		assert.Equal("SQLite planner statistics maintenance interrupted", records[0]["msg"])
		assert.Equal("cancellation proof", records[0]["trigger"])
		errorText, ok := records[0]["error"].(string)
		require.True(ok)
		assert.Contains(errorText, "context deadline exceeded")
	})
}

func TestPlannerMaintenanceDatabaseErrorWarns(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	require.NoError(s.db.Close())
	actualErr := s.optimizeSQLite(t.Context())
	require.Error(actualErr)

	buf := logtest.Capture(t)
	s.optimizeSQLiteBestEffort(t.Context(), "closed database", false)

	records := logtest.PlannerRecords(t, buf)
	require.Len(records, 1)
	assert.Equal("WARN", records[0]["level"])
	assert.Equal("SQLite planner statistics maintenance failed", records[0]["msg"])
	assert.Equal("closed database", records[0]["trigger"])
	assert.Equal(actualErr.Error(), records[0]["error"])
}

func TestOptimizeSQLiteStatisticsSingleTransaction(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	s, err := openSQLiteContext(t.Context(), path, testSQLiteParams)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(s.db.Close()) })
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 4)

	conn, err := s.db.Conn(t.Context())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "PRAGMA analysis_limit=1000")
	require.NoError(err)

	var commits int
	require.NoError(conn.Raw(func(raw any) error {
		c, ok := sqliteutil.SQLiteConnection(raw)
		require.True(ok)
		c.RegisterCommitHook(func() int {
			commits++
			return 0
		})
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(conn.Raw(func(raw any) error {
			c, ok := sqliteutil.SQLiteConnection(raw)
			require.True(ok)
			c.RegisterCommitHook(nil)
			return nil
		}))
	})

	// The first run must analyze several tables in one commit.
	require.NoError(sqliteplanner.OptimizeConnection(t.Context(), conn))
	assert.Equal(t, 1, commits, "statistics maintenance must commit once across all analyzed tables")
	var analyzedTables int
	require.NoError(conn.QueryRowContext(t.Context(), "SELECT COUNT(DISTINCT tbl) FROM sqlite_stat1 WHERE stat IS NOT NULL").Scan(&analyzedTables))
	assert.Greater(t, analyzedTables, 1, "maintenance must analyze several tables")
	require.Positive(messagePlannerStatisticCount(t, s))

	// A second run must leave the analyzed archive unchanged.
	observer, err := sql.Open("sqlite3", path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(observer.Close()) })
	observerConn, err := observer.Conn(t.Context())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(observerConn.Close()) })
	var before, after int
	require.NoError(observerConn.QueryRowContext(t.Context(), "PRAGMA data_version").Scan(&before))
	require.NoError(sqliteplanner.OptimizeConnection(t.Context(), conn))
	require.NoError(observerConn.QueryRowContext(t.Context(), "PRAGMA data_version").Scan(&after))
	assert.Equal(t, before, after, "maintenance on an analyzed archive must leave its statistics unchanged")
}

func TestStoreCloseDatabaseErrorWarnsAndRunsCleanup(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	cleaned := false
	s.closeCleanup = func() { cleaned = true }
	require.NoError(s.db.Close())
	_, actualErr := s.db.Conn(t.Context())
	require.Error(actualErr)

	buf := logtest.Capture(t)
	closeErr := s.Close()
	require.NoError(closeErr)
	assert.True(cleaned)

	records := logtest.PlannerRecords(t, buf)
	require.Len(records, 1)
	assert.Equal("WARN", records[0]["level"])
	assert.Equal("SQLite planner statistics maintenance failed", records[0]["msg"])
	assert.Equal("store close", records[0]["trigger"])
	assert.Equal(actualErr.Error(), records[0]["error"])
}

func TestStoreCloseCancellationLogsDebugAndRunsCleanup(t *testing.T) {
	// The pool wait blocks on channels, so the bubble's clock jumps to the deadline.
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
		s.db.SetMaxOpenConns(1)
		s.db.SetMaxIdleConns(1)
		blocker, err := s.db.Conn(t.Context())
		require.NoError(err)
		t.Cleanup(func() { _ = blocker.Close() })

		cleaned := false
		s.closeCleanup = func() { cleaned = true }
		var buf bytes.Buffer
		previous := slog.Default()
		signal := &plannerMaintenanceSignalHandler{
			Handler:     slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}),
			interrupted: make(chan struct{}),
		}
		slog.SetDefault(slog.New(signal))
		t.Cleanup(func() { slog.SetDefault(previous) })
		closeDone := make(chan error, 1)
		go func() { closeDone <- s.Close() }()

		select {
		case err := <-closeDone:
			require.FailNow("Close returned before its maintenance deadline", err)
		case <-signal.interrupted:
		case <-time.After(5 * time.Second):
			require.NoError(blocker.Close())
			<-closeDone
			require.FailNow("Close did not log interrupted maintenance")
		}
		require.NoError(blocker.Close())
		require.NoError(<-closeDone)

		records := logtest.PlannerRecords(t, &buf)
		require.Len(records, 1)
		assert.Equal("DEBUG", records[0]["level"])
		assert.Equal("SQLite planner statistics maintenance interrupted", records[0]["msg"])
		assert.Equal("store close", records[0]["trigger"])
		assert.True(cleaned)
		for _, record := range logtest.Decode(t, &buf) {
			assert.False(record["msg"] == "sql error" && record["level"] == "WARN")
		}
	})
}

func messagePlannerStatisticCount(t *testing.T, s *Store) int {
	t.Helper()
	var count int
	require.NoError(t, s.db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'
	`).Scan(&count))
	if count == 0 {
		return 0
	}
	require.NoError(t, s.db.QueryRow(`
		SELECT COUNT(*)
		FROM sqlite_stat1
		WHERE tbl = 'messages'
	`).Scan(&count))
	return count
}

func TestInitSchemaRefreshesSQLitePlannerStatistics(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())

	seedLiveMessages(t, s, 100)
	assert.Zero(messagePlannerStatisticCount(t, s),
		"message statistics must be absent before the maintenance boundary")

	require.NoError(s.InitSchema())
	assert.Positive(messagePlannerStatisticCount(t, s),
		"schema initialization must analyze populated message indexes")
}

func TestCompleteSyncAndUpdateSourceCursorRefreshesSQLitePlannerStatistics(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())

	seedLiveMessages(t, s, 2_000)
	assert.Zero(messagePlannerStatisticCount(t, s),
		"message statistics must be absent before the maintenance boundary")

	syncID, err := s.StartSync(1, "full")
	require.NoError(err)
	require.NoError(s.CompleteSyncAndUpdateSourceCursor(syncID, 1, "cursor-1"))
	var stat string
	require.NoError(s.db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'`).Scan(&stat))
	assert.Equal("2000 2000", stat)
}

func TestSyncCheckpointDoesNotDrainSQLitePool(t *testing.T) {
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())
	s.db.SetMaxOpenConns(2)
	s.db.SetMaxIdleConns(2)
	seedLiveMessages(t, s, 1)

	syncID, err := s.StartSync(1, "full")
	require.NoError(err)
	blocker, err := s.db.Conn(t.Context())
	require.NoError(err)

	checkpointDone := make(chan error, 1)
	go func() {
		checkpointDone <- s.UpdateSyncCheckpointContext(
			t.Context(), syncID, &Checkpoint{MessagesProcessed: 100},
		)
	}()
	select {
	case checkpointErr := <-checkpointDone:
		require.NoError(checkpointErr)
	case <-time.After(5 * time.Second):
		require.NoError(blocker.Close())
		<-checkpointDone
		require.FailNow("sync checkpoint waited to reserve the SQLite pool")
	}
	require.NoError(blocker.Close())
}

func TestOptimizeSQLiteReloadsEveryPooledConnection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	s.db.SetMaxOpenConns(2)
	s.db.SetMaxIdleConns(2)
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 2_000)

	args := make([]any, 51)
	args[0] = 1
	for i := 1; i < len(args); i++ {
		args[i] = strconv.Itoa(i - 1)
	}
	query := `EXPLAIN QUERY PLAN
		SELECT id FROM messages
		WHERE source_id = ? AND source_message_id IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(args)-1), ",") + `)
		ORDER BY id`
	plan := func(conn *sql.Conn) string {
		rows, queryErr := conn.QueryContext(t.Context(), query, args...)
		require.NoError(queryErr)
		defer func() { require.NoError(rows.Close()) }()
		var details strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(rows.Scan(&id, &parent, &unused, &detail))
			details.WriteString(detail)
			details.WriteByte('\n')
		}
		require.NoError(rows.Err())
		return details.String()
	}

	first, err := s.db.Conn(t.Context())
	require.NoError(err)
	second, err := s.db.Conn(t.Context())
	require.NoError(err)
	for _, conn := range []*sql.Conn{first, second} {
		assert.Contains(plan(conn), "idx_messages_source (source_id=?)",
			"the fixture must preload the statistics-free plan on every connection")
	}
	require.NoError(first.Close())
	require.NoError(second.Close())

	require.NoError(s.optimizeSQLite(t.Context()))

	first, err = s.db.Conn(t.Context())
	require.NoError(err)
	second, err = s.db.Conn(t.Context())
	require.NoError(err)
	defer func() { require.NoError(first.Close()) }()
	defer func() { require.NoError(second.Close()) }()
	for _, conn := range []*sql.Conn{first, second} {
		refreshedPlan := plan(conn)
		assert.Contains(refreshedPlan, "(source_id=? AND source_message_id=?)",
			"every pooled connection must use the refreshed planner statistics")
		assert.NotContains(refreshedPlan, "idx_messages_source (source_id=?)",
			"no pooled connection may retain the statistics-free plan")
		var analysisLimit int
		require.NoError(conn.QueryRowContext(t.Context(), "PRAGMA analysis_limit").Scan(&analysisLimit))
		assert.Equal(1000, analysisLimit, "every connection must keep ANALYZE bounded")
	}
}

// Opening a connection preloads the search tables, so maintenance must not open
// connections only to load statistics that a new connection reads anyway.
func TestOptimizeSQLiteOpensNoExtraConnections(t *testing.T) {
	s := openTestStore(t)
	require.NoError(t, s.optimizeSQLite(t.Context()))
	before := s.db.Stats().OpenConnections
	require.Less(t, before, sqlitePoolSize, "the pool must have room for another connection")

	require.NoError(t, s.optimizeSQLiteWithin(t.Context(), sqliteplanner.Timeout, true))
	assert.Equal(t, before, s.db.Stats().OpenConnections)
}

func TestOptimizeSQLiteSkipsConcurrentMaintenance(t *testing.T) {
	require := require.New(t)

	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))

	s.db.SetMaxOpenConns(2)
	s.db.SetMaxIdleConns(2)
	blocker, err := s.db.Conn(t.Context())
	require.NoError(err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	baselineWaitCount := s.db.Stats().WaitCount
	firstDone := make(chan error, 1)
	go func() { firstDone <- s.optimizeSQLite(ctx) }()
	require.Eventually(func() bool {
		stats := s.db.Stats()
		return stats.InUse == 2 && stats.WaitCount > baselineWaitCount
	}, time.Second, time.Millisecond)

	canceledCtx, cancelDuplicate := context.WithCancel(t.Context())
	cancelDuplicate()
	duplicateDone := make(chan error, 1)
	go func() { duplicateDone <- s.optimizeSQLite(canceledCtx) }()
	select {
	case duplicateErr := <-duplicateDone:
		require.NoError(duplicateErr)
	case <-time.After(5 * time.Second):
		cancel()
		require.NoError(blocker.Close())
		<-firstDone
		<-duplicateDone
		require.FailNow("duplicate maintenance waited for the active call")
	}

	require.NoError(blocker.Close())
	require.NoError(<-firstDone)
}

func TestOptimizeSQLiteBoundsPoolReservation(t *testing.T) {
	// The pool wait blocks on channels, so the bubble's clock jumps to the deadline.
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)

		s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
		s.db.SetMaxOpenConns(2)
		s.db.SetMaxIdleConns(2)
		blocker, err := s.db.Conn(t.Context())
		require.NoError(err)

		result := make(chan error, 1)
		go func() { result <- s.optimizeSQLite(t.Context()) }()
		select {
		case optimizeErr := <-result:
			require.ErrorIs(optimizeErr, context.DeadlineExceeded)
		case <-time.After(2 * time.Second):
			require.NoError(blocker.Close())
			<-result
			require.FailNow("planner maintenance did not bound pool reservation")
		}
		require.NoError(blocker.Close())
	})
}

func TestCloseOptimizesWithoutDrainingSQLitePool(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")

	s, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	require.NoError(s.InitSchema())
	// Startup maintenance is best-effort and may leave no statistics table.
	_, err = s.db.ExecContext(t.Context(), "DROP TABLE IF EXISTS sqlite_stat1")
	require.NoError(err)
	const messageCount = 2_000
	seedLiveMessages(t, s, messageCount)
	assert.Zero(messagePlannerStatisticCount(t, s))
	// Short-lived stores can close without ever running InitSchema. Discard
	// its connections so close cannot inherit their analysis_limit setting.
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxOpenConns(2)
	s.db.SetMaxIdleConns(2)
	blocker, err := s.db.Conn(t.Context())
	require.NoError(err)

	closeDone := make(chan error, 1)
	go func() { closeDone <- s.Close() }()
	select {
	case closeErr := <-closeDone:
		require.NoError(closeErr)
	case <-time.After(2 * time.Second):
		require.NoError(blocker.Close())
		<-closeDone
		require.FailNow("store close waited to reserve the entire SQLite pool")
	}
	require.NoError(blocker.Close())

	reopened, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	defer func() { _ = reopened.Close() }()
	assert.Positive(messagePlannerStatisticCount(t, reopened),
		"store close must persist planner statistics")
	var sourceStats string
	require.NoError(reopened.db.QueryRow(
		`SELECT stat FROM sqlite_stat1 WHERE idx = 'idx_messages_source'`,
	).Scan(&sourceStats))
	fields := strings.Fields(sourceStats)
	require.Len(fields, 2)
	rowsPerSource, err := strconv.Atoi(fields[1])
	require.NoError(err)
	// Every message has the same source. Full analysis counts them all;
	// sampled analysis stops counting this group at its sample limit.
	assert.Less(rowsPerSource, messageCount,
		"store close must sample indexes even on a fresh connection")
}

func TestSuccessfulSyncOptimizeThrottled(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 100)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	s.syncOptimizeNow = func() time.Time { return now }
	runs := 0
	s.syncOptimizeHook = func() { runs++ }

	completeTestSync := func() {
		syncID, err := s.StartSync(1, "full")
		require.NoError(err)
		require.NoError(s.CompleteSyncAndUpdateSourceCursor(syncID, 1, "cursor"))
	}
	completeTestSync()
	assert.Equal(1, runs, "the first successful sync runs planner maintenance")
	assert.Positive(messagePlannerStatisticCount(t, s))

	now = now.Add(time.Hour)
	completeTestSync()
	assert.Equal(1, runs, "syncs within the throttle interval skip planner maintenance")

	now = now.Add(syncOptimizeInterval)
	completeTestSync()
	assert.Equal(2, runs, "maintenance resumes once the interval elapses")
}

func TestDailyMaintenanceOptimizesAndTruncatesWAL(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 100)

	report, err := s.RunDailyMaintenance(t.Context())
	require.NoError(err)
	assert.NoError(report.OptimizeErr)
	assert.Equal(1, report.CheckpointAttempts)
	assert.Positive(report.WALBytesBefore, "seeded writes leave WAL frames")
	assert.Zero(report.WALBytesAfter, "TRUNCATE resets the WAL")
	assert.Positive(messagePlannerStatisticCount(t, s))
}

func TestDailyMaintenanceRetriesBusyCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")

	s, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 10)
	s.checkpointRetryBackoff = []time.Duration{0, 0}
	s.SetCheckpointBusyLimitForTest(20 * time.Millisecond)

	// A reader outside the store's pool pins an old snapshot, so later WAL
	// frames cannot be checkpointed and TRUNCATE reports busy.
	reader, err := sql.Open("sqlite3", dbPath)
	require.NoError(err)
	defer func() { _ = reader.Close() }()
	readerTx, err := reader.BeginTx(t.Context(), nil)
	require.NoError(err)
	defer func() { _ = readerTx.Rollback() }()
	var n int
	require.NoError(readerTx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&n))
	_, err = s.db.DB.ExecContext(t.Context(), `UPDATE messages SET snippet = 'changed after the reader snapshot'`)
	require.NoError(err)

	buf := logtest.Capture(t)
	report, err := s.RunDailyMaintenance(t.Context())
	require.Error(err)
	assert.Equal(3, report.CheckpointAttempts, "busy checkpoints are retried")
	assert.Contains(buf.String(), "SQLite WAL checkpoint failed after retries")
}

func TestCheckpointWALContextInterruptsBusyCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	s, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 10)
	s.db.SetMaxOpenConns(1)

	const deadlineBudget = 50 * time.Millisecond
	var configuredBusyTimeout int64
	require.NoError(s.db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&configuredBusyTimeout))
	require.Greater(configuredBusyTimeout, deadlineBudget.Milliseconds())

	var (
		mu              sync.Mutex
		busyTimeoutSets []int64
	)
	conn, err := s.db.Conn(t.Context())
	require.NoError(err)
	require.NoError(conn.Raw(func(raw any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(raw)
		require.True(ok)
		sqliteConn.RegisterAuthorizer(func(action int, arg1, arg2, _ string) int {
			if action == sqlite3.SQLITE_PRAGMA && arg1 == "busy_timeout" && arg2 != "" {
				if value, parseErr := strconv.ParseInt(arg2, 10, 64); parseErr == nil {
					mu.Lock()
					busyTimeoutSets = append(busyTimeoutSets, value)
					mu.Unlock()
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(conn.Close())

	reader, err := sql.Open("sqlite3", dbPath)
	require.NoError(err)
	defer func() { _ = reader.Close() }()
	readerTx, err := reader.BeginTx(t.Context(), nil)
	require.NoError(err)
	defer func() { _ = readerTx.Rollback() }()
	var n int
	require.NoError(readerTx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&n))
	_, err = s.db.DB.ExecContext(t.Context(), `UPDATE messages SET snippet = 'changed after the reader snapshot'`)
	require.NoError(err)

	ctx, cancel := context.WithTimeout(t.Context(), deadlineBudget) //nolint:kennlint // deadlinetest: the deadline is the expected result; the reader snapshot keeps the checkpoint busy
	defer cancel()
	err = s.CheckpointWALContext(ctx)
	require.Error(err)

	mu.Lock()
	recorded := append([]int64(nil), busyTimeoutSets...)
	mu.Unlock()
	require.Len(recorded, 2, "checkpoint must bound PRAGMA busy_timeout and restore it afterward")
	assert.LessOrEqual(recorded[0], deadlineBudget.Milliseconds(),
		"busy_timeout must be bounded by the remaining context deadline")
	assert.Equal(configuredBusyTimeout, recorded[1],
		"busy_timeout must be restored after checkpoint returns")

	var restoredBusyTimeout int64
	require.NoError(s.db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&restoredBusyTimeout))
	assert.Equal(configuredBusyTimeout, restoredBusyTimeout)
}

func TestCheckpointWALContextUsesConfiguredBusyCap(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	s := sqliteTestStoreAt(t, dbPath)
	s.db.SetMaxOpenConns(1)

	var configuredBusyTimeout int64
	require.NoError(s.db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&configuredBusyTimeout))
	require.Greater(configuredBusyTimeout, sqliteCheckpointBusyTimeout.Milliseconds())

	var (
		mu              sync.Mutex
		busyTimeoutSets []int64
	)
	conn, err := s.db.Conn(t.Context())
	require.NoError(err)
	require.NoError(conn.Raw(func(raw any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(raw)
		require.True(ok)
		sqliteConn.RegisterAuthorizer(func(action int, arg1, arg2, _ string) int {
			if action == sqlite3.SQLITE_PRAGMA && arg1 == "busy_timeout" && arg2 != "" {
				if value, parseErr := strconv.ParseInt(arg2, 10, 64); parseErr == nil {
					mu.Lock()
					busyTimeoutSets = append(busyTimeoutSets, value)
					mu.Unlock()
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(conn.Close())

	require.NoError(s.CheckpointWALContext(t.Context()))

	mu.Lock()
	recorded := append([]int64(nil), busyTimeoutSets...)
	mu.Unlock()
	require.Len(recorded, 2)
	assert.Equal(sqliteCheckpointBusyTimeout.Milliseconds(), recorded[0],
		"without a tighter context deadline, TRUNCATE must wait up to sqliteCheckpointBusyTimeout")
	assert.Equal(configuredBusyTimeout, recorded[1],
		"busy_timeout must be restored after checkpoint")
}

func TestCheckpointWALIfOversized(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	s, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(s.InitSchema())
	seedLiveMessages(t, s, 20)

	walSize := s.WALBytes()
	require.Positive(walSize, "seeded writes leave WAL frames")

	// Below threshold: no checkpoint runs.
	s.SetWALTruncateThresholdForTest(walSize + 1)
	assert.False(s.WALOversized())
	ran, err := s.CheckpointWALIfOversized(t.Context())
	require.NoError(err)
	assert.False(ran)
	assert.Equal(walSize, s.WALBytes(), "WAL under threshold must not be truncated")

	// At or above threshold with a pinned reader: attempts and reports busy.
	s.SetWALTruncateThresholdForTest(walSize)
	s.SetCheckpointBusyLimitForTest(20 * time.Millisecond)
	assert.True(s.WALOversized())

	reader, err := sql.Open("sqlite3", dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = reader.Close() })
	readerTx, err := reader.BeginTx(t.Context(), nil)
	require.NoError(err)
	var n int
	require.NoError(readerTx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&n))
	_, err = s.db.DB.ExecContext(t.Context(), `UPDATE messages SET snippet = 'after reader snapshot'`)
	require.NoError(err)

	ran, err = s.CheckpointWALIfOversized(t.Context())
	require.ErrorIs(err, errWALCheckpointBusy)
	assert.True(ran)

	// Once the reader clears, the oversized WAL truncates to 0 bytes.
	require.NoError(readerTx.Rollback())
	ran, err = s.CheckpointWALIfOversized(t.Context())
	require.NoError(err)
	assert.True(ran)
	assert.Zero(s.WALBytes())
	assert.False(s.WALOversized())
}

func TestTruncateOversizedWALAfterSyncRespectsCooldown(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	s := sqliteTestStoreAt(t, dbPath)

	src, err := s.GetOrCreateSourceContext(t.Context(), "gmail", "wal-cooldown@example.com")
	require.NoError(err)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	s.walTruncateNow = func() time.Time { return now }
	s.syncOptimizeNow = func() time.Time { return now }
	s.SetWALTruncateThresholdForTest(1)

	completeOneSync := func() {
		t.Helper()
		syncID, startErr := s.StartSyncContext(t.Context(), src.ID, "incremental")
		require.NoError(startErr)
		require.NoError(s.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, src.ID, "cursor"))
	}

	// First completion sees WAL >= 1 byte and truncates it to 0.
	completeOneSync()
	assert.Zero(s.WALBytes(), "first sync over threshold truncates WAL")

	// A second completion inside walTruncateCooldown skips truncation.
	now = now.Add(time.Minute)
	completeOneSync()
	assert.Positive(s.WALBytes(), "sync within cooldown skips WAL truncation")

	// Once cooldown elapses, the next completion truncates again.
	now = now.Add(walTruncateCooldown)
	completeOneSync()
	assert.Zero(s.WALBytes(), "sync after cooldown truncates WAL again")
}

func TestCheckpointWALPassiveContextHonorsDeadlineWaitingForPool(t *testing.T) {
	// The pool wait blocks on channels, so the bubble's clock jumps to the deadline.
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		dbPath := filepath.Join(t.TempDir(), "archive.db")
		s := sqliteTestStoreAt(t, dbPath)
		s.db.SetMaxOpenConns(1)

		held, err := s.db.Conn(t.Context())
		require.NoError(err)
		defer func() { _ = held.Close() }()

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err = s.CheckpointWALPassive(ctx)
		require.ErrorIs(err, context.DeadlineExceeded)
	})
}

func TestDailyMaintenanceRepairsSampledMessageStatistics(t *testing.T) {
	for _, failAnalysis := range []bool{false, true} {
		t.Run(fmt.Sprintf("analysis_error=%t", failAnalysis), func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
			require.NoError(err)
			defer func() { _ = s.Close() }()
			s.db.SetMaxOpenConns(2)
			s.db.SetMaxIdleConns(2)
			require.NoError(s.InitSchema())
			seedLiveMessages(t, s, 210)
			_, err = s.db.Exec(`INSERT INTO sources (id, source_type, identifier) VALUES
				(2, 'gmail', 'second@example.com'), (3, 'gmail', 'third@example.com');
				UPDATE messages SET source_id = (id % 3) + 1,
				 sent_at = datetime('2015-01-01', '+' || id || ' hours');
				PRAGMA analysis_limit=100; ANALYZE messages`)
			require.NoError(err)
			var sampled string
			require.NoError(s.db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'`).Scan(&sampled))
			assert.NotEqual("210 70", sampled)

			plan := func(conn *sql.Conn) string {
				var id, parent, unused int
				var detail string
				require.NoError(conn.QueryRowContext(t.Context(), `EXPLAIN QUERY PLAN SELECT id FROM messages
					WHERE source_id=1 AND sent_at>='2015-05-01' AND sent_at<'2015-05-08'`).Scan(&id, &parent, &unused, &detail))
				return detail
			}
			if failAnalysis {
				// Model old statistics that make the source index look selective.
				_, err = s.db.Exec(`UPDATE sqlite_stat1 SET stat='210 1' WHERE idx='idx_messages_source'`)
				require.NoError(err)
				var held []*sql.Conn
				for range 2 {
					conn, err := s.db.Conn(t.Context())
					require.NoError(err)
					held = append(held, conn)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), "ANALYZE sqlite_schema")
					require.NoError(err)
					require.NoError(conn.Raw(func(raw any) error {
						c, ok := sqliteutil.SQLiteConnection(raw)
						require.True(ok)
						c.RegisterAuthorizer(func(action int, table, _, _ string) int {
							if action == sqlite3.SQLITE_ANALYZE && table == "messages" {
								return sqlite3.SQLITE_DENY
							}
							return sqlite3.SQLITE_OK
						})
						return nil
					}))
				}
				// A child has committed exact statistics while serving connections
				// still hold the old values. The full scan will be denied.
				_, err = held[0].ExecContext(t.Context(), `UPDATE sqlite_stat1 SET stat='210 70' WHERE idx='idx_messages_source'`)
				require.NoError(err)
				for _, conn := range held {
					require.Contains(plan(conn), "idx_messages_source",
						"each connection must retain a stale plan after exact statistics are committed")
					require.NoError(conn.Close())
				}
			}
			report, err := s.RunDailyMaintenance(t.Context())
			require.NoError(err)
			if failAnalysis {
				require.Error(report.OptimizeErr)
			} else {
				require.NoError(report.OptimizeErr)
				var exact string
				require.NoError(s.db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'`).Scan(&exact))
				assert.Equal("210 70", exact)
			}
			if failAnalysis {
				for range 2 {
					conn, err := s.db.Conn(t.Context())
					require.NoError(err)
					defer func() { _ = conn.Close() }()
					assert.Contains(plan(conn), "idx_messages_sent_at",
						"each connection must reload statistics despite the analysis error")
				}
			}
		})
	}
}

func TestIngestRefreshesSQLitePlannerStatisticsDuringLargeImport(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	s.db.SetMaxOpenConns(2)
	s.db.SetMaxIdleConns(2)
	s.ingestPlannerMinGrowth = 20

	var refreshes int
	s.ingestPlannerHook = func() { refreshes++ }

	src, err := s.GetOrCreateSourceContext(t.Context(), "mbox", "import@example.com")
	require.NoError(err)
	convID, err := s.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread")
	require.NoError(err)

	makePersistData := func(seq int) *MessagePersistData {
		sentAt := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(seq) * 24 * time.Hour)
		return &MessagePersistData{
			Message: &Message{
				SourceID:        src.ID,
				ConversationID:  convID,
				SourceMessageID: fmt.Sprintf("msg-%d", seq),
				MessageType:     "email",
				Subject:         sql.NullString{String: fmt.Sprintf("Subject %d", seq), Valid: true},
				Snippet:         sql.NullString{String: "body snippet", Valid: true},
				SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			},
			BodyText: sql.NullString{String: fmt.Sprintf("Message body %d", seq), Valid: true},
		}
	}

	// Simulate an initial 1-message test import whose sync completion writes
	// 1-row sqlite_stat1 statistics.
	syncID, err := s.StartSyncContext(t.Context(), src.ID, "full")
	require.NoError(err)
	_, err = s.PersistMessageContext(t.Context(), makePersistData(0))
	require.NoError(err)
	require.NoError(s.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, src.ID, "cursor-1"))
	assert.Zero(refreshes, "a 1-message import must not trigger mid-import refresh")

	statRows, present, err := s.sqliteMessagesStatRows(t.Context())
	require.NoError(err)
	require.True(present)
	assert.Equal(int64(1), statRows)

	const rangeQuery = `EXPLAIN QUERY PLAN
		SELECT id FROM messages
		WHERE source_id = ? AND sent_at >= ? AND sent_at < ?`
	queryArgs := []any{src.ID, "2020-01-10 00:00:00", "2020-01-12 00:00:00"}
	planFor := func(conn *sql.Conn) string {
		rows, queryErr := conn.QueryContext(t.Context(), rangeQuery, queryArgs...)
		require.NoError(queryErr)
		defer func() { require.NoError(rows.Close()) }()
		var details strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(rows.Scan(&id, &parent, &unused, &detail))
			details.WriteString(detail)
			details.WriteByte('\n')
		}
		require.NoError(rows.Err())
		return details.String()
	}

	// Prime both pooled connections with the stale 1-row statistics, which
	// causes SQLite to plan a full table scan instead of using idx_messages_sent_at.
	first, err := s.db.Conn(t.Context())
	require.NoError(err)
	second, err := s.db.Conn(t.Context())
	require.NoError(err)
	for _, conn := range []*sql.Conn{first, second} {
		assert.Contains(planFor(conn), "SCAN messages")
	}
	require.NoError(first.Close())
	require.NoError(second.Close())

	// Persist 25 new messages in a batch (simulating a large import still in
	// progress, without completing the sync).
	batch := make([]*MessagePersistData, 25)
	for i := range batch {
		batch[i] = makePersistData(i + 1)
	}
	_, err = s.PersistMessagesContext(t.Context(), batch)
	require.NoError(err)
	assert.Equal(1, refreshes, "growing past the initial threshold must trigger a sampled refresh")

	statRows, present, err = s.sqliteMessagesStatRows(t.Context())
	require.NoError(err)
	require.True(present)
	assert.Equal(int64(26), statRows, "mid-import refresh must update sqlite_stat1")

	// FTS5 _data shadow tables must remain without planner statistics.
	var ftsDataStats int
	require.NoError(s.db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM sqlite_stat1
		WHERE stat IS NOT NULL AND tbl LIKE '%_fts_data'
	`).Scan(&ftsDataStats))
	assert.Zero(ftsDataStats, "mid-import refresh must keep planner statistics off FTS5 _data tables")

	// Every pooled connection must immediately pick up the refreshed plan.
	first, err = s.db.Conn(t.Context())
	require.NoError(err)
	second, err = s.db.Conn(t.Context())
	require.NoError(err)
	for _, conn := range []*sql.Conn{first, second} {
		assert.Contains(planFor(conn), "idx_messages_sent_at",
			"serving connections must reload refreshed statistics during an ongoing import")
	}
	require.NoError(first.Close())
	require.NoError(second.Close())

	// Re-importing existing messages (updates, not inserts) must not advance the counter.
	_, err = s.PersistMessagesContext(t.Context(), batch)
	require.NoError(err)
	assert.Equal(1, refreshes, "updating existing messages must not trigger another refresh")

	// Geometric throttling: with 26 analyzed rows, the next refresh waits for
	// 26*3 = 78 new messages rather than refreshing every 20 messages.
	nextBatch := make([]*MessagePersistData, 40)
	for i := range nextBatch {
		nextBatch[i] = makePersistData(100 + i)
	}
	_, err = s.PersistMessagesContext(t.Context(), nextBatch)
	require.NoError(err)
	assert.Equal(1, refreshes, "growth below the geometric multiplier must not refresh yet")

	finalBatch := make([]*MessagePersistData, 40)
	for i := range finalBatch {
		finalBatch[i] = makePersistData(200 + i)
	}
	_, err = s.PersistMessagesContext(t.Context(), finalBatch)
	require.NoError(err)
	assert.Equal(2, refreshes, "crossing the geometric threshold must trigger the next refresh")

	statRows, present, err = s.sqliteMessagesStatRows(t.Context())
	require.NoError(err)
	require.True(present)
	assert.Equal(int64(106), statRows)
}

func TestIngestPlannerRefreshRetriesReloadWhenConnectionBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
		s.db.SetMaxOpenConns(2)
		s.db.SetMaxIdleConns(2)
		s.ingestPlannerMinGrowth = 10

		src, err := s.GetOrCreateSourceContext(t.Context(), "mbox", "busy@example.com")
		require.NoError(err)
		convID, err := s.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread")
		require.NoError(err)

		makePersistData := func(seq int) *MessagePersistData {
			return &MessagePersistData{
				Message: &Message{
					SourceID:        src.ID,
					ConversationID:  convID,
					SourceMessageID: fmt.Sprintf("busy-%d", seq),
					MessageType:     "email",
					Subject:         sql.NullString{String: fmt.Sprintf("Subject %d", seq), Valid: true},
					SentAt:          sql.NullTime{Time: time.Date(2020, 1, 1, seq, 0, 0, 0, time.UTC), Valid: true},
				},
			}
		}

		syncID, err := s.StartSyncContext(t.Context(), src.ID, "full")
		require.NoError(err)
		_, err = s.PersistMessageContext(t.Context(), makePersistData(0))
		require.NoError(err)
		require.NoError(s.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, src.ID, "cursor-1"))

		// Hold one pooled connection busy (simulating a long-running search)
		// while the importer persists a batch on the other connection.
		busy, err := s.db.Conn(t.Context())
		require.NoError(err)
		t.Cleanup(func() { _ = busy.Close() })

		batch1 := make([]*MessagePersistData, 10)
		for i := range batch1 {
			batch1[i] = makePersistData(i + 1)
		}
		_, err = s.PersistMessagesContext(t.Context(), batch1)
		require.NoError(err, "busy serving connection must not fail message persistence")

		// Even though reloading the busy connection timed out, sqlite_stat1 was
		// still refreshed on disk and a reload is marked pending.
		statRows, present, err := s.sqliteMessagesStatRows(t.Context())
		require.NoError(err)
		require.True(present)
		assert.Equal(int64(11), statRows)
		assert.True(s.ingestStatsReloadPending.Load())

		// Release the busy connection; the next threshold check reloads it.
		require.NoError(busy.Close())
		batch2 := make([]*MessagePersistData, 10)
		for i := range batch2 {
			batch2[i] = makePersistData(100 + i)
		}
		_, err = s.PersistMessagesContext(t.Context(), batch2)
		require.NoError(err)
		assert.False(s.ingestStatsReloadPending.Load(), "pending reload must complete once connections are idle")
	})
}
