package cmd

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const enrichmentExaFixture = `[[people.enrichment.providers]]
name = "example"
kind = "exa"
enabled = false
endpoint = "https://provider.example/search"
api_key_env = "TEST_ENRICHMENT_API_KEY"
mode = "people"
allowed_identifiers = ["name"]
target_keys = ["` + store.AttributeUniversalIDLocation + `"]
retention_posture = "zero_retention"
training_posture = "no_training"
refresh_interval = "24h"
max_requests_per_run = 5
max_requests_per_day = 50
`

func TestEnrichmentReplacementRequiresReconstructablePolicy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	enabled := true
	kind, endpoint, poll, refresh, timeout, interval, age, retention, training := "sixtyfour", "https://provider.example/search", "https://provider.example/poll", "24h", "1m", "1s", "1h", "zero_retention", "no_training"
	ids, keys := []string{"name"}, []string{"attribute:bio"}
	sensitive := false
	retries, run, day := int64(2), int64(10), int64(20)
	provider := enrichmentProvider{Credential: &generated.SecretSettingState{}, Name: "example", Kind: &kind, Enabled: &enabled, Endpoint: &endpoint, PollEndpoint: &poll, AllowedIdentifiers: &ids, TargetKeys: &keys, AllowSensitiveTargets: &sensitive, RetentionPosture: &retention, TrainingPosture: &training, RefreshInterval: &refresh, RequestTimeout: &timeout, PollInterval: &interval, MaxJobAge: &age, MaxRetries: &retries, MaxRequestsPerRun: &run, MaxRequestsPerDay: &day}
	replacement, ok := enrichmentReplacement(provider)
	require.True(ok)
	assert.Nil(replacement.NumResults)
	provider.NumResults = new(int64(3))
	replacement, ok = enrichmentReplacement(provider)
	require.True(ok)
	require.NotNil(replacement.NumResults)
	assert.Equal(int64(3), *replacement.NumResults)
	for _, invalidName := range []string{" example ", "foo/bar", ".", "..", "suppression"} {
		bad := provider
		bad.Name = invalidName
		_, ok = enrichmentReplacement(bad)
		assert.False(ok, invalidName)
	}
	padded := " standard "
	provider.Tier = &padded
	_, ok = enrichmentReplacement(provider)
	assert.False(ok)
	provider.Tier = nil
	provider.PollEndpoint = nil
	provider.Kind = new("exa")
	provider.Credential = &generated.SecretSettingState{}
	_, ok = enrichmentReplacement(provider)
	require.True(ok)
	provider.PollEndpoint = &poll
	_, ok = enrichmentReplacement(provider)
	assert.False(ok)
	provider.PollEndpoint = nil
	provider.Credential = nil
	_, ok = enrichmentReplacement(provider)
	assert.False(ok)
	provider.PollEndpoint = &poll
	provider.Kind = new("sixtyfour")
	_, ok = enrichmentReplacement(provider)
	assert.False(ok)
	provider.Credential = &generated.SecretSettingState{}
	provider.Endpoint = nil
	_, ok = enrichmentReplacement(provider)
	assert.False(ok)
}

func TestEnrichmentPolicyNativeReplacement(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	require.NoError(os.WriteFile(path, []byte(enrichmentExaFixture), 0o600))
	cfg, err := config.Load(path, directory)
	require.NoError(err)
	cfg.Data.DataDir = directory
	backend := sourceOperationFixture(t, api.NewServer(cfg, &storeAPIAdapter{store: storetest.New(t).Store}, nil, slog.New(slog.DiscardHandler)))
	result, handled, err := backend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	require.True(handled)
	policy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	require.Len(policy.Providers, 1)
	require.NotEmpty(policy.ETag)
	data, err := json.Marshal(policy)
	require.NoError(err)
	assert.NotContains(string(data), "provider.example")
	missing, err := backend.ExecuteOperation(t.Context(), "update_enrichment_policy", map[string]any{"name": "missing", "etag": policy.ETag, "enabled": true})
	require.NoError(err)
	require.True(missing.IsError)
	missingJSON, err := json.Marshal(missing.Output)
	require.NoError(err)
	assert.Contains(string(missingJSON), "provider_not_found")
	args := map[string]any{"name": "example", "etag": policy.ETag, "max_requests_per_day": 25, "max_requests_per_run": 7, "max_retries": 2}
	disclosure, handled, err := backend.enrichmentOperationDisclosure(t.Context(), "update_enrichment_policy", args)
	require.NoError(err)
	require.True(handled)
	assert.NotContains(disclosure, "provider.example")
	result, handled, err = backend.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", args)
	require.NoError(err)
	require.True(handled)
	updated := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	assert.Equal(int64(25), updated.Providers[0].MaxRequestsPerDay)
	assert.Equal(int64(2), updated.Providers[0].MaxRetries)
	reloaded, err := config.Load(path, directory)
	require.NoError(err)
	require.Len(reloaded.People.Enrichment.Providers, 1)
	native := reloaded.People.Enrichment.Providers[0]
	assert.Equal("https://provider.example/search", native.Endpoint)
	assert.Equal("TEST_ENRICHMENT_API_KEY", native.APIKeyEnv)
	assert.Empty(native.PollEndpoint)
	assert.Equal(1, native.NumResults)
	assert.Equal([]string{store.AttributeUniversalIDLocation}, native.TargetKeys)
	assert.Equal(int64(7), native.MaxRequestsPerRun)
	assert.Equal("zero_retention", native.RetentionPosture)
	assert.Equal("no_training", native.TrainingPosture)
	assert.Equal("name", string(native.AllowedIdentifiers[0]))
	result, _, err = backend.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", args)
	require.NoError(err)
	require.True(result.IsError)
	encoded, err := json.Marshal(result.Output)
	require.NoError(err)
	assert.Contains(string(encoded), "settings_conflict")
	enable := map[string]any{"name": "example", "etag": updated.ETag, "enabled": true}
	result, _, err = backend.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", enable)
	require.NoError(err)
	enabledPolicy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	assert.True(enabledPolicy.Providers[0].Enabled)

	// Sixtyfour supports numeric edits while preserving its hidden policy.
	sixtyDir := t.TempDir()
	sixtyPath := filepath.Join(sixtyDir, "config.toml")
	sixtyConfig := `[[people.enrichment.providers]]
name = "example"
kind = "sixtyfour"
enabled = false
endpoint = "https://provider.example/search"
poll_endpoint = "https://provider.example/poll"
tier = "standard"
num_results = 3
allowed_identifiers = ["name", "current_company"]
target_keys = ["attribute:bio"]
retention_posture = "zero_retention"
training_posture = "no_training"
refresh_interval = "24h"
max_requests_per_run = 5
max_requests_per_day = 50
`
	require.NoError(os.WriteFile(sixtyPath, []byte(sixtyConfig), 0o600))
	sixtyCfg, err := config.Load(sixtyPath, sixtyDir)
	require.NoError(err)
	sixtyCfg.Data.DataDir = sixtyDir
	sixty := sourceOperationFixture(t, api.NewServer(sixtyCfg, nil, nil, slog.New(slog.DiscardHandler)))
	result, _, err = sixty.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	sixtyPolicy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	require.Len(sixtyPolicy.Providers, 1)
	result, _, err = sixty.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", map[string]any{"name": "example", "etag": sixtyPolicy.ETag, "max_requests_per_run": 3})
	require.NoError(err)
	sixtyUpdated := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	assert.Equal(int64(3), sixtyUpdated.Providers[0].MaxRequestsPerRun)
	sixtyReloaded, err := config.Load(sixtyPath, sixtyDir)
	require.NoError(err)
	require.Len(sixtyReloaded.People.Enrichment.Providers, 1)
	assert.Equal("https://provider.example/poll", sixtyReloaded.People.Enrichment.Providers[0].PollEndpoint)
	assert.Equal("standard", sixtyReloaded.People.Enrichment.Providers[0].Tier)
	assert.Equal(3, sixtyReloaded.People.Enrichment.Providers[0].NumResults)

	// Disabled providers with non-default num_results keep their value across edits.
	customExaDir := t.TempDir()
	customExaPath := filepath.Join(customExaDir, "config.toml")
	customExa := enrichmentExaFixture + "num_results = 4\n"
	require.NoError(os.WriteFile(customExaPath, []byte(customExa), 0o600))
	customExaCfg, err := config.Load(customExaPath, customExaDir)
	require.NoError(err)
	customExaCfg.Data.DataDir = customExaDir
	customExaBackend := sourceOperationFixture(t, api.NewServer(customExaCfg, nil, nil, slog.New(slog.DiscardHandler)))
	result, _, err = customExaBackend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	customExaPolicy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	result, _, err = customExaBackend.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", map[string]any{"name": "example", "etag": customExaPolicy.ETag, "max_retries": 3})
	require.NoError(err)
	require.False(result.IsError)
	customExaReloaded, err := config.Load(customExaPath, customExaDir)
	require.NoError(err)
	require.Len(customExaReloaded.People.Enrichment.Providers, 1)
	assert.Equal(4, customExaReloaded.People.Enrichment.Providers[0].NumResults)
	assert.Equal(3, customExaReloaded.People.Enrichment.Providers[0].MaxRetries)

	// Dot-segment provider names pass credential ID validation but cannot be safely addressed in PUT paths.
	for _, unsafeName := range []string{".", ".."} {
		unsafeDir := t.TempDir()
		unsafePath := filepath.Join(unsafeDir, "config.toml")
		unsafeInitial := strings.Replace(enrichmentExaFixture, `name = "example"`, `name = "`+unsafeName+`"`, 1)
		require.NoError(os.WriteFile(unsafePath, []byte(unsafeInitial), 0o600))
		unsafeCfg, err := config.Load(unsafePath, unsafeDir)
		require.NoError(err)
		unsafeCfg.Data.DataDir = unsafeDir
		unsafeBackend := sourceOperationFixture(t, api.NewServer(unsafeCfg, nil, nil, slog.New(slog.DiscardHandler)))
		result, _, err = unsafeBackend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
		require.NoError(err)
		unsafePolicy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
		editArgs := map[string]any{"name": unsafeName, "etag": unsafePolicy.ETag, "max_retries": 2}
		_, handled, err = unsafeBackend.enrichmentOperationDisclosure(t.Context(), "update_enrichment_policy", editArgs)
		require.True(handled)
		var refusal *mcpserver.OperationRefusalError
		require.ErrorAs(err, &refusal)
		assert.Equal("provider_policy_unreconstructable", refusal.Code)
		afterUnsafe, err := os.ReadFile(unsafePath)
		require.NoError(err)
		assert.Equal(unsafeInitial, string(afterUnsafe))
	}

	// A real settings snapshot with enrichment enabled cannot lose its last provider.
	secondDir := t.TempDir()
	secondPath := filepath.Join(secondDir, "config.toml")
	initial := "[people.enrichment]\nenabled = true\nsuppression_key_env = \"TEST_SUPPRESSION_KEY\"\n" + strings.Replace(enrichmentExaFixture, "enabled = false", "enabled = true", 1)
	require.NoError(os.WriteFile(secondPath, []byte(initial), 0o600))
	secondCfg, err := config.Load(secondPath, secondDir)
	require.NoError(err)
	secondCfg.Data.DataDir = secondDir
	second := sourceOperationFixture(t, api.NewServer(secondCfg, nil, nil, slog.New(slog.DiscardHandler)))
	result, _, err = second.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	current := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	disable := map[string]any{"name": "example", "etag": current.ETag, "enabled": false}
	_, _, err = second.enrichmentOperationDisclosure(t.Context(), "update_enrichment_policy", disable)
	require.NoError(err)
	result, _, err = second.executeEnrichmentOperation(t.Context(), "update_enrichment_policy", disable)
	require.NoError(err)
	require.True(result.IsError)
	encoded, err = json.Marshal(result.Output)
	require.NoError(err)
	assert.JSONEq(`{"error":"validation_failed","operation_may_have_completed":true}`, string(encoded))
	after, err := os.ReadFile(secondPath)
	require.NoError(err)
	assert.Equal(initial, string(after))
}

func TestEnrichmentCapabilityRequiresExactRouteAndProperties(t *testing.T) {
	assert := assert.New(t)
	props := []string{"kind", "enabled", "endpoint", "poll_endpoint", "mode", "tier", "num_results", "allowed_identifiers", "target_keys", "allow_sensitive_targets", "retention_posture", "training_posture", "refresh_interval", "request_timeout", "poll_interval", "max_job_age", "max_retries", "max_requests_per_run", "max_requests_per_day"}
	caps := &apiprotocol.MCPCapabilities{Routes: []apiprotocol.MCPRouteDescriptor{{OperationID: "putSettingsPersonEnrichmentProvider", RequestProperties: props}}}
	hasRoute := func(id, method, path string, _ ...string) bool {
		return (id == "getSettings" && method == http.MethodGet && path == "/api/v1/settings") || (id == "putSettingsPersonEnrichmentProvider" && method == http.MethodPut && path == "/api/v1/settings/person-enrichment/providers/{name}")
	}
	assert.Equal([]string{"get_enrichment_policy", "update_enrichment_policy"}, enrichmentMCPCapabilities(hasRoute, caps))
	for i := range props {
		caps.Routes[0].RequestProperties = append(append([]string{}, props[:i]...), props[i+1:]...)
		assert.Equal([]string{"get_enrichment_policy"}, enrichmentMCPCapabilities(hasRoute, caps), props[i])
	}
	caps.Routes[0].RequestProperties = append(append([]string{}, props...), "future_field")
	assert.Equal([]string{"get_enrichment_policy"}, enrichmentMCPCapabilities(hasRoute, caps))
	assert.Empty(enrichmentMCPCapabilities(func(string, string, string, ...string) bool { return false }, caps))
}

func TestEnrichmentProjectionRejectsMissingPolicyFields(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	body := `{"pending_restart":false,"person_enrichment_providers":[{"name":"example"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"revision"`)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(err)
	backend := &daemonMCPOperations{client: client}
	result, _, err := backend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	assert.True(result.IsError)
	body = `{}`
	result, _, err = backend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	assert.True(result.IsError)
	body = `{"pending_restart":false}`
	result, _, err = backend.executeEnrichmentOperation(t.Context(), "get_enrichment_policy", nil)
	require.NoError(err)
	policy := operationOutput[mcpserver.EnrichmentPolicy](t, result)
	assert.Empty(policy.Providers)
	assert.False(policy.PendingRestart)
}

func TestEnrichmentPolicySDKRequiresApproval(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	require.NoError(os.WriteFile(path, []byte(enrichmentExaFixture), 0o600))
	cfg, err := config.Load(path, directory)
	require.NoError(err)
	cfg.Data.DataDir = directory
	backend := sourceOperationFixture(t, api.NewServer(cfg, nil, nil, slog.New(slog.DiscardHandler)))
	approvals := 0
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyEnrichmentSettings}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approvals++
		assert.Contains(request.Params.Message, "stored credential")
		assert.NotContains(request.Params.Message, "provider.example")
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_enrichment_policy"})
	require.NoError(err)
	require.False(result.IsError)
	data, err := json.Marshal(result.StructuredContent)
	require.NoError(err)
	var policy mcpserver.EnrichmentPolicy
	require.NoError(json.Unmarshal(data, &policy))
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "update_enrichment_policy", Arguments: map[string]any{"name": "example", "etag": policy.ETag, "max_requests_per_day": 25}})
	require.NoError(err)
	require.False(result.IsError)
	assert.Equal(1, approvals)
}
