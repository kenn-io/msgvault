package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importcmd"
)

func markDaemonCLISubprocessForTest(t *testing.T) {
	t.Helper()
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
}

type daemonCLIRunTestRequest struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
	Cwd  string            `json:"cwd"`
}

type daemonCLIAddCalendarPlanTestRequest struct {
	Email            string `json:"email"`
	OAuthApp         string `json:"oauth_app"`
	OAuthAppExplicit bool   `json:"oauth_app_explicit"`
	Headless         bool   `json:"headless"`
}

type daemonCLIEmbeddingsPlanTestRequest struct {
	Operation    string `json:"operation"`
	GenerationID int64  `json:"generation_id"`
	Force        bool   `json:"force"`
}

type daemonCLIDeleteStagedPlanTestRequest struct {
	BatchID             string `json:"batch_id"`
	Permanent           bool   `json:"permanent"`
	Yes                 bool   `json:"yes"`
	DryRun              bool   `json:"dry_run"`
	List                bool   `json:"list"`
	Account             string `json:"account"`
	RemoteDeleteEnabled bool   `json:"remote_delete_enabled"`
}

type daemonCLIDeduplicatePlanTestRequest struct {
	PlanProtocol               string `json:"plan_protocol"`
	Account                    string `json:"account"`
	Collection                 string `json:"collection"`
	Prefer                     string `json:"prefer"`
	ContentHash                bool   `json:"content_hash"`
	DeleteDupsFromSourceServer bool   `json:"delete_dups_from_source_server"`
}

func newDaemonCLIRunnerTestServer(
	t *testing.T,
	checkRequest func(daemonCLIRunTestRequest),
	events ...string,
) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/run", daemonCLIRunTestHandler(t, requests, checkRequest, events...))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}

func newDaemonCLIAddCalendarTestServer(
	t *testing.T,
	checkPlan func(daemonCLIAddCalendarPlanTestRequest),
	planResponse map[string]any,
	checkRun func(daemonCLIRunTestRequest),
	events ...string,
) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	if planResponse == nil {
		planResponse = map[string]any{"needs_scope_escalation": false}
	}

	planRequests := &atomic.Int32{}
	runRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/add-calendar/plan", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "plan method")
		planRequests.Add(1)

		var req daemonCLIAddCalendarPlanTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode plan request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if checkPlan != nil {
			checkPlan(req)
		}

		w.Header().Set("Content-Type", "application/json")
		if !assert.NoError(t, json.NewEncoder(w).Encode(planResponse), "write plan response") {
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/run", daemonCLIRunTestHandler(t, runRequests, checkRun, events...))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, runRequests, planRequests
}

func newDaemonCLIEmbeddingsTestServer(
	t *testing.T,
	checkPlan func(daemonCLIEmbeddingsPlanTestRequest),
	planResponse map[string]any,
	checkRun func(daemonCLIRunTestRequest),
	events ...string,
) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	if planResponse == nil {
		planResponse = map[string]any{"needs_confirmation": false}
	}

	planRequests := &atomic.Int32{}
	runRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/embeddings/plan", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "plan method")
		planRequests.Add(1)

		var req daemonCLIEmbeddingsPlanTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode plan request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if checkPlan != nil {
			checkPlan(req)
		}

		w.Header().Set("Content-Type", "application/json")
		if !assert.NoError(t, json.NewEncoder(w).Encode(planResponse), "write plan response") {
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/run", daemonCLIRunTestHandler(t, runRequests, checkRun, events...))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, runRequests, planRequests
}

func newDaemonCLIDeleteStagedTestServer(
	t *testing.T,
	checkPlan func(daemonCLIDeleteStagedPlanTestRequest),
	planResponse map[string]any,
	checkRun func(daemonCLIRunTestRequest),
	events ...string,
) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	if planResponse == nil {
		planResponse = map[string]any{"needs_execution": false}
	}

	planRequests := &atomic.Int32{}
	runRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/delete-staged/plan", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "plan method")
		planRequests.Add(1)

		var req daemonCLIDeleteStagedPlanTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode plan request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if checkPlan != nil {
			checkPlan(req)
		}

		w.Header().Set("Content-Type", "application/json")
		if !assert.NoError(t, json.NewEncoder(w).Encode(planResponse), "write plan response") {
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/run", daemonCLIRunTestHandler(t, runRequests, checkRun, events...))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, runRequests, planRequests
}

func newDaemonCLIDeduplicateTestServer(
	t *testing.T,
	checkPlan func(daemonCLIDeduplicatePlanTestRequest),
	planResponse map[string]any,
	checkRun func(daemonCLIRunTestRequest),
	events ...string,
) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	if planResponse == nil {
		planResponse = map[string]any{"items": []map[string]any{}}
	}

	planRequests := &atomic.Int32{}
	runRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "api_schema_version": api.APISchemaVersion,
		})) {
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/deduplicate/plan", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "plan method")
		planRequests.Add(1)

		var req daemonCLIDeduplicatePlanTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode plan request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, apiprotocol.DeduplicatePlanProtocol, req.PlanProtocol, "plan protocol")
		if checkPlan != nil {
			checkPlan(req)
		}

		w.Header().Set("Content-Type", "application/json")
		if !assert.NoError(t, json.NewEncoder(w).Encode(planResponse), "write plan response") {
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/run", daemonCLIRunTestHandler(t, runRequests, checkRun, events...))

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, runRequests, planRequests
}

func daemonCLIRunTestHandler(
	t *testing.T,
	requests *atomic.Int32,
	checkRequest func(daemonCLIRunTestRequest),
	events ...string,
) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "method")
		requests.Add(1)

		var req daemonCLIRunTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if checkRequest != nil {
			checkRequest(req)
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		if len(events) == 0 {
			_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
			return
		}
		for _, event := range events {
			_, _ = w.Write([]byte(event + "\n"))
		}
	}
}

func configureRemoteDaemonForTest(t *testing.T, url string, configs ...*config.Config) context.Context {
	t.Helper()
	cfg := &config.Config{}
	if len(configs) > 0 && configs[0] != nil {
		cfg = configs[0]
	}
	if cfg.HomeDir == "" {
		cfg.HomeDir = t.TempDir()
	}
	cfg.Remote.URL = url
	cfg.Remote.AllowInsecure = true
	return testInvocationContext(t.Context(), cfg, invocationOptions{})
}

func TestDaemonCLIArgsFromCobraForwardsCommandFlagsAndPositionals(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var (
		yes    bool
		kind   string
		labels []string
	)
	cmd := &cobra.Command{
		Use: "import-mbox <identifier> <export-file>",
		RunE: func(cmd *cobra.Command, args []string) error {
			got, err := daemonCLIArgsFromCobra(cmd, args)
			require.NoError(err, "daemon args")
			assert.Equal([]string{
				"import-mbox",
				"--label=inbox",
				"--label=archive",
				"--source-type=hey",
				"--yes",
				"--",
				"-reader@example.org",
				"/tmp/export.mbox",
			}, got, "daemon args")
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "source-type", "mbox", "")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "")
	cmd.Flags().BoolVar(&yes, "yes", false, "")
	cmd.SetArgs([]string{
		"--label", "inbox,archive",
		"--source-type", "hey",
		"--yes",
		"--",
		"-reader@example.org",
		"/tmp/export.mbox",
	})

	require.NoError(cmd.Execute(), "execute")
}

func TestRunDaemonCLICommandHTTPOmitsCallerCwdForConfiguredRemote(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{"import-mbox", "alice@example.com", "export.mbox"}, req.Args, "args")
		assert.Empty(req.Cwd, "configured remote must not receive caller-local cwd")
	}, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	require.NoError(runDaemonCLICommandHTTPFromCobra(cmd, []string{"alice@example.com", "export.mbox"}), "run daemon command")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
}

func TestDaemonCLIRunCwdUsesCallerCwdForLocalDaemon(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	cwd, err := os.Getwd()
	require.NoError(err, "get cwd")

	got, err := daemonCLIRunCwd(HTTPStoreInfo{Kind: HTTPStoreLocalDaemon}, true)

	require.NoError(err, "daemonCLIRunCwd")
	assert.Equal(cwd, got, "local daemon cwd")
}

func TestDaemonCLIRunCwdRejectsCallerFilesForConfiguredRemote(t *testing.T) {
	got, err := daemonCLIRunCwd(HTTPStoreInfo{Kind: HTTPStoreConfiguredRemote}, true)

	require.ErrorContains(t, err, "run it on the daemon host with --local")
	assert.Empty(t, got)
}

func TestDaemonCLIArgsFromCobraHandlesNestedCommandsAndFalseBool(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	root := &cobra.Command{Use: "msgvault"}
	parent := &cobra.Command{Use: "import"}
	var includeSMS = true
	child := &cobra.Command{
		Use: "synctech <path>",
		RunE: func(cmd *cobra.Command, args []string) error {
			got, err := daemonCLIArgsFromCobra(cmd, args)
			require.NoError(err, "daemon args")
			assert.Equal([]string{
				"import",
				"synctech",
				"--sms=false",
				"/tmp/sms.csv",
			}, got, "daemon args")
			return nil
		},
	}
	child.Flags().BoolVar(&includeSMS, "sms", true, "")
	parent.AddCommand(child)
	root.AddCommand(parent)
	root.SetArgs([]string{"import", "synctech", "--sms=false", "/tmp/sms.csv"})

	require.NoError(root.Execute(), "execute")
}

func TestDaemonCLIArgsFromCobraForwardsLoggingButSkipsOtherRootPersistentFlags(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var cfgFile, logLevelFlag string
	var verbose, logSQLFlag bool
	var slowMs int64
	root := &cobra.Command{Use: "msgvault"}
	root.PersistentFlags().StringVar(&cfgFile, "config", "", "")
	root.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "")
	root.PersistentFlags().StringVar(&logLevelFlag, "log-level", "", "")
	root.PersistentFlags().BoolVar(&logSQLFlag, "log-sql", false, "")
	root.PersistentFlags().Int64Var(&slowMs, "log-sql-slow-ms", 0, "")

	child := &cobra.Command{
		Use: "deduplicate",
		RunE: func(cmd *cobra.Command, args []string) error {
			got, err := daemonCLIArgsFromCobra(cmd, args)
			require.NoError(err, "daemon args")
			// --config is re-resolved by the daemon and stripped; the logging
			// flags express per-invocation intent and pass through (sorted by
			// flag name alongside the command's own flags).
			assert.Equal([]string{
				"deduplicate",
				"--dry-run",
				"--log-level=debug",
				"--log-sql",
				"--log-sql-slow-ms=250",
				"--verbose",
			}, got, "daemon args")
			return nil
		},
	}
	var dryRun bool
	child.Flags().BoolVar(&dryRun, "dry-run", false, "")
	root.AddCommand(child)
	root.SetArgs([]string{
		"--config", "/tmp/config.toml",
		"--log-level", "debug",
		"--log-sql",
		"--log-sql-slow-ms", "250",
		"--verbose",
		"deduplicate", "--dry-run",
	})

	require.NoError(root.Execute(), "execute")
}

type interruptOnOutput struct {
	bytes.Buffer

	cancel context.CancelFunc
}

func (out *interruptOnOutput) Write(p []byte) (int, error) {
	n, _ := out.Buffer.Write(p)
	out.cancel()
	return n, nil
}

func TestDaemonMailImportInterruptAfterIdentityDisconnects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/v1/cli/runs/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("POST /api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, `{"type":"stdout","data":"Confirmed identity: me@example.com\n"}`+"\n")
		assert.NoError(t, http.NewResponseController(w).Flush())
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			assert.Fail(t, "import did not disconnect")
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(configureRemoteDaemonForTest(t, srv.URL))
	defer cancel()
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(ctx)
	out := &interruptOnOutput{cancel: cancel}
	cmd.SetOut(out)
	err := runDaemonCLICommandHTTPFromCobra(cmd, []string{"me@example.com", "archive"})
	require.ErrorAs(t, err, new(*mailImportInterruptedError))
	assert.Equal(t, "Confirmed identity: me@example.com\nImport interrupted. Run again to resume.\n", out.String())
}

func TestDaemonMailImportInterruptDrainsSummary(t *testing.T) {
	for _, name := range []string{"import-mbox", "import-pst"} {
		t.Run(name, func(t *testing.T) {
			stopped := make(chan string, 1)
			mux := http.NewServeMux()
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithCancel(configureRemoteDaemonForTest(t, srv.URL))
			defer cancel()
			mux.HandleFunc("DELETE /api/v1/cli/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
				stopped <- r.PathValue("id")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"status":"stopping"}`)
			})
			mux.HandleFunc("POST /api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
				var req api.CLIRunRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) || !assert.NotEmpty(t, req.RunID) {
					return
				}
				cancel()
				select {
				case id := <-stopped:
					assert.Equal(t, req.RunID, id)
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					assert.Fail(t, "missing cancellation request")
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, `{"type":"stdout","data":"Import interrupted. "}
{"type":"stdout","data":"Run again to resume.\nImported: 42\n"}
{"type":"outcome","data":"interrupted"}
{"type":"error","error":"context canceled"}
`)
			})
			cmd := &cobra.Command{Use: name}
			cmd.SetContext(ctx)
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := runDaemonCLICommandHTTPFromCobra(cmd, []string{"me@example.com", "archive"})
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorAs(t, err, new(*mailImportInterruptedError))
			assert.Equal(t, "Import interrupted. Run again to resume.\nImported: 42\n", out.String())
		})
	}
}

func TestDaemonMailImportInterruptedBeforeSend(t *testing.T) {
	ctx, cancel := context.WithCancel(configureRemoteDaemonForTest(t, "http://127.0.0.1:1"))
	cancel()
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := runDaemonCLICommandHTTPFromCobra(cmd, []string{"me@example.com", "archive"})
	require.ErrorAs(t, err, new(*mailImportInterruptedError))
	assert.Equal(t, "Import interrupted. Run again to resume.\n", out.String())
}

func TestDaemonMailImportInterruptedBeforeChild(t *testing.T) {
	srv, _ := newDaemonCLIRunnerTestServer(t, nil,
		`{"type":"outcome","data":"interrupted"}`,
		`{"type":"error","error":"context canceled"}`)
	cmd := &cobra.Command{Use: "import-mbox"}
	cmd.SetContext(configureRemoteDaemonForTest(t, srv.URL))
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := runDaemonCLICommandHTTPFromCobra(cmd, []string{"me@example.com", "archive"})
	require.ErrorAs(t, err, new(*mailImportInterruptedError))
	assert.Equal(t, importcmd.MailInterrupted+"\n", out.String())
}

func TestDaemonMailImportInterruptedDuringStartup(t *testing.T) {
	cfg := lifecycleTestConfig(t.TempDir())
	lock, ok := acquireBackgroundLaunchLock(cfg.Data.DataDir)
	require.True(t, ok)
	defer func() { _ = lock.Unlock() }()
	ctx, cancel := context.WithCancel(withStoreResolverConfig(t, cfg))
	cancel()
	cmd := &cobra.Command{Use: "import-pst"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, []string{"me@example.com", "archive"})
	require.ErrorAs(t, err, new(*mailImportInterruptedError))
	assert.Equal(t, importcmd.MailInterrupted+"\n", out.String())
}

func TestLocalFileImportsRejectConfiguredRemote(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, "")
	server, requests := newDaemonCLIRunnerTestServer(t, nil)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	sms, whatsApp := newImportSynctechSMSCmd(forwardImport), newImportWhatsAppCmd(forwardImport)
	require.NoError(t, sms.Flags().Set("owner-phone", "+12025550123"))
	require.NoError(t, whatsApp.Flags().Set("phone", "+12025550123"))

	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{newImportMboxCmd(forwardImport), []string{"alice@example.com", "export.mbox"}},
		{newImportPstCmd(forwardImport), []string{"alice@example.com", "export.pst"}},
		{newImportEmlxCmd(forwardImport), []string{"Mail"}},
		{newImportGvoiceCmd(forwardImport), []string{"Voice"}},
		{newImportMessengerCmd(forwardImport), []string{"messages"}},
		{sms, []string{"backup.xml"}},
		{newImportImessageCmd(forwardImport), nil},
		{whatsApp, []string{"msgstore.db"}},
	} {
		t.Run(tc.cmd.Name(), func(t *testing.T) {
			cmd := &cobra.Command{Use: tc.cmd.Use}
			cmd.SetContext(ctx)
			require.ErrorContains(t, tc.cmd.RunE(cmd, tc.args), "run it on the daemon host with --local")
		})
	}
	assert.Zero(t, requests.Load())
}
