//go:build sqlite_vec

package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

type localBuildTestRunner struct {
	adapter     *storeAPIAdapter
	calls       [][]string
	contexts    []context.Context
	beforeBuild func()
	buildErr    error
}

func (r *localBuildTestRunner) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	r.calls = append(r.calls, slices.Clone(req.Args))
	r.contexts = append(r.contexts, ctx)
	if r.buildErr != nil {
		return r.buildErr
	}
	if r.beforeBuild != nil {
		r.beforeBuild()
	}
	return r.adapter.RunCLICommand(ctx, req, emit)
}

type localActivationFixture struct {
	endpoint      *httptest.Server
	cfg           *config.Config
	store         *store.Store
	state         *invocation
	ctx           context.Context
	handle        *vectorInitHandle
	server        *api.Server
	scheduler     *scheduler.Scheduler
	controller    *localEmbeddingsController
	runner        *localBuildTestRunner
	inputs        atomic.Int32
	kitInputs     atomic.Int32
	installs      int
	ollamaTags    bool
	ollamaCatalog string
}

func writeFakeEmbeddingResponse(w http.ResponseWriter, inputs, dimension int) error {
	data := make([]map[string]any, inputs)
	for i := range data {
		values := make([]float32, dimension)
		values[0] = 1
		data[i] = map[string]any{"index": i, "embedding": values}
	}
	w.Header().Set("Content-Type", "application/json")
	return json.MarshalWrite(w, map[string]any{"data": data, "model": "test-model"})
}

func newLocalActivationFixture(t *testing.T, model string) *localActivationFixture {
	t.Helper()
	f := &localActivationFixture{ollamaTags: model != ""}
	dir := t.TempDir()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			if !f.ollamaTags {
				http.NotFound(w, r)
				return
			}
			models := []map[string]string{}
			if f.ollamaCatalog != "" {
				_, err := io.WriteString(w, f.ollamaCatalog)
				assert.NoError(t, err)
				return
			}
			ollamaModel := model
			if ollamaModel == "" {
				ollamaModel = "nomic-embed-text"
			}
			models = append(models, map[string]string{"name": ollamaModel + ":latest"})
			assert.NoError(t, json.MarshalWrite(w, map[string]any{"models": models}))
			return
		}
		kit := r.URL.Path == "/v1/embed"
		if r.URL.Path != "/v1/embeddings" && !kit {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Input  []string         `json:"input"`
			Inputs []map[string]any `json:"inputs"`
			Model  string           `json:"model"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			http.Error(w, "invalid embedding request", http.StatusBadRequest)
			return
		}
		count := len(body.Input) + len(body.Inputs)
		if kit {
			f.kitInputs.Add(int32(count))
		}
		f.inputs.Add(int32(count))
		dimension := 768
		if body.Model == embedlocal.Granite30MModel {
			dimension = 384
		}
		assert.NoError(t, writeFakeEmbeddingResponse(w, count, dimension))
	}))
	t.Cleanup(endpoint.Close)
	f.endpoint = endpoint
	oldEndpoint, oldDir := localEmbeddingEndpoint, localEmbeddingsDir
	localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if !opts.SkipOllama && !f.ollamaTags {
			return "", embedlocal.ErrNotFound
		}
		return endpoint.URL + "/v1", nil
	}
	localEmbeddingsDir = func() (string, error) { return filepath.Join(dir, "shared"), nil }
	t.Cleanup(func() { localEmbeddingEndpoint, localEmbeddingsDir = oldEndpoint, oldDir })
	content := "[data]\ndata_dir = " + strconv.Quote(dir) + "\n[vector]\nenabled = false\n"
	if model != "" {
		content = "[data]\ndata_dir = " + strconv.Quote(dir) + "\n[vector]\nenabled = true\n[vector.embeddings]\nmodel = " + strconv.Quote(model) + "\ndimension = 768\nendpoint = " + strconv.Quote(endpoint.URL+"/v1") + "\ndocument_prefix = \"document: \"\nquery_prefix = \"query: \"\nmax_input_chars = 1000\n"
	}
	content += "\n[chat]\nserver = " + strconv.Quote(endpoint.URL) + "\n"
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	f.cfg, err = config.LoadConfigFile(snapshot, dir)
	require.NoError(t, err)
	f.cfg.Server.APIKey = "owner"
	f.store, err = store.Open(f.cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.store.Close() })
	require.NoError(t, f.store.InitSchema())
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "first", "Orchard", "The orchard has apples.")
	require.NoError(t, err)
	f.state = &invocation{cfg: f.cfg, logger: testDiscardLogger()}
	f.ctx = withInvocation(t.Context(), f.state)
	f.scheduler = scheduler.New(nil)
	gate := api.NewSerialOperationGate()
	f.runner = &localBuildTestRunner{adapter: &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: gate}}
	f.server = api.NewServerWithOptions(api.ServerOptions{OperationGate: gate, Config: f.cfg, Store: &storeAPIAdapter{store: f.store, config: f.cfg}, OperationHistoryReader: &storeAPIAdapter{store: f.store, config: f.cfg}, Logger: f.state.logger, VectorCfg: f.cfg.Vector})
	t.Cleanup(func() {
		<-f.scheduler.Stop().Done()
		_ = f.server.Shutdown(context.WithoutCancel(t.Context()))
		if f.handle != nil {
			f.handle.CloseFeatures(f.state.logger)
		}
	})
	f.controller = &localEmbeddingsController{gate: gate, state: f.state, store: f.store, dbPath: f.cfg.DatabaseDSN(), server: f.server, scheduler: f.scheduler, runner: f.runner,
		inspect: func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
			return embedlocal.Status{DownloadBytes: 290000000}, nil
		},
		install: func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			f.installs++
			return embedlocal.Installation{DataDir: dir}, nil
		},
		serverFor: func(string) (embedlocal.Server, bool, error) { return embedlocal.Server{}, false, nil },
	}
	return f
}

func (f *localActivationFixture) start(t *testing.T) {
	t.Helper()
	if f.cfg.Vector.Enabled {
		require.NoError(t, f.runner.RunCLICommand(f.ctx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--yes", "--full-rebuild"}}, nil))
	}
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
}

func TestLocalEmbeddingsEnablesDisabledOrRetriesFailedBuiltin(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newLocalActivationFixture(t, "nomic-embed-text")
			f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
				return embedlocal.Status{OllamaAvailable: true, DownloadBytes: 290000000}, nil
			}
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": enabled}}, {Path: []string{"vector", "embeddings"}, Values: map[string]any{"local_only": true, "endpoint": ""}}})
			require.NoError(err)
			f.cfg.Vector.Enabled = enabled
			f.cfg.Vector.Embeddings.LocalOnly = true
			f.cfg.Vector.Embeddings.Endpoint = ""
			fixtureEndpoint := localEmbeddingEndpoint
			localEmbeddingEndpoint = embedlocal.Endpoint
			f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
			require.True(f.handle.WaitContext(t.Context()))
			f.controller.handle = f.handle

			status, err := f.controller.Inspect(f.ctx)
			require.NoError(err)
			require.Equal("builtin", status.Provider)
			require.False(status.Enabled, "missing model files must leave Turn on available")
			if enabled {
				assert.NotEmpty(status.Error)
			} else {
				assert.Empty(status.Error)
			}
			before, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			localEmbeddingEndpoint = fixtureEndpoint
			require.NoError(f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			after, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			if enabled {
				assert.Equal(before, after)
			}
			require.Equal(1, f.installs)
			status, err = f.controller.Inspect(f.ctx)
			require.NoError(err)
			assert.Empty(status.Error)
			require.True(status.Enabled)
			require.Equal("builtin", status.Provider)
			messages, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
			require.NoError(err)
			require.Len(messages, 1)
		})
	}
}

func TestLocalEmbeddingsPreservesConfiguredLocalProvider(t *testing.T) {
	for _, tc := range []struct {
		name, catalog, wantProvider, wantError string
		savedOnly, savedEnabled, savedBuiltin  bool
	}{
		{name: "local without Ollama API", wantProvider: "configured"},
		{name: "enabled Ollama", catalog: `{"models":[]}`, wantProvider: "ollama"},
		{name: "local without catalog", catalog: `{}`, wantProvider: "configured"},
		{name: "saved disabled builtin model", savedOnly: true, savedBuiltin: true, wantProvider: "builtin", wantError: "vector.embeddings.local_only: requires openai format and a built-in text model at its width"},
		{name: "saved remote after startup", savedOnly: true, wantProvider: "configured"},
		{name: "saved enabled Ollama after startup", catalog: `{"models":[]}`, savedOnly: true, savedEnabled: true, wantProvider: "configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			model := "custom-model"
			if tc.savedOnly {
				model = ""
			}
			if tc.savedBuiltin {
				model = "nomic-embed-text"
			}
			f := newLocalActivationFixture(t, model)
			f.ollamaTags = tc.catalog != ""
			f.ollamaCatalog = tc.catalog
			if tc.savedBuiltin {
				f.useBuiltin(t)
			}
			if !tc.savedBuiltin {
				f.start(t)
			}
			var before []byte
			if tc.savedOnly {
				snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(err)
				embeddings := map[string]any{"model": "custom-model"}
				if !tc.savedBuiltin {
					endpoint := "https://api.example.test/v1"
					if tc.catalog != "" {
						endpoint = f.cfg.Chat.Server + "/v1"
					}
					embeddings["endpoint"] = endpoint
					embeddings["dimension"] = 768
				}
				written, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": tc.savedEnabled}}, {Path: []string{"vector", "embeddings"}, Values: embeddings}})
				require.NoError(err)
				before = written.Content
				if tc.savedBuiltin {
					saved, err := f.cfg.ReloadConfigFile(written)
					require.NoError(err)
					*f.cfg = *saved
					f.start(t)
				}
			}
			status, err := f.controller.Inspect(f.ctx)
			require.NoError(err)
			if tc.savedOnly {
				require.False(status.Enabled, "saved settings cannot enable search before runtime publication")
				err = f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
				require.Error(err)
				if tc.wantError != "" {
					require.ErrorContains(err, tc.wantError)
				}
				after, err := os.ReadFile(f.cfg.ConfigFilePath())
				require.NoError(err)
				assert.Equal(before, after)
			} else {
				assert.True(status.Enabled)
				before, err := os.ReadFile(f.cfg.ConfigFilePath())
				require.NoError(err)
				builds := len(f.runner.calls)
				err = f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
				require.NoError(err)
				after, err := os.ReadFile(f.cfg.ConfigFilePath())
				require.NoError(err)
				assert.Equal(before, after)
				assert.Zero(f.installs)
				assert.Len(f.runner.calls, builds+1)
				assert.Contains(f.runner.calls[len(f.runner.calls)-1], "--setup-if-needed")
			}
			assert.Equal(tc.wantProvider, status.Provider)
		})
	}
}

func TestLocalEmbeddingsReusesOrReplacesMessageGeneration(t *testing.T) {
	for _, name := range []string{"matching active", "different build"} {
		t.Run(name, func(t *testing.T) {
			model := ""
			if name == "matching active" {
				model = "nomic-embed-text"
			}
			f := newLocalActivationFixture(t, model)
			if model != "" {
				f.useBuiltin(t)
				require.NoError(t, f.runner.RunCLICommand(f.ctx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes"}}, nil))
				snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
				require.NoError(t, err)
				f.cfg.Vector.Enabled = false
			}
			f.start(t)
			require.NoError(t, sqlitevec.RegisterExtension())
			options := sqlitevec.Options{Path: filepath.Join(f.cfg.Data.DataDir, "vectors.db"), MainPath: f.cfg.DatabaseDSN(), MainDB: f.store.DB(), Dimension: 768}
			backend, err := sqlitevec.Open(f.ctx, options)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, backend.Close()) })
			if name == "different build" {
				buildingID, err := backend.CreateGeneration(f.ctx, "another-model", 768, "another-recipe")
				require.NoError(t, err)
				require.ErrorIs(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), vector.ErrBuildingInProgress)
				building, err := backend.BuildingGeneration(f.ctx)
				require.NoError(t, err)
				require.NotNil(t, building)
				assert.Equal(t, buildingID, building.ID)
				return
			}
			old, err := backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			// Leave a pending message below the saved watermark.
			_, err = f.store.DB().ExecContext(t.Context(), "UPDATE messages SET embed_gen = NULL WHERE embed_gen = ?", old.ID)
			require.NoError(t, err)
			_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "second", "Pear", "A pear tree is growing.")
			require.NoError(t, err)
			before := f.inputs.Load()
			require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			active, err := backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, old.ID, active.ID)
			assert.Equal(t, int32(2), f.inputs.Load()-before)
		})
	}
}

func TestLocalEmbeddingsCLIUsesPublishedRecipe(t *testing.T) {
	for _, operation := range []string{"activation plan", "optimize"} {
		t.Run(operation, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newLocalActivationFixture(t, "")
			f.start(t)
			require.NoError(f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			path, body := "/api/v1/cli/run", `{"args":["embeddings","optimize","--drop"]}`
			var generation vector.GenerationID
			if operation == "activation plan" {
				vf := f.handle.vf
				var err error
				generation, err = vf.Backend.CreateGeneration(f.ctx, vf.Cfg.Embeddings.Model, vf.Cfg.Embeddings.Dimension, vf.Cfg.GenerationFingerprint())
				require.NoError(err)
				result, err := vf.Runner.RunOnce(f.ctx, generation, testCLIEmbeddingPassScope())
				require.NoError(err)
				require.Equal(1, result.Succeeded)
				path, body = "/api/v1/cli/embeddings/plan", fmt.Sprintf(`{"operation":"activate","generation_id":%d}`, generation)
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
			request.Header.Set("Authorization", "Bearer owner")
			request.Header.Set("Content-Type", "application/json")
			request.RemoteAddr = "127.0.0.1:1234"
			response := httptest.NewRecorder()
			f.server.Router().ServeHTTP(response, request)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			if operation == "activation plan" {
				var plan api.CLIEmbeddingsPlanResponse
				require.NoError(json.Unmarshal(response.Body.Bytes(), &plan))
				assert.True(plan.NeedsConfirmation)
				assert.Contains(plan.Prompt, fmt.Sprintf("Activate generation %d", generation))
			} else {
				assert.Contains(response.Body.String(), "exact vectors retained")
			}
		})
	}
}

func TestLocalEmbeddingsCommandError(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, want string
		err                error
		wantCanceled       bool
	}{
		{name: "canceled with output", err: context.Canceled, stderr: "index progress\nError: stopped\n", wantCanceled: true, want: "context canceled: stopped"},
		{name: "plain failure", err: errors.New(cliSubprocessExitSentinel), stderr: "index progress\nError: model unavailable\n", want: "model unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := localEmbeddingsCommandError(t.Context(), tc.err, tc.stderr)
			require.EqualError(err, tc.want)
			require.Equal(tc.wantCanceled, errors.Is(err, context.Canceled))
		})
	}
}

func TestLocalEmbeddingsSetupDeadlineCancelsWaitingInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		controller := &localEmbeddingsController{handle: &vectorInitHandle{done: make(chan struct{})}}
		finished := make(chan error, 1)
		go func() { finished <- controller.Enable(t.Context(), func(api.LocalEmbeddingsStatus) {}) }()
		synctest.Wait()
		time.Sleep(24 * time.Hour)
		require.ErrorIs(<-finished, context.DeadlineExceeded)
	})
}

func TestLocalEmbeddingsSetupFailureKeepsSavedSettings(t *testing.T) {
	for _, tc := range []struct {
		name, wantError, suffix, wantTheme string
		wantConflict                       bool
		arrange                            func(*testing.T, *localActivationFixture, []byte)
	}{
		{
			name: "download", wantError: "connection interrupted", wantTheme: "system",
			arrange: func(_ *testing.T, f *localActivationFixture, _ []byte) {
				f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					return embedlocal.Installation{}, errors.New("connection interrupted")
				}
			},
		},
		{
			name: "config conflict", wantError: "Settings changed during setup. Turn on to retry.",
			wantConflict: true, suffix: "\n[web]\ntheme = \"dark\"\n", wantTheme: "dark",
			arrange: func(t *testing.T, f *localActivationFixture, expected []byte) {
				t.Helper()
				install := f.controller.install
				f.controller.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
					require.NoError(t, os.WriteFile(f.cfg.ConfigFilePath(), expected, 0o600))
					return install(ctx, opts)
				}
			},
		},
		{
			name: "endpoint gone", wantError: "local server unavailable", wantTheme: "system",
			arrange: func(_ *testing.T, f *localActivationFixture, _ []byte) {
				endpoint := localEmbeddingEndpoint
				f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					// Preparation resolves once; runtime initialization then finds its server gone.
					calls := 0
					localEmbeddingEndpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
						calls++
						if calls > 1 {
							return "", errors.New("local server unavailable")
						}
						return endpoint(ctx, opts)
					}
					return embedlocal.Installation{}, nil
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := newLocalActivationFixture(t, "")
			f.start(t)
			expected, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			expected = append(expected, []byte(tc.suffix)...)
			install, endpoint := f.controller.install, localEmbeddingEndpoint
			tc.arrange(t, f, expected)
			err = f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
			require.Nil(f.handle.vf)
			require.ErrorContains(err, tc.wantError)
			require.Equal(tc.wantConflict, errors.Is(err, config.ErrConfigConflict))
			actual, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			require.Equal(expected, actual)
			f.controller.install, localEmbeddingEndpoint = install, endpoint
			require.NoError(f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			loaded, err := f.cfg.ReloadConfigFile(snapshot)
			require.NoError(err)
			require.Equal(tc.wantTheme, loaded.Web.Theme)
			require.True(loaded.Vector.Embeddings.LocalOnly)
		})
	}
}

func (f *localActivationFixture) useBuiltin(t *testing.T) {
	t.Helper()
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"local_only": true, "endpoint": ""}}})
	require.NoError(t, err)
	f.cfg.Vector.Embeddings.LocalOnly = true
	f.cfg.Vector.Embeddings.Endpoint = ""
}

func TestLocalEmbeddingsPublishesScheduledBuildWithoutBlockingSyncDuringInstall(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	f.start(t)
	gate, ok := f.controller.gate.(*api.SerialOperationGate)
	require.True(t, ok)
	install := f.controller.install
	f.controller.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		_, _, held := gate.Holder()
		assert.False(t, held, "installation leaves the archive available to sync")
		release, ok := gate.BeginLabeledWorkContext(ctx, "scheduled sync")
		require.True(t, ok)
		release()
		return install(ctx, opts)
	}
	f.runner.beforeBuild = func() {
		_, _, held := gate.Holder()
		assert.False(t, held, "the controller releases the gate before running the build")
	}
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "later", "Later orchard", "Another orchard message.")
	require.NoError(t, err)
	require.NoError(t, f.scheduler.TriggerJob(jobctx.ScheduledEmbeddingLabel))
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, results, 2)
}

func TestLocalEmbeddingsActivationAppliesSavedTextSettings(t *testing.T) {
	for _, setting := range []string{"preprocessing", "account scope"} {
		t.Run(setting, func(t *testing.T) {
			require := require.New(t)
			f := newLocalActivationFixture(t, "")
			f.start(t)
			var wantID int64
			require.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&wantID))
			edit := config.TableEdit{Path: []string{"vector", "preprocess"}, Values: map[string]any{"strip_quotes": false}}
			if setting == "account scope" {
				_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), f.store, "excluded@example.test", "excluded", "Excluded orchard", "Another orchard message.")
				require.NoError(err)
				edit = config.TableEdit{Path: []string{"vector", "embed", "scope"}, Values: map[string]any{"accounts": []string{"archive@example.test"}}}
			}
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(err)
			_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{edit})
			require.NoError(err)
			require.NoError(f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 10})
			require.NoError(err, "activation must publish the same text settings used by its index build")
			require.Len(results, 1)
			assert.Equal(t, wantID, results[0].MessageID)
		})
	}
}

func TestLocalEmbeddingsFirstOllamaActivationRetriesAfterCredentialRepair(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	f.ollamaTags = true
	f.start(t)
	f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{OllamaAvailable: true}, nil
	}
	status, err := f.controller.Inspect(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, "ollama", status.Provider)
	assert.False(t, status.Enabled)
	before, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	credentials, err := providercredentials.Read(f.cfg.TokensDir())
	require.NoError(t, err)
	credentials, err = providercredentials.Put(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID, "https://previous.example.test/v1", "synthetic-previous-key")
	require.NoError(t, err)
	err = f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
	require.ErrorIs(t, err, providercredentials.ErrOriginMismatch)
	require.Nil(t, f.handle.vf)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	require.Equal(t, before, snapshot.Content)
	_, err = providercredentials.Delete(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID)
	require.NoError(t, err)
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Zero(t, f.installs)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	saved, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	assert.False(t, saved.Vector.Embeddings.LocalOnly)
	assert.Equal(t, f.cfg.Chat.Server+"/v1", saved.Vector.Embeddings.Endpoint)
	assert.Len(t, f.runner.calls, 1)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	assert.Len(t, results, 1)
}

func TestLocalEmbeddingsRetriesSavedProviderAfterCredentialRepair(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	credentials, err := providercredentials.Read(f.cfg.TokensDir())
	require.NoError(t, err)
	credentials, err = providercredentials.Put(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID, "https://previous.example.test/v1", "synthetic-key")
	require.NoError(t, err)
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	status, err := f.controller.Inspect(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, "configured", status.Provider)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	written, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"model": "pending-model"}}})
	require.NoError(t, err)
	require.ErrorIs(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), providercredentials.ErrOriginMismatch)
	assert.Nil(t, f.handle.vf)
	_, err = providercredentials.Delete(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID)
	require.NoError(t, err)
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Zero(t, f.installs)
	assert.Equal(t, "pending-model", f.handle.vf.Cfg.Embeddings.Model)
	after, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, written.Content, after)
	assert.Contains(t, f.runner.calls[len(f.runner.calls)-1], "--setup-if-needed")
}

func TestLocalEmbeddingsRetryRespectsSavedDisable(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	credentials, err := providercredentials.Read(f.cfg.TokensDir())
	require.NoError(t, err)
	credentials, err = providercredentials.Put(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID, "https://previous.example.test/v1", "synthetic-key")
	require.NoError(t, err)
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	status, err := f.controller.Inspect(f.ctx)
	require.NoError(t, err)
	require.NotEmpty(t, status.Error)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	written, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
	require.NoError(t, err)
	_, err = providercredentials.Delete(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID)
	require.NoError(t, err)
	require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "configured but disabled")
	assert.Nil(t, f.handle.vf)
	after, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, written.Content, after)
}

func TestLocalEmbeddingsTurnsOnDisabledBuiltinAfterStartupFailure(t *testing.T) {
	f := newLocalActivationFixture(t, "nomic-embed-text")
	f.useBuiltin(t)
	endpoint := localEmbeddingEndpoint
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	require.Nil(t, f.handle.vf)
	localEmbeddingEndpoint = endpoint
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
	require.NoError(t, err)
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.NotNil(t, f.handle.vf)
	assert.True(t, f.handle.vf.Cfg.Embeddings.LocalOnly)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	loaded, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	assert.True(t, loaded.Vector.Enabled)

	t.Run("preserves a disabled custom local model", func(t *testing.T) {
		f := newLocalActivationFixture(t, "nomic-embed-text")
		f.useBuiltin(t)
		endpoint := localEmbeddingEndpoint
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
		f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
		require.True(t, f.handle.WaitContext(t.Context()))
		f.controller.handle = f.handle
		localEmbeddingEndpoint = endpoint
		snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		written, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
		require.NoError(t, err)
		before := strings.Replace(string(written.Content), "nomic-embed-text", "custom-model", 1)
		require.NoError(t, os.WriteFile(f.cfg.ConfigFilePath(), []byte(before), 0o600))
		require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "requires openai format and a built-in text model at its width")
		assert.Nil(t, f.handle.vf)
		after, err := os.ReadFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		assert.Equal(t, before, string(after))
	})
}

func TestLocalEmbeddingsRetryRespectsDisableDuringDownload(t *testing.T) {
	f := newLocalActivationFixture(t, "nomic-embed-text")
	f.useBuiltin(t)
	endpoint := localEmbeddingEndpoint
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	require.Nil(t, f.handle.vf)
	localEmbeddingEndpoint = endpoint
	install := f.controller.install
	f.controller.install = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
		require.NoError(t, err)
		return install(ctx, opts)
	}
	err := f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
	var conflict localEmbeddingsConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Nil(t, f.handle.vf)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	loaded, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	assert.False(t, loaded.Vector.Enabled)
}

func TestLocalEmbeddingsReportsStartupProgress(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.handle = &vectorInitHandle{done: make(chan struct{})}
	f.controller.handle = f.handle
	status, err := f.controller.Inspect(f.ctx)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Empty(t, status.Error)
	assert.Zero(t, status.DownloadBytes)
	f.server.SetVectorInitError(errors.New("provider failed"))
	close(f.handle.done)
	status, err = f.controller.Inspect(f.ctx)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Equal(t, "provider failed", status.Error)
}

func TestLocalEmbeddingsRetriesPublication(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.cfg.Vector.Embed.Schedule.Cron = "invalid"
	f.start(t)
	require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "register embed job")
	require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "register embed job")
	assert.Contains(t, f.runner.calls[len(f.runner.calls)-1], "--setup-if-needed")
}

func TestLocalEmbeddingsRetryPreservesRunningProvider(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.start(t)
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	written, err := config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"model": "pending-model"}}})
	require.NoError(t, err)
	f.runner.buildErr = errors.New("build interrupted")
	require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "build interrupted")
	assert.Equal(t, "custom-model", f.handle.vf.Cfg.Embeddings.Model)
	failed, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, active.ID, failed.ID)
	f.runner.buildErr = nil
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Equal(t, "custom-model", f.handle.vf.Cfg.Embeddings.Model)
	current, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, active.ID, current.ID)
	after, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, written.Content, after)
}

func TestLocalEmbeddingsRetryKeepsNewerIndex(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	credentials, err := providercredentials.Read(f.cfg.TokensDir())
	require.NoError(t, err)
	credentials, err = providercredentials.Put(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID, "https://previous.example.test/v1", "synthetic-key")
	require.NoError(t, err)
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	require.NoError(t, sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(f.ctx, sqlitevec.Options{Path: filepath.Join(f.cfg.Data.DataDir, "vectors.db"), MainPath: f.cfg.DatabaseDSN(), MainDB: f.store.DB(), Dimension: 768})
	require.NoError(t, err)
	const fingerprint = "old-model:768:p999999-111111:c1000:e1"
	id, err := backend.CreateGeneration(f.ctx, "old-model", 768, fingerprint)
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(f.ctx, id, true))
	require.NoError(t, backend.Close())
	_, err = providercredentials.Delete(f.cfg.TokensDir(), credentials.ETag, providercredentials.VectorEmbeddingsID)
	require.NoError(t, err)
	require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "newer embedding policy")
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, id, active.ID)
	assert.Equal(t, fingerprint, active.Fingerprint)
}

// startupTestFingerprint returns the index fingerprint Start gives the built-in
// model, or the named server when one is given.
func startupTestFingerprint(t *testing.T, f *localActivationFixture, named *embedlocal.Server) string {
	t.Helper()
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	keys, err := toml.Decode(string(snapshot.Content), &map[string]any{})
	require.NoError(t, err)
	lane := planTextSearch(f.cfg, setupDetection{backend: "sqlite-vec", localEmbeddings: named == nil, server: named, configKeys: keys})
	candidate, err := config.PreviewConfigTableEdits(snapshot, lane.edits)
	require.NoError(t, err)
	next, err := f.cfg.ReloadConfigFile(candidate)
	require.NoError(t, err)
	return next.Vector.GenerationFingerprint()
}

func TestLocalEmbeddingsStart(t *testing.T) {
	for _, tc := range []struct {
		name                                                        string
		choice, missing, configured, wantBuild                      bool
		active, building, activeMismatch, buildingMismatch, resumes bool
		detail                                                      string
	}{
		{name: "installed and chosen", choice: true, wantBuild: true},
		{name: "no choice"},
		{name: "missing files", choice: true, missing: true},
		{name: "configured provider", choice: true, configured: true},
		{name: "matching unfinished", choice: true, building: true, resumes: true},
		{name: "matching active and incompatible unfinished", choice: true, active: true, building: true, buildingMismatch: true},
		{name: "incompatible active and matching unfinished", choice: true, active: true, building: true, activeMismatch: true},
		{name: "matching active", choice: true, active: true},
		{name: "initialization", choice: true, detail: "archive initialization failed"},
		{name: "transport", choice: true, detail: "local server failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			if tc.configured || tc.active || tc.building {
				file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				if tc.configured {
					_, err = file.WriteString("\n[vector.embeddings]\nmodel = \"other\"\n")
				} else {
					_, err = file.WriteString("\n[vector.embed.schedule]\ncron = \"\"\nrun_after_sync = false\n")
				}
				require.NoError(t, err)
				require.NoError(t, file.Close())
			}
			f.start(t)
			var backend *sqlitevec.Backend
			var activeID, buildingID vector.GenerationID
			if tc.active || tc.building {
				fingerprint := startupTestFingerprint(t, f, nil)
				require.NoError(t, sqlitevec.RegisterExtension())
				var err error
				backend, err = sqlitevec.Open(f.ctx, sqlitevec.Options{Path: filepath.Join(f.cfg.Data.DataDir, "vectors.db"), MainPath: f.cfg.DatabaseDSN(), MainDB: f.store.DB(), Dimension: 384})
				require.NoError(t, err)
				defer func() { assert.NoError(t, backend.Close()) }()
				if tc.active {
					fp := fingerprint
					if tc.activeMismatch {
						fp = "different"
					}
					activeID, err = backend.CreateGeneration(f.ctx, "model", 384, fp)
					require.NoError(t, err)
					require.NoError(t, backend.ActivateGeneration(f.ctx, activeID, true))
				}
				if tc.building {
					fp := fingerprint
					if tc.buildingMismatch {
						fp = "different"
					}
					buildingID, err = backend.CreateGeneration(f.ctx, "model", 384, fp)
					require.NoError(t, err)
				}
			}
			f.controller.choice = func() (bool, error) { return tc.choice, nil }
			f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
				if tc.missing {
					return embedlocal.Status{DownloadBytes: 1}, nil
				}
				return embedlocal.Status{}, nil
			}
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			switch tc.name {
			case "initialization":
				f.server.SetVectorInitError(errors.New(tc.detail))
			case "transport":
				endpoint := localEmbeddingEndpoint
				calls := 0
				localEmbeddingEndpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
					calls++
					if calls > 1 {
						return "", errors.New(tc.detail)
					}
					return endpoint(ctx, opts)
				}
			}
			before, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
			if tc.detail != "" {
				require.ErrorContains(t, err, tc.detail)
				if tc.name == "transport" {
					require.ErrorContains(t, err, "resolve local embeddings")
				}
			} else if tc.activeMismatch || tc.buildingMismatch {
				require.ErrorContains(t, err, "different model")
				assert.False(t, f.scheduler.IsJobScheduled(jobctx.ScheduledEmbeddingLabel))
				active, err := backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.Equal(t, activeID, active.ID)
				building, err := backend.BuildingGeneration(f.ctx)
				require.NoError(t, err)
				require.NotNil(t, building)
				assert.Equal(t, buildingID, building.ID)
			} else {
				require.NoError(t, err)
				if backend != nil {
					active, err := backend.ActiveGeneration(f.ctx)
					require.NoError(t, err)
					if tc.resumes {
						assert.Equal(t, buildingID, active.ID)
					} else {
						assert.Equal(t, activeID, active.ID)
					}
					assert.Positive(t, f.inputs.Load())
				} else if tc.wantBuild {
					require.NotNil(t, f.handle.vf)
					active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
					require.NoError(t, err)
					assert.Equal(t, f.handle.vf.Cfg.GenerationFingerprint(), active.Fingerprint)
					assert.Positive(t, f.inputs.Load())
				} else {
					assert.Nil(t, f.handle.vf)
				}
			}
			after, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, before, after)
			assert.Zero(t, f.installs)
		})
	}
}

func stockNomicFixture(t *testing.T) *localActivationFixture {
	t.Helper()
	f := newLocalActivationFixture(t, setupOllamaTextModel)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	edits := []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{
		"local_only": true, "endpoint": "", "document_prefix": setupOllamaDocPrefix,
		"query_prefix": setupOllamaQueryPrefix, "max_input_chars": setupOllamaMaxInput,
	}}}
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, edits)
	require.NoError(t, err)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	f.state.cfg = f.cfg
	f.start(t)
	return f
}

func TestLocalEmbeddingsStartFollowsNamedServer(t *testing.T) {
	const older, newer = "old-model:768:p1-111111:c1000:e1", "old-model:768:p999999-111111:c1000:e1"
	for _, tc := range []struct {
		name                                 string
		listed, choice, configured, matching bool
		active, building                     string
		wantErr                              string
	}{
		{name: "listed", listed: true, choice: true},
		{name: "own provider", listed: true, configured: true},
		{name: "matching active", listed: true, matching: true},
		{name: "rebuilds for its model", listed: true, active: older},
		{name: "retires an older unfinished build", listed: true, building: older},
		{name: "keeps a newer index", listed: true, active: newer, wantErr: "newer embedding policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			if tc.configured {
				file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				_, err = file.WriteString("\n[vector.embeddings]\nmodel = \"other\"\n")
				require.NoError(t, err)
				require.NoError(t, file.Close())
			}
			f.start(t)
			endpoint, err := localEmbeddingEndpoint(f.ctx, embedlocal.Options{SkipOllama: true})
			require.NoError(t, err)
			recorded := endpoint
			if tc.matching {
				// Kit records a server by its root URL.
				recorded = strings.TrimSuffix(endpoint, "/v1") + "/"
			}
			named := embedlocal.Server{URL: recorded, Model: "shared-model", Dimensions: 768, Apps: []string{sharedServerApp}}
			if tc.matching {
				tc.active = startupTestFingerprint(t, f, &named)
			}
			f.controller.choice = func() (bool, error) { return tc.choice, nil }
			f.controller.serverFor = func(app string) (embedlocal.Server, bool, error) {
				return named, tc.listed && app == sharedServerApp, nil
			}
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			var oldID vector.GenerationID
			if tc.active != "" || tc.building != "" {
				require.NoError(t, sqlitevec.RegisterExtension())
				backend, err := sqlitevec.Open(f.ctx, sqlitevec.Options{Path: filepath.Join(f.cfg.Data.DataDir, "vectors.db"), MainPath: f.cfg.DatabaseDSN(), MainDB: f.store.DB(), Dimension: 768})
				require.NoError(t, err)
				oldID, err = backend.CreateGeneration(f.ctx, "old-model", 768, tc.active+tc.building)
				require.NoError(t, err)
				if tc.active != "" {
					require.NoError(t, backend.ActivateGeneration(f.ctx, oldID, true))
				}
				require.NoError(t, backend.Close())
			}
			before, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)

			err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.Equal(t, oldID, active.ID)
				assert.Equal(t, tc.active, active.Fingerprint)
				return
			}
			require.NoError(t, err)
			if tc.configured {
				assert.Nil(t, f.handle.vf)
				assert.Zero(t, f.inputs.Load())
				return
			}
			require.NotNil(t, f.handle.vf)
			assert.Equal(t, vector.APIFormatKit, f.handle.vf.Cfg.Embeddings.EffectiveAPIFormat())
			assert.Equal(t, endpoint, f.handle.vf.Cfg.Embeddings.Endpoint)
			assert.Equal(t, "shared-model", f.handle.vf.Cfg.Embeddings.Model)
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, f.handle.vf.Cfg.GenerationFingerprint(), active.Fingerprint)
			if tc.matching {
				assert.Equal(t, oldID, active.ID)
			} else {
				assert.NotEqual(t, oldID, active.ID)
			}
			building, err := f.handle.vf.Backend.BuildingGeneration(f.ctx)
			require.NoError(t, err)
			assert.Nil(t, building)
			assert.Positive(t, f.kitInputs.Load())
			assert.Equal(t, f.inputs.Load(), f.kitInputs.Load())
			host := strings.TrimSuffix(strings.TrimPrefix(recorded, "http://"), "/")
			status, err := f.controller.Inspect(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, "server", status.Provider)
			assert.Equal(t, host, status.Server)
			assert.Zero(t, f.installs)
			if !tc.choice {
				return
			}
			// A named server wins over the built-in choice and leaves config alone.
			after, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, before, after)

			// The running daemon keeps its server until restart.
			named.URL = "http://127.0.0.1:9/v1"
			status, err = f.controller.Inspect(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, "server", status.Provider)
			assert.Equal(t, host, status.Server)
		})
	}
}

func TestPlanTextSearchNamedServerFingerprintsDestination(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	plan := func(url string) *vector.Config {
		t.Helper()
		lane := planTextSearch(f.cfg, setupDetection{backend: "sqlite-vec", server: &embedlocal.Server{URL: url, Model: "shared-model", Dimensions: 768}})
		candidate, err := config.PreviewConfigTableEdits(snapshot, lane.edits)
		require.NoError(t, err)
		next, err := f.cfg.ReloadConfigFile(candidate)
		require.NoError(t, err)
		return &next.Vector
	}
	for recorded, want := range map[string]string{
		"http://127.0.0.1:4600":                     "http://127.0.0.1:4600/v1",
		"http://127.0.0.1:4600/":                    "http://127.0.0.1:4600/v1",
		"http://127.0.0.1:4600/v1":                  "http://127.0.0.1:4600/v1",
		"http://127.0.0.1:4600/api/v1/servers/acme": "http://127.0.0.1:4600/api/v1/servers/acme",
		"http://127.0.0.1:4600/team-a/":             "http://127.0.0.1:4600/team-a",
	} {
		assert.Equal(t, want, plan(recorded).Embeddings.Endpoint, recorded)
	}
	assert.NotEqual(t, plan("http://127.0.0.1:4600/v1").GenerationFingerprint(), plan("http://127.0.0.1:4601/v1").GenerationFingerprint())
}

type migrationTestRunner struct {
	run    api.CLIRunner
	before func(context.Context)
	after  func() error
}

func (r migrationTestRunner) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	r.before(ctx)
	if err := r.run.RunCLICommand(ctx, req, emit); err != nil {
		return err
	}
	return r.after()
}

func TestNomicSearchDuringGraniteMigration(t *testing.T) {
	f := stockNomicFixture(t)
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "second", "Pear", "A pear orchard.")
	require.NoError(t, err)
	dir, err := localEmbeddingsDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0700))
	ping := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: "1"}))
	t.Cleanup(ping.Close)
	ep, err := daemon.ParseEndpoint(ping.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, "1", ep))
	require.NoError(t, err)
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		_ = writeFakeEmbeddingResponse(w, len(body.Input), 384)
	}))
	t.Cleanup(replacement.Close)
	oldStop, oldInspect, oldEndpoint := stopLocalEmbeddingServer, inspectLocalEmbeddingInstallation, localEmbeddingEndpoint
	t.Cleanup(func() {
		stopLocalEmbeddingServer, inspectLocalEmbeddingInstallation, localEmbeddingEndpoint = oldStop, oldInspect, oldEndpoint
	})
	stopped := false
	stopLocalEmbeddingServer = func(context.Context, string, int) error { stopped = true; f.endpoint.Close(); return nil }
	inspectLocalEmbeddingInstallation = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return replacement.URL + "/v1", nil }
	f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{DataDir: dir, Executable: "installed"}, nil
	}
	started := make(chan context.Context, 1)
	release := make(chan struct{}, 1)
	done := make(chan error, 1)
	t.Cleanup(func() {
		select {
		case release <- struct{}{}:
		default:
		}
		select {
		case <-done:
		case <-time.After(time.Minute):
			assert.Fail(t, "migration did not stop")
		}
	})
	f.controller.runner = migrationTestRunner{
		run: &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate},
		before: func(ctx context.Context) {
			started <- ctx
			<-release
			file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = file.WriteString("\n[unrelated]\nvalue = \"saved\"\n")
			require.NoError(t, errors.Join(err, file.Close()))
		},
		after: func() error { return nil },
	}
	go func() { done <- f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}) }()
	var buildCtx context.Context
	select {
	case buildCtx = <-started:
	case <-time.After(time.Minute):
		require.FailNow(t, "migration did not start its build")
	}
	candidate, ok := api.PublishedVectorConfig(buildCtx)
	require.True(t, ok)
	assert.False(t, stopped, "the Nomic server should keep running during the build")
	assert.Equal(t, embedlocal.Granite30MModel, candidate.Embeddings.Model)
	assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
	current, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(current), setupOllamaTextModel)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
	release <- struct{}{}
	select {
	case err := <-done:
		done <- err
		require.NoError(t, err)
	case <-time.After(time.Minute):
		require.FailNow(t, "migration did not finish")
	}
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	current, err = os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(current), embedlocal.Granite30MModel)
	assert.Contains(t, string(current), "value = \"saved\"")
	results, _, err = f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
}

func TestGraniteMigrationPreservesConsentedPersonSearch(t *testing.T) {
	f := stockNomicFixture(t)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "people"}, Values: map[string]any{
		"enabled": true, "retention_posture": "zero_data_retention", "training_posture": "no_training",
	}}})
	require.NoError(t, err)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	configured, err := f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	profile, err := configured.Vector.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	_, err = f.store.EnsurePersonSemanticEmbeddingProfile(f.ctx, profile)
	require.NoError(t, err)
	_, _, err = f.store.GrantPersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	participant, err := f.store.EnsureParticipantByIdentifier("email", "person@example.test", "Synthetic Person")
	require.NoError(t, err)
	person, _, err := f.store.CreatePersonFromParticipantContext(f.ctx, participant)
	require.NoError(t, err)
	generation, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	_, err = f.handle.vf.Runner.RunOnce(f.ctx, generation.ID, testCLIEmbeddingPassScope())
	require.NoError(t, err)
	results, err := f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, person.ID, results[0].Person.ID)
	f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	results, err = f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, person.ID, results[0].Person.ID)
	assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
	_, err = f.store.RevokePersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	newProfile, err := f.handle.vf.Cfg.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	assert.NotEqual(t, profile.Fingerprint, newProfile.Fingerprint)
	active, err := f.store.HasActivePersonSemanticEmbeddingConsent(f.ctx, newProfile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
}

func TestGraniteMigrationPropagatesConsentLookupError(t *testing.T) {
	f := stockNomicFixture(t)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "people"}, Values: map[string]any{
		"enabled": true, "retention_posture": "zero_data_retention", "training_posture": "no_training",
	}}})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	require.ErrorIs(t, f.controller.Start(ctx, func(api.LocalEmbeddingsStatus) {}), context.Canceled)
	assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
}

func TestSearchWaitsForGraniteActivation(t *testing.T) {
	f := stockNomicFixture(t)
	runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	response := make(chan *httptest.ResponseRecorder, 1)
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		around := api.AroundActivation(ctx)
		return runner.RunCLICommand(api.WithAroundActivation(ctx, func(ctx context.Context, activate func() error) error {
			return around(ctx, func() error {
				if err := activate(); err != nil {
					return err
				}
				// Granite is active and the Nomic engine is still published.
				go func() {
					request := httptest.NewRequestWithContext(f.ctx, http.MethodGet, "/api/v1/search?q=orchard&mode=vector", nil)
					request.Header.Set("X-Api-Key", "owner")
					recorder := httptest.NewRecorder()
					f.server.Router().ServeHTTP(recorder, request)
					response <- recorder
				}()
				assert.Never(t, func() bool { return len(response) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
					"search did not wait for the switch")
				return nil
			})
		}), req, emit)
	})
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	select {
	case got := <-response:
		assert.Equal(t, http.StatusOK, got.Code, got.Body.String())
		assert.Contains(t, got.Body.String(), "Orchard")
	case <-time.After(time.Minute):
		require.FailNow(t, "search did not finish")
	}
}

func TestScheduledMaintenancePreservesPartialGraniteBuild(t *testing.T) {
	f := stockNomicFixture(t)
	backend := f.handle.vf.Backend
	active, err := backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	buildingID, err := backend.CreateGeneration(f.ctx, embedlocal.Granite30MModel, 384, "granite-candidate")
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(f.ctx, "UPDATE messages SET embed_gen = ? WHERE embed_gen = ?", buildingID, active.ID)
	require.NoError(t, err)
	_, _, err = testutil.CreateIndexedSourceMessage(f.ctx, f.store, "archive@example.test", "second", "New harvest", "Fresh pears arrived.")
	require.NoError(t, err)
	missing, err := f.store.MissingCount(f.ctx, int64(buildingID))
	require.NoError(t, err)
	require.EqualValues(t, 1, missing)
	job := newSchedulerEmbedJob(f.handle.vf, f.store, f.state.logger)
	job.BackstopInterval = -1
	require.NoError(t, job.Run(f.ctx))
	missing, err = f.store.MissingCount(f.ctx, int64(buildingID))
	require.NoError(t, err)
	assert.EqualValues(t, 1, missing)
	building, err := backend.BuildingGeneration(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, building)
	assert.Equal(t, buildingID, building.ID)
	current, err := backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, active.ID, current.ID)
}

type migrationRunnerFunc func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error

func (fn migrationRunnerFunc) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	return fn(ctx, req, emit)
}

func TestGraniteMigrationResumesAfterBuildFailure(t *testing.T) {
	for _, download := range []bool{true, false} {
		name := "build failure"
		if download {
			name = "download failure"
		}
		t.Run(name, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			failure := errors.New("migration interrupted")
			var buildingID vector.GenerationID
			if download {
				f.controller.choice = func() (bool, error) { return true, nil }
				f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					return embedlocal.Installation{}, failure
				}
			} else {
				f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
					cfg, ok := api.PublishedVectorConfig(ctx)
					require.True(t, ok)
					buildingID, err = f.handle.vf.Backend.CreateGeneration(ctx, cfg.Embeddings.Model, cfg.Embeddings.Dimension, cfg.GenerationFingerprint())
					require.NoError(t, err)
					return failure
				})
			}
			require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), failure)
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, old.ID, active.ID)
			assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
			before, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Contains(t, string(before), setupOllamaTextModel)
			if download {
				return
			}
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			active, err = f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, buildingID, active.ID)
			assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
		})
	}
}

func TestGraniteMigrationRecoversInterruptedActivation(t *testing.T) {
	for _, change := range []string{"resume", "changed settings", "intentional Granite"} {
		t.Run(change, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			f.controller.runner = migrationTestRunner{
				run:    &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate},
				before: func(context.Context) {},
				after:  func() error { return nil },
			}
			runner := f.controller.runner
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				around := api.AroundActivation(ctx)
				return runner.RunCLICommand(api.WithAroundActivation(ctx, func(ctx context.Context, _ func() error) error {
					return around(ctx, func() error { panic("interrupted") })
				}), req, emit)
			})
			func() {
				defer func() { assert.Equal(t, "interrupted", recover()) }()
				_ = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
			}()
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			pending, err := graniteMigrationPending(snapshot)
			require.NoError(t, err)
			require.True(t, pending)
			switch change {
			case "changed settings":
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "preprocess"}, Values: map[string]any{"strip_quotes": false}}})
				require.NoError(t, err)
			case "intentional Granite":
				require.NoError(t, clearGraniteMigration(f.cfg.ConfigFilePath(), snapshot))
			}
			f.controller.choice = func() (bool, error) { return false, nil }
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			if change == "resume" {
				// A restart loads the saved Granite settings; search must still
				// answer from the Nomic index before the migration runs again.
				f.handle.CloseFeatures(f.state.logger)
				snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				f.state.cfg, err = f.cfg.ReloadConfigFile(snapshot)
				require.NoError(t, err)
				require.Equal(t, embedlocal.Granite30MModel, f.state.cfg.Vector.Embeddings.Model)
				f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
				require.True(t, f.handle.WaitContext(t.Context()))
				f.controller.handle = f.handle
				assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
				results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
				require.NoError(t, err)
				assert.NotEmpty(t, results)
			}
			require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			if change == "resume" {
				assert.NotEqual(t, old.ID, active.ID)
				assert.Equal(t, embedlocal.Granite30MModel, active.Model)
				results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
				require.NoError(t, err)
				assert.NotEmpty(t, results)
			} else {
				assert.Equal(t, old.ID, active.ID)
			}
			snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			_, marker, err := graniteMigrationDigest(snapshot)
			require.NoError(t, err)
			assert.Empty(t, marker)
		})
	}
}

func TestGraniteMigrationRefusesNewerIndex(t *testing.T) {
	f := stockNomicFixture(t)
	backend := f.handle.vf.Backend
	id, err := backend.CreateGeneration(f.ctx, "newer", 768, "newer:768:p999-000000:c2000:e999")
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(f.ctx, id, true))
	before, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
	require.ErrorContains(t, err, "newer embedding policy")
	assert.Zero(t, f.installs)
	after, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
}

func TestGraniteMigrationRecoversAfterActivation(t *testing.T) {
	f := stockNomicFixture(t)
	info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	require.True(t, ok)
	next := f.cfg.Vector
	next.Embeddings.Model, next.Embeddings.Dimension = info.Name, info.Dimensions
	next.Embeddings.DocumentPrefix, next.Embeddings.QueryPrefix = info.DocumentPrefix, info.QueryPrefix
	next.Embeddings.MaxInputChars = info.MaxTokens - 2
	id, err := f.handle.vf.Backend.CreateGeneration(f.ctx, info.Name, info.Dimensions, next.GenerationFingerprint())
	require.NoError(t, err)
	require.NoError(t, f.handle.vf.Backend.ActivateGeneration(f.ctx, id, true))
	f.controller.runner = migrationRunnerFunc(func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error {
		require.FailNow(t, "active Granite generation must not be rebuilt")
		return nil
	})
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Zero(t, f.installs)
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	contents, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(contents), embedlocal.Granite30MModel)
}

func TestGraniteMigrationPreservesUnknownMarker(t *testing.T) {
	f := stockNomicFixture(t)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "granite_migration"}, Values: map[string]any{"version": 2, "settings": "future"}}})
	require.NoError(t, err)
	before, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
	require.ErrorContains(t, err, "unsupported Granite migration marker version")
	after, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestGraniteMigrationPublishesBeforeMarkerCleanup(t *testing.T) {
	f := stockNomicFixture(t)
	f.controller.runner = migrationTestRunner{
		run:    &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate},
		before: func(context.Context) {},
		after: func() error {
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			if err != nil {
				return err
			}
			_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "granite_migration"}, Values: map[string]any{"settings": "changed"}}})
			return err
		},
	}
	require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), config.ErrConfigConflict)
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
}

func TestGraniteMigrationLeavesOtherProvidersAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]any
	}{
		{"custom prefix", map[string]any{"query_prefix": "find: "}},
		{"custom window", map[string]any{"max_input_chars": 1000}},
		{"Ollama", map[string]any{"local_only": false, "endpoint": "http://127.0.0.1:11434/v1"}},
		{"OpenAI", map[string]any{"local_only": false, "endpoint": "https://api.openai.com/v1", "model": "text-embedding-3-small", "dimension": 1536}},
		{"Voyage", map[string]any{"local_only": false, "endpoint": "https://api.voyageai.com/v1", "model": "voyage-3", "dimension": 1024}},
		{"named server", map[string]any{"local_only": false, "endpoint": "https://example.test/v1", "model": "custom", "dimension": 768}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			f.controller.choice = func() (bool, error) { return true, nil }
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: tc.values}})
			require.NoError(t, err)
			before, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			after, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, before, after)
			now, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, active.ID, now.ID)
			assert.Zero(t, f.installs)
		})
	}
}

func TestGraniteMigrationRollback(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		active, cancel, activation bool
	}{
		{name: "build failure"},
		{name: "cancellation", cancel: true},
		{name: "activation failure", active: true, activation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			if !tc.active {
				require.NoError(t, f.handle.vf.Backend.RetireGeneration(f.ctx, old.ID, true))
			}
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			failure := errors.New("migration failed")
			if tc.cancel {
				failure = context.Canceled
			}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
				if tc.activation {
					require.ErrorIs(t, api.AroundActivation(ctx)(ctx, func() error { return failure }), failure)
				} else if !tc.cancel {
					assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
					contents, err := os.ReadFile(f.cfg.ConfigFilePath())
					require.NoError(t, err)
					assert.Contains(t, string(contents), embedlocal.Granite30MModel)
				}
				if tc.cancel {
					cancel()
				}
				file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				_, err = file.WriteString("\n[unrelated]\nvalue = \"saved\"\n")
				require.NoError(t, errors.Join(err, file.Close()))
				return failure
			})
			require.ErrorIs(t, f.controller.Start(ctx, func(api.LocalEmbeddingsStatus) {}), failure)
			contents, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Contains(t, string(contents), setupOllamaTextModel)
			assert.Contains(t, string(contents), "value = \"saved\"")
			if tc.activation {
				assert.NotContains(t, string(contents), embedlocal.Granite30MModel)
				active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.Equal(t, old.ID, active.ID)
				assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
				results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
				require.NoError(t, err)
				assert.NotEmpty(t, results)
				f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
				require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
				active, err = f.handle.vf.Backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.NotEqual(t, old.ID, active.ID)
				assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
			} else if !tc.cancel {
				called := false
				f.controller.runner = migrationRunnerFunc(func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error {
					called = true
					return failure
				})
				require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), failure)
				assert.True(t, called)
			}
		})
	}
}

func TestGraniteMigrationPreservesConcurrentEmbeddingConfig(t *testing.T) {
	f := stockNomicFixture(t)
	old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	var saved []byte
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"query_prefix": "user query: "}}})
		require.NoError(t, err)
		saved, err = os.ReadFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		return runner.RunCLICommand(ctx, req, emit)
	})
	err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
	require.ErrorIs(t, err, config.ErrConfigConflict)
	current, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, old.ID, current.ID, "the Nomic index should remain active")
	assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
	contents, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, saved, contents, "the user's saved configuration should remain untouched")
}

func TestGraniteMigrationRejectsConcurrentIndexingConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   []string
		values map[string]any
	}{
		{name: "preprocessing", path: []string{"vector", "preprocess"}, values: map[string]any{"strip_quotes": false}},
		{name: "scope", path: []string{"vector", "embed", "scope"}, values: map[string]any{"message_types": []string{"email"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: tc.path, Values: tc.values}})
				require.NoError(t, err)
				return runner.RunCLICommand(ctx, req, emit)
			})
			require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), config.ErrConfigConflict)
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, old.ID, active.ID)
			assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
		})
	}
}

func TestGraniteMigrationRollbackPreservesConcurrentEmbeddingConfig(t *testing.T) {
	f := stockNomicFixture(t)
	old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.handle.vf.Backend.RetireGeneration(f.ctx, old.ID, true))
	failure := errors.New("migration failed")
	f.controller.runner = migrationRunnerFunc(func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error {
		snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"query_prefix": "user query: "}}})
		require.NoError(t, err)
		return failure
	})
	err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, err, config.ErrConfigConflict)
	contents, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(contents), "user query: ")
	assert.Contains(t, string(contents), embedlocal.Granite30MModel)
}

func TestGraniteMigrationPreservesScopedRebuild(t *testing.T) {
	for _, duringInstall := range []bool{false, true} {
		name := "before startup"
		if duringInstall {
			name = "during installation"
		}
		t.Run(name, func(t *testing.T) {
			f := stockNomicFixture(t)
			backend := f.handle.vf.Backend
			old, err := backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			var id vector.GenerationID
			create := func(ctx context.Context) {
				scoped := f.handle.vf.Cfg
				scoped.Embed.Scope.SourceIDs = []int64{123}
				id, err = backend.CreateGeneration(ctx, scoped.Embeddings.Model, scoped.Embeddings.Dimension, scoped.GenerationFingerprint())
				require.NoError(t, err)
			}
			if duringInstall {
				f.controller.install = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
					create(ctx)
					return embedlocal.Installation{}, nil
				}
			} else {
				create(f.ctx)
			}
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			require.ErrorContains(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), "custom index build")
			if !duringInstall {
				assert.Zero(t, f.installs)
			}
			building, err := backend.BuildingGeneration(f.ctx)
			require.NoError(t, err)
			require.NotNil(t, building)
			assert.Equal(t, id, building.ID)
			active, err := backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, old.ID, active.ID)
			assert.Equal(t, setupOllamaTextModel, f.handle.vf.Cfg.Embeddings.Model)
			results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
			require.NoError(t, err)
			assert.NotEmpty(t, results)
		})
	}
}

func TestLocalEmbeddingsDirFollowsRunningServers(t *testing.T) {
	serve := func(t *testing.T, dir, version string) *httptest.Server {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0700))
		ping := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: version}))
		t.Cleanup(ping.Close)
		ep, err := daemon.ParseEndpoint(ping.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
		require.NoError(t, err)
		_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, version, ep))
		require.NoError(t, err)
		return ping
	}
	for _, tc := range []struct {
		name, model string
		shared, own string
		wantOwn     bool
	}{
		{name: "nothing running", model: embedlocal.Granite30MModel},
		{name: "old server shared", model: embedlocal.Granite30MModel, shared: "1", wantOwn: true},
		{name: "Granite running after the old server left", model: embedlocal.Granite30MModel, own: embedlocal.Version, wantOwn: true},
		{name: "current server shared", model: embedlocal.Granite30MModel, shared: embedlocal.Version},
		{name: "Nomic keeps the shared folder", model: embedlocal.TextModel, shared: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := t.TempDir()
			old := localEmbeddingsDir
			localEmbeddingsDir = func() (string, error) { return shared, nil }
			t.Cleanup(func() { localEmbeddingsDir = old })
			if tc.shared != "" {
				serve(t, shared, tc.shared)
			}
			if tc.own != "" {
				serve(t, filepath.Join(shared, "granite"), tc.own)
			}
			got, err := localEmbeddingsDirFor(t.Context(), tc.model)
			require.NoError(t, err)
			want := shared
			if tc.wantOwn {
				want = filepath.Join(shared, "granite")
			}
			assert.Equal(t, want, got)
		})
	}
	t.Run("installation survives restart", func(t *testing.T) {
		f := stockNomicFixture(t)
		shared, err := localEmbeddingsDir()
		require.NoError(t, err)
		oldServer := serve(t, shared, "1")
		var installed string
		f.controller.install = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			installed = opts.DataDir
			bundle := filepath.Join(installed, "bin", "v0.48.2-face.7")
			if err := os.MkdirAll(bundle, 0o700); err != nil {
				return embedlocal.Installation{}, err
			}
			files := []string{"kennembed", "libonnxruntime.so.1.23.2"}
			switch runtime.GOOS {
			case "darwin":
				files = []string{"kennembed", "libonnxruntime.1.23.2.dylib"}
			case "windows":
				files = []string{"kennembed.exe", "onnxruntime.dll", "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll"}
			}
			for _, name := range files {
				if err := os.WriteFile(filepath.Join(bundle, name), []byte("fixture"), 0o700); err != nil {
					return embedlocal.Installation{}, err
				}
			}
			return embedlocal.Installation{DataDir: installed}, nil
		}
		f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
		require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
		require.Equal(t, filepath.Join(shared, "granite"), installed)
		require.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
		status, err := embedlocal.Inspect(f.ctx, embedlocal.Options{DataDir: installed, Model: embedlocal.Granite30MModel, SkipOllama: true})
		require.NoError(t, err)
		require.Zero(t, status.DownloadBytes)

		// A computer restart ends both servers but leaves their installation files.
		oldServer.Close()
		f.endpoint.Close()
		dir, err := localEmbeddingsDirFor(f.ctx, embedlocal.Granite30MModel)
		require.NoError(t, err)
		assert.Equal(t, installed, dir, "startup should reuse the Granite installation")
	})
}
