package cmd

import (
	"context"
	"encoding/json/v2"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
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
	_, err = st.DB().ExecContext(ctx, `INSERT INTO message_bodies (message_id, body_text) VALUES (1, 'cedar body'), (2, 'cedar body')`)
	require.NoError(t, err)
	_, err = st.BackfillFTS(nil)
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
	mcpClient, err := daemonclient.New(daemonclient.Config{URL: newStoreAPIDaemon(t, c, st, direct).URL, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mcpClient.Close() })
	mcpCtx, cancel := context.WithCancel(ctx)
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() {
		done <- mcpserver.ServeTransport(mcpCtx, daemonMCPServeOptions(mcpCtx, mcpClient, nil), serverTransport)
	}()
	session, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "dedup-test", Version: "1"}, nil).Connect(mcpCtx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close(); cancel(); <-done })
	q := search.Parse("cedar")
	check := func(t *testing.T, want ...int64) {
		t.Helper()
		for _, tool := range []string{mcpserver.ToolSearchMetadata, mcpserver.ToolSearchMessageBodies} {
			result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: tool, Arguments: map[string]any{"query": "cedar"}})
			require.NoError(t, err)
			require.False(t, result.IsError, mcpToolResultText(t, result))
			var decoded struct {
				Data []struct {
					ID int64 `json:"id"`
				} `json:"data"`
				Total int64 `json:"total"`
			}
			require.NoError(t, json.Unmarshal([]byte(mcpToolResultText(t, result)), &decoded))
			ids := make([]int64, 0, len(decoded.Data))
			for _, row := range decoded.Data {
				ids = append(ids, row.ID)
			}
			assert.ElementsMatch(t, want, ids)
			if tool == mcpserver.ToolSearchMetadata {
				assert.EqualValues(t, len(want), decoded.Total)
			}
		}
		for _, client := range []*daemonclient.Engine{auto, forced} {
			for offset, id := range want {
				page, err := client.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewNoStats, 1, offset)
				require.NoError(t, err)
				assert.EqualValues(t, len(want), page.TotalCount)
				require.Len(t, page.Messages, 1)
				assert.Equal(t, id, page.Messages[0].ID)
			}
			count, err := client.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewSenders, 0, 0)
			require.NoError(t, err)
			assert.Empty(t, count.Messages)
			assert.EqualValues(t, len(want), count.TotalCount)
			require.NotNil(t, count.Stats)
			assert.EqualValues(t, len(want), count.Stats.MessageCount)
		}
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

		total, err := forced.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
		targets, _, err := forced.GetDeletionTargetsBySearchBounded(ctx, q, query.MessageFilter{}, query.DeletionSearchFast, 1)
		require.NoError(t, err)
		require.Len(t, targets, 1)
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
		_, err = st.DB().ExecContext(ctx, `INSERT INTO message_bodies (message_id, body_text) VALUES (3, 'cedar body')`)
		require.NoError(t, err)
		_, err = st.BackfillFTS(nil)
		require.NoError(t, err)
		restored, err := st.UndoDedup(ctx, "new")
		require.NoError(t, err)
		require.EqualValues(t, 1, restored)
		check(t, 3, 2, 1)
	})
	t.Run("source deleted insert", func(t *testing.T) {
		_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, `INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, sent_at, subject, deleted_from_source_at) VALUES (4, 1, 1, 'fourth', 'email', '2024-01-04', 'Maple', '2024-01-05')`)
		require.NoError(t, err)
		for _, client := range []*daemonclient.Engine{auto, forced} {
			rows, err := client.SearchFast(ctx, search.Parse("maple"), query.MessageFilter{}, 10, 0)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.EqualValues(t, 4, rows[0].ID)
		}
	})
}
