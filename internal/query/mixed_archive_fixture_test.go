package query

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

type mixedArchiveBrowserFixture struct {
	RawChatMessageCount   int64            `json:"rawChatMessageCount"`
	ChatConversationCount int              `json:"chatConversationCount"`
	LogicalRows           []EntryRow       `json:"logicalRows"`
	FirstPage             *ExploreResponse `json:"firstPage"`
}

func TestWriteMixedArchiveBrowserFixture(t *testing.T) {
	dbtest.SkipIfPostgres(t, "Parquet fixtures run on DuckDB only")
	t.Parallel()
	require := require.New(t)
	output := os.Getenv("MSGVAULT_MIXED_ARCHIVE_FIXTURE")
	chatCount := int64(1_000) // Ten messages per conversation for ordinary test runs.
	if output != "" {
		chatCount = benchChatMessageCount
	}
	fixture := buildMixedArchiveBrowserFixture(t, chatCount)
	require.Equal(chatCount, fixture.RawChatMessageCount)
	require.Equal(100, fixture.ChatConversationCount)
	require.Len(fixture.FirstPage.Rows, 50)
	require.Equal(int64(len(fixture.LogicalRows)), fixture.FirstPage.TotalCount)

	kinds := make(map[EntryKind]int)
	var chatMessages int64
	for _, row := range fixture.LogicalRows {
		require.NotNil(row.MatchedSenderIdentities)
		require.NotNil(row.MatchedRecipientIdentities)
		kinds[row.Kind]++
		if row.Kind == EntryConversation {
			chatMessages += row.MessageCount
		}
	}
	require.Equal(fixture.RawChatMessageCount, chatMessages)
	require.Equal(100, kinds[EntryConversation])
	require.Positive(kinds[EntryEmail])
	require.Positive(kinds[EntryEvent])
	require.Positive(kinds[EntryMeeting])
	require.Positive(kinds[EntryItem])

	if output != "" {
		require.NoError(writeMixedArchiveBrowserFixture(output, fixture))
	}
}

func buildMixedArchiveBrowserFixture(t *testing.T, chatCount int64) mixedArchiveBrowserFixture {
	t.Helper()
	engine := buildBenchDataWithChatCount(t, chatCount)
	all, err := engine.Explore(t.Context(), ExploreRequest{Page: PageSpec{Limit: 500}})
	require.NoError(t, err)
	first, err := engine.Explore(t.Context(), ExploreRequest{Page: PageSpec{Limit: 50}})
	require.NoError(t, err)
	return mixedArchiveBrowserFixture{
		RawChatMessageCount: chatCount, ChatConversationCount: 100,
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
