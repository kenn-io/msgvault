package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
)

type recordingCLIRunner struct {
	*mockStore

	gotArgs []string
}

func (r *recordingCLIRunner) RunCLICommand(_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
	r.gotArgs = req.Args
	return emit(CLIRunEvent{Type: "stdout", Data: "ok\n"})
}

func TestHandleCLIRunNormalizesCanonicalCommands(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		wantArgs []string
	}{
		{
			name:     "grouped source command",
			args:     []string{"source", "slack", "add", "workspace"},
			wantArgs: []string{"add-slack", "workspace"},
		},
		{
			name:     "grouped source subcommand",
			args:     []string{"source", "beeper", "sync", "reanchor", "--account", "signal"},
			wantArgs: []string{"sync-beeper", "reanchor", "--account", "signal"},
		},
		{
			name:     "grouped import command",
			args:     []string{"import", "mbox", "user@example.com", "archive.mbox"},
			wantArgs: []string{"import-mbox", "user@example.com", "archive.mbox"},
		},
		{
			name:     "grouped env-allowed command",
			args:     []string{"source", "telegram", "add"},
			env:      map[string]string{clirun.EnvTelegramLogin: "payload"},
			wantArgs: []string{"add-telegram"},
		},
		{
			name:     "native source command stays unchanged",
			args:     []string{"source", "feeds", "sync"},
			wantArgs: []string{"source", "feeds", "sync"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingCLIRunner{mockStore: &mockStore{}}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{},
				Store:  runner,
				Logger: slog.New(slog.DiscardHandler),
			})
			body, err := json.Marshal(CLIRunRequest{Args: tc.args, Env: tc.env})
			require.NoError(err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			srv.handleCLIRun(rec, req)
			require.Equal(http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(tc.wantArgs, runner.gotArgs)
		})
	}
}

func TestCLIRunGateNormalizesCanonicalDelegatedDraft(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	grant := &agentgrant.Grant{
		Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
	}

	// Authorized canonical draft creation must wait on the operation gate with
	// the normalized legacy operation label. Without cligrammar.Legacy in
	// cliRunGateDecision, delegatedCLIRunAdmitted would reject it and skip=true.
	allowedBody, err := json.Marshal(map[string]any{"args": []string{"draft", "reply", "123"}})
	require.NoError(err)
	allowedReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(allowedBody))
	label, skip, err := cliRunGateDecision(allowedReq, requestAuthentication{Mode: AuthModeDelegated, Grant: grant})
	require.NoError(err)
	assert.False(skip, "authorized canonical delegated draft creation must acquire the operation gate")
	assert.Equal("msgvault draft-reply", label)

	// Unauthorized canonical draft deletion must skip the gate so it never blocks work.
	deniedBody, err := json.Marshal(map[string]any{"args": []string{"draft", "delete", "d1"}})
	require.NoError(err)
	deniedReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(deniedBody))
	_, skip, err = cliRunGateDecision(deniedReq, requestAuthentication{Mode: AuthModeDelegated, Grant: grant})
	require.NoError(err)
	assert.True(skip, "unadmitted canonical delegated draft command must skip the operation gate")
}
