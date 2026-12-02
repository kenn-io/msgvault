package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/pgvector"
)

func TestRestartJobValidation(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	st := testutil.NewTestStore(t)
	logger := slog.New(slog.DiscardHandler)
	validate := func() error { return validateRestartJobs(t.Context(), cfg, st, cfg.DatabaseDSN(), logger) }
	cfg.CardDAV = config.CardDAVConfig{BaseURL: "https://contacts.example.test", Username: "person@example.test", Enabled: true, Schedule: "0 2 * * ,"}
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, PrincipalURL: "https://contacts.example.test/principal/", HomeURL: "https://contacts.example.test/home/"})
	require.NoError(t, err)
	require.NoError(t, carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, Password: "synthetic", ConnectionGeneration: 1}))
	require.ErrorContains(t, validate(), "schedule CardDAV")
	cfg.CardDAV.Enabled = false
	require.NoError(t, validate())
	named := cfg.CardDAV
	named.Enabled = true
	named.Username = "work@example.test"
	cfg.CardDAVConnections = map[string]config.CardDAVConfig{"work": named}
	_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{ConnectionName: "work", BaseURL: named.BaseURL, Username: named.Username, PrincipalURL: "https://contacts.example.test/principal/", HomeURL: "https://contacts.example.test/home/"})
	require.NoError(t, err)
	tokenDir, err := carddav.ConnectionTokenDir(cfg.TokensDir(), "work")
	require.NoError(t, err)
	require.NoError(t, carddav.SaveCredential(tokenDir, carddav.Credential{BaseURL: named.BaseURL, Username: named.Username, Password: "synthetic", ConnectionGeneration: 1}))
	require.ErrorContains(t, validate(), "schedule CardDAV connection work")
	delete(cfg.CardDAVConnections, "work")
	cfg.People.Enrichment.Enabled = true
	cfg.People.Enrichment.Schedule = "0 2 * * ,"
	require.ErrorContains(t, validate(), "cron")
	cfg.People.Enrichment.Schedule = "0 2 * * *"
	cfg.People.Enrichment.Providers = []personenrichment.ProviderConfig{{
		Name: "example", Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://provider.example.test/search", APIKeyEnv: "TEST_PROVIDER_KEY", Mode: "deep", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
		TargetKeys:         []string{"attribute:missing"}, RetentionPosture: "zero_retention", TrainingPosture: "no_training",
		RefreshInterval: time.Hour, RequestTimeout: time.Minute, PollInterval: time.Minute,
		MaxJobAge: time.Hour, MaxRetries: 2, MaxRequestsPerRun: 100, MaxRequestsPerDay: 1000,
	}}
	require.ErrorContains(t, validate(), "attribute:missing")
	cfg.People.Enrichment.Enabled = false
	require.NoError(t, validate())
}

func TestRestartArgumentsPreserveFlags(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, string(startupCacheBuildIntentFull))
	originalArgs := os.Args
	originalReexec := reexecServe
	t.Cleanup(func() { os.Args = originalArgs; reexecServe = originalReexec })
	for _, tc := range []struct {
		name string
		args []string
		port int
		want []string
	}{
		{"explicit zero", []string{"msgvault", "--home", "/example", "serve", "--port", "0"}, 4321, []string{"msgvault", "--home", "/example", "serve", "--port", "0", "--port", "4321"}},
		{"config zero", []string{"msgvault", "--home", "/example", "serve"}, 4321, []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}},
		{"fixed", []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}, 0, []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = append([]string(nil), tc.args...)
			var got, gotEnv []string
			reexecServe = func(_ context.Context, args, env []string) error { got, gotEnv = args, env; return nil }
			root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
				invocationFromCommand(command).restart.Store(&restartError{port: tc.port})
				return nil
			}}
			root.SetArgs([]string{})
			require.NoError(t, executeAndRestart(t.Context(), root))
			assert.Equal(t, tc.want, got)
			assert.False(t, containsEnvKey(gotEnv, daemonStartupCacheBuildEnv))
			assert.Equal(t, tc.args, os.Args)
			serve := &cobra.Command{Use: "serve"}
			addServeConfigFlags(serve)
			require.NoError(t, serve.ParseFlags(got[4:]))
			port, err := serve.Flags().GetInt("port")
			require.NoError(t, err)
			assert.Equal(t, 4321, port)
		})
	}
}

func TestRestartAfterContextCancellation(t *testing.T) {
	originalReexec := reexecServe
	t.Cleanup(func() { reexecServe = originalReexec })
	reexecServe = func(ctx context.Context, _, _ []string) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
		invocationFromCommand(command).restart.Store(&restartError{})
		cancel()
		return nil
	}}
	root.SetArgs([]string{})
	require.NoError(t, executeAndRestart(ctx, root))
}

func containsEnvKey(env []string, key string) bool {
	for _, entry := range env {
		if strings.HasPrefix(entry, key+"=") {
			return true
		}
	}
	return false
}

func TestServeRestartValidatesAndReexecutes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fixed bool
	}{{"automatic port", false}, {"same fixed port", true}} {
		t.Run(tc.name, func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, tc.fixed, "") })
	}
}

func TestServeRestartRejectsSavedConfig(t *testing.T) {
	for _, name := range []string{"backend", "schedule", "suppression", "enrichment schedule", "enrichment target"} {
		t.Run(name, func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, false, name) })
	}
}

func testServeRestartValidatesAndReexecutes(t *testing.T, fixed bool, invalid string) {
	t.Helper()
	home := t.TempDir()
	configPath := filepath.Join(home, "custom.toml")
	content := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	root := newRootCommand()
	leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	root.SetArgs([]string{"--home", home, "--config", configPath, "serve"})
	replaced := make(chan []string, 1)
	original := reexecServe
	reexecServe = func(_ context.Context, _ []string, env []string) error {
		replaced <- env
		return nil
	}
	t.Cleanup(func() { reexecServe = original })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() { defer close(finished); done <- executeAndRestart(ctx, root) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(serveLifecycleTestTimeout):
			assert.Fail(t, "serve did not stop")
		}
	})
	runtime, ready, err := waitForDaemonRuntime(ctx, home, 45*time.Second, daemonRuntimeReady, done)
	require.NoError(t, err)
	require.True(t, ready)
	address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
	var responseBody string
	request := func() int {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, reqErr := http.DefaultClient.Do(req)
		require.NoError(t, reqErr)
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, response.Body.Close())
		require.NoError(t, readErr)
		responseBody = string(body)
		return response.StatusCode
	}
	if invalid != "" {
		var changed, message string
		switch invalid {
		case "backend":
			if pgvector.Available() {
				t.Skip("PostgreSQL vector support is available")
			}
			changed = strings.Replace(content, "[server]", "database_url = 'postgres://user:pass@localhost/example'\n[server]", 1)
			changed = strings.Replace(changed, "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768", 1)
			message = "without vector support"
		case "schedule":
			changed = strings.Replace(content, "[people.sweep]\nenabled = false", `[people.sweep]
enabled = true
schedule = "0 2 * * ,"
provider = "example"
[people.sweep.providers.example]
protocol = "openai_chat"
endpoint = "https://provider.example.test/v1"
model = "example"
auth = "bearer"
credential = "env"
credential_env = "TEST_SWEEP_KEY"
output_mode = "prompt_json"
token_limit_parameter = "max_tokens"
request_timeout = "1m"
retention_posture = "provider-declared"
training_posture = "provider-declared"
allowed_sources = ["conversation_text"]
source_since = "2026-01-01"
allow_sensitive = true`, 1)
			message = "cron"
		case "suppression", "enrichment schedule", "enrichment target":
			key := "a-long-enough-synthetic-suppression-key"
			if invalid == "suppression" {
				key = "short"
			}
			t.Setenv("TEST_RESTART_SUPPRESSION_KEY", key)
			changed = content + `
[people.enrichment]
enabled = true
suppression_key_env = "TEST_RESTART_SUPPRESSION_KEY"
[[people.enrichment.providers]]
name = "example"
kind = "exa"
enabled = true
api_key_env = "TEST_PROVIDER_KEY"
mode = "people"
allowed_identifiers = ["name", "current_company"]
target_keys = ["example"]
retention_posture = "provider-declared"
training_posture = "provider-declared"
refresh_interval = "720h"
max_requests_per_run = 5
max_requests_per_day = 20
`
			message = "suppression key"
			if invalid == "enrichment schedule" {
				changed = strings.Replace(changed, "[people.enrichment]\n", "[people.enrichment]\nschedule = '0 2 * * ,'\n", 1)
				message = "cron"
			} else if invalid == "enrichment target" {
				changed = strings.Replace(changed, `target_keys = ["example"]`, `target_keys = ["attribute:missing"]`, 1)
				message = "attribute:missing"
			}
		}
		require.NoError(t, os.WriteFile(configPath, []byte(changed), 0o600))
		require.Equal(t, http.StatusBadRequest, request(), responseBody)
		assert.Contains(t, responseBody, message)
		assert.Empty(t, replaced)
	}
	if !fixed && invalid == "" {
		for _, changed := range []struct{ content, setting string }{
			{strings.Replace(content, "bind_addr = '127.0.0.1'", "bind_addr = '127.0.0.2'", 1), "server.bind_addr"},
			{strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", freeTCPPort(t)), 1), "server.api_port"},
		} {
			require.NoError(t, os.WriteFile(configPath, []byte(changed.content), 0o600))
			assert.Equal(t, http.StatusBadRequest, request())
			assert.Contains(t, responseBody, changed.setting)
			assert.Contains(t, responseBody, "still running")
			assert.Empty(t, replaced)
			health, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/health", nil)
			require.NoError(t, reqErr)
			response, reqErr := http.DefaultClient.Do(health)
			require.NoError(t, reqErr)
			assert.Equal(t, http.StatusOK, response.StatusCode)
			require.NoError(t, response.Body.Close())
		}
		for _, invalid := range []string{"[server\n", content + "\n[log]\nlevel = 'invalid'\n", strings.Replace(content, "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768\n[vector.embed.schedule]\ncron = '0 2 * * ,'", 1), strings.Replace(content, "[analytics]", "[[server.remote_clients]]\nclient_id = 'reader'\napi_key_file = 'missing.key'\n[analytics]", 1)} {
			require.NoError(t, os.WriteFile(configPath, []byte(invalid), 0o600))
			require.Equal(t, http.StatusBadRequest, request())
			assert.Empty(t, replaced)
			health, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/health", nil)
			require.NoError(t, reqErr)
			response, reqErr := http.DefaultClient.Do(health)
			require.NoError(t, reqErr)
			assert.Equal(t, http.StatusOK, response.StatusCode)
			require.NoError(t, response.Body.Close())
		}
	}
	if fixed {
		content = strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", runtime.Port), 1)
	}
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	require.Equal(t, http.StatusAccepted, request())
	select {
	case got := <-replaced:
		assert.Equal(t, os.Environ(), got)
		assert.Nil(t, findAnyDaemonRuntimeContext(t.Context(), home))
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "replacement was not invoked")
	}
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "restart did not finish")
	}
}
