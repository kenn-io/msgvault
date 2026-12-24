package mcp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/mcp/contract"
)

func TestConfirmationModernStdioSDKObtainsApproval(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "confirmation-test", Version: "1"}, nil)
	var approved, executed atomic.Int32
	sdkmcp.AddTool[map[string]any, any](server, &sdkmcp.Tool{Name: "synthetic_write", InputSchema: closedObject(nil), OutputSchema: closedObject(nil)}, officialToolHandler(func(ctx context.Context, req contract.Request) (*contract.Result, error) {
		if err := req.ConfirmUserAction(ctx, "Perform synthetic action"); err != nil {
			return contract.ConfirmationToolError(err)
		}
		executed.Add(1)
		return contract.JSONResult(map[string]any{})
	}))
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	requirements.NoError(err)
	defer func() { _ = serverSession.Close() }()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "client", Version: "1"}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		assertions.Equal("Perform synthetic action", request.Params.Message)
		approved.Add(1)
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	session, err := client.Connect(ctx, clientTransport, nil)
	requirements.NoError(err)
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "synthetic_write"})
	requirements.NoError(err)
	assertions.False(result.IsError)
	assertions.Equal(int32(1), approved.Load())
	assertions.Equal(int32(1), executed.Load())
}

func TestConfirmationChallengeCrossesStatelessRequestsWithinAuthenticatedSession(t *testing.T) {
	asserts := assert.New(t)
	requires := require.New(t)
	confirmations := contract.NewConfirmationChallenges()
	arguments := map[string]any{"candidate_id": float64(7)}
	const sessionKey = "authenticated-session"
	token, err := confirmations.Issue(nil, sessionKey, ToolAcceptIdentityMatch, arguments, "Accept candidate 7?")
	requires.NoError(err)

	asserts.True(confirmations.Consume(token, nil, sessionKey, ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"))
	asserts.False(confirmations.Consume(token, nil, sessionKey, ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"),
		"confirmation challenges must be one-time")
}

func TestConfirmationChallengeCannotCrossAuthenticatedSessionsOrActions(t *testing.T) {
	asserts := assert.New(t)
	requires := require.New(t)
	confirmations := contract.NewConfirmationChallenges()
	arguments := map[string]any{"candidate_id": float64(7)}
	token, err := confirmations.Issue(nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?")
	requires.NoError(err)

	asserts.False(confirmations.Consume(token, nil, "session-b", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"))
	asserts.False(confirmations.Consume(token, nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"),
		"an attempted use from another session must consume the one-time challenge")
	token, err = confirmations.Issue(nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?")
	requires.NoError(err)
	asserts.False(confirmations.Consume(token, nil, "session-a", ToolRejectIdentityMatch, arguments, "Accept candidate 7?"))
	asserts.False(confirmations.Consume(token, nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"))
	token, err = confirmations.Issue(nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?")
	requires.NoError(err)
	asserts.False(confirmations.Consume(token, nil, "session-a", ToolAcceptIdentityMatch,
		map[string]any{"candidate_id": float64(8)}, "Accept candidate 7?"))
	asserts.False(confirmations.Consume(token, nil, "session-a", ToolAcceptIdentityMatch, arguments, "Accept candidate 7?"))
}
