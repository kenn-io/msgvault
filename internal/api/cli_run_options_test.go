package api

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
)

func TestCLIRunOptionsOnlyTheDaemonMaySet(t *testing.T) {
	t.Parallel()
	const token = "runtime-secret"
	inlineArgs := []string{"add-inline", "--transport=cli", "--cli-path=/tmp/program"}
	for _, tc := range []struct {
		name          string
		args          []string
		apiKey, proof string
		wantStatus    int
		wantError     string
	}{
		{name: "logging flags", args: []string{"add-calendar", "--log-level", "debug", "-v"}, wantStatus: http.StatusOK},
		{name: "config", args: []string{"add-calendar", "--config=/tmp/other.toml"}, wantStatus: http.StatusBadRequest, wantError: "--config is set by the daemon"},
		{name: "config after a terminator used as a value", args: []string{"add-calendar", "--account", "--", "--config", "/tmp/other.toml"}, wantStatus: http.StatusBadRequest, wantError: "--config is set by the daemon"},
		{name: "home with an API key", args: []string{"gc", "--home", "/tmp"}, apiKey: "owner-key", wantStatus: http.StatusBadRequest, wantError: "--home is set by the daemon"},
		{name: "log file", args: []string{"gc", "--no-log-file=false", "--log-file=/tmp/log"}, wantStatus: http.StatusBadRequest, wantError: "--no-log-file is set by the daemon"},
		{name: "program without proof", args: inlineArgs, wantStatus: http.StatusForbidden, wantError: "owner_proof_required"},
		{name: "program with a forged proof", args: inlineArgs, proof: "forged", wantStatus: http.StatusBadRequest, wantError: "invalid_grant_preflight"},
		{name: "program with the runtime token", args: inlineArgs, proof: token, wantStatus: http.StatusOK},
		{name: "program with an API key", args: inlineArgs, apiKey: "owner-key", wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runs := 0
			st := &mockStore{runFunc: func(_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
				runs++
				assert.False(t, req.GrantDecided)
				return emit(CLIRunEvent{Type: cliStreamEventTypeComplete})
			}}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIKey: tc.apiKey}}, Store: st, Logger: testLogger(), ShutdownToken: token,
			})
			body, err := json.Marshal(CLIRunRequest{Args: tc.args})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			if tc.apiKey != "" {
				req.Header.Set("X-Api-Key", tc.apiKey)
			}
			if tc.proof != "" {
				req.Header.Set(apiprotocol.DaemonRuntimeTokenHeader, tc.proof)
			}
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(t, tc.wantStatus, resp.Code, resp.Body.String())
			assert.Contains(t, resp.Body.String(), tc.wantError)
			if tc.wantStatus == http.StatusOK {
				assert.Equal(t, 1, runs)
			} else {
				assert.Zero(t, runs)
			}
		})
	}
}
