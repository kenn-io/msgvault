package cmd

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type importMCPStore struct {
	*storeAPIAdapter

	requests chan api.CLISyncRequest
	release  chan struct{}
	runner   func(context.Context, api.CLISyncRequest) error
}

func (s *importMCPStore) RunCLISync(ctx context.Context, req api.CLISyncRequest, emit func(api.CLISyncEvent) error) error {
	if s.runner != nil {
		return s.runCLISyncOperationWithRunner(ctx, req, emit, func(ctx context.Context, _ []string, _ func(string, string) error) error {
			return s.runner(ctx, req)
		})
	}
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
	_, handled, err := importJobDisclosure("create_import_job", args)
	assertions.True(handled)
	var refusal *mcpserver.OperationRefusalError
	requirements.ErrorAs(err, &refusal)
	assertions.Equal("invalid_arguments", refusal.Code)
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
	for _, args := range []map[string]any{
		{"account": "archive@example.com", "limit": 3, "after": "2024-02-30"},
		{"account": "archive@example.com", "limit": 3, "after": "2024/01/01"},
		{"account": "archive@example.com", "limit": 3, "before": "2024/01/01"},
		{"account": "archive@example.com", "limit": 3, "before": "2024-02-30"},
		{"account": "archive@example.com", "limit": 3, "after": "2024-02-01", "before": "2024-01-01"},
		{"account": "archive@example.com"},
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
			cfg := config.NewDefaultConfig()
			cfg.Data.DataDir = t.TempDir()
			cfg.Analytics.AutoBuildCache = true
			refreshes := make(chan struct{}, 2)
			jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { refreshes <- struct{}{}; return nil })
			st := &importMCPStore{storeAPIAdapter: &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t), config: cfg, cacheJobs: jobs}}
			source, err := st.store.GetOrCreateSource("gmail", "archive@example.com")
			requirements.NoError(err)
			client := gmail.NewMockAPI()
			client.MessagePages = [][]string{{"one", "two", "three"}}
			for _, id := range client.MessagePages[0] {
				client.AddMessage(id, []byte("From: sender@example.com\r\nTo: archive@example.com\r\nSubject: Example\r\nMessage-ID: <"+id+"@example.com>\r\n\r\nExample body"), []string{"INBOX"})
			}
			if fail {
				client.ProfileError = errors.New("provider failed")
			}
			st.runner = func(ctx context.Context, req api.CLISyncRequest) error {
				opts := msgsync.DefaultOptions()
				opts.Limit = req.Limit
				opts.OperationID = req.OperationID
				_, syncErr := newMessageSyncer(client, st.store, opts, testInvocationWithConfig(cfg)).WithLogger(slog.New(slog.DiscardHandler)).FullWithFinalizer(ctx, source, nil)
				return syncErr
			}
			srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler)})
			t.Cleanup(func() {
				assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context())))
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), serveLifecycleTestTimeout)
				defer cancel()
				assertions.True(jobs.waitContext(ctx))
			})
			approvals := 0
			session := operationMCPSession(t, sourceOperationFixture(t, srv), []mcpserver.OperationFamily{mcpserver.OperationFamilyImports}, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
				approvals++
				return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			}})
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "create_import_job", Arguments: map[string]any{"account": "archive@example.com", "limit": 2}})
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
				ids, err := st.store.GetRandomMessageIDs(source.ID, 3)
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
			requirements.True(jobs.waitContext(ctx))
			assertions.Empty(refreshes)
		})
	}
}

type pausingImportClient struct {
	*gmail.MockAPI

	secondPage chan struct{}
}

func (c *pausingImportClient) ListMessages(ctx context.Context, query, token string) (*gmail.MessageListResponse, error) {
	if token != "" && c.secondPage != nil {
		close(c.secondPage)
		c.secondPage = nil
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.MockAPI.ListMessages(ctx, query, token)
}

func TestImportJobYieldsToWriteAndResumes(t *testing.T) {
	t.Run("resume", func(t *testing.T) { testImportYield(t, false) })
	t.Run("rescan", func(t *testing.T) { testImportYield(t, true) })
}

func testImportYield(t *testing.T, noResume bool) {
	t.Helper()
	gate := api.NewSerialOperationGate()
	logger := slog.New(slog.DiscardHandler)
	sched, media := newServeSchedulers(nil, logger, noopWorkTracker{}, gate, nil)
	t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
	st := &importMCPStore{storeAPIAdapter: &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t), embeddingsScheduler: sched, operationGate: gate, logger: logger}}
	source, err := st.store.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(t, err)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	st.config = cfg
	started := make(chan struct{})
	client := &pausingImportClient{MockAPI: gmail.NewMockAPI(), secondPage: started}
	client.MessagePages = [][]string{{"one"}, {"two"}}
	for _, id := range []string{"one", "two"} {
		client.AddMessage(id, []byte("From: sender@example.com\r\nTo: archive@example.com\r\nSubject: Example\r\nMessage-ID: <"+id+"@example.com>\r\n\r\nExample body"), []string{"INBOX"})
	}
	st.runner = func(ctx context.Context, req api.CLISyncRequest) error {
		opts := msgsync.DefaultOptions()
		opts.OperationID = req.OperationID
		opts.NoResume = req.NoResume
		_, err := newMessageSyncer(client, st.store, opts, testInvocationWithConfig(cfg)).WithLogger(logger).FullWithFinalizer(ctx, source, nil)
		return importChildExit(t, err)
	}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Logger: logger, OperationGate: gate})
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	backend := sourceOperationFixture(t, srv)
	result, err := backend.ExecuteOperation(t.Context(), "create_import_job", map[string]any{"account": source.Identifier, "noresume": noResume})
	require.NoError(t, err)
	job := operationOutput[generated.ImportJobResponse](t, result)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-started:
	case <-ctx.Done():
		require.NoError(t, ctx.Err())
	}
	release, ok := gate.BeginRequestWorkContext(ctx, "save view")
	require.True(t, ok)
	op, err := st.store.GetSyncOperation(job.JobID)
	release()
	require.NoError(t, err)
	assert.Equal(t, "running", op.Status)
	require.Len(t, op.Runs, 1)
	assert.Equal(t, "paused", op.Runs[0].Status)
	assert.False(t, op.Runs[0].ErrorMessage.Valid)
	assert.EqualValues(t, 1, op.Runs[0].MessagesProcessed)
	assert.EqualValues(t, 1, op.Runs[0].MessagesAdded)
	require.Eventually(t, func() bool {
		op, err := st.store.GetSyncOperation(job.JobID)
		return err == nil && op.Status == "done" && len(op.Runs) == 2
	}, 5*time.Second, 10*time.Millisecond)
	result, err = backend.ExecuteOperation(t.Context(), "get_import_job", map[string]any{"job_id": job.JobID})
	require.NoError(t, err)
	done := operationOutput[generated.ImportJobResponse](t, result)
	assert.EqualValues(t, 2, done.Processed)
	assert.EqualValues(t, 2, done.Added)
	assert.Zero(t, done.Skipped)
	require.NotNil(t, done.Summary)
	assert.EqualValues(t, 2, done.Summary.Added)
}

func TestImportFailureWhileWriteWaits(t *testing.T) {
	gate := api.NewSerialOperationGate()
	logger := slog.New(slog.DiscardHandler)
	sched, media := newServeSchedulers(nil, logger, noopWorkTracker{}, gate, nil)
	t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
	a := &storeAPIAdapter{store: testutil.NewSQLiteTestStore(t), embeddingsScheduler: sched, logger: logger}
	source, err := a.store.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(t, err)
	_, err = a.store.CreateSyncOperation(source.ID, "failure")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, ok := gate.BeginLabeledWorkContext(ctx, "import")
	require.True(t, ok)
	defer release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if unlock, acquired := gate.BeginRequestWorkContext(ctx, "save view"); acquired {
			unlock()
		}
	}()
	req := api.CLISyncRequest{OperationID: "failure", Full: true, YieldGate: func() bool { return false }}
	err = a.runCLISyncOperationWithRunner(ctx, req, nil, func(attempt context.Context, args []string, emit func(string, string) error) error {
		<-attempt.Done()
		return classifyDaemonCLIWaitErr(helperProcessCommand(ctx, "exit3").Run(), args, emit)
	})
	cancel()
	<-done
	require.EqualError(t, err, cliSubprocessExitSentinel)
}

func importChildExit(t *testing.T, err error) error {
	t.Helper()
	if errors.Is(err, context.Canceled) {
		return classifyDaemonCLIWaitErr(helperProcessCommand(t.Context(), "interrupted").Run(), []string{"sync-full"}, nil)
	}
	return err
}
