package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func mcpEventsTestSecret(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(raw)
}

func newMCPEventsAPITestFixture(t *testing.T, enabled bool) (*Server, *agentgrant.Registry, int64) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-api-1", "API test thread")
	require.NoError(t, err)

	var svc *mcpevents.Service
	if enabled {
		hooks := testutil.NewWebhookCallbackFixture(t, "198.51.100.20")
		svc, err = mcpevents.NewService(mcpevents.ServiceOptions{
			StatePath:   filepath.Join(t.TempDir(), "mcp-events.json"),
			Store:       st,
			LookupNetIP: hooks.LookupNetIP,
			DialContext: hooks.DialContext,
			TLSConfig:   hooks.TLSConfig,
		})
		require.NoError(t, err)
	}

	reg := agentgrant.NewRegistry()
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Server.APIKey = agentTokenTestAPIKey
	cfg.Server.AgentAccess = true

	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{
		Config:        cfg,
		Store:         st,
		Logger:        testLogger(),
		Scheduler:     newMockScheduler(),
		OperationGate: gate,
		MCPEvents:     svc,
	})
	srv.agentGrants = reg
	return srv, reg, convID
}

func TestMCPEventsRoutesRequireOwnerAuthorization(t *testing.T) {
	srv, reg, convID := newMCPEventsAPITestFixture(t, true)
	_, agentSecret, _, err := reg.Issue(
		"agent-with-search-read",
		[]agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionMessageRead},
		[]agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "owner@example.com"}},
		time.Time{},
	)
	require.NoError(t, err)

	subBody, err := json.Marshal(mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/e", Secret: mcpEventsTestSecret(1)},
	})
	require.NoError(t, err)
	unsubBody, err := json.Marshal(mcpevents.MCPEventsUnsubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/e"},
	})
	require.NoError(t, err)

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodPost, "/api/v1/mcp-events/subscribe", subBody},
		{http.MethodPost, "/api/v1/mcp-events/unsubscribe", unsubBody},
	}

	router := srv.Router()
	for _, rt := range routes {
		t.Run("unauthenticated "+rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), rt.method, rt.path, bytes.NewReader(rt.body))
			if rt.body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		})
		t.Run("delegated agent denied "+rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), rt.method, rt.path, bytes.NewReader(rt.body))
			if rt.body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set(apiprotocol.AgentTokenHeader, agentSecret)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		})
	}
}

func TestMCPEventsDisabledByDefaultAndCapabilitiesGated(t *testing.T) {
	srv, _, convID := newMCPEventsAPITestFixture(t, false)
	router := srv.Router()

	// Capabilities must omit mcpEventsSubscribe when disabled.
	capReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/mcp/capabilities", nil)
	capReq.Header.Set("X-Api-Key", agentTokenTestAPIKey)
	capRec := httptest.NewRecorder()
	router.ServeHTTP(capRec, capReq)
	require.Equal(t, http.StatusOK, capRec.Code)
	var caps MCPCapabilitiesResponse
	require.NoError(t, json.Unmarshal(capRec.Body.Bytes(), &caps))
	for _, rt := range caps.Routes {
		assert.NotEqual(t, "mcpEventsSubscribe", rt.OperationID)
		assert.NotEqual(t, "mcpEventsUnsubscribe", rt.OperationID)
	}

	// Subscribe returns 503 with standard ErrorResponse{Error: "disabled"}.
	body, err := json.Marshal(mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/e", Secret: mcpEventsTestSecret(2)},
	})
	require.NoError(t, err)
	subReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mcp-events/subscribe", bytes.NewReader(body))
	subReq.Header.Set("Content-Type", "application/json")
	subReq.Header.Set("X-Api-Key", agentTokenTestAPIKey)
	subRec := httptest.NewRecorder()
	router.ServeHTTP(subRec, subReq)
	assert.Equal(t, http.StatusServiceUnavailable, subRec.Code)
	var errResp apiwire.ErrorResponse
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &errResp))
	assert.Equal(t, "disabled", errResp.Error)
}

func TestMCPEventsLifecycleAndGateExemption(t *testing.T) {
	srv, _, convID := newMCPEventsAPITestFixture(t, true)
	router := srv.Router()

	// Capabilities advertise MCP Events routes when enabled.
	capReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/mcp/capabilities", nil)
	capReq.Header.Set("X-Api-Key", agentTokenTestAPIKey)
	capRec := httptest.NewRecorder()
	router.ServeHTTP(capRec, capReq)
	require.Equal(t, http.StatusOK, capRec.Code)
	var caps MCPCapabilitiesResponse
	require.NoError(t, json.Unmarshal(capRec.Body.Bytes(), &caps))
	var foundSub, foundUnsub bool
	for _, rt := range caps.Routes {
		if rt.OperationID == "mcpEventsSubscribe" {
			foundSub = true
		}
		if rt.OperationID == "mcpEventsUnsubscribe" {
			foundUnsub = true
		}
	}
	assert.True(t, foundSub)
	assert.True(t, foundUnsub)

	// Hold the serial archive operation gate (simulating a running sync):
	// MCP Events routes must NOT block or return 409 operation_in_progress.
	releaseGate, acquired := srv.operationGate.BeginWork()
	require.True(t, acquired)
	defer releaseGate()

	callbackURL := "https://hooks.example.com/secret-path-token"
	secret := mcpEventsTestSecret(9)
	subBody, err := json.Marshal(mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: callbackURL, Secret: secret},
	})
	require.NoError(t, err)

	subReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mcp-events/subscribe", bytes.NewReader(subBody))
	subReq.Header.Set("Content-Type", "application/json")
	subReq.Header.Set("X-Api-Key", agentTokenTestAPIKey)
	subRec := httptest.NewRecorder()
	router.ServeHTTP(subRec, subReq)
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())

	var subRes mcpevents.MCPEventsSubscribeResult
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subRes))
	assert.NotEmpty(t, subRes.ID)
	assert.False(t, subRes.RefreshBefore.IsZero())

	// Unsubscribe works while archive gate is held and is idempotent.
	unsubBody, err := json.Marshal(mcpevents.MCPEventsUnsubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: callbackURL},
	})
	require.NoError(t, err)
	for range 2 {
		unsubReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mcp-events/unsubscribe", bytes.NewReader(unsubBody))
		unsubReq.Header.Set("Content-Type", "application/json")
		unsubReq.Header.Set("X-Api-Key", agentTokenTestAPIKey)
		unsubRec := httptest.NewRecorder()
		router.ServeHTTP(unsubRec, unsubReq)
		require.Equal(t, http.StatusOK, unsubRec.Code, unsubRec.Body.String())
	}
}
