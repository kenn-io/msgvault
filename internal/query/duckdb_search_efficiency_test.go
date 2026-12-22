package query

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func TestMetadataSearchDuckDBLazyStats(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine := newParquetEngine(t)
	q := search.Parse("after:2024-01-01")
	without, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 2, 0)
	require.NoError(err)
	require.Len(without.Messages, 2)
	assert.Nil(without.Stats)
	assert.Nil(engine.searchCacheStats, "no aggregates should be computed")
	with, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewSenders, 2, 0)
	require.NoError(err)
	require.NotNil(with.Stats)
	assert.Equal(without.Messages, with.Messages)
	assert.Equal(without.TotalCount, with.TotalCount)
	assert.Equal(with.TotalCount, with.Stats.MessageCount)
	without, err = engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 2, 0)
	require.NoError(err)
	assert.Nil(without.Stats, "cached stats must not leak into stats-free responses")
	countOnly, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 0, 0)
	require.NoError(err)
	assert.Empty(countOnly.Messages)
	assert.Equal(with.TotalCount, countOnly.TotalCount)
}

func searchSenderGroupRows(profile domainPopulationProfile) []int64 {
	var senderGroups []int64
	var visit func(domainPopulationProfile)
	visit = func(p domainPopulationProfile) {
		if strings.Contains(p.Type, "GROUP_BY") && strings.Contains(fmt.Sprint(p.ExtraInfo["Aggregates"]), `"first"`) {
			senderGroups = append(senderGroups, p.IntermediateRows)
		}
		for _, child := range p.Children {
			visit(child)
		}
	}
	visit(profile)
	return senderGroups
}

func TestMetadataSearchCachedPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	for range 4 {
		id := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
	}
	engine := b.BuildEngine()
	profile, err := profileQuery(t, engine, func() error {
		_, err := engine.SearchFastWithStats(t.Context(), search.Parse("has:attachment"), "has:attachment", MessageFilter{}, ViewNoStats, 2, 0)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, searchSenderGroupRows(profile))
}

func TestMetadataSearchPageSenders(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	phone := b.AddPhoneParticipant("+12025550123", "Phone Sender")
	first := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	second := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	b.AddFrom(second, phone, "Header Sender")
	engine := b.BuildEngine()
	listed, err := engine.ListMessages(t.Context(), MessageFilter{})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	senders := make(map[int64]MessageSummary, len(listed))
	for _, msg := range listed {
		senders[msg.ID] = msg
	}
	assert.Equal(t, "Header Sender", senders[second].FromName)
	assert.Equal(t, "Phone Sender", senders[first].FromName)

	for _, tc := range []struct {
		input string
		ids   []int64
	}{
		{"has:attachment", []int64{second, first}},
		{"Phone", []int64{second, first}},
		{"has:attachment | Phone", []int64{second, first}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			q := search.ParseOR(tc.input)
			for i, id := range tc.ids {
				want := senders[id]
				got, err := engine.SearchFastWithStats(t.Context(), q, tc.input, MessageFilter{}, ViewNoStats, 1, i)
				require.NoError(t, err)
				require.Len(t, got.Messages, 1)
				assert.Equal(t, id, got.Messages[0].ID)
				assert.Equal(t, want.FromEmail, got.Messages[0].FromEmail)
				assert.Equal(t, want.FromName, got.Messages[0].FromName)
				assert.Equal(t, want.FromPhone, got.Messages[0].FromPhone)
			}
		})
	}
}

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

	text := "subject:needle include:cold"
	for _, tc := range []struct {
		offset int
		id     int64
	}{{0, coldID}, {1, fullID}, {0, coldID}} {
		page, err := e.SearchFastWithStats(t.Context(), search.Parse(text), text, MessageFilter{}, ViewNoStats, 1, tc.offset)
		require.NoError(t, err)
		require.Len(t, page.Messages, 1)
		assert.Equal(t, int64(2), page.TotalCount)
		assert.Equal(t, tc.id, page.Messages[0].ID)
		assert.Equal(t, "sender@example.com", page.Messages[0].FromEmail)
		assert.Equal(t, "Sender", page.Messages[0].FromName)
	}
	q := search.Parse("subject:needle")
	page, err := e.SearchFastWithStats(t.Context(), q, "subject:needle", MessageFilter{}, ViewNoStats, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Messages, 1)
	assert.Equal(t, fullID, page.Messages[0].ID)
}

func TestMetadataSearchCachedSort(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	for _, subject := range []string{"invoice B", "invoice C", "invoice A"} {
		b.AddMessage(MessageOpt{Subject: subject})
	}
	engine := b.BuildEngine()
	q := search.Parse("subject:invoice")
	page := func(dir SortDirection) []string {
		t.Helper()
		filter := MessageFilter{Sorting: MessageSorting{Field: MessageSortBySubject, Direction: dir}}
		result, err := engine.SearchFastWithStats(t.Context(), q, "subject:invoice", filter, ViewNoStats, 2, 0)
		require.NoError(t, err)
		require.Len(t, result.Messages, 2)
		return []string{result.Messages[0].Subject, result.Messages[1].Subject}
	}
	assert.Equal(t, []string{"invoice A", "invoice B"}, page(SortAsc))
	table := engine.searchCacheTable
	require.NotEmpty(t, table)
	assert.Equal(t, []string{"invoice C", "invoice B"}, page(SortDesc))
	assert.Equal(t, table, engine.searchCacheTable)
}
