//go:build sqlite_vec

package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/kennembed/embedserver"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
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

func TestNemotronSetup(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		f := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
		server := "https://server.example/v1/"
		if keyed {
			info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
			require.True(t, ok)
			recipe := builtinRecipeEdit(info.Name, info.Dimensions, info.DocumentPrefix, info.QueryPrefix, info.MaxTokens-2)
			recipe.Values["local_only"] = true
			file, err := f.deps(t).readConfigFile()
			require.NoError(t, err)
			_, err = config.EditConfigTables(f.path, file.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": true}}, recipe})
			require.NoError(t, err)
			_, err = runCredentialsTestCommand(t, f.load(t), "synthetic-key", "set", providercredentials.VectorEmbeddingsID, "--stdin", "--endpoint", server)
			require.NoError(t, err)
		}
		deps := f.deps(t)
		steps := &serverSetupSteps{}
		steps.install(&deps)
		output, err := runServerSetup(t, deps, nil, nemotronArgs(server)...)
		require.NoError(t, err)
		assert.Contains(t, output, "16 KiB")
		assert.Contains(t, output, "discarding its progress")
		assert.NotContains(t, output, "unavailable until")
		assert.Equal(t, keyed, f.load(t).Vector.Enabled)
		assert.Equal(t, []string{"restart"}, steps.calls)
		snapshot, err := deps.readConfigFile()
		require.NoError(t, err)
		digest, marker, err := graniteMigrationDigest(snapshot)
		require.NoError(t, err)
		assert.Equal(t, int64(2), marker["version"])
		assert.Equal(t, "requested", marker["state"])
		assert.Equal(t, kitServerBase(server), marker["server"])
		assert.False(t, graniteMigrationPending(digest, marker))
		marker["version"] = int64(1)
		require.Error(t, validateMigrationMarker(marker))
		marker["version"] = int64(2)
		delete(marker, "previous_enabled")
		require.Error(t, validateMigrationMarker(marker))
	}
}

func TestNemotronNamedServer(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	server := &embedlocal.Server{URL: "https://server.example", Model: embedlocal.Nemotron35Embed8BModel, Dimensions: 4096}
	detection := setupDetection{server: server, backend: "sqlite-vec"}
	lane := planTextSearch(f.cfg, detection)
	require.Equal(t, planActionEnable, lane.Action)
	file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	next, err := config.PreviewConfigTableEdits(file, lane.edits)
	require.NoError(t, err)
	got, err := f.cfg.ReloadConfigFile(next)
	require.NoError(t, err)
	assert.Equal(t, nemotronRecipe(f.cfg.Vector.Embeddings, server.URL), got.Vector.Embeddings)
	server.Dimensions--
	assert.Equal(t, planActionSkip, planTextSearch(f.cfg, detection).Action)
}

func TestNemotronSetupRefusesBeforeWrite(t *testing.T) {
	for _, tc := range []struct{ name, content, server, stored, want string }{
		{"postgres", setupProvidersMinimalConfig + "database_url = \"postgres://localhost/setup_test\"", "http://localhost:4600", "", "HNSW"},
		{"occupied slot", serverSetupOllamaText, "https://server.example", "https://server.example", "free vector.embeddings slot"},
		{"unrelated key", "", "https://server.example", "https://old.example", "origin"},
		{"empty old key", serverSetupOllamaText + "api_key_env = \"MISSING_TEST_KEY\"\n", "http://localhost:4600", "", "current provider"},
		{"wrong old key", serverSetupOllamaText, "http://localhost:4600", "https://old.example", "current provider"},
		{"retained people", strings.Replace(serverSetupOllamaText, "enabled = true", "enabled = false", 1) + "[vector.people]\nretention_posture=\"zero_data_retention\"\ntraining_posture=\"no_training\"\n", "http://localhost:4600", "", "active people search consent"},
		{"active people", serverSetupOllamaText + "[vector.people]\nenabled=true\nretention_posture=\"zero_data_retention\"\ntraining_posture=\"no_training\"\n", "http://localhost:4600", "", "active people search consent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, tc.content)
			cfg := f.load(t)
			if tc.stored != "" {
				putTextCredential(t, cfg, tc.stored)
			}
			if strings.HasSuffix(tc.name, " people") {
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
			_, err = runServerSetup(t, deps, nil, nemotronArgs(tc.server)...)
			require.ErrorContains(t, err, tc.want)
			after, err := deps.readConfigFile()
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
	for _, args := range [][]string{
		{"providers", "--embedding-model", embedlocal.Nemotron35Embed8BModel},
		serverSetupArgs(embedlocal.Nemotron35Embed8BModel, 384),
		serverSetupArgs(embedlocal.Nemotron35Embed8BModel, 0),
	} {
		f := newSetupProvidersFixture(t, "")
		_, err := runServerSetup(t, f.deps(t), nil, args...)
		require.ErrorContains(t, err, "--embedding-")
	}
	f := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"database_url = \"postgres://localhost/setup_test\"\n"+serverSetupOllamaText)
	_, err := runServerSetup(t, f.deps(t), nil, serverSetupArgs("custom-wide", 4096, "--dry-run")...)
	require.NoError(t, err)
}

func TestNemotronRetryAndReselect(t *testing.T) {
	for _, source := range []string{"first use", "shared choice"} {
		t.Run(source, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			f.start(t)
			inherited := source == "shared choice"
			if inherited {
				f.controller.serverFor = func(string) (embedlocal.Server, bool, error) {
					return embedlocal.Server{URL: f.endpoint.URL, Model: "shared-model", Dimensions: 768}, true, nil
				}
				require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
				f.handle.CloseFeatures(f.state.logger)
				f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
				f.controller.handle = f.handle
			}
			var ready atomic.Bool
			good := embedserver.Handler(&testutil.KitBackend{}, []string{embedlocal.Nemotron35Embed8BModel})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !ready.Load() {
					assert.NoError(t, writeFakeEmbeddingResponse(w, 1, 4095))
					return
				}
				good.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			start := func() error { return f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}) }
			requestNemotron(t, f, server.URL)
			client := embed.NewClient(openAIEmbedConfig(vector.Config{Embeddings: nemotronRecipe(f.cfg.Vector.Embeddings, server.URL)}, ""))
			_, err := client.EmbedQuery(f.ctx, "short")
			require.ErrorIs(t, err, vector.ErrInvalidProviderVector)
			require.ErrorContains(t, err, "4095 dimensions, expected 4096")
			require.Error(t, start())
			if inherited {
				require.NotNil(t, f.handle.vf)
				hits, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 1})
				require.NoError(t, err)
				assert.Len(t, hits, 1)
				building, err := f.handle.vf.Backend.BuildingGeneration(f.ctx)
				require.NoError(t, err)
				assert.Nil(t, building)
			}
			ready.Store(true)
			requestNemotron(t, f, server.URL)
			require.NoError(t, start())
			require.NotNil(t, f.handle.vf)
			assert.Equal(t, server.URL+"/v1", f.handle.vf.Cfg.Embeddings.Endpoint)
			requestNemotron(t, f, f.endpoint.URL)
			requestNemotron(t, f, server.URL)
			require.NoError(t, start())
			setup := &setupProvidersFixture{dir: f.cfg.HomeDir, path: f.cfg.ConfigFilePath(), store: f.store}
			output, err := runServerSetup(t, setup.deps(t), nil, nemotronArgs(server.URL)...)
			require.NoError(t, err)
			assert.Contains(t, output, "already active")
			assert.Zero(t, f.installs)
		})
	}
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

type nemotronBackend struct {
	testutil.KitBackend

	t *testing.T
}

func (b *nemotronBackend) Encode(ctx context.Context, dim int, inputs []embedclient.Input) ([][]float32, error) {
	assert.Equal(b.t, 4096, dim)
	assert.LessOrEqual(b.t, len(inputs), 8)
	return b.KitBackend.Encode(ctx, dim, inputs)
}

// Keep the artifact and synthetic vectors fixed so the two builds compare
// coverage of the tail, independent of model ranking quality.
func TestNemotronSQLiteTailCutover(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	cases := []struct {
		name, body, tail string
		id               int64
	}{
		{name: "thread", body: strings.Repeat("Earlier reply about apples and pears.\n\n", 1100), tail: "tangerine-orbit"},
		{name: "CJK", body: strings.Repeat("春天的果園有許多蘋果。", 4000), tail: "水晶月台"},
	}
	for i, tc := range cases {
		_, id, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, "archive@example.test", tc.name, tc.name, tc.body+tc.tail)
		require.NoError(t, err)
		cases[i].id = id
	}
	backend := &nemotronBackend{t: t}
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
	old := httptest.NewServer(serve)
	t.Cleanup(old.Close)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		serve.ServeHTTP(w, r)
	}))
	t.Cleanup(target.Close)
	recipe := nemotronRecipe(f.cfg.Vector.Embeddings, old.URL)
	recipe.MaxInputChars = 32768
	recipe.APIKeyEnv = "SYNTHETIC_OLD_KEY"
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	snapshot, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{serverRecipeEdit(recipe)})
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	f.state.cfg = f.cfg
	putTextCredential(t, f.cfg, old.URL)
	f.start(t)
	search := func(window int) {
		t.Helper()
		policy := embed.EmbeddingChunkPolicy(window)
		assert.Equal(t, 64, policy.MaxSpans)
		if window == 2048 {
			assert.Equal(t, 68, policy.OverlapRunes)
		}
		for _, tc := range cases {
			spans, dropped := policy.Chunk(tc.body + tc.tail)
			require.False(t, dropped)
			hits, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: tc.tail, Limit: 1})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			found := hits[0].MessageID == tc.id
			t.Logf("%s window=%d chunks=%d bytes=%d hard-cut reach=%d tail retrieved=%t", tc.name, window, len(spans), len(spans)*4096*4, policy.MaxRunes+(policy.MaxSpans-1)*(policy.MaxRunes-policy.OverlapRunes), found)
			assert.Equal(t, window == 2048, found)
		}
	}
	out := requestNemotron(t, f, target.URL)
	assert.Contains(t, out, "3 messages")
	assert.Contains(t, out, "current 5 chunks")
	credentialStored := func() bool {
		s, err := providercredentials.Read(f.cfg.TokensDir())
		require.NoError(t, err)
		return s.Stored(providercredentials.VectorEmbeddingsID)
	}
	previous := f.cfg.Vector.GenerationFingerprint()
	var candidate string
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		v, ok := api.PublishedVectorConfig(ctx)
		require.True(t, ok)
		candidate = v.GenerationFingerprint()
		assert.NotEqual(t, previous, candidate)
		assert.Equal(t, target.URL+"/v1", v.Embeddings.Endpoint)
		before := api.BeforeActivation(ctx)
		return f.runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
			saved, err := restartVectorFingerprint(f.store, f.state)(ctx)
			require.NoError(t, err)
			assert.Equal(t, previous, saved)
			search(32768)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/embeddings/status", nil)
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
			require.NoError(t, before(ctx))
			assert.True(t, credentialStored())
			return nil
		}), req, emit)
	})
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Zero(t, f.installs)
	assert.False(t, credentialStored())
	require.NotEmpty(t, candidate)
	restart, err := restartVectorFingerprint(f.store, f.state)(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, candidate, restart)
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, candidate, active.Fingerprint)
	search(2048)
	dims, inputs := backend.Snapshot()
	for _, dim := range dims {
		assert.Equal(t, 4096, dim)
	}
	var queries []string
	for _, input := range inputs {
		if strings.HasPrefix(input.Text, "query: ") {
			queries = append(queries, input.Text)
			continue
		}
		assert.True(t, strings.HasPrefix(input.Text, "passage: "))
		assert.False(t, strings.HasPrefix(input.Text, "passage: passage: "))
	}
	assert.Equal(t, []string{"query: tangerine-orbit", "query: 水晶月台", "query: tangerine-orbit", "query: 水晶月台"}, queries)
}

func TestNemotronRollback(t *testing.T) {
	f := newLocalActivationFixture(t, "previous")
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	snapshot, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{
		{Path: []string{"vector", "embeddings"}, Values: map[string]any{"batch_size": 17, "api_key_env": "SYNTHETIC_OLD_KEY"}},
	})
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	f.state.cfg = f.cfg
	putTextCredential(t, f.cfg, f.endpoint.URL)
	f.start(t)
	requestNemotron(t, f, "http://localhost:4600")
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
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	restored, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	assert.Equal(t, f.cfg.Vector.Embeddings, restored.Vector.Embeddings)
	assert.NotContains(t, string(snapshot.Content), "granite_migration")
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
	assert.Zero(t, f.installs)
}

func TestNemotronDocbankFileHit(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	const version = "00000000-0000-4000-8000-000000000001"
	docbank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/search", r.URL.Path)
		var request docbankmedia.SearchRequest
		assert.NoError(t, json.UnmarshalRead(r.Body, &request))
		assert.Equal(t, "file-search", request.Profile)
		if assert.NotNil(t, request.Scope) && assert.NotNil(t, request.Scope.Filters) {
			assert.Equal(t, "/archive", request.Scope.Filters.UnderPath)
		}
		assert.NoError(t, json.MarshalWrite(w, docbankmedia.SearchReport{
			RequestedMode: "semantic", ActualMode: "semantic",
			Coverage: docbankmedia.SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1},
			Results:  []docbankmedia.SearchHit{{VaultUID: "vault", NodeID: 7, ContentVersionID: version, Rank: 1, Evidence: []docbankmedia.SearchEvidence{{Kind: "embedding"}}}},
		}))
	}))
	t.Cleanup(docbank.Close)
	client, err := docbankmedia.NewClient(docbank.URL, func() (string, error) { return "synthetic-key", nil })
	require.NoError(t, err)
	file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	file, err = config.EditConfigTables(f.cfg.ConfigFilePath(), file.ETag, []config.TableEdit{{
		Path: []string{"integrations", "docbank"}, Values: map[string]any{
			"enabled": true, "attachment_upload_consent": true, "attachment_folder": "/archive",
			"url": docbank.URL, "document_profile": "extract-index", "attachment_search_profile": "file-search",
		},
	}})
	require.NoError(t, err)
	before, err := f.cfg.ReloadConfigFile(file)
	require.NoError(t, err)
	target := httptest.NewServer(embedserver.Handler(&testutil.KitBackend{}, []string{embedlocal.Nemotron35Embed8BModel}))
	t.Cleanup(target.Close)
	f.start(t)
	requestNemotron(t, f, target.URL)
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	file, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	saved, err := f.cfg.ReloadConfigFile(file)
	require.NoError(t, err)
	assert.Equal(t, embedlocal.Nemotron35Embed8BModel, saved.Vector.Embeddings.Model)
	cfg := saved.Integrations.Docbank
	assert.Equal(t, before.Integrations.Docbank, cfg)
	reader, err := newDocbankAttachmentReader(f.ctx, f.store, cfg, client)
	require.NoError(t, err)
	require.NotNil(t, reader)
	assert.Equal(t, "/archive", reader.Folder)
	_, id, err := testutil.CreateIndexedSourceMessage(f.ctx, f.store, "archive@example.test", "report", "report", "Synthetic")
	require.NoError(t, err)
	hash := strings.Repeat("a", 64)
	require.NoError(t, f.store.UpsertAttachmentRecord(f.ctx, id, store.AttachmentWrite{ContentHash: hash, Filename: "report.pdf", StoragePath: "aa/" + hash, State: "stored"}))
	require.NoError(t, f.store.RecordDocbankAttachment(f.ctx, reader.Destination, store.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, store.DocbankAttachmentRef{NodeID: 7, VersionID: version}, ""))
	require.NoError(t, f.store.SaveDocbankAttachmentProcessingFingerprint(f.ctx, reader.Destination, cfg.DocumentProfile, "document-fingerprint"))
	hits, err := reader.SearchAttachments(f.ctx, nil, "quartz", "semantic", 1, nil, func() (*personscope.Scope, error) { return nil, nil })
	require.NoError(t, err)
	require.Len(t, hits.Results, 1)
	assert.Equal(t, id, hits.Results[0].MessageID)
	assert.Equal(t, "report.pdf", hits.Results[0].Filename)
}

func TestNemotronRecoveryPreservesRotatedKey(t *testing.T) {
	for _, phase := range []string{"during build", "before activation", "after activation"} {
		t.Run(phase, func(t *testing.T) {
			f := newLocalActivationFixture(t, "previous")
			putTextCredential(t, f.cfg, f.endpoint.URL)
			f.start(t)
			handler := embedserver.Handler(&testutil.KitBackend{}, []string{embedlocal.Nemotron35Embed8BModel})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			requestNemotron(t, f, server.URL)
			dir := f.cfg.TokensDir()
			rotate := func() {
				keys, err := providercredentials.Read(dir)
				require.NoError(t, err)
				_, err = providercredentials.Put(dir, keys.ETag, providercredentials.VectorEmbeddingsID, f.endpoint.URL, "replacement")
				require.NoError(t, err)
			}
			start := func() error { return f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}) }
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				before := api.BeforeActivation(ctx)
				err := f.runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
					rotate()
					require.NoError(t, before(ctx))
					if phase == "before activation" {
						panic("interrupted")
					}
					return nil
				}), req, emit)
				require.NoError(t, err)
				if phase == "after activation" {
					panic("interrupted")
				}
				return nil
			})
			if phase == "during build" {
				require.NoError(t, start())
			} else {
				require.PanicsWithValue(t, "interrupted", func() { _ = start() })
				requestNemotron(t, f, server.URL)
				f.handle.CloseFeatures(f.state.logger)
				file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				f.state.cfg, err = f.cfg.ReloadConfigFile(file)
				require.NoError(t, err)
				f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
				f.controller.handle = f.handle
				f.controller.runner = f.runner
				f.runner.beforeBuild = func() {
					assert.Equal(t, "previous", f.handle.vf.Cfg.Embeddings.Model)
					hits, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 1})
					require.NoError(t, err)
					assert.Len(t, hits, 1)
				}
				require.NoError(t, start())
			}
			keys, err := providercredentials.Read(dir)
			require.NoError(t, err)
			value, _, err := keys.Resolve(providercredentials.VectorEmbeddingsID, f.endpoint.URL, "", nil)
			require.NoError(t, err)
			assert.Equal(t, "replacement", value)
			assert.Equal(t, server.URL+"/v1", f.handle.vf.Cfg.Embeddings.Endpoint)
			file, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			_, marker, err := graniteMigrationDigest(file)
			require.NoError(t, err)
			assert.Empty(t, marker)
		})
	}
}

func TestNemotronScopePreflight(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	before, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{
		Path: []string{"vector", "embed", "scope"}, Values: map[string]any{"accounts": []string{"missing@example.test"}},
	}})
	require.NoError(t, err)
	setup := &setupProvidersFixture{dir: f.cfg.HomeDir, path: f.cfg.ConfigFilePath(), store: f.store}
	_, err = runServerSetup(t, setup.deps(t), nil, nemotronArgs(f.endpoint.URL)...)
	require.ErrorContains(t, err, "[vector.embed.scope] accounts")
	after, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
