package cmd

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/jobctx"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type importMCPStore struct {
	*storeAPIAdapter

	requests chan api.CLISyncRequest
	release  chan struct{}
}

func (s *importMCPStore) RunCLISync(ctx context.Context, req api.CLISyncRequest, emit func(api.CLISyncEvent) error) error {
	s.requests <- req
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestMCPImportJobNativeAcceptanceAndRefusals(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := &importMCPStore{storeAPIAdapter: &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t)}, requests: make(chan api.CLISyncRequest, 1), release: make(chan struct{})}
	source, err := st.store.GetOrCreateSource("gmail", "archive@example.com")
	requirements.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: st, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { close(st.release); assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	backend := sourceOperationFixture(t, srv)
	args := map[string]any{"account": "archive@example.com", "limit": float64(25), "after": "2024-01-01", "before": "2024-02-01", "query": "label:example", "noresume": true}
	result, err := backend.ExecuteOperation(t.Context(), "create_import_job", args)
	requirements.NoError(err)
	created := operationOutput[generated.ImportJobResponse](t, result)
	assertions.Equal(generated.ImportJobResponseStatusPending, created.Status)
	req := <-st.requests
	assertions.Equal(source.ID, req.SourceID)
	assertions.Equal(25, req.Limit)
	assertions.Equal("2024-01-01", req.After)
	assertions.Equal("2024-02-01", req.Before)
	assertions.Equal("label:example", req.Query)
	assertions.True(req.NoResume)
	result, err = backend.ExecuteOperation(t.Context(), "create_import_job", args)
	requirements.NoError(err)
	assertions.True(result.IsError)
	assertions.Equal(operationFailure("sync_already_active", false).Output, result.Output)
}

func TestMCPImportDiscoveryAndDisclosure(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t)}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: st, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	backend := sourceOperationFixture(t, srv)
	assertions.Contains(backend.capabilities(), "create_import_job")
	assertions.Contains(backend.capabilities(), "get_import_job")
	capabilities, err := backend.client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	for i := range capabilities.Routes {
		if capabilities.Routes[i].OperationID == "createImportJob" {
			capabilities.Routes[i].RequestProperties = nil
		}
	}
	missing := newDaemonMCPOperations(backend.client, capabilities)
	assertions.NotContains(missing.capabilities(), "create_import_job")
	assertions.Contains(missing.capabilities(), "get_import_job")
	disclosure, err := backend.OperationDisclosure(t.Context(), "create_import_job", map[string]any{"account": " imap@example.com ", "limit": float64(3), "noresume": true})
	requirements.NoError(err)
	assertions.Contains(disclosure, `"account":"imap@example.com"`)
	assertions.Contains(disclosure, `"limit":3`)
	assertions.Contains(disclosure, `"noresume":true`)
	for _, id := range []string{"", ".", "..", "../other", "job?x=1", "job%2fother"} {
		result, err := backend.ExecuteOperation(t.Context(), "get_import_job", map[string]any{"job_id": id})
		requirements.NoError(err)
		assertions.True(result.IsError)
		assertions.Equal(operationFailure("invalid_arguments", false).Output, result.Output)
	}
}

func TestMCPImportDateValidationBeforeApproval(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	args := map[string]any{"account": " archive@example.com ", "limit": float64(3), "after": "2024-02-30"}
	input, ok := decodeImportJobArguments(args)
	requirements.True(ok)
	assertions.Equal("archive@example.com", input.Account)
	requirements.NotNil(input.After)
	assertions.Equal("2024-02-30", *input.After)
	for _, args := range []map[string]any{
		args,
		{"account": "archive@example.com", "limit": float64(3), "after": "2024/01/01"},
		{"account": "archive@example.com", "limit": float64(3), "before": "2024/01/01"},
		{"account": "archive@example.com", "limit": float64(3), "before": "2024-02-30"},
		{"account": "archive@example.com", "limit": float64(3), "after": "2024-02-01", "before": "2024-01-01"},
		{"account": "archive@example.com"},
		{"account": "archive@example.com", "limit": float64(0)},
	} {
		_, handled, err := importJobDisclosure("create_import_job", args)
		assertions.True(handled)
		var refusal *mcpserver.OperationRefusalError
		requirements.ErrorAs(err, &refusal, "%v", args)
		assertions.Equal("invalid_arguments", refusal.Code)
	}
}

func TestMCPImportSDKDateValidation(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := &importMCPStore{storeAPIAdapter: &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t)}, requests: make(chan api.CLISyncRequest, 1), release: make(chan struct{})}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: st, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { close(st.release); assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, err := st.store.GetOrCreateSource("gmail", "archive@example.com")
	requirements.NoError(err)
	approvals := 0
	session := operationMCPSession(t, sourceOperationFixture(t, srv), []mcpserver.OperationFamily{mcpserver.OperationFamilyImports}, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approvals++
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	// Each case fails either the published tool schema or the disclosure that
	// precedes approval. One of each goes through the protocol.
	for _, args := range []map[string]any{
		{"account": "archive@example.com", "limit": 3, "after": "2024-02-30"},
		{"account": "archive@example.com", "limit": 0},
	} {
		result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "create_import_job", Arguments: args})
		requirements.NoError(callErr)
		assertions.True(result.IsError, "%v", args)
		assertions.Zero(approvals)
	}
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "create_import_job", Arguments: map[string]any{"account": "archive@example.com", "limit": 3, "after": "2024-02-29"}})
	requirements.NoError(err)
	assertions.False(result.IsError)
	assertions.Equal(1, approvals)
	<-st.requests
}

func TestMCPImportRealWorker(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
			for _, id := range []string{"one", "two", "three"} {
				testutil.AppendIMAPRawMessage(t, user, "INBOX", []byte("From: sender@example.com\r\nTo: archive@example.com\r\nSubject: Example\r\nMessage-ID: <"+id+"@example.com>\r\n\r\nExample body"))
			}
			archive, source, cfg, _ := scheduledIMAPSyncFixture(t, addr)
			if fail {
				requirements.NoError(archive.UpdateSourceSyncConfig(t.Context(), source.ID, `{"host":42}`))
			}
			cfg.Analytics.AutoBuildCache = true
			refreshes := make(chan struct{}, 2)
			jobs := daemonanalytics.NewJobs(t.Context(), nil, nil, func(context.Context, daemonanalytics.RefreshMode) error { refreshes <- struct{}{}; return nil })
			st := &storeAPIAdapter{store: archive, config: cfg, cacheJobs: jobs}
			srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler)})
			t.Cleanup(func() {
				assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context())))
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), serveLifecycleTestTimeout)
				defer cancel()
				assertions.True(jobs.WaitContext(ctx))
			})
			approvals := 0
			session := operationMCPSession(t, sourceOperationFixture(t, srv), []mcpserver.OperationFamily{mcpserver.OperationFamilyImports}, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
				approvals++
				return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			}})
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "create_import_job", Arguments: map[string]any{"account": source.Identifier, "limit": 2}})
			requirements.NoError(err)
			created := loopToolOutput[generated.ImportJobResponse](t, result)
			assertions.Equal(1, approvals)
			want := generated.ImportJobResponseStatusDone
			if fail {
				want = generated.ImportJobResponseStatusFailed
			}
			var polled generated.ImportJobResponse
			requirements.Eventually(func() bool {
				result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_import_job", Arguments: map[string]any{"job_id": created.JobID}})
				if callErr != nil || result.IsError {
					return false
				}
				polled = loopToolOutput[generated.ImportJobResponse](t, result)
				return polled.Status == want
			}, 10*time.Second, 20*time.Millisecond)
			if fail {
				requirements.NotNil(polled.ErrorData)
				assertions.Equal("import failed", *polled.ErrorData)
			} else {
				assertions.EqualValues(2, polled.Added)
			}
			if !fail {
				ids, err := st.store.GetRandomMessageIDs(t.Context(), source.ID, 3)
				requirements.NoError(err)
				requirements.Len(ids, 2)
				for _, id := range ids {
					body, bodyErr := st.store.GetMessageBodyText(t.Context(), id)
					requirements.NoError(bodyErr)
					assertions.Contains(body, "Example body")
				}
			}
			select {
			case <-refreshes:
			case <-time.After(10 * time.Second):
				requirements.FailNow("cache refresh was not queued")
			}
			ctx, cancel := context.WithTimeout(t.Context(), serveLifecycleTestTimeout)
			defer cancel()
			requirements.True(jobs.WaitContext(ctx))
			assertions.Empty(refreshes)
		})
	}
}

// Serial because the synthetic Gmail transport replaces http.DefaultTransport.
func TestImportFailureWhileWriteWaits(t *testing.T) {
	_, restore := seedTokenEnv(t, gmailOnlyTokenJSON)
	defer restore()
	cfg, err := config.Load("", os.Getenv("MSGVAULT_HOME"))
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	// Discovery records this error before it starts the ready Gmail account.
	bad, err := st.GetOrCreateSource("imap", "bad@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), bad.ID, `{"host":42}`))
	source, err := st.GetOrCreateSource("gmail", scopeEscalationAccount)
	require.NoError(t, err)
	_, err = st.CreateSyncOperation(source.ID, "failure")
	require.NoError(t, err)

	gate := api.NewSerialOperationGate()
	logger := slog.New(slog.DiscardHandler)
	sched, media := daemonjobs.New(nil, logger, daemonjobs.Combine(), gate, nil)
	t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
	a := &storeAPIAdapter{store: st, config: cfg, embeddingsScheduler: sched, logger: logger}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, ok := gate.BeginLabeledWorkContext(ctx, "import")
	require.True(t, ok)
	defer release()

	// Queue the writer only once Gmail is in flight. The import owns the gate,
	// so the request stays blocked until the scheduler cancels the attempt.
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var cause error
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "gmail.googleapis.com", r.URL.Host)
		if unlock, acquired := gate.BeginRequestWorkContext(r.Context(), "save view"); acquired {
			unlock()
			assert.Fail(t, "writer acquired the gate during import")
		}
		cause = context.Cause(r.Context())
		return nil, r.Context().Err()
	})
	req := api.CLISyncRequest{OperationID: "failure", Full: true, YieldGate: func() bool {
		assert.Fail(t, "a provider failure must not retry")
		return false
	}}
	var stderr strings.Builder
	err = a.RunCLISync(ctx, req, func(event api.CLISyncEvent) error {
		assert.NotEqual(t, "outcome", event.Type)
		if event.Type == "stderr" {
			stderr.WriteString(event.Data)
		}
		return nil
	})
	require.ErrorIs(t, cause, jobctx.ErrYieldedToWaiter)
	require.NoError(t, ctx.Err())
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.NotErrorIs(t, err, errCLIInterrupted)
	assert.Contains(t, stderr.String(), "bad@example.test: malformed sync_config")
	op, err := st.GetSyncOperation("failure")
	require.NoError(t, err)
	assert.Equal(t, "failed", op.Status)
	assert.True(t, op.FinishedAt.Valid)
}
