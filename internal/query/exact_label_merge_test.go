package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// A merged label view selects one label exactly, while a typed label: operator
// keeps its substring meaning. Work must not also select Workshop.
func TestMergedLabelFilterMatchesExactLabel_SQLite(t *testing.T) {
	t.Parallel()
	dbtest.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	sourceID := tdb.AddSource(dbtest.SourceOpts{Identifier: "owner@example.com"})
	conversationID := tdb.AddConversation(dbtest.ConversationOpts{SourceID: sourceID})
	work := tdb.AddMessage(dbtest.MessageOpts{Subject: "Plan Work", SourceID: sourceID, ConversationID: conversationID})
	workshop := tdb.AddMessage(dbtest.MessageOpts{Subject: "Plan Workshop", SourceID: sourceID, ConversationID: conversationID})
	tdb.AddMessageLabel(work, tdb.AddLabel(dbtest.LabelOpts{SourceID: sourceID, Name: "Work"}))
	tdb.AddMessageLabel(workshop, tdb.AddLabel(dbtest.LabelOpts{SourceID: sourceID, Name: "Workshop"}))
	engine := NewSQLiteEngine(tdb.DB)

	merged := MergeFilterIntoQuery(search.Parse("subject:Plan"), MessageFilter{Label: "work"})
	typed := search.Parse("subject:Plan label:Work")

	rows, err := engine.Search(t.Context(), merged, 50, 0)
	require.NoError(t, err, "Search merged")
	assertMessageIDs(t, rows, []int64{work})
	rows, err = engine.SearchFast(t.Context(), merged, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast merged")
	assertMessageIDs(t, rows, []int64{work})
	count, err := engine.SearchFastCount(t.Context(), merged, MessageFilter{})
	require.NoError(t, err, "SearchFastCount merged")
	assert.Equal(t, int64(1), count, "merged count")

	rows, err = engine.Search(t.Context(), typed, 50, 0)
	require.NoError(t, err, "Search typed")
	assertMessageIDs(t, rows, []int64{work, workshop})
	rows, err = engine.SearchFast(t.Context(), typed, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast typed")
	assertMessageIDs(t, rows, []int64{work, workshop})
}

func TestMergedLabelFilterMatchesExactLabel_DuckDB(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	work := b.AddMessage(MessageOpt{Subject: "Plan Work"})
	workshop := b.AddMessage(MessageOpt{Subject: "Plan Workshop"})
	b.AddMessageLabel(work, b.AddLabel("Work"))
	b.AddMessageLabel(workshop, b.AddLabel("Workshop"))
	engine := b.BuildEngine()

	merged := MergeFilterIntoQuery(search.Parse("subject:Plan"), MessageFilter{Label: "work"})
	typed := search.Parse("subject:Plan label:Work")

	rows, err := engine.SearchFast(t.Context(), merged, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast merged")
	assertMessageIDs(t, rows, []int64{work})
	count, err := engine.SearchFastCount(t.Context(), merged, MessageFilter{})
	require.NoError(t, err, "SearchFastCount merged")
	assert.Equal(t, int64(1), count, "merged count")

	rows, err = engine.SearchFast(t.Context(), typed, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast typed")
	assertMessageIDs(t, rows, []int64{work, workshop})
}

func TestMergedLabelFilterMatchesExactLabel_DuckDBSQLiteFallback(t *testing.T) {
	t.Parallel()
	dbPath, db := seedMessageDetailSenderFixture(t)
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO conversation_policy(conversation_id, effective_tier) VALUES (1, 'full');
		INSERT INTO labels (id, source_id, source_label_id, name, label_type) VALUES
			(1, 1, 'work', 'Work', 'user'),
			(2, 1, 'workshop', 'Workshop', 'user');
		INSERT INTO message_labels (message_id, label_id) VALUES (1, 1), (2, 2);
	`)
	require.NoError(t, err, "seed labels")
	require.NoError(t, db.Close())
	engine, err := NewDuckDBEngine(t.Context(), "", dbPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	if !engine.hasSQLite() {
		t.Skip("DuckDB sqlite_scanner extension unavailable")
	}
	require.Nil(t, engine.sqliteEngine)

	merged := MergeFilterIntoQuery(search.Parse("subject:s"), MessageFilter{Label: "work"})
	rows, err := engine.Search(t.Context(), merged, 10, 0)
	require.NoError(t, err, "Search merged")
	assertMessageIDs(t, rows, []int64{1})
}
