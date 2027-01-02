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

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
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
	// One transaction: outside it, every schema statement waits for the disk.
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `INSERT INTO sources (id,source_type,identifier) VALUES (1,'gmail','reader@example.test');
 INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type) VALUES (1,1,'thread','email_thread');
 INSERT INTO messages (id,conversation_id,source_id,source_message_id,message_type,sent_at,subject,snippet) VALUES
 (1,1,1,'one','email','2024-01-01','first note','preview'),
 (2,1,1,'two','email','2024-01-02','second note','preview'),
 (3,1,1,'three','email','2024-01-03','third note','preview');`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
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
	sentAt := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	body := sql.NullString{String: "Seaglass sample.", Valid: true}
	want := make(map[int64]int)
	for _, count := range []int{2, 0} {
		id := f.NewMessage().WithSentAt(sentAt).WithSubject("Seaglass").WithAttachmentCount(count).Create(t, f.Store)
		want[id] = count
		require.NoError(t, f.Store.UpsertMessageBody(id, body, sql.NullString{}))
	}
	deleted := f.NewMessage().WithSourceMessageID("deleted").WithSubject("Seaglass").WithSentAt(sentAt.Add(time.Hour)).Create(t, f.Store)
	require.NoError(t, f.Store.UpsertMessageBody(deleted, body, sql.NullString{}))
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	require.NoError(t, f.Store.MarkMessageDeletedContext(t.Context(), f.Source.ID, "deleted"))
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
			result := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, tc.name, tc.handler, map[string]any{"query": "seaglass", "limit": float64(len(want))})
			assert.False(t, result.HasMore)
			grouped := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, tc.name, tc.handler, map[string]any{"query": "seaglass", "group_by": "conversation"})
			require.Len(t, grouped.Data, 1)
			assert.Contains(t, want, grouped.Data[0].ID)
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

func TestConversationSearchTools(t *testing.T) {
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{Thread: "first", From: "other@example.org", Subject: "project", Body: "project update"})
	f.PersistEmail(storetest.EmailSpec{Thread: "second", From: "author@example.org", To: []string{"reader@example.org"},
		Subject: "project", Body: "project project project outline", SentAt: time.Unix(101, 0).UTC()})
	f.PersistEmail(storetest.EmailSpec{Thread: "second", From: "author@example.org",
		Subject: "project reply", Body: "project revised", SentAt: time.Unix(102, 0).UTC()})
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	adapter := metadataDaemonWithPeer(t, engine, nil, nil, "", f.Store)
	embedded := NewEmbeddedReader(f.Store, "")
	t.Cleanup(embedded.Close)
	session := task5ConnectClient(t, ServeOptions{Engine: adapter}, false)
	grouped, ok := engine.(query.ConversationSearcher)
	require.True(t, ok)
	for _, name := range []string{messages.ToolSearchMetadata, messages.ToolSearchMessageBodies} {
		t.Run(name, func(t *testing.T) {
			// Compare both transports with the engine without prescribing its ranking.
			var first *query.SearchFastResult
			var err error
			if name == messages.ToolSearchMessageBodies {
				first, err = grouped.SearchBodyConversations(t.Context(), search.Parse("project"), 1, 0)
			} else {
				first, err = grouped.SearchFastConversations(t.Context(), search.Parse("project"), query.MessageFilter{}, 1, 0)
			}
			require.NoError(t, err)
			require.Len(t, first.Conversations, 1)
			want := first.Conversations[0]
			for _, page := range []struct {
				limit, offset, returned int
				more                    bool
			}{{1, 0, 1, true}, {1, 1, 1, false}, {2, 0, 2, false}, {2, 2, 0, false}} {
				args := map[string]any{"query": "project", "group_by": "conversation", "limit": float64(page.limit), "offset": float64(page.offset)}
				remote, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
				require.NoError(t, err)
				responses := []*sdkmcp.CallToolResult{remote}
				// The adapter also has to convert multiple hits and distinguish
				// an empty page from a daemon that omitted grouped results.
				if page.limit == 1 {
					direct, structured, err := embedded.Call(t.Context(), []int64{f.Source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: name}}, args)
					require.NoError(t, err)
					direct.StructuredContent = structured
					responses = append(responses, direct)
				}
				for _, response := range responses {
					require.False(t, response.IsError, task5SDKResultText(response))
					result := task5StructuredAs[messages.BodySearchPage[messages.KeywordItem]](t, response)
					assert.Equal(t, page.more, result.HasMore)
					assert.Equal(t, page.returned, result.Returned)
					assert.Equal(t, page.offset, result.Offset)
					assert.Equal(t, int64(-1), result.Total)
					require.Len(t, result.Data, page.returned)
					if page.returned != 1 {
						continue
					}
					if page.offset == 1 {
						assert.Equal(t, "0001-01-01T00:00:00Z", result.Data[0].NewestAt)
						continue
					}
					hit := result.Data[0]
					assert.Equal(t, want.MessageCount, hit.MessageCount)
					assert.Equal(t, want.Participants, hit.Participants)
					assert.Equal(t, want.SourceConversationID, hit.SourceConversationID)
					assert.Equal(t, want.ID, hit.ID)
					assert.Equal(t, want.Subject, hit.Subject)
					assert.Equal(t, want.NewestAt.Format(time.RFC3339Nano), hit.NewestAt)
					assert.Equal(t, want.SentAt.UTC(), hit.SentAt.UTC())
					if name == messages.ToolSearchMessageBodies {
						require.NotEmpty(t, want.BodyContextSnippets)
						require.NotEmpty(t, hit.Matches)
						assert.Equal(t, want.BodyContextSnippets[0], hit.Matches[0].Snippet)
					}
				}
			}
		})
	}
}

func TestConversationSearchAdapterBodyProbeBudget(t *testing.T) {
	f := storetest.New(t)
	// Requesting limit+1 anywhere on the MCP path would extract the stale probe.
	id := f.PersistBodySearchProbe()
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	adapter := metadataDaemonWithPeer(t, engine, nil, nil, "", f.Store)
	page := mcptest.RunTool[messages.BodySearchPage[messages.KeywordItem]](t, messages.ToolSearchMessageBodies, newTestHandlers(adapter).SearchMessageBodies,
		map[string]any{"query": "needle", "group_by": "conversation", "limit": float64(1)})
	require.Len(t, page.Data, 1)
	assert.True(t, page.HasMore)
	assert.Equal(t, id, page.Data[0].ID)
}
