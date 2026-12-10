package gmail

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestWatchClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := NewClient(nil)
	c.httpClient = &http.Client{Transport: &rewriteTransport{base: server.URL, wrapped: http.DefaultTransport}}
	return c
}

func TestWatchMailboxWide(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	expiry := time.Now().Add(24 * time.Hour).Truncate(time.Millisecond)
	var requestBody map[string]any
	client := newTestWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodPost, r.Method)
		assertions.Equal("/gmail/v1/users/me/watch", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		if !assertions.NoError(err) {
			return
		}
		if !assertions.NoError(json.Unmarshal(body, &requestBody)) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"historyId":"12345","expiration":"` + strconv.FormatInt(expiry.UnixMilli(), 10) + `"}`))
	})
	result, err := client.Watch(t.Context(), "projects/example/topics/mail")
	requirements.NoError(err)
	assertions.Equal(map[string]any{"topicName": "projects/example/topics/mail"}, requestBody)
	assertions.Equal("12345", result.HistoryID)
	assertions.Equal(expiry.UnixMilli(), result.Expiration.UnixMilli())
	assertions.Equal(100, OpWatch.Cost())
}

func TestWatchRejectsInvalidResponse(t *testing.T) {
	future := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	past := strconv.FormatInt(time.Now().Add(-time.Minute).UnixMilli(), 10)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"malformed", `{`},
		{"zero-history", `{"historyId":"0","expiration":"` + future + `"}`},
		{"nonnumeric-history", `{"historyId":"abc","expiration":"` + future + `"}`},
		{"missing-expiration", `{"historyId":"7"}`},
		{"expired", `{"historyId":"7","expiration":"` + past + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestWatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := client.Watch(t.Context(), "projects/example/topics/mail")
			require.Error(t, err)
		})
	}
}

func TestWatchRejectsTopicBeforeRequest(t *testing.T) {
	future := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	var requests atomic.Int32
	client := newTestWatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"historyId":"12345","expiration":"` + future + `"}`))
	})
	for _, topic := range []string{"", "mail", "projects/example/subscriptions/mail", "projects/example/topics/mail?x=1"} {
		_, err := client.Watch(t.Context(), topic)
		require.Error(t, err)
	}
	assert.Zero(t, requests.Load(), "invalid topic resources must be rejected locally before calling Gmail")
}

func TestWatchFailureAndCancellation(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	client := newTestWatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"secret-provider-detail"}}`))
	})
	_, err := client.Watch(t.Context(), "projects/example/topics/mail")
	requirements.Error(err)
	assertions.NotContains(err.Error(), "secret-provider-detail")
	var statusErr *StatusError
	requirements.ErrorAs(err, &statusErr)
	assertions.Equal(http.StatusForbidden, statusErr.StatusCode)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.Watch(ctx, "projects/example/topics/mail")
	requirements.ErrorIs(err, context.Canceled)
}
