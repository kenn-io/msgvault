package query

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// TestDuckDBEngine_CacheRebuiltUnderneath reproduces the production crash where
// a long-running engine (the mcp-http server) probed the Parquet schema once at
// startup, then build-cache/sync rewrote the cache with a different column set.
// The stale "message_type present" verdict put the column into a SELECT *
// REPLACE list that the new Parquet lacked, yielding:
//
//	Binder Error: Column "message_type" in REPLACE list not found in FROM clause
//
// The engine must detect out-of-band drift and refuse the cache instead of
// reading an uncommitted file set or falling back to SQLite.
func TestDuckDBEngine_CacheRebuiltUnderneath(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	// Pre-rebuild: current schema (message_type, sender_id, attachment_count present).
	const newMessagesCols = parquettest.MessagesCols
	// Post-rebuild: old schema written by a stale cache builder (no new columns).
	const oldMessagesCols = "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, deleted_from_source_at, year, month"

	pb := parquettest.NewTableBuilder(t).
		AddTable("messages", "messages/year=2024", "data.parquet", newMessagesCols, `
			(1::BIGINT, 1::BIGINT, 'm1', 100::BIGINT, 'Hello SOFRA', 'snip', TIMESTAMP '2024-01-15 10:00:00', 1000::BIGINT, false, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1)
		`).
		AddTable("sources", "sources", "sources.parquet", parquettest.SourcesCols, `(1::BIGINT, 'test@gmail.com', 'gmail')`).
		AddTable("participants", "participants", "participants.parquet", parquettest.ParticipantsCols, `(1::BIGINT, 'alice@test.com', 'test.com', 'Alice', '')`).
		AddTable("message_recipients", "message_recipients", "message_recipients.parquet", parquettest.MessageRecipientsColsWithEnvelope, `(1::BIGINT, 1::BIGINT, 'from', 'Alice', NULL::VARCHAR, NULL::VARCHAR, false)`).
		AddEmptyTable("labels", "labels", "labels.parquet", parquettest.LabelsCols, `(1::BIGINT, 'x')`).
		AddEmptyTable("message_labels", "message_labels", "message_labels.parquet", parquettest.MessageLabelsCols, `(1::BIGINT, 1::BIGINT)`).
		AddEmptyTable("attachments", "attachments", "attachments.parquet", parquettest.AttachmentsCols, `(1::BIGINT, 1::BIGINT, 100::BIGINT, 'x', '')`).
		AddTable("conversations", "conversations", "conversations.parquet", parquettest.ConversationsCols, `(100::BIGINT, 'thread100', '', 'email')`)

	analyticsDir, cleanup := pb.Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	ctx := t.Context()

	// Startup probe sees the new schema.
	require.True(engine.HasCol("messages", "message_type"),
		"message_type should be detected as present in the initial schema")
	res, err := engine.SearchFast(ctx, search.Parse("SOFRA"), MessageFilter{}, 10, 0)
	require.NoError(err, "SearchFast before rebuild")
	require.Len(res, 1)

	// build-cache rewrites the messages Parquet with the OLD schema underneath
	// the running engine — message_type/sender_id/attachment_count disappear.
	msgPath := filepath.Join(analyticsDir, "messages", "year=2024", "data.parquet")
	parquettest.RewriteParquet(t, msgPath, oldMessagesCols, `
		(1::BIGINT, 1::BIGINT, 'm1', 100::BIGINT, 'Hello SOFRA', 'snip', TIMESTAMP '2024-01-15 10:00:00', 1000::BIGINT, false, NULL::TIMESTAMP, 2024, 1)
	`)

	_, err = engine.SearchFast(ctx, search.Parse("SOFRA"), MessageFilter{}, 10, 0)
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(err, &unavailable)
	assert.Equal(cachepub.CacheDrifted, unavailable.Readiness)
}

func TestDuckDBEngineRejectsInterruptedCache(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	analyticsDir, cleanup := parquettest.Standard(t).Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "open ready cache")
	t.Cleanup(func() { _ = engine.Close() })

	require.NoError(os.Remove(cachepub.CacheStatePath(analyticsDir)), "interrupt cache")
	_, err = engine.Aggregate(t.Context(), ViewSenders, DefaultAggregateOptions())
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)

	second, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	if second != nil {
		_ = second.Close()
	}
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
}

func TestDuckDBEngine_LiveSQLWhenCacheUnavailable(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	sender := b.AddParticipant("old@example.com", "example.com", "Old")
	message := b.AddMessage(parquettest.MessageOpt{Subject: "old message"})
	b.AddFrom(message, sender, "Old")
	analyticsDir, cleanup := b.Build()
	t.Cleanup(cleanup)
	db := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := db.DB.ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (7, 'gmail', 'live@example.com');
		INSERT INTO participants (id, email_address, domain, display_name) VALUES (11, 'live@example.com', 'example.com', 'Live');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES (701, 7, 'live-thread', 'email', 'Live');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet, sender_id)
		VALUES (801, 701, 7, 'live-message', 'email', '2024-01-15 10:00:00', 'live subject', 'live snippet', 11);
		INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (801, 11, 'from');
		INSERT INTO sources (id, source_type, identifier) VALUES (8, 'whatsapp', 'chat-a'), (9, 'whatsapp', 'chat-b');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
		VALUES (702, 8, 'live-chat', 'direct_chat', 'Live chat'), (703, 9, 'other-chat', 'direct_chat', 'Other chat');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, snippet, sender_id)
		VALUES (802, 702, 8, 'live-text', 'whatsapp', '2024-01-15 10:00:00', 'live text', 11),
		       (803, 703, 9, 'other-text', 'whatsapp', '2024-01-15 10:00:00', 'other text', 11);
	`)
	requirements.NoError(err)
	engines := make(map[bool]*DuckDBEngine)
	for _, enabled := range []bool{false, true} {
		engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", db.DB, DuckDBOptions{
			LiveSQLWhenCacheUnavailable: enabled,
		})
		requirements.NoError(err)
		t.Cleanup(func() { requirements.NoError(engine.Close()) })
		engines[enabled] = engine
		// Opting into fallback must still prefer a ready cache over live SQL.
		rows, err := engine.Aggregate(t.Context(), ViewSenders, DefaultAggregateOptions())
		requirements.NoError(err)
		requirements.Len(rows, 1)
		assertions.Equal("old@example.com", rows[0].Key)
	}
	requirements.NoError(os.Remove(cachepub.CacheStatePath(analyticsDir)))
	// Each disabled call catches its own method bypassing the fallback option.
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", enabled), func(t *testing.T) {
			engine := engines[enabled]
			sourceID := int64(7)
			filter := MessageFilter{SourceID: &sourceID}
			textSourceID := int64(8)
			textFilter := TextFilter{SourceID: &textSourceID, Pagination: Pagination{Limit: 1}}
			for _, tc := range []struct {
				name string
				call func(t *testing.T, ctx context.Context)
			}{
				{
					name: "Aggregate",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						rows, err := engine.Aggregate(ctx, ViewSenders, DefaultAggregateOptions())
						if !enabled {
							// Keep the opt-out check with SQLite available. The interrupted-cache
							// test has no SQLite connection, so it cannot catch an ignored option.
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(rows, 1)
						assert.Equal("live@example.com", rows[0].Key)
					},
				},
				{
					name: "SubAggregate",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						rows, err := engine.SubAggregate(ctx, filter, ViewSenders, DefaultAggregateOptions())
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(rows, 1)
						assert.Equal("live@example.com", rows[0].Key)
					},
				},
				{
					name: "GetTotalStats",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						stats, err := engine.GetTotalStats(ctx, StatsOptions{})
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						assert.Equal(int64(1), stats.MessageCount)
					},
				},
				{
					name: "ListMessages",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						messages, err := engine.ListMessages(ctx, filter)
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(messages, 1)
						assert.Equal("live-message", messages[0].SourceMessageID)
					},
				},
				{
					name: "SearchFastWithStats",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						result, err := engine.SearchFastWithStats(ctx, search.Parse("live"), "live", filter, ViewSenders, 10, 0)
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(result.Messages, 1)
						assert.Equal("live-message", result.Messages[0].SourceMessageID)
						assert.Equal(int64(1), result.TotalCount)
						require.NotNil(result.Stats)
						assert.Equal(int64(1), result.Stats.MessageCount)
					},
				},
				{
					name: "ListConversationsSnapshot",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						rows, revision, err := engine.ListConversationsSnapshot(ctx, textFilter)
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(rows, 1)
						assert.Equal(int64(702), rows[0].ConversationID)
						assert.Equal("Live chat", rows[0].Title)
						want, err := engine.sqliteEngine.TextSnapshotRevision(ctx, TextSnapshotScope{Filter: textFilter})
						require.NoError(err)
						assert.NotEmpty(revision)
						assert.Equal(want, revision)
					},
				},
				{
					name: "TextAggregate",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						rows, err := engine.TextAggregate(ctx, TextViewContactNames, TextAggregateOptions{SourceID: &textSourceID})
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						require.Len(rows, 1)
						assert.Equal("Live", rows[0].Key)
						assert.Equal(int64(1), rows[0].Count)
					},
				},
				{
					name: "GetTextStats",
					call: func(t *testing.T, ctx context.Context) {
						t.Helper()
						require := require.New(t)
						assert := assert.New(t)
						stats, err := engine.GetTextStats(ctx, TextStatsOptions{SourceID: &textSourceID})
						if !enabled {
							require.ErrorIs(err, cachepub.ErrCacheUnavailable)
							return
						}
						require.NoError(err)
						assert.Equal(int64(1), stats.MessageCount)
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					tc.call(t, ctx)
				})
			}
		})
	}
}

func TestDuckDBEngine_SearchFastWithStatsRejectsMessageParquetDrift(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	pb := parquettest.NewTableBuilder(t).
		AddTable("messages", "messages/year=2024", "data.parquet", parquettest.MessagesCols, `
			(1::BIGINT, 1::BIGINT, 'm1', 100::BIGINT, 'Hello SOFRA', 'snip', TIMESTAMP '2024-01-15 10:00:00', 1000::BIGINT, false, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1)
		`).
		AddTable("sources", "sources", "sources.parquet", parquettest.SourcesCols, `(1::BIGINT, 'test@gmail.com', 'gmail')`).
		AddTable("participants", "participants", "participants.parquet", parquettest.ParticipantsCols, `(1::BIGINT, 'alice@test.com', 'test.com', 'Alice', '')`).
		AddTable("message_recipients", "message_recipients", "message_recipients.parquet", parquettest.MessageRecipientsColsWithEnvelope, `(1::BIGINT, 1::BIGINT, 'from', 'Alice', NULL::VARCHAR, NULL::VARCHAR, false)`).
		AddEmptyTable("labels", "labels", "labels.parquet", parquettest.LabelsCols, `(1::BIGINT, 'x')`).
		AddEmptyTable("message_labels", "message_labels", "message_labels.parquet", parquettest.MessageLabelsCols, `(1::BIGINT, 1::BIGINT)`).
		AddEmptyTable("attachments", "attachments", "attachments.parquet", parquettest.AttachmentsCols, `(1::BIGINT, 1::BIGINT, 100::BIGINT, 'x', '')`).
		AddTable("conversations", "conversations", "conversations.parquet", parquettest.ConversationsCols, `(100::BIGINT, 'thread100', '', 'email')`)

	analyticsDir, cleanup := pb.Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	ctx := t.Context()
	q := search.Parse("SOFRA")

	first, err := engine.SearchFastWithStats(ctx, q, "SOFRA", MessageFilter{}, ViewSenders, 10, 0)
	require.NoError(err, "SearchFastWithStats before rebuild")
	require.Len(first.Messages, 1)
	require.Equal(int64(1), first.TotalCount)
	require.NotNil(first.Stats)
	require.Equal(int64(1), first.Stats.MessageCount)

	msgPath := filepath.Join(analyticsDir, "messages", "year=2024", "data.parquet")
	parquettest.RewriteParquet(t, msgPath, parquettest.MessagesCols, `
		(1::BIGINT, 1::BIGINT, 'm1', 100::BIGINT, 'Hello SOFRA', 'snip', TIMESTAMP '2024-01-15 10:00:00', 1000::BIGINT, false, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1),
		(2::BIGINT, 1::BIGINT, 'm2', 101::BIGINT, 'Another SOFRA', 'snip', TIMESTAMP '2024-01-16 10:00:00', 2000::BIGINT, false, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1)
	`)

	_, err = engine.SearchFastWithStats(ctx, q, "SOFRA", MessageFilter{}, ViewSenders, 10, 0)
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(err, &unavailable)
	assert.Equal(cachepub.CacheDrifted, unavailable.Readiness)
}

func TestDuckDBEngine_SearchFastWithStatsRejectsAttachmentParquetDrift(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	pb := parquettest.NewTableBuilder(t).
		AddTable("messages", "messages/year=2024", "data.parquet", parquettest.MessagesCols, `
			(1::BIGINT, 1::BIGINT, 'm1', 100::BIGINT, 'Hello SOFRA', 'snip', TIMESTAMP '2024-01-15 10:00:00', 1000::BIGINT, false, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1)
		`).
		AddTable("sources", "sources", "sources.parquet", parquettest.SourcesCols, `(1::BIGINT, 'test@gmail.com', 'gmail')`).
		AddTable("participants", "participants", "participants.parquet", parquettest.ParticipantsCols, `(1::BIGINT, 'alice@test.com', 'test.com', 'Alice', '')`).
		AddTable("message_recipients", "message_recipients", "message_recipients.parquet", parquettest.MessageRecipientsColsWithEnvelope, `(1::BIGINT, 1::BIGINT, 'from', 'Alice', NULL::VARCHAR, NULL::VARCHAR, false)`).
		AddEmptyTable("labels", "labels", "labels.parquet", parquettest.LabelsCols, `(1::BIGINT, 'x')`).
		AddEmptyTable("message_labels", "message_labels", "message_labels.parquet", parquettest.MessageLabelsCols, `(1::BIGINT, 1::BIGINT)`).
		AddEmptyTable("attachments", "attachments", "attachments.parquet", parquettest.AttachmentsCols, `(1::BIGINT, 1::BIGINT, 100::BIGINT, 'x', '')`).
		AddTable("conversations", "conversations", "conversations.parquet", parquettest.ConversationsCols, `(100::BIGINT, 'thread100', '', 'email')`)

	analyticsDir, cleanup := pb.Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	ctx := t.Context()
	q := search.Parse("SOFRA")

	first, err := engine.SearchFastWithStats(ctx, q, "SOFRA", MessageFilter{}, ViewSenders, 10, 0)
	require.NoError(err, "SearchFastWithStats before attachments rebuild")
	require.NotNil(first.Stats)
	require.Len(first.Messages, 1)
	require.Equal(int64(0), first.Stats.AttachmentCount)
	require.Equal(0, first.Messages[0].AttachmentCount)

	attPath := filepath.Join(analyticsDir, "attachments", "attachments.parquet")
	parquettest.RewriteParquet(t, attPath, parquettest.AttachmentsCols, `(1::BIGINT, 1::BIGINT, 123::BIGINT, 'file.pdf', 'application/pdf')`)

	_, err = engine.SearchFastWithStats(ctx, q, "SOFRA", MessageFilter{}, ViewSenders, 10, 0)
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(err, &unavailable)
	assert.Equal(cachepub.CacheDrifted, unavailable.Readiness)
}

func TestDuckDBEngine_CacheFingerprintCoversRequiredParquetDirs(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	analyticsDir, cleanup := parquettest.Standard(t).Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	for _, dir := range cachepub.RequiredParquetDirs {
		t.Run(dir, func(t *testing.T) {
			before := engine.cacheFingerprint()
			touchParquetForTest(t, parquettest.FirstRequiredParquet(t, analyticsDir, dir))
			after := engine.cacheFingerprint()
			assert.NotEqual(before, after, "fingerprint should include %s", dir)
		})
	}
}

func TestStableOptionalColumnsRetriesWhenFingerprintChanges(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	staleCols := map[string]map[string]bool{parquetviews.DatasetMessages: map[string]bool{"message_type": true}}
	freshCols := map[string]map[string]bool{parquetviews.DatasetMessages: map[string]bool{"message_type": false}}
	fingerprints := []string{"before", "after", "after", "after"}
	probeCalls := 0

	cols, fp, err := stableOptionalColumns(t.Context(), func() string {
		require.NotEmpty(fingerprints, "unexpected fingerprint call")
		fp := fingerprints[0]
		fingerprints = fingerprints[1:]
		return fp
	}, func() (map[string]map[string]bool, error) {
		probeCalls++
		if probeCalls == 1 {
			return staleCols, nil
		}
		return freshCols, nil
	})

	require.NoError(err)
	assert.Equal(2, probeCalls)
	assert.Equal(freshCols, cols)
	assert.Equal("after", fp)
}

// TestDuckDBEngine_QueryPathMemoizesFullFingerprintWalks is the performance
// contract for per-query readiness validation: repeated queries against an
// unchanged committed cache perform exactly one full dataset fingerprint walk
// (at engine startup); a commit-marker republication triggers exactly one
// revalidation; and an out-of-band shard mutation without a marker change
// still forces a full inspection on the next query and is rejected as drift.
func TestDuckDBEngine_QueryPathMemoizesFullFingerprintWalks(t *testing.T) {
	// serial: swaps the package global cachepub.InspectDatasetFingerprint.
	require := require.New(t)
	assert := assert.New(t)

	walks := 0
	original := cachepub.InspectDatasetFingerprint
	cachepub.InspectDatasetFingerprint = func(analyticsDir string) (string, error) {
		walks++
		return cachepub.CacheDatasetFingerprint(analyticsDir)
	}
	t.Cleanup(func() { cachepub.InspectDatasetFingerprint = original })

	analyticsDir, cleanup := parquettest.Standard(t).Build()
	t.Cleanup(cleanup)

	engine, err := NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })
	require.Equal(1, walks, "startup performs the single full fingerprint walk")

	ctx := t.Context()
	for range 5 {
		_, err := engine.Aggregate(ctx, ViewSenders, DefaultAggregateOptions())
		require.NoError(err, "Aggregate against unchanged cache")
	}
	assert.Equal(1, walks, "queries against an unchanged cache must not re-walk the dataset")

	// A committed republication rewrites the marker: the next query must run
	// exactly one full revalidation, then memoize again.
	parquettest.RepublishCacheState(t, analyticsDir)
	_, err = engine.Aggregate(ctx, ViewSenders, DefaultAggregateOptions())
	require.NoError(err, "Aggregate after committed republication")
	assert.Equal(2, walks, "marker change triggers exactly one revalidation")
	_, err = engine.Aggregate(ctx, ViewSenders, DefaultAggregateOptions())
	require.NoError(err, "Aggregate after revalidation")
	assert.Equal(2, walks, "revalidated cache memoizes again")

	// An out-of-band shard mutation without a marker change alters the stat
	// signature, forcing a full inspection that classifies the cache as
	// drifted.
	touchParquetForTest(t, parquettest.FirstRequiredParquet(t, analyticsDir, parquetviews.DatasetMessages))
	_, err = engine.Aggregate(ctx, ViewSenders, DefaultAggregateOptions())
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(err, &unavailable)
	assert.Equal(cachepub.CacheDrifted, unavailable.Readiness)
	assert.Equal(3, walks, "out-of-band shard change forces a full inspection")
}

func touchParquetForTest(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err, "stat parquet file")
	modTime := info.ModTime().Add(time.Second)
	require.NoError(t, os.Chtimes(path, modTime, modTime), "touch parquet file")
}
