package api

import (
	"bytes"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
)

var messageSendArgs = []string{"message", "send", "--source-id=1", "--to=!chat:beeper.local", "--body=hi"}

func postMessageSend(t *testing.T, srv *Server, request CLIRunRequest, agentSecret string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(request)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if agentSecret == "" {
		srv.handleCLIRun(rec, req)
		return rec
	}
	req.Header.Set(apiprotocol.AgentTokenHeader, agentSecret)
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestCLIRunMessageSendIsOwnerOnly(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	runner := &recordingCLIRunner{mockStore: &mockStore{}}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: runner, Logger: slog.New(slog.DiscardHandler)})

	rec := postMessageSend(t, srv, CLIRunRequest{Args: messageSendArgs}, "")
	require.Equal(http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(messageSendArgs, runner.gotArgs, "the canonical path is the wire name")

	runner.gotArgs = nil
	rec = postMessageSend(t, srv, CLIRunRequest{Args: messageSendArgs, Env: map[string]string{clirun.EnvBeeperToken: "token"}}, "")
	assert.Equal(http.StatusBadRequest, rec.Code)
	assert.Contains(rec.Body.String(), "env_not_allowed")
	assert.Nil(runner.gotArgs)

	// A draft-creating agent grant cannot send.
	delegated, secret := newDelegatedTestServer(t)
	rec = postMessageSend(t, delegated, CLIRunRequest{Args: messageSendArgs}, secret)
	assert.Equal(http.StatusBadRequest, rec.Code)
	assert.Contains(rec.Body.String(), "command_not_allowed")
}

func TestCLIRunMessageSendTakesTheOperationGate(t *testing.T) {
	body, err := json.Marshal(map[string]any{"args": messageSendArgs})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
	label, skip, err := cliRunGateDecision(req, requestAuthentication{})
	require.NoError(t, err)
	assert.False(t, skip)
	assert.Equal(t, "msgvault message send", label)
}
