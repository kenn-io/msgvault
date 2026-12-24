package query

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// testEnv encapsulates the DB, Engine, and Context setup for tests.
type testEnv struct {
	*dbtest.TestDB

	Engine *SQLiteEngine
	Ctx    context.Context
}

// newTestEnv creates a test environment with an in-memory SQLite database and test data.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dbtest.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	tdb.SeedStandardDataSet()
	return &testEnv{
		TestDB: tdb,
		Engine: NewSQLiteEngine(tdb.DB),
		Ctx:    t.Context(),
	}
}

// MustListMessages calls ListMessages and fails the test on error.
func (e *testEnv) MustListMessages(filter MessageFilter) []MessageSummary {
	e.T.Helper()
	messages, err := e.Engine.ListMessages(e.Ctx, filter)
	require.NoError(e.T, err, "ListMessages")
	return messages
}

// SetFromName sets the per-message From-header display name
// (message_recipients.display_name) for a message's 'from' row.
func (e *testEnv) SetFromName(messageID int64, name string) {
	e.T.Helper()
	_, err := e.DB.ExecContext(
		e.T.Context(),
		`UPDATE message_recipients SET display_name = ? WHERE message_id = ? AND recipient_type = 'from'`,
		name, messageID)
	require.NoError(e.T, err, "SetFromName")
}

// SetRecipientName sets the per-message display name
// (message_recipients.display_name) for a message's to/cc/bcc row addressed
// to the given participant.
func (e *testEnv) SetRecipientName(messageID, participantID int64, name string) {
	e.T.Helper()
	_, err := e.DB.ExecContext(
		e.T.Context(),
		`UPDATE message_recipients SET display_name = ?
		 WHERE message_id = ? AND participant_id = ? AND recipient_type IN ('to', 'cc', 'bcc')`,
		name, messageID, participantID)
	require.NoError(e.T, err, "SetRecipientName")
}

// MustSearch calls Search and fails the test on error.
func (e *testEnv) MustSearch(q *search.Query, limit, offset int) []MessageSummary {
	e.T.Helper()
	results, err := e.Engine.Search(e.Ctx, q, limit, offset)
	require.NoError(e.T, err, "Search")
	return results
}

// MustGetTotalStats calls GetTotalStats and fails the test on error.
func (e *testEnv) MustGetTotalStats(opts StatsOptions) *TotalStats {
	e.T.Helper()
	stats, err := e.Engine.GetTotalStats(e.Ctx, opts)
	require.NoError(e.T, err, "GetTotalStats")
	return stats
}

// MustGetTextStats calls GetTextStats and fails the test on error.
func (e *testEnv) MustGetTextStats(opts TextStatsOptions) *TotalStats {
	e.T.Helper()
	stats, err := e.Engine.GetTextStats(e.Ctx, opts)
	require.NoError(e.T, err, "GetTextStats")
	return stats
}

// EnableFTS creates the FTS5 table, populates it, and re-creates the engine
// to clear cached FTS state.
func (e *testEnv) EnableFTS() {
	e.T.Helper()
	e.TestDB.EnableFTS()
	// Re-create engine to clear cached FTS state.
	e.Engine = NewSQLiteEngine(e.DB)
}

// aggExpectation describes an expected key/count pair in aggregate results.
type aggExpectation struct {
	Key   string
	Count int64
}

// aggRowMap builds a map from key to count, failing on duplicate keys.
func aggRowMap(t *testing.T, rows []AggregateRow) map[string]int64 {
	t.Helper()
	m := make(map[string]int64, len(rows))
	for _, r := range rows {
		_, exists := m[r.Key]
		assert.False(t, exists, "duplicate key %q in results", r.Key)
		m[r.Key] = r.Count
	}
	return m
}

// assertRowsContain verifies that a subset of expected key/count pairs exist
// in the aggregate rows (order-independent). Also checks for duplicate keys.
func assertRowsContain(t *testing.T, rows []AggregateRow, want []aggExpectation) {
	t.Helper()
	m := aggRowMap(t, rows)
	for _, w := range want {
		got, ok := m[w.Key]
		if !assert.True(t, ok, "key %q not found in results", w.Key) {
			continue
		}
		assert.Equal(t, w.Count, got, "key %q count", w.Key)
	}
}

// assertRow finds a single key in the aggregate rows and asserts its count is 1.
func assertRow(t *testing.T, rows []AggregateRow, key string) {
	t.Helper()
	m := aggRowMap(t, rows)
	got, ok := m[key]
	if !assert.True(t, ok, "key %q not found in results", key) {
		return
	}
	assert.Equal(t, int64(1), got, "key %q count", key)
}

// assertAggRows verifies that aggregate rows contain the expected key/count pairs
// in the exact order given. This ensures both correctness and default sort behavior.
// Also checks for duplicate keys.
func assertAggRows(t *testing.T, rows []AggregateRow, want []aggExpectation) {
	t.Helper()
	aggRowMap(t, rows) // checks for duplicates
	assert.Len(t, rows, len(want), "aggregate rows length")
	for i := range want {
		if i >= len(rows) {
			break
		}
		assert.Equal(t, want[i].Key, rows[i].Key, "row[%d] key", i)
		assert.Equal(t, want[i].Count, rows[i].Count, "row[%d] (key %q) count", i, rows[i].Key)
	}
}

// assertSearchCount runs a search and verifies the number of results.
func assertSearchCount(t *testing.T, env *testEnv, q *search.Query, want int) []MessageSummary {
	t.Helper()
	results := env.MustSearch(q, 100, 0)
	assert.Len(t, results, want, "Search(%+v)", q)
	return results
}

// assertAllResults verifies that every result satisfies the given predicate.
func assertAllResults(t *testing.T, results []MessageSummary, desc string, pred func(MessageSummary) bool) {
	t.Helper()
	for _, r := range results {
		assert.True(t, pred(r), "result id=%d did not satisfy %s", r.ID, desc)
	}
}

// newTestEnvWithEmptyBuckets creates a test DB with messages that have
// empty senders, recipients, domains, and labels for testing MatchEmpty* filters.
func newTestEnvWithEmptyBuckets(t *testing.T) *testEnv {
	t.Helper()

	env := newTestEnv(t)

	// Resolve participant IDs dynamically to avoid coupling to seed order.
	aliceID := env.MustLookupParticipant("alice@example.com")
	bobID := env.MustLookupParticipant("bob@company.org")

	// Participant with empty domain
	emptyDomainID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("nodomain@"),
		DisplayName: new("No Domain User"),
		Domain:      "",
	})

	// Message with no sender (msg6)
	env.AddMessage(dbtest.MessageOpts{
		Subject: "No Sender",
		SentAt:  "2024-04-01 10:00:00",
	})

	// Message with no recipients (msg7)
	env.AddMessage(dbtest.MessageOpts{
		Subject: "No Recipients",
		SentAt:  "2024-04-02 10:00:00",
		FromID:  aliceID,
	})

	// Message with empty domain sender (msg8)
	env.AddMessage(dbtest.MessageOpts{
		Subject: "Empty Domain",
		SentAt:  "2024-04-03 10:00:00",
		FromID:  emptyDomainID,
		ToIDs:   []int64{aliceID},
	})

	// Message with no labels (msg9)
	env.AddMessage(dbtest.MessageOpts{
		Subject: "No Labels",
		SentAt:  "2024-04-04 10:00:00",
		FromID:  aliceID,
		ToIDs:   []int64{bobID},
	})

	return env
}

// createSQLiteSchema creates the archive schema in one transaction. Outside it,
// every schema statement waits for the disk.
func createSQLiteSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	schema, err := os.ReadFile("../store/schema.sql")
	require.NoError(t, err, "read schema")
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), string(schema))
	require.NoError(t, err, "create schema")
	require.NoError(t, tx.Commit())
}
