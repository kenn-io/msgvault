package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
)

func fixtureClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := newClient("synthetic-page-secret", server.URL, server.Client())
	require.NoError(t, err)
	return c
}

func TestPageIdentity(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		valid      bool
	}{
		{"page", `{"id":"100","name":"Example Page","category":"Community"}`, true},
		{"wrong page", `{"id":"101","name":"Other Page","category":"Community"}`, false},
		{"personal user", `{"id":"100","name":"Example Person"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v26.0/me", r.URL.Path)
				assert.Equal(t, "id,name,category", r.URL.Query().Get("fields"))
				assert.Equal(t, "Bearer synthetic-page-secret", r.Header.Get("Authorization"))
				_, _ = fmt.Fprint(w, tt.body)
			})
			page, err := c.VerifyPage(t.Context(), "100")
			if tt.valid {
				require.NoError(t, err)
				assert.Equal(t, "Example Page", page.Name)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestPageCommentsPagination(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/v26.0/100_200/comments", r.URL.Path)
		assert.Equal("chronological", r.URL.Query().Get("order"))
		assert.Equal("toplevel", r.URL.Query().Get("filter"))
		assert.Equal("opaque+/=", r.URL.Query().Get("after"))
		_, _ = fmt.Fprint(w, `{"data":[{"id":"100_201","message":"Hello","from":{"id":"300","name":"Example"}}],"paging":{"cursors":{"after":"next-cursor"},"next":"https://evil.example/?access_token=secret"}}`)
	})
	got, err := c.Comments(t.Context(), "100_200", "opaque+/=")
	require.NoError(err)
	require.Len(got.Data, 1)
	assert.Equal("100_201", got.Data[0].ID)
	assert.Equal("next-cursor", got.After)
}

func TestFinalCursorDoesNotContinue(t *testing.T) {
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[],"paging":{"cursors":{"after":"final"}}}`)
	})
	got, err := c.Posts(t.Context(), "100", AdsPosts, "")
	require.NoError(t, err)
	assert.Empty(t, got.After)
}

func TestFixedPostEdges(t *testing.T) {
	for _, edge := range []PostEdge{Posts, AdsPosts, VisitorPosts} {
		t.Run(string(edge), func(t *testing.T) {
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v26.0/100/"+string(edge), r.URL.Path)
				assert.Contains(t, r.URL.Query().Get("fields"), "from")
				_, _ = fmt.Fprint(w, `{"data":[]}`)
			})
			_, err := c.Posts(t.Context(), "100", edge, "")
			require.NoError(t, err)
		})
	}
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) { assert.Fail(t, "invalid edge made an HTTP request") })
	_, err := c.Posts(t.Context(), "100", PostEdge("../me"), "")
	require.Error(t, err)
}

func TestGraphTokenRedaction(t *testing.T) {
	for _, code := range []int{200, 400, 429, 500} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = fmt.Fprint(w, `{"error":{"message":"synthetic-page-secret"}}`)
			})
			_, err := c.VerifyPage(t.Context(), "100")
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "synthetic-page-secret")
		})
	}
}

func TestGraphErrorKeepsOnlyCodes(t *testing.T) {
	for _, tt := range []struct {
		name, body, want string
		code, subcode    int
	}{
		{"code and subcode", `{"error":{"message":"synthetic-page-secret","code":190,"error_subcode":463}}`, "graph request failed (HTTP 400, code 190, subcode 463)", 190, 463},
		{"code only", `{"error":{"message":"synthetic-page-secret","code":10}}`, "graph request failed (HTTP 400, code 10)", 10, 0},
		{"not JSON", `synthetic-page-secret`, "graph request failed (HTTP 400)", 0, 0},
		{"oversized", `{"error":{"code":4,"message":"` + strings.Repeat("x", 64<<10) + `"}}`, "graph request failed (HTTP 400)", 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, tt.body)
			})
			_, err := c.VerifyPage(t.Context(), "100")
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(tt.code, apiErr.Code)
			assert.Equal(tt.subcode, apiErr.Subcode)
			assert.EqualError(err, tt.want)
		})
	}
}

func TestGraphRefusalWithHTTP200(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		code       int
	}{
		{"coded refusal", `{"error":{"message":"synthetic-page-secret","code":10,"error_subcode":2018}}`, 10},
		{"unreadable error", `{"error":"synthetic-page-secret"}`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, tt.body)
			})
			_, err := c.VerifyPage(t.Context(), "100")
			require.Error(err)
			assert.NotContains(err.Error(), "synthetic-page-secret")
			apiErr, ok := errors.AsType[*APIError](err)
			if tt.code == 0 {
				assert.False(ok, "an error envelope without a code is not a provider refusal")
				return
			}
			require.True(ok)
			assert.Equal(APIError{Status: http.StatusOK, Code: 10, Subcode: 2018}, *apiErr)
		})
	}
}

func TestGraphRejectsRedirect(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	defer other.Close()
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) })
	_, err := c.VerifyPage(t.Context(), "100")
	require.Error(t, err)
	assert.False(t, reached)
}

func TestGraphRejectsMalformedPagingAndPaths(t *testing.T) {
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[],"paging":{"next":"https://example.test"}}`)
	})
	_, err := c.Posts(t.Context(), "100", Posts, "")
	require.Error(t, err)
	invalid := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "invalid Graph ID made an HTTP request")
		_, _ = fmt.Fprint(w, `{"data":[]}`)
	})
	for _, id := range []string{"../me", "100/comments?access_token=x", "100/200", ""} {
		_, err = invalid.Comments(t.Context(), id, "")
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.VerifyPage(ctx, "100")
	require.ErrorIs(t, err, context.Canceled)
}

type graphErrorTransport struct{}

func (graphErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: "Get", URL: "https://example.test/?access_token=synthetic-page-secret", Err: errors.New("synthetic-page-secret")}
}

func TestGraphTransportErrorDoesNotReflectToken(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	c, err := newClient("synthetic-page-secret", "https://graph.facebook.com", &http.Client{Transport: graphErrorTransport{}})
	require.NoError(err)
	_, err = c.VerifyPage(t.Context(), "100")
	require.Error(err)
	assert.NotContains(err.Error(), "synthetic-page-secret")
	assert.NotContains(err.Error(), "access_token")
}

// Keep the real HTTP body/error: only observe the first bytes before yielding.
type streamedGraphBody struct {
	io.ReadCloser

	cancel context.CancelCauseFunc
	reads  *atomic.Int32
}

func (b streamedGraphBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.reads.Add(1)
		if b.cancel != nil {
			b.cancel(jobctx.ErrYieldedToWaiter)
		}
	}
	return n, err
}

type streamedGraphTransport struct {
	http.RoundTripper

	cancel context.CancelCauseFunc
	reads  *atomic.Int32
}

func (tr streamedGraphTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := tr.RoundTripper.RoundTrip(r)
	if err == nil && r.URL.Path == "/v26.0/100_301/comments" {
		response.Body = streamedGraphBody{ReadCloser: response.Body, cancel: tr.cancel, reads: tr.reads}
	}
	return response, err
}

func TestLongPostsAreReadInSmallerPages(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	var limits []string
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("cursor", r.URL.Query().Get("after"))
		limits = append(limits, r.URL.Query().Get("limit"))
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		assert.NoError(err)
		var posts []string
		for i := range limit {
			posts = append(posts, fmt.Sprintf(`{"id":"100_%d","message":%q}`, i, strings.Repeat("x", 100)))
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s],"paging":{"cursors":{"after":"later"},"next":"https://graph.example/next"}}`, strings.Join(posts, ","))
	})
	c.responseBytes = 4000
	got, err := c.Posts(t.Context(), "100", VisitorPosts, "cursor")
	require.NoError(err)
	assert.Equal([]string{"100", "50", "25"}, limits)
	assert.Len(got.Data, 25)
	assert.Equal("later", got.After)

	limits, c.responseBytes = nil, 10
	_, err = c.Posts(t.Context(), "100", VisitorPosts, "cursor")
	require.ErrorIs(err, errResponseTooLarge)
	assert.Equal("1", limits[len(limits)-1])
}

func TestObjectMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"deleted object", fmt.Errorf("read comment: %w", &APIError{Status: 400, Code: 100, Subcode: 33}), true},
		{"bare 404", &APIError{Status: 404}, true},
		{"bad parameter", &APIError{Status: 400, Code: 100}, false},
		{"permission", &APIError{Status: 403, Code: 200}, false},
		{"rate limit", &APIError{Status: 400, Code: 4}, false},
		{"network", errors.New("graph request could not complete"), false},
	} {
		assert.Equal(t, tc.want, ObjectMissing(tc.err), tc.name)
	}
}
