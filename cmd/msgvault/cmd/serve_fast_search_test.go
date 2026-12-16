package cmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

func TestDaemonFastSearchDedupVisibility(t *testing.T) {
	ctx := t.Context()
	c, st := openTestDaemonAnalyticsStore(t)
	_, err := st.DB().ExecContext(ctx, `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'reader@example.test');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread', 'email_thread');
		INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, sent_at, subject, rfc822_message_id)
			VALUES (1, 1, 1, 'first', 'email', '2024-01-01', 'Cedar', '<shared@example.test>'),
			       (2, 1, 1, 'second', 'email', '2024-01-02', 'Cedar', '<shared@example.test>');`)
	require.NoError(t, err)
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)

	start := func(mode string) (*daemonclient.Engine, *query.DuckDBEngine) {
		t.Helper()
		cfg := *c
		cfg.Analytics.Engine = mode
		engine, err := openDaemonDuckDBEngine(ctx, &cfg, st)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, engine.Close()) })
		daemon := newStoreAPIDaemon(t, &cfg, st, engine)
		// MCP's search_metadata uses daemonclient as its search backend.
		client, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		return client, engine
	}
	auto, direct := start(config.AnalyticsEngineAuto)
	forced, _ := start(config.AnalyticsEngineDuckDB)
	q := search.Parse("cedar")
	check := func(t *testing.T, want ...int64) {
		t.Helper()
		for offset, id := range want {
			page, err := auto.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewNoStats, 1, offset)
			require.NoError(t, err)
			assert.EqualValues(t, len(want), page.TotalCount)
			require.Len(t, page.Messages, 1)
			assert.Equal(t, id, page.Messages[0].ID)
		}
		count, err := auto.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewSenders, 0, 0)
		require.NoError(t, err)
		assert.Empty(t, count.Messages)
		assert.EqualValues(t, len(want), count.TotalCount)
		require.NotNil(t, count.Stats)
		assert.EqualValues(t, len(want), count.Stats.MessageCount)
	}
	checkUnavailable := func(t *testing.T, err error) {
		t.Helper()
		var unavailable *daemonclient.APIError
		require.ErrorAs(t, err, &unavailable)
		assert.Equal(t, http.StatusServiceUnavailable, unavailable.Status)
		assert.Equal(t, "analytical_cache_unavailable", unavailable.Code)
	}

	t.Run("warm", func(t *testing.T) { check(t, 2, 1) })
	t.Run("size edit keeps DuckDB available", func(t *testing.T) {
		require.NoError(t, st.SetMessageSizeEstimate(ctx, 1, 1234))
		total, err := forced.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 2, total)
	})
	_, err = st.MergeDuplicates(ctx, 1, []int64{2}, "batch")
	require.NoError(t, err)
	t.Run("hidden", func(t *testing.T) {
		check(t, 1)
		// Direct callers request the page and total separately.
		rows, err := direct.SearchFast(ctx, q, query.MessageFilter{}, 1, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.EqualValues(t, 1, rows[0].ID)
		n, err := direct.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 1, n)

		_, err = forced.SearchFastCount(ctx, q, query.MessageFilter{})
		checkUnavailable(t, err)
		_, _, err = forced.GetDeletionTargetsBySearchBounded(ctx, q, query.MessageFilter{}, query.DeletionSearchFast, 1)
		checkUnavailable(t, err)
	})
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	t.Run("rebuilt", func(t *testing.T) { check(t, 1) })
	restored, err := st.UndoDedup(ctx, "batch")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	t.Run("restored", func(t *testing.T) { check(t, 2, 1) })

	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	t.Run("republished", func(t *testing.T) {
		total, err := forced.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 2, total)
		check(t, 2, 1)
	})
	t.Run("undo above published boundary", func(t *testing.T) {
		_, err := st.DB().ExecContext(ctx, `
			INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type,
			                      sent_at, subject, rfc822_message_id, deleted_at, delete_batch_id)
			VALUES (3, 1, 1, 'third', 'email',
			        '2024-01-03', 'Cedar', '<shared@example.test>', '2024-01-04', 'new')`)
		require.NoError(t, err)
		total, err := forced.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		restored, err := st.UndoDedup(ctx, "new")
		require.NoError(t, err)
		require.EqualValues(t, 1, restored)
		check(t, 3, 2, 1)
	})
}
