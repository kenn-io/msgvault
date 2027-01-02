package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type unavailablePersonFiles struct{ err error }

func (s unavailablePersonFiles) SearchPersonFiles(context.Context, searchapi.PersonFileSearchRequest) (generated.PersonFileSearchHTTPResponse, error) {
	return generated.PersonFileSearchHTTPResponse{}, s.err
}

func TestLocalRecoveryErrorsAreSafeAcrossMCPHandlers(t *testing.T) {
	requirements := require.New(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	requirements.NoError(err)
	endpoint := "http://" + listener.Addr().String()
	requirements.NoError(listener.Close())
	client, err := daemonclient.New(daemonclient.Config{URL: endpoint, AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	client.EnableLocalDaemonRecovery(func(context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		return daemonclient.LocalDaemonEndpoint{}, errors.New("private-path /synthetic/archive private-key-value http://127.0.0.1:1234")
	})
	_, err = client.GetStats()
	requirements.Error(err)
	local := fmt.Errorf("backend request: %w", err)
	h := &handlers{embeddingStatus: client}
	tests := []struct {
		name    string
		handler mcptest.ToolHandler
		args    map[string]any
	}{
		{"wrapped", func(context.Context, contract.Request) (*contract.Result, error) {
			return nil, contract.NewInternalError("read stats", local)
		}, nil},
		{"embeddings", h.getEmbeddingStatus, map[string]any{"source_id": float64(7)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			result, output, err := officialToolHandler(tt.handler)(t.Context(), &sdkmcp.CallToolRequest{}, tt.args)
			requirements.NoError(err)
			requirements.NotNil(result)
			assertions.True(result.IsError)
			assertions.Nil(output)
			requirements.Len(result.Content, 1)
			content, ok := result.Content[0].(*sdkmcp.TextContent)
			requirements.True(ok)
			assertions.Contains(content.Text, "daemon_unavailable: "+daemonclient.LocalDaemonUnavailableMessage)
			assertions.NotContains(content.Text, "private-path")
			assertions.NotContains(content.Text, "/synthetic/archive")
			assertions.NotContains(content.Text, "private-key-value")
		})
	}
}

func TestRemoteDaemonUnavailableCodeKeepsExistingClassification(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	remote := &daemonclient.APIError{Status: 503, Code: "daemon_unavailable", Message: "remote diagnostic"}
	assertions.Nil(messages.TranslateDaemonRequestError(remote))
	_, _, err := officialToolHandler(func(context.Context, contract.Request) (*contract.Result, error) {
		return nil, contract.NewInternalError("remote", remote)
	})(t.Context(), &sdkmcp.CallToolRequest{}, nil)
	requirements.Error(err)
	assertions.Contains(err.Error(), "internal server error")
	h := &handlers{PersonFileSearcher: unavailablePersonFiles{remote}}
	result := mcptest.RunToolExpectError(t, messages.ToolSearchPersonFiles, h.SearchPersonFiles, map[string]any{"person_id": float64(7)})
	assertions.Equal("person file search failed: "+remote.Error(), mcptest.ResultText(t, result))
}

func TestDaemonBusyReportsRunningOperation(t *testing.T) {
	busy := &daemonclient.OperationInProgressError{Message: "msgvault import-mbox has been running for 19s"}
	result, err := messages.DependencyError("save deletion manifest", fmt.Errorf("backend request: %w", busy))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	assert.Equal(t, "daemon busy: msgvault import-mbox has been running for 19s; retry later", mcptest.ResultText(t, result))
}

func TestForbiddenRemoteClientErrorIsReturnedToMCPCaller(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	forbidden := &daemonclient.APIError{Status: 403, Code: "forbidden", Message: "Operation is not available to remote clients"}
	result, output, err := officialToolHandler(func(context.Context, contract.Request) (*contract.Result, error) {
		return nil, contract.NewInternalError("read stats", forbidden)
	})(t.Context(), &sdkmcp.CallToolRequest{}, nil)
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.IsError)
	assertions.Nil(output)
	requirements.Len(result.Content, 1)
	content, ok := result.Content[0].(*sdkmcp.TextContent)
	requirements.True(ok)
	assertions.Equal("forbidden: Operation is not available to remote clients", content.Text)
}
