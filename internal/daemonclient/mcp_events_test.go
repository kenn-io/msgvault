package daemonclient_test

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestClientMCPEventsRoundTrip(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-client-1", "Client test")
	require.NoError(t, err)

	hooks := testutil.NewWebhookCallbackFixture(t, "198.51.100.30")
	svc, err := mcpevents.NewService(mcpevents.ServiceOptions{
		StatePath:   filepath.Join(t.TempDir(), "mcp-events.json"),
		Store:       st,
		LookupNetIP: hooks.LookupNetIP,
		DialContext: hooks.DialContext,
		TLSConfig:   hooks.TLSConfig,
	})
	require.NoError(t, err)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Server.APIKey = "owner-secret-key"
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:    cfg,
		Store:     st,
		Logger:    slog.New(slog.DiscardHandler),
		MCPEvents: svc,
	})
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	client, err := daemonclient.New(daemonclient.Config{URL: ts.URL, APIKey: "owner-secret-key", AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	secret := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x55}, 32))
	sub, err := client.MCPEventsSubscribe(t.Context(), mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/client", Secret: secret},
		TTLMs:     new(mcpevents.MaxTTLMs),
	})
	require.NoError(t, err)
	assert.NotEmpty(t, sub.ID)
	assert.False(t, sub.RefreshBefore.IsZero())

	require.NoError(t, client.MCPEventsUnsubscribe(t.Context(), mcpevents.MCPEventsUnsubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: convID},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/client"},
	}))

	// Subscribing to a missing conversation surfaces HTTP 404 with reason "conversation".
	_, err = client.MCPEventsSubscribe(t.Context(), mcpevents.MCPEventsSubscribeRequest{
		Name:      mcpevents.EventName,
		Arguments: mcpevents.MCPEventsArguments{ConversationID: 999999},
		Delivery:  mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://hooks.example.com/client", Secret: secret},
	})
	var eventErr *mcpevents.Error
	require.ErrorAs(t, err, &eventErr)
	assert.Equal(t, http.StatusNotFound, eventErr.Status)
	assert.Equal(t, "conversation", eventErr.Reason)
}
