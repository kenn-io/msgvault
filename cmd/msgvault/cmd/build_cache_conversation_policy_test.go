package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheExportsColdLexicalButNotRelationships(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := cachetest.PolicyFixture(t)
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	state, err := cachepub.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	revision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(revision, state.ConversationPolicyRevision)
	assertions.Equal(int64(1), state.Stats.TotalMessages)
	e, err := analytics.Open(t.Context(), c.AnalyticsDir(), "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	for _, view := range []string{"messages", "v_messages", "analytical_entries"} {
		result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM "+view)
		requirements.NoError(err)
		assertions.EqualValues(1, result.Rows[0][0], view)
	}
	explored, err := e.Explore(t.Context(), query.ExploreRequest{})
	requirements.NoError(err)
	assertions.Equal(int64(1), explored.TotalCount)
	files, err := e.SearchFiles(t.Context(), query.FileSearchRequest{})
	requirements.NoError(err)
	assertions.Equal(int64(1), files.TotalCount)
	stats, err := e.GetTotalStats(t.Context(), query.StatsOptions{SearchScope: true})
	requirements.NoError(err)
	assertions.Equal(int64(1), stats.MessageCount)
	textStats, err := e.GetTextStats(t.Context(), query.TextStatsOptions{})
	requirements.NoError(err)
	assertions.Equal(int64(1), textStats.MessageCount)
	for _, name := range []string{"relationship_activity", "relationship_people", "relationship_daily", "relationship_logical_contributions", "relationship_temperature_contributions"} {
		result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), name, "**", "*.parquet")), "'", "''")+"') WHERE canonical_id=2")
		requirements.NoError(err)
		assertions.EqualValues(0, result.Rows[0][0], name)
	}
	result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "explore_group_totals", "**", "*.parquet")), "'", "''")+"') WHERE dimension = 'participant' AND group_value = '2'")
	requirements.NoError(err)
	assertions.EqualValues(0, result.Rows[0][0])
	rows, err := e.SearchFast(t.Context(), search.Parse("needle"), query.MessageFilter{}, 10, 0)
	requirements.NoError(err)
	assertions.Len(rows, 1)
	rows, err = e.SearchFast(t.Context(), search.Parse("needle include:cold"), query.MessageFilter{}, 10, 0)
	requirements.NoError(err)
	assertions.Len(rows, 2)
	page, err := e.SearchFastWithStats(t.Context(), search.Parse("needle include:cold"), "needle include:cold", query.MessageFilter{}, query.ViewSenders, 10, 0)
	requirements.NoError(err)
	assertions.Equal(int64(2), page.TotalCount)
	assertions.Len(page.Messages, 2)
	defaultPage, err := e.SearchFastWithStats(t.Context(), search.Parse("needle"), "needle", query.MessageFilter{}, query.ViewSenders, 10, 0)
	requirements.NoError(err)
	assertions.Equal(int64(1), defaultPage.TotalCount)
	detail, err := e.ListConversationMessages(t.Context(), 2, query.TextFilter{})
	requirements.NoError(err)
	assertions.Len(detail, 1)
	physical, err := e.QuerySQL(t.Context(), "SELECT conversation_tier,COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "messages", "**", "*.parquet")), "'", "''")+"') GROUP BY conversation_tier ORDER BY conversation_tier")
	requirements.NoError(err)
	requirements.Len(physical.Rows, 2)
	assertions.Equal("cold", physical.Rows[0][0])
	assertions.EqualValues(1, physical.Rows[0][1])
	assertions.Equal("full", physical.Rows[1][0])
	for _, dataset := range []string{"message_recipients", "attachments"} {
		physical, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), dataset, "*.parquet")), "'", "''")+"') WHERE message_id=2")
		requirements.NoError(err)
		assertions.EqualValues(1, physical.Rows[0][0], "Cold archival children: "+dataset)
	}

	jobs := daemonanalytics.NewJobs(t.Context(), nil, nil, func(context.Context, daemonanalytics.RefreshMode) error { return nil })
	result, _, err = daemonanalytics.RunSQL(t.Context(), c, s, e, "SELECT COUNT(*) FROM messages", daemonanalytics.QueryOptions{ArchiveOnly: true}, jobs)
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.EqualValues(1, result.Rows[0][0])
}
