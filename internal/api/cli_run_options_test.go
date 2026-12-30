package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
)

func TestCLIRunForwardedHostPaths(t *testing.T) {
	t.Parallel()
	const key = "example-owner-key"
	inline := []string{"add-inline", "--transport", "cli", "--cli-path", "example-program"}
	subset := []string{"create-subset", "--rows=1", "--output", "example-directory"}
	for _, tc := range []struct {
		name   string
		args   []string
		header string
		value  string
		denied string
	}{
		{"direct program", inline, "", "", ""},
		{"direct output", subset, "", "", ""},
		{"forwarded program", inline, "Forwarded", "for=192.0.2.1", "--cli-path"},
		{"forwarded output", subset, "X-Forwarded-For", "192.0.2.1", "--output"},
		{"default program", []string{"add-inline", "--transport=cli"}, "Via", "1.1 proxy.example.test", ""},
		{"grouped command", []string{"source", "inline", "add", "--transport=cli", "--cli-path=example-program"}, "X-Real-IP", "192.0.2.1", "--cli-path"},
		{"grouped export", []string{"export", "subset", "--rows=1", "--output=example-directory"}, "Via", "1.1 proxy.example.test", "--output"},
		{"short output", []string{"create-subset", "--rows=1", "-o", "example-directory"}, "X-Forwarded-Proto", "https", "--output"},
		{"joined output", []string{"create-subset", "--rows=1", "-voexample-directory"}, "X-Forwarded-Prefix", "", "--output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingCLIRunner{mockStore: &mockStore{}}
			gate := &recordingOperationGate{allow: true}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIKey: key}},
				Store:  runner, Logger: testLogger(), OperationGate: gate,
			})
			body, err := json.Marshal(CLIRunRequest{Args: tc.args})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
			req.RemoteAddr = "127.0.0.1:8443"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", key)
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			if tc.denied == "" {
				require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
				assert.Equal(t, tc.args, runner.gotArgs)
				return
			}
			require.Equal(t, http.StatusForbidden, resp.Code, resp.Body.String())
			var problem apiwire.ErrorResponse
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &problem))
			assert.Equal(t, "forwarded_path_forbidden", problem.Error)
			assert.Contains(t, problem.Message, tc.denied)
			assert.NotContains(t, problem.Message, "example-")
			assert.Nil(t, runner.gotArgs)
			begin, _ := gate.counts()
			assert.Zero(t, begin)
		})
	}
}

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
