package mcpevents

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/netguard"
)

const (
	defaultWebhookTimeout = 10 * time.Second
	maxWebhookRespBytes   = 4096
)

var errProhibitedDestination = errors.New("prohibited webhook destination")

// webhookClient sends Standard Webhooks signed HTTPS requests through a
// DNS-rebinding-safe guarded dialer.
type webhookClient struct {
	lookupNetIP func(ctx context.Context, host string) ([]netip.Addr, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
	now         func() time.Time
	httpClient  *http.Client
}

func newWebhookClient(opts ServiceOptions, now func() time.Time) *webhookClient {
	c := &webhookClient{
		lookupNetIP: opts.LookupNetIP,
		dialContext: opts.DialContext,
		now:         now,
	}
	c.httpClient = &http.Client{
		Transport: &http.Transport{
			DialContext:       c.guardedDial,
			TLSClientConfig:   opts.TLSConfig.Clone(),
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c
}

func (c *webhookClient) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal}, nil
	}
	if netguard.ProhibitedHostname(host) {
		return nil, errProhibitedDestination
	}
	lookup := c.lookupNetIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	addrs, err := lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	return addrs, nil
}

// guardedDial resolves and checks every IP against netguard at dial time,
// then dials the checked address directly so DNS rebinding cannot bypass SSRF policy.
func (c *webhookClient) guardedDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errProhibitedDestination
	}
	addrs, err := c.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(addrs, netguard.ProhibitedIP) {
		return nil, errProhibitedDestination
	}
	dial := c.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: defaultWebhookTimeout}).DialContext
	}
	var failures []error
	for i, addr := range addrs {
		attemptCtx := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok && i < len(addrs)-1 {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return nil, ctx.Err()
			}
			attemptCtx, cancel = context.WithTimeout(ctx, remaining/time.Duration(len(addrs)-i))
		}
		conn, dialErr := dial(attemptCtx, network, net.JoinHostPort(addr.Unmap().String(), port))
		cancel()
		if dialErr == nil {
			return conn, nil
		}
		failures = append(failures, dialErr)
	}
	return nil, errors.Join(failures...)
}

func signWebhook(id, timestamp string, body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", id, timestamp, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// verifyCallback performs the SEP-3415 signed verification challenge.
// Returns "" on success or a safe transport error category on failure.
func (c *webhookClient) verifyCallback(ctx context.Context, endpoint, subscriptionID string, secret []byte) string {
	var nonce [32]byte
	_, _ = rand.Read(nonce[:])
	challenge := base64.RawURLEncoding.EncodeToString(nonce[:])
	body, err := json.Marshal(struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}{Type: "verification", Challenge: challenge})
	if err != nil {
		return categoryChallengeFailed
	}
	var msgID [16]byte
	_, _ = rand.Read(msgID[:])
	webhookID := "msg_verification_" + hex.EncodeToString(msgID[:])
	category, _, response := c.post(ctx, endpoint, webhookID, subscriptionID, secret, nil, body)
	if category != "" || len(response) > maxWebhookRespBytes {
		if category != "" {
			return category
		}
		return categoryChallengeFailed
	}
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(response, &echo); err != nil || !hmac.Equal([]byte(echo.Challenge), []byte(challenge)) {
		return categoryChallengeFailed
	}
	return ""
}

func (c *webhookClient) post(ctx context.Context, endpoint, webhookID, subscriptionID string, secret, prevSecret, body []byte) (string, int, []byte) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultWebhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return categoryChallengeFailed, 0, nil
	}
	stamp := strconv.FormatInt(c.now().Unix(), 10)
	sig := signWebhook(webhookID, stamp, body, secret)
	if len(prevSecret) > 0 {
		sig += " " + signWebhook(webhookID, stamp, body, prevSecret)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "msgvault")
	req.Header.Set("Webhook-Id", webhookID)
	req.Header.Set("Webhook-Timestamp", stamp)
	req.Header.Set("Webhook-Signature", sig)
	req.Header.Set("X-Mcp-Subscription-Id", subscriptionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return classifyTransportError(err), 0, nil
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWebhookRespBytes+1))
	if readErr != nil {
		respBody = nil
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return "", resp.StatusCode, respBody
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return categoryChallengeFailed, resp.StatusCode, nil
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return "http_4xx", resp.StatusCode, nil
	default:
		return "http_5xx", resp.StatusCode, nil
	}
}

func classifyTransportError(err error) string {
	if errors.Is(err, errProhibitedDestination) {
		return categoryChallengeFailed
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Timeout() {
		return "timeout"
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return "tls_error"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "tls_error"
	}
	return "connection_refused"
}
