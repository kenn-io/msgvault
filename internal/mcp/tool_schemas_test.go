package mcp

import (
	"context"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolschema"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestToolSchemas(t *testing.T) {
	opts := allMCPToolOptions()
	requireDaemonProxyCapabilities(t, capabilitiesFor(opts))

	variants := opts
	variants.HybridEngine = &hybrid.Engine{}
	variants.Backend = struct{ vector.Backend }{}
	variants.PeopleBackend = struct {
		peoplebrowser.Backend
		NamedPersonPromoter
	}{}
	variants.PersonCreateIfExists = false

	delegated := opts
	delegated.DelegatedOnly = true

	for _, profile := range []struct {
		name             string
		opts             ServeOptions
		requireAllStatic bool
	}{
		{name: "owner", opts: opts, requireAllStatic: true},
		{name: "owner_variants", opts: variants, requireAllStatic: true},
		{name: "delegated", opts: delegated},
	} {
		t.Run(profile.name, func(t *testing.T) {
			server := newMCPServer(profile.opts, true)
			if profile.requireAllStatic {
				requireAllSummarizedToolsRegistered(t, server)
			}
			require.NoError(t, mcptoolschema.Check(t.Context(), server))
		})
	}

	t.Run("embedded_read_tools", func(t *testing.T) {
		server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "embedded-read-tools", Version: "1"}, nil)
		count := 0
		for _, definition := range stableOperationCatalogs.get(catalogCapabilities{}) {
			if definition.security != toolSecurityRead {
				continue
			}
			tool, err := ReadTool(definition.name)
			require.NoError(t, err)
			sdkmcp.AddTool[map[string]any, any](server, tool, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
			count++
		}
		require.NotZero(t, count)
		require.NoError(t, mcptoolschema.Check(t.Context(), server))
	})
}

func requireAllSummarizedToolsRegistered(t *testing.T, server *sdkmcp.Server) {
	t.Helper()
	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, serverSession.Close()) })

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "tool-schema-inventory", Version: "1"}, nil)
	clientSession, err := client.Connect(t.Context(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, clientSession.Close()) })

	registered := make(map[string]struct{})
	for tool, err := range clientSession.Tools(t.Context(), nil) {
		require.NoError(t, err)
		registered[tool.Name] = struct{}{}
	}
	for _, summary := range ToolSummaries() {
		require.Contains(t, registered, summary.Name, "allMCPToolOptions must register every tool in ToolSummaries")
	}
}
