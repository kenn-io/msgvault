//go:build cgo

package mcp

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/sqlobserve"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func seedMetadataSearch(t *testing.T, db *sql.DB) {
	t.Helper()
	schema, err := os.ReadFile("../store/schema.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO sources (id,source_type,identifier) VALUES (1,'gmail','reader@example.test');
 INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type) VALUES (1,1,'thread','email_thread');
 INSERT INTO messages (id,conversation_id,source_id,source_message_id,message_type,sent_at,subject,snippet) VALUES
 (1,1,1,'one','email','2024-01-01','first note','preview'),
 (2,1,1,'two','email','2024-01-02','second note','preview'),
 (3,1,1,'three','email','2024-01-03','third note','preview');`)
	require.NoError(t, err)
}

// metadataDaemon serves engine over HTTP.
func metadataDaemon(t *testing.T, engine query.Engine, requests *atomic.Int32) *daemonclient.Engine {
	t.Helper()
	return metadataDaemonWithPeer(t, engine, requests, nil, "")
}

func metadataDaemonWithPeer(
	t *testing.T,
	engine query.Engine,
	fastRequests, boundedDeletionRequests *atomic.Int32,
	remoteAddr string,
	st ...*store.Store,
) *daemonclient.Engine {
	t.Helper()
	opts := api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: "synthetic-owner-key"}},
		Engine: engine, Logger: slog.New(slog.DiscardHandler),
	}
	if len(st) > 0 {
		opts.Store = st[0]
	}
	server := api.NewServerWithOptions(opts)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/search/fast" && fastRequests != nil {
			fastRequests.Add(1)
		}
		if r.URL.Path == "/api/v1/messages/gmail-ids" && r.URL.Query().Get("max_results") != "" && boundedDeletionRequests != nil {
			boundedDeletionRequests.Add(1)
		}
		if remoteAddr != "" {
			request := r.Clone(r.Context())
			request.RemoteAddr = remoteAddr
			r = request
		}
		server.Router().ServeHTTP(w, r)
	}))
	t.Cleanup(daemon.Close)
	adapter, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, APIKey: "synthetic-owner-key", AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, adapter.Close()) })
	return adapter
}

func TestSearchMetadataSingleRequestSQLiteStatements(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		offset      int
		ids         []int64
		total       int64
		statements  int
	}{
		{"first page", "after:2023-01-01", 0, []int64{3, 2}, 3, 3},
		{"last page", "after:2023-01-01", 2, []int64{1}, 3, 3},
		{"past end", "after:2023-01-01", 9, nil, 3, 2},
		{"empty", "after:2099-01-01", 0, nil, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			db, observer := sqlobserve.Open(t, nil)
			seedMetadataSearch(t, db)
			var requests atomic.Int32
			adapter := metadataDaemon(t, query.NewSQLiteEngine(db), &requests)
			observer.Reset()
			result := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, messages.ToolSearchMetadata, newTestHandlers(adapter).SearchMetadata, map[string]any{"query": tc.query, "limit": float64(2), "offset": float64(tc.offset)})
			ids := make([]int64, 0, len(result.Data))
			for _, message := range result.Data {
				ids = append(ids, message.ID)
			}
			assert.Equal(tc.ids, append([]int64(nil), ids...))
			assert.Equal(tc.total, result.Total)
			assert.Equal(int32(1), requests.Load())
			assert.Len(observer.Statements(), tc.statements)
		})
	}
}

func TestRemoteSearchFastZeroLimitKeepsDefaultPage(t *testing.T) {
	assert := assert.New(t)
	db, observer := sqlobserve.Open(t, nil)
	seedMetadataSearch(t, db)
	var requests atomic.Int32
	adapter := metadataDaemon(t, query.NewSQLiteEngine(db), &requests)
	observer.Reset()
	results, err := adapter.SearchFast(t.Context(), search.Parse("after:2023-01-01"), query.MessageFilter{}, 0, 0)
	require.NoError(t, err)
	assert.Len(results, 3, "SearchFast keeps its default page; only the combined API uses zero for count-only")
	assert.Equal(int32(1), requests.Load())
	assert.Len(observer.Statements(), 3)
}

// Observe the bounds that reach the real query engine after MCP and HTTP parsing.
type observedDomainSearch struct {
	query.Engine

	limit, offset atomic.Int64
}

func (e *observedDomainSearch) SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (query.DomainSearchResult, error) {
	e.limit.Store(int64(limit))
	e.offset.Store(int64(offset))
	return e.Engine.SearchByDomains(ctx, domains, after, before, limit, offset, sourceIDs)
}

func TestSearchByDomainsPagesThroughDaemon(t *testing.T) {
	db, _ := sqlobserve.Open(t, nil)
	seedMetadataSearch(t, db)
	_, err := db.ExecContext(t.Context(), `INSERT INTO participants (id,email_address,domain) VALUES (1,'peer@example.com','example.com');
 INSERT INTO message_recipients (message_id,participant_id,recipient_type) SELECT id,1,'to' FROM messages;`)
	require.NoError(t, err)
	var requests atomic.Int32
	engine := &observedDomainSearch{Engine: query.NewSQLiteEngine(db)}
	h := newTestHandlers(metadataDaemon(t, engine, &requests))

	type page struct {
		returned, offset int
		hasMore          bool
	}
	var pages []page
	var got []int64
	offset := 0
	for range 3 {
		resp := mcptest.RunTool[messages.SearchByDomainsResponse](t, "search_by_domains", h.SearchByDomains, map[string]any{
			"domains": "example.com",
			"limit":   float64(2),
			"offset":  float64(offset),
		})
		pages = append(pages, page{resp.Returned, resp.Offset, resp.HasMore})
		for _, m := range resp.Data {
			got = append(got, m.ID)
		}
		if !resp.HasMore {
			break
		}
		offset += resp.Returned
	}

	assert.Equal(t, []page{{2, 0, true}, {1, 2, false}}, pages)
	assert.Equal(t, []int64{3, 2, 1}, got, "newest first, each message once")
	beyond := mcptest.RunTool[messages.SearchByDomainsResponse](t, "search_by_domains", h.SearchByDomains, map[string]any{"domains": "example.com", "limit": float64(5000), "offset": float64(1500)})
	assert.Equal(t, int64(500), engine.limit.Load())
	assert.Equal(t, int64(1500), engine.offset.Load())
	assert.Equal(t, 1500, beyond.Offset)
	assert.Empty(t, beyond.Data)
	assert.False(t, beyond.HasMore)
}

type observedDeletionSearch struct {
	query.Engine

	t        *testing.T
	resolver query.BoundedDeletionTargetSearchResolver
}

func (e observedDeletionSearch) GetDeletionTargetsBySearchBounded(ctx context.Context, q *search.Query, filter query.MessageFilter, mode query.DeletionSearchMode, maxResults int) ([]query.DeletionTarget, int, error) {
	assert.Equal(e.t, query.MaxDeletionTargetSearchResults, maxResults, "the resolver must request one overflow result")
	return e.resolver.GetDeletionTargetsBySearchBounded(ctx, q, filter, mode, maxResults)
}

func TestStageDeletionThroughRemoteDaemonStagesEveryMatchWithOneBoundedSearchRequest(t *testing.T) {
	req := require.New(t)
	f := storetest.New(t)
	st := f.Store
	tx, err := st.DB().BeginTx(t.Context(), nil)
	req.NoError(err)
	t.Cleanup(func() { _ = tx.Rollback() })
	persist := func(key, subject, body string) {
		var id int64
		req.NoError(tx.QueryRowContext(t.Context(), st.Rebind(`INSERT INTO messages (conversation_id, source_id, source_message_id, message_type, subject) VALUES (?, ?, ?, 'email', ?) RETURNING id`), f.ConvID, f.Source.ID, key, subject).Scan(&id))
		_, err = tx.ExecContext(t.Context(), st.Rebind(`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`), id, body)
		req.NoError(err)
	}
	var metadataIDs, bodyIDs []string
	for i := range 3 {
		id := fmt.Sprintf("meta-%03d", i)
		persist(id, "selectionmarker", "filler")
		metadataIDs = append(metadataIDs, id)
	}
	for i := range 2 {
		id := fmt.Sprintf("body-%03d", i)
		persist(id, "plain", "bodyneedle")
		bodyIDs = append(bodyIDs, id)
	}
	req.NoError(tx.Commit())
	indexed, err := st.BackfillFTS(nil)
	req.NoError(err)
	req.Equal(int64(len(metadataIDs)+len(bodyIDs)), indexed)
	var requests atomic.Int32
	var boundedRequests atomic.Int32
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	resolver, ok := engine.(query.BoundedDeletionTargetSearchResolver)
	req.True(ok)
	daemon := metadataDaemonWithPeer(t, observedDeletionSearch{Engine: engine, resolver: resolver, t: t}, &requests,
		&boundedRequests, "203.0.113.9:4242", st)

	stage := func(t *testing.T, args map[string]any) (*captureDeletionManifestSaver, stageDeletionResponse) {
		t.Helper()
		saver := &captureDeletionManifestSaver{}
		h := &handlers{
			Engine:        daemon,
			manifestSaver: saver,
		}
		result := mcptest.RunTool[stageDeletionResponse](t, "stage_deletion", h.stageDeletion, args)
		require.NotNil(t, saver.manifest)
		return saver, result
	}

	t.Run("metadata matches stage with one bounded request", func(t *testing.T) {
		assert := assert.New(t)
		before := boundedRequests.Load()
		saver, result := stage(t, map[string]any{"query": "subject:selectionmarker"})
		assert.ElementsMatch(metadataIDs, saver.manifest.GmailIDs)
		assert.Equal(len(metadataIDs), result.MessageCount)
		assert.Equal(before+1, boundedRequests.Load())
		assert.Zero(requests.Load(), "bounded staging must not call paginated fast search")
	})
	t.Run("full-text fallback stages with a second bounded request", func(t *testing.T) {
		assert := assert.New(t)
		// The daemon refuses to stage by text until its first index check finishes.
		probe := &handlers{
			Engine:        daemon,
			manifestSaver: &captureDeletionManifestSaver{},
		}
		for {
			result := mcptest.CallToolDirect(t, "stage_deletion", probe.stageDeletion, map[string]any{"query": "bodyneedle"})
			if !result.IsError {
				break
			}
			require.Contains(t, mcptest.ResultText(t, result), "search_index_incomplete")
		}
		before := boundedRequests.Load()
		saver, result := stage(t, map[string]any{"query": "bodyneedle"})
		assert.ElementsMatch(bodyIDs, saver.manifest.GmailIDs)
		assert.Equal(len(bodyIDs), result.MessageCount)
		assert.Equal(before+2, boundedRequests.Load())
		assert.Zero(requests.Load(), "bounded staging must not call paginated fast search")
	})
}

func TestSearchMetadataSenderSearchRoundTrip(t *testing.T) {
	db, _ := sqlobserve.Open(t, nil)
	seedMetadataSearch(t, db)
	_, err := db.ExecContext(t.Context(), `INSERT INTO participants(id,email_address,display_name) VALUES(1,'alex@example.com','Alex Kim');
 INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(1,1,'from');`)
	require.NoError(t, err)
	var requests atomic.Int32
	h := newTestHandlers(metadataDaemon(t, query.NewSQLiteEngine(db), &requests))
	for _, tool := range []struct {
		name    string
		handler mcptest.ToolHandler
	}{
		{messages.ToolSearchMetadata, h.SearchMetadata},
		{messages.ToolSearchMessages, h.SearchMessages},
	} {
		t.Run(tool.name, func(t *testing.T) {
			response := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, tool.name, tool.handler, map[string]any{"query": "from:alex"})
			var ids []int64
			for _, row := range response.Data {
				ids = append(ids, row.ID)
			}
			assert.Equal(t, []int64{1}, ids)
		})
	}
}

func TestKeywordSearchAttachmentCountsThroughDaemon(t *testing.T) {
	f := storetest.New(t)
	want := make(map[int64]int)
	for _, count := range []int{2, 0} {
		id := f.NewMessage().WithSubject("Seaglass").WithAttachmentCount(count).Create(t, f.Store)
		want[id] = count
		require.NoError(t, f.Store.UpsertMessageBody(id, sql.NullString{String: "Seaglass sample.", Valid: true}, sql.NullString{}))
	}
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	h := newTestHandlers(metadataDaemonWithPeer(t, engine, nil, nil, "", f.Store))
	for _, tc := range []struct {
		name    string
		handler mcptest.ToolHandler
	}{
		{messages.ToolSearchMetadata, h.SearchMetadata},
		{messages.ToolSearchMessageBodies, h.SearchMessageBodies},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, tc.name, tc.handler, map[string]any{"query": "seaglass"})
			require.Len(t, result.Data, len(want))
			counts := make(map[int64]int)
			for _, hit := range result.Data {
				counts[hit.ID] = hit.AttachmentCount
				assert.Equal(t, want[hit.ID] > 0, hit.HasAttachments)
			}
			assert.Equal(t, want, counts)
		})
	}
}
