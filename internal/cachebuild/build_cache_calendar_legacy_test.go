package cachebuild

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type legacyCalendarCase struct {
	id         string
	rawSentAt  string
	wantUTC    time.Time
	wantYear   int
	wantMonth  int
	wantDayKey string
}

func legacyCalendarCases() []legacyCalendarCase {
	cases := []legacyCalendarCase{
		{
			id:         "paris-cet",
			rawSentAt:  "2026-03-10 09:00:00+01:00",
			wantUTC:    time.Date(2026, 3, 10, 8, 0, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  3,
			wantDayKey: "2026-03-10",
		},
		{
			id:         "paris-cest-dst",
			rawSentAt:  "2026-07-10 09:00:00+02:00",
			wantUTC:    time.Date(2026, 7, 10, 7, 0, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  7,
			wantDayKey: "2026-07-10",
		},
		{
			id:         "ny-est-cross-year",
			rawSentAt:  "2025-12-31 22:30:00-05:00",
			wantUTC:    time.Date(2026, 1, 1, 3, 30, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  1,
			wantDayKey: "2026-01-01",
		},
		{
			id:         "ny-edt-dst",
			rawSentAt:  "2026-06-15 21:15:00-04:00",
			wantUTC:    time.Date(2026, 6, 16, 1, 15, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  6,
			wantDayKey: "2026-06-16",
		},
		{
			id:         "athens-cross-year-back",
			rawSentAt:  "2026-01-01 00:30:00+02:00",
			wantUTC:    time.Date(2025, 12, 31, 22, 30, 0, 0, time.UTC),
			wantYear:   2025,
			wantMonth:  12,
			wantDayKey: "2025-12-31",
		},
		{
			id:         "rfc3339-t-separator",
			rawSentAt:  "2026-03-10T09:00:00+01:00",
			wantUTC:    time.Date(2026, 3, 10, 8, 0, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  3,
			wantDayKey: "2026-03-10",
		},
		{
			id:         "fractional-seconds",
			rawSentAt:  "2026-03-10 09:00:00.250000+01:00",
			wantUTC:    time.Date(2026, 3, 10, 8, 0, 0, 250_000_000, time.UTC),
			wantYear:   2026,
			wantMonth:  3,
			wantDayKey: "2026-03-10",
		},
		{
			id:         "all-day-utc",
			rawSentAt:  "2026-04-01 00:00:00+00:00",
			wantUTC:    time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  4,
			wantDayKey: "2026-04-01",
		},
		{
			id:         "offset-free-naive-utc",
			rawSentAt:  "2026-05-20 14:45:00",
			wantUTC:    time.Date(2026, 5, 20, 14, 45, 0, 0, time.UTC),
			wantYear:   2026,
			wantMonth:  5,
			wantDayKey: "2026-05-20",
		},
	}
	// Every 15-minute offset from -12:00 through +14:00.
	noon := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for offsetMin := -12 * 60; offsetMin <= 14*60; offsetMin += 15 {
		local := noon.In(time.FixedZone("", offsetMin*60))
		cases = append(cases, legacyCalendarCase{
			id:         "offset" + local.Format("-07:00"),
			rawSentAt:  local.Format("2006-01-02 15:04:05-07:00"),
			wantUTC:    noon,
			wantYear:   2026,
			wantMonth:  3,
			wantDayKey: "2026-03-10",
		})
	}
	return cases
}

// addLegacyCalendarRows stores sent_at exactly as given. Current writers
// always store UTC, so the rows cannot come from the store API.
func addLegacyCalendarRows(t *testing.T, st *store.Store, cases []legacyCalendarCase) {
	t.Helper()
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, tc := range cases {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO messages (
				conversation_id, source_id, source_message_id, message_type,
				sent_at, sender_id, is_from_me, subject, snippet, size_estimate
			) VALUES (1, 1, ?, ?, ?, 1, 1, ?, ?, 10)`,
			tc.id, gcal.MessageTypeCalendarEvent, tc.rawSentAt, tc.id, tc.id)
		require.NoError(t, err, "insert legacy row %s", tc.id)
	}
	_, err = tx.ExecContext(t.Context(), `INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name)
		SELECT id, 1, 'from', 'Alice' FROM messages m
		WHERE NOT EXISTS (SELECT 1 FROM message_recipients r WHERE r.message_id = m.id)`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

// scannerUnavailable reports why the SQLite extension cannot load. The answer
// is the same for every test.
var scannerUnavailable = sync.OnceValue(func() error {
	probe, err := sql.Open("duckdb", smallDuckDB)
	if err != nil {
		return err
	}
	_, err = probe.Exec("INSTALL sqlite; LOAD sqlite;") //nolint:noctx // The probe is shared by every test, so no test's context fits it.
	return errors.Join(err, probe.Close())
})

func configureCacheSnapshotPath(t *testing.T, forceCSV bool) {
	t.Helper()
	oldGOOS := cacheSnapshotGOOS
	cacheSnapshotGOOS = "linux"
	t.Cleanup(func() { cacheSnapshotGOOS = oldGOOS })

	if forceCSV {
		t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
		return
	}
	t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "")
	if err := scannerUnavailable(); err != nil {
		t.Skipf("DuckDB sqlite extension unavailable: %v", err)
	}
}

var cacheSnapshotTestModes = []struct {
	name     string
	forceCSV bool
}{
	{name: "sqlite_scanner", forceCSV: false},
	{name: "csv_fallback", forceCSV: true},
}

func TestBuildCache_RepairsLegacyOffsetTimestamps(t *testing.T) {
	cases := legacyCalendarCases()

	for _, mode := range cacheSnapshotTestModes {
		t.Run(mode.name, func(t *testing.T) {
			configureCacheSnapshotPath(t, mode.forceCSV)
			assert := assert.New(t)
			require := require.New(t)

			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "msgvault.db")
			analyticsDir := filepath.Join(tmp, "analytics")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			_, err := st.DB().ExecContext(t.Context(), `
				INSERT INTO sources (id, source_type, identifier) VALUES (1, ?, 'alice@example.com/primary');
				INSERT INTO participants (id, email_address, display_name, domain) VALUES (1, 'alice@example.com', 'Alice', 'example.com');`, gcal.SourceType)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
				VALUES (1, 1, 'event:legacy', ?)`, gcal.ConversationType)
			require.NoError(err)

			// The scanner reads appended rows with another query than the first
			// build. The CSV reader uses the same one.
			addLegacyCalendarRows(t, st, cases[1:])
			if mode.forceCSV {
				addLegacyCalendarRows(t, st, cases[:1])
			}
			_, err = Build(t.Context(), dbPath, analyticsDir, true)
			require.NoError(err)
			if !mode.forceCSV {
				addLegacyCalendarRows(t, st, cases[:1])
				result, err := Build(t.Context(), dbPath, analyticsDir, false)
				require.NoError(err)
				require.Equal(int64(1), result.StagedCount, "the second build must append")
			}

			// Verify raw Parquet values, year partitions, and month columns.
			duckDB, err := sql.Open("duckdb", smallDuckDB)
			require.NoError(err)
			defer func() { _ = duckDB.Close() }()

			pattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
			wantByID := make(map[string]legacyCalendarCase, len(cases))
			for _, tc := range cases {
				wantByID[tc.id] = tc
			}

			rows, err := duckDB.QueryContext(t.Context(), `
			SELECT source_message_id, sent_at, year, month, typeof(sent_at)
			FROM read_parquet(?, hive_partitioning=true)`, pattern)
			require.NoError(err)
			defer func() { _ = rows.Close() }()

			seen := 0
			for rows.Next() {
				var smid, colType string
				var gotTime time.Time
				var year, month int
				require.NoError(rows.Scan(&smid, &gotTime, &year, &month, &colType))
				tc, ok := wantByID[smid]
				require.True(ok, "unexpected row %q", smid)
				assert.Equal("TIMESTAMP", colType, "Parquet sent_at column type for %s", smid)
				assert.Equal(tc.wantUTC, gotTime.UTC(), "sent_at for %s (raw %q)", smid, tc.rawSentAt)
				assert.Equal(tc.wantYear, year, "year partition for %s", smid)
				assert.Equal(tc.wantMonth, month, "month for %s", smid)
				seen++
			}
			require.NoError(rows.Err())
			assert.Equal(len(cases), seen)

			// Verify SQLite and DuckDB query engines agree on both message timestamps
			// and UTC day buckets.
			sqliteDB, err := sql.Open("sqlite3", dbPath+"?mode=ro")
			require.NoError(err)
			defer func() { _ = sqliteDB.Close() }()

			sqliteEngine := query.NewSQLiteEngine(sqliteDB)
			duckEngine, err := analytics.Open(t.Context(), analyticsDir, dbPath, sqliteDB)
			require.NoError(err)
			defer func() { _ = duckEngine.Close() }()

			filter := query.MessageFilter{
				MessageType: gcal.MessageTypeCalendarEvent,
				Pagination:  query.Pagination{Limit: len(cases) + 10},
			}
			sqliteMsgs, err := sqliteEngine.ListMessages(t.Context(), filter)
			require.NoError(err)
			duckMsgs, err := duckEngine.ListMessages(t.Context(), filter)
			require.NoError(err)
			require.Len(sqliteMsgs, len(cases))
			require.Len(duckMsgs, len(cases))

			sqliteByKey := make(map[string]time.Time, len(sqliteMsgs))
			for _, m := range sqliteMsgs {
				sqliteByKey[m.SourceMessageID] = m.SentAt.UTC()
			}
			for _, m := range duckMsgs {
				assert.Equal(sqliteByKey[m.SourceMessageID], m.SentAt.UTC(),
					"DuckDB and SQLite disagree on sent_at for %s", m.SourceMessageID)
				assert.Equal(wantByID[m.SourceMessageID].wantUTC, m.SentAt.UTC(),
					"DuckDB engine sent_at for %s", m.SourceMessageID)
			}

			// Check day-bucket aggregation matches expected UTC dates.
			aggOpts := query.AggregateOptions{
				TimeGranularity: query.TimeDay,
				Limit:           100,
			}
			dayFilter := query.MessageFilter{MessageType: gcal.MessageTypeCalendarEvent}
			sqliteDays, err := sqliteEngine.SubAggregate(t.Context(), dayFilter, query.ViewTime, aggOpts)
			require.NoError(err)
			duckDays, err := duckEngine.SubAggregate(t.Context(), dayFilter, query.ViewTime, aggOpts)
			require.NoError(err)

			wantDayCounts := make(map[string]int64)
			for _, tc := range cases {
				wantDayCounts[tc.wantDayKey]++
			}
			toMap := func(rows []query.AggregateRow) map[string]int64 {
				m := make(map[string]int64, len(rows))
				for _, r := range rows {
					m[r.Key] = r.Count
				}
				return m
			}
			assert.Equal(wantDayCounts, toMap(duckDays), "DuckDB UTC day buckets")
			assert.Equal(toMap(sqliteDays), toMap(duckDays), "SQLite vs DuckDB day buckets")
		})
	}
}
