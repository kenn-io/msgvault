package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func seedLiveMessages(tb testing.TB, s *Store, n int) {
	tb.Helper()
	dbtest.SeedLiveMessages(tb, s.DB(), n)
}

func TestSearchMessageIDs_HasAttachmentUsesIndex(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "attachment.db"))
	t.Cleanup(func() { requirements.NoError(s.Close()) })
	seedLiveMessages(t, s, 2000)
	_, err := s.db.ExecContext(t.Context(), `UPDATE messages SET has_attachments = 1 WHERE id IN (1, 3, 5, 6, 7)`)
	requirements.NoError(err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = 7`)
	requirements.NoError(err)

	q := search.Parse("has:attachment")
	plan := s.buildMessageSearchSQL(t.Context(), q, false)
	from := " FROM messages m " + plan.join + " WHERE " + plan.where
	countPlan := explainPlan(t, s, "SELECT COUNT(*)"+from, plan.args...)
	pagePlan := explainPlan(t, s, "SELECT m.id"+from+" ORDER BY "+plan.orderBy+" LIMIT 20", plan.args...)
	assertions.Contains(countPlan, "idx_messages_live_attachment_sent_at")
	assertions.Contains(pagePlan, "idx_messages_live_attachment_sent_at")
	assertions.NotContains(pagePlan, "TEMP B-TREE")
	ids, total, err := s.SearchMessageIDsQueryContext(t.Context(), q, 20)
	requirements.NoError(err)
	assertions.Equal(int64(3), total)
	assertions.Equal([]int64{5, 3, 1}, ids)
	q.DeletionScope = search.DeletionScopeAny
	anyPlan := s.buildMessageSearchSQL(t.Context(), q, false)
	anyFrom := " FROM messages m " + anyPlan.join + " WHERE " + anyPlan.where
	assertions.Contains(explainPlan(t, s, "SELECT COUNT(*)"+anyFrom, anyPlan.args...), "idx_messages_live_attachment_sent_at")
	anyPagePlan := explainPlan(t, s, "SELECT m.id"+anyFrom+" ORDER BY "+anyPlan.orderBy+" LIMIT 20", anyPlan.args...)
	assertions.Contains(anyPagePlan, "idx_messages_live_attachment_sent_at")
	assertions.NotContains(anyPagePlan, "TEMP B-TREE")
	ids, total, err = s.SearchMessageIDsQueryContext(t.Context(), q, 20)
	requirements.NoError(err)
	assertions.Equal(int64(4), total)
	assertions.Equal([]int64{6, 5, 3, 1}, ids)
	_, err = s.db.ExecContext(t.Context(), `UPDATE messages SET has_attachments = 0 WHERE id = 5`)
	requirements.NoError(err)
	q.DeletionScope = search.DeletionScopeActive
	ids, total, err = s.SearchMessageIDsQueryContext(t.Context(), q, 20)
	requirements.NoError(err)
	assertions.Equal(int64(2), total)
	assertions.Equal([]int64{3, 1}, ids)

	_, err = s.db.ExecContext(t.Context(), `DROP INDEX idx_messages_live_attachment_sent_at`)
	requirements.NoError(err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE archive_metadata SET value = '62' WHERE key = 'schema_version'`)
	requirements.NoError(err)
	requirements.NoError(s.InitSchemaUnlessCurrentContext(t.Context()))
	requirements.NoError(s.ValidateSchemaContext(t.Context()))
	assertions.Contains(explainPlan(t, s, "SELECT COUNT(*)"+from, plan.args...), "idx_messages_live_attachment_sent_at")
}

func explainPlan(t *testing.T, s *Store, sql string, args ...any) string {
	t.Helper()
	return dbtest.ExplainQueryPlan(t, s.DB(), sql, args...)
}

func TestListMessagesManySelectedSources(t *testing.T) {
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "sources.db"))
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	seedLiveMessages(t, s, 1)
	ids := make([]int64, 7000)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	rows, total, err := s.ListMessagesContext(t.Context(), 0, 10, ids)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, int64(1), rows[0].ID)
}

// TestListMessages_UsesLiveIndex verifies the count reads source_message_counts
// without scanning messages and the page query uses the partial live-message
// index without sorting. GET /api/v1/messages was seconds per page on a
// multi-GB SQLite archive.
func TestListMessages_UsesLiveIndex(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dir := t.TempDir()
	s, err := OpenForTest(t.Context(), filepath.Join(dir, "list.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())

	seedLiveMessages(t, s, 20)

	// The index InitSchema created must exist.
	var idxCount int
	require.NoError(s.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_live_sent_at'`,
	).Scan(&idxCount))
	assert.Equal(1, idxCount, "idx_messages_live_sent_at should be created by InitSchema")

	countSQL, countArgs := listMessagesCountSQL(t.Context(), nil)
	countPlan := explainPlan(t, s, countSQL, countArgs...)
	assert.Contains(countPlan, "SCAN smc", "count should read source_message_counts:\n%s", countPlan)
	assert.NotContains(countPlan, "SCAN m", "count should not scan messages:\n%s", countPlan)

	pageSQL := fmt.Sprintf(`SELECT m.id FROM messages m
		WHERE %s
		ORDER BY COALESCE(m.sent_at, m.received_at, m.internal_date) DESC, m.id DESC
		LIMIT 5 OFFSET 0`, LiveMessagesWhere("m", true))
	pagePlan := explainPlan(t, s, pageSQL)
	assert.Contains(pagePlan, "idx_messages_live_sent_at",
		"page query should use the partial index:\n%s", pagePlan)
	assert.NotContains(pagePlan, "TEMP B-TREE",
		"page query should walk the index in order, not sort:\n%s", pagePlan)

	// The public API path returns the right rows: live messages only,
	// newest first, with the total excluding source-deleted rows.
	msgs, total, err := s.ListMessages(0, 5)
	require.NoError(err)
	assert.Equal(int64(10), total, "10 of 20 messages are live")
	require.Len(msgs, 5)
	assert.Equal(int64(19), msgs[0].ID, "newest live message id (20 is deleted)")
	assert.Equal(int64(17), msgs[1].ID)
}

// TestSearchMessages_DateBoundsUseInstantIndex verifies that timezone-correct
// date predicates can seek into a partial expression index. Without the
// matching index, julianday(COALESCE(...)) forces date-filtered result counts
// to scan every live message in large SQLite archives.
func TestSearchMessages_DateBoundsUseInstantIndex(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "search-date.db"))
	require.NoError(err)
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema())

	seedLiveMessages(t, s, 2000)

	const indexName = "idx_messages_live_timestamp_julianday"
	var idxCount int
	require.NoError(s.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, indexName,
	).Scan(&idxCount))
	assert.Equal(1, idxCount, "%s should be created by InitSchema", indexName)

	countSQL := `SELECT COUNT(*) FROM messages m
		WHERE ` + LiveMessagesWhere("m", true) + `
		AND julianday(COALESCE(m.sent_at, m.received_at, m.internal_date)) >= julianday(?)`
	countPlan := explainPlan(t, s, countSQL, "2015-01-01T16:00:00-05:00")
	assert.Contains(countPlan, indexName,
		"date-filtered COUNT should seek the instant index:\n%s", countPlan)
}

func TestConversationWindow_UsesConversationTimelineIndex(t *testing.T) {
	requirements := require.New(t)
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "window-plan.db"))
	t.Cleanup(func() { requirements.NoError(s.Close()) })
	seedLiveMessages(t, s, 2000)
	start := time.Date(2015, 1, 1, 1, 0, 0, 0, time.UTC)
	for _, dated := range []bool{false, true} {
		for _, bound := range []*time.Time{nil, &start} {
			if !dated && bound != nil {
				continue // Bounded windows reject undated anchors before querying the window.
			}
			t.Run(fmt.Sprintf("dated%t/bounded%t", dated, bound != nil), func(t *testing.T) {
				requirements := require.New(t)
				assertions := assert.New(t)
				var timestamp any
				if dated {
					timestamp = start.Add(940 * time.Minute)
				}
				_, err := s.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE id = 1000`, timestamp)
				requirements.NoError(err)

				// Capture the actual count and hydration statements, including the
				// segment wrappers, unions, and outer ordering used by the reader.
				var countSQL, hydrateSQL string
				rebind := s.db.rebind
				s.db.rebind = func(query string) string {
					if strings.HasPrefix(query, "SELECT (SELECT COUNT(*)") {
						countSQL = query
					}
					if strings.Contains(query, "WITH selected AS") {
						hydrateSQL = query
					}
					return rebind(query)
				}
				t.Cleanup(func() { s.db.rebind = rebind })
				_, err = s.GetConversationWindowContext(t.Context(), 1, 1000, 25, 25, bound, nil)
				requirements.NoError(err)
				s.db.rebind = rebind
				requirements.NotEmpty(countSQL)
				requirements.NotEmpty(hydrateSQL)

				before := s.conversationWindowSegments(t.Context(), 1, 1000, dated, true, bound, nil)
				after := s.conversationWindowSegments(t.Context(), 1, 1000, dated, false, bound, nil)
				_, beforeArgs := conversationSegmentCounts(before)
				_, afterArgs := conversationSegmentCounts(after)
				countPlan := explainPlan(t, s, countSQL, append(beforeArgs, afterArgs...)...)
				// SQLite 3.55 reports an index-only lookup as COVERING INDEX.
				countPlan = strings.ReplaceAll(countPlan, "USING COVERING INDEX", "USING INDEX")
				assertions.Contains(countPlan, "SEARCH m USING INDEX idx_messages_conversation_timeline")
				assertions.NotContains(countPlan, "SCAN m")
				assertions.NotContains(countPlan, "TEMP B-TREE")

				_, beforeArgs = conversationSegmentSelection(before, 25, "DESC")
				_, afterArgs = conversationSegmentSelection(after, 25, "ASC")
				beforeArgs = append(beforeArgs, int64(1000))
				beforeArgs = append(beforeArgs, afterArgs...)
				plan := explainPlan(t, s, hydrateSQL, beforeArgs...)
				plan = strings.ReplaceAll(plan, "USING COVERING INDEX", "USING INDEX")
				assertions.Contains(plan, "SEARCH m USING INDEX idx_messages_conversation_timeline")
				assertions.NotContains(plan, "SCAN m")
			})
		}
	}
}
