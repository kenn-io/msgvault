package desktop

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEventTestServer(t *testing.T, wsHandler func(*websocket.Conn, *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			_, _ = w.Write([]byte(`{"endpoints":{"ws_events":"/events"}}`))
			return
		}
		if r.URL.Path != "/events" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		wsHandler(conn, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func completeTestHandshake(ctx context.Context, conn *websocket.Conn) bool {
	if conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ready","version":1}`)) != nil {
		return false
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return false
	}
	var cmd struct {
		Type      string   `json:"type"`
		RequestID string   `json:"requestID"`
		ChatIDs   []string `json:"chatIDs"`
	}
	if json.Unmarshal(raw, &cmd) != nil {
		return false
	}
	if cmd.Type != "subscriptions.set" || len(cmd.ChatIDs) != 1 || cmd.ChatIDs[0] != "*" {
		return false
	}
	ack := fmt.Sprintf(`{"type":"subscriptions.updated","requestID":%q,"chatIDs":["*"]}`, cmd.RequestID)
	return conn.Write(ctx, websocket.MessageText, []byte(ack)) == nil
}

func TestEventsHandshakeHintsAndDisconnectCatchup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wakes atomic.Int32
	subscribed := make(chan struct{}, 1)
	degraded := make(chan error, 4)

	srv := newEventTestServer(t, func(conn *websocket.Conn, r *http.Request) {
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"ready","version":1}`)); err != nil {
			return
		}
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var cmd struct {
			RequestID string `json:"requestID"`
		}
		if json.Unmarshal(raw, &cmd) != nil {
			return
		}
		// Pre-ack domain event must not wake.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"message.upserted"}`))
		// Now send matching ack.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"subscriptions.updated","requestID":%q,"chatIDs":["*"]}`, cmd.RequestID)))
		// Unknown event ignored; real hint wakes; then drop connection to trigger recovery catchup.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"future.kind"}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"message.upserted"}`))
		_ = conn.Close(websocket.StatusGoingAway, "bye")
	})

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
	opts := defaultEventWatchOptions()
	opts.wait = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	err := c.watchEvents(ctx, func() { wakes.Add(1) }, func(err error) {
		if err == nil {
			select {
			case subscribed <- struct{}{}:
			default:
			}
		} else {
			degraded <- err
		}
	}, opts)
	require.ErrorIs(t, err, context.Canceled)
	<-subscribed
	require.Error(t, <-degraded)
	// 1 (on subscribe) + 1 (message.upserted) + 1 (established connection lost) = 3.
	assert.Equal(t, int32(3), wakes.Load())
}

func TestEventsRejectsWrongReadyVersion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var subscribed, wakes atomic.Int32
	srv := newEventTestServer(t, func(conn *websocket.Conn, r *http.Request) {
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"ready","version":2}`))
		// If the client wrongly accepts version 2 and subscribes, complete the
		// subscription so the test fails loudly instead of passing on EOF.
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var cmd struct {
			RequestID string `json:"requestID"`
		}
		if json.Unmarshal(raw, &cmd) == nil {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"subscriptions.updated","requestID":%q,"chatIDs":["*"]}`, cmd.RequestID)))
			_, _, _ = conn.Read(r.Context())
		}
	})

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
	opts := defaultEventWatchOptions()
	opts.wait = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	var reportedErr error
	_ = c.watchEvents(ctx, func() { wakes.Add(1) }, func(err error) {
		if err == nil {
			subscribed.Add(1)
		} else {
			reportedErr = err
		}
	}, opts)
	require.ErrorIs(t, reportedErr, errEventProtocol)
	assert.Zero(t, subscribed.Load())
	assert.Zero(t, wakes.Load())
}

func TestEventsUpgradeRejectsRedirectAndReloadsToken(t *testing.T) {
	t.Run("upgrade-redirect-rejected", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(target.Close)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/info" {
				_, _ = w.Write([]byte(`{"endpoints":{"ws_events":"/events"}}`))
				return
			}
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
		_, err := c.eventAttempt(t.Context(), nil, nil, defaultEventWatchOptions())
		require.ErrorIs(t, err, errEventConnection)
		assert.Zero(t, targetHits.Load())
	})

	t.Run("reloads-token-on-reconnect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var mu sync.Mutex
		var seen []string
		var tokenNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/info" {
				mu.Lock()
				seen = append(seen, r.Header.Get("Authorization"))
				n := len(seen)
				mu.Unlock()
				if n == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"endpoints":{"ws_events":"/events"}}`))
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			if completeTestHandshake(r.Context(), conn) {
				cancel()
			}
		}))
		t.Cleanup(srv.Close)

		c := NewClient(srv.URL, func(context.Context) (string, error) {
			return fmt.Sprintf("tok-%d", tokenNum.Add(1)), nil
		}, 100)
		opts := defaultEventWatchOptions()
		opts.wait = func(context.Context, time.Duration) error { return nil }
		_ = c.watchEvents(ctx, nil, nil, opts)
		assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, seen)
	})
}

func TestEventsBackoffGrowsOnFlapAndResetsAfterHealthySession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var attempt atomic.Int32
	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	subscribed := make(chan struct{}, 1)
	srv := newEventTestServer(t, func(conn *websocket.Conn, r *http.Request) {
		if attempt.Add(1) == 3 {
			if completeTestHandshake(r.Context(), conn) {
				<-subscribed
				clockMu.Lock()
				fakeNow = fakeNow.Add(2 * time.Minute)
				clockMu.Unlock()
				_ = conn.Close(websocket.StatusGoingAway, "drop")
			}
			return
		}
		_ = conn.Close(websocket.StatusProtocolError, "flap")
	})

	var waits []time.Duration
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
	opts := defaultEventWatchOptions()
	opts.minRetry = 2 * time.Second
	opts.maxRetry = 16 * time.Second
	opts.healthyAfter = time.Minute
	opts.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	opts.wait = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) == 4 {
			cancel()
			return context.Canceled
		}
		return nil
	}
	_ = c.watchEvents(ctx, nil, func(err error) {
		if err == nil {
			subscribed <- struct{}{}
		}
	}, opts)
	require.Len(t, waits, 4)
	// Attempt 1 (flap): delay=2s -> wait in [1s, 2s)
	assert.GreaterOrEqual(t, waits[0], time.Second)
	assert.Less(t, waits[0], 2*time.Second)
	// Attempt 2 (flap): delay=4s -> wait in [2s, 4s)
	assert.GreaterOrEqual(t, waits[1], 2*time.Second)
	assert.Less(t, waits[1], 4*time.Second)
	// Attempt 3 (healthy 2m session): reset to minRetry=2s -> wait in [1s, 2s)
	assert.GreaterOrEqual(t, waits[2], time.Second)
	assert.Less(t, waits[2], 2*time.Second)
	// Attempt 4 (flap right after healthy reset): doubles to 4s -> wait in [2s, 4s)
	assert.GreaterOrEqual(t, waits[3], 2*time.Second)
	assert.Less(t, waits[3], 4*time.Second)
}

func TestEventsOversizedMessageAndCancelSilentPeer(t *testing.T) {
	t.Run("oversized-message-rejected", func(t *testing.T) {
		srv := newEventTestServer(t, func(conn *websocket.Conn, r *http.Request) {
			if !completeTestHandshake(r.Context(), conn) {
				return
			}
			w, err := conn.Writer(r.Context(), websocket.MessageText)
			if err != nil {
				return
			}
			_, _ = w.Write([]byte(`{"type":"message.upserted","pad":"`))
			chunk := strings.Repeat("a", 64<<10)
			for range 5 {
				_, _ = w.Write([]byte(chunk))
			}
			_, _ = w.Write([]byte(`"}`))
			_ = w.Close()
		})
		var wakes atomic.Int32
		c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
		_, err := c.eventAttempt(t.Context(), func() { wakes.Add(1) }, nil, defaultEventWatchOptions())
		require.ErrorIs(t, err, errEventConnection)
		// Exactly 2 wakes (subscribe + disconnect), never a 3rd from the oversized hint.
		assert.Equal(t, int32(2), wakes.Load())
	})

	t.Run("cancel-silent-peer-returns-promptly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		connected := make(chan struct{})
		srv := newEventTestServer(t, func(conn *websocket.Conn, r *http.Request) {
			close(connected)
			<-r.Context().Done()
			_ = conn.CloseNow()
		})
		c := NewClient(srv.URL, func(context.Context) (string, error) { return "tok", nil }, 100)
		done := make(chan error, 1)
		go func() {
			done <- c.WatchEvents(ctx, nil, nil)
		}()
		<-connected
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}
