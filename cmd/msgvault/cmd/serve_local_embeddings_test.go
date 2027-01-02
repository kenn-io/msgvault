//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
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
	"go.kenn.io/msgvault/internal/vector/visual"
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
	blockSecond   chan struct{}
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

// orchardArchive holds one indexed message to embed.
var orchardArchive = seededArchive{seed: func(t *testing.T, st *store.Store) {
	t.Helper()
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "first", "Orchard", "The orchard has apples.")
	require.NoError(t, err)
}}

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
			Input      []string         `json:"input"`
			Inputs     []map[string]any `json:"inputs"`
			Model      string           `json:"model"`
			Dimensions int              `json:"dimensions"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			http.Error(w, "invalid embedding request", http.StatusBadRequest)
			return
		}
		count := len(body.Input) + len(body.Inputs)
		if kit {
			f.kitInputs.Add(int32(count))
		}
		if f.inputs.Add(int32(count)) == 2 && f.blockSecond != nil {
			close(f.blockSecond)
			<-r.Context().Done()
			return
		}
		dimension := 768
		if body.Dimensions > 0 {
			dimension = body.Dimensions
		} else if info, ok := embedlocal.TextInfoFor(body.Model); ok {
			dimension = info.Dimensions
		} else if body.Model == setupOllamaTextModel {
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
	content := "[data]\ndata_dir = " + strconv.Quote(dir) + "\n"
	if model != "" {
		content = "[data]\ndata_dir = " + strconv.Quote(dir) + "\n[vector]\nenabled = true\n[vector.embeddings]\nmodel = " + strconv.Quote(model) + "\ndimension = 768\nendpoint = " + strconv.Quote(endpoint.URL+"/v1") + "\ndocument_prefix = \"document: \"\nquery_prefix = \"query: \"\nmax_input_chars = 1000\n"
	}
	content += "\n[vector.multimodal]\nenabled = false\n"
	content += "\n[chat]\nserver = " + strconv.Quote(endpoint.URL) + "\n"
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	f.cfg, err = config.LoadConfigFile(snapshot, dir)
	require.NoError(t, err)
	f.cfg.Server.APIKey = "owner"
	f.store = orchardArchive.open(t, f.cfg.DatabaseDSN())
	f.initDaemon(t)
	t.Cleanup(func() {
		<-f.scheduler.Stop().Done()
		_ = f.server.Shutdown(context.WithoutCancel(t.Context()))
		if f.handle != nil {
			f.handle.CloseFeatures(f.state.logger)
		}
	})
	return f
}

func (f *localActivationFixture) initDaemon(t *testing.T) {
	t.Helper()
	f.state = &invocation{cfg: f.cfg, logger: testDiscardLogger()}
	f.ctx = withInvocation(t.Context(), f.state)
	f.scheduler = scheduler.New(nil)
	gate := api.NewSerialOperationGate()
	f.runner = &localBuildTestRunner{adapter: &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: gate, embeddingsScheduler: f.scheduler}}
	f.server = api.NewServerWithOptions(api.ServerOptions{OperationGate: gate, Config: f.cfg, Store: &storeAPIAdapter{store: f.store, config: f.cfg}, OperationHistoryReader: &storeAPIAdapter{store: f.store, config: f.cfg}, Logger: f.state.logger, VectorCfg: f.cfg.Vector})
	f.controller = &localEmbeddingsController{gate: gate, state: f.state, store: f.store, dbPath: f.cfg.DatabaseDSN(), server: f.server, scheduler: f.scheduler, runner: f.runner,
		inspect: func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
			return embedlocal.Status{DownloadBytes: 290000000}, nil
		},
		install: func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			f.installs++
			return embedlocal.Installation{DataDir: f.cfg.HomeDir}, nil
		},
		serverFor: func(string) (embedlocal.Server, bool, error) { return embedlocal.Server{}, false, nil },
	}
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
			f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": enabled}}, {Path: []string{"vector", "embeddings"}, Values: map[string]any{"local_only": true, "endpoint": ""}}})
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
					if tc.catalog == "" {
						f.runner.buildErr = errors.New("stop before contacting the remote provider")
					} else {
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
				if f.runner.buildErr != nil {
					require.ErrorIs(err, f.runner.buildErr)
					before = bytes.Replace(before, []byte("[vector]\nenabled = false"), []byte("[vector]\nenabled = true"), 1)
				} else if tc.wantError != "" {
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
				f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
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
				require.ErrorContains(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}), "unknown or newer embedding policy")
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
		name, wantError, suffix, wantMode string
		wantConflict                      bool
		arrange                           func(*testing.T, *localActivationFixture, []byte)
	}{
		{
			name: "download", wantError: "connection interrupted", wantMode: "full_text",
			arrange: func(_ *testing.T, f *localActivationFixture, _ []byte) {
				f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					return embedlocal.Installation{}, errors.New("connection interrupted")
				}
			},
		},
		{
			name: "config conflict", wantError: "Settings changed during setup. Turn on to retry.",
			wantConflict: true, suffix: "\n[web]\ndefault_search_mode = \"hybrid\"\n", wantMode: "hybrid",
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
			name: "endpoint gone", wantError: "local server unavailable", wantMode: "full_text",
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
			require.Equal(tc.wantMode, loaded.Web.DefaultSearchMode)
			require.True(loaded.Vector.Embeddings.LocalOnly)
		})
	}
}

func (f *localActivationFixture) editConfig(t *testing.T, edits []config.TableEdit) config.ConfigFile {
	t.Helper()
	path := f.cfg.ConfigFilePath()
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	written, err := config.EditConfigTables(path, snapshot.ETag, edits)
	require.NoError(t, err)
	return written
}

func (f *localActivationFixture) useBuiltin(t *testing.T) {
	t.Helper()
	f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"local_only": true, "endpoint": ""}}})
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
		assert.True(t, opts.SkipGPUPacks)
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
			f.editConfig(t, []config.TableEdit{edit})
			require.NoError(f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 10})
			require.NoError(err, "activation must publish the same text settings used by its index build")
			require.Len(results, 1)
			assert.Equal(t, wantID, results[0].MessageID)
		})
	}
}

func TestLocalEmbeddingsOllamaGranitePreference(t *testing.T) {
	for _, tc := range []struct{ name, catalog, provider, model string }{
		{"30m", `{"models":[{"name":"granite-embedding:30m"}]}`, "ollama", "granite-embedding:30m"},
		{"latest", `{"models":[{"name":"granite-embedding:latest"}]}`, "", embedlocal.Granite30MModel},
		{"nomic", `{"models":[{"name":"nomic-embed-text:latest"}]}`, "", embedlocal.Granite30MModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			f.ollamaTags = true
			f.ollamaCatalog = tc.catalog
			if tc.provider == "" {
				localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
					if !opts.SkipOllama {
						return "", embedlocal.ErrNotFound
					}
					return f.endpoint.URL + "/v1", nil
				}
			}
			f.start(t)
			status, err := f.controller.Inspect(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.provider, status.Provider)
			require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			saved, err := f.cfg.ReloadConfigFile(snapshot)
			require.NoError(t, err)
			assert.Equal(t, tc.model, saved.Vector.Embeddings.Model)
			if tc.provider == "ollama" {
				assert.Equal(t, f.cfg.Chat.Server+"/v1", saved.Vector.Embeddings.Endpoint)
				assert.False(t, saved.Vector.Embeddings.LocalOnly)
			} else {
				assert.Empty(t, saved.Vector.Embeddings.Endpoint)
				assert.True(t, saved.Vector.Embeddings.LocalOnly)
			}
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
	written := f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"model": "pending-model"}}})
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
	f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.NotNil(t, f.handle.vf)
	assert.True(t, f.handle.vf.Cfg.Embeddings.LocalOnly)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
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
		written := f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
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
		f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": false}}})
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
	written := f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"model": "pending-model"}}})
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

func TestLocalEmbeddingsStartWaitsForPolicy(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	f.start(t)
	f.controller.choice = func() (bool, error) { return true, nil }
	f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{Installed: true}, nil
	}
	ready := make(chan struct{})
	f.controller.policyReady = ready
	report := func(api.LocalEmbeddingsStatus) {}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	require.ErrorIs(t, f.controller.Start(ctx, report), context.Canceled)
	require.Empty(t, f.runner.calls)

	done := make(chan error, 1)
	go func() { done <- f.controller.Start(f.ctx, report) }()
	select {
	case ready <- struct{}{}:
	case err := <-done:
		require.FailNowf(t, "startup returned before policy was ready", "%v", err)
	}
	require.NoError(t, <-done)
	assert.Positive(t, f.inputs.Load())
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
				// An installed server can still offer an optional upgrade.
				return embedlocal.Status{Installed: !tc.missing, DownloadBytes: 1}, nil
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
	f := newLocalActivationFixture(t, setupNomicTextModel)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	edits := []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{
		"local_only": true, "endpoint": "", "document_prefix": setupNomicDocPrefix,
		"query_prefix": setupNomicQueryPrefix, "max_input_chars": setupNomicMaxInput,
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
		name                                         string
		model                                        string
		dimensions                                   int
		listed, choice, configured, matching, turnOn bool
		savedBatchSize                               int
		active, building                             string
		wantErr                                      string
	}{
		{name: "turn on", listed: true, turnOn: true},
		{name: "Nemotron saved batch size", listed: true, model: embedlocal.Nemotron35Embed8BModel, dimensions: 4096, savedBatchSize: 2},
		{name: "Nemotron reduced width", listed: true, model: embedlocal.Nemotron35Embed8BModel, dimensions: 1024},
		{name: "listed", listed: true, choice: true},
		{name: "own provider", listed: true, configured: true},
		{name: "matching active", listed: true, matching: true},
		{name: "rebuilds for its model", listed: true, active: older},
		{name: "retires an older unfinished build", listed: true, building: older},
		{name: "keeps a newer index", listed: true, active: newer, wantErr: "newer embedding policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalActivationFixture(t, "")
			if tc.configured || tc.savedBatchSize != 0 {
				file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				setting := `model = "other"`
				if tc.savedBatchSize != 0 {
					setting = "batch_size = " + strconv.Itoa(tc.savedBatchSize)
				}
				_, err = file.WriteString("\n[vector.embeddings]\n" + setting + "\n")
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
			if tc.model == "" {
				tc.model, tc.dimensions = "shared-model", 768
			}
			named := embedlocal.Server{URL: recorded, Model: tc.model, Dimensions: tc.dimensions, Apps: []string{sharedServerApp}}
			if tc.matching {
				tc.active = startupTestFingerprint(t, f, &named)
			}
			f.controller.choice = func() (bool, error) { return tc.choice, nil }
			f.controller.serverFor = func(app string) (embedlocal.Server, bool, error) {
				return named, tc.listed && app == sharedServerApp, nil
			}
			runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			f.controller.runner = runner
			if tc.turnOn {
				f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
					assert.NotNil(t, f.handle.vf)
					statusReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/embeddings/status", nil)
					statusReq.Header.Set("Authorization", "Bearer owner")
					statusReq.RemoteAddr = "127.0.0.1:1234"
					statusResp := httptest.NewRecorder()
					f.server.Router().ServeHTTP(statusResp, statusReq)
					assert.Equal(t, http.StatusOK, statusResp.Code, statusResp.Body.String())
					return runner.RunCLICommand(ctx, req, emit)
				})
			}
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

			if tc.turnOn {
				err = f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {})
			} else {
				err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
			}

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
			e := f.handle.vf.Cfg.Embeddings
			assert.Equal(t, tc.model, e.Model)
			if tc.model == embedlocal.Nemotron35Embed8BModel {
				if tc.savedBatchSize != 0 {
					assert.Equal(t, tc.savedBatchSize, e.BatchSize)
				} else {
					assert.Equal(t, 8, e.BatchSize)
				}
			}
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, tc.dimensions, active.Dimension)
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
			after, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, before, after)

			if !tc.choice {
				return
			}
			// The running daemon keeps its server until restart.
			named.URL = "http://127.0.0.1:9/v1"
			status, err = f.controller.Inspect(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, "server", status.Provider)
			assert.Equal(t, host, status.Server)
		})
	}
}

func TestLocalEmbeddingsStartRespectsDisableDuringModelInspection(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	f.start(t)
	f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	f.controller.choice = func() (bool, error) { return true, nil }
	path := f.cfg.ConfigFilePath()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	inspected := false
	f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		inspected = true
		return embedlocal.Status{Installed: true}, os.WriteFile(path, append(content, "\n[vector]\nenabled = false\n"...), 0o600)
	}

	assert.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.True(t, inspected)
	assert.True(t, f.handle.vf == nil || !f.handle.vf.Cfg.Enabled, "startup published search after it was disabled")
	assert.Zero(t, f.inputs.Load())
}

func TestLocalEmbeddingsStartRespectsExplicitVectorEnabled(t *testing.T) {
	patchConfig := func(t *testing.T, f *localActivationFixture, snippet string) {
		t.Helper()
		existing, err := os.ReadFile(f.cfg.ConfigFilePath())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(f.cfg.ConfigFilePath(), append(existing, snippet...), 0o600))
	}
	for _, tc := range []struct {
		name, model, snippet, wantModel                  string
		listed, raceSet, removeFile, manual, wantEnabled bool
		wantShared                                       bool
	}{
		{name: "table false with shared server", snippet: "\n[vector]\nenabled = false\n", listed: true, wantShared: true},
		{name: "disabled Ollama Nomic with shared server", listed: true, snippet: `
[vector]
enabled = false
[vector.embeddings]
endpoint = "http://localhost:11434/v1"
model = "nomic-embed-text"
dimension = 768
document_prefix = "search_document: "
query_prefix = "search_query: "
max_input_chars = 2000
`},
		{name: "table false with shared built-in choice", snippet: "\n[vector]\nenabled = false\n"},
		{name: "concurrent false during shared lookup", snippet: "\n[vector]\nenabled = false\n", listed: true, raceSet: true, wantShared: true},
		// Turning on must rewrite the key as the owner spelled it.
		{name: "manual Turn on builtin after mixed-case false", snippet: "\n[vector]\nEnabled = false\n", manual: true, wantEnabled: true},
		{name: "manual Turn on builtin after explicit false", snippet: "\n[vector]\nenabled = false\n", manual: true, wantEnabled: true},
		{name: "manual Turn on shared server after explicit false", snippet: "\n[vector]\nenabled = false\n", listed: true, manual: true, wantEnabled: true, wantShared: true, wantModel: "shared-model"},
		{name: "manual Turn on shared server after mixed-case false", snippet: "\n[vector]\nEnabled = false\n", listed: true, manual: true, wantEnabled: true, wantShared: true, wantModel: "shared-model"},
		{name: "explicit true keeps own provider", model: "custom-model", listed: true, wantEnabled: true, wantModel: "custom-model"},
		{name: "unset vector table follows shared server", snippet: "\n[vector]\nbackend = \"sqlite-vec\"\n", listed: true, wantEnabled: true, wantShared: true, wantModel: "shared-model"},
		{name: "missing config file follows shared server", listed: true, removeFile: true, wantEnabled: true, wantShared: true, wantModel: "shared-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newLocalActivationFixture(t, tc.model)
			if tc.removeFile {
				require.NoError(os.Remove(f.cfg.ConfigFilePath()))
				f.controller.openers = []visual.StreamOpener{vectorInitVisualOpener{}}
			} else if tc.snippet != "" && !tc.raceSet {
				patchConfig(t, f, tc.snippet)
			}
			f.start(t)
			if !tc.manual || tc.listed {
				endpoint, err := localEmbeddingEndpoint(f.ctx, embedlocal.Options{SkipOllama: true})
				require.NoError(err)
				named := embedlocal.Server{URL: endpoint, Model: "shared-model", Dimensions: 768, Apps: []string{sharedServerApp}}
				patchOnLookup := tc.raceSet
				f.controller.serverFor = func(app string) (embedlocal.Server, bool, error) {
					if patchOnLookup {
						patchConfig(t, f, tc.snippet)
						patchOnLookup = false
					}
					return named, tc.listed && app == sharedServerApp, nil
				}
				f.controller.choice = func() (bool, error) { return true, nil }
				if !tc.manual {
					f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
						return embedlocal.Status{Installed: true}, nil
					}
				}
				f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			}
			before, _ := os.ReadFile(f.cfg.ConfigFilePath())
			run := f.controller.Start
			if tc.manual {
				if tc.wantShared {
					status, err := f.controller.Inspect(f.ctx)
					require.NoError(err)
					assert.False(status.Enabled)
					assert.Equal("server", status.Provider)
					assert.Equal(strings.TrimPrefix(f.endpoint.URL, "http://")+"/v1", status.Server)
					assert.Zero(status.DownloadBytes)
					assert.Zero(f.inputs.Load())
				}
				run = f.controller.Enable
			}
			require.NoError(run(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			if !tc.wantEnabled {
				assert.Nil(f.handle.vf)
				assert.Zero(f.inputs.Load())
				status, err := f.controller.Inspect(f.ctx)
				require.NoError(err)
				assert.False(status.Enabled)
				if tc.wantShared {
					assert.Equal(strings.TrimPrefix(f.endpoint.URL, "http://")+"/v1", status.Server)
				} else {
					assert.Empty(status.Server)
				}
				for _, mode := range []string{"vector", "hybrid"} {
					req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=orchard&mode="+mode, nil)
					req.Header.Set("Authorization", "Bearer owner")
					req.RemoteAddr = "127.0.0.1:1234"
					rec := httptest.NewRecorder()
					f.server.Router().ServeHTTP(rec, req)
					assert.Equal(http.StatusServiceUnavailable, rec.Code, rec.Body.String())
					assert.Contains(rec.Body.String(), "vector_not_enabled")
				}
				if !tc.raceSet {
					after, err := os.ReadFile(f.cfg.ConfigFilePath())
					require.NoError(err)
					assert.Equal(before, after)
				}
				return
			}
			require.NotNil(f.handle.vf)
			assert.True(f.handle.vf.Cfg.Enabled)
			if tc.wantModel != "" {
				assert.Equal(tc.wantModel, f.handle.vf.Cfg.Embeddings.Model)
			}
			if tc.wantShared {
				assert.Equal(vector.APIFormatKit, f.handle.vf.Cfg.Embeddings.EffectiveAPIFormat())
				assert.Positive(f.kitInputs.Load())
			} else if tc.model != "" {
				assert.Equal(vector.APIFormatOpenAI, f.handle.vf.Cfg.Embeddings.EffectiveAPIFormat())
				assert.Zero(f.kitInputs.Load())
			}
			if tc.manual {
				snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
				require.NoError(err)
				saved, err := f.cfg.ReloadConfigFile(snapshot)
				require.NoError(err)
				assert.False(saved.Vector.ExplicitlyDisabled(), "the next start follows it too")
				assert.Equal(!tc.wantShared, saved.Vector.Enabled)
			}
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

	nemotron := func(url string) *vector.Config {
		t.Helper()
		plan := planSetupProviders(f.cfg, setupDetection{}, setupProvidersOptions{embeddingServer: url, embeddingModel: embedlocal.Nemotron35Embed8BModel, embeddingDimensions: 4096}, time.Now())
		require.Len(t, plan.Lanes, 1)
		assert.Equal(t, planActionEnable, plan.Lanes[0].Action)
		assert.Empty(t, plan.Lanes[0].edits)
		edit := config.ServerRecipeEdit(nemotronRecipe(f.cfg.Vector.Embeddings, plan.server))
		values := edit.Values
		assert.Equal(t, 4096, values["dimension"])
		assert.Equal(t, "passage: ", values["document_prefix"])
		assert.Equal(t, "query: ", values["query_prefix"])
		candidate, err := config.PreviewConfigTableEdits(snapshot, []config.TableEdit{edit})
		require.NoError(t, err)
		next, err := f.cfg.ReloadConfigFile(candidate)
		require.NoError(t, err)
		return &next.Vector
	}
	first := nemotron("http://127.0.0.1:4600")
	assert.Equal(t, "http://127.0.0.1:4600/v1", first.Embeddings.Endpoint)
	assert.Equal(t, first.GenerationFingerprint(), nemotron("http://127.0.0.1:4600/v1").GenerationFingerprint())
	assert.NotEqual(t, first.GenerationFingerprint(), nemotron("http://127.0.0.1:4601/v1").GenerationFingerprint())
}

func TestNomicSearchDuringGraniteMigration(t *testing.T) {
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
	profile, err := configured.Vector.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	_, err = f.store.EnsurePersonSemanticEmbeddingProfile(f.ctx, profile)
	require.NoError(t, err)
	_, _, err = f.store.GrantPersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	require.NoError(t, carryLocalPersonConsent(f.ctx, f.store, configured.Vector))
	f.handle.CloseFeatures(f.state.logger)
	f.cfg = configured
	f.state.cfg = configured
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	participantID, err := f.store.EnsureParticipantByIdentifier("email", "person@example.test", "Synthetic Person")
	require.NoError(t, err)
	person, _, err := f.store.CreatePersonFromParticipantContext(f.ctx, participantID)
	require.NoError(t, err)
	generation, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	_, err = f.handle.vf.Runner.RunOnce(f.ctx, generation.ID, testCLIEmbeddingPassScope())
	require.NoError(t, err)
	assertPersonSearch := func() {
		t.Helper()
		people, err := f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
		require.NoError(t, err)
		require.Len(t, people, 1)
		assert.Equal(t, person.ID, people[0].Person.ID)
	}
	dir, err := localEmbeddingsDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0700))
	ping := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: "1"}))
	t.Cleanup(ping.Close)
	ep, err := daemon.ParseEndpoint(ping.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, "1", ep))
	require.NoError(t, err)
	oldStop, oldInspect, oldEndpoint := stopLocalEmbeddingServer, inspectLocalEmbeddingInstallation, localEmbeddingEndpoint
	t.Cleanup(func() {
		stopLocalEmbeddingServer, inspectLocalEmbeddingInstallation, localEmbeddingEndpoint = oldStop, oldInspect, oldEndpoint
	})
	stopped := false
	stopLocalEmbeddingServer = func(context.Context, string, int) error { stopped = true; return nil }
	inspectLocalEmbeddingInstallation = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{DownloadBytes: 1}, nil
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return f.endpoint.URL + "/v1", nil }
	var installOpts embedlocal.InstallOptions
	f.controller.install = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		installOpts = opts
		return embedlocal.Installation{DataDir: dir, Executable: "installed"}, nil
	}
	started := make(chan context.Context, 1)
	release := make(chan struct{}, 1)
	done := make(chan struct{})
	var startErr error
	t.Cleanup(func() {
		select {
		case release <- struct{}{}:
		default:
		}
		<-done
	})
	runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		started <- ctx
		<-release
		file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = file.WriteString("\n[unrelated]\nvalue = \"saved\"\n")
		require.NoError(t, errors.Join(err, file.Close()))
		return runner.RunCLICommand(ctx, req, emit)
	})
	go func() {
		defer close(done)
		startErr = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
	}()
	var buildCtx context.Context
	select {
	case buildCtx = <-started:
	case <-done:
		require.FailNow(t, "migration returned before its build", "error: %v", startErr)
	}
	candidate, ok := api.PublishedVectorConfig(buildCtx)
	require.True(t, ok)
	assert.True(t, installOpts.SkipGPUPacks)
	assert.False(t, stopped, "the Nomic server should keep running during the build")
	assert.Equal(t, embedlocal.Granite30MModel, candidate.Embeddings.Model)
	assert.Equal(t, setupNomicTextModel, f.handle.vf.Cfg.Embeddings.Model)
	current, err := os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(current), setupNomicTextModel)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
	assertPersonSearch()
	release <- struct{}{}
	<-done
	require.NoError(t, startErr)
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	current, err = os.ReadFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(current), embedlocal.Granite30MModel)
	assert.Contains(t, string(current), "value = \"saved\"")
	results, _, err = f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
	assertPersonSearch()
}

type migrationRunnerFunc func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error

func (fn migrationRunnerFunc) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	return fn(ctx, req, emit)
}

func TestGraniteMigrationRecoversInterruptedActivation(t *testing.T) {
	for _, change := range []string{"changed search settings", "changed settings", "interrupted after activation"} {
		t.Run(change, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				if change == "interrupted after activation" {
					require.NoError(t, runner.RunCLICommand(ctx, req, emit))
					panic("interrupted")
				}
				before := api.BeforeActivation(ctx)
				return runner.RunCLICommand(api.WithBeforeActivation(ctx, func(ctx context.Context) error {
					require.NoError(t, before(ctx))
					panic("interrupted")
				}), req, emit)
			})
			func() {
				defer func() { assert.Equal(t, "interrupted", recover()) }()
				_ = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
			}()
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			digest, pendingMarker, err := config.GraniteMigrationDigest(snapshot)
			require.NoError(t, err)
			require.True(t, graniteMigrationPending(digest, pendingMarker))
			if change == "changed settings" {
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "preprocess"}, Values: map[string]any{"strip_quotes": false}}})
				require.NoError(t, err)
			}
			if change == "changed search settings" {
				_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{{Path: []string{"vector", "search"}, Values: map[string]any{"rrf_k": 70}}})
				require.NoError(t, err)
			}
			interrupted, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			installs := f.installs
			f.controller.choice = func() (bool, error) { return false, nil }
			f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			if change == "interrupted after activation" {
				f.controller.runner = migrationRunnerFunc(func(context.Context, api.CLIRunRequest, func(api.CLIRunEvent) error) error {
					require.FailNow(t, "active Granite generation must not be rebuilt")
					return nil
				})
			}
			// A restart loads the saved Granite settings before the migration runs again.
			f.handle.CloseFeatures(f.state.logger)
			snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			f.state.cfg, err = f.cfg.ReloadConfigFile(snapshot)
			require.NoError(t, err)
			require.Equal(t, embedlocal.Granite30MModel, f.state.cfg.Vector.Embeddings.Model)
			f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
			f.controller.handle = f.handle
			require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			if change != "changed settings" {
				assert.NotEqual(t, old.ID, active.ID)
				assert.Equal(t, embedlocal.Granite30MModel, active.Model)
				results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
				require.NoError(t, err)
				assert.NotEmpty(t, results)
			} else {
				assert.Equal(t, old.ID, active.ID)
			}
			if change == "interrupted after activation" {
				assert.Equal(t, interrupted.ID, active.ID)
				assert.Equal(t, installs, f.installs)
				assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
			}
			snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			_, marker, err := config.GraniteMigrationDigest(snapshot)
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
	assert.Equal(t, setupNomicTextModel, f.handle.vf.Cfg.Embeddings.Model)
}

func TestGraniteMigrationPreservesUnknownMarker(t *testing.T) {
	const marker = "vector.granite_migration."
	for _, tc := range []struct {
		name     string
		nemotron bool
		edits    []config.Edit
		want     string
	}{
		{"unknown target", false, []config.Edit{{Key: marker + "version", Value: 2}, {Key: marker + "settings", Value: "future"}}, "unsupported Granite migration marker version"},
		{"Nemotron as Granite", true, []config.Edit{{Key: marker + "version", Value: 1}}, "invalid Granite migration marker"},
		{"unbound Nemotron", true, []config.Edit{{Key: marker + "archive_scope_digest", Remove: true}}, "invalid Nemotron migration marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			if tc.nemotron {
				requestNemotron(t, f, "http://localhost:4600")
			}
			path := f.cfg.ConfigFilePath()
			snapshot, err := config.ReadConfigFile(path)
			require.NoError(t, err)
			before, err := config.EditConfigFile(path, snapshot.ETag, tc.edits)
			require.NoError(t, err)
			err = f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {})
			require.ErrorContains(t, err, tc.want)
			after, err := config.ReadConfigFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestGraniteMigrationPublishesBeforeMarkerCleanup(t *testing.T) {
	f := stockNomicFixture(t)
	runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
		if err := runner.RunCLICommand(ctx, req, emit); err != nil {
			return err
		}
		file, err := os.OpenFile(f.cfg.ConfigFilePath(), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = file.WriteString("\n[half_saved\n")
		require.NoError(t, errors.Join(err, file.Close()))
		return nil
	})
	require.ErrorContains(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), "decode settings")
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, results)
}

func TestGraniteMigrationFromOllama(t *testing.T) {
	if _, err := embedassets.CurrentBundleAsset(); err != nil {
		t.Skip("no built-in bundle on this platform")
	}
	for _, tc := range []struct {
		name, consent     string
		interrupt, active bool
	}{
		{"activation failure", "before", false, true},
		{"interrupted after activation", "before", true, true},
		{"revoked after failure", "revoked", false, false},
		{"granted during build", "during", false, true},
		{"never granted", "", false, false},
		{"built-in revoked with people search off", "disabled", false, false},
		{"built-in revoked then granted again", "renew", false, true},
		{"built-in revoked under other retention", "retention", false, true},
		{"built-in revoked under other training", "training", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			const endpoint = "http://localhost:11434/v1"
			saved := f.editConfig(t, []config.TableEdit{
				{Path: []string{"vector", "embeddings"}, Values: map[string]any{"endpoint": endpoint, "local_only": false}},
				{Path: []string{"vector", "people"}, Values: map[string]any{"enabled": tc.consent != "disabled", "retention_posture": "zero_data_retention", "training_posture": "no_training"}},
			})
			loaded, err := f.cfg.ReloadConfigFile(saved)
			require.NoError(t, err)
			participantID, err := f.store.EnsureParticipantByIdentifier("email", "person@example.test", "Synthetic Person")
			require.NoError(t, err)
			person, _, err := f.store.CreatePersonFromParticipantContext(f.ctx, participantID)
			require.NoError(t, err)
			deps := localPersonProviderDeps(personProviderTestConfig(), f.store, nil)
			deps.vectorConfig = func() vector.Config { return loaded.Vector }
			provider := func(args ...string) {
				_, err := executePersonProviderCommand(t, deps, append(args, "--semantic-embeddings")...)
				require.NoError(t, err)
			}
			grant := func(profile vector.SemanticPersonEmbeddingProfile, err error) {
				t.Helper()
				require.NoError(t, err)
				_, err = f.store.EnsurePersonSemanticEmbeddingProfile(f.ctx, profile)
				require.NoError(t, err)
				_, _, err = f.store.GrantPersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint, "test")
				require.NoError(t, err)
			}
			if tc.consent != "" && tc.consent != "during" {
				grant(loaded.Vector.SemanticPersonEmbeddingProfile())
			}
			report := func(api.LocalEmbeddingsStatus) {}
			switch tc.consent {
			case "renew", "disabled", "retention", "training":
				builtin := loaded.Vector
				builtin.Embeddings.LocalOnly, builtin.Embeddings.Endpoint = true, ""
				if tc.consent == "retention" {
					builtin.People.RetentionPosture = "other retention"
				}
				if tc.consent == "training" {
					builtin.People.TrainingPosture = "other training"
				}
				legacy, err := builtin.ExactSemanticPersonEmbeddingProfile()
				grant(legacy, err)
				_, err = f.store.RevokePersonSemanticEmbeddingConsent(f.ctx, legacy.Fingerprint, "test")
				require.NoError(t, err)
			}
			if tc.consent == "renew" {
				// Keep the stock destination in the consent and route requests to the fixture.
				transport := http.DefaultTransport
				http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
					r := req.Clone(req.Context())
					r.URL.Host = f.endpoint.Listener.Addr().String()
					return transport.RoundTrip(r)
				})
				t.Cleanup(func() { http.DefaultTransport = transport })
				f.handle.CloseFeatures(f.state.logger)
				f.cfg, f.state.cfg = loaded, loaded
				f.start(t)
				for range 2 {
					require.NoError(t, carryStartupPersonConsent(f.ctx, f.store, loaded.Vector))
					require.NoError(t, f.controller.Start(f.ctx, report))
					_, current, err := f.controller.settledSettings(f.ctx)
					require.NoError(t, err)
					require.Equal(t, endpoint, current.Vector.Embeddings.Endpoint)
					require.False(t, current.Vector.Embeddings.LocalOnly)
					profiles, err := f.store.ListPersonSemanticEmbeddingProfiles(f.ctx)
					require.NoError(t, err)
					for _, profile := range profiles {
						if profile.LocalOnly {
							active, err := f.store.HasActivePersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint)
							require.NoError(t, err)
							require.False(t, active)
						}
					}
					people, err := f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
					require.NoError(t, err)
					require.Len(t, people, 1)
					assert.Equal(t, person.ID, people[0].Person.ID)
				}
				provider("consent", "--yes")
			}
			require.NoError(t, carryStartupPersonConsent(f.ctx, f.store, loaded.Vector))
			if tc.consent == "before" || tc.consent == "revoked" {
				f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
					if tc.interrupt {
						require.NoError(t, f.runner.RunCLICommand(ctx, req, emit))
					} else {
						require.NoError(t, api.BeforeActivation(ctx)(ctx))
					}
					return errors.New("migration failed")
				})
				require.ErrorContains(t, f.controller.Start(f.ctx, report), "migration failed")
				if !tc.interrupt {
					_, restored, err := f.controller.settledSettings(f.ctx)
					require.NoError(t, err)
					assert.Equal(t, endpoint, restored.Vector.Embeddings.Endpoint)
					assert.False(t, restored.Vector.Embeddings.LocalOnly)
					if tc.consent == "revoked" {
						provider("revoke")
					}
					require.NoError(t, carryStartupPersonConsent(f.ctx, f.store, restored.Vector))
				}
			}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				if tc.consent == "during" {
					provider("consent", "--yes")
				}
				return f.runner.RunCLICommand(ctx, req, emit)
			})
			require.NoError(t, f.controller.Start(f.ctx, report))
			_, migrated, err := f.controller.settledSettings(f.ctx)
			require.NoError(t, err)
			assert.True(t, migrated.Vector.Embeddings.LocalOnly)
			assert.Empty(t, migrated.Vector.Embeddings.Endpoint)
			if tc.consent == "disabled" {
				assert.Equal(t, embedlocal.Granite30MModel, migrated.Vector.Embeddings.Model)
				assert.False(t, migrated.Vector.People.Enabled)
				profile, err := migrated.Vector.SemanticPersonEmbeddingProfile()
				require.NoError(t, err)
				active, err := f.store.HasActivePersonSemanticEmbeddingConsent(f.ctx, profile.Fingerprint)
				require.NoError(t, err)
				assert.False(t, active)
				return
			}
			people, err := f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
			if !tc.active {
				require.ErrorIs(t, err, vector.ErrSemanticPersonEmbeddingConsentRequired)
				return
			}
			require.NoError(t, err)
			require.Len(t, people, 1)
			assert.Equal(t, person.ID, people[0].Person.ID)
			deps.vectorConfig = func() vector.Config { return migrated.Vector }
			provider("revoke")
			require.NoError(t, carryLocalPersonConsent(f.ctx, f.store, loaded.Vector))
			_, err = f.handle.vf.PersonSearchEngine.Search(f.ctx, "synthetic person", 5, 0)
			require.ErrorIs(t, err, vector.ErrSemanticPersonEmbeddingConsentRequired)
		})
	}
}

func TestGraniteMigrationLeavesOtherProvidersAlone(t *testing.T) {
	f := stockNomicFixture(t)
	f.controller.choice = func() (bool, error) { return true, nil }
	f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"query_prefix": "find: "}}})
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
}

func TestGraniteMigrationRollback(t *testing.T) {
	for _, tc := range []struct {
		name                                             string
		active, cancel, activation, concurrent, download bool
	}{
		{name: "build failure with an active index", active: true},
		{name: "download failure", active: true, download: true},
		{name: "concurrent embedding settings", activation: true, concurrent: true},
		{name: "cancellation", cancel: true, activation: true},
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
			var buildingID vector.GenerationID
			if tc.download {
				f.controller.install = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					return embedlocal.Installation{}, failure
				}
			}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
				if tc.activation {
					require.NoError(t, api.BeforeActivation(ctx)(ctx))
				} else if tc.active {
					cfg, ok := api.PublishedVectorConfig(ctx)
					require.True(t, ok)
					buildingID, err = f.handle.vf.Backend.CreateGeneration(ctx, cfg.Embeddings.Model, cfg.Embeddings.Dimension, cfg.GenerationFingerprint())
					require.NoError(t, err)
				}
				if tc.concurrent {
					f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{"query_prefix": "user query: "}}})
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
			err = f.controller.Start(ctx, func(api.LocalEmbeddingsStatus) {})
			require.ErrorIs(t, err, failure)
			if tc.concurrent {
				require.ErrorIs(t, err, config.ErrConfigConflict)
			}
			contents, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			if tc.concurrent {
				assert.Contains(t, string(contents), "user query: ")
				assert.Contains(t, string(contents), embedlocal.Granite30MModel)
				return
			}
			assert.Contains(t, string(contents), setupNomicTextModel)
			assert.NotContains(t, string(contents), embedlocal.Granite30MModel)
			assert.Equal(t, setupNomicTextModel, f.handle.vf.Cfg.Embeddings.Model)
			if !tc.download {
				assert.Contains(t, string(contents), "value = \"saved\"")
			}
			if tc.active {
				active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.Equal(t, old.ID, active.ID)
				results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
				require.NoError(t, err)
				assert.NotEmpty(t, results)
				if tc.download {
					return
				}
				f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
				require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
				active, err = f.handle.vf.Backend.ActiveGeneration(f.ctx)
				require.NoError(t, err)
				assert.NotEqual(t, old.ID, active.ID)
				if !tc.activation {
					assert.Equal(t, buildingID, active.ID)
				}
				assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
			}
		})
	}
}

func TestGraniteMigrationRejectsConcurrentIndexingConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   []string
		values map[string]any
	}{
		{name: "query prefix", path: []string{"vector", "embeddings"}, values: map[string]any{"query_prefix": "user query: "}},
		{name: "preprocessing", path: []string{"vector", "preprocess"}, values: map[string]any{"strip_quotes": false}},
		{name: "scope", path: []string{"vector", "embed", "scope"}, values: map[string]any{"message_types": []string{"email"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stockNomicFixture(t)
			old, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			var saved []byte
			runner := &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
			f.controller.runner = migrationRunnerFunc(func(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
				f.editConfig(t, []config.TableEdit{{Path: tc.path, Values: tc.values}})
				var err error
				saved, err = os.ReadFile(f.cfg.ConfigFilePath())
				require.NoError(t, err)
				return runner.RunCLICommand(ctx, req, emit)
			})
			require.ErrorIs(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}), config.ErrConfigConflict)
			active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
			require.NoError(t, err)
			assert.Equal(t, old.ID, active.ID)
			assert.Equal(t, setupNomicTextModel, f.handle.vf.Cfg.Embeddings.Model)
			contents, err := os.ReadFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, saved, contents)
		})
	}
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
			assert.Equal(t, setupNomicTextModel, f.handle.vf.Cfg.Embeddings.Model)
			results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
			require.NoError(t, err)
			assert.NotEmpty(t, results)
		})
	}
}

func TestLocalEmbeddingsDirFollowsRunningServers(t *testing.T) {
	serve := func(t *testing.T, dir, version string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0700))
		ping := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: version}))
		t.Cleanup(ping.Close)
		ep, err := daemon.ParseEndpoint(ping.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
		require.NoError(t, err)
		_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, version, ep))
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name, model        string
		shared, own        string
		installed, wantOwn bool
	}{
		{name: "nothing running", model: embedlocal.Granite30MModel},
		{name: "installed, nothing running", model: embedlocal.Granite30MModel, installed: true, wantOwn: true},
		{name: "old server shared", model: embedlocal.Granite30MModel, shared: "1", wantOwn: true},
		{name: "Granite running after the old server left", model: embedlocal.Granite30MModel, own: embedlocal.Version, wantOwn: true},
		{name: "current server shared", model: embedlocal.Granite30MModel, shared: embedlocal.Version},
		{name: "Nomic keeps the shared folder", model: embedlocal.TextModel, shared: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := t.TempDir()
			oldInspect := inspectLocalEmbeddingInstallation
			inspectLocalEmbeddingInstallation = func(_ context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
				assert.Equal(t, filepath.Join(shared, "granite"), opts.DataDir)
				return embedlocal.Status{Installed: tc.installed, DownloadBytes: 1}, nil
			}
			t.Cleanup(func() { inspectLocalEmbeddingInstallation = oldInspect })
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
}

func newLocalActivationWithPhotos(t *testing.T) *localActivationFixture {
	t.Helper()
	f := newLocalActivationFixture(t, "")
	path := f.cfg.ConfigFilePath()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	content = bytes.Replace(content, []byte("\n[vector.multimodal]\nenabled = false\n"), nil, 1)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	f.controller.openers = []visual.StreamOpener{vectorInitVisualOpener{}}
	previous := setupVectorFeaturesForRun
	setupVectorFeaturesForRun = func(ctx context.Context, st *store.Store, path string, readOnly bool, openers ...visual.StreamOpener) (*vectorFeatures, error) {
		vf, err := previous(ctx, st, path, readOnly, openers...)
		if err == nil && vf != nil && vf.Visual != nil {
			vf.Visual.Provider = visual.NewBuiltinProvider(func(context.Context, bool) (string, error) { return f.endpoint.URL + "/v1", nil }, f.endpoint.Client(), vf.Visual.PolicyFingerprint)
		}
		return vf, err
	}
	t.Cleanup(func() { setupVectorFeaturesForRun = previous })
	return f
}

func TestLocalEmbeddingsTurnOnPublishesBuiltinVisual(t *testing.T) {
	f := newLocalActivationWithPhotos(t)
	f.start(t)
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.NotNil(t, f.handle.vf.Visual)
	assert.Equal(t, "builtin", f.handle.vf.Cfg.Multimodal.Provider)
	visualBefore := f.handle.vf.Visual
	require.NoError(t, f.controller.Disable(f.ctx))
	assert.Same(t, visualBefore, f.handle.vf.Visual)
	rec := f.request(t, http.MethodGet, "/api/v1/embeddings/status")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "vector search is disabled")
	status, _ := f.server.VectorStatus()
	assert.Equal(t, api.VectorStatusReady, status)
}

// Photo search shares the daemon's vector status. With search by meaning off,
// Explore must still say so, so the page can retry by words.
func TestExploreSaysSearchIsOffWhilePhotosStart(t *testing.T) {
	for _, phase := range []string{"starting", "failed"} {
		t.Run(phase, func(t *testing.T) {
			f := newLocalActivationWithPhotos(t)
			f.editConfig(t, []config.TableEdit{
				{Path: []string{"vector"}, Values: map[string]any{"enabled": false}},
				{Path: []string{"vector", "multimodal"}, Values: map[string]any{"enabled": true, "provider": builtinProvider}},
			})
			snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
			require.NoError(t, err)
			f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
			require.NoError(t, err)
			f.cfg.Server.APIKey = "owner"
			f.initDaemon(t)
			finish := make(chan struct{})
			setupVectorFeaturesForRun = func(context.Context, *store.Store, string, bool, ...visual.StreamOpener) (*vectorFeatures, error) {
				<-finish
				return nil, errors.New("photo search failed")
			}
			f.server.SetVectorInitializing() // runServe reports this for any enabled lane.
			f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
			release := sync.OnceFunc(func() { close(finish); <-f.handle.done })
			t.Cleanup(release)
			if phase == "failed" {
				release()
			}

			for _, mode := range []string{"semantic", "hybrid"} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore",
					strings.NewReader(`{"query":"orchard","search_mode":"`+mode+`"}`))
				req.Header.Set("Authorization", "Bearer owner")
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = "127.0.0.1:1234"
				rec := httptest.NewRecorder()
				f.server.Router().ServeHTTP(rec, req)
				assert.Contains(t, rec.Body.String(), "vector_not_enabled", mode)
			}
		})
	}
}

func (f *localActivationFixture) restart(t *testing.T) {
	t.Helper()
	<-f.scheduler.Stop().Done()
	require.NoError(t, f.server.Shutdown(t.Context()))
	f.handle.CloseFeatures(f.state.logger)
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	require.True(t, f.cfg.Vector.ExplicitlyDisabled())
	f.initDaemon(t)
	f.controller.openers = []visual.StreamOpener{vectorInitVisualOpener{}}
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler, f.controller.openers...)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
}

func (f *localActivationFixture) request(t *testing.T, method, url string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, url, nil)
	req.Header.Set("Authorization", "Bearer owner")
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	f.server.Router().ServeHTTP(rec, req)
	return rec
}

func TestLocalEmbeddingsTurnOffAfterFailedNemotronStartup(t *testing.T) {
	f := newLocalActivationFixture(t, "nomic-embed-text")
	f.useBuiltin(t)
	requestNemotron(t, f, "http://localhost:4600")
	endpoint := localEmbeddingEndpoint
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
	f.handle = startVectorInit(f.ctx, f.store, f.cfg.DatabaseDSN(), nil, f.server, f.scheduler)
	require.True(t, f.handle.WaitContext(t.Context()))
	f.controller.handle = f.handle
	require.Nil(t, f.handle.vf)
	localEmbeddingEndpoint = endpoint
	require.NoError(t, f.controller.Disable(f.ctx))
	require.NoError(t, f.controller.Enable(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	require.NotNil(t, f.handle.vf)
	assert.True(t, f.handle.vf.Cfg.Enabled)
}

func TestLocalEmbeddingsTurnOffPersists(t *testing.T) {
	for _, provider := range []string{"builtin", "configured", "server"} {
		t.Run(provider, func(t *testing.T) {
			model := ""
			if provider == "configured" {
				model = "custom-model"
			}
			f := newLocalActivationFixture(t, model)
			f.ollamaTags = false
			f.start(t)
			shared := func(string) (embedlocal.Server, bool, error) {
				return embedlocal.Server{URL: f.endpoint.URL + "/v1", Model: "shared-model", Dimensions: 768}, true, nil
			}
			if provider == "server" {
				f.controller.serverFor = shared
			}
			report := func(api.LocalEmbeddingsStatus) {}
			if model == "" {
				require.NoError(t, f.controller.Enable(f.ctx, report))
			}
			before := f.handle.vf.Cfg.Embeddings
			require.NoError(t, f.controller.Disable(f.ctx))
			f.server.SetVectorScopeDrift("late scope check")
			f.server.SetVectorStale("late fingerprint check")
			status, _ := f.server.VectorStatus()
			assert.Equal(t, api.VectorStatusDisabled, status)
			f.restart(t)
			err := f.runner.RunCLICommand(f.ctx, api.CLIRunRequest{Args: []string{"embeddings", "build"}}, nil)
			require.ErrorContains(t, err, "vector search not enabled")
			f.controller.serverFor = shared
			require.NoError(t, f.controller.Enable(f.ctx, report))
			on, err := f.controller.Inspect(f.ctx)
			require.NoError(t, err)
			assert.True(t, on.Enabled)
			assert.Equal(t, provider, on.Provider)
			assert.Equal(t, before.Model, f.handle.vf.Cfg.Embeddings.Model)
			assert.Equal(t, before.Endpoint, f.handle.vf.Cfg.Embeddings.Endpoint)
		})
	}
}

func TestLocalEmbeddingsTurnOffAlsoTurnsOffReranking(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.editConfig(t, []config.TableEdit{{Path: []string{"vector", "rerank"}, Values: map[string]any{
		"enabled": true, "endpoint": "https://rerank.example.test/v1", "model": "example-reranker",
	}}})
	f.start(t)
	require.NoError(t, f.controller.Disable(f.ctx))
	saved, err := config.Load(f.cfg.ConfigFilePath(), "")
	require.NoError(t, err)
	assert.False(t, saved.Vector.Enabled)
	assert.False(t, saved.Vector.Rerank.Enabled)
	assert.Equal(t, "example-reranker", saved.Vector.Rerank.Model)
}

func TestEmbeddingsBuildRunsAfterHandEditedTurnOn(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.start(t)
	require.NoError(t, f.controller.Disable(f.ctx))
	f.editConfig(t, []config.TableEdit{{Path: []string{"vector"}, Values: map[string]any{"enabled": true}}})
	require.NoError(t, f.runner.RunCLICommand(f.ctx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--yes"}}, nil))
}

func TestLocalEmbeddingsTurnOffKeepsAdoptedBuiltin(t *testing.T) {
	f := newLocalActivationWithPhotos(t)
	f.ollamaTags = true
	f.ollamaCatalog = `{"models":[{"name":"granite-embedding:30m"}]}`
	f.start(t)
	f.controller.choice = func() (bool, error) { return true, nil }
	f.controller.inspect = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{Installed: true}, nil
	}
	report := func(api.LocalEmbeddingsStatus) {}
	require.NoError(t, f.controller.Start(f.ctx, report))
	before := f.handle.vf.Cfg.Embeddings
	require.True(t, before.LocalOnly)
	require.NoError(t, f.controller.Disable(f.ctx))
	f.restart(t)
	require.True(t, f.cfg.Vector.Multimodal.Enabled)
	require.NotNil(t, f.handle.vf)
	require.NotNil(t, f.handle.vf.Visual)
	assert.Empty(t, f.cfg.Vector.Embeddings.Endpoint)
	require.NoError(t, f.controller.Enable(f.ctx, report))
	assert.True(t, f.handle.vf.Cfg.Embeddings.LocalOnly)
	assert.Equal(t, before.Model, f.handle.vf.Cfg.Embeddings.Model)
	require.Len(t, f.runner.calls, 1)
	assert.NotContains(t, f.runner.calls[0], "--full-rebuild")
}

func TestLocalEmbeddingsTurnOffKeepsPhotosWithoutRuntime(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.handle = &vectorInitHandle{done: make(chan struct{})}
	f.controller.handle = f.handle
	f.server.SetVectorInitError(errors.New("provider failed"))
	close(f.handle.done)
	path := f.cfg.ConfigFilePath()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	content = bytes.Replace(content, []byte("\n[vector.multimodal]\nenabled = false\n"), nil, 1)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	require.NoError(t, f.controller.Disable(f.ctx))
	f.restart(t)
	assert.True(t, f.cfg.Vector.Multimodal.Enabled)
	assert.Equal(t, "builtin", f.cfg.Vector.Multimodal.Provider)
}

func TestLocalEmbeddingsTurnOffDoesNotAddPhotos(t *testing.T) {
	f := newLocalActivationFixture(t, "")
	f.start(t)
	path := f.cfg.ConfigFilePath()
	require.NoError(t, os.WriteFile(path, []byte("[vector]\nEnabled = false\n"), 0o600))
	require.NoError(t, f.controller.Disable(f.ctx))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "multimodal")
	assert.NotContains(t, string(content), "Enabled")
	assert.Contains(t, string(content), "enabled = false")
}

func TestLocalEmbeddingsTurnOffFailedSave(t *testing.T) {
	f := newLocalActivationFixture(t, "custom-model")
	f.start(t)
	before := f.handle.vf
	require.NoError(t, os.WriteFile(f.cfg.ConfigFilePath(), []byte("[invalid"), 0o600))
	require.Error(t, f.controller.Disable(f.ctx))
	assert.Same(t, before, f.handle.vf)
	status, _ := f.server.VectorStatus()
	assert.Equal(t, api.VectorStatusReady, status)
}

func startBlockedLocalBuild(t *testing.T) *localActivationFixture {
	t.Helper()
	f := newLocalActivationFixture(t, "custom-model")
	f.blockSecond = make(chan struct{})
	saved := f.editConfig(t, []config.TableEdit{
		{Path: []string{"vector"}, Values: map[string]any{"enabled": false}},
		{Path: []string{"vector", "embeddings"}, Values: map[string]any{"batch_size": 1}},
	})
	loaded, err := f.cfg.ReloadConfigFile(saved)
	require.NoError(t, err)
	*f.cfg = *loaded
	f.cfg.Server.APIKey = "owner"
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "second", "Pear", "A pear tree is growing.")
	require.NoError(t, err)
	f.start(t)
	f.server.SetLocalEmbeddings(f.controller)
	const path = "/api/v1/embeddings/local"
	rec := f.request(t, http.MethodPost, path)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	select {
	case <-f.blockSecond:
	case <-time.After(10 * time.Second):
		require.FailNowf(t, "second input missing", "%s", f.request(t, http.MethodGet, path).Body.String())
	}
	return f
}

func TestLocalEmbeddingsTurnOffFailedSaveDuringBuild(t *testing.T) {
	f := startBlockedLocalBuild(t)
	require.NoError(t, os.WriteFile(f.cfg.ConfigFilePath(), []byte("[invalid"), 0o600))
	rec := f.request(t, http.MethodDelete, "/api/v1/embeddings/local")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())

	// The first poll must count from scratch after setup was canceled.
	rec = f.request(t, http.MethodGet, "/api/v1/embeddings/status")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestLocalEmbeddingsTurnOffDuringBuild(t *testing.T) {
	f := startBlockedLocalBuild(t)
	const path = "/api/v1/embeddings/local"
	request := func(method, url string, code int) []byte {
		t.Helper()
		rec := f.request(t, method, url)
		require.Equal(t, code, rec.Code, rec.Body.String())
		return rec.Body.Bytes()
	}
	request(http.MethodDelete, path, http.StatusNoContent)
	backend := f.handle.vf.Backend
	partial, err := backend.BuildingGeneration(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, partial)
	result := string(request(http.MethodGet, "/api/v1/search?q=orchard&mode=auto", http.StatusOK))
	assert.Contains(t, result, "Orchard")
	assert.Contains(t, result, "vector_not_enabled")
	assert.Equal(t, int32(2), f.inputs.Load())
	request(http.MethodPost, path, http.StatusAccepted)
	deadline := time.After(10 * time.Second)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var status api.LocalEmbeddingsStatus
		require.NoError(t, json.Unmarshal(request(http.MethodGet, path, http.StatusOK), &status))
		if !status.Running {
			require.Empty(t, status.Error)
			break
		}
		select {
		case <-deadline:
			require.FailNow(t, "resumed build did not finish")
		case <-poll.C:
		}
	}
	active, err := backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, partial.ID, active.ID)
	request(http.MethodGet, "/api/v1/embeddings/status", http.StatusOK)
	assert.Equal(t, int32(3), f.inputs.Load())
}
