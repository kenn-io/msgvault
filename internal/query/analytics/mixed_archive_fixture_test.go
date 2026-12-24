package analytics

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

type mixedArchiveBrowserFixture struct {
	RawChatMessageCount   int64                  `json:"rawChatMessageCount"`
	ChatConversationCount int                    `json:"chatConversationCount"`
	LogicalRows           []query.EntryRow       `json:"logicalRows"`
	FirstPage             *query.ExploreResponse `json:"firstPage"`
}

func TestWriteMixedArchiveBrowserFixture(t *testing.T) {
	dbtest.SkipIfPostgres(t, "Parquet fixtures run on DuckDB only")
	t.Parallel()
	require := require.New(t)
	fixture := buildMixedArchiveBrowserFixture(t)
	require.Equal(int64(100_000), fixture.RawChatMessageCount)
	require.Equal(100, fixture.ChatConversationCount)
	require.Len(fixture.FirstPage.Rows, 50)
	require.Equal(int64(len(fixture.LogicalRows)), fixture.FirstPage.TotalCount)

	kinds := make(map[query.EntryKind]int)
	for _, row := range fixture.LogicalRows {
		require.NotNil(row.MatchedSenderIdentities)
		require.NotNil(row.MatchedRecipientIdentities)
		kinds[row.Kind]++
	}
	require.Equal(100, kinds[query.EntryConversation])
	require.Positive(kinds[query.EntryEmail])
	require.Positive(kinds[query.EntryEvent])
	require.Positive(kinds[query.EntryMeeting])
	require.Positive(kinds[query.EntryItem])

	if output := os.Getenv("MSGVAULT_MIXED_ARCHIVE_FIXTURE"); output != "" {
		require.NoError(writeMixedArchiveBrowserFixture(output, fixture))
	}
}

func buildMixedArchiveBrowserFixture(t *testing.T) mixedArchiveBrowserFixture {
	t.Helper()
	engine := buildBenchData(t)
	all, err := engine.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 500}})
	require.NoError(t, err)
	first, err := engine.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 50}})
	require.NoError(t, err)
	return mixedArchiveBrowserFixture{
		RawChatMessageCount: benchChatMessageCount, ChatConversationCount: 100,
		LogicalRows: all.Rows, FirstPage: first,
	}
}

func writeMixedArchiveBrowserFixture(path string, fixture mixedArchiveBrowserFixture) error {
	encoded, err := json.MarshalIndent(fixture, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, encoded, 0o600)
}
