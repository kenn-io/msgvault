package cmd

import (
	"context"
	"encoding/json/v2"
	"testing"

	"go.kenn.io/msgvault/internal/cachebuild"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func mcpToolResultText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	require.NotNil(t, res)
	require.NotEmpty(t, res.Content)
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok, "expected text content, got %T", res.Content[0])
	return tc.Text
}

// duplicatePairArchive holds messages 1 and 3, which a dedup can merge. The batch
// "earlier" hid message 2 before the cache was built, so the cache lacks it.
var duplicatePairArchive = cachedArchive{seed: func(t *testing.T, st *store.Store) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'reader@example.test');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread', 'email_thread');
		INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, sent_at, subject)
			VALUES (1, 1, 1, 'first', 'email', '2024-01-01', 'Cedar'),
			       (2, 1, 1, 'second', 'email', '2024-01-03', 'Cedar'),
			       (3, 1, 1, 'third', 'email', '2024-01-02', 'Cedar');`)
	require.NoError(t, err)
	_, err = st.MergeDuplicates(t.Context(), 1, []int64{2}, "earlier")
	require.NoError(t, err)
}}

// fastSearchDaemons serves one archive with a current cache in both engine modes.
type fastSearchDaemons struct {
	cfg          *config.Config
	st           *store.Store
	auto, forced *daemonclient.Engine
	direct       *analytics.Engine
	session      *sdkmcp.ClientSession
}

func startFastSearchDaemons(t *testing.T) *fastSearchDaemons {
	t.Helper()
	d := &fastSearchDaemons{}
	d.cfg, d.st = duplicatePairArchive.open(t)
	start := func(mode string) (*daemonclient.Engine, *analytics.Engine) {
		cfg := *d.cfg
		cfg.Analytics.Engine = mode
		engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), &cfg, d.st)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, engine.Close()) })
		daemon := newStoreAPIDaemon(t, &cfg, d.st, engine)
		// MCP's search_metadata uses daemonclient as its search backend.
		client, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		return client, engine
	}
	d.auto, d.direct = start(config.AnalyticsEngineAuto)
	d.forced, _ = start(config.AnalyticsEngineDuckDB)
	mcpClient, err := daemonclient.New(daemonclient.Config{URL: newStoreAPIDaemon(t, d.cfg, d.st, d.direct).URL, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mcpClient.Close() })
	mcpCtx, cancel := context.WithCancel(t.Context())
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() {
		done <- mcpserver.ServeTransport(mcpCtx, daemonMCPServeOptions(mcpCtx, mcpClient, nil), serverTransport)
	}()
	d.session, err = sdkmcp.NewClient(&sdkmcp.Implementation{Name: "dedup-test", Version: "1"}, nil).Connect(mcpCtx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.session.Close(); cancel(); <-done })
	return d
}

func (d *fastSearchDaemons) check(t *testing.T, want ...int64) {
	t.Helper()
	ctx, q := t.Context(), search.Parse("cedar")
	result, err := d.session.CallTool(ctx, &sdkmcp.CallToolParams{Name: messages.ToolSearchMetadata, Arguments: map[string]any{"query": "cedar"}})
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
	assert.EqualValues(t, len(want), decoded.Total)
	for _, client := range []*daemonclient.Engine{d.auto, d.forced} {
		// The last page of one shows the order and the paging at once.
		last := len(want) - 1
		page, err := client.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewNoStats, 1, last)
		require.NoError(t, err)
		assert.EqualValues(t, len(want), page.TotalCount)
		require.Len(t, page.Messages, 1)
		assert.Equal(t, want[last], page.Messages[0].ID)
		count, err := client.SearchFastWithStats(ctx, q, "cedar", query.MessageFilter{}, query.ViewSenders, 0, 0)
		require.NoError(t, err)
		assert.Empty(t, count.Messages)
		assert.EqualValues(t, len(want), count.TotalCount)
		require.NotNil(t, count.Stats)
		assert.EqualValues(t, len(want), count.Stats.MessageCount)
	}
}

func (d *fastSearchDaemons) checkPublished(t *testing.T) {
	t.Helper()
	state, err := cachepub.ReadCacheSyncState(d.cfg.AnalyticsDir())
	require.NoError(t, err)
	invalid, err := d.st.CachedMessageFactsInvalidated(t.Context(), state.LastRelatedChangeSeq)
	require.NoError(t, err)
	assert.False(t, invalid)
}

func TestDaemonFastSearchDedupVisibility(t *testing.T) {
	ctx, q := t.Context(), search.Parse("cedar")
	d := startFastSearchDaemons(t)
	t.Run("warm", func(t *testing.T) { d.checkPublished(t); d.check(t, 3, 1) })
	t.Run("size edit keeps DuckDB available", func(t *testing.T) {
		var before int64
		require.NoError(t, d.st.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&before))
		require.NoError(t, d.st.SetMessageSizeEstimate(ctx, 1, 1234))
		invalid, err := d.st.CachedMessageFactsInvalidated(ctx, before)
		require.NoError(t, err)
		assert.False(t, invalid)
		total, err := d.forced.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 2, total)
	})
	t.Run("new source-deleted message", func(t *testing.T) {
		_, err := d.st.DB().ExecContext(ctx, `INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, sent_at, subject, deleted_from_source_at) VALUES (4, 1, 1, 'fourth', 'email', '2024-01-04', 'Maple', '2024-01-05')`)
		require.NoError(t, err)
		for _, client := range []*daemonclient.Engine{d.auto, d.forced} {
			rows, err := client.SearchFast(ctx, search.Parse("maple"), query.MessageFilter{}, 10, 0)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.EqualValues(t, 4, rows[0].ID)
		}
	})
	_, err := d.st.MergeDuplicates(ctx, 1, []int64{3}, "batch")
	require.NoError(t, err)
	t.Run("hidden", func(t *testing.T) {
		d.check(t, 1)
		// Direct callers request the page and total separately.
		rows, err := d.direct.SearchFast(ctx, q, query.MessageFilter{}, 1, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.EqualValues(t, 1, rows[0].ID)
		n, err := d.direct.SearchFastCount(ctx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, 1, n)
		targets, _, err := d.forced.GetDeletionTargetsBySearchBounded(ctx, q, query.MessageFilter{}, query.DeletionSearchFast, 1)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.EqualValues(t, 1, targets[0].MessageID)
	})
}

func TestDaemonFastSearchUndoFromCurrentCache(t *testing.T) {
	for _, tc := range []struct {
		name, batch string
		want        []int64
	}{
		{"below the published boundary", "earlier", []int64{2, 3, 1}},
		{"above the published boundary", "new", []int64{4, 3, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := startFastSearchDaemons(t)
			_, err := d.st.DB().ExecContext(ctx, `
				INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type,
				                      sent_at, subject, deleted_at, delete_batch_id)
				VALUES (4, 1, 1, 'fourth', 'email',
				        '2024-01-04', 'Cedar', '2024-01-05', 'new')`)
			require.NoError(t, err)
			total, err := d.forced.SearchFastCount(ctx, search.Parse("cedar"), query.MessageFilter{})
			require.NoError(t, err)
			require.EqualValues(t, 2, total)
			d.checkPublished(t)
			restored, err := d.st.UndoDedup(ctx, tc.batch)
			require.NoError(t, err)
			require.EqualValues(t, 1, restored)
			d.check(t, tc.want...)
		})
	}
}
