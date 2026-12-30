package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/promo"
)

func TestPromoClaim(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	t.Setenv(promo.OptOutEnv, "")
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{TrustedProxies: []string{"127.0.0.1/32"}}}
	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Logger: testLogger(), OperationGate: gate})
	// A page load must neither wait for a running sync nor ask it to yield.
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "scheduled sync")
	require.True(t, ok)
	t.Cleanup(release)
	claim := func(peer, host, origin, forwarded string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, promoClaimPath, nil)
		r.RemoteAddr, r.Host = peer, host
		r.Header.Set("Origin", origin)
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		return serveTelemetry(srv, r)
	}
	const local, host, own = "127.0.0.1:4242", "127.0.0.1:8080", "http://127.0.0.1:8080"

	assert.NotEqual(t, http.StatusOK, claim("192.0.2.1:4242", host, own, "").Code, "another computer")
	assert.NotEqual(t, http.StatusOK, claim(local, "mail.example.com", "http://mail.example.com", "").Code, "public host")
	assert.NotEqual(t, http.StatusOK, claim(local, host, own, "192.0.2.1").Code, "reverse proxy")
	// A trusted local proxy passes the request guard, so only the handler can
	// tell that the browser is elsewhere.
	proxied := httptest.NewRequestWithContext(t.Context(), http.MethodPost, promoClaimPath, nil)
	proxied.RemoteAddr, proxied.Host = local, host
	proxied.Header.Set("Origin", "http://127.0.0.1:5173")
	proxied.Header.Set("X-Forwarded-Proto", "http")
	proxied.Header.Set("X-Forwarded-Host", "127.0.0.1:5173")
	assert.Equal(t, http.StatusNoContent, serveTelemetry(srv, proxied).Code, "local proxy that rewrites Host")
	cfg.DisablePromo = true
	assert.Equal(t, http.StatusNoContent, claim(local, host, own, "").Code, "opted out")
	cfg.DisablePromo = false
	first := claim(local, host, own, "")
	assert.Equal(t, http.StatusOK, first.Code)
	assert.JSONEq(t, `{"text":"`+promo.Text+`","url":"`+promo.URL+`"}`, first.Body.String())
	assert.Equal(t, http.StatusNoContent, claim(local, host, own, "").Code, "already seen")
}

func TestTelemetryRouteAcceptsBetaNoticeEvents(t *testing.T) {
	srv, _ := newTelemetryTestServer(t, "")
	for _, event := range []string{"beta_notice_shown", "beta_notice_clicked"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, telemetryEventsPath,
			strings.NewReader(`{"event":"`+event+`","properties":{}}`))
		r.RemoteAddr = "127.0.0.1:4242"
		r.Header.Set("Content-Type", "application/json")
		assert.Equal(t, http.StatusAccepted, serveTelemetry(srv, r).Code, event)
	}
}
