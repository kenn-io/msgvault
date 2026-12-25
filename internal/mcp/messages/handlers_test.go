package messages

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// Response types for runTool generic calls.
type statsResponse struct {
	Stats        query.TotalStats    `json:"stats"`
	Accounts     []query.AccountInfo `json:"accounts"`
	VectorSearch *vector.StatsView   `json:"vector_search"`
}

type dataResponse[T any] struct {
	Data []T `json:"data"`
}

func withBodySearchContext(
	message query.MessageSummary,
	snippets []string,
	truncated bool,
) query.MessageSummary {
	message.BodyContextSnippets = snippets
	message.BodyContextSnippetsTruncated = truncated
	return message
}

type paginatedListMessages struct {
	Data     []query.MessageSummary `json:"data"`
	Total    int64                  `json:"total"`
	Returned int                    `json:"returned"`
	Offset   int                    `json:"offset"`
	HasMore  bool                   `json:"has_more"`
}

type listAccountsTrackingEngine struct {
	*querytest.MockEngine

	listAccountsCalled bool
}

func (e *listAccountsTrackingEngine) ListAccounts(ctx context.Context) ([]query.AccountInfo, error) {
	e.listAccountsCalled = true
	return e.MockEngine.ListAccounts(ctx)
}

func TestSearchMetadata(t *testing.T) {
	eng := &querytest.MockEngine{
		SearchFastResults: []query.MessageSummary{
			mcptest.NewMessageSummary(1).WithSubject("Hello").WithFromEmail("alice@example.com").WithSourceConversationID("thread-abc").WithConversationID(99).Build(),
		},
	}
	h := newTestHandlers(eng)

	t.Run("valid query", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata, map[string]any{"query": "from:alice"})
		require.Len(resp.Data, 1, "data")
		assert.Equal("Hello", resp.Data[0].Subject, "subject")
		assert.Equal("thread-abc", resp.Data[0].SourceConversationID, "SourceConversationID")
		assert.Equal(int64(99), resp.Data[0].ConversationID, "conversation_id")
		assert.Equal(int64(1), resp.Total, "total")
	})

	t.Run("missing query", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "search_metadata", h.SearchMetadata, map[string]any{})
	})

	t.Run("delegated pagination", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			rows     int
			total    int64
			returned int
			hasMore  bool
		}{
			{"unknown extra", 3, -1, 2, true},
			{"unknown exact", 2, -1, 2, false},
			{"unknown short", 1, -1, 1, false},
			{"unknown empty", 0, -1, 0, false},
			{"known extra", 3, 10, 2, true},
			{"known last", 1, 5, 1, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				checks := assert.New(t)
				eng := &querytest.MockEngine{
					SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, limit, offset int) (*query.SearchFastResult, error) {
						checks.Equal(3, limit)
						checks.Equal(4, offset)
						return &query.SearchFastResult{
							Messages: make([]query.MessageSummary, tc.rows), TotalCount: tc.total, IndexState: "building",
						}, nil
					},
				}
				h := newTestHandlers(eng)
				h.DelegatedOnly = true
				resp := mcptest.RunTool[SearchMetadataResponse](t, "search_metadata", h.SearchMetadata, map[string]any{
					"query": "from:alice", "limit": float64(2), "offset": float64(4),
				})
				checks.Len(resp.Data, tc.returned)
				checks.NotNil(resp.Data)
				checks.Equal(tc.returned, resp.Returned)
				checks.Equal(tc.total, resp.Total)
				checks.Equal(4, resp.Offset)
				checks.Equal(tc.hasMore, resp.HasMore)
				checks.Equal("building", resp.IndexState)
			})
		}
	})

	for _, tc := range []struct {
		name  string
		query string
	}{
		{name: "list alias", query: "list:alerts.example.test"},
		{name: "list id alias", query: "list-id:alerts.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var got *search.Query
			eng := &querytest.MockEngine{
				SearchFastWithStatsFunc: func(_ context.Context, q *search.Query, _ string, _ query.MessageFilter, group query.ViewType, _, _ int) (*query.SearchFastResult, error) {
					assert.Equal(query.ViewNoStats, group)
					got = q
					return &query.SearchFastResult{Messages: []query.MessageSummary{mcptest.NewMessageSummary(1).Build()}, TotalCount: 1}, nil
				},
			}

			resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", newTestHandlers(eng).SearchMetadata, map[string]any{"query": tc.query})
			require.Len(resp.Data, 1, "search_metadata result")
			require.NotNil(got, "search_metadata must call local metadata search")
			assert.Equal([]string{"alerts.example.test"}, got.ListIDs, "forwarded List-Id filter")
			assert.Empty(got.UnsupportedOperators, "List-Id aliases must not be rejected")
		})
	}

	t.Run("parenthesized list syntax rejected", func(t *testing.T) {
		r := mcptest.RunToolExpectError(t, "search_metadata", h.SearchMetadata,
			map[string]any{"query": "list:(alerts.example.test)"})
		assert.Contains(t, mcptest.ResultText(t, r), "parenthesized values are not supported")
	})
}

type recordingVisualSearcher struct{ request searchapi.VisualSearchRequest }

func (s *recordingVisualSearcher) SearchVisualAttachments(
	_ context.Context,
	request searchapi.VisualSearchRequest,
) (*visual.SearchResponse, error) {
	s.request = request
	return &visual.SearchResponse{Results: []visual.AttachmentSearchResult{}}, nil
}

func TestSearchVisualAttachmentsPreservesSharedPersonScope(t *testing.T) {
	searcher := &recordingVisualSearcher{}
	h := &Handlers{VisualSearcher: searcher}
	mcptest.RunTool[visual.SearchResponse](t, ToolSearchVisualAttachments, h.SearchVisualAttachments, map[string]any{
		"text": "inspection diagram", "person_id": float64(40),
		"directions": []any{"to_person", "group"},
	})
	assert.Equal(t, int64(40), searcher.request.PersonID)
	assert.Equal(t, []personscope.Direction{personscope.ToPerson, personscope.Group}, searcher.request.Directions)
}

func TestSearchPersonFilesPreservesScopeAndProvenance(t *testing.T) {
	assertions := assert.New(t)
	searcher := &mcptest.RecordingPersonFileSearcher{}
	h := &Handlers{PersonFileSearcher: searcher}
	response := mcptest.RunTool[generated.PersonFileSearchHTTPResponse](t, ToolSearchPersonFiles,
		h.SearchPersonFiles, map[string]any{
			"person_id": float64(40), "directions": []any{"from_person", "group"},
			"after": "2026-08-01", "before": "2026-08-20", "filename": "inspection",
			"mime_families": []any{"image", "pdf"}, "limit": float64(25), "cursor": "opaque",
		})

	assertions.Equal(int64(40), searcher.Request.PersonID)
	assertions.Equal([]personscope.Direction{personscope.FromPerson, personscope.Group}, searcher.Request.Directions)
	assertions.Equal("2026-08-01", searcher.Request.After.Format("2006-01-02"))
	assertions.Equal("2026-08-20", searcher.Request.Before.Format("2006-01-02"))
	assertions.Equal("inspection", searcher.Request.Filename)
	assertions.Equal([]query.FileMIMEFamily{query.FileMIMEImage, query.FileMIMEPDF}, searcher.Request.MIMEFamilies)
	assertions.Equal(25, searcher.Request.Limit)
	assertions.Equal("opaque", searcher.Request.Cursor)
	require.Len(t, response.Files, 1)
	assertions.Equal(int64(18), response.Files[0].MessageID)
	assertions.Equal([]generated.PersonFileProvenanceRoles{generated.From}, response.Files[0].PersonProvenance.Roles)
}

func TestSearchPersonFilesRejectsInvalidScopeBeforeDispatch(t *testing.T) {
	searcher := &mcptest.RecordingPersonFileSearcher{}
	h := &Handlers{PersonFileSearcher: searcher}
	result := mcptest.RunToolExpectError(t, ToolSearchPersonFiles, h.SearchPersonFiles, map[string]any{
		"person_id": float64(40), "directions": []any{"sideways"},
	})
	assert.Contains(t, mcptest.ResultText(t, result), "unknown person file direction")
	assert.Zero(t, searcher.Request.PersonID)
}

func TestSearchPersonFilesPreservesOmittedDirectionDefault(t *testing.T) {
	searcher := &mcptest.RecordingPersonFileSearcher{}
	h := &Handlers{PersonFileSearcher: searcher}
	mcptest.RunTool[generated.PersonFileSearchHTTPResponse](t, ToolSearchPersonFiles,
		h.SearchPersonFiles, map[string]any{"person_id": float64(40)})

	assert.Nil(t, searcher.Request.Directions,
		"an omitted direction must let the metadata route include unclassified roster rows")
}

func TestSearchRejectsInvalidQueryBeforeDispatch(t *testing.T) {
	queries := []struct {
		name string
		text string
		want []string
	}{
		{name: "invalid typed value", text: "needle before:not-a-date", want: []string{"invalid value", "before:"}},
	}
	paths := []string{"metadata", "local hybrid", "daemon hybrid"}
	for _, queryCase := range queries {
		for _, path := range paths {
			t.Run(queryCase.name+"/"+path, func(t *testing.T) {
				assert := assert.New(t)
				var backendCalled bool
				engine := &listAccountsTrackingEngine{MockEngine: &querytest.MockEngine{
					Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com"}},
					SearchFastWithStatsFunc: func(context.Context, *search.Query, string, query.MessageFilter, query.ViewType, int, int) (*query.SearchFastResult, error) {
						backendCalled = true
						return &query.SearchFastResult{}, nil
					},
				}}
				h := &Handlers{Engine: engine}
				toolName := "search_message_bodies"
				handler := h.SearchMessageBodies
				var localBackend *mcptest.FakeBackend
				args := map[string]any{
					"query":   queryCase.text,
					"account": "alice@example.com",
				}
				switch path {
				case "local hybrid":
					localBackend = &mcptest.FakeBackend{}
					h = newHybridHandlersForErrorTest(localBackend)
					h.Engine = engine
					args["mode"] = SearchModeHybrid
					toolName = "semantic_search_messages"
					handler = h.SemanticSearchMessages
				case "daemon hybrid":
					h.HybridSearcher = mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
						backendCalled = true
						return nil, errors.New("unexpected daemon hybrid search")
					})
					args["mode"] = SearchModeHybrid
					toolName = "semantic_search_messages"
					handler = h.SemanticSearchMessages
				}

				result := mcptest.RunToolExpectError(t, toolName, handler, args)
				text := mcptest.ResultText(t, result)
				for _, want := range queryCase.want {
					assert.Contains(text, want)
				}
				assert.False(engine.listAccountsCalled, "invalid query must not resolve account filters")
				assert.False(backendCalled, "invalid query must not reach metadata or daemon search")
				if localBackend != nil {
					assert.Zero(localBackend.ActiveCalls, "invalid query must not resolve a vector generation")
					assert.Zero(localBackend.FusedCalls, "invalid query must not run local hybrid search")
				}
			})
		}
	}
}

// TestSearchMetadata_MetadataOnly verifies that search_metadata uses only the
// fast metadata path and never calls the FTS body search engine.
func TestSearchMetadata_MetadataOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	eng := &querytest.MockEngine{
		SearchFastResults: []query.MessageSummary{
			mcptest.NewMessageSummary(3).WithSubject("Fast only").Build(),
		},
		// SearchResults would be returned by FTS body search — we set it to
		// confirm search_metadata never touches it.
		SearchResults: []query.MessageSummary{
			mcptest.NewMessageSummary(2).WithSubject("Body match").WithFromEmail("bob@example.com").Build(),
		},
	}
	h := newTestHandlers(eng)

	resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata, map[string]any{"query": "important meeting notes"})
	require.Len(resp.Data, 1, "metadata-only results")
	// Must return the fast result (ID 3), not the FTS result (ID 2).
	assert.Equal(int64(3), resp.Data[0].ID, "metadata result ID")
}

func TestSearchMetadata_NonPositiveLimitUsesDefault(t *testing.T) {
	for _, tt := range []struct {
		name  string
		limit float64
	}{
		{name: "zero", limit: 0},
		{name: "negative", limit: -5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			eng := &querytest.MockEngine{
				SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string, _ query.MessageFilter, group query.ViewType, gotLimit, offset int) (*query.SearchFastResult, error) {
					assert.Equal(query.ViewNoStats, group)
					assert.Equal(DefaultSearchLimit+1, gotLimit, "limit")
					assert.Equal(0, offset, "offset")
					return &query.SearchFastResult{Messages: []query.MessageSummary{mcptest.NewMessageSummary(1).WithSubject("Hello").Build()}, TotalCount: 1}, nil
				},
			}
			h := newTestHandlers(eng)

			resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata, map[string]any{
				"query": "hello",
				"limit": tt.limit,
			})
			assert.Equal(1, resp.Returned, "returned")
			assert.Equal(int64(1), resp.Total, "total")
		})
	}
}

func TestSearchMessagesCompatibilityDispatchesMetadata(t *testing.T) {
	eng := &querytest.MockEngine{
		SearchFastResults: []query.MessageSummary{
			mcptest.NewMessageSummary(3).WithSubject("legacy metadata result").Build(),
		},
	}
	h := newTestHandlers(eng)

	resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_messages", h.SearchMessages, map[string]any{"query": "meeting"})
	require.Len(t, resp.Data, 1)
	assert.Equal(t, int64(3), resp.Data[0].ID)
	assert.Equal(t, int64(1), resp.Total)
}

func TestSearchMessagesCompatibilityDispatchesSemanticMode(t *testing.T) {
	called := false
	h := &Handlers{
		Engine: &querytest.MockEngine{},
		HybridSearcher: mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
			called = true
			assert.Equal(t, SearchModeHybrid, req.Mode)
			return &searchapi.HybridSearchResult{Generation: searchapi.HybridGeneration{State: "active"}}, nil
		}),
	}

	resp := mcptest.RunTool[SearchMessageBodiesResponse](t, "search_messages", h.SearchMessages, map[string]any{
		"query": "semantic terms",
		"mode":  SearchModeHybrid,
	})

	assert.True(t, called)
	assert.Equal(t, SearchModeHybrid, resp.Mode)
}

func TestSearchMessageBodies(t *testing.T) {
	var genericCalled bool
	eng := &querytest.MockEngine{
		SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			genericCalled = true
			return []query.MessageSummary{
				mcptest.NewMessageSummary(99).WithSubject("Generic false positive").Build(),
			}, nil
		},
		SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			return []query.MessageSummary{
				withBodySearchContext(
					mcptest.NewMessageSummary(2).WithSubject("Body match").WithFromEmail("bob@example.com").Build(),
					[]string{"The resistor value should be 5.1k ohms."}, false,
				),
			}, nil
		},
		Messages: map[int64]*query.MessageDetail{
			2: mcptest.NewMessageDetail(2).WithBodyText("The resistor value should be 5.1k ohms.").BuildPtr(),
		},
	}
	h := newTestHandlers(eng)

	t.Run("returns FTS results with matches", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies, map[string]any{"query": "5.1k ohms"})
		require.Len(resp.Data, 1, "data")
		assert.Equal(int64(2), resp.Data[0].ID)
		require.NotEmpty(resp.Data[0].Matches, "matches")
		assert.Contains(resp.Data[0].Matches[0].Snippet, "5.1k")
		assert.Equal(int64(totalCountUnknown), resp.Total, "total=-1 for FTS")
		assert.False(genericCalled, "generic Search must not handle search_message_bodies")
	})

	t.Run("sets matches_truncated when excerpts exceed cap", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		snippets := make([]string, 7)
		for i := range snippets {
			snippets[i] = "needle context " + strings.Repeat("x", i)
		}
		eng := &querytest.MockEngine{
			SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{withBodySearchContext(
					mcptest.NewMessageSummary(3).WithSubject("Many hits").Build(),
					snippets, false,
				)}, nil
			},
		}
		h := newTestHandlers(eng)
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies, map[string]any{"query": "needle"})
		require.Len(resp.Data, 1)
		assert.Len(resp.Data[0].Matches, maxContextSnippets)
		assert.True(resp.Data[0].MatchesTruncated)
	})

	t.Run("requires free-text term", func(t *testing.T) {
		r := mcptest.RunToolExpectError(t, "search_message_bodies", h.SearchMessageBodies, map[string]any{"query": "from:alice"})
		txt := mcptest.ResultText(t, r)
		assert := assert.New(t)
		assert.Contains(txt, "free-text term")
		assert.Contains(txt, "metadata filters")
	})

	t.Run("rejects invalid typed operator values", func(t *testing.T) {
		tests := []struct {
			name  string
			query string
			op    string
		}{
			{name: "bad date", query: "needle before:not-a-date", op: "before:"},
			{name: "bad size", query: "needle larger:5X", op: "larger:"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert := assert.New(t)
				var searchRan bool
				invalid := &listAccountsTrackingEngine{
					MockEngine: &querytest.MockEngine{
						Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com"}},
						SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
							searchRan = true
							return nil, nil
						},
					},
				}
				r := mcptest.RunToolExpectError(t, "search_message_bodies",
					newTestHandlers(invalid).SearchMessageBodies,
					map[string]any{"query": tc.query, "account": "alice@example.com"})
				txt := mcptest.ResultText(t, r)
				assert.Contains(txt, "invalid value")
				assert.Contains(txt, tc.op)
				assert.False(invalid.listAccountsCalled, "invalid query must not resolve account filters")
				assert.False(searchRan, "invalid query must not reach body search")
			})
		}
	})

	t.Run("missing query", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "search_message_bodies", h.SearchMessageBodies, map[string]any{})
	})

	t.Run("fails when a hit cannot provide body context", func(t *testing.T) {
		broken := &querytest.MockEngine{
			SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{{ID: 77, Subject: "stale hit"}}, nil
			},
			GetMessageFunc: func(context.Context, int64) (*query.MessageDetail, error) {
				return nil, errors.New("body unavailable")
			},
		}
		brokenHandlers := newTestHandlers(broken)
		r := mcptest.RunToolExpectError(t, "search_message_bodies", brokenHandlers.SearchMessageBodies,
			map[string]any{"query": "needle"})
		assert.Contains(t, mcptest.ResultText(t, r), "body context")
	})

	t.Run("forwards bounded fallback context from the search backend", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		body := strings.Repeat("fallback context ", 30)
		fallback := &querytest.MockEngine{
			SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{withBodySearchContext(
					query.MessageSummary{ID: 78, Subject: "bounded backend fallback"},
					[]string{body[:searchContextChars]}, true,
				)}, nil
			},
			GetMessageFunc: func(context.Context, int64) (*query.MessageDetail, error) {
				return nil, errors.New("GetMessage must not be called for backend-provided snippets")
			},
		}
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
			newTestHandlers(fallback).SearchMessageBodies, map[string]any{"query": "mismatchneedle"})
		require.Len(resp.Data, 1, "fallback hit")
		require.Len(resp.Data[0].Matches, 1, "fallback context")
		assert.Equal(body[:searchContextChars], resp.Data[0].Matches[0].Snippet)
		assert.Nil(resp.Data[0].Matches[0].CharOffset, "location is unavailable without body hydration")
		assert.Nil(resp.Data[0].Matches[0].Line, "location is unavailable without body hydration")
		assert.True(resp.Data[0].MatchesTruncated)
	})

	t.Run("keeps dense-match context windows bounded and UTF-8 safe", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		body := strings.Repeat("é a ", 200)
		dense := &querytest.MockEngine{
			SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{withBodySearchContext(
					query.MessageSummary{ID: 80, Subject: "dense matches"},
					[]string{bodyByteSlice(body, 0, searchContextChars)}, true,
				)}, nil
			},
		}
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
			newTestHandlers(dense).SearchMessageBodies, map[string]any{"query": "a"})
		require.Len(resp.Data, 1, "dense-match hit")
		require.NotEmpty(resp.Data[0].Matches, "dense-match context")
		for _, m := range resp.Data[0].Matches {
			assert.LessOrEqual(len(m.Snippet), searchContextChars, "bounded handler context")
			assert.True(utf8.ValidString(m.Snippet), "handler context must be valid UTF-8")
		}
	})

	t.Run("fails when the search backend returns no context", func(t *testing.T) {
		empty := &querytest.MockEngine{
			SearchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{{ID: 79, Subject: "missing context"}}, nil
			},
		}
		r := mcptest.RunToolExpectError(t, "search_message_bodies",
			newTestHandlers(empty).SearchMessageBodies, map[string]any{"query": "needle"})
		assert.Contains(t, mcptest.ResultText(t, r), "returned no context")
	})

	t.Run("fails closed when capability is unavailable", func(t *testing.T) {
		withoutCapability := struct{ query.Engine }{Engine: &querytest.MockEngine{}}
		unsupportedHandlers := newTestHandlers(withoutCapability)
		r := mcptest.RunToolExpectError(t, "search_message_bodies", unsupportedHandlers.SearchMessageBodies,
			map[string]any{"query": "needle"})
		assert.Contains(t, mcptest.ResultText(t, r), "does not support exact body-only search")
	})
}

func TestSearchTools_RealEngineScopeIsolation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-scope-message").
		WithSubject("metadataonlyterm subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: "bodyonlyterm appears in the body", Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	engine := query.NewSQLiteEngine(f.Store.DB())
	if f.Store.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
	}
	h := newTestHandlers(engine)

	metadata := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata,
		map[string]any{"query": "bodyonlyterm"})
	assert.Empty(metadata.Data, "body-only term must not cross into metadata search")
	assert.Equal(int64(0), metadata.Total, "metadata count")

	bodyMetadata := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies,
		map[string]any{"query": "metadataonlyterm"})
	assert.Empty(bodyMetadata.Data, "metadata-only term must not cross into body search")

	body := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies,
		map[string]any{"query": "bodyonlyterm"})
	require.Len(body.Data, 1, "body hit")
	assert.Equal(messageID, body.Data[0].ID, "body hit ID")
	require.NotEmpty(body.Data[0].Matches, "every hit has body context")
	assert.Contains(body.Data[0].Matches[0].Snippet, "bodyonlyterm")
}

func TestSearchMessageBodies_RealEngineFTSNormalizedContext(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		body        string
		wantContext string
		reject      string
		sqliteOnly  bool
	}{
		{
			name:        "punctuation becomes token boundary",
			query:       "foo-bar",
			body:        "alpha foo bar omega",
			wantContext: "foo bar",
		},
		{
			name:        "diacritics fold like unicode61",
			query:       "cafe",
			body:        "café notes",
			wantContext: "café",
			sqliteOnly:  true,
		},
		{
			name:        "decomposed diacritic continues token",
			query:       "cafeteria",
			body:        "cafe\u0301teria notes",
			wantContext: "cafe\u0301teria",
			sqliteOnly:  true,
		},
		{
			name:        "full case fold matches Greek final sigma",
			query:       "σ",
			body:        "ς notes",
			wantContext: "ς",
			sqliteOnly:  true,
		},
		{
			name:        "ASCII case is folded by both backends",
			query:       "resume",
			body:        "RESUME notes",
			wantContext: "RESUME",
		},
		{
			name:        "spacing mark is a token separator",
			query:       "b",
			body:        "a\u0903b notes",
			wantContext: "b notes",
			sqliteOnly:  true,
		},
		{
			name:        "one-character token prefix ignores interior character",
			query:       "a",
			body:        "beta " + strings.Repeat("xxxxx ", 80) + "alpha marker",
			wantContext: "alpha marker",
			reject:      "beta",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			if tc.sqliteOnly && f.Store.IsPostgreSQL() {
				t.Skip("unicode61 remove_diacritics regression is SQLite-specific")
			}
			messageID := f.NewMessage().
				WithSourceMessageID("mcp-normalized-context").
				WithSubject("ordinary subject").
				WithSnippet("ordinary preview").
				Create(t, f.Store)
			require.NoError(f.Store.UpsertMessageBody(messageID,
				sql.NullString{String: tc.body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
			_, err := f.Store.BackfillFTS(nil)
			require.NoError(err, "BackfillFTS")

			engine := query.NewSQLiteEngine(f.Store.DB())
			if f.Store.IsPostgreSQL() {
				engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
			}
			h := newTestHandlers(engine)
			resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies,
				map[string]any{"query": tc.query})

			require.Len(resp.Data, 1, "body hit")
			assert.Equal(messageID, resp.Data[0].ID, "body hit ID")
			require.Len(resp.Data[0].Matches, 1, "FTS hit context windows")
			assert.Contains(resp.Data[0].Matches[0].Snippet, tc.wantContext)
			if tc.reject != "" {
				assert.NotContains(resp.Data[0].Matches[0].Snippet, tc.reject,
					"context must start from an FTS token-prefix match")
			}
		})
	}
}

func TestSearchMessageBodies_ContextIgnoresFullFoldExpansionLookalikes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	fullFoldLookalike := "Straße " + strings.Repeat("padding ", 60)
	body := strings.Repeat(fullFoldLookalike, bodycontext.MaxSnippets) + "strasse marker"
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-full-fold-context").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(engine).SearchMessageBodies, map[string]any{"query": "strasse"})
	require.Len(resp.Data, 1, "body hit")
	assert.Equal(messageID, resp.Data[0].ID, "body hit ID")
	require.NotEmpty(resp.Data[0].Matches, "FTS hit context windows")
	assert.Condition(func() bool {
		for _, m := range resp.Data[0].Matches {
			if strings.Contains(m.Snippet, "strasse marker") {
				return true
			}
		}
		return false
	}, "context snippets must include the true backend FTS hit")
}

func TestSearchMessageBodies_SQLiteContextPreservesUnicode61Diacritics(t *testing.T) {
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite unicode61 remove_diacritics=1 compatibility semantics")
	}

	tests := []struct {
		name      string
		lookalike string
		query     string
	}{
		{name: "precomposed multiple Latin marks", lookalike: "ộ", query: "o"},
		{name: "precomposed non-Latin mark", lookalike: "ά", query: "α"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			lookalike := tc.lookalike + " " + strings.Repeat("padding ", 60)
			marker := tc.query + " marker"
			body := strings.Repeat(lookalike, bodycontext.MaxSnippets) + marker
			messageID := f.NewMessage().
				WithSourceMessageID("mcp-sqlite-diacritic-"+tc.name).
				WithSubject("ordinary subject").
				WithSnippet("ordinary preview").
				Create(t, f.Store)
			require.NoError(f.Store.UpsertMessageBody(messageID,
				sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
			_, err := f.Store.BackfillFTS(nil)
			require.NoError(err, "BackfillFTS")

			engine := query.NewEngine(f.Store.DB(), false)
			resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
				newTestHandlers(engine).SearchMessageBodies, map[string]any{"query": tc.query})
			require.Len(resp.Data, 1, "body hit")
			assert.Equal(messageID, resp.Data[0].ID, "body hit ID")
			require.NotEmpty(resp.Data[0].Matches, "FTS hit context windows")
			assert.Condition(func() bool {
				for _, m := range resp.Data[0].Matches {
					if strings.Contains(m.Snippet, marker) {
						return true
					}
				}
				return false
			}, "context snippets must ignore lookalikes preserved by unicode61")
		})
	}
}

func TestSearchMessageBodies_PhraseContextSurvivesSnippetCap(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	gap := strings.Repeat("é ", searchContextChars)
	body := strings.Repeat("alpha "+gap, bodycontext.MaxSnippets+1) + "alpha beta marker"
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-phrase-context").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(engine).SearchMessageBodies, map[string]any{"query": `"alpha beta"`})
	require.Len(resp.Data, 1, "phrase hit")
	assert.Equal(messageID, resp.Data[0].ID, "phrase hit ID")
	var foundPhrase bool
	for _, m := range resp.Data[0].Matches {
		foundPhrase = foundPhrase || strings.Contains(m.Snippet, "alpha beta")
		assert.LessOrEqual(len(m.Snippet), searchContextChars, "bounded phrase context")
		assert.True(utf8.ValidString(m.Snippet), "phrase context must be valid UTF-8")
	}
	assert.True(foundPhrase, "context snippets must include the matched phrase")
}

func TestSearchMessageBodies_WidePhrasePreservesMatchedEndpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	body := "prefix alpha" + strings.Repeat(" ", 400) + "beta marker tail"
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-wide-phrase-context").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	response := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())).SearchMessageBodies,
		map[string]any{"query": `"alpha beta"`})
	require.Len(response.Data, 1, "wide phrase hit")
	require.NotEmpty(response.Data[0].Matches, "wide phrase endpoint contexts")
	assert.True(response.Data[0].MatchesTruncated,
		"a phrase wider than one snippet must advertise omitted context")
	assert.Condition(func() bool {
		for _, m := range response.Data[0].Matches {
			if strings.Contains(m.Snippet, "alpha") || strings.Contains(m.Snippet, "beta") {
				return true
			}
		}
		return false
	}, "context must contain an endpoint from the actual indexed phrase")
}

func TestSearchMessageBodies_HonorsBackendCancellation(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	engine := &querytest.MockEngine{
		SearchMessageBodiesFunc: func(ctx context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
			return nil, ctx.Err()
		},
	}
	h := newTestHandlers(engine)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := contract.Request{Arguments: map[string]any{"query": "needle"}}

	result, err := h.SearchMessageBodies(ctx, req)
	must.Error(err, "canceled backend search must remain private")
	checks.Nil(result)
	must.ErrorIs(err, context.Canceled)
	var privateErr *contract.InternalError
	must.ErrorAs(err, &privateErr)
	checks.Equal("search message bodies", privateErr.Operation)
}

func TestSearchMessageBodies_LongBodyOutsideContextBudgetIsExplicitlyTruncated(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite indexes bodies beyond PostgreSQL's bounded tsvector input")
	}
	// Cross the 1 MiB scan budget without indexing a page of filler words.
	body := "hay" + strings.Repeat(" ", 1<<20) + "needle marker"
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-context-scan-budget").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	response := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(query.NewEngine(f.Store.DB(), false)).SearchMessageBodies,
		map[string]any{"query": "needle"})
	require.Len(response.Data, 1, "body hit")
	assert.True(response.Data[0].MatchesTruncated,
		"a bounded native fragment from a long body must advertise omitted context")
	assert.Empty(response.Data[0].Matches,
		"a late match outside the request scan budget must not produce an unrelated fallback")
}

func TestSearchMessageBodies_SQLiteOversizedLexemeDoesNotEscapeContextBudget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite FTS5 oversized-token regression")
	}
	// Span two 4 KiB chunks but stay below the request budget so the
	// highlighter actually sees the word split at the chunk edges.
	body := strings.Repeat("a", 8<<10)
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-context-oversized-lexeme").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	response := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(query.NewEngine(f.Store.DB(), false)).SearchMessageBodies,
		map[string]any{"query": "a"})
	require.Len(response.Data, 1, "body hit")
	assert.True(response.Data[0].MatchesTruncated)
	assert.Empty(response.Data[0].Matches,
		"a token cut by every bounded chunk must be omitted, not materialized whole")
}

func TestSearchMessageBodies_DenseNativeMarkersStayBounded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	// Exceed the native 64-word fragment in both chunks.
	dense := strings.Repeat("a ", 65)
	body := dense + strings.Repeat(" ", 4<<10) + dense + "marker"
	messageID := f.NewMessage().
		WithSourceMessageID("mcp-context-dense-native-markers").
		WithSubject("ordinary subject").
		WithSnippet("ordinary preview").
		Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	response := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies",
		newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())).SearchMessageBodies,
		map[string]any{"query": "a"})
	require.Len(response.Data, 1, "dense body hit")
	require.NotEmpty(response.Data[0].Matches, "dense body context")
	assert.LessOrEqual(len(response.Data[0].Matches), bodycontext.MaxSnippets)
	assert.True(response.Data[0].MatchesTruncated)
	for _, m := range response.Data[0].Matches {
		assert.LessOrEqual(len(m.Snippet), searchContextChars)
		assert.True(utf8.ValidString(m.Snippet))
	}
}

func TestSearchMessageBodies_HybridModeNotConfigured(t *testing.T) {
	// Handlers constructed without a hybridEngine must reject
	// mode=hybrid (and mode=vector) with a vector_not_enabled error.
	h := newTestHandlers(&querytest.MockEngine{})

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "meeting notes",
		"mode":  SearchModeHybrid,
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "vector_not_enabled", "expected 'vector_not_enabled' error, got: %s")
}

// TestSemanticSearchMessages_DefaultsToHybrid guards the roborev fix: a
// semantic_search_messages call with no mode must default to hybrid (not
// keyword) and therefore return vector_not_enabled when vector search is
// unavailable, rather than silently falling back to keyword results.
func TestSemanticSearchMessages_DefaultsToHybrid(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "meeting notes",
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "vector_not_enabled",
		"no-mode semantic search must default to hybrid and require vector, got: %s", txt)
}

// TestSearchMessageBodies_RejectsVectorHybridMode guards that the keyword-only
// tool refuses vector/hybrid modes and points callers at semantic_search_messages.
func TestSearchMessageBodies_RejectsVectorHybridMode(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})

	for _, mode := range []string{SearchModeVector, SearchModeHybrid} {
		r := mcptest.RunToolExpectError(t, "search_message_bodies", h.SearchMessageBodies, map[string]any{
			"query": "notes",
			"mode":  mode,
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "keyword-only", "mode=%s should be rejected as keyword-only, got: %s", mode, txt)
		assert.Contains(t, txt, "semantic_search_messages", "rejection should point to semantic tool, got: %s", txt)
	}
}

func TestSearchMessageBodies_HybridUsesDaemonSearcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var gotReq searchapi.HybridSearchRequest
		rrf := 0.42
		engine := &querytest.MockEngine{
			Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com"}},
			GetMessageSummariesByIDsFunc: func(_ context.Context, ids []int64) ([]query.MessageSummary, error) {
				assert.Equal([]int64{102}, ids, "hydrated ids")
				return []query.MessageSummary{
					mcptest.NewMessageSummary(102).WithSubject("Second").Build(),
				}, nil
			},
		}
		h := &Handlers{
			Engine: engine,
			HybridSearcher: mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
				gotReq = req
				return &searchapi.HybridSearchResult{
					Hits: []searchapi.HybridSearchHit{
						{
							ID: 102, RRFScore: &rrf, SubjectBoosted: true,
							Matches: []searchapi.HybridSearchMatch{{Snippet: "quarterly plan", Score: 0.88}},
						},
					},
					HasMore:       true,
					PoolSaturated: true,
					Accelerator:   "vec1_ivf_opq",
					TookMS:        12,
					Timings: searchapi.HybridSearchTimings{
						QueryEmbeddingMS: 2,
						RetrievalMS:      7,
						HydrationMS:      3,
					},
					Generation: searchapi.HybridGeneration{
						ID:          7,
						Model:       "fake",
						Dimension:   4,
						Fingerprint: "fake:4",
						State:       "active",
					},
				}, nil
			}),
		}

		resp := mcptest.RunTool[SearchMessageBodiesResponse](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
			"query":     "quarterly plan",
			"mode":      SearchModeHybrid,
			"account":   "alice@example.com",
			"limit":     float64(1),
			"offset":    float64(1),
			"explain":   true,
			"min_score": float64(0.75),
		})

		assert.Equal("quarterly plan", gotReq.Query, "query")
		assert.Equal(SearchModeHybrid, gotReq.Mode, "mode")
		assert.Equal("alice@example.com", gotReq.Account, "account")
		assert.Equal(1, gotReq.Limit, "page limit")
		assert.Equal(1, gotReq.Offset, "page offset")
		assert.True(gotReq.IncludeMatches, "include matches")
		assert.InDelta(0.75, gotReq.MinScore, 0.001, "min score")
		assert.Equal(SearchModeHybrid, resp.Mode, "response mode")
		assert.Equal("vec1_ivf_opq", resp.Accelerator)
		assert.True(resp.HasMore, "has_more")
		require.Len(resp.Data, 1, "data")
		assert.Equal(int64(102), resp.Data[0].ID, "message id")
		require.NotNil(resp.Data[0].Score, "score")
		assert.Equal(&rrf, resp.Data[0].Score.RRF, "rrf")
		assert.True(resp.Data[0].Score.SubjectBoosted, "subject boosted")
		require.Len(resp.Data[0].Matches, 1, "matches")
		assert.Equal("quarterly plan", resp.Data[0].Matches[0].Snippet, "match snippet")
		require.NotNil(resp.Data[0].Matches[0].Score, "match score")
		assert.InDelta(0.88, *resp.Data[0].Matches[0].Score, 0.001, "match score")
		assert.Equal(int64(7), resp.Generation.ID, "generation")
		assert.Equal(int64(12), resp.TookMS, "total timing")
		assert.Equal(searchapi.HybridSearchTimings{
			QueryEmbeddingMS: 2,
			RetrievalMS:      7,
			HydrationMS:      3,
		}, resp.Timings, "phase timings")
	})
}

func TestSearchMessageBodies_HybridViaSearcherAccumulatesLocalTimings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		h := &Handlers{
			Engine: &querytest.MockEngine{
				GetMessageSummariesByIDsFunc: func(_ context.Context, ids []int64) ([]query.MessageSummary, error) {
					synctest.Sleep(9 * time.Millisecond)
					return []query.MessageSummary{
						mcptest.NewMessageSummary(ids[0]).WithSubject("Hydrated").Build(),
					}, nil
				},
			},
			HybridSearcher: mcptest.HybridSearcherFunc(func(_ context.Context, _ searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
				synctest.Sleep(5 * time.Millisecond)
				return &searchapi.HybridSearchResult{
					Hits:   []searchapi.HybridSearchHit{{ID: 102}},
					TookMS: 12,
					Timings: searchapi.HybridSearchTimings{
						QueryEmbeddingMS: 2,
						RetrievalMS:      7,
						HydrationMS:      3,
					},
					Generation: searchapi.HybridGeneration{ID: 7, State: "active"},
				}, nil
			}),
		}

		resp := mcptest.RunTool[SearchMessageBodiesResponse](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
			"query": "quarterly plan",
			"mode":  SearchModeHybrid,
		})

		assert.Equal(int64(14), resp.TookMS, "total timing reflects local elapsed time")
		assert.Equal(searchapi.HybridSearchTimings{
			QueryEmbeddingMS:   2,
			RetrievalMS:        7,
			HydrationMS:        12,
			DaemonForwardingMS: 5,
		}, resp.Timings, "phase timings accumulate forwarding and fallback hydration")
	})
}

func TestSemanticSearchMessages_DaemonIndexStaleKeepsRebuildAdvice(t *testing.T) {
	const advice = "the vector index does not match configured embedding settings; run `msgvault embeddings build --full-rebuild`"
	h := &Handlers{
		Engine: &querytest.MockEngine{},
		HybridSearcher: mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
			return nil, fmt.Errorf("search daemon: %w", &daemonclient.APIError{
				Status: http.StatusServiceUnavailable, Code: "index_stale", Message: advice,
			})
		}),
	}

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "semantic terms",
		"mode":  SearchModeHybrid,
	})
	text := mcptest.ResultText(t, r)
	assert.Equal(t, "index_stale: "+advice, text)
	assert.NotContains(t, text, "restart that daemon")
}

func TestSearchMessageBodies_HybridDaemonFilterOnlyGuidance(t *testing.T) {
	searcherCalled := false
	h := &Handlers{
		Engine: &querytest.MockEngine{},
		HybridSearcher: mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
			searcherCalled = true
			return nil, errors.New("unexpected hybrid search")
		}),
	}

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "from:alice@example.com",
		"mode":  SearchModeHybrid,
	})
	text := mcptest.ResultText(t, r)
	assert.Contains(t, text, "search_metadata", "filter-only guidance")
	assert.NotContains(t, text, "mode=fts", "mode=fts is not a valid mode for search_message_bodies")
	assert.False(t, searcherCalled, "filter-only query must fail before remote search")
}

func TestSearchMessageBodies_HybridResponseIncludesPhaseTimings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	h := &Handlers{
		Engine: &querytest.MockEngine{},
		HybridSearcher: mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
			return &searchapi.HybridSearchResult{Generation: searchapi.HybridGeneration{State: "active"}}, nil
		}),
	}

	result := mcptest.CallToolDirect(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "semantic terms",
		"mode":  SearchModeHybrid,
	})
	require.False(result.IsError, "unexpected error: %s", mcptest.ResultText(t, result))
	var payload map[string]json.RawMessage
	require.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, result)), &payload))
	assert.Contains(payload, "took_ms")
	assert.Contains(payload, "timings")
}

func TestAttachVectorChunkMatches_HTMLOnlyUsesEmbeddingCorpus(t *testing.T) {
	const messageID = int64(42)
	backend := &mcptest.FakeBackend{ChunkHits: map[int64][]vector.ChunkHit{
		messageID: {{ChunkCharStart: 0, ChunkCharEnd: len("semantic needle"), Score: 0.9}},
	}}
	h := &Handlers{
		Engine: &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
			messageID: mcptest.NewMessageDetail(messageID).
				WithSubject("").
				WithBodyText("").
				WithBodyHTML("<p>semantic <strong>needle</strong></p>").BuildPtr(),
		}},
		Backend:   backend,
		VectorCfg: vector.Config{},
	}
	items := []searchMessageItem{{ID: messageID}}

	require.NoError(t, h.attachVectorChunkMatches(t.Context(), 1, []float32{1}, items, 0))

	require.Len(t, items[0].Matches, 1)
	assert.Equal(t, "semantic needle", items[0].Matches[0].Snippet)
}

// newHybridHandlersForErrorTest wires a real hybrid.Engine around the
// supplied backend so the search_message_bodies handler exercises the engine's
// sentinel-error translation. mainDB is nil because the test query has
// no operators, so BuildFilter never touches it.
func newHybridHandlersForErrorTest(backend vector.Backend) *Handlers {
	engine := hybrid.NewEngine(backend, nil, mcptest.StubEmbedder{}, hybrid.Config{
		ExpectedFingerprint: "nomic-embed:768",
		RRFK:                60,
		KPerSignal:          10,
	})
	return &Handlers{
		Engine:       &querytest.MockEngine{},
		HybridEngine: engine,
		Backend:      backend,
	}
}

// TestSearchMessages_HybridErrIndexBuilding regression-guards the MCP
// handler's translation of vector.ErrIndexBuilding from the hybrid
// engine into an "index_building" tool error. The engine returns this
// when no active generation exists yet but a build is in progress.
func TestSearchMessageBodies_HybridErrIndexBuilding(t *testing.T) {
	building := &vector.Generation{
		ID: 1, Model: "nomic-embed", Dimension: 768,
		Fingerprint: "nomic-embed:768", State: vector.GenerationBuilding,
	}
	// activeErr drives ResolveActiveForFingerprint to consult the
	// building generation; with one present the result is ErrIndexBuilding.
	h := newHybridHandlersForErrorTest(&mcptest.FakeBackend{
		ActiveErr: vector.ErrNoActiveGeneration,
		Building:  building,
	})

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "anything",
		"mode":  SearchModeHybrid,
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "index_building", "expected 'index_building' error, got: %s")
}

// TestSearchMessages_HybridErrNotEnabled regression-guards the MCP
// handler's translation of vector.ErrNotEnabled from the hybrid engine
// into a "vector_not_enabled" tool error. The engine returns this when
// no generation exists at all (no active, no building).
func TestSearchMessageBodies_HybridErrNotEnabled(t *testing.T) {
	// fakeBackend.activeErr=ErrNoActiveGeneration + building=nil
	// drives ResolveActiveForFingerprint into the ErrNotEnabled branch.
	h := newHybridHandlersForErrorTest(&mcptest.FakeBackend{
		ActiveErr: vector.ErrNoActiveGeneration,
	})

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "anything",
		"mode":  SearchModeHybrid,
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "vector_not_enabled", "expected 'vector_not_enabled' error, got: %s")
}

func TestSearchMessageBodies_HybridErrIndexScopeMismatch(t *testing.T) {
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4:scope=mt-sms", State: vector.GenerationActive,
		},
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4:scope=mt-sms",
		RRFK:                60,
		KPerSignal:          10,
		BuildScope:          vector.BuildScope{MessageTypes: []string{"sms"}},
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{},
		HybridEngine: engine,
		Backend:      backend,
	}

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "anything",
		"mode":  SearchModeVector,
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "index_scope_mismatch", "expected 'index_scope_mismatch' error, got: %s")
}

// TestSearchMessages_HybridFilterOnlyReturnsMissingFreeText
// regression-guards the wire-level contract that mode=vector|hybrid
// rejects filter-only queries (no free-text terms) with the
// "missing_free_text" tool error rather than passing an empty string
// into the embedder. Mirrors the API-side handler check so MCP and
// HTTP clients see the same boundary.
func TestSearchMessageBodies_HybridFilterOnlyReturnsMissingFreeText(t *testing.T) {
	// A real engine wired to a backend with an active generation —
	// stubEmbedder keeps us safe if the handler ever forgets to
	// short-circuit (Embed will return an error, exposing the bug).
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.StubEmbedder{}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{},
		HybridEngine: engine,
		Backend:      backend,
	}

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "from:alice@example.com",
		"mode":  SearchModeVector,
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "missing_free_text", "expected 'missing_free_text' error, got: %s")
}

// TestSearchMessages_HybridPoolSaturatedAlwaysEmitted regression-guards
// the wire-level contract that pool_saturated is always present (and
// false on a successful, under-cap response). An `omitempty` slip
// would silently drop the field when false; clients that key off
// "saturated vs not" would break.
func TestSearchMessageBodies_HybridPoolSaturatedAlwaysEmitted(t *testing.T) {
	require := require.New(t)
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		// No hits → pool_saturated computes to false (len(hits) < limit).
		SearchHits: nil,
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{},
		HybridEngine: engine,
		Backend:      backend,
	}

	r := mcptest.CallToolDirect(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "hello world",
		"mode":  SearchModeVector,
	})
	require.False(r.IsError, "unexpected error: %s", mcptest.ResultText(t, r))
	var raw map[string]json.RawMessage
	require.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, r)), &raw), "unmarshal")
	val, exists := raw["pool_saturated"]
	require.True(exists, "pool_saturated key missing from successful response (raw=%s)", mcptest.ResultText(t, r))
	assert.Equal(t, "false", string(val), "pool_saturated")
}

func TestSearchMessageBodies_HybridModePagination(t *testing.T) {
	const msgID = int64(77)
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		SearchHits: []vector.Hit{
			{MessageID: 10, Score: 0.9},
			{MessageID: 20, Score: 0.8},
			{MessageID: msgID, Score: 0.7},
		},
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	mockEng := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			10: mcptest.NewMessageDetail(10).WithBodyText("first hit").BuildPtr(),
			20: mcptest.NewMessageDetail(20).WithBodyText("second hit").BuildPtr(),
			77: mcptest.NewMessageDetail(msgID).WithBodyText("third hit").BuildPtr(),
		},
	}
	h := &Handlers{
		Engine:       mockEng,
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    vector.Config{},
	}

	type hybridPage struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
		Offset   int   `json:"offset"`
		Returned int   `json:"returned"`
		Total    int64 `json:"total"`
		HasMore  bool  `json:"has_more"`
	}
	resp := mcptest.RunTool[hybridPage](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(1),
		"limit":  float64(1),
	})
	require := require.New(t)
	assert := assert.New(t)
	require.Len(resp.Data, 1, "data")
	assert.Equal(int64(20), resp.Data[0].ID, "second ranked hit")
	assert.Equal(1, resp.Offset, "offset")
	assert.Equal(int64(totalCountUnknown), resp.Total, "total")
	assert.True(resp.HasMore, "has_more")
}

func TestSearchMessageBodies_HybridPagination_NoUnreachableHasMore(t *testing.T) {
	// Regression: offset=40&limit=20 with max_page_size_hybrid=50 fetches the
	// last 10 hits in-window. Pool saturation must not set has_more=true when
	// the next page (offset=60) exceeds the ranking window. total must stay -1
	// because additional corpus matches may exist beyond the ranking window.
	maxPage := 50
	hits := make([]vector.Hit, maxPage)
	msgs := make(map[int64]*query.MessageDetail, maxPage)
	for i := range maxPage {
		id := int64(i + 1)
		hits[i] = vector.Hit{MessageID: id, Score: 1.0 - float64(i)*0.01}
		msgs[id] = mcptest.NewMessageDetail(id).WithBodyText("hit").BuildPtr()
	}
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		SearchHits: hits,
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{Messages: msgs},
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    vector.Config{Search: vector.SearchConfig{MaxPageSizeHybrid: &maxPage}},
	}

	type hybridPage struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
		Total   int64 `json:"total"`
		HasMore bool  `json:"has_more"`
	}
	resp := mcptest.RunTool[hybridPage](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(40),
		"limit":  float64(20),
	})
	require := require.New(t)
	assert := assert.New(t)
	require.Len(resp.Data, 10, "data")
	assert.Equal(int64(totalCountUnknown), resp.Total, "total")
	assert.False(resp.HasMore, "has_more")

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(60),
		"limit":  float64(20),
	})
	assert.Contains(mcptest.ResultText(t, r), "pagination_limit")
}

func TestSearchMessageBodies_HybridPagination_NoHasMoreAtMaxPageBoundary(t *testing.T) {
	// Regression: offset=30&limit=20 with max_page_size_hybrid=50 fills the
	// ranking window (requestedEnd=50). has_more must be false even when the
	// pool is saturated — the next page (offset=50) is rejected.
	const maxPage = 50
	const hitCount = 50
	hits := make([]vector.Hit, hitCount)
	msgs := make(map[int64]*query.MessageDetail, hitCount)
	for i := range hitCount {
		id := int64(i + 1)
		hits[i] = vector.Hit{MessageID: id, Score: 1.0 - float64(i)*0.01}
		msgs[id] = mcptest.NewMessageDetail(id).WithBodyText("hit").BuildPtr()
	}
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		SearchHits: hits,
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{Messages: msgs},
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    vector.Config{Search: vector.SearchConfig{MaxPageSizeHybrid: new(maxPage)}},
	}

	type hybridPage struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
		Total   int64 `json:"total"`
		HasMore bool  `json:"has_more"`
	}
	resp := mcptest.RunTool[hybridPage](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(30),
		"limit":  float64(20),
	})
	require := require.New(t)
	assert := assert.New(t)
	require.Len(resp.Data, 20, "data")
	assert.Equal(int64(totalCountUnknown), resp.Total, "total")
	assert.False(resp.HasMore, "has_more")

	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(50),
		"limit":  float64(20),
	})
	assert.Contains(mcptest.ResultText(t, r), "pagination_limit")
}

func TestSearchMessageBodies_HybridPagination_ProbeRowDetectsMore(t *testing.T) {
	// Regression: hybrid must fetch offset+limit+1 rows so has_more is true
	// when additional in-window fused results exist (not only when the pool
	// is saturated past the ranking window).
	const hitCount = 25
	hits := make([]vector.Hit, hitCount)
	msgs := make(map[int64]*query.MessageDetail, hitCount)
	for i := range hitCount {
		id := int64(i + 1)
		hits[i] = vector.Hit{MessageID: id, Score: 1.0 - float64(i)*0.01}
		msgs[id] = mcptest.NewMessageDetail(id).WithBodyText("hit").BuildPtr()
	}
	backend := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		SearchHits: hits,
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 50,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{Messages: msgs},
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    vector.Config{},
	}

	type hybridPage struct {
		Data []struct {
			ID int64 `json:"id"`
		} `json:"data"`
		HasMore bool `json:"has_more"`
	}
	resp := mcptest.RunTool[hybridPage](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query": "hit",
		"mode":  SearchModeVector,
		"limit": float64(20),
	})
	require := require.New(t)
	assert := assert.New(t)
	assert.Equal(21, backend.SearchLimit)
	require.Len(resp.Data, 20, "data")
	for i, hit := range resp.Data {
		assert.Equal(int64(i+1), hit.ID)
	}
	assert.True(resp.HasMore, "has_more")

	resp2 := mcptest.RunTool[hybridPage](t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{
		"query":  "hit",
		"mode":   SearchModeVector,
		"offset": float64(20),
		"limit":  float64(20),
	})
	assert.Equal(41, backend.SearchLimit)
	require.Len(resp2.Data, 5, "data page 2")
	for i, hit := range resp2.Data {
		assert.Equal(int64(21+i), hit.ID)
	}
	assert.False(resp2.HasMore, "has_more page 2")
}

func TestBodyByteSlice(t *testing.T) {
	t.Run("ascii unchanged", func(t *testing.T) {
		body := "hello world"
		assert.Equal(t, "hello", bodyByteSlice(body, 0, 5))
	})

	t.Run("does not split multibyte rune", func(t *testing.T) {
		body := "café"
		s := bodyByteSlice(body, 0, 4)
		assert.True(t, utf8.ValidString(s), "result must be valid UTF-8: %q", s)
		assert.Equal(t, "caf", s)
	})

	t.Run("emoji not bisected", func(t *testing.T) {
		body := strings.Repeat("a", 10) + "😀" + strings.Repeat("b", 10)
		emojiStart := 10
		s := bodyByteSlice(body, emojiStart, emojiStart+2)
		assert.True(t, utf8.ValidString(s), "result must be valid UTF-8: %q", s)
		wide := bodyByteSlice(body, emojiStart, emojiStart+4)
		assert.True(t, utf8.ValidString(wide))
		assert.Equal(t, "😀", wide)
	})

	t.Run("returns adjusted offsets for paging", func(t *testing.T) {
		assert := assert.New(t)
		body := "aaa😀bbb"
		text, adjStart, adjEnd := bodyByteSliceRange(body, 0, 5)
		assert.Equal("aaa", text)
		assert.Equal(0, adjStart)
		assert.Equal(3, adjEnd)

		text2, adjStart2, adjEnd2 := bodyByteSliceRange(body, 3, 8)
		assert.True(utf8.ValidString(text2))
		assert.Equal(3, adjStart2)
		assert.Equal("😀b", text2)
		assert.Equal(8, adjEnd2)
	})

	t.Run("window ends on a whole character", func(t *testing.T) {
		assert := assert.New(t)
		body := "ab👨‍👩‍👧"
		text, adjStart, adjEnd := bodyByteSliceRange(body, 0, 9)
		assert.Equal("ab", text)
		assert.Equal(0, adjStart)
		assert.Equal(2, adjEnd)
	})

	t.Run("centered excerpt starts on a whole character", func(t *testing.T) {
		assert := assert.New(t)
		const family = "👨‍👩‍👧"
		// The 300-byte window around the match starts inside the emoji.
		body := strings.Repeat("a", 10) + family + strings.Repeat("b", 133) + "match" + strings.Repeat("c", 300)
		page, _, err := findTermMatches(t.Context(), body, "match", 0, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.True(strings.HasPrefix(page[0].Snippet, "bbb"), "got %q", page[0].Snippet)
		assert.Contains(page[0].Snippet, "match")
	})

	t.Run("centered excerpt keeps the whole match", func(t *testing.T) {
		// The window at the end of the body starts inside 界.
		body := strings.Repeat("a", 299) + "界" + strings.Repeat("b", 293) + " match"
		page, _, err := findTermMatches(t.Context(), body, "match", 0, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.True(t, strings.HasSuffix(page[0].Snippet, " match"), "got %q", page[0].Snippet)
	})

	t.Run("centered excerpt stays in its size after a huge character", func(t *testing.T) {
		assert := assert.New(t)
		body := "e" + strings.Repeat("\u0301", 1000) + strings.Repeat("a", 100) + "match"
		page, _, err := findTermMatches(t.Context(), body, "match", 0, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Contains(page[0].Snippet, "match")
		assert.LessOrEqual(len(page[0].Snippet), searchContextChars)
	})

	t.Run("centered excerpt starts at a match inside an emoji", func(t *testing.T) {
		tail := strings.Repeat("a", 282)
		page, _, err := findTermMatches(t.Context(), "👨‍👩‍👧"+tail+" after", "👩‍👧"+tail, 0, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Equal(t, "👨‍👩‍👧"+tail, page[0].Snippet)
	})

	t.Run("centered excerpt ends after a match that stops inside an emoji", func(t *testing.T) {
		const family = "👨‍👩‍👧"
		// The match through the whole emoji is exactly searchContextChars bytes.
		head := strings.Repeat("x", searchContextChars-len(family))
		body := strings.Repeat("a", 100) + head + family + strings.Repeat("b", 100)
		page, _, err := findTermMatches(t.Context(), body, head+"👨", 0, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Equal(t, head+family, page[0].Snippet)
	})

	t.Run("tiny window returns one rune", func(t *testing.T) {
		assert := assert.New(t)
		body := "aaa😀bbb"
		text, adjStart, adjEnd := bodyByteSliceRange(body, 3, 4)
		assert.Equal("😀", text)
		assert.Equal(3, adjStart)
		assert.Equal(7, adjEnd)
	})
}

func TestSearchMessageBodies_UnknownMode(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})

	r := mcptest.RunToolExpectError(t, "search_message_bodies", h.SearchMessageBodies, map[string]any{
		"query": "meeting notes",
		"mode":  "bogus",
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "invalid mode", "expected 'invalid mode' error, got: %s")
}

func TestGetStats_VectorDisabled(t *testing.T) {
	assert := assert.New(t)
	eng := &querytest.MockEngine{
		Stats: &query.TotalStats{
			MessageCount: 1000,
			TotalSize:    5000000,
			AccountCount: 2,
		},
		Accounts: []query.AccountInfo{
			{ID: 1, Identifier: "alice@gmail.com"},
			{ID: 2, Identifier: "bob@gmail.com"},
		},
	}
	// newTestHandlers leaves backend nil, mirroring a non-vector install.
	h := newTestHandlers(eng)

	resp := mcptest.RunTool[statsResponse](t, "get_stats", h.GetStats, map[string]any{})

	assert.Equal(int64(1000), resp.Stats.MessageCount, "message count")
	assert.Len(resp.Accounts, 2, "accounts")
	assert.Nil(resp.VectorSearch, "expected VectorSearch to be nil when backend is disabled")

	// Also confirm the JSON payload omits the key entirely, so clients
	// that type-check the wire format see a clean absence rather than
	// a null value.
	r := mcptest.CallToolDirect(t, "get_stats", h.GetStats, map[string]any{})
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(mcptest.ResultText(t, r)), &raw), "unmarshal raw")
	assert.NotContains(raw, "vector_search", "expected 'vector_search' to be absent from JSON when backend is nil")
}

func TestGetStats_VectorEnabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	eng := &querytest.MockEngine{
		Stats: &query.TotalStats{
			MessageCount: 100,
			AccountCount: 1,
		},
		Accounts: []query.AccountInfo{
			{ID: 1, Identifier: "alice@gmail.com"},
		},
	}
	activatedAt := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	fb := &mcptest.FakeBackend{
		Active: vector.Generation{
			ID:          5,
			Model:       "nomic-embed",
			Dimension:   768,
			Fingerprint: "nomic-embed:768",
			State:       vector.GenerationActive,
			ActivatedAt: &activatedAt,
		},
		GenerationStats: map[vector.GenerationID]vector.Stats{
			5: {EmbeddingCount: 100, PendingCount: 3},
		},
	}

	h := &Handlers{Engine: eng, Backend: fb}

	resp := mcptest.RunTool[statsResponse](t, "get_stats", h.GetStats, map[string]any{})

	require.NotNil(resp.VectorSearch, "expected vector_search sub-object")
	assert.True(resp.VectorSearch.Enabled, "vector_search.enabled")
	require.NotNil(resp.VectorSearch.ActiveGeneration, "expected vector_search.active_generation to be populated")
	ag := resp.VectorSearch.ActiveGeneration
	assert.Equal(vector.GenerationID(5), ag.ID, "active_generation.id")
	assert.Equal("nomic-embed", ag.Model, "active_generation.model")
	assert.Equal(int64(100), ag.MessageCount, "active_generation.message_count")
	assert.Equal(int64(3), resp.VectorSearch.MissingEmbeddingsTotal, "missing_embeddings_total")
	assert.Nil(resp.VectorSearch.BuildingGeneration, "building_generation")
}

func TestGetStats_VectorStatsFailureReturnsPartialResponse(t *testing.T) {
	const sentinel = "private vector stats failure"
	checks := assert.New(t)
	must := require.New(t)
	logs := mcptest.CaptureLogs(t)
	eng := &querytest.MockEngine{
		Stats: &query.TotalStats{
			MessageCount: 17,
			AccountCount: 1,
		},
		Accounts: []query.AccountInfo{
			{ID: 1, Identifier: "alice@example.com"},
		},
	}
	h := &Handlers{
		Engine: eng,
		Backend: &mcptest.FakeBackend{
			Active:   vector.Generation{ID: 5, State: vector.GenerationActive},
			StatsErr: errors.New(sentinel),
		},
	}

	resp := mcptest.RunTool[statsResponse](t, "get_stats", h.GetStats, map[string]any{})

	checks.Equal(int64(17), resp.Stats.MessageCount)
	checks.Len(resp.Accounts, 1)
	must.NotNil(resp.VectorSearch)
	checks.True(resp.VectorSearch.Enabled)
	checks.Nil(resp.VectorSearch.ActiveGeneration)
	checks.Contains(logs.String(), sentinel)
}

func TestAggregate(t *testing.T) {
	eng := &querytest.MockEngine{
		AggregateRows: []query.AggregateRow{
			{Key: "alice@example.com", Count: 100, TotalSize: 50000},
			{Key: "bob@example.com", Count: 50, TotalSize: 25000},
		},
	}
	h := newTestHandlers(eng)

	for _, groupBy := range []string{"sender", "recipient", "domain", "label", "list", "time"} {
		t.Run(groupBy, func(t *testing.T) {
			response := mcptest.RunTool[dataResponse[query.AggregateRow]](t, "aggregate", h.Aggregate, map[string]any{"group_by": groupBy})
			assert.Len(t, response.Data, 2, "rows")
		})
	}

	t.Run("list uses mailing-list dimension", func(t *testing.T) {
		f := storetest.New(t)
		messageID := f.NewMessage().WithSourceMessageID("mcp-list-aggregate").Create(t, f.Store)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET list_id = ? WHERE id = ?`),
			"<announce.example.test>", messageID)
		require.NoError(t, err)
		realHandlers := newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()))

		response := mcptest.RunTool[dataResponse[query.AggregateRow]](t, "aggregate", realHandlers.Aggregate,
			map[string]any{"group_by": "list"})
		require.Len(t, response.Data, 1)
		assert.Equal(t, "<announce.example.test>", response.Data[0].Key)
	})

	errorCases := []struct {
		name string
		args map[string]any
	}{
		{"invalid group_by", map[string]any{"group_by": "invalid"}},
		{"missing group_by", map[string]any{}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			mcptest.RunToolExpectError(t, "aggregate", h.Aggregate, tt.args)
		})
	}
}

func TestListMessages(t *testing.T) {
	eng := &querytest.MockEngine{
		ListResults: []query.MessageSummary{
			mcptest.NewMessageSummary(1).WithSubject("Test").WithFromEmail("alice@example.com").WithSourceConversationID("thread-list").Build(),
		},
	}
	h := newTestHandlers(eng)

	t.Run("valid filters", func(t *testing.T) {
		resp := mcptest.RunTool[paginatedListMessages](t, "list_messages", h.ListMessages, map[string]any{
			"from":  "alice@example.com",
			"after": "2024-01-01",
			"limit": float64(10),
		})
		require.Len(t, resp.Data, 1, "data")
		assert.Equal(t, "thread-list", resp.Data[0].SourceConversationID, "SourceConversationID")
		assert.False(t, resp.HasMore, "has_more")
	})

	errorCases := []struct {
		name string
		args map[string]any
	}{
		{"invalid after date", map[string]any{"after": "not-a-date"}},
		{"invalid before date", map[string]any{"before": "2024/01/01"}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			mcptest.RunToolExpectError(t, "list_messages", h.ListMessages, tt.args)
		})
	}
}

func TestListMessages_TotalUnknownWithoutCount(t *testing.T) {
	assert := assert.New(t)

	eng := &querytest.MockEngine{
		ListMessagesFunc: func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
			assert.Equal(DefaultSearchLimit+1, filter.Pagination.Limit, "limit includes has_more probe")
			assert.Equal(1000, filter.Pagination.Offset, "offset")
			return nil, nil
		},
	}
	h := newTestHandlers(eng)

	resp := mcptest.RunTool[paginatedListMessages](t, "list_messages", h.ListMessages, map[string]any{
		"offset": float64(1000),
	})
	assert.Empty(resp.Data, "data")
	assert.Equal(int64(totalCountUnknown), resp.Total, "total")
	assert.Equal(0, resp.Returned, "returned")
	assert.False(resp.HasMore, "has_more")
}

func TestAggregateInvalidDates(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})

	errorCases := []struct {
		name string
		args map[string]any
	}{
		{"invalid after", map[string]any{"group_by": "sender", "after": "bad"}},
		{"invalid before", map[string]any{"group_by": "sender", "before": "bad"}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			mcptest.RunToolExpectError(t, "aggregate", h.Aggregate, tt.args)
		})
	}
}

func TestAccountFilter(t *testing.T) {
	eng := &querytest.MockEngine{
		Accounts: []query.AccountInfo{
			{ID: 1, Identifier: "alice@gmail.com"},
			{ID: 2, Identifier: "bob@gmail.com"},
		},
		SearchFastResults: []query.MessageSummary{
			mcptest.NewMessageSummary(1).WithSubject("Test").WithFromEmail("alice@gmail.com").Build(),
		},
		ListResults: []query.MessageSummary{
			mcptest.NewMessageSummary(2).WithSubject("List Test").WithFromEmail("bob@gmail.com").Build(),
		},
		AggregateRows: []query.AggregateRow{
			{Key: "alice@gmail.com", Count: 100},
		},
	}
	h := newTestHandlers(eng)

	t.Run("search with valid account", func(t *testing.T) {
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata, map[string]any{
			"query":   "test",
			"account": "alice@gmail.com",
		})
		assert.Len(t, resp.Data, 1, "data")
	})

	t.Run("search with invalid account", func(t *testing.T) {
		r := mcptest.RunToolExpectError(t, "search_message_bodies", h.SearchMessageBodies, map[string]any{
			"query":   "test",
			"account": "unknown-account",
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "account not found", "expected 'account not found' error, got: %s")
	})

	t.Run("list with valid account", func(t *testing.T) {
		resp := mcptest.RunTool[paginatedListMessages](t, "list_messages", h.ListMessages, map[string]any{
			"account": "bob@gmail.com",
		})
		assert.Len(t, resp.Data, 1, "data")
	})

	t.Run("list with invalid account", func(t *testing.T) {
		r := mcptest.RunToolExpectError(t, "list_messages", h.ListMessages, map[string]any{
			"account": "unknown-account",
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "account not found", "expected 'account not found' error, got: %s")
	})

	t.Run("aggregate with valid account", func(t *testing.T) {
		response := mcptest.RunTool[dataResponse[query.AggregateRow]](t, "aggregate", h.Aggregate, map[string]any{
			"group_by": "sender",
			"account":  "alice@gmail.com",
		})
		assert.Len(t, response.Data, 1, "rows")
	})

	t.Run("aggregate with invalid account", func(t *testing.T) {
		r := mcptest.RunToolExpectError(t, "aggregate", h.Aggregate, map[string]any{
			"group_by": "sender",
			"account":  "unknown-account",
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "account not found", "expected 'account not found' error, got: %s")
	})

	t.Run("empty account means no filter", func(t *testing.T) {
		// Empty string should not filter - return all results
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata, map[string]any{
			"query":   "test",
			"account": "",
		})
		assert.Len(t, resp.Data, 1, "data")
	})
}

func TestSearchInMessageHiddenHTMLText(t *testing.T) {
	for _, tc := range []struct {
		name, html, mode string
		offset, matches  int
		hidden           bool
	}{
		{"hidden keyword", `<div hidden>semantic body</div>`, "keyword", 0, 1, true},
		{"hidden keyword exhausted", `<div hidden>semantic body</div>`, "keyword", 99, 0, true},
		{"visible keyword", `<p>semantic body</p>`, "keyword", 0, 1, false},
		{"hidden vector", `<div hidden>semantic body</div>`, SearchModeVector, 0, 1, true},
		{"hidden vector exhausted", `<div hidden>semantic body</div>`, SearchModeVector, 99, 0, true},
		{"visible vector", `<p>semantic body</p>`, SearchModeVector, 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := storetest.New(t)
			id := f.CreateMessage("stored-html")
			require.NoError(f.Store.UpsertMessageBody(id,
				sql.NullString{String: "semantic body", Valid: true},
				sql.NullString{String: tc.html, Valid: true}))
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET hidden_text_present = ? WHERE id = ?`), tc.hidden, id)
			require.NoError(err)
			h := newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()))
			if tc.mode == SearchModeVector {
				h.VectorCfg = mcptest.SimilarVectorConfig()
				backend := &mcptest.FakeBackend{
					Active: mcptest.SimilarActiveGeneration(h.VectorCfg),
					ChunkHits: map[int64][]vector.ChunkHit{
						id: {{ChunkCharStart: 0, ChunkCharEnd: len("semantic body"), Score: 0.9}},
					},
				}
				h.Backend = backend
				h.HybridEngine = hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
					ExpectedFingerprint: h.VectorCfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10,
				})
			}
			resp := mcptest.RunTool[struct {
				mcptest.PaginatedInMessageMatches

				HiddenTextPresent *bool `json:"hidden_text_present"`
			}](t, "search_in_message", h.SearchInMessage, map[string]any{
				"id": float64(id), "query": "semantic", "mode": tc.mode, "offset": float64(tc.offset),
			})
			require.NotNil(resp.HiddenTextPresent)
			assert.Equal(tc.hidden, *resp.HiddenTextPresent)
			assert.Len(resp.Data, tc.matches)
		})
	}
}

func TestSearchInMessage(t *testing.T) {
	t.Run("reports line and centered snippet", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		body := "line one\nline two has the resistor value should be 5.1k ohms\nline three"
		eng := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				10: mcptest.NewMessageDetail(10).WithBodyText(body).BuildPtr(),
			},
		}
		h := newTestHandlers(eng)

		resp := mcptest.RunTool[mcptest.PaginatedInMessageMatches](t, "search_in_message", h.SearchInMessage, map[string]any{
			"id":    float64(10),
			"query": "resistor",
		})
		require.Len(resp.Data, 1, "matches")
		require.NotNil(resp.Data[0].Line, "line")
		assert.Equal(2, *resp.Data[0].Line, "line")
		assert.Contains(resp.Data[0].Snippet, "resistor")
	})

	t.Run("page keeps absolute lines and total", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		eng := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				12: mcptest.NewMessageDetail(12).WithBodyText("ohm\nohm ohm\n\nohm\nohm").BuildPtr(),
			},
		}
		h := newTestHandlers(eng)

		resp := mcptest.RunTool[mcptest.PaginatedInMessageMatches](t, "search_in_message", h.SearchInMessage, map[string]any{
			"id": float64(12), "query": "ohm", "offset": float64(2), "limit": float64(2),
		})
		assert.Equal(int64(5), resp.Total)
		assert.True(resp.HasMore)
		require.Len(resp.Data, 2)
		require.NotNil(resp.Data[0].Line)
		require.NotNil(resp.Data[1].Line)
		assert.Equal([]int{2, 4}, []int{*resp.Data[0].Line, *resp.Data[1].Line})

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, err := findTermMatches(ctx, "ohm", "ohm", 0, 1)
		require.ErrorIs(err, context.Canceled)
	})

	t.Run("long quoted line", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		quoted := strings.Repeat("> quoted history should not bloat the snippet. ", 40)
		body := "See below:\n" + quoted + "\nThe actual answer is 5.1k ohms."
		eng := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				11: mcptest.NewMessageDetail(11).WithBodyText(body).BuildPtr(),
			},
		}
		h := newTestHandlers(eng)

		resp := mcptest.RunTool[mcptest.PaginatedInMessageMatches](t, "search_in_message", h.SearchInMessage, map[string]any{
			"id":    float64(11),
			"query": "5.1k",
		})
		require.Len(resp.Data, 1, "matches")
		assert.Contains(resp.Data[0].Snippet, "5.1k")
		assert.LessOrEqual(len(resp.Data[0].Snippet), searchContextChars)
		assert.NotContains(resp.Data[0].Snippet, strings.Repeat("> quoted", 5))
	})

	t.Run("nil message without error", func(t *testing.T) {
		h := newTestHandlers(&querytest.MockEngine{})
		r := mcptest.RunToolExpectError(t, "search_in_message", h.SearchInMessage, map[string]any{
			"id":    float64(42),
			"query": "resistor",
		})
		assert.Equal(t, "message not found", mcptest.ResultText(t, r))
	})
}

func TestMessageLookupPreservesOperationalError(t *testing.T) {
	cause := errors.New("message lookup failed")
	h := newTestHandlers(&querytest.MockEngine{
		GetMessageFunc: func(context.Context, int64) (*query.MessageDetail, error) {
			return nil, cause
		},
	})
	for name, handler := range map[string]mcptest.ToolHandler{
		ToolGetMessage: h.GetMessage, ToolSearchInMessage: h.SearchInMessage,
	} {
		t.Run(name, func(t *testing.T) {
			result, err := handler(t.Context(), contract.Request{Arguments: map[string]any{"id": float64(42), "query": "resistor"}})
			require.ErrorIs(t, err, cause)
			assert.Nil(t, result)
		})
	}
}

// TestSearchInMessage_VectorNilMessage regression-guards roborev's finding that
// vectorMatchesInMessage dereferenced the message returned by GetMessage without
// checking for nil. Engine.GetMessage returns (nil, nil) for an unknown ID, so a
// vector-mode search_in_message for a missing message must return "message not
// found" (matching keyword mode) instead of panicking on msg.Subject/msg.BodyText.
func TestSearchInMessage_VectorNilMessage(t *testing.T) {
	cfg := mcptest.SimilarVectorConfig()
	backend := &mcptest.FakeBackend{
		Active: mcptest.SimilarActiveGeneration(cfg),
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: cfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10,
	})
	eng := &querytest.MockEngine{}
	h := &Handlers{
		Engine:       eng,
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    cfg,
	}
	r := mcptest.RunToolExpectError(t, "search_in_message", h.SearchInMessage, map[string]any{
		"id":    float64(42),
		"query": "resistor",
		"mode":  SearchModeVector,
	})
	assert.Contains(t, mcptest.ResultText(t, r), "message not found")
}

func TestSearchInMessage_VectorScoresResolvedGeneration(t *testing.T) {
	cfg := mcptest.SimilarVectorConfig()
	first := mcptest.SimilarActiveGeneration(cfg)
	second := first
	second.ID++
	backend := &mcptest.FakeBackend{
		ActiveSequence: []vector.Generation{first, second},
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: cfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine: &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
			42: mcptest.NewMessageDetail(42).WithBodyText("semantic body").BuildPtr(),
		}},
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    cfg,
	}

	mcptest.RunTool[mcptest.PaginatedInMessageMatches](t, "search_in_message", h.SearchInMessage, map[string]any{
		"id":    float64(42),
		"query": "semantic",
		"mode":  SearchModeVector,
	})

	assert.Equal(t, 1, backend.ActiveCalls, "active generation must be resolved once")
	assert.Equal(t, backend.LastActive.ID, backend.ChunkGen, "chunk scoring generation")
}

func TestSearchInMessage_VectorClassifiesInitialBuild(t *testing.T) {
	cfg := mcptest.SimilarVectorConfig()
	building := mcptest.SimilarActiveGeneration(cfg)
	building.State = vector.GenerationBuilding
	backend := &mcptest.FakeBackend{
		ActiveErr: vector.ErrNoActiveGeneration,
		Building:  &building,
	}
	engine := hybrid.NewEngine(backend, nil, mcptest.RealEmbedder{Dim: 4}, hybrid.Config{
		ExpectedFingerprint: cfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10,
	})
	h := &Handlers{
		Engine:       &querytest.MockEngine{},
		HybridEngine: engine,
		Backend:      backend,
		VectorCfg:    cfg,
	}

	r := mcptest.RunToolExpectError(t, "search_in_message", h.SearchInMessage, map[string]any{
		"id":    float64(42),
		"query": "semantic",
		"mode":  SearchModeVector,
	})

	assert.Contains(t, mcptest.ResultText(t, r), "index_building")
}

func TestListMessagesConversationID(t *testing.T) {
	var captured query.MessageFilter
	eng := &querytest.MockEngine{
		ListMessagesFunc: func(_ context.Context, f query.MessageFilter) ([]query.MessageSummary, error) {
			captured = f
			return nil, nil
		},
	}
	h := newTestHandlers(eng)

	mcptest.RunTool[paginatedListMessages](t, "list_messages", h.ListMessages, map[string]any{
		"conversation_id": float64(42),
	})
	require.NotNil(t, captured.ConversationID, "conversation_id filter")
	assert.Equal(t, int64(42), *captured.ConversationID, "conversation_id value")
}

// similarResponse matches the JSON response shape of find_similar_messages.
type similarResponse struct {
	SeedMessageID int64                  `json:"seed_message_id"`
	Returned      int                    `json:"returned"`
	Generation    generationSummary      `json:"generation"`
	Messages      []query.MessageSummary `json:"messages"`
}

type generationSummary struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Dimension   int    `json:"dimension"`
	Fingerprint string `json:"fingerprint"`
	State       string `json:"state"`
}

func TestFindSimilarMessages_VectorNotEnabled(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})

	r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id": float64(1),
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "vector_not_enabled", "expected 'vector_not_enabled' error, got: %s")
}

func TestFindSimilarMessages_UsesDaemonSearcher(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var gotReq searchapi.SimilarSearchRequest
	hasAttachment := true
	after := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	h := &Handlers{
		Engine: &querytest.MockEngine{Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com"}}},
		SimilarSearcher: mcptest.SimilarSearcherFunc(func(_ context.Context, req searchapi.SimilarSearchRequest) (*searchapi.SimilarSearchResult, error) {
			gotReq = req
			return &searchapi.SimilarSearchResult{
				SeedMessageID: req.MessageID,
				Generation: searchapi.HybridGeneration{
					ID:          7,
					Model:       "fake",
					Dimension:   4,
					Fingerprint: "fake:4",
					State:       "active",
				},
				Messages: []query.MessageSummary{
					mcptest.NewMessageSummary(102).WithSubject("Similar").Build(),
				},
			}, nil
		}),
	}

	resp := mcptest.RunTool[similarResponse](t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id":     float64(101),
		"limit":          float64(3),
		"account":        "alice@example.com",
		"message_type":   "sms",
		"after":          "2024-01-01",
		"has_attachment": true,
	})

	assert.Equal(int64(101), gotReq.MessageID, "message_id")
	assert.Equal(3, gotReq.Limit, "limit")
	assert.Equal("alice@example.com", gotReq.Account, "account")
	assert.Equal("sms", gotReq.MessageType, "message_type")
	require.NotNil(gotReq.After, "after")
	assert.Equal(after, *gotReq.After, "after")
	require.NotNil(gotReq.HasAttachment, "has_attachment")
	assert.Equal(&hasAttachment, gotReq.HasAttachment, "has_attachment")
	assert.Equal(int64(101), resp.SeedMessageID, "seed_message_id")
	assert.Equal(int64(7), resp.Generation.ID, "generation")
	require.Len(resp.Messages, 1, "messages")
	assert.Equal(int64(102), resp.Messages[0].ID, "message id")
}

func TestFindSimilarMessages_MissingID(t *testing.T) {
	h := &Handlers{
		Engine:  &querytest.MockEngine{},
		Backend: &mcptest.FakeBackend{},
	}

	r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "message_id", "expected error mentioning 'message_id', got: %s")
}

func TestFindSimilarMessages_HappyPath(t *testing.T) {
	assert := assert.New(t)
	seed := make([]float32, 4)
	for i := range seed {
		seed[i] = float32(i)
	}
	cfg := mcptest.SimilarVectorConfig()
	fb := &mcptest.FakeBackend{
		LoadVec: seed,
		Active:  mcptest.SimilarActiveGeneration(cfg),
		SearchHits: []vector.Hit{
			{MessageID: 100, Score: 0.99, Rank: 1}, // seed — must be filtered out
			{MessageID: 200, Score: 0.95, Rank: 2},
			{MessageID: 300, Score: 0.90, Rank: 3},
		},
	}

	eng := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			200: mcptest.NewMessageDetail(200).WithSubject("related one").BuildPtr(),
			300: mcptest.NewMessageDetail(300).WithSubject("related two").BuildPtr(),
		},
	}

	h := &Handlers{Engine: eng, Backend: fb, VectorCfg: cfg}

	resp := mcptest.RunTool[similarResponse](t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id": float64(100),
		"limit":      float64(20),
	})

	assert.Equal(int64(100), resp.SeedMessageID, "seed_message_id")
	assert.Equal(2, resp.Returned, "returned")
	assert.Equal(int64(7), resp.Generation.ID, "generation.id")
	assert.Equal(cfg.GenerationFingerprint(), resp.Generation.Fingerprint, "generation.fingerprint")
	require.Len(t, resp.Messages, 2, "messages")
	for _, m := range resp.Messages {
		assert.NotEqual(int64(100), m.ID, "seed message 100 must not appear in results")
	}
	assert.Equal(int64(200), resp.Messages[0].ID, "Messages[0].ID")
	assert.Equal(int64(300), resp.Messages[1].ID, "Messages[1].ID")
}

func TestFindSimilarMessages_RejectsStaleActiveGeneration(t *testing.T) {
	assert := assert.New(t)
	cfg := vector.Config{
		Embeddings: vector.EmbeddingsConfig{
			Model:         "nomic-embed",
			Dimension:     4,
			MaxInputChars: 6000,
		},
	}
	fb := &mcptest.FakeBackend{
		LoadVec: []float32{0, 1, 2, 3},
		Active: vector.Generation{
			ID:          7,
			Model:       "old-model",
			Dimension:   4,
			Fingerprint: "old-model:4:p1-111111:c6000:e1",
			State:       vector.GenerationActive,
		},
	}
	h := &Handlers{Engine: &querytest.MockEngine{}, Backend: fb, VectorCfg: cfg}

	r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id": float64(100),
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(txt, "index_stale", "expected stale-index error, got: %s", txt)
	assert.Contains(txt, "if the embedding settings on the archive host changed since its daemon started, restart that daemon")
	assert.Equal(0, fb.SearchCalls, "backend search calls")
	assert.Equal(0, fb.LoadCalls, "seed vector load calls")
}

func TestFindSimilarMessages_ScopedIndexRequiresMatchingMessageTypeFilter(t *testing.T) {
	seed := []float32{0, 1, 2, 3}
	cfg := mcptest.SimilarVectorConfig("sms")
	active := mcptest.SimilarActiveGeneration(cfg)

	t.Run("rejects unscoped request", func(t *testing.T) {
		fb := &mcptest.FakeBackend{LoadVec: seed, Active: active}
		h := &Handlers{
			Engine:    &querytest.MockEngine{},
			Backend:   fb,
			VectorCfg: cfg,
		}

		r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
			"message_id": float64(100),
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "index_scope_mismatch", "expected scoped-index error, got: %s", txt)
		assert.Equal(t, 0, fb.SearchCalls, "backend search calls")
	})

	t.Run("passes matching message type filter to backend", func(t *testing.T) {
		fb := &mcptest.FakeBackend{LoadVec: seed, Active: active}
		h := &Handlers{
			Engine:    &querytest.MockEngine{},
			Backend:   fb,
			VectorCfg: cfg,
		}

		mcptest.RunTool[similarResponse](t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
			"message_id":   float64(100),
			"message_type": " SMS ",
		})
		assert.Equal(t, 1, fb.SearchCalls, "backend search calls")
		assert.Equal(t, []string{"sms"}, fb.SearchFilter.MessageTypes, "MessageTypes")
	})

	t.Run("rejects conflicting message type filter", func(t *testing.T) {
		fb := &mcptest.FakeBackend{LoadVec: seed, Active: active}
		h := &Handlers{
			Engine:    &querytest.MockEngine{},
			Backend:   fb,
			VectorCfg: cfg,
		}

		r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
			"message_id":   float64(100),
			"message_type": "email",
		})
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "index_scope_mismatch", "expected scoped-index error, got: %s", txt)
		assert.Equal(t, 0, fb.SearchCalls, "backend search calls")
	})
}

func TestFindSimilarMessages_ReportsStaleIndexBeforeMissingSeed(t *testing.T) {
	assert := assert.New(t)
	cfg := vector.Config{Enabled: true}
	cfg.Embeddings.Model = "nomic-embed"
	cfg.Embeddings.Dimension = 4
	cfg.Embed.Scope.MessageTypes = []string{"sms"}
	fb := &mcptest.FakeBackend{
		LoadErr: errors.New("seed vector missing"),
		Active: vector.Generation{
			ID:          7,
			Model:       "nomic-embed",
			Dimension:   4,
			Fingerprint: "nomic-embed:4",
			State:       vector.GenerationActive,
		},
	}
	h := &Handlers{Engine: &querytest.MockEngine{}, Backend: fb, VectorCfg: cfg}

	r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id": float64(100),
	})
	txt := mcptest.ResultText(t, r)

	assert.Contains(txt, "index_stale", "expected stale index to be reported before seed lookup, got: %s", txt)
	assert.Equal(0, fb.LoadCalls, "LoadVector should not run before stale-index validation")
}

func TestFindSimilarMessages_NoGenerations(t *testing.T) {
	assert := assert.New(t)
	fb := &mcptest.FakeBackend{
		ActiveErr: vector.ErrNoActiveGeneration,
	}
	h := &Handlers{Engine: &querytest.MockEngine{}, Backend: fb}

	r := mcptest.RunToolExpectError(t, "find_similar_messages", h.FindSimilarMessages, map[string]any{
		"message_id": float64(1),
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(txt, "vector_not_enabled", "expected 'vector_not_enabled' error, got: %s", txt)
	assert.Equal(0, fb.LoadCalls, "LoadVector should not run without an active generation")
}

func TestSearchByDomains(t *testing.T) {
	eng := &querytest.MockEngine{
		SearchResults: []query.MessageSummary{
			mcptest.NewMessageSummary(1).WithSubject("From Acme").WithFromEmail("alice@acme.com").Build(),
			mcptest.NewMessageSummary(2).WithSubject("To Acme").WithFromEmail("bob@example.com").Build(),
		},
	}
	h := newTestHandlers(eng)

	t.Run("valid domains", func(t *testing.T) {
		response := mcptest.RunTool[dataResponse[query.MessageSummary]](t, "search_by_domains", h.SearchByDomains,
			map[string]any{"domains": "acme.com,example.com"})
		assert.Len(t, response.Data, 2, "msgs")
	})

	t.Run("domains with whitespace", func(t *testing.T) {
		response := mcptest.RunTool[dataResponse[query.MessageSummary]](t, "search_by_domains", h.SearchByDomains,
			map[string]any{"domains": " acme.com , example.com "})
		assert.Len(t, response.Data, 2, "msgs")
	})

	t.Run("missing domains", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "search_by_domains", h.SearchByDomains, map[string]any{})
	})

	t.Run("empty domains string", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "search_by_domains", h.SearchByDomains,
			map[string]any{"domains": ""})
	})

	t.Run("whitespace-only domains", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "search_by_domains", h.SearchByDomains,
			map[string]any{"domains": "  ,  , "})
	})

	t.Run("arguments forwarded correctly", func(t *testing.T) {
		assert := assert.New(t)
		var capturedDomains []string
		var capturedLimit, capturedOffset int
		eng := &querytest.MockEngine{
			SearchByDomainsFunc: func(_ context.Context, domains []string, after, before *time.Time, limit, offset int, _ []int64) (query.DomainSearchResult, error) {
				capturedDomains = domains
				capturedLimit = limit
				capturedOffset = offset
				assert.NotNil(after, "expected after to be set")
				assert.NotNil(before, "expected before to be set")
				return query.DomainSearchResult{
					Messages: []query.MessageSummary{
						mcptest.NewMessageSummary(1).WithSubject("Match").Build(),
					},
					HasMore: true,
				}, nil
			},
		}
		h := newTestHandlers(eng)

		response := mcptest.RunTool[SearchByDomainsResponse](t, "search_by_domains", h.SearchByDomains,
			map[string]any{
				"domains": "acme.com,globex.com",
				"limit":   float64(1),
				"offset":  float64(10),
				"after":   "2024-01-01",
				"before":  "2024-12-31",
			})
		assert.Len(response.Data, 1, "msgs")
		assert.Equal(1, response.Returned, "returned")
		assert.Equal(10, response.Offset, "offset echoed")
		assert.True(response.HasMore, "the engine's has_more is reported as is")
		assert.Equal([]string{"acme.com", "globex.com"}, capturedDomains, "domains")
		assert.Equal(1, capturedLimit, "limit")
		assert.Equal(10, capturedOffset, "offset")
	})

	t.Run("default limit and offset", func(t *testing.T) {
		var capturedLimit, capturedOffset, calls int
		eng := &querytest.MockEngine{
			SearchByDomainsFunc: func(_ context.Context, _ []string, _, _ *time.Time, limit, offset int, _ []int64) (query.DomainSearchResult, error) {
				calls++
				capturedLimit = limit
				capturedOffset = offset
				return query.DomainSearchResult{}, nil
			},
		}
		h := newTestHandlers(eng)

		mcptest.RunTool[SearchByDomainsResponse](t, "search_by_domains", h.SearchByDomains,
			map[string]any{"domains": "acme.com"})
		assert.Equal(t, 1, calls, "one engine call per page")
		assert.Equal(t, 100, capturedLimit, "default limit")
		assert.Equal(t, 0, capturedOffset, "default offset")
	})
}

func TestGetMessagePreservesBrowserURLAndRelatedID(t *testing.T) {
	const link = "https://archive.example/?explore=%7B%22workspace%22%3A%22everything%22%2C%22selectedRow%22%3A%22message%3A42%22%7D"
	h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{42: {ID: 42, WebURL: link, ReplyToMessageID: new(int64(41)), RelatedMessageID: new(int64(43))}}})
	result := mcptest.RunTool[map[string]any](t, "get_message", h.GetMessage, map[string]any{"id": float64(42)})
	assert.Equal(t, link, result["web_url"])
	assert.InDelta(t, 41, result["reply_to_message_id"], 0)
	assert.InDelta(t, 43, result["related_message_id"], 0)
}

func TestGetStats_AccountLastSyncAt(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	syncedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	eng := &querytest.MockEngine{
		Stats: &query.TotalStats{AccountCount: 2},
		Accounts: []query.AccountInfo{
			{ID: 1, Identifier: "synced@example.com", LastSyncAt: &syncedAt},
			{ID: 2, Identifier: "never@example.com"},
		},
	}
	r := mcptest.CallToolDirect(t, "get_stats", newTestHandlers(eng).GetStats, map[string]any{})
	var raw struct {
		Accounts []map[string]json.RawMessage `json:"accounts"`
	}
	must.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, r)), &raw))
	must.Len(raw.Accounts, 2)
	checks.JSONEq(`"2026-03-04T05:06:07Z"`, string(raw.Accounts[0]["LastSyncAt"]))
	checks.NotContains(raw.Accounts[1], "LastSyncAt", "unknown sync time is omitted, not null")
}

func TestMetadataSearchLiteralORWarning(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})
	for _, tc := range []struct {
		query string
		warn  bool
	}{
		{"from:@a.example OR from:@b.example", true},
		{`"OR"`, false},
		{"or", false},
		{"WORD", false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			for _, handler := range []mcptest.ToolHandler{h.SearchMetadata, h.SearchMessages} {
				result := mcptest.RunTool[SearchMetadataResponse](t, "search_metadata", handler, map[string]any{"query": tc.query})
				assert.Equal(t, tc.warn, len(result.Warnings) > 0)
			}
		})
	}
}

func newTestHandlers(eng query.Engine) *Handlers { return &Handlers{Engine: eng} }

func TestSearchMessagesForwardsSourceID(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})
	h.HybridSearcher = mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		assert.Equal(t, new(int64(7)), req.SourceID)
		return &searchapi.HybridSearchResult{}, nil
	})
	args := map[string]any{"query": "plan", "mode": "hybrid", "source_id": float64(7)}
	mcptest.RunTool[SearchMessageBodiesResponse](t, ToolSearchMessages, h.SearchMessages, args)
	mcptest.RunTool[SearchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.SemanticSearchMessages, args)
	h.SimilarSearcher = mcptest.SimilarSearcherFunc(func(_ context.Context, req searchapi.SimilarSearchRequest) (*searchapi.SimilarSearchResult, error) {
		assert.Equal(t, new(int64(7)), req.SourceID)
		return &searchapi.SimilarSearchResult{}, nil
	})
	mcptest.RunTool[similarResponse](t, ToolFindSimilarMessages, h.FindSimilarMessages, map[string]any{"message_id": float64(1), "source_id": float64(7)})
}

func TestBodySearchAlternatives(t *testing.T) {
	h := &Handlers{Engine: &querytest.MockEngine{}}
	for _, q := range []string{"annual OR noodles", "annual | noodles", `"annual OR noodles"`, `"annual | noodles"`} {
		r := mcptest.RunTool[map[string]any](t, ToolSearchMessageBodies, h.SearchMessageBodies, map[string]any{"query": q})
		if q[0] == '"' {
			assert.Empty(t, r["warnings"], q)
		} else {
			assert.NotEmpty(t, r["warnings"], q)
		}
	}
}
