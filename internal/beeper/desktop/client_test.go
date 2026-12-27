package desktop

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestClientRetriesOn429(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	c.HTTPClient.Transport = srv.Client().Transport
	accounts, err := c.ListAccounts(t.Context())
	require.NoError(err)
	assert.Empty(accounts)
	assert.EqualValues(3, calls.Load())
}

func TestClientCapsOversizedRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "86400")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		}))

		c := NewClient(srv.URL, beepertest.Token, 1000)
		c.HTTPClient.Transport = srv.Client().Transport
		start := time.Now()
		accounts, err := c.ListAccounts(t.Context())
		require.NoError(err)
		assert.Empty(accounts)
		assert.EqualValues(2, calls.Load())
		assert.Equal(c.RetryAfterMax, time.Since(start),
			"provider Retry-After must be capped at retryAfterMax instead of parking for a day")
	})
}

func TestClientUnauthorizedMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	c.HTTPClient.Transport = srv.Client().Transport
	_, err := c.ListAccounts(t.Context())
	require.Error(err)
	assert.Contains(err.Error(), "add-beeper")
	assert.Contains(err.Error(), "Beeper Desktop")
}

func TestClientNotFound(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, beepertest.ExpiredAssetBody, http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	_, err := c.GetMessage(t.Context(), "!c:x", "1")
	require.Error(err)
	require.ErrorIs(err, ErrNotFound)
	assert.NotErrorIs(err, ErrAssetUnavailable)
}

func TestClientContextCancelDuringBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		c := NewClient(srv.URL, beepertest.Token, 1000)
		c.HTTPClient.Transport = srv.Client().Transport
		start := time.Now()
		_, err := c.ListAccounts(ctx)
		require.Error(err)
		require.ErrorIs(err, context.DeadlineExceeded)
		assert.Equal(100*time.Millisecond, time.Since(start), "must abort backoff on ctx cancel")
	})
}

func TestClientSendsBearerToken(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	_, err := c.ListAccounts(t.Context())
	require.NoError(err)
	assert.Equal("Bearer test-token", got)
}

func TestSearchChatsParams(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{ID: "!a:x", AccountID: "signal", Network: "Signal", Title: "A", Type: "single",
		LastActivity: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	f.AddChat(&beepertest.Chat{ID: "!b:x", AccountID: "signal", Network: "Signal", Title: "B", Type: "single",
		LastActivity: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	f.AddChat(&beepertest.Chat{ID: "!c:x", AccountID: "whatsapp", Network: "WhatsApp", Title: "C", Type: "single",
		LastActivity: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	srv := f.HTTPServer()
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	out, err := c.SearchChats(t.Context(), SearchChatsParams{
		AccountID:         "signal",
		LastActivityAfter: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(err)
	require.Len(out.Items, 1)
	assert.Equal("!a:x", out.Items[0].ID, "account and activity filters must both apply")
}

func TestListMessagesPagination(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := beepertest.New(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ch := &beepertest.Chat{ID: "!p:x", AccountID: "signal", Network: "Signal", Title: "P", Type: "single", LastActivity: base}
	for i := range 45 {
		ch.Msgs = append(ch.Msgs, beepertest.Message{
			ID: "m" + strconv.Itoa(i), SortKey: i, Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text: "msg", SenderID: "@a:x", SenderName: "A",
		})
	}
	f.AddChat(ch)
	srv := f.HTTPServer()
	defer srv.Close()

	c := NewClient(srv.URL, beepertest.Token, 1000)
	ctx := t.Context()

	// Newest page first, then walk older until the empty end-of-history page
	// (the live API's hasMore flag is not a reliable termination signal).
	var total int
	cursor, direction := "", ""
	for range 10 {
		page, err := c.ListMessagesPage(ctx, "!p:x", cursor, direction)
		require.NoError(err)
		if len(page.Items) == 0 {
			assert.Empty(page.OldestCursor, "empty page carries null cursors")
			break
		}
		total += len(page.Items)
		cursor, direction = page.OldestCursor, "before"
	}
	assert.Equal(45, total)

	// Walk newer from a mid-chat cursor: the page advances exclusively.
	after, err := c.ListMessagesPage(ctx, "!p:x", "20", "after")
	require.NoError(err)
	assert.Len(after.Items, 20)
}

type assetResponse struct {
	status     int
	retryAfter string
	body       string
}

// assetServer serves responses in order, repeating the last one, and counts
// requests.
func assetServer(t *testing.T, responses ...assetResponse) (*Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1))
		resp := responses[min(n, len(responses))-1]
		if resp.retryAfter != "" {
			w.Header().Set("Retry-After", resp.retryAfter)
		}
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, beepertest.Token, 10000)
	c.HTTPClient.Transport = srv.Client().Transport
	c.RetryAfterMax = time.Millisecond
	return c, &calls
}

// TestGetAssetBytesClassification covers the asset outcomes: the two
// phrase-table sentinels and their precedence, a bare 404, statuses that win
// over the phrase table, transient retries, and unhandled 4xx statuses.
func TestGetAssetBytesClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		responses   []assetResponse
		wantCalls   int32
		wantOK      bool
		wantData    string
		unavailable bool
		notFound    bool
		bare404     bool // ErrNotFound: an ordinary failure, not an asset sentinel
		permanent   bool // no sentinel: falls through like any other 4xx
	}{
		{
			name:        "definitive phrase on a 5xx is not retried",
			responses:   []assetResponse{{status: http.StatusInternalServerError, body: beepertest.ExpiredAssetBody}},
			wantCalls:   1,
			unavailable: true,
		},
		{
			name:        "definitive phrase on a client error",
			responses:   []assetResponse{{status: http.StatusBadRequest, body: "MEDIA IS NO LONGER AVAILABLE"}},
			wantCalls:   1,
			unavailable: true,
		},
		{
			name:        "instagram expired media wrapped in a 502",
			responses:   []assetResponse{{status: http.StatusBadGateway, body: `{"message":"Failed to download asset: Transfer failed for mxc://example.test/a: downloadFileWithParams failed: Media no longer exists","code":"SERVE_ASSET_ERROR"}`}},
			wantCalls:   1,
			unavailable: true,
		},
		{
			name:        "definitive phrase wins over a bare 404",
			responses:   []assetResponse{{status: http.StatusNotFound, body: beepertest.ExpiredAssetBody}},
			wantCalls:   1,
			unavailable: true,
		},
		{
			name:      "bare 404 with no phrase is an ordinary not-found",
			responses: []assetResponse{{status: http.StatusNotFound}},
			wantCalls: 1,
			bare404:   true,
		},
		{
			name:      "telegram bridge not-found wrapped in a 502",
			responses: []assetResponse{{status: 502, body: `{"message":"Failed to download asset: Transfer failed for mxc://example.test/a downloadFileWithParams failed: Media not found","code":"SERVE_ASSET_ERROR"}`}},
			wantCalls: 1,
			notFound:  true,
		},
		{
			name:      "matrix bridge M_NOT_FOUND wrapped in a 502",
			responses: []assetResponse{{status: 502, body: `{"message":"Failed to download asset: Transfer failed for mxc://example.test/a downloadFileWithParams failed: failed to download file: M_NOT_FOUND (HTTP 404): ","code":"SERVE_ASSET_ERROR"}`}},
			wantCalls: 1,
			notFound:  true,
		},
		{
			name:      "instagram bridge HTTP 404 wrapped in a 502",
			responses: []assetResponse{{status: 502, body: `{"message":"Failed to download asset: Transfer failed for mxc://example.test/a downloadFileWithParams failed: failed to download file: HTTP 404","code":"SERVE_ASSET_ERROR"}`}},
			wantCalls: 1,
			notFound:  true,
		},
		{
			name:      "not-found phrase match is case-insensitive",
			responses: []assetResponse{{status: 502, body: "mEdIa NoT fOuNd"}},
			wantCalls: 1,
			notFound:  true,
		},
		{
			name: "a not-found preceded by a transient failure in the same call is not a clean not-found",
			responses: []assetResponse{
				{status: 500},
				{status: 502, body: "M_NOT_FOUND"},
				{status: 200},
			},
			wantCalls: 2,
			// Neither sentinel: a transient failure happened earlier in
			// this same call, so the cross-run confirmation policy must
			// not treat this as a clean repeat; it's an ordinary failure.
		},
		{
			name:        "both phrases in one body resolve to the definitive one",
			responses:   []assetResponse{{status: 502, body: "Media not found: Media is no longer available"}},
			wantCalls:   1,
			unavailable: true,
		},
		{
			name:      "a successful body is never scanned",
			responses: []assetResponse{{status: 200, body: "Media not found"}},
			wantCalls: 1,
			wantOK:    true,
			wantData:  "Media not found",
		},
		{
			name:      "401 wins over a not-found phrase",
			responses: []assetResponse{{status: 401, body: "Media not found"}},
			wantCalls: 1,
			permanent: true,
		},
		{
			name:      "429 wins over a not-found phrase",
			responses: []assetResponse{{status: 429, body: "Media not found"}},
			wantCalls: 3,
		},
		{
			name:      "403 with no matching phrase falls through like any unhandled status",
			responses: []assetResponse{{status: 403, body: "access denied"}},
			wantCalls: 1,
			permanent: true,
		},
		{
			name: "throttling is transient whatever its body says",
			responses: []assetResponse{
				{status: http.StatusTooManyRequests, body: beepertest.ExpiredAssetBody},
				{status: http.StatusTooManyRequests, body: beepertest.ExpiredAssetBody},
				{status: http.StatusOK, body: "bytes"},
			},
			wantCalls: 3,
			wantOK:    true,
			wantData:  "bytes",
		},
		{
			name:      "throttling is transient but bounded",
			responses: []assetResponse{{status: http.StatusTooManyRequests, retryAfter: "0"}},
			wantCalls: 3,
		},
		{
			name:      "unknown server errors are capped",
			responses: []assetResponse{{status: http.StatusInternalServerError, body: `{"message":"boom"}`}},
			wantCalls: 3,
		},
		{
			name:      "server Retry-After counts toward the cap",
			responses: []assetResponse{{status: http.StatusServiceUnavailable, retryAfter: "0"}},
			wantCalls: 3,
		},
		{
			name: "throttling counts toward the asset retry cap",
			responses: []assetResponse{
				{status: http.StatusInternalServerError},
				{status: http.StatusTooManyRequests},
				{status: http.StatusTooManyRequests},
				{status: http.StatusInternalServerError},
				{status: http.StatusOK, body: "bytes"},
			},
			wantCalls: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			c, calls := assetServer(t, tt.responses...)
			data, err := c.GetAssetBytes(t.Context(), "mxc://example.test/a", 1<<20)
			assert.Equal(tt.wantCalls, calls.Load())
			if tt.wantOK {
				require.NoError(err)
				if tt.wantData != "" {
					assert.Equal(tt.wantData, string(data))
				}
				return
			}
			require.Error(err)
			assert.Equal(tt.unavailable, errors.Is(err, ErrAssetUnavailable), "error: %v", err)
			assert.Equal(tt.notFound, errors.Is(err, ErrAssetNotFound), "error: %v", err)
			assert.Equal(tt.bare404, errors.Is(err, ErrNotFound), "error: %v", err)
			if tt.permanent {
				require.ErrorIs(err, ErrPermanentResponse)
			}
			require.NotErrorIs(err, ErrAssetTooLarge)
		})
	}
}

func TestGetAssetBytesLargeErrorBodyIsNotSizeCap(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	body := beepertest.ExpiredAssetBody + strings.Repeat(" ", 2048)
	c, calls := assetServer(t, assetResponse{status: http.StatusInternalServerError, body: body})
	_, err := c.GetAssetBytes(t.Context(), "mxc://example.test/a", 16)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAssetTooLarge, "an error body is not the asset")
	require.ErrorIs(t, err, ErrAssetUnavailable)
	assert.EqualValues(1, calls.Load())
}

func TestClientPermanentPhraseIgnoredOffAssets(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	c, calls := assetServer(t,
		assetResponse{status: http.StatusInternalServerError, body: beepertest.ExpiredAssetBody},
		assetResponse{status: http.StatusOK, body: `[]`},
	)
	accounts, err := c.ListAccounts(t.Context())
	require.NoError(t, err)
	assert.Empty(accounts)
	assert.EqualValues(2, calls.Load())
}

func TestClientDoesNotSleepAfterFinalAttempt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		c := NewClient(srv.URL, beepertest.Token, 10000)
		c.HTTPClient.Transport = srv.Client().Transport
		start := time.Now()
		_, err := c.GetAssetBytes(t.Context(), "mxc://example.test/a", 1<<20)
		require.Error(t, err)
		assert.EqualValues(3, calls.Load())
		// Exponential backoff sleeps 1s after attempt 0 and 2s after attempt 1
		// (3s total); sleeping after the final attempt would add another 4s.
		assert.Equal(3*time.Second, time.Since(start))
	})
}

type jsonTransport struct {
	body   *strings.Reader
	length int64
}

func (j *jsonTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, ContentLength: j.length, Body: io.NopCloser(j.body), Request: r}, nil
}

func TestClientStopsReadingLargeJSON(t *testing.T) {
	const message = `{"id":"1","text":"0123456789"}`
	const size = int64(len(message))
	for name, tc := range map[string]struct {
		body            string
		length, maxRead int64
		tooLarge        bool
	}{
		"at the limit":          {message, size, size, false},
		"too long, with length": {message + strings.Repeat(" ", 100), size + 100, 0, true},
		"too long, chunked":     {message + strings.Repeat(" ", 100), -1, size + 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			transport := &jsonTransport{body: strings.NewReader(tc.body), length: tc.length}
			c := NewClient("http://beeper.example.test", beepertest.Token, 1000)
			c.HTTPClient.Transport = transport
			c.maxJSONBytes = size
			_, err := c.GetMessage(t.Context(), "!c:x", "1")
			if tc.tooLarge {
				require.ErrorIs(t, err, errResponseTooLarge)
				require.NotErrorIs(t, err, ErrAssetTooLarge)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.maxRead, int64(len(tc.body)-transport.body.Len()), "bytes read")
		})
	}
}

func TestClientClosedDesktopHint(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		srv := httptest.NewServer(nil)
		srv.Close()
		_, err := NewClient(srv.URL, beepertest.Token, 1000).ListAccounts(t.Context())
		require.ErrorContains(t, err, "is Beeper Desktop running?")
		var hint interface{ Hint() string }
		require.ErrorAs(t, err, &hint)
		assert.Equal(t, "open Beeper Desktop; if it's already open, check [beeper].url in config.toml", hint.Hint())
	})
	t.Run("timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}))
			c := NewClient(srv.URL, beepertest.Token, 1000)
			c.HTTPClient.Transport = srv.Client().Transport
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := c.ListAccounts(ctx)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			var hint interface{ Hint() string }
			assert.NotErrorAs(t, err, &hint)
		})
	})
}
