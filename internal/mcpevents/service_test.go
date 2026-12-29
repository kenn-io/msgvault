package mcpevents

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

const (
	testCallbackHost = "hooks.example.com"
	testCallbackURL  = "https://hooks.example.com/events"
	testCallbackIP   = "198.51.100.10"
)

func testSecret(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(raw)
}

func openTestArchive(t *testing.T) (*store.Store, int64, int64) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Project updates")
	require.NoError(t, err)
	return st, src.ID, convID
}

// deterministicSQLiteStore wraps a real SQLite store so each inserted test message
// gets a strictly monotonic historical content_changed_at watermark below SQLite's
// wall clock, eliminating same-millisecond CommitBound flakes without sleeping.
type deterministicSQLiteStore struct {
	*store.Store

	watermark time.Time
}

func newDeterministicSQLiteStore(st *store.Store) *deterministicSQLiteStore {
	return &deterministicSQLiteStore{
		Store:     st,
		watermark: time.Date(2000, 1, 1, 0, 0, 1, 0, time.UTC),
	}
}

func (d *deterministicSQLiteStore) ListChangedMessages(ctx context.Context, cursor store.ChangedMessagesCursor, limit int) (store.ChangedMessagePage, error) {
	page, err := d.Store.ListChangedMessages(ctx, cursor, limit)
	if err != nil {
		return page, err
	}
	page.CompleteThrough = d.watermark
	page.ServerTime = d.watermark
	return page, nil
}

func (d *deterministicSQLiteStore) insertMessage(t *testing.T, sourceID, convID int64, sourceMsgID string, sentAt time.Time, isFromMe bool) int64 {
	t.Helper()
	msgID, err := d.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        sourceID,
		SourceMessageID: sourceMsgID,
		MessageType:     "email",
		Subject:         sqlNullString("Sensitive subject " + sourceMsgID),
		Snippet:         sqlNullString("Sensitive snippet " + sourceMsgID),
		SentAt:          sqlNullTime(sentAt),
		ReceivedAt:      sqlNullTime(sentAt),
		IsFromMe:        isFromMe,
	})
	require.NoError(t, err)
	if isFromMe {
		sent, err := d.EnsureLabel(t.Context(), sourceID, "SENT", "Sent", "system")
		require.NoError(t, err)
		require.NoError(t, d.LinkMessageLabel(t.Context(), msgID, sent))
	}
	_, err = d.DB().ExecContext(
		t.Context(),
		`UPDATE messages SET content_changed_at = ? WHERE id = ?`,
		d.watermark.UTC().Format(store.SQLiteTimestampLayout),
		msgID,
	)
	require.NoError(t, err)
	d.watermark = d.watermark.Add(time.Second)
	return msgID
}

type recordedWebhook struct {
	headers http.Header
	body    []byte
}

type webhookHarness struct {
	server *httptest.Server

	mu            sync.Mutex
	requests      []recordedWebhook
	nextStatus    int
	failChallenge bool
	redirectTo    string
	onVerify      func()
}

func newWebhookHarness(t *testing.T) *webhookHarness {
	t.Helper()
	h := &webhookHarness{nextStatus: http.StatusOK}
	h.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		h.requests = append(h.requests, recordedWebhook{headers: r.Header.Clone(), body: body})
		status := h.nextStatus
		failChallenge := h.failChallenge
		redirectTo := h.redirectTo
		onVerify := h.onVerify
		h.mu.Unlock()

		if redirectTo != "" {
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(body, &probe) == nil && probe.Type == "verification" {
			if onVerify != nil {
				onVerify()
			}
			if failChallenge {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"challenge":"wrong"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if status >= 200 && status < 300 {
				assert.NoError(t, json.MarshalWrite(w, map[string]string{"challenge": probe.Challenge}))
			}
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *webhookHarness) setStatus(code int) {
	h.mu.Lock()
	h.nextStatus = code
	h.mu.Unlock()
}

func (h *webhookHarness) received() []recordedWebhook {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedWebhook, len(h.requests))
	copy(out, h.requests)
	return out
}

func (h *webhookHarness) serviceOptions(t *testing.T, st Store, statePath string, now func() time.Time) ServiceOptions {
	t.Helper()
	transport, ok := h.server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	tlsCfg := transport.TLSClientConfig.Clone()
	tlsCfg.ServerName = "example.com" // httptest.NewTLSServer cert is valid for example.com & 127.0.0.1
	return ServiceOptions{
		StatePath: statePath,
		Store:     st,
		Now:       now,
		LookupNetIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(testCallbackIP)}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, h.server.Listener.Addr().String())
		},
		TLSConfig: tlsCfg,
	}
}

func subscribeReq(convID int64, secret string, ttlMs ...int64) MCPEventsSubscribeRequest {
	req := MCPEventsSubscribeRequest{
		Name:      EventName,
		Arguments: MCPEventsArguments{ConversationID: convID},
		Delivery:  MCPEventsDelivery{Mode: "webhook", URL: testCallbackURL, Secret: secret},
	}
	if len(ttlMs) > 0 {
		ttl := ttlMs[0]
		req.TTLMs = &ttl
	}
	return req
}

func requireEventError(t *testing.T, err error, wantStatus int, wantReason ...string) {
	t.Helper()
	eventErr, ok := errors.AsType[*Error](err)
	require.True(t, ok, "expected *Error, got %T (%v)", err, err)
	assert.Equal(t, wantStatus, eventErr.Status)
	if len(wantReason) > 0 {
		assert.Equal(t, wantReason[0], eventErr.Reason)
	}
}

func verifySignature(t *testing.T, rec recordedWebhook, whsec string) bool {
	t.Helper()
	encoded, ok := strings.CutPrefix(whsec, "whsec_")
	require.True(t, ok, "expected whsec_ prefix in fixture secret")
	secret, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	id := rec.headers.Get("Webhook-Id")
	ts := rec.headers.Get("Webhook-Timestamp")
	require.NotEmpty(t, id)
	require.NotEmpty(t, ts)
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", id, ts, rec.body)
	want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for token := range strings.FieldsSeq(rec.headers.Get("Webhook-Signature")) {
		if hmac.Equal([]byte(token), []byte(want)) {
			return true
		}
	}
	return false
}

func TestValidationRejectsUnsafeCallbacksAndMalformedRequests(t *testing.T) {
	validSecret := testSecret(1)

	t.Run("callback URLs", func(t *testing.T) {
		validURLs := []string{
			"https://hooks.example.com/events",
			"https://hooks.example.com:8443/events",
			"https://hooks.example.com:10000/funnel/hook",
			"https://198.51.100.10/events",
		}
		for _, u := range validURLs {
			require.NoError(t, ValidateCallbackURL(u), "expected valid URL: %s", u)
		}

		rejected := []string{
			"http://hooks.example.com/events",
			"https://user:pass@hooks.example.com/events",
			"https://hooks.example.com/events#frag",
			"https://hooks.example.com/events#",
			"https://localhost/events",
			"https://nas.local/events",
			"https://service.internal/events",
			"https://intranet/events",
			"https://2130706433/events",
			"https://127.0.0.1/events",
			"https://10.0.0.1/events",
			"https://169.254.169.254/latest/meta-data",
			"https://[::1]/events",
			"https://[fc00::1]/events",
			"https://hooks.example.com:0/events",
			"https://hooks.example.com:99999/events",
			"https://hooks.example.com/" + strings.Repeat("a", maxCallbackURLLen),
		}
		for _, u := range rejected {
			require.Error(t, ValidateCallbackURL(u), "expected rejected URL: %s", u)
		}
	})

	t.Run("secrets", func(t *testing.T) {
		_, err := DecodeSecret(validSecret)
		require.NoError(t, err)

		for _, bad := range []string{
			"",
			"secret_without_prefix",
			"whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 16)), // too short (<24)
			"whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 65)), // too long (>64)
			"whsec_not-valid-base64!!!",
		} {
			_, err := DecodeSecret(bad)
			require.Error(t, err, "expected rejected secret: %q", bad)
		}
	})

	t.Run("decode and validate subscribe errors", func(t *testing.T) {
		cases := []struct {
			name   string
			raw    string
			status int
			reason string
		}{
			{"unknown field", `{"name":"msgvault.messages.changed","arguments":{"conversation_id":1},"delivery":{"mode":"webhook","url":"https://hooks.example.com/e","secret":"` + validSecret + `"},"extra":true}`, http.StatusBadRequest, "invalid_params"},
			{"wrong event name", `{"name":"other.event","arguments":{"conversation_id":1},"delivery":{"mode":"webhook","url":"https://hooks.example.com/e","secret":"` + validSecret + `"}}`, http.StatusNotFound, "event"},
			{"missing conversation_id", `{"name":"msgvault.messages.changed","arguments":{},"delivery":{"mode":"webhook","url":"https://hooks.example.com/e","secret":"` + validSecret + `"}}`, http.StatusBadRequest, "invalid_arguments"},
			{"missing mode", `{"name":"msgvault.messages.changed","arguments":{"conversation_id":1},"delivery":{"url":"https://hooks.example.com/e","secret":"` + validSecret + `"}}`, http.StatusBadRequest, "invalid_delivery"},
			{"unsupported mode", `{"name":"msgvault.messages.changed","arguments":{"conversation_id":1},"delivery":{"mode":"stream","url":"https://hooks.example.com/e","secret":"` + validSecret + `"}}`, http.StatusBadRequest, "unsupported_delivery"},
			{"non-positive ttl", `{"name":"msgvault.messages.changed","arguments":{"conversation_id":1},"delivery":{"mode":"webhook","url":"https://hooks.example.com/e","secret":"` + validSecret + `"},"ttlMs":0}`, http.StatusBadRequest, "invalid_ttl"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := Decode[MCPEventsSubscribeRequest]([]byte(tc.raw))
				if err == nil {
					_, _, err = validateSubscribe(req)
				}
				requireEventError(t, err, tc.status, tc.reason)
			})
		}
	})

	t.Run("TTL clamping", func(t *testing.T) {
		d, err := clampTTL(nil)
		require.NoError(t, err)
		assert.Equal(t, 24*time.Hour, d)

		d, err = clampTTL(new(MaxTTLMs))
		require.NoError(t, err)
		assert.Equal(t, 30*24*time.Hour, d)

		d, err = clampTTL(new(int64(1000)))
		require.NoError(t, err)
		assert.Equal(t, 60*time.Second, d)

		d, err = clampTTL(new(int64((90 * 24 * time.Hour) / time.Millisecond)))
		require.NoError(t, err)
		assert.Equal(t, 30*24*time.Hour, d)

		_, err = clampTTL(new(int64(0)))
		requireEventError(t, err, http.StatusBadRequest, "invalid_ttl")
	})
}

func TestDNSRebindingAndRedirectRejected(t *testing.T) {
	st, _, convID := openTestArchive(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	t.Run("prohibited resolved IP never dials", func(t *testing.T) {
		var dialed atomic.Bool
		svc, err := NewService(ServiceOptions{
			StatePath: filepath.Join(t.TempDir(), "mcp-events.json"),
			Store:     st,
			Now:       func() time.Time { return now },
			LookupNetIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
				// Mix a public IP with a private IP: must still reject fail-closed.
				return []netip.Addr{
					netip.MustParseAddr(testCallbackIP),
					netip.MustParseAddr("10.0.0.5"),
				}, nil
			},
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				dialed.Store(true)
				return nil, net.ErrClosed
			},
		})
		require.NoError(t, err)

		_, err = svc.Subscribe(t.Context(), subscribeReq(convID, testSecret(2)))
		requireEventError(t, err, http.StatusBadGateway)
		assert.False(t, dialed.Load(), "prohibited DNS result must never dial")
	})

	t.Run("redirect refused", func(t *testing.T) {
		h := newWebhookHarness(t)
		h.redirectTo = "https://other.example.com/steal"
		svc, err := NewService(h.serviceOptions(t, st, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return now }))
		require.NoError(t, err)

		_, err = svc.Subscribe(t.Context(), subscribeReq(convID, testSecret(3)))
		requireEventError(t, err, http.StatusBadGateway)
		assert.Len(t, h.received(), 1)
	})
}

func TestSubscribeDeliveryFilteringRotationRetryAndRestart(t *testing.T) {
	rawStore, srcID, convID := openTestArchive(t)
	st := newDeterministicSQLiteStore(rawStore)
	otherConvID, err := st.EnsureConversation(t.Context(), srcID, "thread-2", "Unwatched")
	require.NoError(t, err)

	clock := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }

	// Seed pre-existing history before subscription: must stay silent.
	st.insertMessage(t, srcID, convID, "pre-existing", clock.Add(-time.Minute), false)

	h := newWebhookHarness(t)
	// Nest state file inside a nonexistent tokens directory to verify SecureMkdirAll creates it.
	statePath := filepath.Join(t.TempDir(), "missing-tokens-dir", "mcp-events.json")
	svc, err := NewService(h.serviceOptions(t, st, statePath, now))
	require.NoError(t, err)

	secret1 := testSecret(10)

	// Unknown conversation fails with NotFound before any outbound challenge.
	_, err = svc.Subscribe(t.Context(), subscribeReq(999999, secret1))
	requireEventError(t, err, http.StatusNotFound, "conversation")
	assert.Empty(t, h.received())

	// Failed challenge rejects subscription.
	h.failChallenge = true
	_, err = svc.Subscribe(t.Context(), subscribeReq(convID, secret1))
	requireEventError(t, err, http.StatusBadGateway, "challenge_failed")
	h.failChallenge = false

	// Successful subscribe runs challenge and persists 0600 state file.
	subRes, err := svc.Subscribe(t.Context(), subscribeReq(convID, secret1))
	require.NoError(t, err)
	assert.NotEmpty(t, subRes.ID)
	assert.Equal(t, clock.Add(24*time.Hour), subRes.RefreshBefore)
	reqs := h.received()
	require.Len(t, reqs, 2)
	assert.True(t, verifySignature(t, reqs[1], secret1))
	assert.Equal(t, subRes.ID, reqs[1].headers.Get("X-Mcp-Subscription-Id"))
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(statePath)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Pass immediately after subscribe must stay silent for pre-existing message.
	require.NoError(t, svc.RunPass(t.Context()))
	assert.Len(t, h.received(), 2)

	// Unwatched conversation, owner-sent message, and old historical import (>72h) stay silent.
	st.insertMessage(t, srcID, otherConvID, "other-conv", clock, false)
	st.insertMessage(t, srcID, convID, "from-owner", clock, true)
	st.insertMessage(t, srcID, convID, "old-import", clock.Add(-96*time.Hour), false)
	require.NoError(t, svc.RunPass(t.Context()))
	assert.Len(t, h.received(), 2)

	// New live incoming message triggers one signed, content-free ping.
	st.insertMessage(t, srcID, convID, "live-1", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 3)
	ping := reqs[2]
	assert.True(t, verifySignature(t, ping, secret1))
	assert.NotContains(t, string(ping.body), "Sensitive subject")
	assert.NotContains(t, string(ping.body), "Sensitive snippet")
	var payload struct {
		EventID string            `json:"eventId"`
		Name    string            `json:"name"`
		Data    map[string]string `json:"data"`
		Cursor  *string           `json:"cursor"`
	}
	require.NoError(t, json.Unmarshal(ping.body, &payload))
	assert.Equal(t, EventName, payload.Name)
	assert.Equal(t, subRes.ID, payload.Data["subscription_id"])
	assert.Nil(t, payload.Cursor)
	assert.True(t, strings.HasPrefix(payload.EventID, "evt_"))

	// Refresh rotates secret without re-challenging; next ping carries BOTH signatures during 60s grace.
	secret2 := testSecret(20)
	refreshed, err := svc.Subscribe(t.Context(), subscribeReq(convID, secret2, (2*time.Hour).Milliseconds()))
	require.NoError(t, err)
	assert.Equal(t, subRes.ID, refreshed.ID)
	assert.Equal(t, clock.Add(2*time.Hour), refreshed.RefreshBefore)
	assert.Len(t, h.received(), 3, "refresh must not re-challenge")

	st.insertMessage(t, srcID, convID, "live-2", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 4)
	assert.True(t, verifySignature(t, reqs[3], secret2), "must sign with new secret")
	assert.True(t, verifySignature(t, reqs[3], secret1), "must keep previous secret during 60s grace")

	// After 60s grace window, old signature disappears.
	clock = clock.Add(61 * time.Second)
	st.insertMessage(t, srcID, convID, "live-3", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 5)
	assert.True(t, verifySignature(t, reqs[4], secret2))
	assert.False(t, verifySignature(t, reqs[4], secret1))

	// Transient 500 retries with the same Webhook-Id after 30s backoff, and coalesces new arrivals into one follow-up ping.
	h.setStatus(http.StatusInternalServerError)
	st.insertMessage(t, srcID, convID, "live-4", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 6)
	firstWebhookID := reqs[5].headers.Get("Webhook-Id")
	svc.mu.Lock()
	subState := svc.subs[subRes.ID]
	require.NotNil(t, subState)
	assert.Equal(t, 1, subState.failures)
	assert.NotNil(t, subState.pending)
	svc.mu.Unlock()

	// Arrival during backoff marks dirty; still respects backoff before 30s.
	st.insertMessage(t, srcID, convID, "live-5", clock, false)
	clock = clock.Add(15 * time.Second)
	require.NoError(t, svc.RunPass(t.Context()))
	assert.Len(t, h.received(), 6, "must wait for 30s backoff")

	// After 30s, retry succeeds with same Webhook-Id, then next pass delivers the coalesced follow-up ping.
	h.setStatus(http.StatusOK)
	clock = clock.Add(16 * time.Second)
	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 7)
	assert.Equal(t, firstWebhookID, reqs[6].headers.Get("Webhook-Id"))

	require.NoError(t, svc.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 8, "coalesced dirty ping must fire after recovery")
	assert.NotEqual(t, firstWebhookID, reqs[7].headers.Get("Webhook-Id"))

	// 410 and 413 drop that single ping while keeping subscription active.
	h.setStatus(http.StatusGone)
	st.insertMessage(t, srcID, convID, "live-6", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	require.Len(t, h.received(), 9)
	h.setStatus(http.StatusRequestEntityTooLarge)
	st.insertMessage(t, srcID, convID, "live-7", clock, false)
	require.NoError(t, svc.RunPass(t.Context()))
	require.Len(t, h.received(), 10)
	h.setStatus(http.StatusOK)
	clock = clock.Add(time.Minute)
	require.NoError(t, svc.RunPass(t.Context()))
	assert.Len(t, h.received(), 10, "410 and 413 must drop the single ping instead of retrying it")

	// Restarting service reloads persisted subscription and emits one startup ping.
	restarted, err := NewService(h.serviceOptions(t, st, statePath, now))
	require.NoError(t, err)
	restarted.mu.Lock()
	require.Len(t, restarted.subs, 1)
	restarted.mu.Unlock()
	require.NoError(t, restarted.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 11, "restart must emit one startup ping")
	assert.True(t, verifySignature(t, reqs[10], secret2))

	// Unsubscribe is idempotent and removes subscription.
	unsubReq := MCPEventsUnsubscribeRequest{
		Name:      EventName,
		Arguments: MCPEventsArguments{ConversationID: convID},
		Delivery:  MCPEventsDelivery{Mode: "webhook", URL: testCallbackURL},
	}
	require.NoError(t, restarted.Unsubscribe(t.Context(), unsubReq))
	require.NoError(t, restarted.Unsubscribe(t.Context(), unsubReq))
	restarted.mu.Lock()
	assert.Empty(t, restarted.subs)
	restarted.mu.Unlock()
}

func TestSubscriptionCapAndVerificationRateLimit(t *testing.T) {
	st, srcID, conv1 := openTestArchive(t)
	conv2, err := st.EnsureConversation(t.Context(), srcID, "thread-2", "Second")
	require.NoError(t, err)
	conv3, err := st.EnsureConversation(t.Context(), srcID, "thread-3", "Third")
	require.NoError(t, err)

	h := newWebhookHarness(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	svc, err := NewService(h.serviceOptions(t, st, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return now }))
	require.NoError(t, err)
	svc.maxSubs = 2

	for _, cid := range []int64{conv1, conv2} {
		_, err = svc.Subscribe(t.Context(), subscribeReq(cid, testSecret(5)))
		require.NoError(t, err)
	}

	_, err = svc.Subscribe(t.Context(), subscribeReq(conv3, testSecret(5)))
	requireEventError(t, err, http.StatusTooManyRequests, "subscriptions")

	// Verification rate limit rejects when bucket is exhausted.
	svc.maxSubs = 10
	svc.verifyLimiter = rate.NewLimiter(rate.Every(time.Hour), 0)
	_, err = svc.Subscribe(t.Context(), subscribeReq(conv3, testSecret(5)))
	requireEventError(t, err, http.StatusTooManyRequests, "verification")
}

func TestRunLoopStopsCleanlyOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, _, _ := openTestArchive(t)
		svc, err := NewService(ServiceOptions{
			StatePath: filepath.Join(t.TempDir(), "mcp-events.json"),
			Store:     st,
		})
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.Run(ctx, 15*time.Second)
		}()
		synctest.Wait()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		cancel()
		<-done
	})
}

type fakeChangeStore struct {
	mu              sync.Mutex
	completeThrough time.Time
	serverTime      time.Time
	messages        []store.ChangedMessage
	listErr         error
}

func (f *fakeChangeStore) ConversationExistsContext(_ context.Context, _ int64) (bool, error) {
	return true, nil
}

func (f *fakeChangeStore) ListChangedMessages(_ context.Context, cursor store.ChangedMessagesCursor, limit int) (store.ChangedMessagePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return store.ChangedMessagePage{}, f.listErr
	}
	if cursor.At().IsZero() && limit == 1 {
		return store.ChangedMessagePage{
			ServerTime:      f.serverTime,
			CompleteThrough: f.completeThrough,
		}, nil
	}
	var out []store.ChangedMessage
	afterID, hasAfter := cursor.AfterID()
	for _, msg := range f.messages {
		if msg.ContentChangedAt.Before(cursor.At()) {
			continue
		}
		if hasAfter && msg.ContentChangedAt.Equal(cursor.At()) && msg.ID <= afterID {
			continue
		}
		if !f.completeThrough.IsZero() && !msg.ContentChangedAt.Before(f.completeThrough) {
			continue
		}
		out = append(out, msg)
		if len(out) >= limit {
			break
		}
	}
	return store.ChangedMessagePage{
		Messages:        out,
		ServerTime:      f.serverTime,
		CompleteThrough: f.completeThrough,
	}, nil
}

func (f *fakeChangeStore) advance(at time.Time, msgs ...store.ChangedMessage) {
	f.mu.Lock()
	f.messages = append(f.messages, msgs...)
	f.completeThrough = at
	f.serverTime = at
	f.mu.Unlock()
}

func TestSecondSubscriptionSkipsPreexistingMessagesBetweenPolls(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)
	t2 := t0.Add(5 * time.Second)
	t3 := t0.Add(10 * time.Second)

	fake := &fakeChangeStore{completeThrough: t0, serverTime: t0}
	h := newWebhookHarness(t)
	svc, err := NewService(h.serviceOptions(t, fake, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return t3 }))
	require.NoError(t, err)

	sub1, err := svc.Subscribe(t.Context(), subscribeReq(1, testSecret(30)))
	require.NoError(t, err)

	// Messages arrive at t1 for both conv 1 and conv 2 before the next poll.
	fake.advance(t2,
		store.ChangedMessage{ID: 1, ConversationID: 1, ReceivedAt: &t1, ContentChangedAt: t1},
		store.ChangedMessage{ID: 2, ConversationID: 2, ReceivedAt: &t1, ContentChangedAt: t1},
	)

	// Subscribe to conv 2 at t2 (after its t1 message already committed).
	sub2, err := svc.Subscribe(t.Context(), subscribeReq(2, testSecret(31)))
	require.NoError(t, err)
	require.Len(t, h.received(), 2) // 2 verification challenges

	// Poll at t3: sub1 must be pinged for its t1 message, while sub2 stays silent.
	fake.advance(t3)
	require.NoError(t, svc.RunPass(t.Context()))

	reqs := h.received()
	require.Len(t, reqs, 3)
	assert.Equal(t, sub1.ID, reqs[2].headers.Get("X-Mcp-Subscription-Id"))
	assert.NotEqual(t, sub2.ID, reqs[2].headers.Get("X-Mcp-Subscription-Id"))
}

func TestZeroCompleteThroughSubscribeReturnsUnavailable(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	fake := &fakeChangeStore{serverTime: now} // CompleteThrough is zero.
	h := newWebhookHarness(t)
	svc, err := NewService(h.serviceOptions(t, fake, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return now }))
	require.NoError(t, err)

	_, err = svc.Subscribe(t.Context(), subscribeReq(1, testSecret(40)))
	requireEventError(t, err, http.StatusServiceUnavailable, "store_unavailable")
	assert.Empty(t, h.received(), "must fail before sending outbound verification challenge")
}

func TestConcurrentScanDuringVerificationQueuesCatchUpPing(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)
	t2 := t0.Add(5 * time.Second)

	clock := t0
	fake := &fakeChangeStore{completeThrough: t0, serverTime: t0}
	h := newWebhookHarness(t)
	svc, err := NewService(h.serviceOptions(t, fake, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return clock }))
	require.NoError(t, err)

	// Initialize shared scanCursor at t0 with an existing subscription.
	_, err = svc.Subscribe(t.Context(), subscribeReq(1, testSecret(41)))
	require.NoError(t, err)
	require.Len(t, h.received(), 1)

	// While sub2 is mid-verification, a message arrives for conv 2 and a poll pass advances scanCursor past sub2's headPage (t0 -> t2).
	var passErr error
	h.mu.Lock()
	h.onVerify = func() {
		h.mu.Lock()
		h.onVerify = nil
		h.mu.Unlock()
		fake.advance(t2, store.ChangedMessage{ID: 1, ConversationID: 2, ReceivedAt: &t1, ContentChangedAt: t1})
		passErr = svc.RunPass(t.Context())
	}
	h.mu.Unlock()

	sub2, err := svc.Subscribe(t.Context(), subscribeReq(2, testSecret(42)))
	require.NoError(t, err)
	require.NoError(t, passErr)
	require.Len(t, h.received(), 2) // two verification challenges

	// Next pass must deliver the queued catch-up ping to sub2 even though scanCursor already passed t1.
	require.NoError(t, svc.RunPass(t.Context()))
	reqs := h.received()
	require.Len(t, reqs, 3)
	assert.Equal(t, sub2.ID, reqs[2].headers.Get("X-Mcp-Subscription-Id"))
}

func TestConcurrentScanBetweenSameTimestampPagesQueuesCatchUpPing(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)

	clock := t0
	fake := &fakeChangeStore{completeThrough: t0, serverTime: t0}
	h := newWebhookHarness(t)
	svc, err := NewService(h.serviceOptions(t, fake, filepath.Join(t.TempDir(), "mcp-events.json"), func() time.Time { return clock }))
	require.NoError(t, err)
	svc.scanBatch = 2
	svc.maxScanPages = 1

	// Initialize shared scanCursor at ChangedMessagesFrom(t0).
	_, err = svc.Subscribe(t.Context(), subscribeReq(1, testSecret(43)))
	require.NoError(t, err)
	require.Len(t, h.received(), 1)

	// While sub2 verifies with headPage.CompleteThrough == t0, a single scan page
	// consumes IDs 1..2 at timestamp t0 (leaving ID 3 at t0 for the next page),
	// so scanCursor moves to ChangedMessagesAfter(t0, 2): same timestamp, AfterID set.
	var passErr error
	h.mu.Lock()
	h.onVerify = func() {
		h.mu.Lock()
		h.onVerify = nil
		h.mu.Unlock()
		fake.advance(t1,
			store.ChangedMessage{ID: 1, ConversationID: 2, ReceivedAt: &t0, ContentChangedAt: t0},
			store.ChangedMessage{ID: 2, ConversationID: 3, ReceivedAt: &t0, ContentChangedAt: t0},
			store.ChangedMessage{ID: 3, ConversationID: 3, ReceivedAt: &t0, ContentChangedAt: t0},
		)
		passErr = svc.RunPass(t.Context())
	}
	h.mu.Unlock()

	sub2, err := svc.Subscribe(t.Context(), subscribeReq(2, testSecret(44)))
	require.NoError(t, err)
	require.NoError(t, passErr)
	require.Len(t, h.received(), 2) // two verification challenges

	// Verify scanCursor stayed on t0 with AfterID=2 and sub2 preserved startAt == t0.
	svc.mu.Lock()
	assert.Equal(t, t0, svc.scanCursor.At())
	afterID, hasAfter := svc.scanCursor.AfterID()
	assert.True(t, hasAfter)
	assert.Equal(t, int64(2), afterID)
	assert.Equal(t, t0, svc.subs[sub2.ID].startAt)
	svc.mu.Unlock()

	// Next pass must deliver the catch-up ping to sub2 so ID 1 on the already-scanned page is not lost.
	require.NoError(t, svc.RunPass(t.Context()))
	reqs := h.received()
	require.Len(t, reqs, 3)
	assert.Equal(t, sub2.ID, reqs[2].headers.Get("X-Mcp-Subscription-Id"))
}

func TestRestoredSubscriptionDelaysStartupPingUntilScanInitializes(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)
	t2 := t0.Add(5 * time.Second)
	t3 := t0.Add(8 * time.Second)

	clock := t0
	statePath := filepath.Join(t.TempDir(), "mcp-events.json")
	seedStore := &fakeChangeStore{completeThrough: t0, serverTime: t0}
	h := newWebhookHarness(t)
	seedSvc, err := NewService(h.serviceOptions(t, seedStore, statePath, func() time.Time { return clock }))
	require.NoError(t, err)

	sub, err := seedSvc.Subscribe(t.Context(), subscribeReq(1, testSecret(45)))
	require.NoError(t, err)
	require.Len(t, h.received(), 1) // initial verification challenge

	// Restart with an initially failing store, then a zero CompleteThrough store.
	restartedStore := &fakeChangeStore{serverTime: t0, listErr: errors.New("db busy")}
	restarted, err := NewService(h.serviceOptions(t, restartedStore, statePath, func() time.Time { return clock }))
	require.NoError(t, err)

	// Pass 1 (scan error) and Pass 2 (zero CompleteThrough) must NOT fire a premature startup ping.
	require.NoError(t, restarted.RunPass(t.Context()))
	assert.Len(t, h.received(), 1)

	restartedStore.mu.Lock()
	restartedStore.listErr = nil
	restartedStore.mu.Unlock()
	require.NoError(t, restarted.RunPass(t.Context()))
	assert.Len(t, h.received(), 1)

	// A message arrives at t1 before CompleteThrough establishes at t2.
	clock = t2
	restartedStore.advance(t2, store.ChangedMessage{ID: 1, ConversationID: 1, ReceivedAt: &t1, ContentChangedAt: t1})
	require.NoError(t, restarted.RunPass(t.Context()))

	// Startup ping fires once scanning establishes t2, covering the t1 message without double-pinging.
	reqs := h.received()
	require.Len(t, reqs, 2)
	assert.Equal(t, sub.ID, reqs[1].headers.Get("X-Mcp-Subscription-Id"))

	// Idle pass stays silent; a subsequent message at t3 triggers a normal ping.
	require.NoError(t, restarted.RunPass(t.Context()))
	assert.Len(t, h.received(), 2)

	clock = t3
	restartedStore.advance(t3.Add(time.Second), store.ChangedMessage{ID: 2, ConversationID: 1, ReceivedAt: &t3, ContentChangedAt: t3})
	require.NoError(t, restarted.RunPass(t.Context()))
	reqs = h.received()
	require.Len(t, reqs, 3)
	assert.Equal(t, sub.ID, reqs[2].headers.Get("X-Mcp-Subscription-Id"))
}

func TestErrPublishedKeepsMemoryAlignedWithDiskAndLiveSecretLookup(t *testing.T) {
	clock := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	fake := &fakeChangeStore{completeThrough: clock, serverTime: clock}
	h := newWebhookHarness(t)
	statePath := filepath.Join(t.TempDir(), "mcp-events.json")
	svc, err := NewService(h.serviceOptions(t, fake, statePath, func() time.Time { return clock }))
	require.NoError(t, err)

	secret1 := testSecret(50)
	secret2 := testSecret(51)
	secret3 := testSecret(52)

	_, err = svc.Subscribe(t.Context(), subscribeReq(1, secret1))
	require.NoError(t, err)

	// Inject atomicfile.ErrPublished after actually publishing the rotated secret to disk.
	svc.replaceFile = func(path string, data []byte, perm os.FileMode) error {
		if writeErr := fileutil.SecureReplaceFile(path, data, perm); writeErr != nil {
			return writeErr
		}
		return fmt.Errorf("dir fsync failed: %w", atomicfile.ErrPublished)
	}

	_, err = svc.Subscribe(t.Context(), subscribeReq(1, secret2))
	requireEventError(t, err, http.StatusServiceUnavailable)

	// Restore normal writer and deliver a ping after the 60s grace window:
	// memory must have kept secret2 (matching disk), NOT rolled back to secret1.
	svc.replaceFile = fileutil.SecureReplaceFile
	clock = clock.Add(61 * time.Second)
	tMsg := clock
	fake.advance(tMsg.Add(time.Second), store.ChangedMessage{ID: 1, ConversationID: 1, ReceivedAt: &tMsg, ContentChangedAt: tMsg})
	require.NoError(t, svc.RunPass(t.Context()))

	reqs := h.received()
	require.Len(t, reqs, 2)
	assert.True(t, verifySignature(t, reqs[1], secret2), "must sign with published secret2")
	assert.False(t, verifySignature(t, reqs[1], secret1), "must not roll back published secret")

	// Collect a due delivery task, then rotate to secret3 past the grace window before deliverOne runs:
	// deliverOne must read the live rotated secret3 instead of a stale pre-queue copy.
	tMsg2 := clock.Add(2 * time.Second)
	fake.advance(tMsg2.Add(time.Second), store.ChangedMessage{ID: 2, ConversationID: 1, ReceivedAt: &tMsg2, ContentChangedAt: tMsg2})
	svc.mu.Lock()
	initFlag, cur, ep := svc.scanInitialized, svc.scanCursor, svc.scanEpoch
	svc.mu.Unlock()
	require.NoError(t, svc.scanArchive(t.Context(), initFlag, cur, ep))
	tasks := svc.collectDueDeliveries()
	require.Len(t, tasks, 1)

	_, err = svc.Subscribe(t.Context(), subscribeReq(1, secret3))
	require.NoError(t, err)
	clock = clock.Add(61 * time.Second)

	svc.deliverOne(t.Context(), tasks[0])
	reqs = h.received()
	require.Len(t, reqs, 3)
	assert.True(t, verifySignature(t, reqs[2], secret3), "must sign with live rotated secret3")
	assert.False(t, verifySignature(t, reqs[2], secret2), "expired previous secret must not be used")
	svc.mu.Lock()
	for _, sub := range svc.subs {
		assert.Nil(t, sub.pending)
		assert.Equal(t, 0, sub.failures)
	}
	svc.mu.Unlock()
}

type stubIdleHold struct {
	mu       sync.Mutex
	active   int
	acquires int
	releases int
}

func (h *stubIdleHold) BeginMaintenanceWorkContext(ctx context.Context) (func(), bool) {
	if ctx != nil && ctx.Err() != nil {
		return func() {}, false
	}
	h.mu.Lock()
	h.active++
	h.acquires++
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			h.active--
			h.releases++
			h.mu.Unlock()
		})
	}, true
}

func (h *stubIdleHold) counts() (active, acquires, releases int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active, h.acquires, h.releases
}

func TestIdleHoldFollowsActiveSubscriptions(t *testing.T) {
	clock := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	fake := &fakeChangeStore{completeThrough: clock, serverTime: clock}
	h := newWebhookHarness(t)
	statePath := filepath.Join(t.TempDir(), "mcp-events.json")
	idle := &stubIdleHold{}

	opts := h.serviceOptions(t, fake, statePath, func() time.Time { return clock })
	opts.IdleHold = idle
	svc, err := NewService(opts)
	require.NoError(t, err)

	// No subscriptions on startup: no idle hold acquired.
	svc.SyncIdleHold(t.Context())
	active, acquires, releases := idle.counts()
	assert.Equal(t, 0, active)
	assert.Equal(t, 0, acquires)
	assert.Equal(t, 0, releases)

	// First subscription acquires one hold; second reuses the same hold.
	_, err = svc.Subscribe(t.Context(), subscribeReq(1, testSecret(60), (10*time.Minute).Milliseconds()))
	require.NoError(t, err)
	active, acquires, releases = idle.counts()
	assert.Equal(t, 1, active)
	assert.Equal(t, 1, acquires)
	assert.Equal(t, 0, releases)

	_, err = svc.Subscribe(t.Context(), subscribeReq(2, testSecret(61), (10*time.Minute).Milliseconds()))
	require.NoError(t, err)
	active, acquires, releases = idle.counts()
	assert.Equal(t, 1, active)
	assert.Equal(t, 1, acquires)
	assert.Equal(t, 0, releases)

	// Removing one of two subscriptions keeps the hold; removing the last releases it.
	require.NoError(t, svc.Unsubscribe(t.Context(), MCPEventsUnsubscribeRequest{
		Name:      EventName,
		Arguments: MCPEventsArguments{ConversationID: 1},
		Delivery:  MCPEventsDelivery{Mode: "webhook", URL: testCallbackURL},
	}))
	active, _, releases = idle.counts()
	assert.Equal(t, 1, active)
	assert.Equal(t, 0, releases)

	require.NoError(t, svc.Unsubscribe(t.Context(), MCPEventsUnsubscribeRequest{
		Name:      EventName,
		Arguments: MCPEventsArguments{ConversationID: 2},
		Delivery:  MCPEventsDelivery{Mode: "webhook", URL: testCallbackURL},
	}))
	active, _, releases = idle.counts()
	assert.Equal(t, 0, active)
	assert.Equal(t, 1, releases)

	// Re-subscribing acquires a hold, and expiry during RunPass releases it.
	_, err = svc.Subscribe(t.Context(), subscribeReq(1, testSecret(62), (5*time.Minute).Milliseconds()))
	require.NoError(t, err)
	active, acquires, _ = idle.counts()
	assert.Equal(t, 1, active)
	assert.Equal(t, 2, acquires)

	// Restarting with a persisted active subscription holds idle on SyncIdleHold and releases on ReleaseIdleHold.
	restartedIdle := &stubIdleHold{}
	restartedOpts := h.serviceOptions(t, fake, statePath, func() time.Time { return clock })
	restartedOpts.IdleHold = restartedIdle
	restarted, err := NewService(restartedOpts)
	require.NoError(t, err)
	restarted.SyncIdleHold(t.Context())
	rActive, rAcquires, rReleases := restartedIdle.counts()
	assert.Equal(t, 1, rActive)
	assert.Equal(t, 1, rAcquires)
	assert.Equal(t, 0, rReleases)
	restarted.ReleaseIdleHold()
	rActive, _, rReleases = restartedIdle.counts()
	assert.Equal(t, 0, rActive)
	assert.Equal(t, 1, rReleases)

	// Advancing past TTL and running a pass prunes the expired subscription and releases the hold.
	clock = clock.Add(6 * time.Minute)
	require.NoError(t, svc.RunPass(t.Context()))
	active, _, releases = idle.counts()
	assert.Equal(t, 0, active)
	assert.Equal(t, 2, releases)
}

func sqlNullString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

func sqlNullTime(ts time.Time) sql.NullTime { return sql.NullTime{Time: ts, Valid: true} }
