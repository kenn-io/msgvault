package cmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/cachebuild"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func operationMCPSession(t *testing.T, backend *daemonMCPOperations, families []mcpserver.OperationFamily, clientOptions *sdkmcp.ClientOptions) *sdkmcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	directory := filepath.Join(t.TempDir(), "mcp")
	opts := daemonMCPServeOptions(ctx, backend.client, nil)
	opts.OperationWriteFamilies = families
	opts.AllowProfileWrites = slices.Contains(families, mcpserver.OperationFamilyRecords)
	opts.AllowCardDAVWrites = slices.Contains(families, mcpserver.OperationFamilyCardDAV)
	done := make(chan error, 1)
	go func() {
		done <- mcpserver.ServeHTTPWithOptions(ctx, opts, mcpserver.HTTPOptions{Addr: "127.0.0.1:0", DiscoveryDirectory: directory, AllowWrites: true})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(10 * time.Second):
			assert.Fail(t, "MCP listener did not stop")
		}
	})
	var endpoints []mcpdiscovery.Endpoint
	require.Eventually(t, func() bool {
		var err error
		endpoints, err = mcpdiscovery.List(directory)
		return err == nil && len(endpoints) == 1
	}, 10*time.Second, 10*time.Millisecond)
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "synthetic-client", Version: "1"}, clientOptions)
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: endpoints[0].URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func sourceOperationFixture(t *testing.T, fixture *api.Server) *daemonMCPOperations {
	t.Helper()
	return sourceOperationHandlerFixture(t, fixture, fixture.Router())
}

func sourceOperationHandlerFixture(t *testing.T, fixture *api.Server, handler http.Handler) *daemonMCPOperations {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		require.NoError(t, fixture.Shutdown(ctx))
	})
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	capabilities, err := client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	return newDaemonMCPOperations(client, capabilities)
}

func operationOutput[T any](t *testing.T, result *mcpserver.OperationResult) T {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError)
	data, err := json.Marshal(result.Output)
	require.NoError(t, err)
	var output T
	require.NoError(t, json.Unmarshal(data, &output))
	return output
}

func mcpSQLiteStoreWithPath(t *testing.T) (*store.Store, string) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	var sequence int
	var name, path string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&sequence, &name, &path))
	requirements.NotEmpty(path)
	return st, path
}

func TestMCPSourceStatusAndConfirmedIdentitiesUseRealStore(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "sender@example.com")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(source.ID, "alias@example.com", "synthetic-confirmation"))
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "list_source_status", map[string]any{"source_type": "gmail"})
	requirements.NoError(err)
	status := operationOutput[generated.SourceStatusResponse](t, result)
	requirements.Len(status.Sources, 1)
	assertions.Equal(source.ID, status.Sources[0].ID)
	result, err = backend.ExecuteOperation(t.Context(), "get_source_identities", map[string]any{"source_id": source.ID})
	requirements.NoError(err)
	identities := operationOutput[generated.SourceIdentitiesResponse](t, result)
	assertions.Equal(source.ID, identities.SourceID)
	requirements.Len(identities.Identities, 1)
	assertions.Equal("alias@example.com", identities.Identities[0].Identifier)
	assertions.Equal([]string{"synthetic-confirmation"}, identities.Identities[0].Signals)
}

func TestMCPNamedPromotionPreservesNativeRefusal(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyRecords}, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: mcpserver.ToolPromotePerson, Arguments: map[string]any{"participant_id": 999999, "display_name": "Synthetic Name"}})
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.IsError)
	data, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var refusal struct {
		Error                     string `json:"error"`
		OperationMayHaveCompleted bool   `json:"operation_may_have_completed"`
	}
	requirements.NoError(json.Unmarshal(data, &refusal))
	assertions.Equal("invalid_participant_id", refusal.Error)
	assertions.False(refusal.OperationMayHaveCompleted)
}

func TestMCPSlackPolicyPreservesFalseOmissionAndExactETag(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	requirements.NoError(os.WriteFile(path, []byte("[slack]\ndms = true\ngroup_dms = true\nchannels = [\"C_EXAMPLE\"]\n"), 0o600))
	cfg, err := config.Load(path, "")
	requirements.NoError(err)
	backend := sourceOperationFixture(t, api.NewServer(cfg, nil, nil, slog.New(slog.DiscardHandler)))
	result, err := backend.ExecuteOperation(t.Context(), "get_slack_sync_policy", nil)
	requirements.NoError(err)
	policy := operationOutput[mcpserver.SlackSyncPolicy](t, result)
	requirements.NotEmpty(policy.ETag)
	assertions.Len(policy.Settings, 4)
	args := map[string]any{"etag": policy.ETag, "dms": false}
	disclosure, err := backend.OperationDisclosure(t.Context(), "update_slack_sync_policy", args)
	requirements.NoError(err)
	assertions.Contains(disclosure, `"dms":false`)
	result, err = backend.ExecuteOperation(t.Context(), "update_slack_sync_policy", args)
	requirements.NoError(err)
	updated := operationOutput[mcpserver.SlackSyncPolicy](t, result)
	assertions.NotEqual(policy.ETag, updated.ETag)
	assertions.True(updated.PendingRestart)
	reloaded, err := config.Load(path, "")
	requirements.NoError(err)
	assertions.False(reloaded.Slack.DMsEnabled())
	assertions.True(reloaded.Slack.GroupDMsEnabled())
	assertions.Equal([]string{"C_EXAMPLE"}, reloaded.Slack.Channels)
	result, err = backend.ExecuteOperation(t.Context(), "update_slack_sync_policy", map[string]any{"etag": policy.ETag, "group_dms": false})
	requirements.NoError(err)
	requirements.True(result.IsError)
	encoded, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.Contains(string(encoded), "settings_conflict")
	reloaded, err = config.Load(path, "")
	requirements.NoError(err)
	assertions.True(reloaded.Slack.GroupDMsEnabled())
}

func TestMCPSlackPolicySDKUsesRealDaemonAndApproval(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	requirements.NoError(os.WriteFile(path, []byte("[slack]\ndms = true\n"), 0o600))
	cfg, err := config.Load(path, "")
	requirements.NoError(err)
	backend := sourceOperationFixture(t, api.NewServer(cfg, nil, nil, slog.New(slog.DiscardHandler)))
	approved := 0
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilySources}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		assertions.Contains(request.Params.Message, `"dms":false`)
		approved++
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_slack_sync_policy"})
	requirements.NoError(err)
	requirements.False(result.IsError)
	data, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var policy mcpserver.SlackSyncPolicy
	requirements.NoError(json.Unmarshal(data, &policy))
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "update_slack_sync_policy", Arguments: map[string]any{"etag": policy.ETag, "dms": false}})
	requirements.NoError(err)
	assertions.False(result.IsError)
	assertions.Equal(1, approved)
	reloaded, err := config.Load(path, "")
	requirements.NoError(err)
	assertions.False(reloaded.Slack.DMsEnabled())
}

const validSlackSettingsReceipt = `{"pending_restart":false,"settings":[{"key":"slack.dms","group":"sources","label":"Direct messages","description":"Include one-to-one direct messages","kind":"boolean","value":{"boolean":true}},{"key":"slack.group_dms","group":"sources","label":"Group direct messages","description":"Include group direct messages","kind":"boolean","value":{"boolean":true}},{"key":"slack.channels","group":"sources","label":"Channels","description":"Included channel selectors","kind":"string_array","value":{"strings":["C_EXAMPLE"]}},{"key":"slack.exclude_channels","group":"sources","label":"Excluded channels","description":"Excluded channel selectors","kind":"string_array","value":{"strings":[]}}]}`

func TestMCPSlackPolicyWriteMissingETagRemainsUncertain(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	var settings slackSettingsResponse
	requirements.NoError(json.Unmarshal([]byte(validSlackSettingsReceipt), &settings))
	result := &mcpserver.OperationResult{Output: settings}
	result = slackPolicyProjection(result, true)
	requirements.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.JSONEq(`{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`, string(data))
}

func TestMCPSlackPolicyCommittedBeforeCredentialCleanupFailure(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	requirements.NoError(os.WriteFile(path, []byte(`[slack]
dms = true
[vector.embeddings]
endpoint = "https://current.example.com/v1"
model = "synthetic-model"
dimension = 8
`), 0o600))
	cfg, err := config.Load(path, directory)
	requirements.NoError(err)
	credentials, err := providercredentials.Read(cfg.TokensDir())
	requirements.NoError(err)
	_, err = providercredentials.Put(cfg.TokensDir(), credentials.ETag,
		providercredentials.VectorEmbeddingsID, "https://previous.example.com/v1", "synthetic-secret")
	requirements.NoError(err)
	// A filesystem obstruction leaves credentials readable but prevents cleanup.
	lockPath := filepath.Join(cfg.TokensDir(), ".provider-credentials.lock")
	requirements.NoError(os.Remove(lockPath))
	requirements.NoError(os.Mkdir(lockPath, 0o700))
	backend := sourceOperationFixture(t, api.NewServer(cfg, nil, nil, slog.New(slog.DiscardHandler)))
	result, err := backend.ExecuteOperation(t.Context(), "get_slack_sync_policy", nil)
	requirements.NoError(err)
	policy := operationOutput[mcpserver.SlackSyncPolicy](t, result)
	result, err = backend.ExecuteOperation(t.Context(), "update_slack_sync_policy", map[string]any{
		"etag": policy.ETag, "dms": false,
	})
	requirements.NoError(err)
	requirements.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.JSONEq(`{"error":"validation_failed","operation_may_have_completed":true}`, string(data))
	loaded, err := config.Load(path, directory)
	requirements.NoError(err)
	assertions.False(loaded.Slack.DMsEnabled())
	credentials, err = providercredentials.Read(cfg.TokensDir())
	requirements.NoError(err)
	assertions.True(credentials.Stored(providercredentials.VectorEmbeddingsID))
}

func TestMCPPersonNameClearAndStaleRevisionUseOwnerCAS(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	participant, err := st.EnsureParticipant("contact@example.com", "Observed Example", "example.com")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	requirements.NoError(err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "get_person_edit_context", map[string]any{"person_id": person.ID})
	requirements.NoError(err)
	edit := operationOutput[mcpserver.PersonEditContext](t, result)
	assertions.Equal(person.Revision, edit.Person.Revision)
	requirements.NotEmpty(edit.ETag)
	result, err = backend.ExecuteOperation(t.Context(), "set_person_display_name", map[string]any{"person_id": person.ID, "etag": edit.ETag, "display_name": ""})
	requirements.NoError(err)
	updated := operationOutput[mcpserver.PersonEditContext](t, result)
	assertions.Nil(updated.Person.DisplayName)
	assertions.Greater(updated.Person.Revision, edit.Person.Revision)
	result, err = backend.ExecuteOperation(t.Context(), "set_person_display_name", map[string]any{"person_id": person.ID, "etag": edit.ETag, "display_name": "Stale Example"})
	requirements.NoError(err)
	assertions.True(result.IsError)
	current, err := st.GetPersonContext(t.Context(), person.ID)
	requirements.NoError(err)
	assertions.Nil(current.DisplayName)
}

func TestMCPPersonNameRetainsEnrichmentDispatchRefusal(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	participant, err := st.EnsureParticipant("contact@example.com", "Observed Example", "example.com")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	requirements.NoError(err)
	profile := scheduleTestEnrichmentProfile(t)
	_, err = st.EnsurePersonEnrichmentProfile(t.Context(), profile)
	requirements.NoError(err)
	_, _, err = st.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)
	now := time.Now().UTC()
	run, _, err := st.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "manual", RequestedBy: "mcp-dispatch-test", RequestedAt: now,
	})
	requirements.NoError(err)
	attempt := scheduleTestAttempt(t, st, profile, run.ID, person, now, "mcp-worker", "a")
	requirements.NoError(st.AuthorizeAttemptDispatch(t.Context(), attempt.Token))
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler),
	}))
	result, err := backend.ExecuteOperation(t.Context(), "get_person_edit_context", map[string]any{"person_id": person.ID})
	requirements.NoError(err)
	edit := operationOutput[mcpserver.PersonEditContext](t, result)
	result, err = backend.ExecuteOperation(t.Context(), "set_person_display_name", map[string]any{
		"person_id": person.ID, "etag": edit.ETag, "display_name": "Changed During Dispatch",
	})
	requirements.NoError(err)
	requirements.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.JSONEq(`{"error":"person_enrichment_dispatch_in_progress","operation_may_have_completed":false}`, string(data))
	current, err := st.GetPerson(person.ID)
	requirements.NoError(err)
	assertions.Equal(person.DisplayName, current.DisplayName)
	assertions.Equal(person.Revision, current.Revision)
}

type missingETagResponseWriter struct{ http.ResponseWriter }

func (w missingETagResponseWriter) WriteHeader(status int) {
	w.Header().Del("ETag")
	w.ResponseWriter.WriteHeader(status)
}
func (w missingETagResponseWriter) Write(data []byte) (int, error) {
	w.Header().Del("ETag")
	return w.ResponseWriter.Write(data)
}

func TestMCPPersonCommittedRenameWithMissingETagRemainsUncertain(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	participant, err := st.EnsureParticipant("contact@example.com", "Observed Example", "example.com")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	requirements.NoError(err)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)})
	router := fixture.Router()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			router.ServeHTTP(missingETagResponseWriter{w}, r)
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	requirements.NoError(err)
	capabilities, err := client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	backend := newDaemonMCPOperations(client, capabilities)
	result, err := backend.ExecuteOperation(t.Context(), "get_person_edit_context", map[string]any{"person_id": person.ID})
	requirements.NoError(err)
	edit := operationOutput[mcpserver.PersonEditContext](t, result)
	result, err = backend.ExecuteOperation(t.Context(), "set_person_display_name", map[string]any{"person_id": person.ID, "etag": edit.ETag, "display_name": "Committed Example"})
	requirements.NoError(err)
	requirements.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.JSONEq(`{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`, string(data))
	current, err := st.GetPerson(person.ID)
	requirements.NoError(err)
	assertions.Equal(new("Committed Example"), current.DisplayName)
}

func TestMCPCacheBuildStatusKeepsUnknownJobRefusal(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	jobs := newCacheBuildJobs(t.Context(), nil, nil)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, CacheBuildStatusReader: jobs.status, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "get_cache_build_status", map[string]any{"job_id": "synthetic-missing-job"})
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.IsError)
	encoded, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.Contains(string(encoded), "cache_build_not_found")
}

func TestMCPParticipantIdentityPreservesCacheUnavailableCode(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "get_participant_identity", map[string]any{"participant_id": int64(1)})
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.Contains(string(data), "analytical_cache_unavailable")
	assertions.NotContains(string(data), "Run msgvault")
}

func TestMCPPromotionSDKPreservesNameDefaultsAndIdempotence(t *testing.T) {
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	approvals := 0
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyRecords}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		assertions.Contains(request.Params.Message, "preserve an existing saved name")
		approvals++
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	for _, tc := range []struct {
		label, address string
		supplied       bool
		name           any
		want           *string
		wantApprovals  int
	}{
		{"omitted", "omitted@example.com", false, nil, new("Observed Example"), 0},
		{"null", "null@example.com", true, nil, new("Observed Example"), 0},
		{"explicit", "explicit@example.com", true, "Curated Example", new("Curated Example"), 1},
		{"empty", "empty@example.com", true, "", nil, 1},
	} {
		t.Run(tc.label, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			approvals = 0
			participant, err := st.EnsureParticipant(tc.address, "Observed Example", "example.com")
			requirements.NoError(err)
			args := map[string]any{"participant_id": participant}
			if tc.supplied {
				args["display_name"] = tc.name
			}
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: mcpserver.ToolPromotePerson, Arguments: args})
			requirements.NoError(err)
			requirements.False(result.IsError)
			assertions.Equal(tc.wantApprovals, approvals)
			data, err := json.Marshal(result.StructuredContent)
			requirements.NoError(err)
			var person generated.Person
			requirements.NoError(json.Unmarshal(data, &person))
			assertions.Equal(tc.want, person.DisplayName)
			approvals = 0
			result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: mcpserver.ToolPromotePerson, Arguments: map[string]any{"participant_id": participant, "display_name": "Replacement Example"}})
			requirements.NoError(err)
			assertions.False(result.IsError)
			assertions.Equal(1, approvals)
			current, err := st.GetPerson(person.ID)
			requirements.NoError(err)
			assertions.Equal(tc.want, current.DisplayName)
		})
	}
}

func TestMCPParticipantIdentityRetainsRealLinkedCluster(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	directory := t.TempDir()
	analytics := filepath.Join(directory, "analytics")
	st, dbPath := mcpSQLiteStoreWithPath(t)
	primary, err := st.EnsureParticipantByIdentifier("email", "primary@example.com", "Primary Example")
	requirements.NoError(err)
	const account = "example-account"
	const beeperUser = "@example:example.com"
	secondaryKey := fmt.Sprintf("beeper:%d:%s:%d:%s", len(account), account, len(beeperUser), beeperUser)
	beeperSource, err := st.GetOrCreateSource("beeper", account)
	requirements.NoError(err)
	beeperConversation, err := st.EnsureConversationWithType(beeperSource.ID, "synthetic-chat", "direct_chat", "Synthetic Chat")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(t.Context(), beeperSource.ID, "synthetic-chat", conversationpolicy.Full))
	secondary, err := st.EnsureParticipantByIdentifier("beeper", secondaryKey, "Secondary Example")
	requirements.NoError(err)
	service, err := st.ResolveCommunicationServiceContext(t.Context(), "whatsapp")
	requirements.NoError(err)
	requirements.NoError(st.ClassifyParticipantIdentifierServiceContext(t.Context(), "beeper", secondaryKey, &service.ID, nil, nil))
	requirements.NoError(st.EnsureConversationParticipantContext(t.Context(), beeperConversation, secondary, "member"))
	_, err = st.RecordContactObservationContext(t.Context(), secondary, store.ParticipantContactObservationInput{
		SourceID: &beeperSource.ID, ConversationID: &beeperConversation,
		AddressKind: store.ContactAddressProviderIdentity, ServiceSlug: new("whatsapp"),
		ProviderUserID: &secondaryKey,
		OriginalValue:  secondaryKey,
		Envelope:       store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:" + account + ":" + beeperUser)},
	})
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "sender@example.com")
	requirements.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "synthetic-thread", "Synthetic Thread")
	requirements.NoError(err)
	for index, participant := range []int64{primary, secondary} {
		_, err = st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: []string{"synthetic-primary", "synthetic-secondary"}[index], MessageType: "email", SenderID: sql.NullInt64{Int64: participant, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 9, index+1, 12, 0, 0, 0, time.UTC), Valid: true}, Subject: sql.NullString{String: "Synthetic subject", Valid: true}})
		requirements.NoError(err)
	}
	_, err = cachebuild.Build(t.Context(), dbPath, analytics, true)
	requirements.NoError(err)
	engine, err := query.NewDuckDBEngine(t.Context(), analytics, "", nil)
	requirements.NoError(err)
	t.Cleanup(func() {
		assertions.NoError(engine.Close())
	})
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st, analyticsDir: analytics}, Engine: engine, Logger: slog.New(slog.DiscardHandler)}))
	session := operationMCPSession(t, backend, nil, nil)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_participant_identity", Arguments: map[string]any{"participant_id": primary}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	data, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var identity generated.PersonSummary
	requirements.NoError(json.Unmarshal(data, &identity))
	requirements.NotNil(identity.Cluster)
	assertions.ElementsMatch([]int64{primary, secondary}, identity.Cluster.MemberIds)
	requirements.Len(identity.Cluster.Edges, 1)
	requirements.NotNil(identity.Cluster.Edges[0].LinkOrigin)
	assertions.Equal("manual", identity.Cluster.Edges[0].LinkOrigin.Kind)
	assertions.Len(identity.Identifiers, 2)
	assertions.Len(identity.Cluster.Members, 2)
	var secondaryIdentity *generated.PersonIdentifier
	for i := range identity.Identifiers {
		if identity.Identifiers[i].ParticipantID == secondary {
			secondaryIdentity = &identity.Identifiers[i]
		}
	}
	requirements.NotNil(secondaryIdentity)
	assertions.Equal(secondaryKey, secondaryIdentity.Value)
	assertions.Equal(new("whatsapp"), secondaryIdentity.ServiceSlug)
	assertions.Nil(secondaryIdentity.ScopeKind)
	assertions.Nil(secondaryIdentity.ScopeValue)
}

func TestMCPSourceToolsRequireActualRoutesAndRequestFields(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)})
	backend := sourceOperationFixture(t, fixture)
	assertions.Subset(backend.capabilities(), []string{"list_source_status", "get_source_identities", "get_source_scheduler_status", "sync_source", "get_slack_sync_policy", "update_slack_sync_policy", "get_participant_identity", "get_cache_build_status", "get_person_edit_context", "set_person_display_name"})
	capabilities, err := backend.client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	for i := range capabilities.Routes {
		if capabilities.Routes[i].OperationID == "patchSettings" || capabilities.Routes[i].OperationID == "patchPerson" || capabilities.Routes[i].OperationID == "createPerson" {
			capabilities.Routes[i].RequestProperties = nil
		}
	}
	missingFields := newDaemonMCPOperations(backend.client, capabilities)
	assertions.NotContains(missingFields.capabilities(), "update_slack_sync_policy")
	assertions.NotContains(missingFields.capabilities(), "set_person_display_name")
	assertions.False(supportsNamedPromotion(capabilities))
}

func TestMCPSourceStatusRetainsRealSchedulerQueue(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("gmail", "queued@example.com")
	requirements.NoError(err)
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginWork()
	requirements.True(ok)
	t.Cleanup(release)
	sched := scheduler.New(func(context.Context, string) error { return nil }).WithWorkTracker(gate)
	requirements.NoError(sched.AddAccount("queued@example.com", "0 2 * * *"))
	t.Cleanup(func() { release(); sched.Stop() })
	requirements.NoError(sched.TriggerSync("queued@example.com", false))
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Scheduler: &schedulerAdapter{scheduler: sched}, Logger: slog.New(slog.DiscardHandler)}))
	var status generated.SourceStatusResponse
	requirements.Eventually(func() bool {
		result, err := backend.ExecuteOperation(t.Context(), "list_source_status", nil)
		if err != nil || result == nil || result.IsError {
			return false
		}
		var ok bool
		status, ok = result.Output.(generated.SourceStatusResponse)
		requirements.True(ok)
		return len(status.Sources) == 1 && status.Sources[0].SchedulerQueued != nil && *status.Sources[0].SchedulerQueued
	}, 10*time.Second, 10*time.Millisecond)
	assertions.False(status.Sources[0].CanSync)
	assertions.Nil(status.Sources[0].SchedulerStartedAt)
}

func TestMCPCacheJobStatusRetainsRealLifecycle(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	directory := t.TempDir()
	_, dbPath := mcpSQLiteStoreWithPath(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	jobs := newCacheBuildJobs(ctx, nil, func(ctx context.Context, _ buildCacheMode) error {
		started <- struct{}{}
		select {
		case <-release:
			_, err := cachebuild.Build(ctx, dbPath, filepath.Join(directory, "analytics"), true)
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	jobs.logger = slog.New(slog.DiscardHandler)
	t.Cleanup(func() { cancel(); jobs.wg.Wait() })
	first, err := jobs.accept(buildCacheModeAuto)
	requirements.NoError(err)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		requirements.FailNow("cache job did not start")
	}
	pending, err := jobs.acceptAfterWrite(buildCacheModeAuto)
	requirements.NoError(err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, CacheBuildStatusReader: jobs.status, Logger: slog.New(slog.DiscardHandler)}))
	for _, tc := range []struct{ id, status string }{{first.JobID, api.CacheBuildRunning}, {pending.JobID, api.CacheBuildQueued}} {
		result, err := backend.ExecuteOperation(t.Context(), "get_cache_build_status", map[string]any{"job_id": tc.id})
		requirements.NoError(err)
		status := operationOutput[generated.CacheBuildStatus](t, result)
		assertions.Equal(tc.id, status.JobID)
		assertions.Equal(tc.status, status.Status)
		assertions.False(status.AcceptedAt.IsZero())
		assertions.Nil(status.FinishedAt)
	}
	close(release)
	// Two real cache publications run sequentially. Bound the observable
	// completion wait without making their throughput a correctness condition.
	requirements.Eventually(func() bool {
		status, ok := jobs.status(pending.JobID)
		return ok && status.Status == api.CacheBuildPublished
	}, 2*time.Minute, 10*time.Millisecond)
	for _, id := range []string{first.JobID, pending.JobID} {
		result, err := backend.ExecuteOperation(t.Context(), "get_cache_build_status", map[string]any{"job_id": id})
		requirements.NoError(err)
		status := operationOutput[generated.CacheBuildStatus](t, result)
		assertions.Equal(api.CacheBuildPublished, status.Status)
		assertions.NotNil(status.FinishedAt)
	}
	failedJobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error {
		_, err := cachebuild.Build(t.Context(), filepath.Join(directory, "missing", "archive.db"), filepath.Join(directory, "failed-analytics"), true)
		return err
	})
	failedJobs.logger = slog.New(slog.DiscardHandler)
	t.Cleanup(failedJobs.wg.Wait)
	failed, err := failedJobs.accept(buildCacheModeAuto)
	requirements.NoError(err)
	requirements.Eventually(func() bool {
		status, ok := failedJobs.status(failed.JobID)
		return ok && status.Status == api.CacheBuildFailed
	}, 10*time.Second, 10*time.Millisecond)
	failedBackend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, CacheBuildStatusReader: failedJobs.status, Logger: slog.New(slog.DiscardHandler)}))
	result, err := failedBackend.ExecuteOperation(t.Context(), "get_cache_build_status", map[string]any{"job_id": failed.JobID})
	requirements.NoError(err)
	status := operationOutput[generated.CacheBuildStatus](t, result)
	assertions.Equal(api.CacheBuildFailed, status.Status)
	requirements.NotNil(status.ErrorData)
	assertions.NotContains(*status.ErrorData, directory)
}

func TestListChangesRequiresAllFilterCapabilities(t *testing.T) {
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)})
	backend := sourceOperationFixture(t, fixture)
	for _, param := range []string{"person_id", "source_id", "conversation_id", "incoming_only"} {
		t.Run(param, func(t *testing.T) {
			requirements := require.New(t)
			capabilities, err := backend.client.MCPCapabilities(t.Context())
			requirements.NoError(err)
			found := false
			for i := range capabilities.Routes {
				route := &capabilities.Routes[i]
				if route.OperationID == "listChangedMessages" {
					found = true
					requirements.Contains(route.QueryParameters, param)
					route.QueryParameters = slices.DeleteFunc(route.QueryParameters, func(name string) bool { return name == param })
				}
			}
			requirements.True(found)
			assert.NotContains(t, newDaemonMCPOperations(backend.client, capabilities).capabilities(), "list_changes")
		})
	}
}

func TestListChangesPreservesActionableRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, code, want string
		status           int
		delegated        bool
	}{
		{"malformed query", "invalid_query", "invalid_query", http.StatusBadRequest, false},
		{"no safe bound", "feature_unavailable", "feature_unavailable", http.StatusServiceUnavailable, false},
		{"owner invalid start", "invalid_start", "invalid_start", http.StatusBadRequest, false},
		{"owner invalid cursor", "invalid_cursor", "invalid_cursor", http.StatusBadRequest, false},
		{"owner rate limit", "rate_limit_exceeded", "rate_limit_exceeded", http.StatusTooManyRequests, false},
		{"owner person missing", "person_not_found", "person_not_found", http.StatusNotFound, false},
		{"owner empty person", "person_scope_empty", "person_scope_empty", http.StatusUnprocessableEntity, false},
		{"owner invalid source ID", "invalid_source_id", "invalid_source_id", http.StatusBadRequest, false},
		{"owner person scope unavailable", "person_scope_unavailable", "person_scope_unavailable", http.StatusServiceUnavailable, false},
		{"owner permission denied", "permission_denied", "operation_refused", http.StatusForbidden, false},
		{"owner agent busy", "agent_read_busy", "operation_refused", http.StatusServiceUnavailable, false},
		{"owner source scope unavailable", "source_scope_unavailable", "operation_refused", http.StatusServiceUnavailable, false},
		{"owner internal error", "internal_error", "operation_refused", http.StatusInternalServerError, false},
		{"delegated permission denied", "permission_denied", "permission_denied", http.StatusForbidden, true},
		{"delegated agent busy", "agent_read_busy", "agent_read_busy", http.StatusServiceUnavailable, true},
		{"delegated source scope unavailable", "source_scope_unavailable", "source_scope_unavailable", http.StatusServiceUnavailable, true},
		{"delegated internal error", "internal_error", "internal_error", http.StatusInternalServerError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"` + tc.code + `"}`))
			})
			backend := &daemonMCPOperations{client: client, delegated: tc.delegated}
			result, handled, err := backend.executeSourceOperation(t.Context(), "list_changes", nil)
			requirements.NoError(err)
			requirements.True(handled)
			requirements.True(result.IsError)
			data, err := json.Marshal(result.Output)
			requirements.NoError(err)
			assert.JSONEq(t, `{"error":"`+tc.want+`","operation_may_have_completed":false}`, string(data))
		})
	}
}

func TestListChangesStartNowPreservesUnauthorized(t *testing.T) {
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/health", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Grant revoked"}`))
	})
	backend := &daemonMCPOperations{client: client, delegated: true, supported: []string{"list_changes"}}
	result, err := backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"start": "now"})
	require.NoError(t, err)
	assert.Equal(t, operationFailure("unauthorized", false), result)
}

func TestListChangesStartNowRequiresSupport(t *testing.T) {
	for _, version := range []string{"5.120.0", "5.+121.0", "6.0.0"} {
		t.Run(version, func(t *testing.T) {
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = fmt.Fprintf(w, `{"status":"ok","api_schema_version":%q}`, version)
				case "/api/v1/messages/changes":
					assert.Equal(t, "beginning", r.URL.Query().Get("start"))
					_, _ = w.Write([]byte(`{"messages":[],"count":0,"has_more":false,"next_cursor":"first","server_time":"2026-09-01T12:00:00Z","complete_through":null}`))
				default:
					assert.Fail(t, "unexpected request", r.URL.Path)
				}
			})
			backend := &daemonMCPOperations{client: client, supported: []string{"list_changes"}}
			result, err := backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"start": "now"})
			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.Equal(t, operationFailure("operation_not_supported", false), result)
			result, err = backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"start": "beginning"})
			require.NoError(t, err)
			assert.Equal(t, "first", operationOutput[generated.ChangesResponse](t, result).NextCursor)
		})
	}
}

func TestListChangesStartNowThroughAdapter(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "feed@example.test", "first", "history", "")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET content_changed_at = '2020-01-01 00:00:00.000' WHERE id = ?"), id)
	require.NoError(t, err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler),
	}))
	result, err := backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"start": "now", "source_ids": []int64{source.ID}})
	require.NoError(t, err)
	head := operationOutput[generated.ChangesResponse](t, result)
	assert.Empty(t, head.Messages)
	require.NotEmpty(t, head.NextCursor)
	assert.NotNil(t, head.CompleteThrough)
	result, err = backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"cursor": head.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, operationFailure("invalid_cursor", false), result)
}

func TestListChangesReturnsLargeArchivedSnippet(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "large@example.com")
	requirements.NoError(err)
	conversation, err := st.EnsureConversationWithType(source.ID, "large-thread", "email_thread", "Large thread")
	requirements.NoError(err)
	snippet := strings.Repeat("x", (1<<20)+1)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, SourceMessageID: "large-message", ConversationID: conversation,
		MessageType: "email", Snippet: sql.NullString{String: snippet, Valid: true},
	})
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET content_changed_at = '2020-01-01 00:00:00.000' WHERE id = ?"), id)
	requirements.NoError(err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "list_changes", map[string]any{"limit": 1, "source_ids": []int64{source.ID}})
	requirements.NoError(err)
	page := operationOutput[generated.ChangesResponse](t, result)
	requirements.Len(page.Messages, 1)
	assertions.Equal(id, page.Messages[0].ID)
	requirements.NotNil(page.Messages[0].Snippet)
	assertions.Equal(snippet, *page.Messages[0].Snippet)
}

func TestOtherMCPOperationsStillLimitResponseSize(t *testing.T) {
	requirements := require.New(t)
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", (1<<20)+1)))
	})
	result, err := readMCPOperationJSON[generated.SourceStatusResponse](t.Context(), client, http.MethodGet, "/api/v1/sources/status", nil, http.StatusOK)
	requirements.NoError(err)
	requirements.True(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assert.JSONEq(t, `{"error":"operation_response_limit_exceeded","operation_may_have_completed":false}`, string(data))
}
