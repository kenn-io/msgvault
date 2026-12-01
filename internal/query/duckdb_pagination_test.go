package query

import (
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func TestDuckDBSearchColdPageDirectSender(t *testing.T) {
	b := NewTestDataBuilder(t)
	b.AddSource("archive@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	fullID := b.AddMessage(MessageOpt{Subject: "needle", SenderID: &sender})
	coldID := b.AddMessage(MessageOpt{Subject: "needle", SenderID: &sender})
	dir, cleanup := b.Build()
	t.Cleanup(cleanup)
	rewriteParquetForTest(t, firstRequiredParquetForTest(t, dir, datasetMessages), messagesCols+", conversation_tier", `
		(1::BIGINT, 1::BIGINT, 'msg1', 200::BIGINT, 'needle', 'Preview', TIMESTAMP '2024-01-15 10:00:00', 0::BIGINT, false, false, 0, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1, 'full'),
		(2::BIGINT, 1::BIGINT, 'msg2', 201::BIGINT, 'needle', 'Preview', TIMESTAMP '2024-01-15 10:00:00', 0::BIGINT, false, false, 0, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1, 'cold')`)
	republishCacheStateForTest(t, dir)
	e, err := NewDuckDBEngine(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })

	for _, text := range []string{"subject:needle include:cold", "needle include:cold"} {
		q := search.Parse(text)
		for _, tc := range []struct {
			offset int
			id     int64
		}{{0, coldID}, {1, fullID}, {0, coldID}} {
			page, err := e.SearchFastWithStats(t.Context(), q, text, MessageFilter{}, ViewNoStats, 1, tc.offset)
			require.NoError(t, err)
			require.Len(t, page.Messages, 1)
			assert.Equal(t, int64(2), page.TotalCount)
			assert.Equal(t, tc.id, page.Messages[0].ID)
			assert.Equal(t, "sender@example.com", page.Messages[0].FromEmail)
			assert.Equal(t, "Sender", page.Messages[0].FromName)
		}
	}
	q := search.Parse("subject:needle")
	page, err := e.SearchFastWithStats(t.Context(), q, "subject:needle", MessageFilter{}, ViewNoStats, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Messages, 1)
	assert.Equal(t, fullID, page.Messages[0].ID)
}

// TestDuckDBPaginationStability_IdenticalSortKey is the C3 regression for the
// DuckDB query engine, whose pageable ORDER BYs the original Q2 fix did not
// touch. It exercises two paths over a Parquet dataset whose rows deliberately
// share their primary sort key:
//
//   - DuckDBEngine.ListMessages    — messages with an identical sent_at; the
//     pagination-determining order is the filtered_msgs CTE (now ", msg.id DESC")
//   - DuckDBEngine.ListConversations — conversations whose latest message shares
//     one last_message_at; outer ORDER BY now carries ", conv.id DESC"
//
// Without the PK tiebreaker, LIMIT/OFFSET paging over equal-key rows can drop or
// duplicate the same id across adjacent pages. Paging one row at a time and
// asserting the union is disjoint-and-complete pins the deterministic order.
func TestDuckDBPaginationStability_IdenticalSortKey(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	src := b.AddSource("me@gmail.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")

	sameTime := time.Date(2024, 8, 1, 12, 0, 0, 0, time.UTC)
	const n = 5

	// Five messages, each in its OWN conversation, all sharing sent_at. This
	// gives us n messages with an identical sent_at (for ListMessages) AND n
	// conversations whose last_message_at is identical (for ListConversations).
	wantMsgIDs := make(map[int64]struct{}, n)
	wantConvIDs := make(map[int64]struct{}, n)
	for i := range n {
		convID := int64(100 + i)
		mid := b.AddMessage(MessageOpt{
			MessageType:    "sms",
			SourceID:       src,
			ConversationID: convID,
			SentAt:         sameTime,
		})
		b.AddFrom(mid, alice, "Alice")
		wantMsgIDs[mid] = struct{}{}
		wantConvIDs[convID] = struct{}{}
	}

	engine := b.BuildEngine()
	ctx := t.Context()

	t.Run("ListMessages", func(t *testing.T) {
		seen := pageDuckOneByOne(t, n, func(offset int) (int64, bool) {
			msgs, err := engine.ListMessages(ctx, MessageFilter{
				SourceID: &src,
				Sorting: MessageSorting{
					Field:     MessageSortByDate,
					Direction: SortDesc,
				},
				Pagination: Pagination{Limit: 1, Offset: offset},
			})
			require.NoError(t, err, "ListMessages offset=%d", offset)
			if len(msgs) == 0 {
				return 0, false
			}
			return msgs[0].ID, true
		})
		assertDuckPagesDisjointComplete(t, wantMsgIDs, seen)
	})

	t.Run("ListConversations", func(t *testing.T) {
		seen := pageDuckOneByOne(t, n, func(offset int) (int64, bool) {
			rows, err := engine.ListConversations(ctx, TextFilter{
				SortField:     TextSortByLastMessage,
				SortDirection: SortDesc,
				Pagination:    Pagination{Limit: 1, Offset: offset},
			})
			require.NoError(t, err, "ListConversations offset=%d", offset)
			if len(rows) == 0 {
				return 0, false
			}
			return rows[0].ConversationID, true
		})
		assertDuckPagesDisjointComplete(t, wantConvIDs, seen)
	})
}

func pageDuckOneByOne(t *testing.T, n int, fetch func(offset int) (int64, bool)) []int64 {
	t.Helper()
	seen := make([]int64, 0, n)
	for offset := range n {
		id, ok := fetch(offset)
		require.Truef(t, ok, "page at offset=%d returned no row (pagination skipped a row)", offset)
		seen = append(seen, id)
	}
	return seen
}

func assertDuckPagesDisjointComplete(t *testing.T, want map[int64]struct{}, got []int64) {
	t.Helper()
	gotSet := make(map[int64]struct{}, len(got))
	for _, id := range got {
		_, dup := gotSet[id]
		require.Falsef(t, dup, "id %d appeared on more than one page (unstable pagination)", id)
		gotSet[id] = struct{}{}
	}
	require.Len(t, got, len(want), "paged ids should cover every row exactly once")
	for id := range want {
		_, ok := gotSet[id]
		require.Truef(t, ok, "expected id %d missing from paged results (row skipped)", id)
	}
}
