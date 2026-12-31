package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/visual"
)

const builtinProvider = "builtin"

type localEmbeddingsController struct {
	gate      api.OperationGate
	state     *invocation
	store     *store.Store
	dbPath    string
	handle    *vectorInitHandle
	server    *api.Server
	scheduler *scheduler.Scheduler
	runner    api.CLIRunner
	openers   []visual.StreamOpener
	inspect   func(context.Context, embedlocal.Options) (embedlocal.Status, error)
	install   func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)
	choice    func() (bool, error)
	serverFor func(app string) (embedlocal.Server, bool, error)
	// followed is the endpoint of the named server the live settings came
	// from, and followedURL the URL the shared choice recorded for it, both
	// guarded by handle.mu. Settings report it until restart, even after the
	// shared choice changes.
	followed, followedURL string
	policyReady           <-chan struct{}
}

// sharedServerApp is msgvault's name in the shared choice's app list.
const sharedServerApp = "msgvault"

// namedServer returns the server the shared choice names for msgvault. A read
// error leaves that server off, as embedlocal asks.
func (c *localEmbeddingsController) namedServer(ctx context.Context) *embedlocal.Server {
	server, ok, err := c.serverFor(sharedServerApp)
	if err != nil {
		loggerFromContext(ctx).Warn("Shared embedding server unavailable", "error", err)
	}
	if err != nil || !ok {
		return nil
	}
	return &server
}

type localEmbeddingsConflictError struct{ cause error }

func (localEmbeddingsConflictError) Error() string {
	return "Settings changed during setup. Turn on to retry."
}

func (e localEmbeddingsConflictError) Unwrap() error {
	return e.cause
}

func (c *localEmbeddingsController) Inspect(ctx context.Context) (api.LocalEmbeddingsStatus, error) {
	if _, unavailable := setupVectorBackend(c.state.cfg); unavailable != "" {
		return api.LocalEmbeddingsStatus{}, errors.New(unavailable)
	}
	c.handle.mu.Lock()
	var cfg vector.Config
	missingRuntime := c.handle.vf == nil
	if c.handle.vf != nil {
		cfg = c.handle.vf.Cfg
	}
	followed, followedURL := c.followed, c.followedURL
	c.handle.mu.Unlock()
	if missingRuntime {
		snapshot, err := config.ReadConfigFile(c.state.cfg.ConfigFilePath())
		if err != nil {
			return api.LocalEmbeddingsStatus{}, err
		}
		loaded, err := c.state.cfg.ReloadConfigFile(snapshot)
		if err != nil {
			return api.LocalEmbeddingsStatus{}, err
		}
		cfg = loaded.Vector
	}
	configured := cfg.TextProviderConfigured()
	var running bool
	var initError string
	if missingRuntime {
		if c.state.cfg.Vector.Enabled {
			select {
			case <-c.handle.done:
				if state, detail := c.server.VectorStatus(); state == api.VectorStatusError {
					initError = detail
				}
			default:
				running = true
			}
		}
		cfg.Enabled = false
	}
	model := builtinTextModel(cfg.Embeddings)
	dir, err := localEmbeddingsDirFor(ctx, model)
	if err != nil {
		return api.LocalEmbeddingsStatus{}, err
	}
	status, err := c.inspect(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: configured})
	if err != nil {
		return api.LocalEmbeddingsStatus{}, err
	}
	provider, server := "", ""
	if configured {
		provider, server = configuredProvider(ctx, cfg, followed, followedURL)
	} else if named := c.turnOnServer(ctx); named != nil {
		provider, server, status.DownloadBytes = "server", embeddingServerLabel(named.URL), 0
	}
	if provider == "" && status.OllamaAvailable {
		provider = "ollama"
	}
	// Turning on prefers an existing local Granite 30M model over a download.
	if !configured && server == "" && provider != "ollama" && c.ollamaHoldsText(ctx) {
		provider, status.DownloadBytes = "ollama", 0
	}
	if provider == "configured" {
		status.DownloadBytes = 0
	}
	return api.LocalEmbeddingsStatus{Enabled: cfg.Enabled, Provider: provider, Server: server,
		DownloadBytes: status.DownloadBytes, Phase: "idle", Running: running, Error: initError}, nil
}

// configuredProvider names the provider the settings or the followed server supply.
func configuredProvider(ctx context.Context, cfg vector.Config, followed, followedURL string) (provider, server string) {
	switch {
	case cfg.Embeddings.LocalOnly:
		return builtinProvider, ""
	case cfg.Enabled && followed != "" && cfg.Embeddings.Endpoint == followed:
		return "server", embeddingServerLabel(followedURL)
	case cfg.Enabled && isOllamaEmbeddingEndpoint(ctx, cfg.Embeddings.Endpoint):
		return "ollama", ""
	default:
		return "configured", ""
	}
}

// turnOnServer is the named server Turn on follows when no provider is configured.
func (c *localEmbeddingsController) turnOnServer(ctx context.Context) *embedlocal.Server {
	if store.IsPostgresURL(c.dbPath) {
		return nil
	}
	return c.namedServer(ctx)
}

// ollamaHoldsText reports whether the Ollama server msgvault is set to use runs
// on this machine and holds the Granite 30M text model, which setup prefers for an
// unconfigured install.
func (c *localEmbeddingsController) ollamaHoldsText(ctx context.Context) bool {
	server := strings.TrimRight(strings.TrimSpace(c.state.cfg.Chat.Server), "/")
	if embeddingProviderName(server) != "local" {
		return false
	}
	probe := probeOllamaServer(ctx, server)
	return probe.Reachable && probe.hasModel(setupOllamaTextModel)
}

// setupActiveGeneration returns the serving generation unless replacing it
// would discard an unknown or newer embedding policy.
func setupActiveGeneration(ctx context.Context, backend vector.Backend, fingerprint string) (*vector.Generation, error) {
	active, err := backend.ActiveGeneration(ctx)
	if errors.Is(err, vector.ErrNoActiveGeneration) {
		return nil, nil //nolint:nilnil // no index on first use
	}
	if err != nil {
		return nil, fmt.Errorf("lookup active generation: %w", err)
	}
	if active.Fingerprint != fingerprint && vector.NewerGenerationPolicy(active) {
		return nil, fmt.Errorf("active generation %d uses an unknown or newer embedding policy; use a newer msgvault to replace it, or retire it explicitly with msgvault embeddings retire --force-active %d", active.ID, active.ID)
	}
	return &active, nil
}

func refuseNewerBuilding(building *vector.Generation) error {
	if vector.NewerGenerationPolicy(*building) {
		return fmt.Errorf("unfinished generation %d uses an unknown or newer embedding policy; use a newer msgvault to finish it, or retire it explicitly with msgvault embeddings retire %d", building.ID, building.ID)
	}
	return nil
}

// embeddingServerLabel names a recorded server by its host and path, so
// servers sharing a host stay distinct.
func embeddingServerLabel(server string) string {
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		return u.Host + strings.TrimRight(u.Path, "/")
	}
	return server
}

func isOllamaEmbeddingEndpoint(ctx context.Context, endpoint string) bool {
	server := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(endpoint), "/"), "/embeddings"), "/v1")
	return embeddingProviderName(endpoint) == "local" && probeOllamaServer(ctx, server).Catalog
}

func (c *localEmbeddingsController) Disable(ctx context.Context) error {
	snapshot, loaded, err := c.settledSettings(ctx)
	if err != nil {
		return err
	}
	keys, err := toml.Decode(string(snapshot.Content), &map[string]any{})
	if err != nil {
		return fmt.Errorf("decode vector settings: %w", err)
	}
	c.handle.mu.Lock()
	live := c.handle.vf
	c.handle.mu.Unlock()
	edits := []config.TableEdit{{Path: []string{tomlTableVector}, Values: map[string]any{"enabled": false}}}
	photos := loaded.Vector.Multimodal
	if live != nil {
		photos = live.Cfg.Multimodal
		// Startup can adopt the shared built-in model without saving its recipe.
		if e := live.Cfg.Embeddings; e.LocalOnly && !loaded.Vector.TextProviderConfigured() {
			recipe := config.BuiltinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
			recipe.Values["local_only"] = true
			edits = append(edits, recipe)
		}
	}
	// Built-in photos default to on only while text search is enabled.
	if photos.Enabled && photos.Provider == builtinProvider && !keys.IsDefined(tomlTableVector, "multimodal", "provider") {
		values := map[string]any{"provider": builtinProvider}
		if !keys.IsDefined(tomlTableVector, "multimodal", "enabled") {
			values["enabled"] = true
		}
		edits = append(edits, config.TableEdit{Path: []string{tomlTableVector, "multimodal"}, Values: values})
	}
	// Reranking needs search by meaning, so the config rejects one without the other.
	if loaded.Vector.Rerank.Enabled {
		edits = append(edits, config.TableEdit{Path: []string{tomlTableVector, "rerank"}, Values: map[string]any{"enabled": false}})
	}
	remove := config.CaseInsensitiveKeyRemovals(keys, tomlTableVector, "enabled", true)
	saved, err := config.EditConfigTablesAfter(loaded.ConfigFilePath(), snapshot.ETag, remove, edits)
	if err != nil {
		return err
	}
	loaded, err = c.state.cfg.ReloadConfigFile(saved)
	if err != nil {
		return err
	}
	cfg := loaded.Vector
	c.handle.mu.Lock()
	if live != nil {
		cfg = live.Cfg
		cfg.Enabled, cfg.EnabledSet, cfg.Embeddings = false, loaded.Vector.EnabledSet, loaded.Vector.Embeddings
		c.handle.vf = &vectorFeatures{Cfg: cfg, Backend: live.Backend, Visual: live.Visual, Close: live.Close, configureText: live.configureText}
	}
	c.handle.mu.Unlock()
	c.server.SetVectorFeatures(nil, nil, nil, cfg)
	c.server.SetVectorDisabled()
	c.server.SetEmbeddingStatus(nil, 0)
	return c.scheduler.SetEmbedJob(nil, "", false)
}

func (c *localEmbeddingsController) Enable(ctx context.Context, report func(api.LocalEmbeddingsStatus)) (result error) {
	return c.enable(ctx, report, false, nil)
}

func (c *localEmbeddingsController) Start(ctx context.Context, report func(api.LocalEmbeddingsStatus)) error {
	if _, unavailable := setupVectorBackend(c.state.cfg); unavailable != "" {
		return nil
	}
	// Without an enabled vector lane, vector init completes before the first
	// policy pass. Startup adoption runs only once, so wait before it builds.
	if c.policyReady != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.policyReady:
		}
	}
	snapshot, loaded, err := c.settledSettings(ctx)
	if err != nil {
		return err
	}
	digest, marker, err := config.GraniteMigrationDigest(snapshot)
	if err != nil {
		return err
	}
	nemotron := marker["target"] == "nemotron"
	recovery := graniteMigrationPending(digest, marker)
	if marker != nil && (marker["settings"] != digest || nemotron && !loaded.Vector.Enabled) {
		// An independent settings change supersedes the request, including
		// disabling search after an interrupted activation.
		return config.ClearGraniteMigration(loaded.ConfigFilePath(), snapshot)
	}
	if nemotron || loaded.Vector.Enabled && (recovery || stockBuiltinNomic(loaded.Vector.Embeddings)) {
		if nemotron {
			if err := checkNemotronBackend(loaded); err != nil {
				return err
			}
			// Disabled people search may have no policy.
			if profile, err := loaded.Vector.SemanticPersonEmbeddingProfile(); !recovery && err == nil {
				active, err := c.store.HasActivePersonSemanticEmbeddingConsent(ctx, profile.Fingerprint)
				if err != nil {
					return fmt.Errorf("check people search consent: %w", err)
				}
				if active {
					return errNemotronPeopleConsent
				}
			}
		} else if !recovery && loaded.Vector.People.Enabled {
			if revoked, err := builtinPersonConsentRevoked(ctx, c.store, loaded.Vector); err != nil || revoked {
				return err
			}
		}
		err := c.migrateTextIndex(ctx, report, snapshot, loaded, marker, recovery)
		if err != nil {
			loggerFromContext(ctx).Warn("Message search migration failed", "error", err)
		}
		return err
	}
	if store.IsPostgresURL(c.dbPath) {
		return nil
	}
	if loaded.Vector.TextProviderConfigured() || loaded.Vector.ExplicitlyDisabled() {
		return nil
	}
	// msgvault's own provider wins, then the named server, then the built-in choice.
	named := c.namedServer(ctx)
	if named == nil {
		chosen, err := c.choice()
		if err != nil || !chosen {
			return err
		}
	}
	_, loaded, err = c.settledSettings(ctx)
	if err != nil {
		return err
	}
	if loaded.Vector.TextProviderConfigured() || loaded.Vector.ExplicitlyDisabled() {
		return nil
	}
	if named != nil {
		return c.enable(ctx, report, true, named)
	}
	model := builtinTextModel(loaded.Vector.Embeddings)
	dir, err := localEmbeddingsDirFor(ctx, model)
	if err != nil {
		return err
	}
	status, err := c.inspect(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: true})
	if err != nil || !status.Installed {
		return err
	}
	return c.enable(ctx, report, true, nil)
}

// settledSettings reads the saved settings once vector init has finished.
func (c *localEmbeddingsController) settledSettings(ctx context.Context) (config.ConfigFile, *config.Config, error) {
	if !c.handle.WaitContext(ctx) {
		return config.ConfigFile{}, nil, ctx.Err()
	}
	snapshot, err := config.ReadConfigFile(c.state.cfg.ConfigFilePath())
	if err != nil {
		return snapshot, nil, err
	}
	loaded, err := c.state.cfg.ReloadConfigFile(snapshot)
	return snapshot, loaded, err
}

func (c *localEmbeddingsController) publishText(ctx context.Context, vf *vectorFeatures, state *invocation, named *embedlocal.Server) error {
	c.handle.mu.Lock()
	c.handle.vf = vf
	c.followed, c.followedURL = "", ""
	if named != nil {
		c.followed, c.followedURL = vf.Cfg.Embeddings.Endpoint, named.URL
	}
	c.handle.mu.Unlock()
	return publishTextVectorFeatures(ctx, c.store, c.server, c.scheduler, vf, state)
}

func (c *localEmbeddingsController) enable(ctx context.Context, report func(api.LocalEmbeddingsStatus), startup bool, named *embedlocal.Server) (result error) {
	// Bound accepted setup work independently of the HTTP request.
	runtimeCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	if !c.handle.WaitContext(ctx) {
		return ctx.Err()
	}
	c.handle.mu.Lock()
	live, followed := c.handle.vf, c.followed
	c.handle.mu.Unlock()
	if startup && live == nil {
		if status, detail := c.server.VectorStatus(); status == api.VectorStatusError {
			return errors.New(detail)
		}
	}

	retry := !startup && named == nil && followed == "" && ((live == nil && c.state.cfg.Vector.Enabled) || (live != nil && live.Cfg.Enabled))
	var loaded *config.Config
	snapshot, err := config.ReadConfigFile(c.state.cfg.ConfigFilePath())
	if err != nil {
		return err
	}
	if retry && live != nil {
		liveConfig := *c.state.cfg
		liveConfig.Vector = live.Cfg
		loaded = &liveConfig
	} else {
		loaded, err = c.state.cfg.ReloadConfigFile(snapshot)
		if err != nil || startup && loaded.Vector.ExplicitlyDisabled() {
			return err
		}
		retry = retry && loaded.Vector.Enabled
		if !loaded.Vector.Enabled && loaded.Vector.Embeddings.LocalOnly {
			if err := loaded.Vector.Embeddings.Validate(); err != nil { // Keep a saved custom model instead of replacing it with Nomic.
				return err
			}
		}
	}
	if !startup && !retry && named == nil && !loaded.Vector.TextProviderConfigured() {
		named = c.turnOnServer(ctx)
	}
	var lane setupLanePlan
	var configKeys toml.MetaData
	if retry {
		// Building the live recipe with --setup-if-needed would retire
		// a paused replacement. Resume the requested migration instead.
		_, marker, err := config.GraniteMigrationDigest(snapshot)
		if err != nil {
			return err
		}
		if marker["target"] == "nemotron" {
			return c.Start(runtimeCtx, report)
		}
		lane = setupLanePlan{Action: planActionEnable, local: loaded.Vector.Embeddings.LocalOnly}
	} else {
		configKeys, err = toml.Decode(string(snapshot.Content), &map[string]any{})
		if err != nil {
			return fmt.Errorf("read local search settings: %w", err)
		}
		if !loaded.Vector.Enabled && loaded.Vector.TextProviderConfigured() && !loaded.Vector.Embeddings.LocalOnly {
			lane = setupLanePlan{Action: planActionEnable, edits: []config.TableEdit{{Path: []string{tomlTableVector}, Values: map[string]any{"enabled": true}}}}
		} else {
			deps := defaultSetupProvidersDeps(ctx)
			deps.lookupEnv = func(string) (string, bool) { return "", false }
			deps.localEndpoint = localEmbeddingEndpoint
			var detection setupDetection
			if named != nil {
				detection.server = named
				detection.backend, detection.backendUnavailable = setupVectorBackend(loaded)
			} else {
				detection = detectSetupProviders(ctx, loaded, deps, setupProvidersOptions{localEmbeddings: startup || (!loaded.Vector.Enabled && loaded.Vector.Embeddings.LocalOnly)})
			}
			detection.configKeys = configKeys
			lane = planTextSearch(loaded, detection)
		}
	}
	if lane.Action == planActionKeep {
		if status, err := c.Inspect(ctx); err == nil && status.Enabled && status.Provider != "configured" {
			return nil
		}
	}
	if lane.Action != planActionEnable {
		return errors.New(lane.Reason)
	}
	var clearDisabled []config.Edit
	if loaded.Vector.ExplicitlyDisabled() {
		clearDisabled = config.CaseInsensitiveKeyRemovals(configKeys, tomlTableVector, "enabled", named == nil)
	}
	nextConfig := loaded
	if len(lane.edits) != 0 {
		candidate, err := config.PreviewConfigTableEditsAfter(snapshot, clearDisabled, lane.edits)
		if err != nil {
			return err
		}
		nextConfig, err = c.state.cfg.ReloadConfigFile(candidate)
		if err != nil {
			return err
		}
	}
	if nextConfig.DatabaseDSN() != c.dbPath || nextConfig.Data.DataDir != c.state.cfg.Data.DataDir ||
		(live != nil && nextConfig.Vector.DBPath != live.Cfg.DBPath) {
		return errors.New("Restart msgvault to use the new storage settings.") //nolint:revive,staticcheck // Displayed directly as a recovery message in Settings.
	}
	var builtinEndpoint string
	if lane.local && !startup && (!retry || live == nil) {
		model := nextConfig.Vector.Embeddings.Model
		dir, err := localEmbeddingsDirFor(ctx, model)
		if err != nil {
			return err
		}
		installation, err := c.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, SkipGPUPacks: true,
			Confirm: func(context.Context, int64) (bool, error) { return true, nil },
			Progress: func(done, total int64) {
				if done == 0 {
					return
				}
				report(api.LocalEmbeddingsStatus{Phase: "downloading", DoneBytes: done, TotalBytes: total})
			},
		})
		if err != nil {
			return err
		}
		builtinEndpoint, err = localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: dir, Executable: installation.Executable, Model: model, SkipOllama: true})
		if err != nil {
			return err
		}
	}
	releaseGate := func() {}
	if c.gate != nil {
		begin := c.gate.BeginWorkContext
		if labeled, ok := c.gate.(api.LabeledOperationGate); ok {
			begin = func(ctx context.Context) (func(), bool) {
				return labeled.BeginLabeledWorkContext(ctx, "msgvault embeddings build")
			}
		}
		release, ok := begin(ctx)
		if !ok {
			return errors.New("the daemon is stopping")
		}
		releaseGate = release
	}
	defer func() { releaseGate() }()
	// Apply saved text settings together while preserving the live image lane.
	runtimeConfig := *c.state.cfg
	if live != nil {
		runtimeConfig.Vector = live.Cfg
	}
	multimodal := runtimeConfig.Vector.Multimodal
	runtimeConfig.Vector = nextConfig.Vector
	if live != nil {
		runtimeConfig.Vector.Multimodal = multimodal
	}
	state := *c.state
	state.cfg = &runtimeConfig
	nextCtx := withInvocation(runtimeCtx, &state)
	workCtx := withInvocation(ctx, &state)
	var vf *vectorFeatures
	if live == nil {
		vf, err = setupVectorFeaturesForRun(nextCtx, c.store, c.dbPath, false, c.openers...)
	} else {
		vecCfg, resolveErr := resolvedVectorConfig(workCtx, c.store, runtimeConfig.Vector)
		if resolveErr != nil {
			return resolveErr
		}
		if lane.local && (startup || retry && live != nil) {
			vecCfg, err = resolveLocalVectorConfig(workCtx, vecCfg)
			if err != nil {
				return err
			}
		} else if lane.local {
			vecCfg.Embeddings.Endpoint = builtinEndpoint
		}
		credentialSnapshot, credentialErr := providercredentials.Read(state.cfg.TokensDir())
		if credentialErr != nil {
			return fmt.Errorf("load text embedding credentials: %w", credentialErr)
		}
		vf, err = live.configureText(nextCtx, &state, vecCfg, credentialSnapshot)
	}
	if err != nil {
		return err
	}
	var activeExists, buildingExists bool
	if startup {
		closeNew := func() {
			if live == nil {
				_ = vf.Close()
			}
		}
		active, activeErr := vf.Backend.ActiveGeneration(ctx)
		if activeErr != nil && !errors.Is(activeErr, vector.ErrNoActiveGeneration) {
			closeNew()
			return fmt.Errorf("read active index: %w", activeErr)
		}
		building, buildingErr := vf.Backend.BuildingGeneration(ctx)
		if buildingErr != nil {
			closeNew()
			return fmt.Errorf("read unfinished index: %w", buildingErr)
		}
		activeExists, buildingExists = activeErr == nil, building != nil
		fingerprint := vf.Cfg.GenerationFingerprint()
		// The named server's model changes without the user here, so its
		// build picks the generation below instead.
		if named == nil && ((activeExists && active.Fingerprint != fingerprint) || (buildingExists && building.Fingerprint != fingerprint)) {
			closeNew()
			return errors.New("An existing search index uses a different model. Turn on search in Settings to rebuild it.") //nolint:revive,staticcheck // Displayed in Settings.
		}
	}
	if !startup && (!retry || live == nil) {
		var editErr error
		if named != nil && len(clearDisabled) > 0 {
			_, editErr = config.EditConfigFile(loaded.ConfigFilePath(), snapshot.ETag, clearDisabled)
		} else if named == nil {
			_, editErr = config.EditConfigTablesAfter(loaded.ConfigFilePath(), snapshot.ETag, clearDisabled, lane.edits)
		}
		if editErr != nil {
			if live == nil {
				_ = vf.Close()
			}
			if errors.Is(editErr, config.ErrConfigConflict) {
				return localEmbeddingsConflictError{cause: editErr}
			}
			return editErr
		}
	}
	publicationErr := c.publishText(nextCtx, vf, &state, named)
	if live == nil {
		publishVisualVectorFeatures(c.store, c.server, c.scheduler, vf, &state)
	}
	defer func() { result = errors.Join(result, publicationErr) }()
	releaseGate()
	releaseGate = func() {}

	report(api.LocalEmbeddingsStatus{Phase: "indexing"})
	fingerprint := vf.Cfg.GenerationFingerprint()
	run := func(args ...string) error {
		stderr := &childStderr{w: io.Discard}
		buildCtx := c.server.WithPublishedVectorConfig(workCtx)
		if retry {
			buildCtx = context.WithValue(buildCtx, setupRetryConfigKey{}, true)
		}
		err := c.runner.RunCLICommand(buildCtx, api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
			if event.Type == cliStreamStderr {
				_, err := stderr.Write([]byte(event.Data))
				return err
			}
			return nil
		})
		return localEmbeddingsCommandError(workCtx, err, string(stderr.tail))
	}
	args := []string{"embeddings", "build", "--backstop", "--yes"}
	active, err := vf.Backend.ActiveGeneration(ctx)
	if err != nil && !errors.Is(err, vector.ErrNoActiveGeneration) {
		return fmt.Errorf("read active index: %w", err)
	}
	switch {
	case named != nil || retry:
		// Resume or top up a matching index, retire an older unfinished one,
		// and keep one from a newer msgvault, as setup does.
		args = append(args, "--setup-if-needed")
	case (startup && !activeExists && !buildingExists) || (!startup && (errors.Is(err, vector.ErrNoActiveGeneration) || active.Fingerprint != fingerprint)):
		args = append(args, "--full-rebuild")
	}
	return run(args...)
}

// Log the full command output, then surface only its final error line.
func localEmbeddingsCommandError(ctx context.Context, err error, stderr string) error {
	detail := strings.TrimSpace(stderr)
	if err == nil || detail == "" {
		return err
	}
	loggerFromContext(ctx).Warn("Local search index command failed", "error", err, "stderr", detail)
	if index := strings.LastIndex("\n"+detail, "\nError: "); index >= 0 {
		detail = strings.TrimSpace(("\n" + detail)[index+len("\nError: "):])
	} else if index := strings.LastIndex(detail, "\n"); index >= 0 {
		detail = strings.TrimSpace(detail[index+1:])
	}
	if err.Error() == cliSubprocessExitSentinel {
		return errors.New(detail)
	}
	return fmt.Errorf("%w: %s", err, detail)
}
