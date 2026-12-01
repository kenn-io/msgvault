//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMailSetupIMAPRegistrationAndFirstImport(t *testing.T) {
	binary := os.Getenv("MSGVAULT_E2E_BINARY")
	if binary == "" {
		t.Skip("set MSGVAULT_E2E_BINARY to the make build binary")
	}
	binary, err := filepath.Abs(binary)
	require.NoError(t, err)
	original := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return binary, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = original })
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(""), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	logger := slog.New(slog.DiscardHandler)
	adapter := &storeAPIAdapter{store: st, config: cfg, options: invocationOptions{cfgFile: path}, logger: logger}
	srv := api.NewServer(cfg, adapter, nil, logger)
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	request := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var b bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&b).Encode(body))
		}
		req := httptest.NewRequestWithContext(t.Context(), method, path, &b)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, req)
		return response
	}
	var previousSourceID int64
	for _, count := range []int{1, 2} {
		addr, _ := testutil.StartIMAPMemServerWithSpecialUse(t, map[string]int{"INBOX": count}, nil)
		host, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		response := request(http.MethodPost, "/api/v1/cli/run", api.CLIRunRequest{Args: []string{"add-imap", "--host=" + host, "--port=" + port, "--username=" + testutil.IMAPTestUsername, "--no-tls", "--result-json"}, Env: map[string]string{"MSGVAULT_IMAP_PASSWORD": testutil.IMAPTestPassword}})
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), `"type":"complete"`)
		var stdout strings.Builder
		for _, line := range strings.Split(response.Body.String(), "\n") {
			var event api.CLIRunEvent
			if json.Unmarshal([]byte(line), &event) == nil && event.Type == "stdout" {
				stdout.WriteString(event.Data)
			}
		}
		var sourceID int64
		for _, line := range strings.Split(stdout.String(), "\n") {
			var result struct {
				SourceID int64 `json:"source_id"`
			}
			if json.Unmarshal([]byte(line), &result) == nil && result.SourceID > 0 {
				sourceID = result.SourceID
			}
		}
		require.Positive(t, sourceID, stdout.String())
		require.NotEqual(t, previousSourceID, sourceID)
		previousSourceID = sourceID
		response = request(http.MethodPost, "/api/v1/imports", api.ImportJobRequest{SourceID: sourceID})
		require.Equal(t, http.StatusAccepted, response.Code, response.Body.String())
		var job api.ImportJobResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &job))
		require.Eventually(t, func() bool {
			response = request(http.MethodGet, "/api/v1/imports/"+job.JobID, nil)
			if response.Code != http.StatusOK {
				return false
			}
			if json.Unmarshal(response.Body.Bytes(), &job) != nil {
				return false
			}
			return strings.EqualFold(job.Status, "done") || strings.EqualFold(job.Status, "failed")
		}, 30*time.Second, 100*time.Millisecond)
		require.Equal(t, "done", job.Status, job.Error)
		require.NotNil(t, job.Summary)
		assert.EqualValues(t, count, job.Summary.Added)
	}
}
