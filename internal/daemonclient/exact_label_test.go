package daemonclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

// A label merged from a view must reach the daemon as its exact label
// parameter. Query text alone would also select Workshop.
func TestMergedExactLabelReachesDaemon(t *testing.T) {
	calls := map[string]func(context.Context, *Engine, *search.Query) error{
		"search": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, err := e.Search(ctx, q, 10, 0)
			return err
		},
		"deep search": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, err := e.SearchDeep(ctx, q, query.MessageFilter{}, 10, 0)
			return err
		},
		"body search": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, err := e.SearchMessageBodies(ctx, q, 10, 0)
			return err
		},
		"fast search": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, err := e.SearchFast(ctx, q, query.MessageFilter{}, 10, 0)
			return err
		},
		"deletion targets": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, err := e.GetDeletionTargetsBySearch(ctx, q, query.MessageFilter{}, query.DeletionSearchDeep)
			return err
		},
		"bounded deletion targets": func(ctx context.Context, e *Engine, q *search.Query) error {
			_, _, err := e.GetDeletionTargetsBySearchBounded(ctx, q, query.MessageFilter{}, query.DeletionSearchDeep, 10)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			var sent atomic.Pointer[url.Values]
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					writeJSONResponse(t, w, map[string]any{"status": "ok", "api_schema_version": "3.19.0"})
					return
				}
				values := r.URL.Query()
				sent.Store(&values)
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			engine := NewEngineAdapter(newTestStore(server, ""))

			merged := query.MergeFilterIntoQuery(search.Parse("plan"), query.MessageFilter{Label: "Work"})
			require.Error(t, call(t.Context(), engine, merged), "the fake daemon answers 404")
			require.NotNil(t, sent.Load(), "no request reached the daemon")
			assert.Equal(t, "Work", sent.Load().Get("label"))

			sent.Store(nil)
			require.Error(t, call(t.Context(), engine, search.Parse("plan label:Work")), "the fake daemon answers 404")
			require.NotNil(t, sent.Load(), "no request reached the daemon")
			assert.Empty(t, sent.Load().Get("label"), "a typed label stays a substring search")

			sent.Store(nil)
			two := query.MergeFilterIntoQuery(merged, query.MessageFilter{Label: "Home"})
			require.ErrorContains(t, call(t.Context(), engine, two), "one exact label")
			assert.Nil(t, sent.Load(), "a query the daemon cannot represent must not be sent")
		})
	}
}
