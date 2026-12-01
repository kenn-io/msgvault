package wakeups

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested test scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested test scopes.
)

func TestWebhookSigns(t *testing.T) {
	secret := []byte("12345678901234567890123456789012")
	body := []byte(`{"hello":"world"}`)
	t.Run("signature", func(t *testing.T) {
		assert := Assert.New(t)

		var signature, id, stamp, subscription string
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, stamp, signature = r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp"), r.Header.Get("Webhook-Signature")
			subscription = r.Header.Get("X-Mcp-Subscription-Id")
			_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
		}))
		defer server.Close()
		category, status, response := testWebhookClient(t, server).request(t.Context(), "https://example.com/hook", "wk_test", "sub-1", secret, body, false)
		assert.Empty(category)
		assert.Equal(http.StatusOK, status)
		assert.Nil(response)
		assert.Equal("sub-1", subscription)
		assert.Equal("wk_test", id)
		assert.NotEmpty(stamp)
		mac := hmac.New(sha256.New, secret)
		_, err := fmt.Fprintf(mac, "%s.%s.%s", id, stamp, body)
		Require.NoError(t, err)
		assert.Equal("v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), signature)
	})
}
func TestDecodeSecretCanonical(t *testing.T) {
	key := []byte(strings.Repeat("a", 32))
	encoded := "whsec_" + base64.StdEncoding.EncodeToString(key)
	got, err := DecodeSecret(encoded)
	Require.NoError(t, err)
	Assert.Equal(t, key, got)
	for _, bad := range []string{"inline", "whsec_YQ==", encoded[:12] + "\n" + encoded[12:]} {
		_, err := DecodeSecret(bad)
		Assert.Error(t, err)
	}
}

type staticResolver []netip.Addr

func (r staticResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return r, nil
}
func testWebhookClient(t *testing.T, server *httptest.Server) webhookClient {
	t.Helper()
	transport, ok := server.Client().Transport.(*http.Transport)
	Require.True(t, ok)
	roots := transport.TLSClientConfig.Clone()
	roots.ServerName = "example.com"
	return webhookClient{timeout: time.Second, resolver: staticResolver{netip.MustParseAddr("203.0.113.1")}, roots: roots, dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
}

func TestWebhookUsesOnlyTrustedPin(t *testing.T) {
	assert := Assert.New(t)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	origin, err := url.Parse("https://example.com")
	Require.NoError(t, err)
	var dialed []string
	client := testWebhookClient(t, server)
	client.resolver = staticResolver{netip.MustParseAddr("127.0.0.1")}
	client.trustedOrigin = origin
	client.trusted = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
	client.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	// The standard httptest certificate includes example.com.
	client.roots = client.roots.Clone()
	client.roots.ServerName = "example.com"
	category, _, _ := client.request(t.Context(), "https://example.com/hook", "wk_1", "", []byte(strings.Repeat("a", 32)), []byte("{}"), false)
	assert.Empty(category)
	assert.Equal([]string{"10.0.0.5:443"}, dialed)
}

type failingResolver struct{}

func (failingResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return nil, &net.DNSError{Err: "lookup failed", Name: "example.com"}
}

func TestWebhookFailureCategories(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		client     func(*testing.T) webhookClient
	}{
		{"unsafe target", "invalid_callback", func(t *testing.T) webhookClient {
			t.Helper()
			return webhookClient{timeout: time.Second, resolver: staticResolver{netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("127.0.0.1")}}
		}},
		{"dns", "dns_error", func(t *testing.T) webhookClient {
			t.Helper()
			return webhookClient{timeout: time.Second, resolver: failingResolver{}}
		}},
		{"redirect", "http_3xx", func(t *testing.T) webhookClient {
			t.Helper()
			hits := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits++
				w.Header().Set("Location", "https://example.com/redirect")
				w.WriteHeader(http.StatusFound)
			}))
			t.Cleanup(func() { server.Close(); Assert.Equal(t, 1, hits) })
			return testWebhookClient(t, server)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client(t)
			category, _, _ := client.request(t.Context(), "https://example.com/hook", "wk_1", "", []byte(strings.Repeat("a", 32)), []byte("{}"), false)
			Assert.Equal(t, tc.want, category)
		})
	}
	t.Run("timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := webhookClient{timeout: 50 * time.Millisecond, resolver: staticResolver{netip.MustParseAddr("203.0.113.1")}, dial: func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }}
			category, _, _ := client.request(t.Context(), "https://example.com/hook", "wk_1", "", []byte(strings.Repeat("a", 32)), []byte("{}"), false)
			Assert.Equal(t, "timeout", category)
		})
	})
}

func TestVerificationEchoAndFailures(t *testing.T) {
	secret := []byte(strings.Repeat("s", 32))
	for _, mode := range []string{"echo", "mismatch", "oversize", "http error"} {
		t.Run(mode, func(t *testing.T) {
			assert := Assert.New(t)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Type      string `json:"type"`
					Challenge string `json:"challenge"`
				}
				raw, err := io.ReadAll(r.Body)
				assert.NoError(err)
				assert.NoError(json.Unmarshal(raw, &body))
				assert.Equal("verification", body.Type)
				assert.NotContains(r.Header.Get("Webhook-Id"), body.Challenge)
				assert.Equal("sub-1", r.Header.Get("X-Mcp-Subscription-Id"))
				if mode == "http error" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if mode == "mismatch" {
					body.Challenge = "wrong"
				}
				if mode == "oversize" {
					_, _ = fmt.Fprintf(w, `{"challenge":%q,"padding":%q}`, body.Challenge, strings.Repeat("x", 4097))
					return
				}
				_ = json.MarshalWrite(w, body)
			}))
			defer server.Close()
			category := testWebhookClient(t, server).verifyEventCallback(t.Context(), "https://example.com/hook", "sub-1", secret)
			switch mode {
			case "echo":
				assert.Empty(category)
			case "mismatch":
				assert.Equal("challenge_failed", category)
			case "oversize":
				assert.Equal("invalid_callback", category)
			case "http error":
				assert.Equal("http_5xx", category)
			}
		})
	}
}

// FixtureWebhookSubscription gives external integration tests the same pinned
// local TLS transport used by the wakeup engine tests.
func FixtureWebhookSubscription(t *testing.T, server *httptest.Server) Subscription {
	t.Helper()
	return Subscription{Client: testWebhookClient(t, server)}
}

func TestWebhookRotationSignsWithBothSecrets(t *testing.T) {
	current := []byte(strings.Repeat("b", 24))
	previous := []byte(strings.Repeat("a", 24))
	body := []byte(`{"fixture":true}`)
	var id, stamp, signatures string
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		id, stamp, signatures = r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp"), r.Header.Get("Webhook-Signature")
	}))
	defer server.Close()
	category, _, _ := testWebhookClient(t, server).request(t.Context(), "https://example.com/hook", "msg_fixture", "sub-1", current, body, false, previous)
	Assert.Empty(t, category)
	parts := strings.Fields(signatures)
	Require.Len(t, parts, 2)
	for i, key := range [][]byte{current, previous} {
		mac := hmac.New(sha256.New, key)
		_, err := fmt.Fprintf(mac, "%s.%s.%s", id, stamp, body)
		Require.NoError(t, err)
		Assert.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), parts[i])
	}
}

func TestVerificationLimitPerHost(t *testing.T) {
	var limit verificationLimiter
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for range 10 {
		Assert.True(t, limit.allow("example.com", now))
	}
	Assert.False(t, limit.allow("EXAMPLE.COM.", now))
	Assert.True(t, limit.allow("other.example.com", now))
	for range 10 {
		Assert.True(t, limit.allow("2001:db8::1", now))
	}
	Assert.False(t, limit.allow("2001:0db8:0:0:0:0:0:1", now))
	Assert.True(t, limit.allow("example.com", now.Add(time.Minute)))
}

func TestVerificationRateLimitDoesNotReportChallengeFailure(t *testing.T) {
	const host = "limit-fixture.example.test"
	for range 10 {
		Require.True(t, callbackVerificationLimit.allow(host, time.Now()))
	}
	Assert.Equal(t, "verification_rate_limited", VerifyEventCallback(t.Context(), "https://"+host+"/hook", "fixture", []byte(strings.Repeat("a", 24))))
}

// FixtureVerifyEventCallback exercises the production verifier through the local pinned TLS transport.
func FixtureVerifyEventCallback(ctx context.Context, t *testing.T, server *httptest.Server, endpoint, id string, secret []byte) string {
	t.Helper()
	return testWebhookClient(t, server).verifyEventCallback(ctx, endpoint, id, secret)
}
