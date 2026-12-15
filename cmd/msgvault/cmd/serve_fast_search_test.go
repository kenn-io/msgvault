package cmd

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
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
		server := api.NewServerWithOptions(api.ServerOptions{
			Config: &cfg, Store: st, Engine: engine, Logger: slog.New(slog.DiscardHandler),
		})
		daemon := httptest.NewServer(server.Router())
		t.Cleanup(daemon.Close)
		client, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		return client, engine
	}
	auto, direct := start(config.AnalyticsEngineAuto)
	forced, _ := start(config.AnalyticsEngineDuckDB)
	q := search.Parse("cedar")
	check := func(t *testing.T, stale bool, want ...int64) {
		t.Helper()
		for offset := 0; offset <= len(want); offset++ {
			page, err := auto.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewNoStats, 1, offset)
			require.NoError(t, err)
			assert.EqualValues(t, len(want), page.TotalCount)
			if offset == len(want) {
				assert.Empty(t, page.Messages)
			} else if assert.Len(t, page.Messages, 1) {
				assert.Equal(t, want[offset], page.Messages[0].ID)
			}
		}
		count, err := auto.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewSenders, 0, 0)
		require.NoError(t, err)
		assert.Empty(t, count.Messages)
		assert.EqualValues(t, len(want), count.TotalCount)
		require.NotNil(t, count.Stats)
		assert.EqualValues(t, len(want), count.Stats.MessageCount)

		// The daemon combines page and count. Direct callers can request each separately.
		rows, err := direct.SearchFast(ctx, q, query.MessageFilter{}, 1, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want[0], rows[0].ID)
		n, err := direct.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, len(want), n)

		total, err := forced.SearchFastCount(ctx, q, query.MessageFilter{})
		if stale {
			var unavailable *daemonclient.APIError
			require.ErrorAs(t, err, &unavailable)
			assert.Equal(t, http.StatusServiceUnavailable, unavailable.Status)
			assert.Equal(t, "analytical_cache_unavailable", unavailable.Code)
			return
		}
		require.NoError(t, err)
		assert.EqualValues(t, len(want), total)
	}

	t.Run("warm", func(t *testing.T) { check(t, false, 2, 1) })
	_, err = st.MergeDuplicates(ctx, 1, []int64{2}, "batch")
	require.NoError(t, err)
	t.Run("hidden", func(t *testing.T) { check(t, true, 1) })
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	t.Run("rebuilt", func(t *testing.T) { check(t, false, 1) })
	restored, err := st.UndoDedup(ctx, "batch")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	t.Run("restored", func(t *testing.T) { check(t, true, 2, 1) })
}
