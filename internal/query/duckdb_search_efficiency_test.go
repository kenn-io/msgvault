package query

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	other := b.AddParticipant("other@example.com", "example.com", "Other Sender")
	phone := b.AddPhoneParticipant("+12025550123", "Phone Sender")
	first := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	second := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	b.AddFrom(second, email, "Header Sender")
	b.AddFrom(second, other, "Other Sender")
	engine := b.BuildEngine()
	listed, err := engine.ListMessages(t.Context(), MessageFilter{})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	senders := make(map[int64]MessageSummary, len(listed))
	for _, msg := range listed {
		senders[msg.ID] = msg
	}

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
				require.Contains(t, senders, want.ID)
				listedSender := senders[want.ID]
				assert.Equal(t, listedSender.FromEmail, want.FromEmail)
				assert.Equal(t, listedSender.FromName, want.FromName)
				assert.Equal(t, listedSender.FromPhone, want.FromPhone)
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

func TestMetadataSearchColdDirectSender(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("cold@example.com", "example.com", "Cold Sender")
	cold := b.AddMessage(MessageOpt{Subject: "cold report", HasAttachments: true, SenderID: &sender})
	b.AddMessage(MessageOpt{Subject: "full report", HasAttachments: true})
	dir, cleanup := b.Build()
	t.Cleanup(cleanup)
	files, err := filepath.Glob(filepath.Join(dir, "messages", "*", "*.parquet"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	replacement := filepath.Join(t.TempDir(), "messages.parquet")
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("COPY (SELECT *, CASE WHEN id = %d THEN 'cold' ELSE 'full' END AS conversation_tier FROM read_parquet('%s')) TO '%s' (FORMAT PARQUET)", cold, escapePath(files[0]), escapePath(replacement)))
	require.NoError(t, err)
	require.NoError(t, os.Rename(replacement, files[0]))
	state, err := ReadCacheSyncState(dir)
	require.NoError(t, err)
	state.DatasetFingerprint, err = CacheDatasetFingerprint(dir)
	require.NoError(t, err)
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(CacheStatePath(dir), data, 0o600))
	engine, err := NewDuckDBEngine(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })

	for _, input := range []string{"has:attachment include:cold", "cold include:cold"} {
		q := search.ParseOR(input)
		want, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
		require.NoError(t, err)
		require.NotEmpty(t, want)
		got, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, ViewNoStats, 100, 0)
		require.NoError(t, err)
		assert.Equal(t, want, got.Messages)
		assert.Equal(t, "cold@example.com", got.Messages[len(got.Messages)-1].FromEmail)
		assert.Equal(t, "Cold Sender", got.Messages[len(got.Messages)-1].FromName)
	}
}
