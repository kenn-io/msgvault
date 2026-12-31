package searchhttp_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/rerank"
	"go.kenn.io/msgvault/internal/vector/visual"
)

type silentConn struct {
	*tls.Conn

	drop *atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, fmt.Errorf("write to test server: %w", err)
	}
	return n, nil
}

func TestReconnectAfterSleep(t *testing.T) {
	const endpoint = "https://example.com"
	t.Run("text", func(t *testing.T) {
		checkReconnect(t, func(t *testing.T) func() error {
			t.Helper()
			client := embed.NewClient(embed.Config{Endpoint: endpoint, Model: "test-model", Dimension: 2, MaxRetries: 1})
			return func() error {
				_, err := client.Embed(t.Context(), []string{"beach"})
				return err
			}
		})
	})
	t.Run("visual", func(t *testing.T) {
		checkReconnect(t, func(t *testing.T) func() error {
			t.Helper()
			client, err := visual.NewKitProvider("kit", endpoint+"/v1", "gemini-embedding-2", 2, "", nil, "generation")
			require.NoError(t, err)
			return func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, _, err := client.EmbedQuery(ctx, visual.QueryInput{Text: "beach"})
				return err
			}
		})
	})
	t.Run("rerank", func(t *testing.T) {
		checkReconnect(t, func(t *testing.T) func() error {
			t.Helper()
			client, err := rerank.NewCohereClient(rerank.CohereOptions{Endpoint: endpoint, Model: "test-model", Timeout: 10 * time.Second})
			require.NoError(t, err)
			return func() error {
				_, err := client.Rerank(t.Context(), rerank.Request{Query: "beach", Candidates: []string{"sand"}})
				return err
			}
		})
	})
}

func checkReconnect(t *testing.T, newRequest func(*testing.T) func() error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, 2, r.ProtoMajor)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/rerank" {
				_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":1}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[3,4]}]}`))
		}))
		server.EnableHTTP2 = true
		tr, ok := server.Client().Transport.(*http.Transport)
		require.True(t, ok, "unexpected test transport %T", server.Client().Transport)
		dial := tr.DialTLSContext
		var dials atomic.Int32
		var drop atomic.Bool
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil || dials.Add(1) != 1 {
				return conn, err
			}
			tc, ok := conn.(*tls.Conn)
			if !ok {
				_ = conn.Close()
				return nil, fmt.Errorf("expected TLS connection, got %T", conn)
			}
			if err := tc.HandshakeContext(ctx); err != nil {
				_ = tc.Close()
				return nil, fmt.Errorf("handshake with test server: %w", err)
			}
			return &silentConn{Conn: tc, drop: &drop}, nil
		}
		original := http.DefaultTransport
		http.DefaultTransport = tr
		defer func() { http.DefaultTransport = original }()
		request := newRequest(t)
		require.NoError(t, request())
		require.Equal(t, int32(1), dials.Load())

		drop.Store(true)
		time.Sleep(30 * time.Second)
		require.NoError(t, request())
		assert.Equal(t, int32(2), dials.Load())
	})
}
