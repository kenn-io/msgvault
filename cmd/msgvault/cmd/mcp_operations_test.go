package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMCPOperationResponseFailures(t *testing.T) {
	t.Parallel()
	settings := func(ctx context.Context, client *daemonclient.Client, method, path string) (*mcpserver.OperationResult, error) {
		return readMCPOperationJSON[slackSettingsResponse](ctx, client, method, path, nil, http.StatusOK)
	}
	for _, tt := range []struct {
		name, method, body, want, path, text string
		status                               int
		interrupted, wantErr                 bool
		read                                 func(context.Context, *daemonclient.Client, string, string) (*mcpserver.OperationResult, error)
	}{
		{
			name: "post-commit credential conflict", method: http.MethodPatch,
			body: `{"error":"credential_conflict"}`, want: `{"error":"operation_refused","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusPreconditionFailed, read: settings,
		},
		{
			name: "unclassified server failure", method: http.MethodPost,
			body: `{"error":"settings_write_failed"}`, want: `{"error":"operation_refused","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusInternalServerError, read: settings,
		},
		{
			name: "unlisted no-content status", method: http.MethodDelete,
			body: ``, want: `{"error":"operation_refused","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusNoContent, read: settings,
		},
		{
			name: "known pre-commit conflict", method: http.MethodPatch,
			body: `{"error":"settings_conflict"}`, want: `{"error":"settings_conflict","operation_may_have_completed":false}`,
			path: "/api/v1/settings", status: http.StatusPreconditionFailed, read: settings,
		},
		{
			name: "read failure", method: http.MethodGet,
			body: `{"error":"credential_conflict"}`, want: `{"error":"operation_refused","operation_may_have_completed":false}`,
			path: "/api/v1/settings", status: http.StatusPreconditionFailed, read: settings,
		},
		{
			name: "oversized successful write receipt", method: http.MethodPatch,
			body: `{"data":"` + strings.Repeat("x", 1<<20) + `"}`,
			want: `{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusOK, read: settings,
		},
		{
			name: "interrupted write receipt", method: http.MethodPatch,
			body: `{"partial":`, want: `{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusOK, interrupted: true, wantErr: true, read: settings,
		},
		{
			name: "interrupted error response", method: http.MethodPatch,
			body: `{"error":`, want: `{"error":"operation_response_failed","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusInternalServerError, interrupted: true, wantErr: true, read: settings,
		},
		{
			name: "malformed write receipt", method: http.MethodPatch,
			body: `not json`, want: `{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`,
			path: "/api/v1/settings", status: http.StatusOK, wantErr: true, read: settings,
		},
		{
			name: "oversized read", method: http.MethodGet,
			body: strings.Repeat("x", (1<<20)+1),
			want: `{"error":"operation_response_limit_exceeded","operation_may_have_completed":false}`,
			path: "/api/v1/settings", status: http.StatusOK, read: settings,
		},
		{
			name: "busy archive", method: http.MethodGet,
			body: `{"error":"operation_in_progress","message":"msgvault import-mbox has been running for 19s"}`, want: `{"error":"operation_in_progress","operation_may_have_completed":false}`,
			text: "daemon busy: msgvault import-mbox has been running for 19s; retry later",
			path: "/api/v1/settings", status: http.StatusServiceUnavailable, read: settings,
		},
		{
			name: "read validation failure", method: http.MethodGet,
			body: `{"error":"validation_failed"}`, want: `{"error":"validation_failed","operation_may_have_completed":false}`,
			path: "/api/v1/settings", status: http.StatusUnprocessableEntity, read: settings,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			requirements, assertions := require.New(t), assert.New(t)
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertions.Equal(tt.method, r.Method)
				assertions.Equal(tt.path, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"settings"`)
				if tt.interrupted {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			result, err := tt.read(t.Context(), client, tt.method, tt.path)
			if tt.wantErr {
				requirements.Error(err)
			} else {
				requirements.NoError(err)
			}
			requirements.NotNil(result)
			assertions.True(result.IsError)
			encoded, err := json.Marshal(result.Output)
			requirements.NoError(err)
			assertions.JSONEq(tt.want, string(encoded))
			assertions.Equal(tt.text, result.Text)
		})
	}
}

func TestMCPOperationAcceptsNoContent(t *testing.T) {
	t.Parallel()
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/example", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	result, err := readMCPOperationJSON[struct{}](t.Context(), client, http.MethodDelete, "/api/v1/example", nil, http.StatusNoContent)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.IsError)
	assert.Equal(t, struct{}{}, result.Output)
}

func TestDaemonMCPLaunchDiscoversRealOperationalTools(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(fixture.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	requirements.NoError(err)
	opts := daemonMCPServeOptions(t.Context(), client, nil)
	requirements.NotNil(opts.Operations)
	assertions.Contains(opts.OperationCapabilities, "get_source_scheduler_status")
	assertions.Empty(opts.OperationWriteFamilies)
	assertions.False(opts.DelegatedOnly)
}

func TestDaemonMCPOperationsFailClosedWhenDiscoveryIsAbsent(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	backend := newDaemonMCPOperations(nil, nil)
	assertions.Empty(backend.capabilities())
	result, err := backend.ExecuteOperation(t.Context(), "get_source_scheduler_status", nil)
	requirements.NoError(err)
	assertions.True(result.IsError)
	_, err = backend.OperationDisclosure(t.Context(), "sync_source", nil)
	var refusal *mcpserver.OperationRefusalError
	requirements.ErrorAs(err, &refusal)
	assertions.Equal("operation_not_supported", refusal.Code)
}

func TestDaemonMCPOperationsDiscoverAndReadRealScheduler(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := scheduler.New(func(context.Context, string) error { return nil })
	requirements.NoError(sched.AddAccount("sender@example.com", "0 2 * * *"))
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Scheduler: &daemonjobs.Adapter{Primary: sched}, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(fixture.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	requirements.NoError(err)
	capabilities, err := client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	backend := newDaemonMCPOperations(client, capabilities)
	assertions.Contains(backend.capabilities(), "get_source_scheduler_status")
	assertions.Contains(backend.capabilities(), "sync_source")
	result, err := backend.ExecuteOperation(t.Context(), "get_source_scheduler_status", map[string]any{})
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.False(result.IsError)
	encoded, err := json.Marshal(result.Output)
	requirements.NoError(err)
	var status generated.SchedulerStatusResponse
	requirements.NoError(json.Unmarshal(encoded, &status))
	requirements.Len(status.Accounts, 1)
	assertions.Equal("sender@example.com", status.Accounts[0].Email)
	assertions.False(status.Running)
}

func TestDaemonMCPOperationsPreserveRealRefusalWithoutErrorText(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(fixture.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	requirements.NoError(err)
	capabilities, err := client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	backend := newDaemonMCPOperations(client, capabilities)
	result, err := backend.ExecuteOperation(t.Context(), "get_source_scheduler_status", map[string]any{})
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.IsError)
	encoded, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.Contains(string(encoded), "scheduler_unavailable")
	assertions.NotContains(string(encoded), "Scheduler not available")
}

func TestDaemonMCPOperationsRealSyncAcceptance(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("gmail", "sender@example.com")
	requirements.NoError(err)
	started := make(chan string, 1)
	sched := scheduler.New(func(_ context.Context, account string) error { started <- account; return nil })
	requirements.NoError(sched.AddAccount("sender@example.com", "0 2 * * *"))
	t.Cleanup(func() { sched.Stop() })
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Scheduler: &daemonjobs.Adapter{Primary: sched}, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(fixture.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	requirements.NoError(err)
	capabilities, err := client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	backend := newDaemonMCPOperations(client, capabilities)
	args := map[string]any{"account": "sender@example.com", "source_type": "gmail"}
	disclosure, err := backend.OperationDisclosure(t.Context(), "sync_source", args)
	requirements.NoError(err)
	assertions.Contains(disclosure, "sender@example.com")
	select {
	case <-started:
		assertions.Fail("disclosure started synchronization")
	default:
	}
	result, err := backend.ExecuteOperation(t.Context(), "sync_source", args)
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.False(result.IsError)
	select {
	case account := <-started:
		assertions.Equal("sender@example.com", account)
	case <-time.After(10 * time.Second):
		requirements.FailNow("accepted scheduled sync did not start")
	}
}

func TestMCPSyncSourceConfirmsRunningAndQueuedJobs(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "running"
		if queued {
			name = "queued"
		}
		t.Run(name, func(t *testing.T) {
			requirements, assertions := require.New(t), assert.New(t)
			st := testutil.NewTestStore(t)
			_, err := st.GetOrCreateSource("granola", "workspace")
			requirements.NoError(err)
			gate := api.NewSerialOperationGate()
			release := func() {}
			if queued {
				var ok bool
				release, ok = gate.BeginWork()
				requirements.True(ok)
			}
			started := make(chan struct{}, 1)
			sched := scheduler.New(func(context.Context, string) error { return nil }).WithWorkTracker(gate)
			requirements.NoError(sched.AddJob(scheduler.Job{
				Name: "granola:workspace", Schedule: "0 2 * * *",
				Run: func(ctx context.Context) error {
					started <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				},
			}))
			t.Cleanup(func() { release(); <-sched.Stop().Done() })
			backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{
				Config: &config.Config{}, Store: &storeAPIAdapter{store: st},
				Scheduler: &daemonjobs.Adapter{Primary: sched}, Logger: slog.New(slog.DiscardHandler),
			}))
			var approvals atomic.Int32
			session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilySources}, &sdkmcp.ClientOptions{
				ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
					approvals.Add(1)
					return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				},
			})
			want := []string{"started", "pending", "coalesced"}
			if queued {
				want = []string{"started", "coalesced"}
			}
			for i, disposition := range want {
				result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sync_source", Arguments: map[string]any{
					"account": "workspace", "source_type": "granola",
				}})
				requirements.NoError(err)
				requirements.False(result.IsError, "expected %s; got %v", disposition, result.StructuredContent)
				data, err := json.Marshal(result.StructuredContent)
				requirements.NoError(err)
				var receipt generated.TriggerSyncResponse
				requirements.NoError(json.Unmarshal(data, &receipt))
				assertions.Equal("accepted", receipt.Status)
				assertions.Equal(new(disposition), receipt.Disposition)
				assertions.Equal(int32(i+1), approvals.Load())
				if i == 0 && !queued {
					select {
					case <-started:
					case <-time.After(10 * time.Second):
						requirements.FailNow("accepted generic sync did not start")
					}
				}
			}
			status := sched.JobStatus()
			requirements.Len(status, 1)
			assertions.Equal(queued, status[0].Queued)
			assertions.Equal(!queued, status[0].Pending)
		})
	}
}

func TestMCPSyncSourceRejectsUnavailableSourcesBeforeConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, sourceType string
		active           bool
	}{
		{"unconfigured generic", "granola", false},
		{"unconfigured active generic", "granola", true},
		{"unsupported import", "mbox", false},
		{"busy account", "gmail", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements, assertions := require.New(t), assert.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(tc.sourceType, "sender@example.com")
			requirements.NoError(err)
			if tc.active {
				_, err = st.StartSync(source.ID, "incremental")
				requirements.NoError(err)
			}
			sched := scheduler.New(func(context.Context, string) error { return nil })
			t.Cleanup(func() { <-sched.Stop().Done() })
			requirements.NoError(sched.AddAccount("sender@example.com", "0 2 * * *"))
			backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{
				Config: &config.Config{}, Store: &storeAPIAdapter{store: st},
				Scheduler: &daemonjobs.Adapter{Primary: sched}, Logger: slog.New(slog.DiscardHandler),
			}))
			var approvals atomic.Int32
			session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilySources}, &sdkmcp.ClientOptions{
				ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
					approvals.Add(1)
					return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				},
			})
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sync_source", Arguments: map[string]any{
				"account": "sender@example.com", "source_type": tc.sourceType,
			}})
			requirements.NoError(err)
			assertions.True(result.IsError)
			assertions.Equal(map[string]any{"error": "source_not_schedulable"}, result.StructuredContent)
			assertions.Zero(approvals.Load())
		})
	}
}

func TestMCPOperationsLocalRecoveryFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	client.EnableLocalDaemonRecovery(func(context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		return daemonclient.LocalDaemonEndpoint{}, errors.New("synthetic discovery failure")
	})
	backend := &daemonMCPOperations{client: client, supported: []string{"get_source_scheduler_status", "sync_source"}}
	for _, name := range backend.supported {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			result, err := backend.ExecuteOperation(t.Context(), name, map[string]any{"account": "sender@example.com", "source_type": "gmail"})
			require.Error(err)
			require.NotNil(result)
			assert.True(result.IsError)
			data, marshalErr := json.Marshal(result.Output)
			require.NoError(marshalErr)
			assert.JSONEq(`{"error":"daemon_unavailable","operation_may_have_completed":false}`, string(data))
		})
	}
	// The streamed sweep run reports the same refusal as its result.
	backend.supported = []string{"run_people_sweep"}
	result, err := backend.ExecuteOperation(t.Context(), "run_people_sweep", map[string]any{"limit": 1, "provider_fingerprint": strings.Repeat("a", 64)})
	require.NoError(t, err)
	require.True(t, result.IsError)
	data, err := json.Marshal(result.Output)
	require.NoError(t, err)
	assert.JSONEq(t, `{"error":"daemon_unavailable","operation_may_have_completed":false}`, string(data))
}

func TestMCPBusyDisclosure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    map[string]any
		history bool
	}{
		{"sync_source", map[string]any{"account": "sender@example.com", "source_type": "gmail"}, false},
		{"set_person_attribute", map[string]any{"person_id": 1, "slug": "channel", "value": map[string]any{"type": "text", "text": "email"}}, false},
		{"clear_person_attribute", map[string]any{"person_id": 1, "slug": "channel"}, false},
		{"delete_attribute_definition", map[string]any{"definition_id": 1, "etag": "x"}, false},
		{"delete_person_relationship", map[string]any{"id": 1, "etag": "x"}, false},
		{"update_slack_sync_policy", map[string]any{"etag": "x", "dms": false}, false},
		{"set_person_display_name", map[string]any{"person_id": 1, "etag": "x", "display_name": "Alex"}, false},
		{"update_enrichment_policy", map[string]any{"name": "example", "etag": "x", "enabled": false}, false},
		{"resolve_carddav_conflict", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"unpublish_carddav_person", map[string]any{"person_id": 1}, false},
		{"update_carddav_book_roles", map[string]any{"book_id": 1}, false},
		{"decide_person_merge_candidate", map[string]any{"person_id": 1, "merge_id": 2, "candidate_id": 3, "decision": "reject", "etag": "x"}, false},
		{"patch_person_record", map[string]any{"person_id": 1, "etag": "x", "patch": map[string]any{"names": map[string]any{"supersede": []int64{2}}}}, false},
		{"patch_person_record", map[string]any{"person_id": 1, "etag": "x", "patch": map[string]any{"names": map[string]any{"supersede": []int64{2}}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.history && strings.HasSuffix(r.URL.Path, "/profile") {
					w.Header().Set("ETag", "x")
					_, _ = w.Write([]byte("{}"))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"backup running for 19s"}`))
			})
			client.SetBusyWaitLimit(-1)
			backend := &daemonMCPOperations{client: client, supported: []string{tc.name}}
			_, err := backend.OperationDisclosure(t.Context(), tc.name, tc.args)
			var refusal *mcpserver.OperationRefusalError
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, "operation_in_progress", refusal.Code)
			assert.Equal(t, "daemon busy: backup running for 19s; retry later", refusal.Text)
		})
	}
}

func TestMCPBusyExecution(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"export_person_messages", map[string]any{"person_id": 1, "start": "2026-07-20T00:00:00Z", "end": "2026-07-21T00:00:00Z"}},
		{"update_enrichment_policy", map[string]any{"name": "example", "etag": "x", "enabled": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"backup running for 19s"}`))
			})
			client.SetBusyWaitLimit(-1)
			backend := &daemonMCPOperations{client: client, supported: []string{tc.name}}
			result, err := backend.ExecuteOperation(t.Context(), tc.name, tc.args)
			require.NoError(t, err)
			assert.Equal(t, operationFailureOutput{Error: "operation_in_progress"}, result.Output)
			assert.Equal(t, "daemon busy: backup running for 19s; retry later", result.Text)
		})
	}
}

func TestMCPBusyMissingMessage(t *testing.T) {
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress"}`))
	})
	result, err := readMCPOperationJSON[slackSettingsResponse](t.Context(), client, http.MethodGet, "/api/v1/settings", nil, http.StatusOK)
	require.NoError(t, err)
	assert.Equal(t, operationFailureOutput{Error: "operation_in_progress"}, result.Output)
	assert.Empty(t, result.Text)
}
