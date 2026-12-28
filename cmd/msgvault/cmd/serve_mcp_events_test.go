package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestServeMCPNativeEventsEndToEnd(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-e2e-1", "E2E thread")
	require.NoError(t, err)

	hooks := testutil.NewWebhookCallbackFixture(t, "198.51.100.40")
	statePath := filepath.Join(t.TempDir(), "mcp-events.json")
	svc, err := mcpevents.NewService(mcpevents.ServiceOptions{
		StatePath:   statePath,
		Store:       st,
		LookupNetIP: hooks.LookupNetIP,
		DialContext: hooks.DialContext,
		TLSConfig:   hooks.TLSConfig,
	})
	require.NoError(t, err)

	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = t.TempDir()
	cfg.Server.APIKey = "owner-e2e-key"
	cfg.MCPEvents.Enabled = true

	server := api.NewServerWithOptions(api.ServerOptions{
		Config:    cfg,
		Store:     st,
		Logger:    slog.New(slog.DiscardHandler),
		MCPEvents: svc,
	})
	t.Cleanup(func() { _ = server.Shutdown(context.WithoutCancel(t.Context())) })

	command := &cobra.Command{Use: "serve"}
	addServeConfigFlags(command)
	require.NoError(t, command.Flags().Set("mcp-allow-writes", "true"))

	state := &invocation{cfg: cfg, logger: slog.New(slog.DiscardHandler)}
	require.NoError(t, installServeMCP(t.Context(), command, server, state))

	handler := server.Router()
	post := func(path, method, nameHeader, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer owner-e2e-key")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		if nameHeader != "" {
			req.Header.Set("Mcp-Name", nameHeader)
		}
		req.RemoteAddr = "127.0.0.1:4321"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Read-only /mcp does not advertise events; writable /mcp/writes does.
	discoverBody := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	readInit := post("/mcp", "server/discover", "", discoverBody)
	require.Equal(t, http.StatusOK, readInit.Code, readInit.Body.String())
	assert.NotContains(t, readInit.Body.String(), "io.modelcontextprotocol/events")

	writeInit := post("/mcp/writes", "server/discover", "", discoverBody)
	require.Equal(t, http.StatusOK, writeInit.Code, writeInit.Body.String())
	assert.Contains(t, writeInit.Body.String(), "io.modelcontextprotocol/events")

	// Subscribe over /mcp/writes hits the real daemon mcpevents.Service and completes verification.
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	subReq, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "events/subscribe",
		"params": map[string]any{
			"_meta":     map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}},
			"name":      mcpevents.EventName,
			"arguments": map[string]any{"conversation_id": convID},
			"delivery":  map[string]any{"mode": "webhook", "url": "https://hooks.example.com/e2e", "secret": secret},
		},
	})
	require.NoError(t, err)
	subResp := post("/mcp/writes", "events/subscribe", mcpevents.EventName, string(subReq))
	require.Equal(t, http.StatusOK, subResp.Code, subResp.Body.String())
	var subWire struct {
		Result struct {
			ID string `json:"id"`
		} `json:"result"`
		Error any `json:"error"`
	}
	require.NoError(t, json.Unmarshal(subResp.Body.Bytes(), &subWire))
	require.Nil(t, subWire.Error, subResp.Body.String())
	require.NotEmpty(t, subWire.Result.ID)
	readSubsCount := func() int {
		raw, readErr := os.ReadFile(statePath)
		require.NoError(t, readErr)
		var state struct {
			Subscriptions []any `json:"subscriptions"`
		}
		require.NoError(t, json.Unmarshal(raw, &state))
		return len(state.Subscriptions)
	}
	require.Equal(t, 1, readSubsCount())

	// Unsubscribe over /mcp/writes removes it.
	unsubReq, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "events/unsubscribe",
		"params": map[string]any{
			"_meta":     map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}},
			"name":      mcpevents.EventName,
			"arguments": map[string]any{"conversation_id": convID},
			"delivery":  map[string]any{"mode": "webhook", "url": "https://hooks.example.com/e2e"},
		},
	})
	require.NoError(t, err)
	unsubResp := post("/mcp/writes", "events/unsubscribe", mcpevents.EventName, string(unsubReq))
	require.Equal(t, http.StatusOK, unsubResp.Code, unsubResp.Body.String())
	assert.Equal(t, 0, readSubsCount())
}

func TestServeMCPEventsHoldsIdleTrackerUntilExpiry(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-idle-1", "Idle hold thread")
	require.NoError(t, err)

	// Seed a real persisted subscription under cfg.TokensDir() aligned to synctest's virtual clock epoch.
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = t.TempDir()
	cfg.MCPEvents.Enabled = true
	statePath := filepath.Join(cfg.TokensDir(), "mcp-events.json")
	synctestBase := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	hooks := testutil.NewWebhookCallbackFixture(t, "198.51.100.41")
	seedSvc, err := mcpevents.NewService(mcpevents.ServiceOptions{
		StatePath:   statePath,
		Store:       st,
		Now:         func() time.Time { return synctestBase },
		LookupNetIP: hooks.LookupNetIP,
		DialContext: hooks.DialContext,
		TLSConfig:   hooks.TLSConfig,
	})
	require.NoError(t, err)
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	_, err = seedSvc.Subscribe(t.Context(), mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/idle", Secret: secret},
		TTLMs:     new((30 * time.Minute).Milliseconds()),
	})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		fired := make(chan struct{}, 1)
		tracker := idletrack.New(20*time.Minute, func() { fired <- struct{}{} })

		svc, err := newServeMCPEventsService(cfg, st, tracker, slog.New(slog.DiscardHandler))
		require.NoError(t, err)

		svc.SyncIdleHold(t.Context())
		defer svc.ReleaseIdleHold()
		go tracker.Run(t.Context())

		// Active subscription keeps the auto-started daemon alive past the 20m idle timeout.
		select {
		case <-fired:
			require.FailNow(t, "idle tracker fired while an MCP Events subscription was active")
		case <-time.After(25 * time.Minute):
		}

		// Once the subscription expires and RunPass prunes it, the idle hold releases and idle shutdown fires.
		time.Sleep(6 * time.Minute)
		require.NoError(t, svc.RunPass(t.Context()))
		select {
		case <-fired:
		case <-time.After(time.Second):
			require.FailNow(t, "idle tracker did not fire after subscription expired")
		}
	})
}
