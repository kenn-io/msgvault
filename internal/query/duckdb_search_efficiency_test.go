package query

import (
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

func TestMetadataSearchPageSenders(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	email := b.AddParticipant("sender@example.com", "example.com", "Email Sender")
	phone := b.AddPhoneParticipant("+12025550123", "Phone Sender")
	first := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	second := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	b.AddFrom(second, email, "Header Sender")
	engine := b.BuildEngine()

	for _, input := range []string{"has:attachment", "invoice", "Phone", "has:attachment | Phone"} {
		t.Run(input, func(t *testing.T) {
			q := search.ParseOR(input)
			all, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
			require.NoError(t, err)
			require.NotEmpty(t, all)
			count, err := engine.SearchFastCount(t.Context(), q, MessageFilter{})
			require.NoError(t, err)
			assert.Equal(t, int64(len(all)), count)
			for i, want := range all {
				for _, view := range []ViewType{ViewNoStats, ViewSenders} {
					got, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, view, 1, i)
					require.NoError(t, err)
					assert.Equal(t, count, got.TotalCount)
					require.Equal(t, []MessageSummary{want}, got.Messages)
					if view == ViewSenders {
						require.NotNil(t, got.Stats)
						assert.Equal(t, count, got.Stats.MessageCount)
					} else {
						assert.Nil(t, got.Stats)
					}
				}
			}
			countOnly, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, ViewNoStats, 0, 0)
			require.NoError(t, err)
			assert.Empty(t, countOnly.Messages)
			assert.Equal(t, count, countOnly.TotalCount)
			if input == "has:attachment" {
				require.Len(t, all, 2)
				assert.Equal(t, second, all[0].ID)
				assert.Equal(t, "sender@example.com", all[0].FromEmail)
				assert.Equal(t, "Header Sender", all[0].FromName)
				assert.Equal(t, first, all[1].ID)
				assert.Equal(t, "+12025550123", all[1].FromPhone)
				assert.Equal(t, "Phone Sender", all[1].FromName)
			}
		})
	}
}
