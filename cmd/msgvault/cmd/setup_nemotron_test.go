//go:build sqlite_vec

package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/kennembed/embedserver"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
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
	for _, server := range []string{"http://127.0.0.1:4600/", "https://server.example/v1/"} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/active=%t", server, enabled), func(t *testing.T) {
				content := setupProvidersMinimalConfig + `
[integrations.docbank]
enabled = true
url = "http://127.0.0.1:8080"
attachment_upload_consent = true
document_profile = "extract-index"
attachment_search_profile = "file-search"
`
				if enabled {
					content += strings.Replace(serverSetupOllamaText, "http://127.0.0.1:11434/v1", kitServerBase(server), 1)
					content += serverSetupVoyagePhotos + `[vector.people]
enabled = true
retention_posture = "zero_data_retention"
training_posture = "no_training"
`
				}
				f := newSetupProvidersFixture(t, content)
				old := f.load(t)
				if strings.HasPrefix(server, "https") {
					putTextCredential(t, old, server)
				}
				deps := f.deps(t)
				deps.localEndpoint, deps.localInstall = nil, nil
				steps := &serverSetupSteps{}
				steps.install(&deps)
				args := nemotronArgs(server)
				output, err := runServerSetup(t, deps, nil, args...)
				require.NoError(t, err)
				assert.Contains(t, output, "16 KiB")
				got := f.load(t)
				assert.Equal(t, old.Integrations.Docbank, got.Integrations.Docbank)
				reader, err := newDocbankAttachmentReader(t.Context(), f.store, got.Integrations.Docbank, nil)
				require.NoError(t, err)
				require.NotNil(t, reader)
				assert.Equal(t, "file-search", reader.SearchProfile)
				assert.Equal(t, "extract-index", got.Integrations.Docbank.DocumentProfile)
				assert.Equal(t, old.Vector.Multimodal, got.Vector.Multimodal)
				assert.Equal(t, old.Vector.People, got.Vector.People)
				snapshot, err := deps.readConfigFile()
				require.NoError(t, err)
				_, marker, err := graniteMigrationDigest(snapshot)
				require.NoError(t, err)
				if enabled {
					assert.Equal(t, []string{"restart"}, steps.calls)
					assert.Equal(t, old.Vector.Embeddings, got.Vector.Embeddings)
					assert.Equal(t, "requested", marker["state"])
					assert.Equal(t, kitServerBase(server), marker["server"])
					pending, err := graniteMigrationPending(snapshot)
					require.NoError(t, err)
					assert.False(t, pending)
					assert.Contains(t, output, "old index keeps serving")
					assert.NotContains(t, output, "unavailable until")
					assert.NotContains(t, output, "person provider consent")
					return
				}
				assert.Empty(t, marker)
				assert.Equal(t, []string{"restart", "text"}, steps.calls)
				require.True(t, got.Vector.Enabled)
				e := got.Vector.Embeddings
				assert.Equal(t, vector.APIFormatKit, e.APIFormat)
				assert.Equal(t, strings.TrimSuffix(strings.TrimRight(server, "/"), "/v1")+"/v1", e.Endpoint)
				assert.Equal(t, embedlocal.Nemotron35Embed8BModel, e.Model)
				assert.Equal(t, 4096, e.Dimension)
				assert.Equal(t, 2048, e.MaxInputChars)
				assert.Equal(t, 8, e.BatchSize)
				assert.Equal(t, "query: ", e.QueryPrefix)
				assert.Equal(t, "passage: ", e.DocumentPrefix)
				steps.calls = nil
				_, err = runServerSetup(t, deps, nil, args...)
				require.NoError(t, err)
				assert.Empty(t, steps.calls)
				assert.Equal(t, string(snapshot.Content), f.readConfig(t))
			})
		}
	}
}

func TestNemotronSetupRefusesBeforeWrite(t *testing.T) {
	for _, tc := range []struct{ name, content, server, stored, want string }{
		{"postgres", setupProvidersMinimalConfig + "database_url = \"postgres://localhost/setup_test\"", "http://localhost:4600", "", "HNSW"},
		{"missing shared key", "", "https://server.example", "", "credential unavailable"},
		{"unrelated key", "", "https://server.example", "https://old.example", "origin"},
		{"empty old key", serverSetupOllamaText + "api_key_env = \"MISSING_TEST_KEY\"\n", "http://localhost:4600", "", "current provider"},
		{"wrong old key", serverSetupOllamaText, "http://localhost:4600", "https://old.example", "current provider"},
		{"active people", serverSetupOllamaText + "[vector.people]\nenabled=true\nretention_posture=\"zero_data_retention\"\ntraining_posture=\"no_training\"\n", "http://localhost:4600", "", "active people search consent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, tc.content)
			cfg := f.load(t)
			if tc.stored != "" {
				putTextCredential(t, cfg, tc.stored)
			}
			if tc.name == "active people" {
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

func TestNemotronWire(t *testing.T) {
	for _, format := range []vector.EmbeddingAPIFormat{vector.APIFormatKit, vector.APIFormatOpenAI} {
		t.Run(string(format), func(t *testing.T) {
			var inputs []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input  []string            `json:"input"`
					Inputs []embedclient.Input `json:"inputs"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				if format == vector.APIFormatKit {
					assert.Equal(t, "/v1/embed", r.URL.Path)
					for _, input := range body.Inputs {
						inputs = append(inputs, input.Text)
					}
				} else {
					assert.Equal(t, "/v1/embeddings", r.URL.Path)
					inputs = append(inputs, body.Input...)
				}
				width := 4096
				if len(inputs) == 3 {
					width--
				}
				assert.NoError(t, writeFakeEmbeddingResponse(w, 1, width))
			}))
			t.Cleanup(server.Close)
			v := vector.Config{Embeddings: nemotronRecipe(vector.EmbeddingsConfig{}, server.URL)}
			v.Embeddings.APIFormat = format
			client := embed.NewClient(openAIEmbedConfig(v, ""))
			_, err := client.Embed(t.Context(), []string{"x"})
			require.NoError(t, err)
			vec, err := client.EmbedQuery(t.Context(), "x")
			require.NoError(t, err)
			assert.Len(t, vec, 4096)
			_, err = client.EmbedQuery(t.Context(), "short")
			require.ErrorIs(t, err, vector.ErrInvalidProviderVector)
			assert.ErrorContains(t, err, "4095 dimensions, expected 4096")
			assert.Equal(t, []string{"passage: x", "query: x", "query: short"}, inputs)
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
		for i, tc := range cases {
			if strings.Contains(input.Text, tc.tail) {
				values[dim-1-i] = 1
				return values
			}
		}
		values[0] = 1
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
			assert.True(t, found)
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
		pending, err := graniteMigrationPending(snapshot)
		require.NoError(t, err)
		require.True(t, pending)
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
