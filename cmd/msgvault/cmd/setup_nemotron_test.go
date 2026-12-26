//go:build sqlite_vec

package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kenn-io/kennembed/embedserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func nemotronArgs(server string) []string {
	return []string{"providers", "--embedding-model", embedlocal.Nemotron35Embed8BModel, "--embedding-server", server, "--yes"}
}

func putTextCredential(t *testing.T, cfg *config.Config, endpoint string) {
	t.Helper()
	dir := cfg.TokensDir()
	snapshot, err := providercredentials.Read(dir)
	require.NoError(t, err)
	_, err = providercredentials.Put(dir, snapshot.ETag, providercredentials.VectorEmbeddingsID, endpoint, "synthetic-key")
	require.NoError(t, err)
}

func (f *localActivationFixture) editSettings(t *testing.T, edit config.TableEdit) {
	t.Helper()
	file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	file, err = config.EditConfigTables(f.cfg.ConfigFilePath(), file.ETag, []config.TableEdit{edit})
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(file)
	require.NoError(t, err)
	f.state.cfg = f.cfg
}

func TestNemotronSetup(t *testing.T) {
	shared := strings.Replace(serverSetupOllamaText, "http://127.0.0.1:11434", "https://shared.example", 1)
	for _, tc := range []struct {
		name, server, endpoint, content, keyEnv string
		stored                                  bool
	}{
		{name: "loopback", server: "http://127.0.0.1:4600", endpoint: "http://127.0.0.1:4600/v1"},
		{name: "shared stored key", server: "https://server.example/v1/", endpoint: "https://server.example/v1", stored: true},
		{name: "same origin environment key", server: "https://shared.example", endpoint: "https://shared.example/v1",
			content: shared + "api_key_env = \"TEST_EMBED_KEY\"\n", keyEnv: "TEST_EMBED_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, setupProvidersMinimalConfig+tc.content+serverSetupVoyagePhotos)
			visual := f.load(t).Vector.Multimodal
			if tc.stored {
				putTextCredential(t, f.load(t), tc.server)
			}
			if tc.keyEnv != "" {
				f.env[tc.keyEnv] = "synthetic"
			}
			deps := f.deps(t)
			steps := &serverSetupSteps{}
			steps.install(&deps)
			output, err := runServerSetup(t, deps, nil, nemotronArgs(tc.server)...)
			require.NoError(t, err)
			assert.Contains(t, output, "16 KiB")
			assert.NotContains(t, output, "unavailable until")
			saved := f.load(t)
			assert.True(t, saved.Vector.Enabled)
			assert.Equal(t, visual, saved.Vector.Multimodal)
			e := saved.Vector.Embeddings
			assert.Equal(t, tc.endpoint, e.Endpoint)
			assert.Equal(t, tc.keyEnv, e.APIKeyEnv)
			if tc.stored {
				keys, err := providercredentials.Read(saved.TokensDir())
				require.NoError(t, err)
				key, _, err := keys.Resolve(providercredentials.VectorEmbeddingsID, e.Endpoint, "", nil)
				require.NoError(t, err)
				assert.Equal(t, "synthetic-key", key)
			}
			assert.Equal(t, embedlocal.Nemotron35Embed8BModel, e.Model)
			assert.Equal(t, 4096, e.Dimension)
			assert.Equal(t, 2048, e.MaxInputChars)
			assert.Equal(t, 8, e.BatchSize)
			assert.Equal(t, "passage: ", e.DocumentPrefix)
			assert.Equal(t, "query: ", e.QueryPrefix)
			assert.Equal(t, vector.APIFormatKit, e.APIFormat)
			assert.False(t, e.LocalOnly)
			assert.Equal(t, []string{"restart", "text"}, steps.calls)
		})
	}
}

func TestNemotronSetupSharedServer(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		dimensions  int
		wantErr     string
	}{
		{"removed shared choice", embedlocal.Nemotron35Embed8BModel, 4096, ""},
		{"requires persisted provider", "shared-model", 768, "persist the active shared provider in [vector.embeddings]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			f.start(t)
			named := embedlocal.Server{URL: f.endpoint.URL, Model: tc.model, Dimensions: tc.dimensions}
			f.controller.serverFor = func(string) (embedlocal.Server, bool, error) { return named, true, nil }
			require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			setup := &setupProvidersFixture{dir: f.cfg.HomeDir, path: f.cfg.ConfigFilePath(), store: f.store}
			if tc.wantErr == "" {
				f.handle.CloseFeatures(f.state.logger)
				f.cfg = setup.load(t)
				f.state.cfg = f.cfg
				f.controller.choice = func() (bool, error) { return false, nil }
				f.controller.serverFor = func(string) (embedlocal.Server, bool, error) { return embedlocal.Server{}, false, nil }
				f.start(t)
				require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
				require.Nil(t, f.handle.vf)
			}
			deps := setup.deps(t)
			steps := &serverSetupSteps{}
			steps.install(&deps)
			output, err := runServerSetup(t, deps, nil, nemotronArgs(named.URL)...)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.NotContains(t, output, "Nemotron message search is already active")
			saved := setup.load(t).Vector
			assert.True(t, saved.Enabled)
			assert.Equal(t, kitServerBase(named.URL), saved.Embeddings.Endpoint)
			assert.Equal(t, []string{"restart", "text"}, steps.calls)
		})
	}
}

func TestNemotronSetupPreflight(t *testing.T) {
	for _, tc := range []struct{ name, content, server, stored, want string }{
		{"postgres", setupProvidersMinimalConfig + "database_url = \"postgres://localhost/setup_test\"", "http://localhost:4600", "", "HNSW"},
		{"occupied slot", serverSetupOllamaText, "https://server.example", "https://server.example", "current provider"},
		{"keyed to loopback", serverSetupOllamaText, "http://localhost:4600", "http://127.0.0.1:11434", "origin"},
		{"environment to loopback", serverSetupOllamaText + "api_key_env = \"TEST_EMBED_KEY\"\n", "http://localhost:4600", "", "cannot reuse api_key_env"},
		{"built-in with stored key", strings.Replace(serverSetupOllamaText, `endpoint = "http://127.0.0.1:11434/v1"`, "local_only = true", 1), "https://server.example", "https://server.example", "stored embedding key"},
		{"empty old key", serverSetupOllamaText + "api_key_env = \"MISSING_TEST_KEY\"\n", "http://localhost:4600", "", "current provider"},
		{"missing account", setupProvidersMinimalConfig + "[vector.embed.scope]\naccounts = [\"missing@example.test\"]\n", "http://localhost:4600", "", "[vector.embed.scope] accounts"},
		{"anonymous provider", strings.Replace(serverSetupOllamaText, "http://127.0.0.1:11434", "https://anonymous.example", 1), "https://shared.example", "", ""},
		{"active people", serverSetupOllamaText + "[vector.people]\nenabled=true\nretention_posture=\"zero_data_retention\"\ntraining_posture=\"no_training\"\n", "http://localhost:4600", "", "active people search consent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, tc.content)
			cfg := f.load(t)
			f.env["TEST_EMBED_KEY"] = "synthetic"
			if tc.stored != "" {
				putTextCredential(t, cfg, tc.stored)
			}
			keys, err := providercredentials.Read(cfg.TokensDir())
			require.NoError(t, err)
			if len(cfg.Vector.Embed.Scope.Accounts) != 0 {
				// The estimate reopens the archive at the configured path.
				f.store = testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			}
			if cfg.Vector.People.Enabled {
				profile, err := cfg.Vector.SemanticPersonEmbeddingProfile()
				require.NoError(t, err)
				_, err = f.store.EnsurePersonSemanticEmbeddingProfile(t.Context(), profile)
				require.NoError(t, err)
				_, _, err = f.store.GrantPersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint, "test")
				require.NoError(t, err)
			}
			deps := f.deps(t)
			before, err := deps.readConfigFile()
			require.NoError(t, err)
			args := nemotronArgs(tc.server)
			if tc.want == "" {
				args = append(args, "--dry-run")
			}
			output, err := runServerSetup(t, deps, nil, args...)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Contains(t, output, "Existing search stays available until activation")
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			after, err := deps.readConfigFile()
			require.NoError(t, err)
			assert.Equal(t, before, after)
			savedKeys, err := providercredentials.Read(cfg.TokensDir())
			require.NoError(t, err)
			assert.Equal(t, keys.ETag, savedKeys.ETag)
		})
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"providers", "--embedding-model", embedlocal.Nemotron35Embed8BModel}, "requires --embedding-server"},
		{serverSetupArgs(embedlocal.Nemotron35Embed8BModel, 384), "requires --embedding-dimensions 4096"},
	} {
		f := newSetupProvidersFixture(t, "")
		_, err := runServerSetup(t, f.deps(t), nil, tc.args...)
		require.ErrorContains(t, err, tc.want)
	}
	f := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"database_url = \"postgres://localhost/setup_test\"\n"+serverSetupOllamaText)
	_, err := runServerSetup(t, f.deps(t), nil, serverSetupArgs("custom-wide", 4096, "--dry-run")...)
	require.NoError(t, err)
}

func TestNemotronSettingsRetryResumesFrozenIndex(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	add := func(account, id string) {
		_, _, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, account, id, id, "synthetic "+id)
		require.NoError(t, err)
	}
	for i := range 8 {
		add("archive@example.test", strconv.Itoa(i))
	}
	add("other@example.test", "excluded")
	f.editSettings(t, config.TableEdit{Path: []string{"vector", "embed", "scope"}, Values: map[string]any{"accounts": []string{"archive@example.test"}}})
	// The outage below lasts until the test ends it, so one attempt is enough.
	f.editSettings(t, config.TableEdit{Path: []string{"vector", "embeddings"}, Values: map[string]any{"max_retries": 1}})
	f.start(t)
	old := f.handle.vf
	backend := &testutil.KitBackend{}
	good := embedserver.Handler(backend, []string{embedlocal.Nemotron35Embed8BModel})
	var ready atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count, _ := backend.Counts(); count >= 8 && !ready.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		good.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	out := requestNemotron(t, f, server.URL)
	assert.Contains(t, out, "9 messages in scope")
	assert.Contains(t, out, "keyword-only until activation")
	start := func() error { return f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}) }
	require.Error(t, start())
	assert.Same(t, old, f.handle.vf)
	building, err := old.Backend.BuildingGeneration(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, building)
	require.Equal(t, int64(8), building.MessageCount)
	f.requireStagedStatus(t)
	add("archive@example.test", "new")
	previousCalls := f.inputs.Load()
	require.NoError(t, newSchedulerEmbedJob(old, f.store, f.state.logger).Run(f.ctx))
	assert.Equal(t, previousCalls, f.inputs.Load())
	hits, _, err := old.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 1})
	require.NoError(t, err)
	assert.Len(t, hits, 1)
	ready.Store(true)
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, building.ID, active.ID)
	_, inputs := backend.Snapshot()
	require.Len(t, inputs, 10)
	for _, input := range inputs {
		assert.NotContains(t, input.Text, "excluded")
	}
	setup := &setupProvidersFixture{dir: f.cfg.HomeDir, path: f.cfg.ConfigFilePath(), store: f.store}
	out, err = runServerSetup(t, setup.deps(t), nil, nemotronArgs(server.URL)...)
	require.NoError(t, err)
	assert.Contains(t, out, "already active")
	assert.Zero(t, f.installs)
}

func (f *localActivationFixture) requireStagedStatus(t *testing.T) {
	t.Helper()
	req := httptest.NewRequestWithContext(f.ctx, http.MethodGet, "/api/v1/embeddings/status", nil)
	req.Header.Set("Authorization", "Bearer owner")
	req.RemoteAddr = "127.0.0.1:1234"
	response := httptest.NewRecorder()
	f.server.Router().ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var status vector.EmbeddingStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	assert.Equal(t, "building", status.Generation.State)
	require.NotNil(t, status.ActiveGeneration)
	assert.NotEqual(t, status.ActiveGeneration.ID, status.Generation.ID)
	var output strings.Builder
	require.NoError(t, writeEmbeddingStatus(&output, status, false))
	assert.Contains(t, output.String(), "keyword-only until activation")
}

func requestNemotron(t *testing.T, f *localActivationFixture, server string) string {
	t.Helper()
	setup := &setupProvidersFixture{dir: f.cfg.HomeDir, path: f.cfg.ConfigFilePath(), store: f.store}
	deps := setup.deps(t)
	steps := &serverSetupSteps{}
	steps.install(&deps)
	out, err := runServerSetup(t, deps, nil, nemotronArgs(server)...)
	require.NoError(t, err)
	require.Equal(t, []string{"restart"}, steps.calls)
	return out
}

// Keep the artifact and synthetic vectors fixed so the two builds compare
// coverage of the tail, independent of model ranking quality.
func TestNemotronSQLiteTailCutover(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	cases := []struct {
		name, body, tail string
		id               int64
	}{
		{name: "thread", body: strings.Repeat("Earlier reply about apples and pears.\n\n", 70), tail: "tangerine-orbit"},
		{name: "CJK", body: strings.Repeat("春天的果園有許多蘋果。", 4000), tail: "水晶月台"},
	}
	for i, tc := range cases {
		_, id, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, "archive@example.test", tc.name, tc.name, tc.body+tc.tail)
		require.NoError(t, err)
		cases[i].id = id
	}
	backend := &testutil.KitBackend{}
	backend.VectorForInput = func(input embedclient.Input, dim int) []float32 {
		values := make([]float32, dim)
		// Model a finite input budget. Only evidence in the first 2048
		// source runes contributes, with queries using the same coordinates.
		runes := []rune(strings.TrimPrefix(input.Text, "passage: "))
		for i, tc := range cases {
			if strings.Contains(string(runes[:min(2048, len(runes))]), tc.tail) {
				values[dim-1-i] = 1
				return values
			}
		}
		// A competing message is a closer match than an invisible tail.
		if strings.Contains(input.Text, "orchard") {
			values[dim-1], values[dim-2] = 0.5, 0.5
		} else {
			values[0] = 1
		}
		return values
	}
	serve := embedserver.Handler(backend, []string{embedlocal.Nemotron35Embed8BModel})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-key", r.Header.Get("Authorization"))
		serve.ServeHTTP(w, r)
	}))
	t.Cleanup(target.Close)
	recipe := nemotronRecipe(f.cfg.Vector.Embeddings, target.URL)
	recipe.MaxInputChars = 32768
	f.editSettings(t, serverRecipeEdit(recipe))
	putTextCredential(t, f.cfg, target.URL)
	f.start(t)
	baseline, _ := backend.Counts()
	search := func(window int) {
		t.Helper()
		for _, tc := range cases {
			hits, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: tc.tail, Limit: 1})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			found := hits[0].MessageID == tc.id
			assert.Equal(t, window == 2048, found, "%s tail at %d runes", tc.name, window)
		}
	}
	out := requestNemotron(t, f, target.URL)
	assert.Contains(t, out, "3 messages")
	assert.Contains(t, out, "current 4 chunks")
	assert.Contains(t, out, "1.33 chunks per indexed message")
	previous := f.cfg.Vector.GenerationFingerprint()
	var candidate string
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		v, ok := api.PublishedVectorConfig(ctx)
		require.True(t, ok)
		candidate = v.GenerationFingerprint()
		assert.NotEqual(t, previous, candidate)
		before := api.BeforeActivation(ctx)
		return f.runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
			saved, err := restartVectorFingerprint(f.store, f.state)(ctx)
			require.NoError(t, err)
			assert.Equal(t, previous, saved)
			search(32768)
			return before(ctx)
		}), req, emit)
	})
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.NotEmpty(t, candidate)
	restart, err := restartVectorFingerprint(f.store, f.state)(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, candidate, restart)
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, candidate, active.Fingerprint)
	assert.Equal(t, 4096, active.Dimension)
	_, inputs := backend.Snapshot()
	// Check the complete short document among the new generation's chunks.
	orchard := embedclient.Input{Role: embedconfig.RoleDocument, Text: "passage: Subject: Orchard\n\nThe orchard has apples."}
	assert.Contains(t, inputs[baseline:], orchard)
	search(2048)
	_, after := backend.Snapshot()
	assert.Equal(t, []embedclient.Input{
		{Role: embedconfig.RoleQuery, Text: "query: tangerine-orbit"},
		{Role: embedconfig.RoleQuery, Text: "query: 水晶月台"},
	}, after[len(inputs):])
}

func TestNemotronRollback(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	f.editSettings(t, config.TableEdit{Path: []string{"vector", "embeddings"}, Values: map[string]any{"batch_size": 17, "api_key_env": "SYNTHETIC_OLD_KEY"}})
	putTextCredential(t, f.cfg, f.endpoint.URL)
	f.start(t)
	requestNemotron(t, f, f.endpoint.URL)
	failure := errors.New("activation failed")
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
		require.NoError(t, api.BeforeActivation(ctx)(ctx))
		snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		digest, pendingMarker, err := graniteMigrationDigest(snapshot)
		require.NoError(t, err)
		require.True(t, graniteMigrationPending(digest, pendingMarker))
		return failure
	})
	require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), failure)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	restored, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	assert.Equal(t, f.cfg.Vector.Embeddings, restored.Vector.Embeddings)
	digest, marker, err := graniteMigrationDigest(snapshot)
	require.NoError(t, err)
	assert.Equal(t, "requested", marker["state"])
	assert.Equal(t, digest, marker["settings"])
	keys, err := providercredentials.Read(f.cfg.TokensDir())
	require.NoError(t, err)
	assert.True(t, keys.Stored(providercredentials.VectorEmbeddingsID))
}

func TestNemotronRequestRechecksConsentAndMarker(t *testing.T) {
	f := stockNomicFixture(t)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	snapshot, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{
		Path: []string{"vector", "people"}, Values: map[string]any{"retention_posture": "zero_data_retention", "training_posture": "no_training"},
	}})
	require.NoError(t, err)
	cfg, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	requestNemotron(t, f, "http://localhost:4600")
	profile, err := cfg.Vector.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	_, err = f.store.EnsurePersonSemanticEmbeddingProfile(f.ctx, profile)
	require.NoError(t, err)
	_, _, err = f.store.GrantPersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), errNemotronPeopleConsent)
	_, err = f.store.RevokePersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
		current, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		requestNemotron(t, f, "http://localhost:4601")
		require.ErrorIs(t, clearGraniteMigration(f.cfg.ConfigFilePath(), current), config.ErrConfigConflict)
		return api.BeforeActivation(ctx)(ctx)
	})
	require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), config.ErrConfigConflict)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, marker, err := graniteMigrationDigest(snapshot)
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:4601/v1", marker["server"])
	assert.Equal(t, "requested", marker["state"])
	assert.Equal(t, int64(2), marker["version"])
}

func TestNemotronDocbankFileHit(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	var report *docbankmedia.SearchReport
	docbank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/search", r.URL.Path)
		var request docbankmedia.SearchRequest
		assert.NoError(t, json.UnmarshalRead(r.Body, &request))
		assert.Equal(t, "file-search", request.Profile)
		if assert.NotNil(t, request.Scope) && assert.NotNil(t, request.Scope.Filters) {
			assert.Equal(t, "/archive", request.Scope.Filters.UnderPath)
		}
		assert.NoError(t, json.MarshalWrite(w, report))
	}))
	t.Cleanup(docbank.Close)
	f.editSettings(t, config.TableEdit{
		Path: []string{"integrations", "docbank"}, Values: map[string]any{
			"enabled": true, "attachment_upload_consent": true, "attachment_folder": "/archive",
			"url": docbank.URL, "document_profile": "extract-index", "attachment_search_profile": "file-search",
		},
	})
	before := f.cfg.Integrations.Docbank
	destination, err := docbankAttachmentDestination(f.ctx, f.store, before)
	require.NoError(t, err)
	_, id, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, "archive@example.test", "report", "report", "Synthetic")
	require.NoError(t, err)
	report = storetest.MirroredPDF(t, f.store, destination, id)
	report.RequestedMode, report.ActualMode = "semantic", "semantic"
	report.Coverage = docbankmedia.SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}
	report.Results[0].Evidence = []docbankmedia.SearchEvidence{{Kind: "embedding"}}
	report.Results[0].Excerpt = ""
	require.NoError(t, f.store.SaveDocbankAttachmentProcessingFingerprint(f.ctx, destination, before.DocumentProfile, "document-fingerprint"))

	target := httptest.NewServer(embedserver.Handler(&testutil.KitBackend{}, []string{embedlocal.Nemotron35Embed8BModel}))
	t.Cleanup(target.Close)
	f.start(t)
	requestNemotron(t, f, target.URL)
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	saved, err := f.cfg.ReloadConfigFile(file)
	require.NoError(t, err)
	assert.Equal(t, embedlocal.Nemotron35Embed8BModel, saved.Vector.Embeddings.Model)
	cfg := saved.Integrations.Docbank
	require.Equal(t, before, cfg)
	client, err := docbankmedia.NewClient(cfg.URL, func() (string, error) { return "synthetic-key", nil })
	require.NoError(t, err)
	reader, err := newDocbankAttachmentReader(f.ctx, f.store, cfg, client)
	require.NoError(t, err)
	require.NotNil(t, reader)
	hits, err := reader.SearchAttachments(f.ctx, nil, "quartz", "semantic", 1, nil, func() (*personscope.Scope, error) {
		return nil, nil //nolint:nilnil // No person filter searches the visible archive.
	})
	require.NoError(t, err)
	require.Len(t, hits.Results, 1)
	assert.Equal(t, id, hits.Results[0].MessageID)
	assert.Equal(t, "report.pdf", hits.Results[0].Filename)
}

func TestNemotronRecoveryPreservesRotatedKey(t *testing.T) {
	for _, phase := range []string{"disabled", "before activation", "retry fails", "missing built-in", "after activation"} {
		t.Run(phase, func(t *testing.T) {
			f := newLocalActivationFixture(t, "previous")
			f.editSettings(t, config.TableEdit{Path: []string{"vector", "embed", "schedule"}, Values: map[string]any{"cron": setupEmbedCron}})
			if phase == "missing built-in" {
				f.editSettings(t, config.TableEdit{Path: []string{"vector", "embeddings"}, Values: map[string]any{
					"model": setupNomicTextModel, "local_only": true, "endpoint": "",
				}})
			} else {
				putTextCredential(t, f.cfg, f.endpoint.URL)
			}
			f.start(t)
			requestNemotron(t, f, f.endpoint.URL)
			dir := f.cfg.TokensDir()
			start := func() error { return f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}) }
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				before := api.BeforeActivation(ctx)
				err := f.runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
					keys, err := providercredentials.Read(dir)
					require.NoError(t, err)
					_, err = providercredentials.Put(dir, keys.ETag, providercredentials.VectorEmbeddingsID, f.endpoint.URL, "replacement")
					require.NoError(t, err)
					require.NoError(t, before(ctx))
					if phase != "after activation" {
						panic("interrupted")
					}
					return nil
				}), req, emit)
				require.NoError(t, err)
				panic("interrupted")
			})
			require.PanicsWithValue(t, "interrupted", func() { _ = start() })
			<-f.scheduler.Stop().Done()
			require.NoError(t, f.server.Shutdown(f.ctx))
			f.handle.CloseFeatures(f.state.logger)
			file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			if phase == "disabled" {
				file, err = config.EditConfigTables(f.cfg.ConfigFilePath(), file.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
				require.NoError(t, err)
			}
			f.cfg, err = f.cfg.ReloadConfigFile(file)
			require.NoError(t, err)
			f.initDaemon(t)
			f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
			f.controller.handle = f.handle
			require.True(t, f.handle.WaitContext(f.ctx))
			assert.False(t, f.scheduler.IsJobScheduled(jobctx.ScheduledEmbeddingLabel))
			if phase == "missing built-in" {
				endpoint := localEmbeddingEndpoint
				localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
				f.runner.buildErr = errors.New("server unavailable")
				require.Error(t, start())
				published, ok := api.PublishedVectorConfig(f.server.WithPublishedVectorConfig(f.ctx))
				require.True(t, ok)
				assert.Equal(t, setupNomicTextModel, published.Embeddings.Model)
				assert.Empty(t, published.Embeddings.Endpoint)
				require.True(t, f.controller.repairNeeded(f.ctx))
				localEmbeddingEndpoint = endpoint
				require.Error(t, start())
				assert.Equal(t, f.endpoint.URL+"/v1", f.handle.vf.Cfg.Embeddings.Endpoint)
				return
			}
			if phase == "retry fails" {
				f.runner.buildErr = errors.New("server unavailable")
				require.ErrorIs(t, start(), f.runner.buildErr)
				saved, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				restored, err := f.cfg.ReloadConfigFile(saved)
				require.NoError(t, err)
				assert.Equal(t, "previous", restored.Vector.Embeddings.Model)
				published, ok := api.PublishedVectorConfig(f.server.WithPublishedVectorConfig(f.ctx))
				require.True(t, ok)
				assert.Equal(t, restored.Vector.GenerationFingerprint(), published.GenerationFingerprint())
				assert.True(t, f.scheduler.IsJobScheduled(jobctx.ScheduledEmbeddingLabel))
				hits, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 1})
				require.NoError(t, err)
				assert.Len(t, hits, 1)
				f.runner.buildErr = nil
				require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			} else {
				require.NoError(t, start())
			}
			keys, err := providercredentials.Read(dir)
			require.NoError(t, err)
			value, _, err := keys.Resolve(providercredentials.VectorEmbeddingsID, f.endpoint.URL, "", nil)
			require.NoError(t, err)
			assert.Equal(t, "replacement", value)
			file, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			_, marker, err := graniteMigrationDigest(file)
			require.NoError(t, err)
			assert.Empty(t, marker)
			if phase == "disabled" {
				assert.Nil(t, f.handle.vf)
				saved, err := f.cfg.ReloadConfigFile(file)
				require.NoError(t, err)
				assert.False(t, saved.Vector.Enabled)
			} else {
				assert.Equal(t, embedlocal.Nemotron35Embed8BModel, f.handle.vf.Cfg.Embeddings.Model)
			}
		})
	}
}

func TestNemotronArchiveBinding(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	f.start(t)
	requestNemotron(t, f, f.endpoint.URL)
	// A replacement archive can have the same path and account settings.
	f.controller.store = testutil.NewSQLiteTestStore(t)
	require.ErrorContains(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), "different archive or scope")
	assert.Zero(t, f.kitInputs.Load())
}

func TestNemotronRechecksScopeUnderGate(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	_, _, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, "other@example.test", "other", "Other", "Other account.")
	require.NoError(t, err)
	f.editSettings(t, config.TableEdit{Path: []string{"vector", "embed", "scope"}, Values: map[string]any{"accounts": []string{"archive@example.test"}}})
	f.start(t)
	requestNemotron(t, f, f.endpoint.URL)
	f.runner.beforeBuild = func() {
		source, err := f.store.GetOrCreateSourceContext(f.ctx, "gcal", "archive@example.test/calendar")
		require.NoError(t, err)
		require.NoError(t, f.store.UpdateSourceSyncConfig(f.ctx, source.ID, `{"account_email":"archive@example.test","calendar_id":"calendar"}`))
	}
	require.ErrorContains(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), "embedding scope changed")
	assert.Zero(t, f.kitInputs.Load())
	building, err := f.handle.vf.Backend.BuildingGeneration(f.ctx)
	require.NoError(t, err)
	assert.Nil(t, building)
}

func TestNemotronSetupMissingArchiveWithEnabledVector(t *testing.T) {
	content := serverSetupOllamaText + `[vector.people]
enabled = true
retention_posture = "provider-declared"
training_posture = "provider-declared"
`
	f := newSetupProvidersFixture(t, content)
	archive, err := f.load(t).DatabasePath()
	require.NoError(t, err)
	_, err = os.Stat(archive)
	require.ErrorIs(t, err, os.ErrNotExist)

	deps := f.deps(t)
	deps.consentState = readSetupConsentState
	steps := &serverSetupSteps{}
	steps.install(&deps)

	_, err = runServerSetup(t, deps, nil, nemotronArgs("http://127.0.0.1:4600")...)
	require.NoError(t, err)
	saved := f.load(t)
	assert.True(t, saved.Vector.Enabled)
	assert.Equal(t, embedlocal.Nemotron35Embed8BModel, saved.Vector.Embeddings.Model)
	assert.Equal(t, 4096, saved.Vector.Embeddings.Dimension)
	assert.Equal(t, []string{"restart", "text"}, steps.calls)
}

func TestNemotronActivationConfigEditScope(t *testing.T) {
	t.Run("unrelated edit succeeds", func(t *testing.T) {
		f := newLocalActivationFixture(t, "previous")
		f.start(t)
		requestNemotron(t, f, f.endpoint.URL)
		f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
			before := api.BeforeActivation(ctx)
			return f.runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
				file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), file.ETag, []config.TableEdit{{
					Path: []string{"web"}, Values: map[string]any{"theme": "dark"},
				}})
				require.NoError(t, err)
				return before(ctx)
			}), req, emit)
		})
		require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
		file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		saved, err := f.cfg.ReloadConfigFile(file)
		require.NoError(t, err)
		assert.Equal(t, embedlocal.Nemotron35Embed8BModel, saved.Vector.Embeddings.Model)
		assert.Equal(t, "dark", saved.Web.Theme)
		_, marker, err := graniteMigrationDigest(file)
		require.NoError(t, err)
		assert.Empty(t, marker)
	})

	for _, tc := range []struct {
		name string
		edit config.TableEdit
	}{
		{name: "people policy edit conflicts", edit: config.TableEdit{Path: []string{"vector", "people"}, Values: map[string]any{"retention_posture": "zero_data_retention"}}},
		{name: "data dir edit conflicts", edit: config.TableEdit{Path: []string{"data"}, Values: map[string]any{"data_dir": filepath.Join(t.TempDir(), "other-archive")}}},
		{name: "vector db_path edit conflicts", edit: config.TableEdit{Path: []string{"vector"}, Values: map[string]any{"db_path": filepath.Join(t.TempDir(), "other-vectors.db")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "previous")
			f.start(t)
			requestNemotron(t, f, f.endpoint.URL)
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
				file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), file.ETag, []config.TableEdit{tc.edit})
				require.NoError(t, err)
				return api.BeforeActivation(ctx)(ctx)
			})
			require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), config.ErrConfigConflict)
			file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			saved, err := f.cfg.ReloadConfigFile(file)
			require.NoError(t, err)
			assert.Equal(t, "previous", saved.Vector.Embeddings.Model)
		})
	}
}

func TestNemotronDryRunPreservesCurrentLaneReport(t *testing.T) {
	content := serverSetupOllamaText + `[vector.people]
enabled = true
retention_posture = "provider-declared"
training_posture = "provider-declared"
`
	f := newSetupProvidersFixture(t, content)
	f.store = testutil.NewSQLiteTestStoreAt(t, f.load(t).DatabaseDSN())
	deps := f.deps(t)
	steps := &serverSetupSteps{}
	steps.install(&deps)

	laneByID := func(t *testing.T, lanes []laneStatus, id string) laneStatus {
		t.Helper()
		for _, lane := range lanes {
			if lane.Lane == id {
				return lane
			}
		}
		require.Failf(t, "lane not found", "lane %q not found", id)
		return laneStatus{}
	}

	dryOut, err := runServerSetup(t, deps, nil, append(nemotronArgs("http://127.0.0.1:4600"), "--dry-run", "--json")...)
	require.NoError(t, err)
	var dry setupProvidersOutput
	require.NoError(t, json.Unmarshal([]byte(dryOut), &dry))
	assert.True(t, dry.DryRun)
	assert.False(t, dry.Applied)
	assert.NotEqual(t, []string{"msgvault embeddings status"}, laneByID(t, dry.Report.Lanes, laneTextSearch).Next)
	assert.NotContains(t, laneByID(t, dry.Report.Lanes, lanePersonSearch).Reason, "Review people search consent after the new message index is active.")

	applyOut, err := runServerSetup(t, deps, nil, append(nemotronArgs("http://127.0.0.1:4600"), "--json")...)
	require.NoError(t, err)
	var applied setupProvidersOutput
	require.NoError(t, json.Unmarshal([]byte(applyOut), &applied))
	assert.False(t, applied.DryRun)
	assert.True(t, applied.Applied)
	assert.Equal(t, []string{"msgvault embeddings status"}, laneByID(t, applied.Report.Lanes, laneTextSearch).Next)
	assert.Equal(t, "Review people search consent after the new message index is active.", laneByID(t, applied.Report.Lanes, lanePersonSearch).Reason)
}
