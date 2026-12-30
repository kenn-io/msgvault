//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/testutil"
)

type firstSyncSession struct {
	imapserver.Session

	beforeFetch func()
}

func (s *firstSyncSession) Fetch(w *imapserver.FetchWriter, set imap.NumSet, opts *imap.FetchOptions) error {
	s.beforeFetch()
	if err := s.Session.Fetch(w, set, opts); err != nil {
		return fmt.Errorf("fetch first sync messages: %w", err)
	}
	return nil
}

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
	gate := api.NewSerialOperationGate()
	sched, media := daemonjobs.New(nil, logger, daemonjobs.Combine(), gate, nil)
	t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
	adapter := &storeAPIAdapter{store: st, operationGate: gate, embeddingsScheduler: sched, config: cfg, options: invocationOptions{cfgFile: path}, logger: logger}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: adapter, Logger: logger, OperationGate: gate})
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
	// Hold the first download until the waiting write has stopped the real CLI child.
	fetching, resume := make(chan struct{}), make(chan struct{})
	beforeFetch := sync.OnceFunc(func() {
		close(fetching)
		<-resume
	})
	user := imapmemserver.NewUser(testutil.IMAPTestUsername, testutil.IMAPTestPassword)
	require.NoError(t, user.Create("INBOX", nil))
	testutil.AppendIMAPMessage(t, user, "INBOX")
	mem := imapmemserver.New()
	mem.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		InsecureAuth: true,
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &firstSyncSession{Session: mem.NewSession(), beforeFetch: beforeFetch}, nil, nil
		},
	})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	addr := ln.Addr().String()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	response := request(http.MethodPost, "/api/v1/cli/run", api.CLIRunRequest{Args: []string{"add-imap", "--host=" + host, "--port=" + port, "--username=" + testutil.IMAPTestUsername, "--no-tls", "--result-json"}, Env: map[string]string{"MSGVAULT_IMAP_PASSWORD": testutil.IMAPTestPassword}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"type":"complete"`)
	var stdout strings.Builder
	for line := range strings.SplitSeq(response.Body.String(), "\n") {
		var event api.CLIRunEvent
		if json.Unmarshal([]byte(line), &event) == nil && event.Type == "stdout" {
			stdout.WriteString(event.Data)
		}
	}
	var sourceID int64
	var identifier string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		var result struct {
			SourceID   int64  `json:"source_id"`
			Identifier string `json:"identifier"`
		}
		if json.Unmarshal([]byte(line), &result) == nil && result.SourceID > 0 {
			sourceID = result.SourceID
			identifier = result.Identifier
		}
	}
	require.Positive(t, sourceID, stdout.String())
	require.NotEmpty(t, identifier)
	t.Run("stop during startup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(adapter.invocationContext(t.Context()), 15*time.Second)
		defer cancel()
		args := cliSyncSubprocessArgs(api.CLISyncRequest{Full: true, SourceIDSet: true, SourceID: sourceID})
		child, err := newDaemonCLISubprocessCommand(ctx, args, map[string]string{daemonCLIImportCancelEnv: "1"}, "")
		require.NoError(t, err)
		child.Stdin = strings.NewReader("\n")
		output, err := child.CombinedOutput()
		require.Error(t, err)
		require.Equal(t, ExitCodeInterrupted, child.ProcessState.ExitCode(), string(output))
	})
	response = request(http.MethodPost, "/api/v1/imports", api.ImportJobRequest{Account: identifier, SourceID: sourceID})
	require.Equal(t, http.StatusAccepted, response.Code, response.Body.String())
	var job api.ImportJobResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &job))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	select {
	case <-fetching:
	case <-ctx.Done():
		require.FailNow(t, "first sync never fetched mail")
	}
	release, ok := gate.BeginRequestWorkContext(ctx, "save view")
	require.True(t, ok)
	op, err := st.GetSyncOperation(job.JobID)
	unblock()
	release()
	require.NoError(t, err)
	require.Len(t, op.Runs, 1)
	require.Equal(t, "paused", op.Runs[0].Status)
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
	assert.EqualValues(t, 1, job.Summary.Added)
}
