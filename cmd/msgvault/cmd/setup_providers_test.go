package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/kit/agentsetup"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/pgvector"
	"go.kenn.io/msgvault/internal/vector/visual"
)

const setupProvidersTestKey = "setup-providers-test-key"

func explicitOpenAISetupFlags() []string {
	return []string{
		"--provider", "openai", "--model", "gpt-5.6-luna",
		"--credential-env", setupOpenAIKeyEnv,
		"--retention-posture", setupPostureDeclared,
		"--training-posture", setupPostureDeclared,
	}
}

// setupProvidersFixture is one operator machine: a real config file, a real
// archive store, a fixed environment, and a fixed filesystem view for the
// probe manifests.
type setupProvidersFixture struct {
	dir     string
	path    string
	store   *store.Store
	env     map[string]string
	files   map[string]bool
	ollama  ollamaProbeResult
	checker *fixedPersonProviderChecker
	input   io.Reader
	tty     bool
	confirm bool
	google  func() error
}

func newSetupProvidersFixture(t *testing.T, content string) *setupProvidersFixture {
	t.Helper()
	require := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if content != "" {
		content = strings.ReplaceAll(content, "{{DIR}}", filepath.ToSlash(dir))
		require.NoError(os.WriteFile(path, []byte(content), 0o600))
	}
	return &setupProvidersFixture{
		dir:   dir,
		path:  path,
		store: testutil.NewSQLiteTestStore(t),
		env:   map[string]string{},
		files: map[string]bool{},
		checker: &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
			Output: []byte(`{"ok":true}`), ProviderVersion: peoplesweep.OpenAIChatProviderVersion,
			ModelVersion: "setup-model-v1",
		}},
	}
}

func (f *setupProvidersFixture) load(t *testing.T) *config.Config {
	t.Helper()
	require := require.New(t)
	snapshot, err := config.ReadConfigFile(f.path)
	require.NoError(err)
	loaded, err := loadSetupConfig(snapshot, f.dir)
	require.NoError(err)
	return loaded
}

func (f *setupProvidersFixture) lookupEnv(name string) (string, bool) {
	value, ok := f.env[name]
	return value, ok
}

func (f *setupProvidersFixture) writeVisualManifest(t *testing.T, path string, capabilities ...string) {
	t.Helper()
	require := require.New(t)
	multimodal := f.load(t).Vector.Multimodal
	provider := visual.VoyageConfig{Model: multimodal.Model, Dimension: multimodal.Dimension, Media: visual.DefaultMediaPolicy()}
	policy, err := provider.Policy()
	require.NoError(err)
	manifest, err := voyagetest.SyntheticManifest(policy, capabilities...)
	require.NoError(err)
	require.NoError(writeVisualCapabilityManifest(path, manifest))
	f.files[path] = true
}

func TestSetupProvidersRejectsUnusableVisualManifest(t *testing.T) {
	for _, kind := range []string{"malformed", "no text queries", "wrong model"} {
		t.Run(kind, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"\n[vector.multimodal]\nprovider = \"voyage\"\nenabled = false\n")
			fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
			path := filepath.Join(fixture.dir, setupVoyageManifestName)
			if kind == "malformed" {
				require.NoError(os.WriteFile(path, []byte("not JSON"), 0o600))
				fixture.files[path] = true
			} else {
				capability := voyage.CapabilityQueryText
				if kind == "no text queries" {
					capability = voyage.CapabilityImagePNG
				}
				fixture.writeVisualManifest(t, path, capability)
				if kind == "wrong model" {
					snapshot, err := config.ReadConfigFile(fixture.path)
					require.NoError(err)
					_, err = config.EditConfigTables(fixture.path, snapshot.ETag, []config.TableEdit{{
						Path: []string{"vector", "multimodal"}, Values: map[string]any{"model": "different-model"},
					}})
					require.NoError(err)
				}
			}
			output, err := fixture.run(t, "providers", "--yes")
			require.NoError(err, output)
			loaded := fixture.load(t)
			assert.False(loaded.Vector.Multimodal.Enabled)
			wantReason := "capability manifest"
			if kind == "wrong model" {
				wantReason = "vector.multimodal.model"
			}
			assert.Contains(output, wantReason)
			if kind == "no text queries" {
				assert.Contains(output, "does not authorize text queries")
			}
			loaded.Vector.Multimodal.Enabled = true
			loaded.Vector.Multimodal.CapabilitiesFile = path
			lane := visualSearchLane(loaded, setupEnvironment{
				lookupEnv: fixture.lookupEnv, fileExists: defaultFileExists, consent: &setupConsentState{Visual: true},
			})
			assert.Equal(laneStatePending, lane.State)
			assert.Contains(lane.Reason, wantReason)
		})
	}
}

func TestSetupProvidersPreservesInvalidDisabledVisualSettings(t *testing.T) {
	for _, test := range []struct{ name, settings, reason string }{
		{"provider", `provider = "custom"`, "vector.multimodal.provider"},
		{"endpoint", `endpoint = "https://sample-user:sample-password@custom.example.com/v1?key=sample-secret#sample-fragment"`, "vector.multimodal.endpoint"},
		{"media", "include_images = false\ninclude_video = false\ninclude_animated_gifs = false", "at least one document media type"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"\n[vector.multimodal]\nenabled = false\n"+test.settings+"\n")
			fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
			fixture.writeVisualManifest(t, filepath.Join(fixture.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
			before := fixture.load(t).Vector.Multimodal
			output, err := fixture.run(t, "providers", "--yes", "--json")
			require.NoError(err, output)
			loaded := fixture.load(t)
			assert.Equal(before, loaded.Vector.Multimodal)
			assert.True(loaded.Vector.Enabled, "invalid visual settings must not block text setup")
			var result setupProvidersOutput
			require.NoError(json.Unmarshal([]byte(output), &result))
			for _, lane := range result.Plan {
				if lane.Lane == laneVisualSearch {
					assert.Equal(planActionPending, lane.Action)
					assert.Contains(lane.Reason, test.reason)
				}
			}
			assert.Contains(findLane(t, result.Report, laneVisualSearch).Reason, test.reason)
			for _, secret := range []string{"sample-user", "sample-password", "sample-secret", "sample-fragment"} {
				assert.NotContains(output, secret)
			}
		})
	}
}

func TestSetupProvidersResolvesDisabledVisualCredential(t *testing.T) {
	for _, test := range []struct {
		name, storedEndpoint            string
		standardKey, customKey, enabled bool
	}{
		{name: "wrong environment key", standardKey: true},
		{name: "configured environment key", customKey: true, enabled: true},
		{name: "stored key", storedEndpoint: setupVoyageEndpoint, enabled: true},
		{name: "stored origin mismatch", storedEndpoint: "https://other.example.com/v1", customKey: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"\n[vector.multimodal]\nenabled = false\napi_key_env = \"CUSTOM_VOYAGE_KEY\"\n")
			if test.standardKey {
				fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
			}
			if test.customKey {
				fixture.env["CUSTOM_VOYAGE_KEY"] = setupProvidersTestKey
			}
			fixture.writeVisualManifest(t, filepath.Join(fixture.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
			before := fixture.load(t).Vector.Multimodal
			if test.storedEndpoint != "" {
				tokens := fixture.load(t).TokensDir()
				snapshot, err := providercredentials.Read(tokens)
				require.NoError(err)
				_, err = providercredentials.Put(tokens, snapshot.ETag, providercredentials.VectorMultimodalID, test.storedEndpoint, "synthetic-visual-key")
				require.NoError(err)
			}
			output, err := fixture.run(t, "providers", "--yes", "--json")
			require.NoError(err, output)
			loaded := fixture.load(t)
			assert.Equal(test.enabled, loaded.Vector.Multimodal.Enabled)
			assert.Equal("CUSTOM_VOYAGE_KEY", loaded.Vector.Multimodal.APIKeyEnv)
			if !test.enabled {
				assert.Equal(before, loaded.Vector.Multimodal)
			}
			if test.standardKey {
				assert.True(loaded.Vector.Enabled)
			}
			var result setupProvidersOutput
			require.NoError(json.Unmarshal([]byte(output), &result))
			for _, lane := range result.Plan {
				if lane.Lane == laneVisualSearch {
					want := planActionPending
					if test.enabled {
						want = planActionEnable
					}
					assert.Equal(want, lane.Action)
				}
			}
		})
	}
}

func TestSetupProvidersPreservesMissingCustomVisualManifest(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[vector.multimodal]
capabilities_file = "{{DIR}}/custom-voyage.json"
`)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	fixture.writeVisualManifest(t, filepath.Join(fixture.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
	output, err := fixture.run(t, "providers", "--yes")
	require.NoError(err, output)
	loaded := fixture.load(t)
	custom := filepath.ToSlash(filepath.Join(fixture.dir, "custom-voyage.json"))
	assert.False(loaded.Vector.Multimodal.Enabled)
	assert.Equal(custom, loaded.Vector.Multimodal.CapabilitiesFile)
	assert.Contains(output, "--out "+custom+" --yes")
	for _, enabled := range []bool{false, true} {
		loaded.Vector.Multimodal.Enabled = enabled
		lane := visualSearchLane(loaded, setupEnvironment{lookupEnv: fixture.lookupEnv, fileExists: defaultFileExists})
		assert.Equal(laneStatePending, lane.State)
		assert.Contains(lane.Next, "msgvault multimodal probe --seeds <private-seed-dir> --out "+custom+" --yes")
	}
}

func TestSetupProvidersCompletesEnabledVisualManifestPath(t *testing.T) {
	for _, manifestState := range []string{"valid", "invalid", "missing"} {
		t.Run(manifestState, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+"\n[vector.multimodal]\nenabled = true\n")
			fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
			manifest := filepath.Join(fixture.dir, setupVoyageManifestName)
			switch manifestState {
			case "valid":
				fixture.writeVisualManifest(t, manifest, voyage.CapabilityQueryText)
			case "invalid":
				fixture.writeVisualManifest(t, manifest, voyage.CapabilityImagePNG)
			}
			output, err := fixture.run(t, "status", "--json")
			require.NoError(err, output)
			var report laneReport
			require.NoError(json.Unmarshal([]byte(output), &report))
			lane := findLane(t, report, laneVisualSearch)
			assert.Equal(laneStatePending, lane.State)
			assert.Contains(lane.Next, "msgvault setup providers")

			output, err = fixture.run(t, "providers", "--yes")
			require.NoError(err, output)
			loaded := fixture.load(t)
			if manifestState != "valid" {
				assert.Empty(loaded.Vector.Multimodal.CapabilitiesFile)
				return
			}
			assert.Equal(manifest, loaded.Vector.Multimodal.CapabilitiesFile)
			_, err = visualVoyageConfig(loaded.Vector)
			require.NoError(err, "the saved configuration must pass runtime manifest validation")
			assert.Contains(output, "msgvault multimodal build --yes")
		})
	}
}

func (f *setupProvidersFixture) personProviderDeps(t *testing.T) personProviderCommandDeps {
	t.Helper()
	assert := assert.New(t)
	loaded := f.load(t)
	deps := localPersonProviderDeps(loaded.People.Sweep, f.store, f.checker)
	deps.readConfigFile = func() (config.ConfigFile, error) { return config.ReadConfigFile(f.path) }
	deps.configHomeDir = func() string { return f.dir }
	deps.editConfigTables = func(etag string, edits []config.TableEdit) (config.ConfigFile, error) {
		return config.EditConfigTables(f.path, etag, edits)
	}
	deps.restoreConfigFile = func(published, before config.ConfigFile) (config.ConfigFile, error) {
		return config.RestoreConfigFile(f.path, published, before)
	}
	deps.setup = personProviderSetupDeps{
		lookupEnv: f.lookupEnv,
		negotiate: func(_ context.Context, candidate peoplesweep.ProviderConfig, credential peoplesweep.Credential) (peoplesweep.NegotiatedCapabilities, error) {
			if credential.Scheme != peoplesweep.AuthNone {
				assert.Equal(setupProvidersTestKey, credential.Value())
			}
			return peoplesweep.NegotiatedCapabilities{
				OutputMode: peoplesweep.OutputModeNativeJSONSchema, TokenLimitParameter: "max_completion_tokens",
				ReasoningEffort: candidate.ReasoningEffort, DriverVersion: peoplesweep.OpenAIChatProviderVersion,
			}, nil
		},
	}
	return deps
}

func (f *setupProvidersFixture) deps(t *testing.T) setupProvidersDeps {
	t.Helper()
	return setupProvidersDeps{
		lookupEnv:  f.lookupEnv,
		fileExists: func(path string) bool { return f.files[path] },
		readConfigFile: func() (config.ConfigFile, error) {
			return config.ReadConfigFile(f.path)
		},
		googleCredentials: f.google,
		editConfigTables: func(etag string, edits []config.TableEdit) (config.ConfigFile, error) {
			return config.EditConfigTables(f.path, etag, edits)
		},
		restoreConfigFile: func(published, before config.ConfigFile) (config.ConfigFile, error) {
			return config.RestoreConfigFile(f.path, published, before)
		},
		loadConfig: func(snapshot config.ConfigFile) (*config.Config, error) {
			return loadSetupConfig(snapshot, f.dir)
		},
		remoteConfigured: func() bool { return false },
		isTerminal:       func(*cobra.Command) bool { return f.tty },
		probeOllama:      func(context.Context, string) ollamaProbeResult { return f.ollama },
		localEndpoint:    func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound },
		localInstall: func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			if f.confirm {
				approved, err := opts.Confirm(ctx, 295000000)
				require.NoError(t, err)
				if !approved {
					return embedlocal.Installation{}, errors.New("download declined")
				}
			}
			return embedlocal.Installation{Executable: "cached-kennembed", DataDir: f.dir}, nil
		},
		consentState: func(ctx context.Context, loaded *config.Config) *setupConsentState {
			return setupConsentFromStore(ctx, loaded, f.store)
		},
		daemonAlive:    func(context.Context, *config.Config) bool { return false },
		personProvider: func() personProviderCommandDeps { return f.personProviderDeps(t) },
		now:            func() time.Time { return time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC) },
	}
}

func (f *setupProvidersFixture) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault"}
	setup := &cobra.Command{Use: "setup"}
	setup.AddCommand(newSetupProvidersCommand(f.deps(t)))
	setup.AddCommand(newSetupStatusCommand(setupStatusDeps{
		config: func() *config.Config { return f.load(t) },
		environment: func(command *cobra.Command, loaded *config.Config) setupEnvironment {
			return setupEnvironment{
				lookupEnv:  f.lookupEnv,
				fileExists: func(path string) bool { return f.files[path] },
				consent:    setupConsentFromStore(command.Context(), loaded, f.store),
			}
		},
	}))
	root.AddCommand(setup)
	root.SetArgs(append([]string{"setup"}, args...))
	input := f.input
	if input == nil {
		input = strings.NewReader("")
	}
	root.SetIn(input)
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	err := root.ExecuteContext(t.Context())
	return output.String(), err
}

func (f *setupProvidersFixture) readConfig(t *testing.T) string {
	t.Helper()
	require := require.New(t)
	content, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(err)
	return string(content)
}

const setupProvidersMinimalConfig = `# operator comment survives setup
[data]
data_dir = "{{DIR}}/data"
`

func TestSetupHelpNamesSearchByMeaning(t *testing.T) {
	for _, test := range []struct {
		command string
		want    []string
	}{
		{command: "status", want: []string{"Report every optional lane: search by meaning,"}},
		{command: "providers", want: []string{
			"VOYAGE_API_KEY search by meaning with Voyage contextual embeddings",
			"OPENAI_API_KEY search by meaning on the OpenAI-compatible path",
			"Use the shared local embedding server for search by meaning",
		}},
	} {
		t.Run(test.command, func(t *testing.T) {
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			output, err := fixture.run(t, test.command, "--help")
			require.NoError(t, err, output)
			for _, want := range test.want {
				assert.Contains(t, strings.Join(strings.Fields(output), " "), want)
			}
		})
	}
}

func TestSetupDependentReasonsNameSearchByMeaning(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	output, err := fixture.run(t, "providers", "--yes", "--json")
	require.NoError(err, output)
	var result setupProvidersOutput
	require.NoError(json.Unmarshal([]byte(output), &result))
	index := slices.IndexFunc(result.Plan, func(lane setupLanePlan) bool { return lane.Lane == lanePersonSearch })
	require.NotEqual(-1, index, "provider plan: %s", lanePersonSearch)
	assert.Contains(result.Plan[index].Reason, "search by meaning", "provider plan: %s", lanePersonSearch)
	output, err = fixture.run(t, "status", "--json")
	require.NoError(err, output)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(output), &report))
	assert.Contains(findLane(t, report, lanePersonSearch).Reason, "search by meaning", "status: %s", lanePersonSearch)
}

func TestSetupProvidersPreservesPosturesUnlessFlagsOverride(t *testing.T) {
	for name, override := range map[string]bool{"preserve": false, "override": true} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)

			assert := assert.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[vector.people]
retention_posture = "zero_data_retention"
training_posture = "no_training"
`)
			fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
			args := []string{"providers", "--yes"}
			peopleRetention := "zero_data_retention"
			if override {
				args = append(args, "--retention-posture", setupPostureDeclared)
				peopleRetention = setupPostureDeclared
			}
			output, err := fixture.run(t, args...)
			require.NoError(err, output)
			loaded := fixture.load(t)
			assert.Equal(peopleRetention, loaded.Vector.People.RetentionPosture)
			assert.Equal("no_training", loaded.Vector.People.TrainingPosture)
		})
	}
}

func TestSetupProvidersCustomHostedEndpointNeedsExplicitConfiguration(t *testing.T) {
	for _, endpoint := range []string{"https://api.openai.com.example.test/v1", "https://localhost.example.test/v1", "https://embeddings.example.test/v1"} {
		t.Run(endpoint, func(t *testing.T) {
			require := require.New(t)

			assert := assert.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+fmt.Sprintf(`
[vector]
enabled = true
[vector.embeddings]
endpoint = %q
model = "embedding-test"
dimension = 768
`, endpoint))
			before := fixture.readConfig(t)
			output, err := fixture.run(t, "providers", "--yes")
			require.NoError(err, output)
			assert.Equal(before, fixture.readConfig(t))
			assert.False(fixture.load(t).Vector.People.Enabled)
			assert.Contains(output, "custom hosted provider")
		})
	}
}

func TestEmbeddingProviderNameUsesURLHost(t *testing.T) {
	for endpoint, want := range map[string]string{
		setupOpenAIEndpoint: "openai", setupVoyageEndpoint: "voyage",
		"https://API.OPENAI.COM:443/v1":  "openai",
		"http://api.openai.com/v1":       "custom",
		"https://api.openai.com:8443/v1": "custom",
		"http://localhost:11434/v1":      "local", "http://127.0.0.2:11434/v1": "local",
		"http://[::1]:11434/v1":                            "local",
		"https://localhost.example.test/v1":                "custom",
		"https://example.test/voyageai.com?host=127.0.0.1": "custom",
		"https://api.openai.com@example.test/v1":           "custom",
		"not a URL":                                        "custom", "": "",
	} {
		t.Run(endpoint, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal(want, embeddingProviderName(endpoint))
		})
	}
}

func TestSetupProvidersPostgresRequiresCompiledBackend(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`database_url = "postgres://localhost/setup_test"`)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	fixture.writeVisualManifest(t, filepath.Join(fixture.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
	output, err := fixture.run(t, "providers", "--yes", "--json")
	require.NoError(err, output)
	loaded := fixture.load(t)
	assert.Equal(pgvector.Available(), loaded.Vector.Enabled)
	assert.Equal(pgvector.Available(), loaded.Vector.Multimodal.Enabled)
	assert.Equal(pgvector.Available(), loaded.Vector.People.Enabled)
	previous := cfg
	cfg = loaded
	t.Cleanup(func() { cfg = previous })
	require.NoError(precheckVectorFeatures(loaded.DatabaseDSN(), loaded))
	if !pgvector.Available() {
		var result setupProvidersOutput
		require.NoError(json.Unmarshal([]byte(output), &result))
		assert.False(result.Applied)
		assert.Contains(output, "rebuild")
	}
}

func TestSetupProvidersRequiresExplicitSensitiveDecision(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
	output, err := fixture.run(t, append([]string{"providers", "--yes", "--json"}, explicitOpenAISetupFlags()...)...)
	require.ErrorContains(err, "--allow-sensitive")
	assert.False(fixture.load(t).People.Sweep.Enabled)
	assert.NotContains(fixture.load(t).People.Sweep.Providers, "openai")
	assert.Zero(fixture.checker.calls.Load())
	assert.Contains(output, "--allow-sensitive")

	output, err = fixture.run(t, append([]string{"providers", "--yes", "--allow-sensitive", "--json"}, explicitOpenAISetupFlags()...)...)
	require.NoError(err, output)
	assert.EqualValues(1, fixture.checker.calls.Load())
	profile, err := fixture.load(t).People.Sweep.Profile()
	require.NoError(err)
	consented, err := fixture.store.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(consented)
	assert.True(profile.AllowSensitive)
}

func TestSetupReportsMissingSharedPeopleKeyFile(t *testing.T) {
	cfg := newSetupProvidersFixture(t, setupProvidersMinimalConfig).load(t)
	shared := peoplesweep.SharedProvider{Label: "Local app", Endpoint: "http://localhost:8080/v1", Model: "model", KeyFile: filepath.Join(t.TempDir(), "key")}
	cfg.People.Sweep = productionPersonSweepConfig(shared.ProviderConfig())
	env := setupEnvironment{consent: &setupConsentState{PersonInference: true}}
	lane := peopleInferenceLane(cfg, env)
	assert.Equal(t, laneStatePending, lane.State)
	assert.Contains(t, lane.Reason, "shared provider key file unavailable")

	require.NoError(t, fileutil.SecureWriteFile(shared.KeyFile, []byte("synthetic-key"), 0o600))
	assert.Equal(t, laneStateOn, peopleInferenceLane(cfg, env).State)
}

func TestSetupReportsCheckStoredPeopleCredential(t *testing.T) {
	for _, kind := range []string{"valid", "missing", "malformed", "legacy scheme"} {
		t.Run(kind, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			loaded := fixture.load(t)
			loaded.People.Sweep = productionPersonSweepConfig(productionPersonSweepProvider(
				peoplesweep.ProtocolOpenAIResponses, peoplesweep.AuthBearer,
				peoplesweep.CredentialStored, peoplesweep.OutputModeNativeJSONSchema,
			))
			// The key's scheme comes from the profile, so a legacy file's scheme is ignored.
			switch kind {
			case "valid":
				savePeopleCredentialForTest(t, peoplesweep.NewStoredCredentials(loaded.TokensDir()), "production",
					loaded.People.Sweep.Providers["production"].Endpoint, "synthetic-sweep-key")
			case "malformed":
				writeLegacyPeopleCredentialForTest(t, loaded.TokensDir(), "production", "invalid JSON")
			case "legacy scheme":
				writeLegacyPeopleCredentialForTest(t, loaded.TokensDir(), "production",
					`{"scheme":"x_api_key","value":"synthetic-sweep-key"}`)
			}
			consent := &setupConsentState{PersonInference: true}
			deps := defaultSetupStatusDeps()
			deps.agents = nil
			deps.config = func() *config.Config { return loaded }
			readEnvironment := deps.environment
			deps.environment = func(command *cobra.Command, c *config.Config) setupEnvironment {
				env := readEnvironment(command, c)
				env.consent = consent
				return env
			}
			command := newSetupStatusCommand(deps)
			command.SetArgs([]string{"--json"})
			var out bytes.Buffer
			command.SetOut(&out)
			require.NoError(command.ExecuteContext(t.Context()))
			var status laneReport
			require.NoError(json.Unmarshal(out.Bytes(), &status))
			assert.NotContains(out.String(), "synthetic-sweep-key")
			out.Reset()
			providerDeps := fixture.deps(t)
			providerDeps.consentState = func(context.Context, *config.Config) *setupConsentState { return consent }
			require.NoError(writeSetupProvidersResult(command, providerDeps, loaded, &setupProvidersPlan{}, setupProvidersOptions{jsonOutput: true}, false, nil))
			var result setupProvidersOutput
			require.NoError(json.Unmarshal(out.Bytes(), &result))
			for _, report := range []laneReport{status, result.Report} {
				lane := findLane(t, report, lanePeopleInference)
				if kind == "valid" || kind == "legacy scheme" {
					assert.Equal(laneStateOn, lane.State)
				} else {
					assert.Equal(laneStatePending, lane.State)
					assert.Contains(lane.Reason, "credential")
					assert.Contains(lane.Next, "msgvault person provider check production")
					assert.Contains(lane.Next, "msgvault person provider add <new-name> --credential-env <KEY_ENV>")
				}
			}
			if kind == "missing" {
				assert.NoDirExists(loaded.TokensDir(), "status must not create credential directories")
			}
		})
	}
}

func TestSetupProvidersPreservesExplicitSchedules(t *testing.T) {
	for _, manifest := range []bool{false, true} {
		for _, schedule := range []struct {
			name, toml, cron string
			runAfterSync     bool
		}{
			{name: "manual", toml: "cron = \"\"\nrun_after_sync = false"},
			{name: "sync only", toml: "cron = \"\"\nrun_after_sync = true", runAfterSync: true},
			{name: "custom cron", toml: "cron = \"15 4 * * *\"\nrun_after_sync = false", cron: "15 4 * * *"},
			{name: "unset", cron: setupEmbedCron, runAfterSync: true},
			{name: "cron disabled", toml: "cron = \"\"", runAfterSync: true},
			{name: "sync disabled", toml: "run_after_sync = false", cron: setupEmbedCron},
		} {
			t.Run(fmt.Sprintf("%s/manifest=%t", schedule.name, manifest), func(t *testing.T) {
				require := require.New(t)

				assert := assert.New(t)
				fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+
					"\n[vector.embed.schedule]\n"+schedule.toml+
					"\n[vector.multimodal.schedule]\n"+schedule.toml+"\n")
				fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
				if manifest {
					fixture.writeVisualManifest(t, filepath.Join(fixture.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
				}
				output, err := fixture.run(t, "providers", "--yes")
				require.NoError(err, output)
				loaded := fixture.load(t)
				assert.Equal(schedule.cron, loaded.Vector.Embed.Schedule.Cron)
				assert.Equal(schedule.runAfterSync, loaded.Vector.Embed.Schedule.RunAfterSync)
				assert.Equal(schedule.cron, loaded.Vector.Multimodal.Schedule.Cron)
				assert.Equal(schedule.runAfterSync, loaded.Vector.Multimodal.Schedule.RunAfterSync)
			})
		}
	}
}

func TestSetupProvidersCreatesMissingConfigFile(t *testing.T) {
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, "")
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey

	output, err := fixture.run(t, "providers", "--yes")
	require.NoError(err, output)
	loaded := fixture.load(t)
	require.True(loaded.Vector.Enabled)
	require.Equal(setupVoyageTextModel, loaded.Vector.Embeddings.Model)
}

func TestSetupProvidersEnablesVisualLaneWhenManifestExists(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	manifest := filepath.Join(fixture.dir, setupVoyageManifestName)
	fixture.writeVisualManifest(t, manifest, voyage.CapabilityQueryText)

	output, err := fixture.run(t, "providers", "--yes")
	require.NoError(err, output)

	loaded := fixture.load(t)
	assert.True(loaded.Vector.Multimodal.Enabled)
	assert.Equal(manifest, loaded.Vector.Multimodal.CapabilitiesFile)
	assert.True(loaded.Vector.Multimodal.Schedule.RunAfterSync)
	assert.Equal(setupEmbedCron, loaded.Vector.Multimodal.Schedule.Cron)
	assert.Contains(output, "msgvault multimodal build --yes")
}

func TestSetupProvidersExplicitOpenAIOnboardsInference(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey

	output, err := fixture.run(t, append([]string{"providers", "--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...)...)
	require.NoError(err, output)

	loaded := fixture.load(t)
	assert.True(loaded.Vector.Enabled)
	assert.Equal(vector.APIFormatOpenAI, loaded.Vector.Embeddings.EffectiveAPIFormat())
	assert.Equal(setupOpenAITextModel, loaded.Vector.Embeddings.Model)
	assert.Equal(setupOpenAITextDim, loaded.Vector.Embeddings.Dimension)
	assert.Equal(setupOpenAIKeyEnv, loaded.Vector.Embeddings.APIKeyEnv)
	assert.Equal("builtin", loaded.Vector.Multimodal.Provider)

	sweep := loaded.People.Sweep
	require.True(sweep.Enabled)
	assert.Equal("openai", sweep.Provider.Name)
	profile := sweep.Providers["openai"]
	assert.Equal(peoplesweep.ProtocolOpenAIChat, profile.Protocol)
	assert.Equal(setupOpenAIEndpoint, profile.Endpoint)
	assert.Equal("gpt-5.6-luna", profile.Model)
	assert.Equal("openai", profile.PresetID)
	assert.Empty(profile.ReasoningEffort)
	assert.Equal(peoplesweep.CredentialEnv, profile.Credential)
	assert.Equal(setupOpenAIKeyEnv, profile.CredentialEnv)
	assert.Equal("2025-01-01", profile.SourceSince)
	assert.True(profile.AllowSensitive)
	assert.ElementsMatch([]peoplesweep.SourceClass{peoplesweep.SourceConversationText, peoplesweep.SourceMeetingText}, profile.AllowedSources)

	// The onboarding went through the real add, check, consent, and use gates.
	fingerprint, err := sweep.Profile()
	require.NoError(err)
	checked, err := fixture.store.HasSuccessfulPersonInferenceCheck(t.Context(), fingerprint.Fingerprint)
	require.NoError(err)
	assert.True(checked)
	consented, err := fixture.store.HasActivePersonInferenceConsent(t.Context(), fingerprint.Fingerprint)
	require.NoError(err)
	assert.True(consented)
	assert.EqualValues(1, fixture.checker.calls.Load())

	assert.Contains(output, "no conversation-window context")
	assert.Contains(output, "msgvault person track <person-id>")
	assert.NotContains(output, setupProvidersTestKey)

	// Status now reports the sweep on with an active consent.
	status, err := fixture.run(t, "status", "--json")
	require.NoError(err, status)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(status), &report))
	inference := findLane(t, report, lanePeopleInference)
	assert.Equal(laneStateOn, inference.State)
	assert.Equal(consentActive, inference.Consent)
	assert.Equal("gpt-5.6-luna", inference.Model)
}

func TestSetupProvidersSelectsExplicitHTTPPresets(t *testing.T) {
	for _, test := range []struct {
		provider, endpoint, credentialEnv string
	}{
		{provider: "openrouter", endpoint: "https://openrouter.ai/api/v1", credentialEnv: "OPENROUTER_KEY"},
		{provider: "venice", endpoint: "https://api.venice.ai/api/v1", credentialEnv: "VENICE_KEY"},
	} {
		t.Run(test.provider, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			fixture.env[test.credentialEnv] = setupProvidersTestKey
			model := test.provider + "/model"
			output, err := fixture.run(t, "providers", "--provider", test.provider, "--model", model,
				"--credential-env", test.credentialEnv, "--retention-posture", "operator_asserted",
				"--training-posture", "operator_asserted", "--allow-sensitive", "--yes")
			require.NoError(err, output)
			sweep := fixture.load(t).People.Sweep
			require.True(sweep.Enabled)
			provider := sweep.Providers[test.provider]
			assert.Equal(test.provider, provider.PresetID)
			assert.Equal(test.endpoint, provider.Endpoint)
			assert.Equal(model, provider.Model)
			assert.Equal(test.credentialEnv, provider.CredentialEnv)
			assert.Equal("operator_asserted", provider.RetentionPosture)
		})
	}
}

func TestSetupProvidersDoesNotInferPeopleProviderFromEmbeddingKey(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
	output, err := fixture.run(t, "providers", "--allow-sensitive", "--yes")
	require.NoError(err, output)
	loaded := fixture.load(t)
	assert.True(loaded.Vector.Enabled)
	assert.False(loaded.People.Sweep.Enabled)
	assert.NotContains(loaded.People.Sweep.Providers, "openai")
	status, err := fixture.run(t, "status", "--json")
	require.NoError(err, status)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(status), &report))
	assert.Contains(findLane(t, report, lanePeopleInference).Reason, "--provider")
}

func TestSetupStatusPeopleInferenceHintsIncludeRequiredPresetFlags(t *testing.T) {
	const codexNext = "msgvault person provider enroll-codex <name> --source conversation_text --source-since <YYYY-MM-DD> --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false>"
	for _, test := range []struct {
		name      string
		openAIKey bool
		wantNext  string
	}{
		{name: "OpenAI key present", openAIKey: true, wantNext: "msgvault setup providers --provider openai --model <model-id> --credential-env OPENAI_API_KEY --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false> --yes"},
		{name: "no key", wantNext: "msgvault setup providers --provider <openai|openrouter|venice> --model <model-id> --credential-env <KEY_ENV> --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false> --yes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			if test.openAIKey {
				fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
			}
			output, err := fixture.run(t, "status", "--json")
			require.NoError(err, output)
			var report laneReport
			require.NoError(json.Unmarshal([]byte(output), &report))
			lane := findLane(t, report, lanePeopleInference)
			assert.Equal([]string{test.wantNext, codexNext}, lane.Next)
			human, err := fixture.run(t, "status")
			require.NoError(err, human)
			assert.Contains(human, "next: "+codexNext)
		})
	}
}

func TestSetupProvidersNoSelectionPlanShowsCompletePresetCommand(t *testing.T) {
	const codexNext = "msgvault person provider enroll-codex <name> --source conversation_text --source-since <YYYY-MM-DD> --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false>"
	for _, test := range []struct {
		name      string
		openAIKey bool
		wantNext  string
	}{
		{name: "OpenAI key present", openAIKey: true, wantNext: "msgvault setup providers --provider openai --model <model-id> --credential-env OPENAI_API_KEY --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false> --yes"},
		{name: "no key", wantNext: "msgvault setup providers --provider <openai|openrouter|venice> --model <model-id> --credential-env <KEY_ENV> --retention-posture <retention-posture> --training-posture <training-posture> --allow-sensitive=<true|false> --yes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			if test.openAIKey {
				fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
			}
			output, err := fixture.run(t, "providers", "--dry-run", "--json")
			require.NoError(err, output)
			var result setupProvidersOutput
			require.NoError(json.Unmarshal([]byte(output), &result))
			var inference setupLanePlan
			for _, lane := range result.Plan {
				if lane.Lane == lanePeopleInference {
					inference = lane
					break
				}
			}
			require.Equal(lanePeopleInference, inference.Lane)
			assert.Contains(inference.Reason, test.wantNext)
			assert.Contains(inference.Reason, codexNext)
			assert.False(result.Applied)
			human, err := fixture.run(t, "providers", "--dry-run")
			require.NoError(err, human)
			assert.Contains(human, codexNext)
		})
	}
}

func TestSetupProvidersNamedPresetRequiresModel(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env["VENICE_KEY"] = setupProvidersTestKey
	_, err := fixture.run(t, "providers", "--provider", "venice", "--credential-env", "VENICE_KEY",
		"--retention-posture", "operator_asserted", "--training-posture", "operator_asserted", "--allow-sensitive", "--yes")
	require.ErrorContains(err, "--model")
	assert.NotContains(fixture.readConfig(t), "preset_id")
	status, err := fixture.run(t, "status", "--json")
	require.NoError(err, status)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(status), &report))
	assert.Contains(findLane(t, report, lanePeopleInference).Reason, "--provider")
}

func TestSetupProvidersExplicitFalseSensitiveDecision(t *testing.T) {
	for _, preset := range []string{"openai", "venice"} {
		t.Run(preset, func(t *testing.T) {
			require := require.New(t)

			assert := assert.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			args := []string{"providers", "--yes", "--allow-sensitive=false"}
			if preset == "openai" {
				fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
				args = append(args, explicitOpenAISetupFlags()...)
			} else {
				fixture.env["VENICE_KEY"] = setupProvidersTestKey
				args = append(args, "--provider", "venice", "--model", "venice/model",
					"--credential-env", "VENICE_KEY", "--retention-posture", "operator_asserted",
					"--training-posture", "operator_asserted")
			}
			output, err := fixture.run(t, args...)
			require.NoError(err, output)
			provider := fixture.load(t).People.Sweep.Providers[preset]
			assert.False(provider.AllowSensitive)
			assert.Contains(output, "sensitive archive excerpts are excluded")
			assert.NotContains(output, "--allow-sensitive authorizes")
		})
	}
}

func TestSetupProvidersLocalOllamaFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[chat]
server = "http://localhost:11435"
[vector.embeddings]
api_key_env = "STALE_PROVIDER_KEY"
`)
	fixture.ollama = ollamaProbeResult{Reachable: true, Models: []string{"granite-embedding:30m", "gpt-oss-128k:latest"}}

	output, err := fixture.run(t, "providers", "--allow-sensitive")
	require.NoError(err, output)

	loaded := fixture.load(t)
	assert.True(loaded.Vector.Enabled)
	assert.Equal("http://localhost:11435/v1", loaded.Vector.Embeddings.Endpoint)
	assert.Equal(setupOllamaTextModel, loaded.Vector.Embeddings.Model)
	assert.Equal(384, loaded.Vector.Embeddings.Dimension)
	assert.Empty(loaded.Vector.Embeddings.DocumentPrefix)
	assert.Empty(loaded.Vector.Embeddings.QueryPrefix)
	assert.Equal(510, loaded.Vector.Embeddings.MaxInputChars)
	assert.Empty(loaded.Vector.Embeddings.APIKeyEnv)

	sweep := loaded.People.Sweep
	require.True(sweep.Enabled)
	assert.Equal(setupOllamaProfile, sweep.Provider.Name)
	profile := sweep.Providers[setupOllamaProfile]
	assert.Equal("gpt-oss-128k", profile.Model)
	assert.Equal(peoplesweep.AuthNone, profile.Auth)
	assert.Equal(peoplesweep.CredentialNone, profile.Credential)
	assert.Equal("http://localhost:11435/v1", profile.Endpoint)
	assert.Contains(output, "stays on this machine")
	output, err = fixture.run(t, "status", "--json")
	require.NoError(err, output)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(output), &report))
	assert.Equal(laneStateOn, findLane(t, report, laneTextSearch).State)
}

func TestSetupProvidersOllamaOtherModelsUseBuiltin(t *testing.T) {
	for _, model := range []string{"nomic-embed-text:latest", "granite-embedding:278m", "granite-embedding:latest"} {
		t.Run(model, func(t *testing.T) {
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			fixture.tty = true
			fixture.confirm = true
			fixture.input = strings.NewReader("yes\n")
			fixture.ollama = ollamaProbeResult{Reachable: true, Models: []string{model}}
			output, err := fixture.run(t, "providers")
			require.NoError(t, err, output)
			loaded := fixture.load(t)
			assert.True(t, loaded.Vector.Embeddings.LocalOnly)
			assert.Empty(t, loaded.Vector.Embeddings.Endpoint)
			assert.Equal(t, embedlocal.Granite30MModel, loaded.Vector.Embeddings.Model)
		})
	}
}

func TestSetupProvidersOllamaGraniteTags(t *testing.T) {
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.ollama = ollamaProbeResult{Reachable: true, Models: []string{"granite-embedding:latest", "granite-embedding:30m"}}
	output, err := fixture.run(t, "providers", "--allow-sensitive")
	require.NoError(t, err, output)
	loaded := fixture.load(t)
	assert.Equal(t, "granite-embedding:30m", loaded.Vector.Embeddings.Model)
	assert.Equal(t, "http://localhost:11434/v1", loaded.Vector.Embeddings.Endpoint)
	assert.False(t, loaded.Vector.Embeddings.LocalOnly)
}

func TestSetupProvidersKeepsSavedOllamaNomic(t *testing.T) {
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[vector]
enabled = true
[vector.embeddings]
endpoint = "http://127.0.0.1:11434/v1"
model = "nomic-embed-text"
dimension = 768
document_prefix = "search_document: "
query_prefix = "search_query: "
max_input_chars = 2000
`)
	before := fixture.load(t).Vector.Embeddings
	fixture.ollama = ollamaProbeResult{Reachable: true, Models: []string{"granite-embedding:30m"}}
	output, err := fixture.run(t, "providers")
	require.NoError(t, err, output)
	assert.Equal(t, before, fixture.load(t).Vector.Embeddings)
}

func TestSetupProvidersOllamaWithoutChatModelSkipsInference(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.ollama = ollamaProbeResult{Reachable: true, Models: []string{"granite-embedding:30m"}}

	output, err := fixture.run(t, "providers")
	require.NoError(err, output)

	loaded := fixture.load(t)
	assert.True(loaded.Vector.Enabled)
	assert.Equal(setupOllamaTextModel, loaded.Vector.Embeddings.Model)
	// The embedding-only model is never promoted to the sweep's chat model.
	assert.False(loaded.People.Sweep.Enabled)
	assert.NotContains(loaded.People.Sweep.Providers, setupOllamaProfile)
	assert.Contains(output, "ollama pull gpt-oss-128k")
}

func TestSetupProvidersDisclosureListsInferenceSources(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
	fixture.env["MISTRAL_API_KEY"] = setupProvidersTestKey

	output, err := fixture.run(t, append([]string{"providers", "--dry-run", "--allow-sensitive"}, explicitOpenAISetupFlags()...)...)
	require.NoError(err, output)
	assert.Contains(output, "bounded evidence packets of conversation_text, meeting_text for tracked people")
	assert.Contains(output, "--allow-sensitive authorizes sending sensitive archive excerpts to OpenAI")
}

func TestSetupProvidersFailureRestoresConfig(t *testing.T) {
	for _, stage := range []string{"negotiate", "check", "consent", "selection"} {
		for _, content := range []string{"", setupProvidersMinimalConfig} {
			t.Run(fmt.Sprintf("%s/missing=%t", stage, content == ""), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				fixture := newSetupProvidersFixture(t, content)
				fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
				fixture.env["MISTRAL_API_KEY"] = setupProvidersTestKey
				before := fixture.readConfig(t)
				failure := errors.New("provider setup failed")
				deps := fixture.deps(t)
				deps.personProvider = func() personProviderCommandDeps {
					provider := fixture.personProviderDeps(t)
					switch stage {
					case "negotiate":
						provider.setup.negotiate = func(context.Context, peoplesweep.ProviderConfig, peoplesweep.Credential) (peoplesweep.NegotiatedCapabilities, error) {
							return peoplesweep.NegotiatedCapabilities{}, failure
						}
					case "check":
						fixture.checker.err = failure
					case "consent":
						openStore := provider.openStore
						provider.openStore = func() (personProviderStore, func(), error) {
							if fixture.checker.calls.Load() > 0 {
								return nil, nil, failure
							}
							return openStore()
						}
					case "selection":
						provider.openReadStore = func() (personProviderStore, func(), error) {
							return nil, nil, failure
						}
					}
					return provider
				}
				command := newSetupProvidersCommand(deps)
				command.SetArgs(append([]string{"--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...))
				command.SetOut(io.Discard)
				command.SetErr(io.Discard)

				err := command.ExecuteContext(t.Context())
				require.ErrorIs(err, failure)
				assert.Equal(before, fixture.readConfig(t))
				if content == "" {
					_, err := os.Stat(fixture.path)
					require.ErrorIs(err, os.ErrNotExist)
				}
				fixture.checker.err = nil
				output, err := fixture.run(t, append([]string{"providers", "--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...)...)
				require.NoError(err, output)
				assert.True(fixture.load(t).People.Sweep.Enabled)
			})
		}
	}
}

func TestSetupProvidersRollbackPreservesConcurrentConfig(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
	deps := fixture.deps(t)
	failure := errors.New("provider check failed")
	var concurrent config.ConfigFile
	deps.personProvider = func() personProviderCommandDeps {
		provider := fixture.personProviderDeps(t)
		provider.newChecker = func(peoplesweep.Config, personProviderStore, personProviderSetupDeps) (personProviderChecker, error) {
			return callbackPersonProviderChecker(func(context.Context) (peoplesweep.StructuredResponse, error) {
				before, err := config.ReadConfigFile(fixture.path)
				require.NoError(err)
				concurrent, err = config.EditConfigTables(fixture.path, before.ETag, []config.TableEdit{{
					Path: []string{"activity"}, Values: map[string]any{"schedule": "0 * * * *"},
				}})
				require.NoError(err)
				return peoplesweep.StructuredResponse{}, failure
			}), nil
		}
		return provider
	}
	command := newSetupProvidersCommand(deps)
	command.SetArgs(append([]string{"--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)

	err := command.ExecuteContext(t.Context())
	require.ErrorIs(err, failure)
	require.ErrorIs(err, config.ErrConfigConflict)
	assert.Equal(string(concurrent.Content), fixture.readConfig(t))
}

func TestSetupProvidersDryRunWritesNothing(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	before := fixture.readConfig(t)

	output, err := fixture.run(t, "providers", "--dry-run")
	require.NoError(err, output)
	assert.Equal(before, fixture.readConfig(t))
	assert.Contains(output, "Dry run: nothing written.")
	assert.Contains(output, "Voyage AI ("+setupVoyageEndpoint+") receives:")
	assert.Contains(output, "message, chat, and meeting text")
}

func TestSetupProvidersRequiresConsentWithoutTerminal(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	before := fixture.readConfig(t)

	_, err := fixture.run(t, "providers")
	require.ErrorContains(err, "--yes")
	require.ErrorContains(err, gateVoyage)
	assert.Equal(before, fixture.readConfig(t))
}

func TestSetupProvidersKeepsConfiguredTextLane(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[vector]
enabled = true

[vector.embeddings]
endpoint = "https://api.openai.com/v1"
api_key_env = "OPENAI_API_KEY"
model = "text-embedding-3-large"
dimension = 3072
`)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey

	output, err := fixture.run(t, append([]string{"providers", "--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...)...)
	require.NoError(err, output)

	loaded := fixture.load(t)
	assert.Equal("text-embedding-3-large", loaded.Vector.Embeddings.Model)
	assert.Equal(3072, loaded.Vector.Embeddings.Dimension)
	assert.Equal(vector.APIFormatOpenAI, loaded.Vector.Embeddings.EffectiveAPIFormat())
	// The unset lanes still gained defaults.
	assert.True(loaded.Vector.People.Enabled)
	assert.True(loaded.People.Sweep.Enabled)
	assert.Contains(output, "embeddings build --full-rebuild")
}

func TestSetupProvidersRefusesConfiguredRemote(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey
	deps := fixture.deps(t)
	deps.remoteConfigured = func() bool { return true }
	root := &cobra.Command{Use: "msgvault"}
	root.AddCommand(newSetupProvidersCommand(deps))
	root.SetArgs([]string{"providers", "--yes"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)

	err := root.ExecuteContext(t.Context())
	require.ErrorContains(err, "remote daemon")
	assert.Equal(strings.ReplaceAll(setupProvidersMinimalConfig, "{{DIR}}", filepath.ToSlash(fixture.dir)), fixture.readConfig(t))
}

func TestSetupStatusWithoutProviderKeepsKeywordSearchAvailable(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	output, err := fixture.run(t, "status", "--json")
	require.NoError(err, output)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(output), &report))

	text := findLane(t, report, "text_search")
	assert.Equal("Search by meaning (messages, chats, meetings)", text.Label)
	assert.Equal(laneStateOff, text.State)
	assert.Equal("keyword search works; set up search by meaning for semantic matches", text.Reason)
	assert.Equal([]string{"msgvault setup providers --local-embeddings"}, text.Next)
	assert.Equal("requires search by meaning", findLane(t, report, lanePersonSearch).Reason)
}

func TestSetupStatusReportsPendingLanesForPresentKeys(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupVoyageKeyEnv] = setupProvidersTestKey

	output, err := fixture.run(t, "status", "--json")
	require.NoError(err, output)
	var report laneReport
	require.NoError(json.Unmarshal([]byte(output), &report))

	text := findLane(t, report, laneTextSearch)
	assert.Equal(laneStatePending, text.State)
	assert.Equal([]string{"msgvault setup providers"}, text.Next)
	visual := findLane(t, report, laneVisualSearch)
	assert.Equal(laneStatePending, visual.State)
	activity := findLane(t, report, laneActivity)
	assert.Equal(laneStateOn, activity.State)
	assert.Equal("cron 17 * * * *", activity.Schedule)
	media := findLane(t, report, laneMediaPolicy)
	assert.Contains(media.Reason, "beeper scope all")
	assert.Contains(media.Reason, "imessage scope all")
	assert.Contains(media.Reason, "matrix scope")
	assert.Equal([]string{"search_people", "get_person_notes", "get_person_relationship", "search_person_files"}, report.MCPTools)

	human, err := fixture.run(t, "status")
	require.NoError(err, human)
	assert.Contains(human, "LANE")
	assert.Contains(human, "Search by meaning (messages, chats, meetings)")
	assert.Contains(human, "MCP tools live with this configuration")
}

func findLane(t *testing.T, report laneReport, lane string) laneStatus {
	t.Helper()
	require := require.New(t)
	for _, item := range report.Lanes {
		if item.Lane == lane {
			return item
		}
	}
	require.Failf("lane missing", "lane %q not in report", lane)
	return laneStatus{}
}

func TestSetupProvidersRejectsExplicitProviderWhenSweepEnabled(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
	fixture.env[setupOpenAIKeyEnv] = setupProvidersTestKey
	args := append([]string{"providers", "--yes", "--allow-sensitive"}, explicitOpenAISetupFlags()...)
	_, err := fixture.run(t, args...)
	require.NoError(err)
	before, err := os.ReadFile(fixture.path)
	require.NoError(err)
	_, err = fixture.run(t, "providers", "--provider", "venice", "--model", "venice/model", "--credential-env", "VENICE_KEY", "--retention-posture", "operator_asserted", "--training-posture", "operator_asserted", "--allow-sensitive", "--yes")
	require.ErrorContains(err, "people sweep is already enabled")
	after, err := os.ReadFile(fixture.path)
	require.NoError(err)
	assert.Equal(before, after)
}

func TestSetupProvidersLocalDownloadTransaction(t *testing.T) {
	for _, tc := range []struct {
		name, input  string
		args         []string
		tty, enabled bool
	}{
		{name: "accept", tty: true, input: "yes\n", enabled: true},
		{name: "decline", tty: true, input: "no\n"},
		{name: "implicit nonterminal", args: []string{"--yes", "--json"}},
		{name: "yes alone", tty: true, args: []string{"--yes"}},
		{name: "explicit nonterminal", args: []string{"--local-embeddings"}, enabled: true},
		{name: "explicit yes", args: []string{"--local-embeddings", "--yes"}, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			fixture.tty, fixture.confirm = tc.tty, true
			command := newSetupProvidersCommand(fixture.deps(t))
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(io.Discard)
			command.SetIn(strings.NewReader(tc.input))
			command.SetArgs(tc.args)
			require.NoError(command.ExecuteContext(t.Context()), output.String())
			loaded := fixture.load(t)
			assert.Equal(tc.enabled, loaded.Vector.Enabled)
			assert.Equal(tc.enabled, loaded.Vector.Embeddings.LocalOnly)
			assert.Equal(tc.enabled, loaded.Vector.People.Enabled)
			if !tc.enabled {
				assert.Contains(output.String(), "msgvault setup providers --local-embeddings")
				if tc.name == "implicit nonterminal" {
					var result setupProvidersOutput
					require.NoError(json.Unmarshal(output.Bytes(), &result))
					assert.Equal(laneStatePending, findLane(t, result.Report, laneTextSearch).State)
				}
			}
		})
	}
}

func TestSetupProvidersExplicitLocalSwitch(t *testing.T) {
	for _, tc := range []struct {
		model string
		tty   bool
	}{
		{"nomic-embed-text", false},
		{"nomic-embed-text:latest", false},
		{"nomic-embed-text:v1.5", false},
		{"other-model", true},
		{"other-model", false},
	} {
		t.Run(fmt.Sprintf("%s/terminal=%t", tc.model, tc.tty), func(t *testing.T) {
			model := tc.model
			assert, require := assert.New(t), require.New(t)
			content := setupProvidersMinimalConfig + "\n[chat]\nserver = \"http://ollama.example.com:11434\"\n"
			content += fmt.Sprintf("\n[vector]\nenabled = true\n[vector.embeddings]\nendpoint = \"http://127.0.0.1:11434/v1\"\nmodel = %q\ndimension = 768\nmax_input_chars = 1000\ndocument_prefix = \"document: \"\nquery_prefix = \"query: \"\n", model)
			fixture := newSetupProvidersFixture(t, content)
			fixture.tty = tc.tty
			fixture.confirm = true
			before := fixture.load(t).Vector.GenerationFingerprint()
			deps := fixture.deps(t)
			deps.localEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
				assert.True(opts.SkipOllama)
				return "", embedlocal.ErrNotFound
			}
			command := newSetupProvidersCommand(deps)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(&output)
			command.SetIn(strings.NewReader(""))
			args := []string{"--local-embeddings"}
			if model != "other-model" {
				args = append(args, "--yes", "--json")
			}
			command.SetArgs(args)
			require.NoError(command.ExecuteContext(t.Context()))
			after := fixture.load(t)
			assert.True(after.Vector.Embeddings.LocalOnly)
			assert.Equal("local", textSearchLane(after, setupEnvironment{}).Provider)
			build := "msgvault embeddings build --full-rebuild --yes"
			if strings.HasPrefix(model, "nomic-embed-text") {
				assert.Equal(model, after.Vector.Embeddings.Model)
				assert.Equal("document: ", after.Vector.Embeddings.DocumentPrefix)
				assert.Equal("query: ", after.Vector.Embeddings.QueryPrefix)
				assert.Equal(1000, after.Vector.Embeddings.MaxInputChars)
				assert.Equal(before, after.Vector.GenerationFingerprint())
				build = "msgvault embeddings build --yes"
			} else {
				assert.Contains(output.String(), "search by meaning is unavailable until you rebuild the index")
				assert.Contains(output.String(), "295000000 bytes")
				assert.NotContains(output.String(), "[y/N]")
			}
			assert.Contains(output.String(), build)
		})
	}
}

func TestSetupProvidersLocalSkipsVoyage(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			f := newSetupProvidersFixture(t, setupProvidersMinimalConfig+fmt.Sprintf("\n[vector.multimodal]\nprovider = \"voyage\"\nenabled = %t\n", enabled))
			f.env[setupVoyageKeyEnv] = setupProvidersTestKey
			f.writeVisualManifest(t, filepath.Join(f.dir, setupVoyageManifestName), voyage.CapabilityQueryText)
			output, err := f.run(t, "providers", "--local-embeddings")
			require.NoError(t, err, output)
			assert.Contains(t, output, "msgvault setup providers to set up Voyage picture search")
			loaded := f.load(t)
			assert.True(t, loaded.Vector.Embeddings.LocalOnly)
			assert.Equal(t, enabled, loaded.Vector.Multimodal.Enabled)
			assert.Empty(t, loaded.Vector.Multimodal.CapabilitiesFile)
			assert.False(t, setupConsentFromStore(t.Context(), loaded, f.store).Visual)
		})
	}
}

func TestSetupProvidersFailedLocalSwitchKeepsSavedProvider(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+`
[vector]
enabled = true
[vector.embeddings]
endpoint = "http://127.0.0.1:11434/v1"
model = "nomic-embed-text"
dimension = 768
[vector.people]
enabled = true
retention_posture = "declared"
training_posture = "declared"
`)
			fixture.tty = true
			before, err := os.ReadFile(fixture.path)
			require.NoError(err)
			deps := fixture.deps(t)
			deps.localInstall = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				approved, err := opts.Confirm(ctx, 295000000)
				require.True(approved)
				if err != nil {
					return embedlocal.Installation{}, fmt.Errorf("confirm download: %w", err)
				}
				return embedlocal.Installation{}, errors.New("disk full")
			}
			command := newSetupProvidersCommand(deps)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(io.Discard)
			command.SetIn(strings.NewReader("no\n"))
			command.SetArgs([]string{"--local-embeddings", fmt.Sprintf("--json=%t", jsonOutput)})
			require.NoError(command.ExecuteContext(t.Context()), output.String())
			after, err := os.ReadFile(fixture.path)
			require.NoError(err)
			assert.Equal(string(before), string(after))
			if jsonOutput {
				var result setupProvidersOutput
				require.NoError(json.Unmarshal(output.Bytes(), &result))
				assert.Equal(laneStateOn, findLane(t, result.Report, laneTextSearch).State)
				assert.False(result.Applied)
				assert.Equal([]string{"msgvault setup providers --local-embeddings"}, result.FollowUps)
				for _, lane := range result.Plan {
					if lane.Lane == laneTextSearch {
						assert.Equal(planActionPending, lane.Action)
						assert.Contains(lane.Reason, "disk full")
					}
				}
			} else {
				assert.Contains(output.String(), "295000000 bytes")
				assert.Contains(output.String(), "disk full")
				assert.NotContains(output.String(), "msgvault documents vectors build")
			}
		})
	}
}

func TestSetupProvidersReusesDiscoveredLocalServer(t *testing.T) {
	for _, args := range [][]string{nil, {"--local-embeddings"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			deps := fixture.deps(t)
			deps.localEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				return "http://127.0.0.1:54321/v1", nil
			}
			deps.localInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
				assert.Fail(t, "a discovered server needs no installation or download")
				return embedlocal.Installation{}, errors.New("unexpected installation")
			}
			command := newSetupProvidersCommand(deps)
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs(args)
			require.NoError(t, command.ExecuteContext(t.Context()))
			loaded := fixture.load(t)
			assert.True(t, loaded.Vector.Enabled)
			assert.True(t, loaded.Vector.Embeddings.LocalOnly)
		})
	}
}

func TestSetupProvidersDefaultOllamaProbeSelection(t *testing.T) {
	for _, server := range []string{"http://localhost:11434/", "http://127.0.0.1:11434", "http://localhost:11435"} {
		t.Run(server, func(t *testing.T) {
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig+fmt.Sprintf("\n[chat]\nserver = %q\n", server))
			deps := fixture.deps(t)
			probes, discoveries := 0, 0
			deps.probeOllama = func(_ context.Context, address string) ollamaProbeResult {
				probes++
				assert.Equal(t, strings.TrimRight(server, "/"), address)
				return ollamaProbeResult{}
			}
			deps.localEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
				discoveries++
				assert.Equal(t, server != "http://localhost:11435", opts.SkipOllama)
				return "", embedlocal.ErrNotFound
			}
			detectSetupProviders(t.Context(), fixture.load(t), deps, setupProvidersOptions{})
			assert.Equal(t, 1, probes)
			assert.Equal(t, 1, discoveries)
		})
	}
}

func TestSetupStatusAgents(t *testing.T) {
	for _, name := range []string{"text", "json", "error", "interrupted", "no_agents"} {
		t.Run(name, func(t *testing.T) {
			fixture := newSetupProvidersFixture(t, setupProvidersMinimalConfig)
			row := agentsetup.Row{Agent: "claude", AgentName: "Claude Code", Piece: "skills", State: agentsetup.StateOK}
			if name == "text" {
				row.Status = agentsetup.Status{State: agentsetup.StateMissing, NextStep: "msgvault agent setup"}
			}
			var output, errOutput bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			command := newSetupStatusCommand(setupStatusDeps{
				config: func() *config.Config { return fixture.load(t) },
				environment: func(*cobra.Command, *config.Config) setupEnvironment {
					return setupEnvironment{lookupEnv: fixture.lookupEnv, fileExists: defaultFileExists}
				},
				agents: func(context.Context) (agentsetup.Report, error) {
					switch name {
					case "no_agents":
						return agentsetup.Report{}, nil
					case "error":
						return agentsetup.Report{}, errors.New("agent check failed")
					case "interrupted":
						cancel()
						return agentsetup.Report{}, context.Canceled
					default:
						return agentsetup.Report{Rows: []agentsetup.Row{row}}, nil
					}
				},
			})
			command.SilenceUsage = true
			command.SetOut(&output)
			command.SetErr(&errOutput)
			if name == "json" || name == "error" || name == "interrupted" {
				command.SetArgs([]string{"--json"})
			} else {
				command.SetArgs([]string{})
			}
			err := command.ExecuteContext(ctx)
			if name == "interrupted" {
				require.ErrorIs(t, err, context.Canceled)
				assert.Empty(t, output.String())
				return
			}
			require.NoError(t, err)
			switch name {
			case "text":
				text := output.String()
				assert.Contains(t, text, "Claude Code")
				assert.Contains(t, text, "msgvault agent setup")
				assert.NotContains(t, text, "afterwards")
				assert.Less(t, strings.Index(text, "MCP tools live"), strings.Index(text, "Agents:"))
				assert.Less(t, strings.Index(text, "Agents:"), strings.Index(text, "Config:"))
			case "json":
				var report laneReport
				require.NoError(t, json.Unmarshal(output.Bytes(), &report))
				assert.Equal(t, []agentsetup.Row{row}, report.Agents)
			case "error":
				assert.Contains(t, errOutput.String(), "check agents: agent check failed\n")
				assert.NotContains(t, output.String(), `"agents"`)
			case "no_agents":
				assert.Empty(t, errOutput.String())
				assert.NotContains(t, output.String(), "Agents:")
			}
		})
	}
}

func TestSetupProvidersConfiguredVisualCredentials(t *testing.T) {
	for _, tt := range []struct {
		name, provider, keyEnv, keyValue string
		googleErr                        error
		enabled                          bool
		alreadyEnabled                   bool
	}{
		{name: "anonymous kit", provider: "kit", enabled: true},
		{name: "keyed kit", provider: "kit", keyEnv: "EMBED_KEY", keyValue: "key", enabled: true},
		{name: "missing kit key", provider: "kit", keyEnv: "EMBED_KEY"},
		{name: "vertex credentials", provider: "vertex", enabled: true},
		{name: "missing vertex credentials", provider: "vertex", googleErr: errors.New("missing credentials")},
		{name: "already enabled", provider: "kit", enabled: true, alreadyEnabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, model := "https://embed.example.com/v1", "model"
			if tt.provider == "vertex" {
				endpoint = "https://us-central1-aiplatform.googleapis.com/v1/projects/project-a/locations/us-central1/publishers/google/models"
				model = "gemini-embedding-2"
			}
			content := fmt.Sprintf("[vector.multimodal]\nprovider = %q\nendpoint = %q\nmodel = %q\ndimension = 1024\napi_key_env = %q\n", tt.provider, endpoint, model, tt.keyEnv)
			if tt.alreadyEnabled {
				content += "enabled = true\n"
			}
			fixture := newSetupProvidersFixture(t, content)
			fixture.google = func() error { return tt.googleErr }
			if tt.keyValue != "" {
				fixture.env[tt.keyEnv] = tt.keyValue
			}
			output, err := fixture.run(t, "providers", "--yes")
			require.NoError(t, err)
			cfg := fixture.load(t)
			assert.Equal(t, tt.enabled, cfg.Vector.Multimodal.Enabled)
			assert.Equal(t, tt.provider, cfg.Vector.Multimodal.Provider)
			if tt.enabled && !tt.alreadyEnabled {
				assert.Contains(t, output, "msgvault multimodal build --yes")
			}
			if tt.alreadyEnabled {
				assert.Contains(t, output, "already enabled")
			}
		})
	}
}

const serverSetupOllamaText = `[vector]
enabled = true
[vector.embeddings]
endpoint = "http://127.0.0.1:11434/v1"
model = "nomic-embed-text"
dimension = 768
document_prefix = "search_document: "
query_prefix = "search_query: "
`

const serverSetupVoyagePhotos = `[vector.multimodal]
enabled = true
capabilities_file = "{{DIR}}/capabilities.json"
`

func serverSetupArgs(model string, dimensions int, extra ...string) []string {
	return append([]string{"providers", "--embedding-server", "https://server.example/v1",
		"--embedding-model", model, "--embedding-dimensions", strconv.Itoa(dimensions)}, extra...)
}

func serverSetupOptions(model string, dimensions int) setupProvidersOptions {
	return setupProvidersOptions{embeddingServer: "https://server.example/v1", embeddingModel: model, embeddingDimensions: dimensions}
}

// serverSetupSteps records the daemon steps a server switch runs, so tests
// can check their order without a daemon or embedding server.
type serverSetupSteps struct {
	calls []string
	fail  map[string]error
}

func (s *serverSetupSteps) record(name string) error {
	s.calls = append(s.calls, name)
	return s.fail[name]
}

func (s *serverSetupSteps) install(deps *setupProvidersDeps) {
	deps.restart = func(*cobra.Command, *config.Config) error { return s.record("restart") }
	deps.personConsent = func(*cobra.Command) error { return s.record("consent") }
	deps.textBuild = func(*cobra.Command) error { return s.record("text") }
	deps.visualBuild = func(*cobra.Command) error { return s.record("visual") }
}

func runServerSetup(t *testing.T, deps setupProvidersDeps, input io.Reader, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault", SilenceErrors: true, SilenceUsage: true}
	setup := &cobra.Command{Use: "setup"}
	setup.AddCommand(newSetupProvidersCommand(deps))
	root.AddCommand(setup)
	root.SetArgs(append([]string{"setup"}, args...))
	if input == nil {
		input = strings.NewReader("")
	}
	root.SetIn(input)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.ExecuteContext(t.Context())
	return stdout.String(), err
}

func TestEmbeddingServerPlansEachLane(t *testing.T) {
	for _, tc := range []struct {
		name       string
		config     string
		manifest   []string
		model      string
		dimensions int
		wantText   string
		wantVisual string
		reason     string
		doc, query string
	}{
		{name: "gemini moves Ollama text and Voyage photos", config: serverSetupOllamaText + serverSetupVoyagePhotos,
			manifest: []string{voyage.CapabilityQueryText, voyage.CapabilityImagePNG}, model: "gemini-embedding-2", dimensions: 1024,
			wantText: planActionEnable, wantVisual: planActionEnable, doc: setupGeminiDocPrefix, query: setupGeminiQueryPrefix},
		{name: "text-only model leaves photos", config: serverSetupOllamaText + serverSetupVoyagePhotos,
			manifest: []string{voyage.CapabilityQueryText}, model: "nomic-embed-text", dimensions: 768,
			wantText: planActionEnable, wantVisual: planActionKeep, reason: "does not embed images", doc: setupNomicDocPrefix, query: setupNomicQueryPrefix},
		{name: "3072 dimensions leave photos", config: serverSetupOllamaText + serverSetupVoyagePhotos,
			manifest: []string{voyage.CapabilityQueryText}, model: "gemini-embedding-2", dimensions: 3072,
			wantText: planActionEnable, wantVisual: planActionKeep, reason: "1024", doc: setupGeminiDocPrefix, query: setupGeminiQueryPrefix},
		{name: "still GIF manifest keeps photos", config: serverSetupOllamaText + serverSetupVoyagePhotos,
			manifest: []string{voyage.CapabilityQueryText, voyage.CapabilityImageGIFStill}, model: "gemini-embedding-2", dimensions: 1024,
			wantText: planActionEnable, wantVisual: planActionKeep, reason: "still GIFs", doc: setupGeminiDocPrefix, query: setupGeminiQueryPrefix},
		{name: "unreadable manifest keeps photos", config: serverSetupOllamaText + serverSetupVoyagePhotos,
			model: "gemini-embedding-2", dimensions: 1024,
			wantText: planActionEnable, wantVisual: planActionKeep, reason: "capabilities.json", doc: setupGeminiDocPrefix, query: setupGeminiQueryPrefix},
		{name: "Nemotron uses search prefixes", config: serverSetupOllamaText + serverSetupVoyagePhotos, model: embedlocal.Nemotron35Embed8BModel, dimensions: 4096,
			wantText: planActionEnable, doc: "passage: ", query: "query: "},
		{name: "other models get no prefixes", config: serverSetupOllamaText, model: "custom-text", dimensions: 512,
			wantText: planActionEnable, wantVisual: planActionKeep, reason: "photos stay on builtin"},
		{name: "Voyage contextual text stays", config: `[vector]
enabled = true
[vector.embeddings]
api_format = "voyage-contextual"
endpoint = "https://api.voyageai.com/v1"
model = "voyage-context-4"
dimension = 1024
`, model: "gemini-embedding-2", dimensions: 1024, wantText: planActionKeep, wantVisual: planActionEnable, reason: "contextual"},
		{name: "disabled vector search stays disabled", config: "[vector]\nenabled = false\n", model: "gemini-embedding-2", dimensions: 1024,
			wantText: planActionSkip, wantVisual: planActionSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, tc.config)
			if tc.manifest != nil {
				f.writeVisualManifest(t, filepath.Join(f.dir, "capabilities.json"), tc.manifest...)
			}
			loaded := f.load(t)
			plan := planSetupProviders(loaded, setupDetection{}, serverSetupOptions(tc.model, tc.dimensions), time.Now())
			if tc.model == embedlocal.Nemotron35Embed8BModel {
				require.Len(t, plan.Lanes, 1)
				text := plan.Lanes[0]
				assert.Equal(t, planActionEnable, text.Action, text.Reason)
				assert.Empty(t, text.edits)
				values := config.ServerRecipeEdit(nemotronRecipe(loaded.Vector.Embeddings, plan.server)).Values
				assert.Equal(t, "kit", values["api_format"])
				assert.Equal(t, tc.model, values["model"])
				assert.Equal(t, tc.dimensions, values["dimension"])
				assert.Equal(t, tc.doc, values["document_prefix"])
				assert.Equal(t, tc.query, values["query_prefix"])
				snapshot, err := config.ReadConfigFile(loaded.ConfigFilePath())
				require.NoError(t, err)
				candidate, err := config.PreviewConfigTableEdits(snapshot, []config.TableEdit{config.ServerRecipeEdit(nemotronRecipe(loaded.Vector.Embeddings, plan.server))})
				require.NoError(t, err)
				next, err := loaded.ReloadConfigFile(candidate)
				require.NoError(t, err)
				assert.Equal(t, loaded.Vector.Multimodal, next.Vector.Multimodal)
				return
			}
			require.GreaterOrEqual(t, len(plan.Lanes), 3)
			text, visualLane := plan.Lanes[0], plan.Lanes[2]
			assert.Equal(t, tc.wantText, text.Action, text.Reason)
			assert.Equal(t, tc.wantVisual, visualLane.Action, visualLane.Reason)
			if tc.reason != "" {
				assert.Contains(t, text.Reason+" | "+visualLane.Reason, tc.reason)
			}
			if tc.wantText == planActionEnable {
				assert.NotContains(t, plan.Lanes[1].Reason, "custom hosted provider")
				require.Len(t, text.edits, 1)
				values := text.edits[0].Values
				assert.Equal(t, "kit", values["api_format"])
				assert.Equal(t, tc.model, values["model"])
				assert.Equal(t, tc.dimensions, values["dimension"])
				assert.Equal(t, tc.doc, values["document_prefix"])
				assert.Equal(t, tc.query, values["query_prefix"])
			}
			if tc.wantVisual == planActionEnable {
				require.Len(t, visualLane.edits, 1)
				assert.Equal(t, "kit", visualLane.edits[0].Values["provider"])
				assert.Equal(t, 1024, visualLane.edits[0].Values["dimension"])
			}
		})
	}
}

func TestEmbeddingServerKeepsKeyEnvOnlyForSameOrigin(t *testing.T) {
	f := newSetupProvidersFixture(t, `[vector]
enabled = true
[vector.embeddings]
endpoint = "https://server.example/old/v1"
model = "nomic-embed-text"
dimension = 768
api_key_env = "SERVER_KEY"
`)
	lane := planServerText(f.load(t), serverSetupOptions("nomic-embed-text", 768))
	assert.Equal(t, "SERVER_KEY", lane.edits[0].Values["api_key_env"])
	assert.NotContains(t, lane.Reason, "cleared")
	options := serverSetupOptions("nomic-embed-text", 768)
	options.embeddingServer = "https://other.example/v1"
	lane = planServerText(f.load(t), options)
	assert.Empty(t, lane.edits[0].Values["api_key_env"])
	assert.Contains(t, lane.Reason, "api_key_env SERVER_KEY is cleared")
}

func TestEmbeddingServerModelPrefixes(t *testing.T) {
	cases := []struct{ model, doc, query string }{
		{embedlocal.Granite30MModel, "", ""},
		{embedlocal.Nemotron35Embed8BModel, "passage: ", "query: "},
		{"nomic-ai/nomic-embed-text-v1.5-GGUF:F16", "search_document: ", "search_query: "},
		{"gemini-embedding-2", "title: none | text: ", "task: search result | query: "},
		{"unknown", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			doc, query := serverTextPrefixes(tc.model)
			assert.Equal(t, tc.doc, doc)
			assert.Equal(t, tc.query, query)
		})
	}
}

func TestEmbeddingServerRejectsIncompleteFlags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"providers", "--embedding-server", "https://server.example/v1"}, "required together"},
		{[]string{"providers", "--embedding-server", "https://server.example/v1", "--embedding-model", "m"}, "required together"},
		{serverSetupArgs(" ", 3), "required together"},
		{serverSetupArgs("m", 0), "required together"},
		{[]string{"providers", "--embedding-server", "", "--embedding-model", "", "--embedding-dimensions", "0"}, "required together"},
		{[]string{"providers", "--embedding-server", "https://server.example/v1/embed", "--embedding-model", "m", "--embedding-dimensions", "3"}, "must be a base URL"},
		{serverSetupArgs("m", 3, "--local-embeddings"), "none of the others can be"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			content := serverSetupOllamaText
			f := newSetupProvidersFixture(t, content)
			_, err := f.run(t, append(tc.args, "--yes")...)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, content, f.readConfig(t))
		})
	}
}

func TestEmbeddingServerPeoplePosturesUseExplicitAssertions(t *testing.T) {
	for _, tc := range []struct {
		name, embeddings, endpoint string
		wantFlags                  bool
	}{
		{"built-in to loopback", "local_only = true\n", "http://127.0.0.1:8080/v1", false},
		{"built-in to remote", "local_only = true\n", "https://server.example/v1", true},
		{"ollama to loopback", "endpoint = \"http://127.0.0.1:11434/v1\"\n", "http://127.0.0.1:8080/v1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "[vector]\nenabled = true\n[vector.embeddings]\n" + tc.embeddings + "model = \"nomic-embed-text\"\ndimension = 768\n[vector.people]\nenabled = true\nretention_posture = \"no retention\"\ntraining_posture = \"no training\"\n"
			f := newSetupProvidersFixture(t, content)
			deps := f.deps(t)
			(&serverSetupSteps{}).install(&deps)
			args := func(extra ...string) []string {
				return serverSetupArgs("nomic-embed-text", 768, append([]string{"--embedding-server", tc.endpoint}, extra...)...)
			}
			stdout, err := runServerSetup(t, deps, nil, args("--dry-run", "--json")...)
			require.NoError(t, err)
			var preview setupProvidersOutput
			require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
			index := slices.IndexFunc(preview.Plan, func(lane setupLanePlan) bool { return lane.Lane == lanePersonSearch })
			require.NotEqual(t, -1, index)
			if tc.wantFlags {
				assert.Equal(t, []string{"--retention-posture", "--training-posture"}, preview.Plan[index].RequiredFlags)
				_, err = runServerSetup(t, deps, nil, args("--yes")...)
				require.ErrorContains(t, err, "--retention-posture")
				return
			}
			assert.Empty(t, preview.Plan[index].RequiredFlags)
			_, err = runServerSetup(t, deps, nil, args("--yes")...)
			require.NoError(t, err)
			assert.Equal(t, "no retention", f.load(t).Vector.People.RetentionPosture)
			assert.Equal(t, "no training", f.load(t).Vector.People.TrainingPosture)
		})
	}
	sameEndpointConfig := `[vector]
enabled = true
[vector.embeddings]
endpoint = "https://server.example/v1"
model = "nomic-embed-text"
dimension = 768
[vector.people]
enabled = true
retention_posture = "no retention"
training_posture = "no training"
`
	otherFormat := newSetupProvidersFixture(t, sameEndpointConfig)
	otherDeps := otherFormat.deps(t)
	(&serverSetupSteps{}).install(&otherDeps)
	_, err := runServerSetup(t, otherDeps, nil, serverSetupArgs("nomic-embed-text", 768, "--yes")...)
	require.ErrorContains(t, err, "--retention-posture")
	sameEndpoint := newSetupProvidersFixture(t, strings.Replace(sameEndpointConfig, "[vector.embeddings]\n", "[vector.embeddings]\napi_format = \"kit\"\n", 1))
	sameDeps := sameEndpoint.deps(t)
	(&serverSetupSteps{}).install(&sameDeps)
	_, err = runServerSetup(t, sameDeps, nil, serverSetupArgs("nomic-embed-text", 768, "--yes")...)
	require.NoError(t, err)
	content := serverSetupOllamaText + `[vector.people]
enabled = true
retention_posture = "no retention"
training_posture = "no training"
`
	f := newSetupProvidersFixture(t, content)
	beforeConsent := setupConsentFromStore(t.Context(), f.load(t), f.store)
	deps := f.deps(t)
	steps := &serverSetupSteps{}
	steps.install(&deps)
	stdout, err := runServerSetup(t, deps, nil, serverSetupArgs("nomic-embed-text", 768, "--dry-run", "--json")...)
	require.NoError(t, err)
	var preview setupProvidersOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &preview))
	index := slices.IndexFunc(preview.Plan, func(lane setupLanePlan) bool { return lane.Lane == lanePersonSearch })
	require.NotEqual(t, -1, index)
	people := preview.Plan[index]
	assert.Equal(t, []string{"--retention-posture", "--training-posture"}, people.RequiredFlags)
	assert.Equal(t, content, f.readConfig(t))
	assert.Equal(t, beforeConsent, setupConsentFromStore(t.Context(), f.load(t), f.store))
	assert.Empty(t, steps.calls)
	for _, flags := range [][]string{{"--yes"}, {"--retention-posture", "30 days", "--yes"}, {"--training-posture", "allowed", "--yes"}} {
		_, err = runServerSetup(t, deps, nil, serverSetupArgs("nomic-embed-text", 768, flags...)...)
		require.ErrorContains(t, err, "--retention-posture")
	}
	stdout, err = runServerSetup(t, deps, nil, serverSetupArgs("nomic-embed-text", 768, "--retention-posture", "30 days", "--training-posture", "allowed", "--dry-run", "--json")...)
	require.NoError(t, err)
	assert.Contains(t, stdout, "retention=30 days, training=allowed")
	_, err = runServerSetup(t, deps, nil, serverSetupArgs("nomic-embed-text", 768, "--retention-posture", "30 days", "--training-posture", "allowed", "--yes")...)
	require.NoError(t, err)
	assert.Equal(t, "30 days", f.load(t).Vector.People.RetentionPosture)
	assert.Equal(t, "allowed", f.load(t).Vector.People.TrainingPosture)
	_, err = runServerSetup(t, deps, nil, serverSetupArgs("nomic-embed-text", 768, "--yes")...)
	require.NoError(t, err)
	assert.Equal(t, "30 days", f.load(t).Vector.People.RetentionPosture)
	assert.Equal(t, "allowed", f.load(t).Vector.People.TrainingPosture)
}

func TestEmbeddingServerDryRunJSONDisclosesEffects(t *testing.T) {
	f := newSetupProvidersFixture(t, serverSetupOllamaText+serverSetupVoyagePhotos)
	f.writeVisualManifest(t, filepath.Join(f.dir, "capabilities.json"), voyage.CapabilityQueryText, voyage.CapabilityImagePNG)
	tokens := f.load(t).TokensDir()
	snapshot, err := providercredentials.Read(tokens)
	require.NoError(t, err)
	_, err = providercredentials.Put(tokens, snapshot.ETag, providercredentials.VectorEmbeddingsID, "https://old.example/v1", "synthetic-key")
	require.NoError(t, err)
	stdout, err := runServerSetup(t, f.deps(t), nil, serverSetupArgs("gemini-embedding-2", 1024, "--dry-run", "--json")...)
	require.NoError(t, err)
	var result setupProvidersOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &result))
	reasons := map[string]string{}
	for _, lane := range result.Plan {
		reasons[lane.Lane] = lane.Reason
	}
	assert.Contains(t, reasons[laneTextSearch], "https://server.example/v1/embed")
	assert.Contains(t, reasons[laneTextSearch], "rebuilds")
	assert.Contains(t, reasons[laneTextSearch], "semantic search is unavailable until it finishes")
	assert.Contains(t, reasons[laneTextSearch], "stored credential for vector.embeddings will be removed")
	assert.Contains(t, reasons[laneTextSearch], "msgvault credentials set vector.embeddings --stdin")
	assert.Contains(t, reasons[laneVisualSearch], "sends eligible attachments, photos in email bodies, and video to https://server.example/v1/embed")
	assert.Contains(t, reasons[laneVisualSearch], "120 seconds")
	assert.Contains(t, reasons[laneVisualSearch], "rebuilds")
	snapshot, err = providercredentials.Read(tokens)
	require.NoError(t, err)
	assert.True(t, snapshot.Stored(providercredentials.VectorEmbeddingsID), "dry run deletes nothing")
}

func TestSetupReportsLaneIdentities(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Vector.Enabled = true
	cfg.Vector.Embeddings = vector.EmbeddingsConfig{Endpoint: "https://old.example/v1/path", Model: "text-model", Dimension: 768}
	cfg.Vector.Multimodal = vector.MultimodalConfig{Enabled: true, Provider: "kit", Endpoint: "https://visual.example/v1", Model: "visual-model", Dimension: 1024}
	cfg.MultimodalConfigured = true
	localText := *cfg
	localText.Vector.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Endpoint: "https://old.example/v1", Model: "nomic-embed-text", Dimension: 768}
	localText.Vector.ApplyDefaults()
	require.NoError(t, localText.Vector.Embeddings.Validate())
	cfg.Vector.People.Enabled = true
	disabledText := *cfg
	disabledText.Vector.Enabled = false
	disabledText.Vector.Embeddings.Endpoint = "https://user:pw@old.example/v1/path?k=v"
	disabledVisual := *cfg
	disabledVisual.Vector.Multimodal.Enabled = false
	disabledVisual.Vector.Multimodal.Endpoint = "https://user:pw@visual.example/v1?key=secret"
	omittedVisual := disabledVisual
	omittedVisual.Vector.Multimodal = config.NewDefaultConfig().Vector.Multimodal
	omittedVisual.MultimodalConfigured = false
	invalidVisual := disabledVisual
	invalidVisual.Vector.Multimodal.Provider = "voyage"
	invalidVisual.Vector.Multimodal.Endpoint = `https://user:secret"password@visual.example/v1`
	for _, tc := range []struct {
		name                      string
		cfg                       *config.Config
		lane                      func(*config.Config, setupEnvironment) laneStatus
		provider, model, endpoint string
		dimension                 int
		reason                    string
		redact                    bool
	}{
		{"text", cfg, textSearchLane, "custom", "text-model", "https://old.example/v1/path", 768, "", false},
		{"local text", &localText, textSearchLane, "local", "nomic-embed-text", "", 768, "", false},
		{"people inherits text identity", cfg, personSearchLane, "custom", "text-model", "https://old.example/v1/path", 768, "", false},
		{"disabled text", &disabledText, textSearchLane, "custom", "text-model", "https://old.example/v1/path", 768, "", false},
		{"visual", cfg, visualSearchLane, "kit", "visual-model", "https://visual.example/v1", 1024, "Endpoint: https://visual.example/v1", false},
		{"disabled visual", &disabledVisual, visualSearchLane, "kit", "visual-model", "https://visual.example/v1", 1024, "Endpoint: https://visual.example/v1", true},
		{"omitted visual", &omittedVisual, visualSearchLane, "", "", "", 0, "", false},
		{"invalid disabled visual", &invalidVisual, visualSearchLane, "voyage", "visual-model", "[configured endpoint omitted: invalid URL]", 1024, "got \"[configured endpoint omitted: invalid URL]\"", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane := tc.lane(tc.cfg, setupEnvironment{})
			assert.Equal(t, tc.provider, lane.Provider)
			assert.Equal(t, tc.model, lane.Model)
			assert.Equal(t, tc.endpoint, lane.Endpoint)
			assert.Equal(t, tc.dimension, lane.Dimension)
			if tc.reason != "" {
				assert.Contains(t, lane.Reason, tc.reason)
			}
			if tc.redact {
				assert.NotContains(t, lane.Reason, "user:pw")
				assert.NotContains(t, lane.Reason, "secret")
			}
		})
	}
}

func TestEmbeddingServerConsentDisclosesUnfinishedBuildLoss(t *testing.T) {
	f := newSetupProvidersFixture(t, serverSetupOllamaText)
	deps := f.deps(t)
	deps.isTerminal = func(*cobra.Command) bool { return true }
	stdout, err := runServerSetup(t, deps, strings.NewReader("n\n"), serverSetupArgs("nomic-embed-text", 768)...)
	require.NoError(t, err)
	assert.Contains(t, stdout, "An unfinished build with a different recipe or scope may be retired, discarding its progress")
	assert.Less(t, strings.Index(stdout, "discarding its progress"), strings.Index(stdout, "Enable the server lanes?"))
}

func TestEmbeddingServerRemovesStaleKeyOnlyAfterSave(t *testing.T) {
	for _, tc := range []struct {
		name       string
		origin     string
		decline    bool
		saveFails  bool
		change     bool
		wantStored bool
		wantErr    string
	}{
		{name: "other origin removed", origin: "https://old.example/v1"},
		{name: "server origin kept", origin: "https://server.example/v1", wantStored: true},
		{name: "decline keeps key", origin: "https://old.example/v1", decline: true, wantStored: true},
		{name: "failed save keeps key", origin: "https://old.example/v1", saveFails: true, wantStored: true, wantErr: "save failed"},
		{name: "changed record is kept", origin: "https://old.example/v1", change: true, wantStored: true, wantErr: "removing stored credentials failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, serverSetupOllamaText)
			tokens := f.load(t).TokensDir()
			snapshot, err := providercredentials.Read(tokens)
			require.NoError(t, err)
			_, err = providercredentials.Put(tokens, snapshot.ETag, providercredentials.VectorEmbeddingsID, tc.origin, "synthetic-key")
			require.NoError(t, err)
			deps := f.deps(t)
			steps := &serverSetupSteps{}
			steps.install(&deps)
			edit := deps.editConfigTables
			deps.editConfigTables = func(etag string, edits []config.TableEdit) (config.ConfigFile, error) {
				if tc.saveFails {
					return config.ConfigFile{}, errors.New("save failed")
				}
				result, err := edit(etag, edits)
				if tc.change {
					current, readErr := providercredentials.Read(tokens)
					require.NoError(t, readErr)
					_, putErr := providercredentials.Put(tokens, current.ETag, providercredentials.VectorEmbeddingsID, tc.origin, "replacement-key")
					require.NoError(t, putErr)
				}
				return result, err
			}
			args := serverSetupArgs("nomic-embed-text", 768)
			var input io.Reader
			if tc.decline {
				f.tty = true
				input = strings.NewReader("n\n")
			} else {
				args = append(args, "--yes")
			}
			_, err = runServerSetup(t, deps, input, args...)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, steps.calls)
			} else {
				require.NoError(t, err)
			}
			snapshot, err = providercredentials.Read(tokens)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStored, snapshot.Stored(providercredentials.VectorEmbeddingsID))
		})
	}
}

func TestEmbeddingServerRunsStepsInOrder(t *testing.T) {
	content := serverSetupOllamaText + `[vector.people]
enabled = true
retention_posture = "provider-declared"
training_posture = "provider-declared"
` + serverSetupVoyagePhotos
	all := []string{"restart", "consent", "text", "visual"}
	commands := map[string]string{
		"restart": "msgvault daemon restart", "consent": "msgvault person provider consent --semantic-embeddings --yes",
		"text": setupServerTextBuild, "visual": setupServerVisualBuild,
	}
	for failed := range len(all) + 1 {
		name := "success"
		if failed < len(all) {
			name = all[failed] + " fails"
		}
		t.Run(name, func(t *testing.T) {
			f := newSetupProvidersFixture(t, content)
			f.writeVisualManifest(t, filepath.Join(f.dir, "capabilities.json"), voyage.CapabilityQueryText, voyage.CapabilityImagePNG)
			deps := f.deps(t)
			steps := &serverSetupSteps{fail: map[string]error{}}
			if failed < len(all) {
				steps.fail[all[failed]] = errors.New("step failed")
			}
			steps.install(&deps)
			stdout, err := runServerSetup(t, deps, nil, serverSetupArgs("gemini-embedding-2", 1024, "--retention-posture", "provider-declared", "--training-posture", "provider-declared", "--yes", "--json")...)
			var result setupProvidersOutput
			require.NoError(t, json.Unmarshal([]byte(stdout), &result), "stdout holds one JSON document")
			if failed == len(all) {
				require.NoError(t, err)
				assert.Equal(t, all, steps.calls)
				assert.Empty(t, result.FollowUps)
				return
			}
			require.ErrorContains(t, err, commands[all[failed]]+" failed")
			assert.Contains(t, err.Error(), "run the same `msgvault setup providers` command again")
			assert.Equal(t, all[:failed+1], steps.calls)
			for _, step := range all[failed:] {
				if step == "text" {
					assert.Contains(t, result.FollowUps, setupServerTextRetry)
				} else {
					assert.Contains(t, result.FollowUps, commands[step])
				}
			}
			if failed == 0 {
				assert.Equal(t, commands["restart"], result.FollowUps[0])
			}
			for _, step := range all[:failed] {
				assert.NotContains(t, result.FollowUps, commands[step])
			}
		})
	}
}

func TestEmbeddingServerRerunRepeatsRestartAndTextStep(t *testing.T) {
	f := newSetupProvidersFixture(t, serverSetupOllamaText)
	deps := f.deps(t)
	steps := &serverSetupSteps{}
	steps.install(&deps)
	args := serverSetupArgs("gemini-embedding-2", 1024, "--yes")
	_, err := runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	saved := f.readConfig(t)
	steps.calls = nil
	_, err = runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	assert.Equal(t, saved, f.readConfig(t))
	assert.Equal(t, []string{"restart", "text"}, steps.calls)
}

func embeddingsEdit(t *testing.T, lane setupLanePlan) map[string]any {
	t.Helper()
	for _, edit := range lane.edits {
		if slices.Equal(edit.Path, []string{tomlTableVector, tomlTableEmbeddings}) {
			return edit.Values
		}
	}
	require.Fail(t, "no embeddings edit")
	return nil
}

func nomicBuiltinConfig(mutate func(*vector.EmbeddingsConfig)) *config.Config {
	cfg := config.NewDefaultConfig()
	cfg.Vector.Enabled = true
	cfg.Vector.Embeddings = vector.EmbeddingsConfig{
		APIFormat: vector.APIFormatOpenAI, LocalOnly: true, Model: setupNomicTextModel, Dimension: setupNomicTextDim,
		DocumentPrefix: setupNomicDocPrefix, QueryPrefix: setupNomicQueryPrefix, MaxInputChars: setupNomicMaxInput,
	}
	if mutate != nil {
		mutate(&cfg.Vector.Embeddings)
	}
	return cfg
}

func TestPlanTextSearchKeepsChosenBuiltinRecipe(t *testing.T) {
	_, bundleErr := embedassets.CurrentBundleAsset()
	info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	require.True(t, ok)
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		// stock configs migrate; plan marks the ones that take their own planner path.
		stock, plan bool
	}{
		{"fresh setup", config.NewDefaultConfig(), false, true},
		{"enabled stock Nomic", nomicBuiltinConfig(nil), true, false},
		{"Ollama localhost", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.LocalOnly, e.Endpoint = false, "http://localhost:11434/v1" }), bundleErr == nil, false},
		{"Ollama IPv4", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.LocalOnly, e.Endpoint = false, "http://127.0.0.1:11434/v1" }), bundleErr == nil, false},
		{"custom port", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.LocalOnly, e.Endpoint = false, "http://localhost:11435/v1" }), false, false},
		{"Ollama prefix", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) {
			e.LocalOnly, e.Endpoint, e.QueryPrefix = false, "http://localhost:11434/v1", "find: "
		}), false, false},
		{"latest spelling", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.Model = "nomic-embed-text:latest" }), false, false},
		{"custom prefix", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.QueryPrefix = "find: " }), false, true},
		{"custom window", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.MaxInputChars = 3000 }), false, false},
		{"custom batch size", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.BatchSize = embedlocal.BatchItems + 1 }), false, false},
		{"custom timeout", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.Timeout = time.Second }), false, false},
		{"custom retries", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.MaxRetries = 5 }), false, false},
		{"custom ETA window", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.ETAWindow = 20 }), false, false},
		{"custom endpoint", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.Endpoint = "http://localhost:1234/v1" }), false, false},
		{"custom API key", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) { e.APIKeyEnv = "CUSTOM_KEY" }), false, false},
		{"Granite 30M", nomicBuiltinConfig(func(e *vector.EmbeddingsConfig) {
			e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars = embedlocal.Granite30MModel, 384, "", "", 510
		}), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.cfg.Vector.Embeddings
			assert.Equal(t, tc.stock, stockBuiltinNomic(before))
			if !tc.plan {
				return
			}
			lane := planTextSearch(tc.cfg, setupDetection{backend: "sqlite-vec", localEmbeddings: true})
			require.Equal(t, planActionEnable, lane.Action)
			if tc.name == "fresh setup" {
				assert.True(t, lane.local)
				assert.Equal(t, info.Name, lane.Model)
				values := embeddingsEdit(t, lane)
				assert.Equal(t, true, values["local_only"])
				assert.Equal(t, info.Name, values["model"])
				assert.Equal(t, info.Dimensions, values["dimension"])
				assert.Equal(t, info.DocumentPrefix, values["document_prefix"])
				assert.Equal(t, info.QueryPrefix, values["query_prefix"])
				assert.Equal(t, 510, values["max_input_chars"])
				return
			}
			assert.Empty(t, lane.Gate)
			assert.Equal(t, before.Model, builtinTextModel(before))
			values := embeddingsEdit(t, lane)
			assert.Equal(t, before.Model, values["model"])
			assert.Equal(t, before.Dimension, values["dimension"])
			assert.Equal(t, before.DocumentPrefix, values["document_prefix"])
			assert.Equal(t, before.QueryPrefix, values["query_prefix"])
			assert.Equal(t, before.MaxInputChars, values["max_input_chars"])
			assert.Equal(t, "msgvault embeddings build --yes", lane.next[0], "no --full-rebuild")
		})
	}
}

func TestVoyageDisclosureListsAttachmentsOnlyWhenVoyageIndexesThem(t *testing.T) {
	for provider, sends := range map[string]bool{"voyage": true, "builtin": false} {
		t.Run(provider, func(t *testing.T) {
			plan := &setupProvidersPlan{Lanes: []setupLanePlan{{Lane: laneVisualSearch, Action: planActionKeep, Provider: provider}}}

			disclosure := gateDisclosure(gateVoyage, plan)
			assert.Equal(t, sends, strings.Contains(disclosure, "image and video attachments"))
			assert.Equal(t, sends, strings.Contains(disclosure, "photos in email bodies"))
		})
	}
}
