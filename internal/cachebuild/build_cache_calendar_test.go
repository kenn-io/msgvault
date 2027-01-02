package cachebuild

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/query/cachepub"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/testutil"
)

// TestBuildCache_ExportsCalendarEvents builds an archive that holds nothing but
// calendar events. Their attendees and conversations reach the cache, times are
// UTC, and the cache is current afterwards.
func TestBuildCache_ExportsCalendarEvents(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(err)
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(err)

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	mock := gcal.NewMockAPI()
	mock.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
	mock.FullEvents["primary"] = [][]gcal.Event{{
		{
			ID:        "paris-morning",
			Status:    gcal.StatusConfirmed,
			Summary:   "Paris standup",
			Organizer: gcal.Person{Email: "alice@example.com", DisplayName: "Alice", Self: true},
			Attendees: []gcal.Attendee{{Email: "bob@example.com", DisplayName: "Bob"}},
			Start:     gcal.EventDateTime{DateTime: time.Date(2026, 3, 10, 9, 0, 0, 0, paris), TimeZone: "Europe/Paris"},
			End:       gcal.EventDateTime{DateTime: time.Date(2026, 3, 10, 9, 30, 0, 0, paris), TimeZone: "Europe/Paris"},
		},
		{
			ID:        "ny-new-years-eve",
			Status:    gcal.StatusConfirmed,
			Summary:   "New Year countdown",
			Organizer: gcal.Person{Email: "alice@example.com", DisplayName: "Alice", Self: true},
			Start:     gcal.EventDateTime{DateTime: time.Date(2025, 12, 31, 22, 30, 0, 0, newYork), TimeZone: "America/New_York"},
			End:       gcal.EventDateTime{DateTime: time.Date(2025, 12, 31, 23, 30, 0, 0, newYork), TimeZone: "America/New_York"},
		},
		{
			ID:                "cancelled-paris",
			Status:            gcal.StatusCancelled,
			RecurringEventID:  "series-1",
			OriginalStartTime: gcal.EventDateTime{DateTime: time.Date(2026, 3, 11, 9, 0, 0, 0, paris), TimeZone: "Europe/Paris"},
		},
	}}
	mock.FullSyncToken["primary"] = "T1"
	_, err = calsync.New(mock, st, calsync.Options{AccountEmail: "alice@example.com"}).Full(t.Context())
	require.NoError(err)

	// Verify SQLite stores sent_at in UTC while metadata preserves the original offset.
	var rawSentAt, metaJSON string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT CAST(sent_at AS TEXT), metadata
		FROM messages
		WHERE source_message_id = 'paris-morning'`).Scan(&rawSentAt, &metaJSON))
	assert.Contains(rawSentAt, "2026-03-10 08:00:00", "SQLite sent_at should be stored in UTC")
	assert.NotContains(rawSentAt, "+01:00", "SQLite sent_at must not carry a non-UTC offset")
	var meta map[string]any
	require.NoError(json.Unmarshal([]byte(metaJSON), &meta))
	assert.Equal("2026-03-10T09:00:00+01:00", meta["start"], "metadata.start preserves original offset")

	bobID, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	require.NoError(err)
	require.NoError(st.Close())

	result, err := Build(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err)
	assert.Equal(int64(3), result.ExportedCount)
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Equal(result.MaxMessageID, state.LastMessageID, "state records the covered calendar-event watermark")
	repeated, err := Build(t.Context(), dbPath, analyticsDir, false)
	require.NoError(err)
	assert.True(repeated.Skipped, "a calendar-only cache must not be rebuilt again")

	duckDB, err := sql.Open("duckdb", smallDuckDB)
	require.NoError(err)
	defer func() { _ = duckDB.Close() }()

	pattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	type wantRow struct {
		sentAt time.Time
		year   int
		month  int
	}
	want := map[string]wantRow{
		"paris-morning":                 {time.Date(2026, 3, 10, 8, 0, 0, 0, time.UTC), 2026, 3},
		"ny-new-years-eve":              {time.Date(2026, 1, 1, 3, 30, 0, 0, time.UTC), 2026, 1},
		"series-1|2026-03-11T08:00:00Z": {time.Date(2026, 3, 11, 8, 0, 0, 0, time.UTC), 2026, 3},
	}

	rows, err := duckDB.QueryContext(t.Context(), `
		SELECT source_message_id, sent_at, year, month
		FROM read_parquet(?, hive_partitioning=true)
		WHERE message_type = 'calendar_event'`, pattern)
	require.NoError(err)
	defer func() { _ = rows.Close() }()

	seen := 0
	for rows.Next() {
		var smid string
		var gotTime time.Time
		var year, month int
		require.NoError(rows.Scan(&smid, &gotTime, &year, &month))
		w, ok := want[smid]
		require.True(ok, "unexpected source_message_id %q", smid)
		assert.Equal(w.sentAt, gotTime.UTC(), "sent_at for %s", smid)
		assert.Equal(w.year, year, "year partition for %s", smid)
		assert.Equal(w.month, month, "month for %s", smid)
		seen++
	}
	require.NoError(rows.Err())
	assert.Equal(len(want), seen)
	var attendees, conversations int
	require.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?) WHERE participant_id = ?`,
		filepath.Join(analyticsDir, "message_recipients", "*.parquet"), bobID).Scan(&attendees))
	assert.Equal(1, attendees, "calendar attendee should be exported")
	require.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?) WHERE conversation_type = 'calendar'`,
		filepath.Join(analyticsDir, "conversations", "*.parquet")).Scan(&conversations))
	assert.Positive(conversations, "calendar conversations should be exported")
}
