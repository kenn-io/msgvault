package teams

import (
	"context"
	"go.kenn.io/msgvault/internal/msgraph"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unlimited lets tests call their local server without waiting for the rate limit.
const unlimited = math.MaxFloat64

func TestClientGetJSONPaging(t *testing.T) {
	var calls atomic.Int32
	serverURL := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"value":[{"id":"a"}],"@odata.nextLink":"` + serverURL + `/page2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"value":[{"id":"b"}],"@odata.deltaLink":"DELTA"}`))
	}))
	serverURL = srv.URL
	defer srv.Close()

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "test-token", nil }, unlimited)
	var got []Chat
	delta, err := msgraph.PageThrough[Chat](t.Context(), c.Client, "/me/chats", func(page []Chat) { got = append(got, page...) })
	require.NoError(t, err)
	assert.Equal(t, "DELTA", delta)
	assert.Len(t, got, 2)
}

func TestClientRejectsOffOriginAbsoluteURLBeforeAuth(t *testing.T) {
	assert := assert.New(t)
	var attackerAuth atomic.Value
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer attacker.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer graph.Close()

	var tokenCalls atomic.Int32
	c := NewClient(graph.URL, func(context.Context) (string, error) {
		tokenCalls.Add(1)
		return "secret-token", nil
	}, 50)

	_, err := c.GetRaw(t.Context(), attacker.URL+"/hostedContents/1/$value")
	require.Error(t, err)
	assert.Contains(err.Error(), "off-origin")
	assert.EqualValues(0, tokenCalls.Load(), "off-origin URLs must be rejected before requesting a token")
	assert.Nil(attackerAuth.Load(), "attacker server must not receive Authorization")
}

func TestClientGetRawLimitedRejectsDeclaredAndStreamedOversizeBodies(t *testing.T) {
	tests := []struct {
		name  string
		serve func(http.ResponseWriter)
	}{
		{name: "content length", serve: func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "11")
			_, _ = w.Write([]byte("12345678901"))
		}},
		{name: "chunked", serve: func(w http.ResponseWriter) {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			_, _ = w.Write([]byte("12345678901"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tt.serve(w) }))
			defer srv.Close()
			client := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
			_, err := client.GetRawLimited(t.Context(), "/hostedContents/1/$value", 10)
			assert.ErrorIs(t, err, msgraph.ErrTooLarge)
		})
	}
}

func TestClientGetRawLimitedRetriesOversizedErrorResponse(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("oversized error response"))
			return
		}
		_, _ = w.Write([]byte("media"))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	body, err := client.GetRawLimited(t.Context(), "/hostedContents/1/$value", 10)
	require.NoError(t, err)
	assert.Equal(t, []byte("media"), body)
	assert.EqualValues(t, 2, calls.Load())
}

func TestClientRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	_, err := msgraph.PageThrough[Chat](t.Context(), c.Client, "/x", func([]Chat) {})
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestListChatsAndMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/me/chats/") && strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"hi"}}]}`))
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne"}]}`))
		default:
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	require := require.New(t)
	assert := assert.New(t)
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	chats, err := c.ListChats(t.Context())
	require.NoError(err)
	require.Len(chats, 1)

	msgs, _, err := c.ListChatMessages(t.Context(), chats[0].ID, "", 0)
	require.NoError(err)
	require.Len(msgs, 1)
	assert.Equal("m1", msgs[0].ID)
}

// Graph rejects "ge" on lastModifiedDateTime for /chats/{id}/messages with
// BadRequest, so the cursor is necessarily exclusive. A message whose
// lastModifiedDateTime exactly equals the stored cursor is therefore skipped;
// the cursor carries nanosecond precision, so exact ties are vanishingly rare.
func TestListChatMessagesUsesExclusiveCursor(t *testing.T) {
	assert := assert.New(t)
	var filter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		filter = r.URL.Query().Get("$filter")
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	_, _, err := c.ListChatMessages(t.Context(), "19:x@thread.v2", "2025-01-01T00:00:00Z", 0)
	require.NoError(t, err)

	assert.Equal("lastModifiedDateTime gt 2025-01-01T00:00:00Z", filter)
}
