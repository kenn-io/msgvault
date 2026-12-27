package chatwoot

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestClientListsEveryConversationUnderInstancePath(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/support/api/v1/accounts/9/conversations", r.URL.Path)
		query := r.URL.Query()
		assert.Equal("all", query.Get("status"))
		assert.Equal("all", query.Get("assignee_type"))
		assert.Equal("7", query.Get("inbox_id"))
		_, _ = io.WriteString(w, `{"data":{"payload":[{"id":42,"account_id":9,"inbox_id":7}]}}`)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL+"/support/", 9, "synthetic-token")
	require.NoError(err)
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	conversations, err := c.ListConversations(t.Context(), 2, 7, sortByCreated)
	require.NoError(err)
	require.Len(conversations, 1)
	assert.Equal(int64(42), conversations[0].ID)
}

// Remote instances must use HTTPS so the API token never crosses the network
// in clear text; loopback development instances may use HTTP.
func TestCanonicalURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"HTTPS://CHATWOOT.example.com:443/support/":  "https://chatwoot.example.com/support",
		"https://chatwoot.example.com:0443/support":  "https://chatwoot.example.com/support",
		"https://chatwoot.example.com:08443/support": "https://chatwoot.example.com:8443/support",
		"http://localhost:00080/support":             "http://localhost/support",
		"http://[::1]:03000/support":                 "http://[::1]:3000/support",
		"http://localhost:3000/support":              "http://localhost:3000/support",
		"http://127.0.0.1:3000/support":              "http://127.0.0.1:3000/support",
		"http://[::1]:3000/support":                  "http://[::1]:3000/support",
		"https://chatwoot.example.com:0":             "",
		"https://chatwoot.example.com:65536":         "",
		"http://chatwoot.example.com":                "",
		"http://192.0.2.10/support":                  "",
		"chatwoot.example.com":                       "",
		"https://secret@chatwoot.example.com":        "",
		"https://chatwoot.example.com?token=secret":  "",
		"https://chatwoot.example.com#secret":        "",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			got, err := CanonicalURL(raw)
			if want == "" {
				require.Error(err)
				assert.NotContains(err.Error(), "secret")
				return
			}
			require.NoError(err)
			assert.Equal(want, got)
		})
	}
}

func TestParseSourceIdentifier(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	for _, identifier := range []string{
		"support", "https://chatwoot.example.com/accounts/0/inboxes/7",
		"https://chatwoot.example.com/accounts/9/inboxes/0", "https://chatwoot.example.com/accounts/9/inboxes/07",
		"https://CHATWOOT.example.com/accounts/9/inboxes/7", "https://chatwoot.example.com/accounts/9/inboxes/7/extra",
	} {
		_, _, _, ok := ParseSourceIdentifier(identifier)
		assert.False(ok, identifier)
	}
	baseURL, accountID, inboxID, ok := ParseSourceIdentifier("https://chatwoot.example.com/support/accounts/9/inboxes/7")
	require.True(ok)
	assert.Equal("https://chatwoot.example.com/support", baseURL)
	assert.Equal(int64(9), accountID)
	assert.Equal(int64(7), inboxID)
}

func TestClientAPIDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits++ }))
	defer target.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/inboxes", http.StatusFound)
	}))
	defer api.Close()
	c, err := NewClient(api.URL, 9, "synthetic-token")
	require.NoError(err)
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	_, err = c.ListInboxes(t.Context())
	require.Error(err, "authenticated API requests must not redirect")
	assert.Zero(targetHits, "a redirect must not carry the API token to its target")
}

func TestClientRetriesRateLimitAndReportsNotFound(t *testing.T) {
	t.Parallel()
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, 9, "token")
	require.NoError(t, err)
	c.api.Transport = srv.Client().Transport
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	_, err = c.ListInboxes(t.Context())
	require.ErrorIs(t, err, ErrNotFound, "deleted conversations retire their saved work")
	assert.Equal(t, 2, attempts)
}

func TestListConversationsAcceptsLongNewestMessages(t *testing.T) {
	t.Parallel()
	assert, require := assert.New(t), require.New(t)
	text := strings.Repeat("x", 600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conversation := func(id int) string {
			return fmt.Sprintf(`{"id":%d,"messages":[{"id":%d,"content":%q}],"last_non_activity_message":{"id":%d,"content":%q}}`, id, id+99, text, id+99, text)
		}
		if strings.HasSuffix(r.URL.Path, "/conversations/1") {
			_, _ = io.WriteString(w, conversation(1))
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/conversations") {
			_, _ = fmt.Fprintf(w, `{"payload":[{"id":1,"content":%q}]}`, text+text)
			return
		}
		count, err := strconv.Atoi(r.URL.Query().Get("page"))
		assert.NoError(err)
		var items []string
		for id := range count {
			items = append(items, conversation(id+1))
		}
		_, _ = fmt.Fprintf(w, `{"data":{"payload":[%s]}}`, strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, 9, "synthetic-token")
	require.NoError(err)
	c.WithoutRateLimit()
	c.responseBytes, c.listingBytes = 1000, 4000

	conversations, err := c.ListConversations(t.Context(), 3, 7, sortByActivity)
	require.NoError(err)
	require.Len(conversations, 3)
	assert.Equal(int64(102), conversations[2].LastMessageID)

	conversation, err := c.GetConversation(t.Context(), 1)
	require.NoError(err)
	assert.Equal(int64(100), conversation.LastMessageID)

	_, err = c.ListConversations(t.Context(), 4, 7, sortByActivity)
	require.ErrorIs(err, ErrResponseTooLarge)
	_, err = c.ListMessages(t.Context(), 1, 0, 0)
	require.ErrorIs(err, ErrResponseTooLarge, "messages can be read in smaller ranges, so they keep the lower limit")
}

func TestClientReportsAResponseThatBreaksOff(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"payload":[`)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, 9, "synthetic-token")
	require.NoError(t, err)
	c.WithoutRateLimit()
	_, err = c.ListInboxes(t.Context())
	require.ErrorContains(t, err, "read Chatwoot API response")
}
