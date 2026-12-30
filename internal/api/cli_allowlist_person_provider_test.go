package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personenrichment"
)

func configureAPIProvider(cfg *config.Config, provider peoplesweep.ProviderConfig) {
	cfg.People.Sweep.Provider = peoplesweep.ProviderSelection{Name: "default"}
	cfg.People.Sweep.Providers = map[string]peoplesweep.ProviderConfig{"default": provider}
}

func completeAPIProvider(keyEnv, model string) peoplesweep.ProviderConfig {
	return peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://provider.example/v1",
		Model: model, Auth: peoplesweep.AuthBearer,
		Credential: peoplesweep.CredentialEnv, CredentialEnv: keyEnv,
		OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
		TokenLimitParameter: "max_completion_tokens",
		RetentionPosture:    "zero_data_retention", TrainingPosture: "no_training",
		AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceMeetingText},
		SourceSince:    "2025-01-01", RequestTimeout: time.Second,
	}
}

func TestCLIRunCommandAllowedPermitsExactPersonProviderCommands(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "status", args: []string{"person", "provider", "status"}, want: true},
		{name: "status flags", args: []string{"person", "provider", "status", "--json"}, want: true},
		{name: "named status", args: []string{"person", "provider", "status", "alpha", "--json"}, want: true},
		{name: "list", args: []string{"person", "provider", "list", "--json"}, want: true},
		{name: "consent", args: []string{"person", "provider", "consent", "--yes"}, want: true},
		{name: "revoke", args: []string{"person", "provider", "revoke"}, want: true},
		{name: "guarded revoke", args: []string{
			"person", "provider", "revoke", "alpha", "--if-fingerprint", strings.Repeat("a", 64),
		}, want: true},
		{name: "targeted revoke", args: []string{
			"person", "provider", "revoke", "alpha", "--fingerprint", strings.Repeat("b", 64),
		}, want: true},
		{name: "check", args: []string{"person", "provider", "check", "--json"}, want: true},
		{name: "named check", args: []string{"person", "provider", "check", "alpha", "--json"}, want: true},
		{name: "named reverify", args: []string{"person", "provider", "reverify", "alpha", "--yes", "--json"}, want: true},
		{name: "guarded check", args: []string{
			"person", "provider", "check", "alpha", "--if-fingerprint", strings.Repeat("a", 64),
		}, want: true},
		{name: "history", args: []string{"person", "provider", "history", "alpha", "--limit", "20"}, want: true},
		// The CLI forwards root logging flags in this form after the command words.
		{name: "status with forwarded logging flags", args: []string{
			"person", "provider", "status", "--semantic-embeddings",
			"--log-level=warn", "--log-sql", "--log-sql-slow-ms=250", "--verbose",
		}, want: true},
		{name: "consent with forwarded log level", args: []string{
			"person", "provider", "consent", "--log-level=warn", "--semantic-embeddings", "--yes",
		}, want: true},
		{name: "history with forwarded slow query threshold", args: []string{
			"person", "provider", "history", "alpha", "--limit", "20", "--log-sql-slow-ms=250",
		}, want: true},
		{name: "forwarded empty log level and negative slow query threshold", args: []string{
			"person", "provider", "check", "alpha", "--log-level=", "--log-sql-slow-ms=-1",
		}, want: true},
		{name: "forwarded false logging switches", args: []string{
			"person", "provider", "list", "--log-sql=false", "--verbose=false",
		}, want: true},
		{name: "logging flag values as separate arguments", args: []string{
			"person", "provider", "status", "alpha", "--log-level", "warn", "--log-sql-slow-ms", "250", "-v",
		}, want: true},
		{name: "log level without value", args: []string{"person", "provider", "status", "--log-level"}},
		{name: "non-integer slow query threshold", args: []string{"person", "provider", "status", "--log-sql-slow-ms=soon"}},
		{name: "verbose with non-boolean value", args: []string{"person", "provider", "list", "--verbose=loud"}},
		{name: "non-integer history limit", args: []string{"person", "provider", "history", "alpha", "--limit=soon"}},
		{name: "fingerprint value swallowing a flag", args: []string{
			"person", "provider", "revoke", "alpha", "--fingerprint", "--json",
		}},
		{name: "local flag after terminator", args: []string{"person", "provider", "check", "--", "--api-key=secret-canary"}},
		{name: "add is local", args: []string{"person", "provider", "add", "alpha"}},
		{name: "use is local", args: []string{"person", "provider", "use", "alpha"}},
		{name: "remove is local", args: []string{"person", "provider", "remove", "alpha"}},
		{name: "login is local", args: []string{"person", "provider", "login"}},
		{name: "models are local", args: []string{"person", "provider", "models"}},
		{name: "secret flag smuggling", args: []string{"person", "provider", "check", "--api-key=secret-canary"}},
		{name: "control profile name", args: []string{"person", "provider", "check", "bad\nname"}},
		{name: "oversize profile name", args: []string{"person", "provider", "history", strings.Repeat("x", 65)}},
		{name: "invalid guarded revoke fingerprint", args: []string{
			"person", "provider", "revoke", "alpha", "--if-fingerprint", "not-a-fingerprint",
		}},
		{name: "guarded revoke without profile", args: []string{
			"person", "provider", "revoke", "--if-fingerprint", strings.Repeat("a", 64),
		}},
		{name: "extra positional smuggling", args: []string{"person", "provider", "check", "alpha", "beta"}},
		{name: "active reverify", args: []string{"person", "provider", "reverify", "--yes"}, want: true},
		{name: "reverify extra positional", args: []string{"person", "provider", "reverify", "alpha", "beta", "--yes"}},
		{name: "reverify semantic flag", args: []string{"person", "provider", "reverify", "alpha", "--semantic-embeddings", "--yes"}},
		{name: "reverify credential smuggling", args: []string{"person", "provider", "reverify", "alpha", "--api-key=secret-canary", "--yes"}},
		{name: "list positional smuggling", args: []string{"person", "provider", "list", "alpha"}},
		{name: "missing operation", args: []string{"person", "provider"}},
		{name: "unknown operation", args: []string{"person", "provider", "run"}},
		{name: "ordinary person mutation", args: []string{"person", "delete", "7"}},
		{name: "different nested group", args: []string{"person", "attributes", "list", "7"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, cliRunCommandAllowed(test.args))
		})
	}
}

func TestCLIRunEnvAllowedPermitsConfiguredPeopleProviderKeyOnly(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	srv := &Server{cfg: &config.Config{}}
	configureAPIProvider(srv.cfg, peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolOpenAIChat, Credential: peoplesweep.CredentialEnv,
		CredentialEnv: "MSGVAULT_PEOPLE_PROVIDER_KEY",
	})

	checks.True(srv.cliRunEnvAllowed("MSGVAULT_PEOPLE_PROVIDER_KEY"))
	checks.False(srv.cliRunEnvAllowed("OPENAI_API_KEY"))

	unconfigured := &Server{cfg: &config.Config{}}
	checks.False(unconfigured.cliRunEnvAllowed("MSGVAULT_PEOPLE_PROVIDER_KEY"))

	codex := &Server{cfg: &config.Config{}}
	configureAPIProvider(codex.cfg, peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolCodexAppServer, Credential: peoplesweep.CredentialNone,
	})
	checks.False(codex.cliRunEnvAllowed("MSGVAULT_PEOPLE_PROVIDER_KEY"))
}

func TestCLIAllowlistPermitsExactPersonSweepAndTiersCommands(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args []string
		want bool
	}{
		{args: []string{"person", "sweep", "run"}, want: true},
		{args: []string{"person", "sweep", "status", "--json"}, want: true},
		{args: []string{"person", "sweep", "history", "--limit", "20"}, want: true},
		{args: []string{"person", "sweep"}},
		{args: []string{"person", "sweep", "delete"}},
		{args: []string{"person", "sweep", "run-everything"}},
		{args: []string{"person", "tiers", "preview"}, want: true},
		{args: []string{"person", "tiers", "explain", "7", "--json"}, want: true},
		{args: []string{"person", "tiers"}},
		{args: []string{"person", "tiers", "apply"}},
	}
	for _, test := range tests {
		assert.Equal(t, test.want, cliRunCommandAllowed(test.args), test.args)
	}
}

func TestCLIAllowlistRejectsProviderCredentialValuesInDaemonRequest(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.People.Sweep.Enabled = true
	cfg.People.Sweep.Provider = peoplesweep.ProviderSelection{Name: "default"}
	cfg.People.Sweep.Providers = map[string]peoplesweep.ProviderConfig{
		"default": completeAPIProvider("STALE_ACTIVE_KEY", "active-model"),
	}
	require.NoError(cfg.Save())

	latest, err := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	latest.People.Sweep.Providers["named"] = completeAPIProvider("EXACT_NAMED_KEY", "named-model")
	require.NoError(latest.Save())

	srv := &Server{cfg: cfg}
	args := []string{"person", "provider", "check", "named", "--json"}
	assert.False(srv.cliRunEnvAllowedForCommand(args, "EXACT_NAMED_KEY"))
	assert.False(srv.cliRunEnvAllowedForCommand(args, "STALE_ACTIVE_KEY"))
	assert.False(srv.cliRunEnvAllowedForCommand(args, "OPENAI_API_KEY"))
}

func TestCLIAllowlistPersonSweepForwardsExactCredentialOnly(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	srv := &Server{cfg: &config.Config{}}
	configureAPIProvider(srv.cfg, peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolOpenAIChat, Credential: peoplesweep.CredentialEnv,
		CredentialEnv: "PEOPLE_SWEEP_KEY",
	})
	srv.cfg.Vector.Embeddings.APIKeyEnv = "EMBEDDINGS_KEY"

	checks.True(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "run"}, "PEOPLE_SWEEP_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "run"}, "EMBEDDINGS_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "run"}, "DOCUMENT_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "status"}, "PEOPLE_SWEEP_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "history"}, "PEOPLE_SWEEP_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"person", "sweep", "show", "attempt-1"}, "PEOPLE_SWEEP_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(
		[]string{"add-account"}, "PEOPLE_SWEEP_KEY"))
}

func TestCLIAllowlistCodexProviderOperations(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	for _, operation := range []string{"login", "models"} {
		args := []string{"person", "provider", operation}
		checks.False(cliRunCommandAllowed(args), args)
	}
	for _, operation := range []string{"logout", "delete", "exec", "account"} {
		args := []string{"person", "provider", operation}
		checks.False(cliRunCommandAllowed(args), args)
	}

	srv := &Server{cfg: &config.Config{}}
	configureAPIProvider(srv.cfg, peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolCodexAppServer, Credential: peoplesweep.CredentialNone,
	})
	for _, operation := range []string{"login", "models", "status", "check"} {
		checks.False(srv.cliRunEnvAllowedForCommand(
			[]string{"person", "provider", operation}, "MUST_NOT_FORWARD"), operation)
	}
}

func TestCLIRunCommandAllowedPermitsExactPersonEnrichmentCommandsAndRejectsRawShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "history", args: []string{"person", "enrichment", "history", "--person=7", "--limit=5", "--json"}, want: true},
		{name: "history provider", args: []string{"person", "enrichment", "history", "--provider=exa"}},
		{name: "status", args: []string{"person", "enrichment", "status", "--limit=20", "--json"}, want: true},
		{name: "profiles", args: []string{"person", "enrichment", "profiles"}, want: true},
		{name: "consent", args: []string{"person", "enrichment", "consent", strings.Repeat("a", 64)}, want: true},
		{name: "revoke", args: []string{"person", "enrichment", "revoke", "--all"}, want: true},
		{name: "run", args: []string{"person", "enrichment", "run", "--person=7", "--provider=exa-default", "--idempotency-key=run-1"}, want: true},
		{name: "safe digest suppression", args: []string{
			"person", "enrichment", "suppress", "--provider-namespace=exa:" + strings.Repeat("a", 64),
			"--identifier-class=email", "--normalization-version=email-v1", "--key-id=" + strings.Repeat("b", 64),
			"--digest=" + strings.Repeat("c", 64), "--reason=opt_out", "--actor=cli",
		}, want: true},
		{name: "person suppression", args: []string{"person", "enrichment", "suppress", "--person=7", "--reason=data_subject_request"}, want: true},
		{name: "raw provider flag rejected", args: []string{"person", "enrichment", "suppress", "--provider=exa-default", "--identifier-class=email", "--reason=opt_out"}},
		{name: "raw positional rejected", args: []string{"person", "enrichment", "suppress", "person@example.test", "--reason=opt_out"}},
		{name: "raw metadata field rejected", args: []string{
			"person", "enrichment", "suppress", "--provider-namespace=exa:" + strings.Repeat("a", 64),
			"--identifier-class=email", "--normalization-version=Opaque-ID", "--key-id=" + strings.Repeat("b", 64),
			"--digest=" + strings.Repeat("c", 64), "--reason=opt_out", "--actor=cli",
		}},
		{name: "unknown flag rejected", args: []string{"person", "enrichment", "status", "--credential=secret"}},
		{name: "forwarded logging flags", args: []string{
			"person", "enrichment", "profiles", "--log-level=warn", "--log-sql", "--log-sql-slow-ms=250", "--verbose=false",
		}, want: true},
		{name: "run without person", args: []string{"person", "enrichment", "run", "--provider=exa-default", "--idempotency-key=run-1"}},
		{name: "run with non-integer person", args: []string{
			"person", "enrichment", "run", "--person=seven", "--provider=exa-default", "--idempotency-key=run-1",
		}},
		{name: "json with non-boolean value", args: []string{"person", "enrichment", "profiles", "--json=loud"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, cliRunCommandAllowed(test.args))
		})
	}
}

func TestCLIRunCommandAllowedRejectsPersonSuppressionMetadataSmuggling(t *testing.T) {
	t.Parallel()
	for _, field := range []string{
		"provider-namespace", "identifier-class", "normalization-version", "key-id", "digest", "actor",
	} {
		t.Run(field, func(t *testing.T) {
			args := []string{"person", "enrichment", "suppress", "--person=7", "--reason=opt_out",
				"--" + field + "=RAW-MARKER"}
			assert.False(t, cliRunCommandAllowed(args))
		})
	}
}

func TestCLIAllowlistPersonEnrichmentForwardsOnlyCommandCredentials(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	srv := &Server{cfg: &config.Config{}}
	srv.cfg.People.Enrichment.SuppressionKeyEnv = "ENRICHMENT_SUPPRESSION_KEY"
	srv.cfg.People.Enrichment.Providers = []personenrichment.ProviderConfig{
		{Name: "exa-primary", Enabled: true, APIKeyEnv: "EXA_PRIMARY_KEY"},
		{Name: "exa-secondary", Enabled: true, APIKeyEnv: "EXA_SECONDARY_KEY"},
		{Name: "exa-disabled", Enabled: false, APIKeyEnv: "EXA_DISABLED_KEY"},
	}

	run := []string{"person", "enrichment", "run", "--person=7", "--provider=exa-primary", "--idempotency-key=run-1"}
	checks.True(srv.cliRunEnvAllowedForCommand(run, "ENRICHMENT_SUPPRESSION_KEY"))
	checks.True(srv.cliRunEnvAllowedForCommand(run, "EXA_PRIMARY_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(run, "EXA_SECONDARY_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(run, "EXA_DISABLED_KEY"))

	personSuppression := []string{"person", "enrichment", "suppress", "--person=7", "--reason=data_subject_request"}
	checks.True(srv.cliRunEnvAllowedForCommand(personSuppression, "ENRICHMENT_SUPPRESSION_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand(personSuppression, "EXA_PRIMARY_KEY"))

	digestSuppression := []string{"person", "enrichment", "suppress", "--provider-namespace=exa:" + strings.Repeat("a", 64),
		"--identifier-class=email", "--normalization-version=email-v1", "--key-id=" + strings.Repeat("b", 64),
		"--digest=" + strings.Repeat("c", 64), "--reason=opt_out", "--actor=cli"}
	checks.False(srv.cliRunEnvAllowedForCommand(digestSuppression, "ENRICHMENT_SUPPRESSION_KEY"))
	separateProvider := []string{"person", "enrichment", "run", "--person", "7", "--provider", "exa-primary",
		"--idempotency-key", "run-1", "-v"}
	checks.True(srv.cliRunEnvAllowedForCommand(separateProvider, "EXA_PRIMARY_KEY"))
	checks.False(srv.cliRunEnvAllowedForCommand([]string{"person", "enrichment", "status"}, "EXA_PRIMARY_KEY"))
}

func TestCLIAllowlistPersonSweepForwardsCredentialDespiteInvalidDaemonSetting(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.People.Sweep.Enabled = true
	configureAPIProvider(cfg, completeAPIProvider("PEOPLE_SWEEP_KEY", "active-model"))
	require.NoError(cfg.Save())
	latest, err := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	latest.Integrations.Kata.Endpoint = "://invalid"
	require.NoError(latest.Save())

	srv := &Server{cfg: cfg}
	require.True(srv.cliRunEnvAllowedForCommand([]string{"person", "sweep", "run"}, "PEOPLE_SWEEP_KEY"))
}

func TestCLIAllowlistGuardedProviderCheckForwardsCredentialForEveryLoggingFlagForm(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = t.TempDir()
	cfg.People.Sweep.Providers = map[string]peoplesweep.ProviderConfig{
		"named": completeAPIProvider("NAMED_KEY", "named-model"),
	}
	selected := cfg.People.Sweep
	selected.Enabled = true
	selected.Provider = peoplesweep.ProviderSelection{Name: "named"}
	profile, err := selected.Profile()
	require.NoError(err)
	srv := &Server{cfg: cfg}

	guard := "--if-fingerprint=" + profile.Fingerprint
	for _, logging := range [][]string{
		nil,
		{"--log-level=warn", "--verbose"},
		{"--log-level", "warn"},
		{"-v"},
		{"--log-sql-slow-ms", "250"},
	} {
		args := append([]string{"person", "provider", "check", "named", guard}, logging...)
		require.True(cliRunCommandAllowed(args), args)
		assert.True(t, srv.cliRunEnvAllowedForCommand(args, "NAMED_KEY"), args)
		assert.False(t, srv.cliRunEnvAllowedForCommand(args, "OTHER_KEY"), args)
	}

	stale := []string{"person", "provider", "check", "named", "--if-fingerprint=" + strings.Repeat("a", 64)}
	assert.False(t, srv.cliRunEnvAllowedForCommand(stale, "NAMED_KEY"))
}

func TestCLIRunCommandAllowedRejectsRepeatedPersonFlags(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"raw actor overwritten by empty value": {
			"person", "enrichment", "suppress", "--person=7", "--reason=opt_out",
			"--actor=RAW-MARKER", "--actor=",
		},
		"repeated enrichment provider": {
			"person", "enrichment", "run", "--person=7", "--provider=exa-primary",
			"--provider=exa-secondary", "--idempotency-key=run-1",
		},
		"repeated provider fingerprint guard": {
			"person", "provider", "check", "alpha",
			"--if-fingerprint=" + strings.Repeat("a", 64), "--if-fingerprint=" + strings.Repeat("b", 64),
		},
		"repeated logging flag":        {"person", "provider", "status", "--log-level=warn", "--log-level=debug"},
		"verbose given long and short": {"person", "provider", "status", "--verbose", "-v"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, cliRunCommandAllowed(args))
		})
	}
}

func TestPersonSweepShowOwnerOnly(t *testing.T) {
	t.Parallel()
	runs := 0
	st := &mockStore{runFunc: func(_ context.Context, req CLIRunRequest, _ func(CLIRunEvent) error) error {
		runs++
		assert.Equal(t, []string{"person", "sweep", "show", "--json", "attempt-1"}, req.Args)
		return nil
	}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{
		APIKey: "owner-key", AgentAccess: true,
		RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: "remote-key"}},
	}}, st, nil, testLogger())
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("fixture", []agentgrant.Permission{agentgrant.PermissionDraftCreate},
		[]agentgrant.SourceRef{{ID: 1, Type: "imap", Identifier: "reader@example.test"}}, time.Time{})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, header, key string
		want, wantRuns    int
	}{
		{"owner", "X-Api-Key", "owner-key", http.StatusOK, 1},
		{"remote reader", "X-Api-Key", "remote-key", http.StatusForbidden, 0},
		{"delegated grant", apiprotocol.AgentTokenHeader, token, http.StatusBadRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := runs
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run",
				strings.NewReader(`{"args":["person","sweep","show","--json","attempt-1"]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(tc.header, tc.key)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
			assert.Equal(t, tc.wantRuns, runs-before)
			if tc.header == apiprotocol.AgentTokenHeader {
				assert.Contains(t, w.Body.String(), "command_not_allowed")
			}
		})
	}
}
