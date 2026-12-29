package queryapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/queryapi"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
)

func newQueryServer(t *testing.T, engine query.Engine) *api.Server {
	t.Helper()
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Engine: engine,
		Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv
}

func TestHandleAggregates(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateRows: []query.AggregateRow{
			{Key: "alice@example.com", Count: 100, TotalSize: 50000, AttachmentSize: 10000, AttachmentCount: 5},
			{Key: "bob@example.com", Count: 50, TotalSize: 25000, AttachmentSize: 5000, AttachmentCount: 2},
		},
	}
	srv := newQueryServer(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp queryapi.AggregateResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal("senders", resp.ViewType, "view_type")
	require.Len(resp.Rows, 2, "rows count")
	assert.Equal("alice@example.com", resp.Rows[0].Key, "first row key")
}

// TestHandleAggregatesListsView catches API parsing or response conversion
// that rejects the Lists view or reports it as another aggregate dimension.
func TestHandleAggregatesListsView(t *testing.T) {
	t.Parallel()
	srv := newQueryServer(t, &querytest.MockEngine{})
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=lists", nil))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var resp queryapi.AggregateResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, "lists", resp.ViewType)
}

func TestHandleAggregatesCacheUnavailable(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateFunc: func(_ context.Context, viewType query.ViewType, _ query.AggregateOptions) ([]query.AggregateRow, error) {
			assert.Equal(query.ViewSenders, viewType)
			return nil, fmt.Errorf("aggregate: %w", cachepub.ErrCacheUnavailable)
		},
	}
	srv := newQueryServer(t, engine)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil))

	assert.Equal(http.StatusServiceUnavailable, w.Code, "body: %s", w.Body.String())
	var resp apiwire.ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal("analytical_cache_unavailable", resp.Error)
	assert.Equal("The committed analytical cache is unavailable", resp.Message)
}

func TestHandleAggregatesNoEngine(t *testing.T) {
	t.Parallel()
	srv := newQueryServer(t, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "status")
}

func TestHandleAggregatesInvalidViewType(t *testing.T) {
	t.Parallel()
	srv := newQueryServer(t, &querytest.MockEngine{})
	for _, path := range []string{
		"/api/v1/aggregates?view_type=invalid",
		"/api/v1/aggregates/sub?view_type=invalid",
		"/api/v1/search/fast?q=test&view_type=invalid",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

			assert.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), "lists",
				"validation must advertise every supported aggregate view")
		})
	}
}

func TestHandleSubAggregates(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateRows: []query.AggregateRow{
			{Key: "INBOX", Count: 80, TotalSize: 40000},
			{Key: "SENT", Count: 20, TotalSize: 10000},
		},
	}
	srv := newQueryServer(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates/sub?view_type=labels&sender=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp queryapi.AggregateResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal("labels", resp.ViewType, "view_type")
	assert.Len(resp.Rows, 2, "rows count")
}

func TestHandleTotalStats(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		Stats: &query.TotalStats{
			MessageCount:              1000,
			ActiveMessageCount:        700,
			SourceDeletedMessageCount: 300,
			TotalSize:                 5000000,
			AttachmentCount:           100,
			AttachmentSize:            1000000,
			LabelCount:                10,
			AccountCount:              2,
		},
	}
	srv := newQueryServer(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats/total", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp queryapi.TotalStatsResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal(int64(1000), resp.MessageCount, "message_count")
	assert.Equal(int64(700), resp.ActiveMessages, "active_messages")
	assert.Equal(int64(300), resp.SourceDeletedMessages, "source_deleted_messages")
	assert.Equal(int64(5000000), resp.TotalSize, "total_size")
}

func TestHandleTotalStatsSearchScope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		target          string
		wantSearchScope bool
		wantSourceIDs   []int64
		wantEchoScope   bool
	}{
		{
			name:            "search scope enabled",
			target:          "/api/v1/stats/total?search_query=meeting&search_scope=true&source_ids=8&source_ids=7&source_ids=8&sender_name=Alice&recipient_name=Bob&domain=example.com&label=Work&message_type=email&conversation_id=42&empty_targets=labels",
			wantSearchScope: true,
			wantSourceIDs:   []int64{7, 8},
			wantEchoScope:   true,
		},
		{
			name:   "search scope omitted",
			target: "/api/v1/stats/total?search_query=meeting",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			var gotOpts query.StatsOptions
			engine := &querytest.MockEngine{
				GetTotalStatsFunc: func(_ context.Context, opts query.StatsOptions) (*query.TotalStats, error) {
					gotOpts = opts
					return &query.TotalStats{}, nil
				},
			}
			srv := newQueryServer(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
			assert.Equal("meeting", gotOpts.SearchQuery, "search query")
			assert.Equal(tt.wantSearchScope, gotOpts.SearchScope, "search scope")
			assert.Equal(tt.wantSourceIDs, gotOpts.SourceIDs, "source IDs")
			if tt.wantSearchScope {
				require.NotNil(gotOpts.Filter)
				assert.Equal("Alice", gotOpts.Filter.SenderName)
				assert.Equal("Bob", gotOpts.Filter.RecipientName)
				assert.Equal("example.com", gotOpts.Filter.Domain)
				assert.Equal("Work", gotOpts.Filter.Label)
				assert.Equal("email", gotOpts.Filter.MessageType)
				require.NotNil(gotOpts.Filter.ConversationID)
				assert.Equal(int64(42), *gotOpts.Filter.ConversationID)
				assert.True(gotOpts.Filter.MatchesEmpty(query.ViewLabels))
			} else {
				assert.Nil(gotOpts.Filter)
			}

			var response map[string]any
			require.NoError(json.NewDecoder(w.Body).Decode(&response), "decode response")
			if tt.wantEchoScope {
				assert.Equal(true, response["applied_search_scope"], "search-scope echo")
				assert.Equal([]any{float64(7), float64(8)}, response["applied_source_ids"], "source IDs echo")
			} else {
				assert.NotContains(response, "applied_search_scope", "default response remains compatible")
				assert.NotContains(response, "applied_source_ids", "default response remains compatible")
			}
		})
	}
}

func TestHandleTotalStatsRejectsInvalidSearchQueryBeforeEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	called := false
	engine := &querytest.MockEngine{
		GetTotalStatsFunc: func(context.Context, query.StatsOptions) (*query.TotalStats, error) {
			called = true
			return &query.TotalStats{}, nil
		},
	}
	srv := newQueryServer(t, engine)
	w := apitest.DoRequest(t, srv.Router(), http.MethodGet, "/api/v1/stats/total?search_query="+url.QueryEscape("needle before:not-a-date"), nil, nil)

	require.Equal(http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
	var resp apiwire.ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal("invalid_query", resp.Error)
	assert.Contains(resp.Message, "before")
	assert.False(called, "invalid stats search must not reach engine")
}

// contextErrorTextEngine implements query.TextEngine with every method
// failing the same way a saturated DuckDB query slot does: a wrapped
// context error from acquireQuerySlot.
type contextErrorTextEngine struct {
	*querytest.MockEngine

	err error
}

func (e *contextErrorTextEngine) TextSnapshotRevision(context.Context, query.TextSnapshotScope) (string, error) {
	return "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationsSnapshot(context.Context, query.TextFilter) ([]query.ConversationRow, string, error) {
	return nil, "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationMessagesSnapshot(context.Context, int64, query.TextFilter) ([]query.MessageSummary, string, error) {
	return nil, "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversations(context.Context, query.TextFilter) ([]query.ConversationRow, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) TextAggregate(context.Context, query.TextViewType, query.TextAggregateOptions) ([]query.AggregateRow, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationMessages(context.Context, int64, query.TextFilter) ([]query.MessageSummary, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) TextSearch(context.Context, string, *int64, int, int) ([]query.MessageSummary, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) GetTextStats(context.Context, query.TextStatsOptions) (*query.TotalStats, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

type textEngineWithoutSnapshot struct {
	*querytest.MockEngine
}

func (*textEngineWithoutSnapshot) ListConversations(context.Context, query.TextFilter) ([]query.ConversationRow, error) {
	return []query.ConversationRow{}, nil
}

func (*textEngineWithoutSnapshot) TextAggregate(context.Context, query.TextViewType, query.TextAggregateOptions) ([]query.AggregateRow, error) {
	return nil, nil
}

func (*textEngineWithoutSnapshot) ListConversationMessages(context.Context, int64, query.TextFilter) ([]query.MessageSummary, error) {
	return []query.MessageSummary{}, nil
}

func (*textEngineWithoutSnapshot) TextSearch(context.Context, string, *int64, int, int) ([]query.MessageSummary, error) {
	return nil, nil
}

func (*textEngineWithoutSnapshot) GetTextStats(context.Context, query.TextStatsOptions) (*query.TotalStats, error) {
	return &query.TotalStats{}, nil
}

func TestTextRevisionMissingCapabilityReturnsServiceUnavailable(t *testing.T) {
	t.Parallel()
	engine := &textEngineWithoutSnapshot{MockEngine: &querytest.MockEngine{}}
	srv := newQueryServer(t, engine)
	for _, path := range []string{
		"/api/v1/text/conversations",
		"/api/v1/text/conversations/1/messages",
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
		var body apiwire.ErrorResponse
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		assert.Equal(t, "text_snapshot_unavailable", body.Error)
	}
}

func TestTextSearchDoesNotPublishConversationSnapshotRevision(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine := &textEngineWithoutSnapshot{MockEngine: &querytest.MockEngine{}}
	srv := newQueryServer(t, engine)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/text/search?q=hello", nil))

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body map[string]json.RawMessage
	require.NoError(json.NewDecoder(response.Body).Decode(&body))
	assert.NotContains(body, "cache_revision")
	assert.JSONEq(`[]`, string(body["messages"]))
}

// drillRecordingTextEngine records the drill each text query receives.
type drillRecordingTextEngine struct {
	textEngineWithoutSnapshot

	aggregate, stats query.TextDrill
}

func (e *drillRecordingTextEngine) TextAggregate(
	_ context.Context, _ query.TextViewType, opts query.TextAggregateOptions,
) ([]query.AggregateRow, error) {
	e.aggregate = opts.Drill
	return nil, nil
}

func (e *drillRecordingTextEngine) GetTextStats(
	_ context.Context, opts query.TextStatsOptions,
) (*query.TotalStats, error) {
	e.stats = opts.Drill
	return &query.TotalStats{}, nil
}

func TestTextEndpointsRejectInvalidTimePeriod(t *testing.T) {
	t.Parallel()
	srv := newQueryServer(t, &contextErrorTextEngine{MockEngine: &querytest.MockEngine{}, err: context.Canceled})
	for _, path := range []string{
		"/api/v1/text/conversations?time_period=2026-02-30",
		"/api/v1/text/aggregates?view_type=contacts&time_period=week",
		"/api/v1/text/stats?time_period=2026-13",
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusBadRequest, response.Code, path)
		var errResp apiwire.ErrorResponse
		require.NoError(t, json.NewDecoder(response.Body).Decode(&errResp))
		assert.Equal(t, "invalid_time_period", errResp.Error, path)
	}
}

func TestTextAggregatesAndStatsForwardDrill(t *testing.T) {
	t.Parallel()
	engine := &drillRecordingTextEngine{MockEngine: &querytest.MockEngine{}}
	srv := newQueryServer(t, engine)
	const drill = "contact_phone=%2B14155550001&contact_name=Ann&source_type=sms&label=Work&time_period=2026-01"
	for _, path := range []string{
		"/api/v1/text/aggregates?view_type=contacts&" + drill,
		"/api/v1/text/stats?" + drill,
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}
	want := query.TextDrill{
		ContactPhone: "+14155550001", ContactName: "Ann",
		SourceType: "sms", Label: "Work", TimePeriod: "2026-01",
	}
	assert.Equal(t, want, engine.aggregate, "aggregates")
	assert.Equal(t, want, engine.stats, "stats")
}

// TestTextEndpointsContextErrorReturns503 verifies that a context
// deadline/cancellation from the text engine (e.g. a request timing out
// while waiting for a DuckDB query slot) surfaces as a structured 503
// instead of a generic 500 on every text endpoint.
func TestTextEndpointsContextErrorReturns503(t *testing.T) {
	t.Parallel()
	paths := []struct {
		name string
		path string
	}{
		{name: "conversations", path: "/api/v1/text/conversations"},
		{name: "aggregates", path: "/api/v1/text/aggregates?view_type=contacts"},
		{name: "conversation messages", path: "/api/v1/text/conversations/1/messages"},
		{name: "search", path: "/api/v1/text/search?q=hello"},
		{name: "stats", path: "/api/v1/text/stats"},
	}
	cases := []struct {
		name    string
		err     error
		wantErr string
	}{
		{name: "deadline", err: context.DeadlineExceeded, wantErr: "query_timeout"},
		{name: "canceled", err: context.Canceled, wantErr: "query_canceled"},
	}
	for _, tc := range cases {
		for _, p := range paths {
			t.Run(tc.name+"/"+p.name, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				engine := &contextErrorTextEngine{MockEngine: &querytest.MockEngine{}, err: tc.err}
				srv := newQueryServer(t, engine)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, p.path, nil)
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)

				require.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
				var resp apiwire.ErrorResponse
				require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error")
				assert.Equal(tc.wantErr, resp.Error, "error code")
			})
		}
	}
}

// TestSubAggregatesAcceptsAggregateSort verifies the sub-aggregate endpoint
// honors aggregate sort values (count, name, attachment_size) instead of
// rejecting them via the message-filter parser's message-sort validation.
func TestSubAggregatesAcceptsAggregateSort(t *testing.T) {
	t.Parallel()
	for _, sortVal := range []string{"count", "name", "attachment_size", "size"} {
		t.Run(sortVal, func(t *testing.T) {
			require := require.New(t)
			engine := &querytest.MockEngine{}
			srv := newQueryServer(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/aggregates/sub?view_type=labels&sender=alice@example.com&sort="+sortVal, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		})
	}
}

func TestHandleAggregatesEchoesNormalizedSourceIDs(t *testing.T) {
	t.Parallel()
	srv := newQueryServer(t, &querytest.MockEngine{})
	w := apitest.DoRequest(t, srv.Router(), http.MethodGet, "/api/v1/aggregates?view_type=senders&source_id=99&source_ids=8,7&source_ids=8", nil, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
	assert.Equal(t, []any{float64(7), float64(8)}, response["applied_source_ids"])
}
