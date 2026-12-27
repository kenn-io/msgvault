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
		switch {
		case cfg.Embeddings.LocalOnly:
			provider = "builtin"
		case cfg.Enabled && followed != "" && cfg.Embeddings.Endpoint == followed:
			provider, server = "server", embeddingServerLabel(followedURL)
		case cfg.Enabled && isOllamaEmbeddingEndpoint(ctx, cfg.Embeddings.Endpoint):
			provider = "ollama"
		default:
			provider = "configured"
		}
	}
	if provider == "" && status.OllamaAvailable {
		provider = "ollama"
	}
	// Turning on prefers an existing local Granite 30M model over a download.
	if !configured && provider != "ollama" && c.ollamaHoldsText(ctx) {
		provider, status.DownloadBytes = "ollama", 0
	}
	if provider == "configured" {
		status.DownloadBytes = 0
	}
	return api.LocalEmbeddingsStatus{Enabled: cfg.Enabled, Provider: provider, Server: server,
		DownloadBytes: status.DownloadBytes, Phase: "idle", Running: running, Error: initError}, nil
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

func (c *localEmbeddingsController) Enable(ctx context.Context, report func(api.LocalEmbeddingsStatus)) (result error) {
	return c.enable(ctx, report, false, nil)
}

func (c *localEmbeddingsController) Start(ctx context.Context, report func(api.LocalEmbeddingsStatus)) error {
	if _, unavailable := setupVectorBackend(c.state.cfg); unavailable != "" {
		return nil
	}
	snapshot, loaded, err := c.settledSettings(ctx)
	if err != nil {
		return err
	}
	live := c.liveText()
	var reconnectErr error
	if !vectorExplicitlyDisabled(snapshot, loaded.Vector) && c.disconnected(ctx, live) {
		reconnectErr = c.reconnect(ctx, report, live)
	}
	return errors.Join(reconnectErr, c.startText(ctx, report, snapshot, loaded))
}

func (c *localEmbeddingsController) liveText() *vectorFeatures {
	c.handle.mu.Lock()
	defer c.handle.mu.Unlock()
	if live := c.handle.vf; live != nil && live.Cfg.Enabled {
		return live
	}
	return nil
}

func (c *localEmbeddingsController) disconnected(ctx context.Context, live *vectorFeatures) bool {
	if live == nil || !live.Cfg.Embeddings.LocalOnly {
		return false
	}
	if live.Cfg.Embeddings.Endpoint == "" {
		return true
	}
	current, err := runningLocalVectorConfig(ctx, live.Cfg)
	return err != nil || current.Embeddings.Endpoint != live.Cfg.Embeddings.Endpoint || c.filesMissing(ctx, live.Cfg.Embeddings.Model)
}

// filesMissing reports whether the built-in model needs a download. A running
// server keeps listing a model whose files were deleted.
func (c *localEmbeddingsController) filesMissing(ctx context.Context, model string) bool {
	dir, err := localEmbeddingsDirFor(ctx, model)
	if err != nil {
		return false
	}
	status, err := c.inspect(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: true})
	return err == nil && status.DownloadBytes != 0
}

// Reconnect only the transport. A setup build could retire an unfinished index.
func (c *localEmbeddingsController) reconnect(ctx context.Context, report func(api.LocalEmbeddingsStatus), live *vectorFeatures) error {
	cfg := *c.state.cfg
	cfg.Vector = live.Cfg
	endpoint, err := c.builtinEndpoint(ctx, report, cfg.Vector.Embeddings.Model, false)
	if err != nil {
		return err
	}
	cfg.Vector.Embeddings.Endpoint = endpoint
	credentials, err := providercredentials.Read(cfg.TokensDir())
	if err != nil {
		return fmt.Errorf("load text embedding credentials: %w", err)
	}
	state := *c.state
	state.cfg = &cfg
	ctx = withInvocation(ctx, &state)
	vf, err := live.configureText(ctx, &state, cfg.Vector, credentials)
	if err != nil {
		return err
	}
	return c.publishText(ctx, vf, &state, nil)
}

func (c *localEmbeddingsController) startText(ctx context.Context, report func(api.LocalEmbeddingsStatus), snapshot config.ConfigFile, loaded *config.Config) error {
	digest, marker, err := graniteMigrationDigest(snapshot)
	if err != nil {
		return err
	}
	nemotron := marker["target"] == "nemotron"
	recovery := graniteMigrationPending(digest, marker)
	if marker != nil && (marker["settings"] != digest || nemotron && !loaded.Vector.Enabled) {
		// An independent settings change supersedes the request, including
		// disabling search after an interrupted activation.
		return clearGraniteMigration(loaded.ConfigFilePath(), snapshot)
	}
	if nemotron || loaded.Vector.Enabled && (recovery || stockBuiltinNomic(loaded.Vector.Embeddings)) {
		if nemotron {
			if err := checkNemotronBackend(loaded); err != nil {
				return err
			}
		}
		if nemotron && !recovery {
			// An invalid policy cannot have a matching consent; disabled people
			// search commonly has no retention or training posture configured.
			profile, profileErr := loaded.Vector.SemanticPersonEmbeddingProfile()
			if profileErr == nil {
				active, err := c.store.HasActivePersonSemanticEmbeddingConsent(ctx, profile.Fingerprint)
				if err != nil {
					return fmt.Errorf("check people search consent: %w", err)
				}
				if active {
					return errNemotronPeopleConsent
				}
			}
		}
		err := c.migrateTextIndex(ctx, report, snapshot, loaded, marker, recovery)
		if err != nil {
			loggerFromContext(ctx).Warn("Message search migration failed", "error", err)
		}
		return err
	}
	if c.liveText() != nil || store.IsPostgresURL(c.dbPath) || loaded.Vector.TextProviderConfigured() {
		return nil
	}
	named := c.namedServer(ctx)
	if named == nil {
		if vectorExplicitlyDisabled(snapshot, loaded.Vector) {
			return nil
		}
		if chosen, err := c.choice(); err != nil || !chosen {
			return err
		}
	}
	return c.enable(ctx, report, true, named)
}

func vectorExplicitlyDisabled(snapshot config.ConfigFile, cfg vector.Config) bool {
	if cfg.Enabled {
		return false
	}
	keys, err := toml.Decode(string(snapshot.Content), &map[string]any{})
	return err != nil || keys.IsDefined("vector", "enabled")
}

// Wait outside the setup job so an idle daemon can shut down between attempts.
func (c *localEmbeddingsController) watch(ctx context.Context) {
	if _, unavailable := setupVectorBackend(c.state.cfg); unavailable != "" || !c.handle.WaitContext(ctx) {
		return
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if c.repairNeeded(ctx) {
				c.server.StartLocalEmbeddings(c.Start)
			}
			timer.Reset(time.Minute)
		}
	}
}

func (c *localEmbeddingsController) repairNeeded(ctx context.Context) bool {
	snapshot, loaded, err := c.settledSettings(ctx)
	if err != nil || vectorExplicitlyDisabled(snapshot, loaded.Vector) {
		return false
	}
	if loaded.Vector.Enabled && stockBuiltinNomic(loaded.Vector.Embeddings) {
		return true
	}
	if live := c.liveText(); live != nil {
		return c.disconnected(ctx, live)
	}
	if store.IsPostgresURL(c.dbPath) || loaded.Vector.TextProviderConfigured() || c.namedServer(ctx) != nil {
		return false
	}
	chosen, err := c.choice()
	return err == nil && chosen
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
	if retry {
		// Building the live recipe with --setup-if-needed would retire
		// a paused replacement. Resume the requested migration instead.
		_, marker, err := graniteMigrationDigest(snapshot)
		if err != nil {
			return err
		}
		if marker["target"] == "nemotron" {
			return c.Start(runtimeCtx, report)
		}
	}
	// A disconnected index can serve keywords, but setup still needs the
	// saved settings and their conflict check until the model is connected.
	retryLive := retry && live != nil && (!live.Cfg.Embeddings.LocalOnly || live.Cfg.Embeddings.Endpoint != "")
	if retryLive {
		liveConfig := *c.state.cfg
		liveConfig.Vector = live.Cfg
		loaded = &liveConfig
	} else {
		loaded, err = c.state.cfg.ReloadConfigFile(snapshot)
		if err == nil && retry && !loaded.Vector.Enabled {
			retry = false
		}
		if err == nil && !loaded.Vector.Enabled && loaded.Vector.Embeddings.LocalOnly {
			err = loaded.Vector.Embeddings.Validate() // Keep a saved custom model instead of replacing it with Nomic.
		}
		if err != nil {
			return err
		}
	}
	if !startup && !retry && named == nil && !store.IsPostgresURL(c.dbPath) && !loaded.Vector.TextProviderConfigured() {
		named = c.namedServer(ctx)
	}
	var lane setupLanePlan
	if retry {
		lane = setupLanePlan{Action: planActionEnable, local: loaded.Vector.Embeddings.LocalOnly}
	} else {
		configKeys, err := toml.Decode(string(snapshot.Content), &map[string]any{})
		if err != nil {
			return fmt.Errorf("read local search settings: %w", err)
		}
		if startup && (loaded.Vector.TextProviderConfigured() || named == nil && !loaded.Vector.Enabled && configKeys.IsDefined("vector", "enabled")) {
			return nil
		}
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
	if lane.Action == planActionKeep {
		if status, err := c.Inspect(ctx); err == nil && status.Enabled && status.Provider != "configured" {
			return nil
		}
	}
	if lane.Action != planActionEnable {
		return errors.New(lane.Reason)
	}
	nextConfig := loaded
	if len(lane.edits) != 0 {
		candidate, err := config.PreviewConfigTableEdits(snapshot, lane.edits)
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
	if lane.local {
		builtinEndpoint, err = c.builtinEndpoint(ctx, report, nextConfig.Vector.Embeddings.Model, false)
		if err != nil {
			return fmt.Errorf("resolve local embeddings: %w", err)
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
		if lane.local {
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
	if live == nil && lane.local && vf.Cfg.Embeddings.Endpoint == "" {
		_ = vf.Close()
		return errors.New("local server unavailable")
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
	if !startup && named == nil && !retryLive {
		if _, err := config.EditConfigTables(loaded.ConfigFilePath(), snapshot.ETag, lane.edits); err != nil {
			if live == nil {
				_ = vf.Close()
			}
			if errors.Is(err, config.ErrConfigConflict) {
				return localEmbeddingsConflictError{cause: err}
			}
			return err
		}
	}
	if startup && named == nil {
		current, saved, err := c.settledSettings(ctx)
		if err != nil || vectorExplicitlyDisabled(current, saved.Vector) || saved.Vector.TextProviderConfigured() {
			if live == nil {
				_ = vf.Close()
			}
			return err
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
