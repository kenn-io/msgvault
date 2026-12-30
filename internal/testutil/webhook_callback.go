package testutil

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// WebhookCallbackHooks holds dial/TLS hooks for routing HTTPS webhook callbacks
// to a local httptest TLS server while resolving to a synthetic public IP.
type WebhookCallbackHooks struct {
	LookupNetIP func(ctx context.Context, host string) ([]netip.Addr, error)
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	TLSConfig   *tls.Config
}

// NewWebhookCallbackFixture starts a local TLS webhook server that echoes
// SEP-3415 verification challenges and returns 200 OK for other callbacks.
func NewWebhookCallbackFixture(t *testing.T, publicIP string) WebhookCallbackHooks {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(body, &probe) == nil && probe.Type == "verification" {
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.MarshalWrite(w, map[string]string{"challenge": probe.Challenge}))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	transport, ok := srv.Client().Transport.(*http.Transport)
	require.True(t, ok)
	tlsCfg := transport.TLSClientConfig.Clone()
	tlsCfg.ServerName = "example.com" // httptest.NewTLSServer cert is valid for example.com & 127.0.0.1

	addr := netip.MustParseAddr(publicIP)
	return WebhookCallbackHooks{
		LookupNetIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{addr}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
		TLSConfig: tlsCfg,
	}
}
