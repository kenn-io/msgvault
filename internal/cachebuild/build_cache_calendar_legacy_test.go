package cachebuild

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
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
	return []legacyCalendarCase{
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
}

func seedLegacyCalendarRows(t *testing.T, dbPath string, cases []legacyCalendarCase) (int64, int64) {
	t.Helper()
	require := require.New(t)

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := st.GetOrCreateSource(gcal.SourceType, "alice@example.com/primary")
	require.NoError(err)
	aliceID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err)

	for _, tc := range cases {
		convID, err := st.EnsureConversationWithType(src.ID, "event:"+tc.id, gcal.ConversationType, tc.id)
		require.NoError(err)
		res, err := st.DB().ExecContext(t.Context(), `
			INSERT INTO messages (
				conversation_id, source_id, source_message_id, message_type,
				sent_at, sender_id, is_from_me, subject, snippet, size_estimate
			) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, 10)`,
			convID, src.ID, tc.id, gcal.MessageTypeCalendarEvent,
			tc.rawSentAt, aliceID, tc.id, tc.id,
		)
		require.NoError(err, "insert legacy row %s", tc.id)
		msgID, err := res.LastInsertId()
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipients(msgID, "from", []int64{aliceID}, []string{"Alice"}))
	}

	require.NoError(st.Close())
	return src.ID, aliceID
}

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
	probe, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	requireSQLiteScanner(t, probe)
	require.NoError(t, probe.Close())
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
			seedLegacyCalendarRows(t, dbPath, cases)

			result, err := Build(t.Context(), dbPath, analyticsDir, false)
			require.NoError(err)
			require.False(result.Skipped)
			assert.Equal(int64(len(cases)), result.ExportedCount)

			// Verify raw Parquet values, year partitions, and month columns.
			duckDB, err := sql.Open("duckdb", "")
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

func TestBuildCache_RepairsAllQuarterHourOffsets(t *testing.T) {
	// Every 15-minute offset from -12:00 through +14:00 (26*4 + 1 = 105 offsets).
	baseUTC := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var cases []legacyCalendarCase
	for offsetMin := -12 * 60; offsetMin <= 14*60; offsetMin += 15 {
		sign := "+"
		absMin := offsetMin
		if absMin < 0 {
			sign = "-"
			absMin = -absMin
		}
		hours := absMin / 60
		mins := absMin % 60
		loc := time.FixedZone(fmt.Sprintf("UTC%s%02d:%02d", sign, hours, mins), offsetMin*60)
		local := baseUTC.In(loc)
		raw := fmt.Sprintf("%s%s%02d:%02d", local.Format("2006-01-02 15:04:05"), sign, hours, mins)
		cases = append(cases, legacyCalendarCase{
			id:         fmt.Sprintf("offset-%s%02d%02d", sign, hours, mins),
			rawSentAt:  raw,
			wantUTC:    baseUTC,
			wantYear:   2026,
			wantMonth:  3,
			wantDayKey: "2026-03-10",
		})
	}
	require.Len(t, cases, 105)

	for _, mode := range cacheSnapshotTestModes {
		t.Run(mode.name, func(t *testing.T) {
			configureCacheSnapshotPath(t, mode.forceCSV)
			assert := assert.New(t)
			require := require.New(t)

			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "msgvault.db")
			analyticsDir := filepath.Join(tmp, "analytics")
			seedLegacyCalendarRows(t, dbPath, cases)

			result, err := Build(t.Context(), dbPath, analyticsDir, false)
			require.NoError(err)
			require.False(result.Skipped)
			assert.Equal(int64(len(cases)), result.ExportedCount)

			duckDB, err := sql.Open("duckdb", "")
			require.NoError(err)
			defer func() { _ = duckDB.Close() }()

			pattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
			rows, err := duckDB.QueryContext(t.Context(), `
				SELECT source_message_id, sent_at
				FROM read_parquet(?, hive_partitioning=true)`, pattern)
			require.NoError(err)
			defer func() { _ = rows.Close() }()

			seen := 0
			for rows.Next() {
				var smid string
				var gotTime time.Time
				require.NoError(rows.Scan(&smid, &gotTime))
				assert.Equal(baseUTC, gotTime.UTC(), "quarter-hour offset %s", smid)
				seen++
			}
			require.NoError(rows.Err())
			assert.Equal(105, seen)
		})
	}
}

func TestBuildCache_IncrementalBuildRepairsLegacyOffsetTimestamps(t *testing.T) {
	for _, mode := range cacheSnapshotTestModes {
		t.Run(mode.name, func(t *testing.T) {
			configureCacheSnapshotPath(t, mode.forceCSV)
			assert := assert.New(t)
			require := require.New(t)

			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "msgvault.db")
			analyticsDir := filepath.Join(tmp, "analytics")

			srcID, aliceID := seedLegacyCalendarRows(t, dbPath, []legacyCalendarCase{
				{
					id:        "initial-utc",
					rawSentAt: "2026-03-09 10:00:00+00:00",
					wantUTC:   time.Date(2026, 3, 9, 10, 0, 0, 0, time.UTC),
				},
			})

			first, err := Build(t.Context(), dbPath, analyticsDir, false)
			require.NoError(err)
			require.False(first.Skipped)

			// Append a second row with a non-UTC offset after the initial build so
			// the next build takes the incremental (after > 0) path.
			st, err := store.Open(dbPath)
			require.NoError(err)
			convID, err := st.EnsureConversationWithType(srcID, "event:incremental-paris", gcal.ConversationType, "incremental-paris")
			require.NoError(err)
			res, err := st.DB().ExecContext(t.Context(), `
			INSERT INTO messages (
				conversation_id, source_id, source_message_id, message_type,
				sent_at, sender_id, is_from_me, subject, snippet, size_estimate
			) VALUES (?, ?, 'incremental-paris', ?, '2026-03-10 09:00:00+01:00', ?, 1, 'Paris', 'Paris', 10)`,
				convID, srcID, gcal.MessageTypeCalendarEvent, aliceID,
			)
			require.NoError(err)
			msgID, err := res.LastInsertId()
			require.NoError(err)
			require.NoError(st.ReplaceMessageRecipients(msgID, "from", []int64{aliceID}, []string{"Alice"}))
			require.NoError(st.Close())

			second, err := Build(t.Context(), dbPath, analyticsDir, false)
			require.NoError(err)
			require.False(second.Skipped)
			assert.Equal(int64(2), second.ExportedCount)

			// Incremental build appends a second Parquet shard in year=2026.
			shards, err := filepath.Glob(filepath.Join(analyticsDir, "messages", "year=2026", "*.parquet"))
			require.NoError(err)
			assert.GreaterOrEqual(len(shards), 2, "expected incremental build to append a new shard")

			duckDB, err := sql.Open("duckdb", "")
			require.NoError(err)
			defer func() { _ = duckDB.Close() }()

			pattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
			var gotInitial, gotIncremental time.Time
			require.NoError(duckDB.QueryRowContext(t.Context(), `
			SELECT sent_at FROM read_parquet(?, hive_partitioning=true)
			WHERE source_message_id = 'initial-utc'`, pattern).Scan(&gotInitial))
			require.NoError(duckDB.QueryRowContext(t.Context(), `
			SELECT sent_at FROM read_parquet(?, hive_partitioning=true)
			WHERE source_message_id = 'incremental-paris'`, pattern).Scan(&gotIncremental))
			assert.Equal(time.Date(2026, 3, 9, 10, 0, 0, 0, time.UTC), gotInitial.UTC())
			assert.Equal(time.Date(2026, 3, 10, 8, 0, 0, 0, time.UTC), gotIncremental.UTC())
		})
	}
}

func TestBuildCache_SchemaVersionBumpForcesLegacyRebuild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	seedLegacyCalendarRows(t, dbPath, []legacyCalendarCase{
		{
			id:        "paris-cet",
			rawSentAt: "2026-03-10 09:00:00+01:00",
			wantUTC:   time.Date(2026, 3, 10, 8, 0, 0, 0, time.UTC),
		},
	})

	_, err := Build(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err)

	// Simulate an existing cache built on the previous schema version (v40).
	statePath := filepath.Join(analyticsDir, "_last_sync.json")
	rawState, err := os.ReadFile(statePath)
	require.NoError(err)
	var state cachepub.CacheSyncState
	require.NoError(json.Unmarshal(rawState, &state))
	require.Equal(cachepub.CacheSchemaVersion, state.SchemaVersion)

	state.SchemaVersion = cachepub.CacheSchemaVersion - 1
	downgraded, err := json.Marshal(state)
	require.NoError(err)
	require.NoError(os.WriteFile(statePath, downgraded, 0o600))

	staleness := NeedsBuild(dbPath, analyticsDir)
	assert.True(staleness.NeedsBuild, "previous schema version must trigger a rebuild")

	rebuilt, err := Build(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err)
	require.False(rebuilt.Skipped)
	assert.Equal(int64(1), rebuilt.ExportedCount)

	updatedRaw, err := os.ReadFile(statePath)
	require.NoError(err)
	var updated cachepub.CacheSyncState
	require.NoError(json.Unmarshal(updatedRaw, &updated))
	assert.Equal(cachepub.CacheSchemaVersion, updated.SchemaVersion)
}
