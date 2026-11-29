package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

type sweepCLIFixture struct {
	*storeAPIAdapter

	deps    personSweepCommandDeps
	request api.CLIRunRequest
}

func (f *sweepCLIFixture) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	f.request = req
	root := &cobra.Command{Use: "msgvault", SilenceErrors: true, SilenceUsage: true}
	person := &cobra.Command{Use: "person"}
	person.AddCommand(newPersonSweepCommand(f.deps))
	person.AddCommand(newPersonProviderCommand(localPersonProviderDeps(f.deps.config(), f.store, nil)))
	root.AddCommand(person)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(req.Args)
	if err := root.ExecuteContext(ctx); err != nil {
		if emitErr := emit(api.CLIRunEvent{Type: "stderr", Data: "Error: " + err.Error() + "\n"}); emitErr != nil {
			return emitErr
		}
		return errors.New(cliSubprocessExitSentinel)
	}
	return emit(api.CLIRunEvent{Type: "stdout", Data: out.String()})
}

func newSweepMCPBackend(t *testing.T, deps personSweepCommandDeps, st *store.Store) (*daemonMCPOperations, *sweepCLIFixture) {
	t.Helper()
	fixture := &sweepCLIFixture{storeAPIAdapter: &storeAPIAdapter{store: st}, deps: deps}
	conf := config.NewDefaultConfig()
	conf.Data.DataDir = t.TempDir()
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{Config: conf, Store: fixture, Logger: slog.New(slog.DiscardHandler)}).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	caps, err := client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	backend := newDaemonMCPOperations(client, caps)
	require.Subset(t, backend.capabilities(), []string{"get_people_sweep_status", "list_people_sweep_history", "run_people_sweep"})
	return backend, fixture
}

func sweepResultJSON(t *testing.T, result *mcpserver.OperationResult) string {
	t.Helper()
	encoded, err := json.Marshal(result.Output)
	require.NoError(t, err)
	return string(encoded)
}

func TestPeopleSweepThroughDaemonRouterAndCobra(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, personID, cfg := newPersonSweepCommandStore(t, false)
	profile, err := cfg.Profile()
	require.NoError(err)
	_, err = st.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{ID: "run-fixture", Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, ProgramFingerprint: "program", CatalogFingerprint: "catalog", ProviderFingerprint: profile.Fingerprint, StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(err)
	backend, fixture := newSweepMCPBackend(t, localPersonSweepCommandDeps(cfg, st), st)
	run := func(args map[string]any) map[string]any {
		merged := map[string]any{"provider_fingerprint": profile.Fingerprint, "limit": 1}
		for key, value := range args {
			merged[key] = value
		}
		return merged
	}
	result, err := backend.ExecuteOperation(t.Context(), "get_people_sweep_status", nil)
	require.NoError(err)
	require.False(result.IsError)
	status, ok := result.Output.(*mcpserver.SweepStatus)
	require.True(ok)
	assert.Equal(cfg.Enabled, status.Enabled)
	assert.Equal(cfg.Schedule, status.Schedule)
	assert.Equal("default", status.Provider)
	assert.Equal(profile.Fingerprint, status.ProviderFingerprint)
	assert.Equal(cfg.WorkBatchSize, status.WorkBatchSize)
	assert.Empty(fixture.request.Env)
	assert.Empty(fixture.request.Cwd)

	disclosure, err := backend.OperationDisclosure(t.Context(), "run_people_sweep", run(map[string]any{"person_id": 7, "limit": 3, "backstop": true}))
	require.NoError(err)
	assert.JSONEq(fmt.Sprintf(`{"operation":"run_people_sweep","provider":"default","provider_fingerprint":%q,"limit":3,"work_batch_size":%d,"person_id":7,"backstop":true,"scope":"Process only this tracked person, using this provider and its existing consent."}`, profile.Fingerprint, cfg.WorkBatchSize), disclosure)
	disclosure, err = backend.OperationDisclosure(t.Context(), "run_people_sweep", run(map[string]any{"backstop": true}))
	require.NoError(err)
	assert.Contains(disclosure, `"scope":"Make backstop work due now for every tracked person, then process up to limit of them`)
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"provider_fingerprint": strings.Repeat("0", 64)}, "provider_changed"},
		{map[string]any{"limit": cfg.WorkBatchSize + 1}, "invalid_limit"},
		{map[string]any{"provider_fingerprint": nil}, invalidArguments},
		{map[string]any{"limit": nil}, invalidArguments},
	} {
		args := run(tc.args)
		for key, value := range args {
			if value == nil {
				delete(args, key)
			}
		}
		_, err := backend.OperationDisclosure(t.Context(), "run_people_sweep", args)
		refusal, ok := errors.AsType[*mcpserver.OperationRefusalError](err)
		require.True(ok, tc.want)
		assert.Equal(tc.want, refusal.Code)
	}

	result, err = backend.ExecuteOperation(t.Context(), "list_people_sweep_history", map[string]any{"limit": 2})
	require.NoError(err)
	require.False(result.IsError)
	history, ok := result.Output.(*mcpserver.SweepHistory)
	require.True(ok)
	require.Len(history.Runs, 1)
	assert.Equal(string(peoplesweep.RunManual), history.Runs[0].Kind)
	assert.Equal(string(peoplesweep.RunIncremental), history.Runs[0].Mode)
	assert.Empty(history.Attempts)
	result, err = backend.ExecuteOperation(t.Context(), "list_people_sweep_history", map[string]any{"provider": "default"})
	require.NoError(err)
	require.False(result.IsError)
	filtered, ok := result.Output.(*mcpserver.SweepHistory)
	require.True(ok)
	require.Len(filtered.Runs, 1)
	assert.Equal(history.Runs[0], filtered.Runs[0])
	assert.Empty(fixture.request.Env)
	result, err = backend.ExecuteOperation(t.Context(), "list_people_sweep_history", map[string]any{"provider": "missing"})
	require.NoError(err)
	assert.True(result.IsError)

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"provider_fingerprint": strings.Repeat("0", 64)}, "provider_changed"},
		{map[string]any{"person_id": personID}, "person_not_tracked"},
		{map[string]any{"limit": cfg.WorkBatchSize + 1}, "invalid_limit"},
	} {
		result, err = backend.ExecuteOperation(t.Context(), "run_people_sweep", run(tc.args))
		require.NoError(err)
		require.True(result.IsError)
		assert.JSONEq(fmt.Sprintf(`{"error":%q,"operation_may_have_completed":false}`, tc.want), sweepResultJSON(t, result))
	}
	assert.Contains(fixture.request.Args, "--if-fingerprint="+profile.Fingerprint)
	assert.Contains(fixture.request.Args, fmt.Sprintf("--limit=%d", cfg.WorkBatchSize+1))
	runs, err := st.ListPersonSweepRuns(t.Context(), peoplesweep.RunFilter{Limit: 10})
	require.NoError(err)
	assert.Len(runs, 1, "refused runs must not start")

	cfg.Enabled = false
	fixture.deps = localPersonSweepCommandDeps(cfg, st)
	result, err = backend.ExecuteOperation(t.Context(), "run_people_sweep", run(nil))
	require.NoError(err)
	require.True(result.IsError)
	assert.JSONEq(`{"error":"people_sweep_disabled","operation_may_have_completed":false}`, sweepResultJSON(t, result))
	_, err = backend.OperationDisclosure(t.Context(), "run_people_sweep", run(nil))
	refusal, ok := errors.AsType[*mcpserver.OperationRefusalError](err)
	require.True(ok)
	assert.Equal("people_sweep_disabled", refusal.Code)
	assert.Empty(fixture.request.Env)
}

// An approved run of one synthetic tracked person goes through the daemon CLI
// route and the production worker, and leaves the other tracked person alone.
func TestPeopleSweepApprovedRunUsesProductionWorker(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, selected, cfg := newPersonSweepCommandStore(t, true)
	participantID, err := st.EnsureParticipant("other@example.test", "Other Person", "example.test")
	require.NoError(err)
	other, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(err)
	_, err = st.SetPersonTrackingContext(t.Context(), other.ID, true)
	require.NoError(err)
	t.Setenv("TEST_PROVIDER_KEY", "synthetic-test-value")
	profile, err := cfg.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "synthetic-test")
	require.NoError(err)
	deps := localPersonSweepCommandDeps(cfg, st)
	dataDir := t.TempDir()
	deps.newRunner = func(sweep peoplesweep.Config, commandStore personSweepCommandStore) (personSweepRunner, error) {
		full := config.NewDefaultConfig()
		full.Data.DataDir = dataDir
		full.People.Sweep = sweep
		return newProductionPersonSweepWorker(full, commandStore.(*store.Store))
	}
	readOtherWork := func() [4]any {
		var row [4]any
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT dirty_through_sequence, available_at, attempt_count, updated_at
			FROM person_sweep_work WHERE person_id = ?`), other.ID).Scan(&row[0], &row[1], &row[2], &row[3]))
		return row
	}
	otherWork := readOtherWork()
	backend, _ := newSweepMCPBackend(t, deps, st)
	args := map[string]any{"person_id": selected, "limit": 1, "backstop": true, "provider_fingerprint": profile.Fingerprint}
	_, err = backend.OperationDisclosure(t.Context(), "run_people_sweep", args)
	require.NoError(err)
	result, err := backend.ExecuteOperation(t.Context(), "run_people_sweep", args)
	require.NoError(err)
	require.False(result.IsError, sweepResultJSON(t, result))
	receipt, ok := result.Output.(*mcpserver.SweepRun)
	require.True(ok)
	assert.NotEmpty(receipt.RunID)
	assert.Equal(1, receipt.PeopleAttempted)
	assert.Equal(1, receipt.PeopleSucceeded)

	result, err = backend.ExecuteOperation(t.Context(), "list_people_sweep_history", map[string]any{"limit": 5})
	require.NoError(err)
	require.False(result.IsError)
	history, ok := result.Output.(*mcpserver.SweepHistory)
	require.True(ok)
	require.Len(history.Runs, 1)
	assert.Equal(1, history.Runs[0].Successes)
	require.Len(history.Attempts, 1)
	assert.Equal(selected, history.Attempts[0].PersonID)
	assert.Equal(otherWork, readOtherWork(), "tracking queued this work; the run must not touch it")
	var cursors int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM person_sweep_cursors WHERE person_id = ?"), other.ID).Scan(&cursors))
	assert.Zero(cursors)
}

func TestPeopleSweepToolsNeedDaemonSweepContract(t *testing.T) {
	routes := []apiprotocol.MCPRouteDescriptor{{OperationID: "runCLI", Method: http.MethodPost, Path: "/api/v1/cli/run", QueryParameters: []string{}, RequestProperties: []string{}}}
	older := newDaemonMCPOperations(nil, &apiprotocol.MCPCapabilities{Version: 1, Routes: routes})
	assert.Contains(t, older.capabilities(), "export_person_messages")
	assert.NotContains(t, older.capabilities(), "get_people_sweep_status")
	assert.NotContains(t, older.capabilities(), "run_people_sweep")
	current := newDaemonMCPOperations(nil, &apiprotocol.MCPCapabilities{Version: 1, Routes: routes, CLIContracts: []string{apiprotocol.MCPCLIContractPeopleSweep}})
	assert.Subset(t, current.capabilities(), []string{"get_people_sweep_status", "list_people_sweep_history", "run_people_sweep"})
	none := newDaemonMCPOperations(nil, &apiprotocol.MCPCapabilities{Version: 1, CLIContracts: []string{apiprotocol.MCPCLIContractPeopleSweep}})
	assert.NotContains(t, none.capabilities(), "run_people_sweep")
}

func TestPeopleSweepFixedArgumentsAndSafeErrors(t *testing.T) {
	must, check := require.New(t), assert.New(t)
	cmd, pos, _, err := sweepCommand("list_people_sweep_history", map[string]any{"provider": "example", "person_id": int64(2), "limit": 3})
	must.NoError(err)
	args, err := daemonCLIArgsFromCobra(cmd, pos)
	must.NoError(err)
	check.Equal([]string{"person", "provider", "history", "--json", "--limit=3", "--person=2", "example"}, args)
	cmd, pos, _, err = sweepCommand("list_people_sweep_history", map[string]any{"provider": ""})
	must.Error(err)
	check.Nil(cmd)
	check.Nil(pos)
	cmd, pos, _, err = sweepCommand("list_people_sweep_history", map[string]any{"provider": "--bad"})
	must.Error(err)
	check.Nil(cmd)
	check.Nil(pos)
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"private diagnostic"}`))
	})
	backend := newDaemonMCPOperations(client, nil)
	backend.supported = []string{"get_people_sweep_status"}
	result, err := backend.ExecuteOperation(t.Context(), "get_people_sweep_status", nil)
	must.NoError(err)
	must.True(result.IsError)
	data, err := json.Marshal(result.Output)
	must.NoError(err)
	check.JSONEq(`{"error":"operation_in_progress","operation_may_have_completed":false}`, string(data))
	for _, tc := range []struct {
		name, stderr, body, want string
		status                   int
		uncertain                bool
	}{
		{name: "limit", stderr: "Error: --limit must be between 1 and 25", want: "invalid_limit"},
		{name: "untracked", stderr: "Error: person 42 is not tracked", want: "person_not_tracked"},
		{name: "provider changed", stderr: "Error: " + errPersonSweepProviderChanged.Error(), want: "provider_changed"},
		{name: "multiline", stderr: "time=2026-01-01 level=info msg=starting\nError: person 42 is not tracked\nWarning: invalid daemon config: example", want: "person_not_tracked"},
		{name: "last error", stderr: "Error: person 42 is not tracked\nError: other failure", want: "operation_refused", uncertain: true},
		{name: "near match", stderr: "Error: person 42 is not tracked elsewhere", want: "operation_refused", uncertain: true},
		{name: "server busy", status: 503, body: `{"error":"server_busy"}`, want: "server_busy"},
		{name: "rate limit", status: 429, body: `{"error":"rate_limit_exceeded"}`, want: "rate_limit_exceeded"},
		{name: "store unavailable", status: 503, body: `{"error":"cli_store_unavailable"}`, want: "cli_store_unavailable"},
		{name: "invalid request", status: 400, body: `{"error":"invalid_request"}`, want: "invalid_request"},
		{name: "internal error", status: 500, body: `{"error":"internal_error"}`, want: "operation_refused", uncertain: true},
		{name: "proxy failure", status: 502, body: "proxy error", want: "operation_refused", uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				_, _ = fmt.Fprintf(w, "{\"type\":\"stderr\",\"data\":%q}\n{\"type\":\"error\",\"error\":%q}\n", tc.stderr, cliSubprocessExitSentinel)
			})
			backend := newDaemonMCPOperations(client, nil)
			backend.supported = []string{"run_people_sweep"}
			result, err := backend.ExecuteOperation(t.Context(), "run_people_sweep", map[string]any{"limit": 1, "provider_fingerprint": strings.Repeat("a", 64)})
			require.NoError(err)
			require.True(result.IsError)
			data, err := json.Marshal(result.Output)
			require.NoError(err)
			assert.JSONEq(fmt.Sprintf(`{"error":%q,"operation_may_have_completed":%t}`, tc.want, tc.uncertain), string(data))
		})
	}
}

func TestPeopleSweepRunDaemonUnavailableIsDefiniteRefusal(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	client.EnableLocalDaemonRecovery(func(context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		return daemonclient.LocalDaemonEndpoint{}, errors.New("synthetic discovery failure")
	})
	backend := &daemonMCPOperations{client: client, supported: []string{"run_people_sweep"}}
	result, err := backend.ExecuteOperation(t.Context(), "run_people_sweep", map[string]any{"limit": 1, "provider_fingerprint": strings.Repeat("a", 64)})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.JSONEq(t, `{"error":"daemon_unavailable","operation_may_have_completed":false}`, sweepResultJSON(t, result))
}
