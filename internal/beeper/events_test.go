package beeper

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

func TestEventURLSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		baseURL    string
		discovered string
		want       string
	}{
		{"relative-http", "http://127.0.0.1:23373", "/v1/ws", "ws://127.0.0.1:23373/v1/ws"},
		{"relative-https", "https://beeper.example.test", "/v1/ws?v=1", "wss://beeper.example.test/v1/ws?v=1"},
		{"explicit-default-port", "https://beeper.example.test:443", "wss://BEEPER.EXAMPLE.TEST/v1/ws", "wss://BEEPER.EXAMPLE.TEST/v1/ws"},
		{"ipv6-loopback", "http://[::1]:23373", "ws://[::1]:23373/events", "ws://[::1]:23373/events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEventURL(tc.baseURL, tc.discovered)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.String())
		})
	}

	for _, tc := range []struct {
		name       string
		baseURL    string
		discovered string
	}{
		{"blank", "http://127.0.0.1:23373", "   "},
		{"foreign-host", "http://127.0.0.1:23373", "ws://evil.example.test:23373/v1/ws"},
		{"protocol-relative-foreign", "http://127.0.0.1:23373", "//evil.example.test:23373/v1/ws"},
		{"different-port", "http://127.0.0.1:23373", "ws://127.0.0.1:9999/v1/ws"},
		{"scheme-downgrade", "https://beeper.example.test", "ws://beeper.example.test/v1/ws"},
		{"http-scheme", "http://127.0.0.1:23373", "http://127.0.0.1:23373/v1/ws"},
		{"userinfo-in-endpoint", "http://127.0.0.1:23373", "ws://user@127.0.0.1:23373/v1/ws"},
		{"fragment-in-endpoint", "http://127.0.0.1:23373", "/v1/ws#frag"},
		{"bad-base-scheme", "ftp://127.0.0.1:23373", "/v1/ws"},
		{"userinfo-in-base", "http://user@127.0.0.1:23373", "/v1/ws"},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			_, err := resolveEventURL(tc.baseURL, tc.discovered)
			require.ErrorIs(t, err, errEventEndpoint)
		})
	}
}

func TestEventDiscoverySecurityAndBounds(t *testing.T) {
	t.Run("rejects-redirect-without-following", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte(`{"endpoints":{"ws_events":"/v1/ws"}}`))
		}))
		t.Cleanup(target.Close)

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		t.Cleanup(origin.Close)

		c := NewClient(origin.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
		_, err := c.discoverEvents(t.Context(), "tok")
		require.ErrorIs(t, err, errEventDiscovery)
		assert.Zero(t, targetHits.Load())
	})

	t.Run("invalid-origin-never-sends-credentials", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(srv.Close)
		badURL := strings.Replace(srv.URL, "http://", "http://user:pass@", 1)
		c := NewClient(badURL, func(context.Context) (string, error) { return "secret", nil }, 100)
		_, err := c.discoverEvents(t.Context(), "secret")
		require.ErrorIs(t, err, errEventEndpoint)
		assert.Zero(t, hits.Load())
	})

	t.Run("auth-errors-and-size-boundary", func(t *testing.T) {
		var status int
		var body string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)

		for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			status = code
			body = `{}`
			_, err := c.discoverEvents(t.Context(), "tok")
			require.ErrorIs(t, err, ErrUnauthorized)
		}

		// Exact 64 KiB boundary succeeds; 64 KiB + 1 is rejected.
		prefix := `{"endpoints":{"ws_events":"/events"},"pad":"`
		suffix := `"}`
		status = http.StatusOK
		body = prefix + strings.Repeat("a", (64<<10)-len(prefix)-len(suffix)) + suffix
		got, err := c.discoverEvents(t.Context(), "tok")
		require.NoError(t, err)
		assert.Equal(t, "/events", got.Path)

		body = prefix + strings.Repeat("a", (64<<10)-len(prefix)-len(suffix)+1) + suffix
		_, err = c.discoverEvents(t.Context(), "tok")
		require.ErrorIs(t, err, errEventDiscovery)
	})
}

func TestEventEnvelopeDecode(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom([]string{"chat.upserted", "chat.deleted", "message.upserted", "message.deleted"}).Draw(rt, "type")
		seq := rapid.Uint64().Draw(rt, "seq")
		chatID := rapid.StringMatching(`[a-zA-Z0-9_-]{1,24}`).Draw(rt, "chatID")
		ids := rapid.SliceOfN(rapid.StringMatching(`[a-zA-Z0-9_-]{1,24}`), 1, 5).Draw(rt, "ids")
		raw, err := json.Marshal(map[string]any{"type": kind, "seq": seq, "chatID": chatID, "ids": ids})
		require.NoError(rt, err)
		env, err := decodeEventEnvelope(raw)
		require.NoError(rt, err)
		assert.True(rt, env.isHint())
		assert.Equal(rt, chatID, env.ChatID)
		assert.Equal(rt, ids, env.IDs)
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"invalid-json", `{`},
		{"empty-type", `{}`},
		{"missing-seq", `{"type":"message.upserted","chatID":"c1","ids":["m1"]}`},
		{"missing-chatID", `{"type":"message.upserted","seq":1,"ids":["m1"]}`},
		{"empty-ids", `{"type":"message.upserted","seq":1,"chatID":"c1","ids":[]}`},
		{"blank-id-entry", `{"type":"message.upserted","seq":1,"chatID":"c1","ids":["m1",""]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeEventEnvelope([]byte(tc.raw))
			require.ErrorIs(t, err, errEventProtocol)
		})
	}

	env, err := decodeEventEnvelope([]byte(`{"type":"future.event"}`))
	require.NoError(t, err)
	assert.False(t, env.isHint())
}

func TestEventRetryJitterBounded(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		delay := time.Duration(rapid.Int64Range(2, int64(time.Hour)).Draw(rt, "delay"))
		wait := jitterEventRetry(delay)
		assert.GreaterOrEqual(rt, wait, delay/2)
		assert.Less(rt, wait, delay)
	})
}

func FuzzEventURLOrigin(f *testing.F) {
	f.Add("http://127.0.0.1:23373", "/v1/ws")
	f.Add("https://beeper.example.test", "wss://evil.example.test/v1/ws")
	f.Add("http://127.0.0.1:23373", "//evil.example.test/v1/ws")
	f.Fuzz(func(t *testing.T, baseURL, discovered string) {
		got, err := resolveEventURL(baseURL, discovered)
		if err != nil {
			return
		}
		assert.Contains(t, []string{"ws", "wss"}, got.Scheme)
		assert.Nil(t, got.User)
		assert.Empty(t, got.Fragment)
	})
}

func FuzzEventEnvelope(f *testing.F) {
	f.Add([]byte(`{"type":"message.upserted","seq":1,"chatID":"c","ids":["1"]}`))
	f.Add([]byte(`{"type":"ready","version":1}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		env, err := decodeEventEnvelope(raw)
		if err != nil {
			return
		}
		assert.NotEmpty(t, env.Type)
		if env.isHint() {
			assert.NotNil(t, env.Seq)
			assert.NotEmpty(t, env.ChatID)
			assert.NotEmpty(t, env.IDs)
		}
	})
}
