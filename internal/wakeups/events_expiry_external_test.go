package wakeups_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/changefeed"
	"go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/wakeups"
)

func TestOwnerEventExpiresBehindConfiguredCallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "events@example.test")
	require.NoError(err)
	var mu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	service := mcpevents.Service{Store: st, TokensDir: t.TempDir(), Enabled: true, Now: clock}
	in, err := mcpevents.DecodeSubscribe(fmt.Appendf(nil, `{"name":"msgvault.messages.changed","arguments":{"source_id":%d},"delivery":{"mode":"webhook","url":"https://example.com/native","secret":"whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"},"ttlMs":60000}`, source.ID))
	require.NoError(err)
	created, err := service.Subscribe(ctx, in, "owner", func(context.Context, string, string, []byte) error { return nil }, nil)
	require.NoError(err)
	start := clock().Add(-time.Hour)
	key := store.MCPEventsPositionKey(created.ID)
	_, raw, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	ok, err := st.AdvanceWakeupStateKey(ctx, key, raw, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	ok, err = st.AdvanceWakeupStateKey(ctx, store.WakeupStateKey("configured"), nil, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	conv, err := st.EnsureConversationWithType(source.ID, "expiry", "email_thread", "Fixture")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, SourceMessageID: "expiry", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: clock(), Valid: true}})
	require.NoError(err)
	var stamp any = clock().Add(-time.Minute)
	if !st.IsPostgreSQL() {
		stamp = clock().Add(-time.Minute).Format(store.SQLiteTimestampLayout)
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET content_changed_at=? WHERE id=?`), stamp, id)
	require.NoError(err)
	_, before, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	var requests []string
	var nativeCount int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		if r.URL.Path == "/configured" {
			now = created.RefreshBefore
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	transport := wakeups.FixtureWebhookSubscription(t, server)
	configured := wakeups.NewSubscription("configured", "https://example.com/configured", []byte(strings.Repeat("a", 32)), changefeed.Filter{}, 72*time.Hour, time.Minute, nil, nil)
	configured.Client = transport.Client
	engine := wakeups.Engine{Store: st, Subscriptions: []wakeups.Subscription{configured}, Now: clock, Native: func(ctx context.Context) ([]wakeups.Subscription, error) {
		subs, err := service.Native(ctx)
		nativeCount = len(subs)
		for i := range subs {
			subs[i].Client = transport.Client
		}
		return subs, err
	}}
	require.NoError(engine.RunPass(ctx))
	assert.Equal(1, nativeCount)
	_, after, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	assert.Equal(before, after)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal([]string{"/configured"}, requests)
}

func TestOwnerEventRefreshShortensLeaseBehindConfiguredCallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "events@example.test")
	require.NoError(err)
	var mu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	service := mcpevents.Service{Store: st, TokensDir: t.TempDir(), Enabled: true, Now: clock}
	in, err := mcpevents.DecodeSubscribe(fmt.Appendf(nil, `{"name":"msgvault.messages.changed","arguments":{"source_id":%d},"delivery":{"mode":"webhook","url":"https://example.com/native","secret":"whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"},"ttlMs":3600000}`, source.ID))
	require.NoError(err)
	created, err := service.Subscribe(ctx, in, "owner", func(context.Context, string, string, []byte) error { return nil }, nil)
	require.NoError(err)
	start := clock().Add(-time.Hour)
	key := store.MCPEventsPositionKey(created.ID)
	_, raw, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	ok, err := st.AdvanceWakeupStateKey(ctx, key, raw, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	ok, err = st.AdvanceWakeupStateKey(ctx, store.WakeupStateKey("configured"), nil, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	conv, err := st.EnsureConversationWithType(source.ID, "expiry", "email_thread", "Fixture")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, SourceMessageID: "expiry", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: clock(), Valid: true}})
	require.NoError(err)
	var stamp any = clock().Add(-time.Minute)
	if !st.IsPostgreSQL() {
		stamp = clock().Add(-time.Minute).Format(store.SQLiteTimestampLayout)
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET content_changed_at=? WHERE id=?`), stamp, id)
	require.NoError(err)
	_, before, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	var requests []string
	var nativeCount int
	var refreshErr error
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/configured" {
			short, err := mcpevents.DecodeSubscribe(fmt.Appendf(nil, `{"name":"msgvault.messages.changed","arguments":{"source_id":%d},"delivery":{"mode":"webhook","url":"https://example.com/native","secret":"whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"},"ttlMs":60000}`, source.ID))
			if err == nil {
				_, err = service.Subscribe(r.Context(), short, "owner", func(context.Context, string, string, []byte) error { return nil }, nil)
			}
			refreshErr = err
			mu.Lock()
			now = now.Add(61 * time.Second)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	transport := wakeups.FixtureWebhookSubscription(t, server)
	configured := wakeups.NewSubscription("configured", "https://example.com/configured", []byte(strings.Repeat("a", 32)), changefeed.Filter{}, 72*time.Hour, time.Minute, nil, nil)
	configured.Client = transport.Client
	engine := wakeups.Engine{Store: st, Subscriptions: []wakeups.Subscription{configured}, Now: clock, Native: func(ctx context.Context) ([]wakeups.Subscription, error) {
		subs, err := service.Native(ctx)
		nativeCount = len(subs)
		for i := range subs {
			subs[i].Client = transport.Client
		}
		return subs, err
	}}
	require.NoError(engine.RunPass(ctx))
	require.NoError(refreshErr)
	assert.Equal(1, nativeCount)
	_, after, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	assert.Equal(before, after)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal([]string{"/configured"}, requests)
}

func TestOwnerEventReloadsSecretAfterEarlierCallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "events@example.test")
	require.NoError(err)
	var mu sync.Mutex
	now := time.Now().UTC()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	service := mcpevents.Service{Store: st, TokensDir: t.TempDir(), Enabled: true, Now: clock}
	in, err := mcpevents.DecodeSubscribe(fmt.Appendf(nil, `{"name":"msgvault.messages.changed","arguments":{"source_id":%d},"delivery":{"mode":"webhook","url":"https://example.com/native","secret":"whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"},"ttlMs":3600000}`, source.ID))
	require.NoError(err)
	created, err := service.Subscribe(ctx, in, "owner", func(context.Context, string, string, []byte) error { return nil }, nil)
	require.NoError(err)
	start := clock().Add(-time.Hour)
	key := store.MCPEventsPositionKey(created.ID)
	_, raw, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	ok, err := st.AdvanceWakeupStateKey(ctx, key, raw, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	ok, err = st.AdvanceWakeupStateKey(ctx, store.WakeupStateKey("configured"), nil, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	conv, err := st.EnsureConversationWithType(source.ID, "expiry", "email_thread", "Fixture")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, SourceMessageID: "expiry", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: clock(), Valid: true}})
	require.NoError(err)
	var stamp any = clock().Add(-time.Minute)
	if !st.IsPostgreSQL() {
		stamp = clock().Add(-time.Minute).Format(store.SQLiteTimestampLayout)
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET content_changed_at=? WHERE id=?`), stamp, id)
	require.NoError(err)
	_, before, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	var requests []string
	var nativeCount int
	var refreshErr error
	var nativeSignature string
	var nativeBody []byte
	var nativeID, nativeStamp string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/native" {
			nativeBody, _ = io.ReadAll(r.Body)
			nativeSignature, nativeID, nativeStamp = r.Header.Get("Webhook-Signature"), r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp")
		}
		if r.URL.Path == "/configured" {
			short, err := mcpevents.DecodeSubscribe(fmt.Appendf(nil, `{"name":"msgvault.messages.changed","arguments":{"source_id":%d},"delivery":{"mode":"webhook","url":"https://example.com/native","secret":"whsec_YmJiYmJiYmJiYmJiYmJiYmJiYmJiYmJi"},"ttlMs":60000}`, source.ID))
			if err == nil {
				_, err = service.Subscribe(r.Context(), short, "owner", func(context.Context, string, string, []byte) error { return nil }, nil)
			}
			refreshErr = err
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	transport := wakeups.FixtureWebhookSubscription(t, server)
	configured := wakeups.NewSubscription("configured", "https://example.com/configured", []byte(strings.Repeat("a", 32)), changefeed.Filter{}, 72*time.Hour, time.Minute, nil, nil)
	configured.Client = transport.Client
	engine := wakeups.Engine{Store: st, Subscriptions: []wakeups.Subscription{configured}, Now: clock, Native: func(ctx context.Context) ([]wakeups.Subscription, error) {
		subs, err := service.Native(ctx)
		nativeCount = len(subs)
		for i := range subs {
			subs[i].Client = transport.Client
		}
		return subs, err
	}}
	require.NoError(engine.RunPass(ctx))
	require.NoError(refreshErr)
	assert.Equal(1, nativeCount)
	_, after, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	assert.NotEqual(before, after)
	mac := hmac.New(sha256.New, []byte(strings.Repeat("b", 24)))
	_, err = fmt.Fprintf(mac, "%s.%s.%s", nativeID, nativeStamp, nativeBody)
	require.NoError(err)
	assert.Contains(strings.Fields(nativeSignature), "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal([]string{"/configured", "/native"}, requests)
}

type lifecycleEventsBackend struct {
	service *mcpevents.Service
	verify  func(context.Context, string, string, []byte) error
}

func (b lifecycleEventsBackend) MCPEventsList(ctx context.Context) (mcpevents.MCPEventsListResult, error) {
	enabled := b.service.Available(ctx)
	events := []mcpevents.MCPEventsDefinition{}
	if enabled {
		events = mcpevents.Definitions()
	}
	return mcpevents.MCPEventsListResult{Enabled: enabled, Events: events}, nil
}
func (b lifecycleEventsBackend) MCPEventsSubscribe(ctx context.Context, in mcpevents.MCPEventsSubscribeRequest) (mcpevents.MCPEventsSubscribeResult, error) {
	return b.service.Subscribe(ctx, in, "owner", b.verify, nil)
}
func (b lifecycleEventsBackend) MCPEventsUnsubscribe(ctx context.Context, in mcpevents.MCPEventsUnsubscribeRequest) error {
	return b.service.Unsubscribe(ctx, in, "owner")
}

func TestOwnerEventRotationDeliveryLifecycle(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "rotation@example.test")
	require.NoError(t, err)
	now := time.Now().UTC()
	service := mcpevents.Service{Store: st, TokensDir: t.TempDir(), Enabled: true, Now: func() time.Time { return now }}
	oldSecret, newSecret := []byte(strings.Repeat("a", 24)), []byte(strings.Repeat("b", 24))
	var deliveries []http.Header
	var bodies [][]byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		var message map[string]any
		assert.NoError(t, json.Unmarshal(body, &message))
		if message["type"] == "verification" {
			assert.NotContains(t, r.Header.Get("Webhook-Id"), message["challenge"])
			mac := hmac.New(sha256.New, oldSecret)
			_, macErr := fmt.Fprintf(mac, "%s.%s.%s", r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp"), body)
			assert.NoError(t, macErr)
			assert.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), r.Header.Get("Webhook-Signature"))
			_ = json.NewEncoder(w).Encode(map[string]any{"challenge": message["challenge"]})
			return
		}
		deliveries = append(deliveries, r.Header.Clone())
		bodies = append(bodies, body)
	}))
	defer server.Close()
	verify := func(ctx context.Context, endpoint, id string, secret []byte) error {
		if category := wakeups.FixtureVerifyEventCallback(ctx, t, server, endpoint, id, secret); category != "" {
			return fmt.Errorf("verification: %s", category)
		}
		return nil
	}
	handler, closeHandler := mcp.NewHTTPHandler(mcp.ServeOptions{Events: lifecycleEventsBackend{service: &service, verify: verify}}, mcp.HTTPOptions{AllowWrites: true})
	defer closeHandler()
	call := func(method string, params map[string]any, result any) {
		t.Helper()
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "msgvault-test", "version": "1.0.0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
		body, marshalErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		require.NoError(t, marshalErr)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok {
			req.Header.Set("Mcp-Name", name)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		require.Equal(t, http.StatusOK, recorder.Code, "%s", recorder.Body.String())
		var response struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		require.Empty(t, response.Error, "%s", recorder.Body.String())
		require.NoError(t, json.Unmarshal(response.Result, result))
	}
	var listed struct {
		Events     []mcpevents.MCPEventsDefinition `json:"events"`
		ResultType string                          `json:"resultType"`
	}
	call("events/list", map[string]any{}, &listed)
	require.Len(t, listed.Events, 1)
	assert.Equal(t, mcpevents.Name, listed.Events[0].Name)
	assert.Equal(t, "complete", listed.ResultType)
	makeParams := func(secret []byte) map[string]any {
		return map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": source.ID}, "delivery": map[string]any{"mode": "webhook", "url": "https://example.com/native", "secret": "whsec_" + base64.StdEncoding.EncodeToString(secret)}, "ttlMs": nil}
	}
	var created, refreshed mcpevents.MCPEventsSubscribeResult
	call("events/subscribe", makeParams(oldSecret), &created)
	assert.Equal(t, now.Add(30*24*time.Hour), created.RefreshBefore)
	call("events/subscribe", makeParams(newSecret), &refreshed)
	assert.Equal(t, created.ID, refreshed.ID)
	key := store.MCPEventsPositionKey(created.ID)
	_, raw, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(t, err)
	ok, err := st.AdvanceWakeupStateKey(ctx, key, raw, store.WakeupState{At: now.Add(-time.Hour)})
	require.NoError(t, err)
	require.True(t, ok)
	conv, err := st.EnsureConversationWithType(source.ID, "rotation", "email_thread", "Fixture")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, SourceMessageID: "rotation", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: now, Valid: true}})
	require.NoError(t, err)
	var stamp any = now.Add(-time.Minute)
	if !st.IsPostgreSQL() {
		stamp = now.Add(-time.Minute).Format(store.SQLiteTimestampLayout)
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET content_changed_at=? WHERE id=?`), stamp, id)
	require.NoError(t, err)
	transport := wakeups.FixtureWebhookSubscription(t, server)
	engine := wakeups.Engine{Store: st, Now: func() time.Time { return now }, Native: func(ctx context.Context) ([]wakeups.Subscription, error) {
		subs, nativeErr := service.Native(ctx)
		for i := range subs {
			subs[i].Client = transport.Client
		}
		return subs, nativeErr
	}}
	require.NoError(t, engine.RunPass(ctx))
	require.Len(t, deliveries, 1)
	header := deliveries[0]
	for _, secret := range [][]byte{oldSecret, newSecret} {
		mac := hmac.New(sha256.New, secret)
		_, err = fmt.Fprintf(mac, "%s.%s.%s", header.Get("Webhook-Id"), header.Get("Webhook-Timestamp"), bodies[0])
		require.NoError(t, err)
		assert.Contains(t, strings.Fields(header.Get("Webhook-Signature")), "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	var unsubscribed map[string]any
	call("events/unsubscribe", map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": source.ID}, "delivery": map[string]any{"mode": "webhook", "url": "https://example.com/native"}}, &unsubscribed)
	assert.Equal(t, "complete", unsubscribed["resultType"])
	targets, err := service.Native(ctx)
	require.NoError(t, err)
	assert.Empty(t, targets)
}
