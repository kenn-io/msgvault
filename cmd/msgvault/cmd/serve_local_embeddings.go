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
	var backend vector.Backend
	missingRuntime := c.handle.vf == nil
	if c.handle.vf != nil {
		cfg, backend = c.handle.vf.Cfg, c.handle.vf.Backend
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
	configured := textProviderConfigured(cfg)
	if missingRuntime {
		cfg.Enabled = false
	}
	dir, err := localEmbeddingsDir()
	if err != nil {
		return api.LocalEmbeddingsStatus{}, err
	}
	// A built-in Nomic setup that an Arctic XS switch hasn't finished offers the switch.
	upgrade := !missingRuntime && builtinSwitchPending(ctx, cfg, backend)
	needsIndex := !missingRuntime && !upgrade && builtinIndexMissing(ctx, cfg, backend)
	model := builtinTextModel(cfg.Embeddings)
	if upgrade {
		model = embedlocal.ArcticXSModel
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
	// Turning on uses the Nomic model the local Ollama already holds before it
	// downloads the built-in one, so report the same provider and no download.
	if !configured && provider != "ollama" && c.ollamaHoldsText(ctx) {
		provider, status.DownloadBytes = "ollama", 0
	}
	return api.LocalEmbeddingsStatus{Enabled: cfg.Enabled, Provider: provider, Server: server,
		DownloadBytes: status.DownloadBytes, Upgrade: upgrade, NeedsIndex: needsIndex, Phase: "idle"}, nil
}

// ollamaHoldsText reports whether the Ollama server msgvault is set to use runs
// on this machine and holds the Nomic text model, which setup prefers for an
// unconfigured install.
func (c *localEmbeddingsController) ollamaHoldsText(ctx context.Context) bool {
	server := strings.TrimRight(strings.TrimSpace(c.state.cfg.Chat.Server), "/")
	if embeddingProviderName(server) != "local" {
		return false
	}
	probe := probeOllamaServer(ctx, server)
	return probe.Reachable && probe.hasModel(setupOllamaTextModel)
}

// refuseNewerActiveGeneration fails when the active index differs from the
// fingerprint and uses an unknown or newer embedding policy.
func refuseNewerActiveGeneration(ctx context.Context, backend vector.Backend, fingerprint string) error {
	active, err := backend.ActiveGeneration(ctx)
	if err != nil && !errors.Is(err, vector.ErrNoActiveGeneration) {
		return fmt.Errorf("lookup active generation: %w", err)
	}
	if err == nil && active.Fingerprint != fingerprint && vector.NewerGenerationPolicy(active.Fingerprint) {
		return fmt.Errorf("active generation %d uses an unknown or newer embedding policy; use a newer msgvault to replace it, or retire it explicitly with msgvault embeddings retire %d", active.ID, active.ID)
	}
	return nil
}

// refuseNewerBuilding fails when an unfinished index differs from the
// fingerprint and uses an unknown or newer embedding policy.
func refuseNewerBuilding(building *vector.Generation, fingerprint string) error {
	if building != nil && building.Fingerprint != fingerprint && vector.NewerGenerationPolicy(building.Fingerprint) {
		return fmt.Errorf("unfinished generation %d uses an unknown or newer embedding policy; use a newer msgvault to finish it, or retire it explicitly with msgvault embeddings retire %d", building.ID, building.ID)
	}
	return nil
}

// refuseNewerGenerations applies both checks the setup-if-needed build makes,
// so a caller can refuse before it changes anything.
func refuseNewerGenerations(ctx context.Context, backend vector.Backend, fingerprint string) error {
	if err := refuseNewerActiveGeneration(ctx, backend, fingerprint); err != nil {
		return err
	}
	building, err := backend.BuildingGeneration(ctx)
	if err != nil {
		return fmt.Errorf("lookup building generation: %w", err)
	}
	return refuseNewerBuilding(building, fingerprint)
}

// builtinSwitchPending reports whether Settings offers the move to Arctic XS:
// the config holds the stock Nomic recipe, or it already names Arctic XS while
// a stock Nomic index, active or unfinished, is what an interrupted switch
// left behind. A first Arctic XS build leaves no Nomic index, so it is not a
// switch. It decides visibility only; the click refuses an index from a newer
// msgvault.
func builtinSwitchPending(ctx context.Context, cfg vector.Config, backend vector.Backend) bool {
	if !cfg.Enabled || !cfg.Embeddings.LocalOnly {
		return false
	}
	if stockBuiltinNomic(cfg.Embeddings) {
		return true
	}
	if backend == nil || !vector.IsArcticXS(cfg.Embeddings.Model) {
		return false
	}
	stockNomic := func(fingerprint string) bool {
		return strings.HasPrefix(fingerprint, setupOllamaTextModel+":768:") && fingerprint != cfg.GenerationFingerprint()
	}
	active, err := backend.ActiveGeneration(ctx)
	if errors.Is(err, vector.ErrNoActiveGeneration) {
		building, err := backend.BuildingGeneration(ctx)
		return err == nil && building != nil && stockNomic(building.Fingerprint)
	}
	return err == nil && stockNomic(active.Fingerprint)
}

// builtinIndexMissing reports whether an enabled built-in Arctic XS setup has
// no active index, because its first build failed before it created one or
// stopped before it finished. A move off Nomic is a switch, not a missing index.
func builtinIndexMissing(ctx context.Context, cfg vector.Config, backend vector.Backend) bool {
	if backend == nil || !cfg.Enabled || !cfg.Embeddings.LocalOnly || !vector.IsArcticXS(cfg.Embeddings.Model) {
		return false
	}
	_, err := backend.ActiveGeneration(ctx)
	return errors.Is(err, vector.ErrNoActiveGeneration) && !builtinSwitchPending(ctx, cfg, backend)
}

// embeddingServerLabel names a recorded server by its host and path, so
// servers sharing a host stay distinct.
func embeddingServerLabel(server string) string {
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		return u.Host + strings.TrimRight(u.Path, "/")
	}
	return server
}

func textProviderConfigured(cfg vector.Config) bool {
	return cfg.Enabled || cfg.Embeddings.LocalOnly || cfg.Embeddings.Endpoint != "" || cfg.Embeddings.Model != ""
}

func isOllamaEmbeddingEndpoint(ctx context.Context, endpoint string) bool {
	server := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(endpoint), "/"), "/embeddings"), "/v1")
	return embeddingProviderName(endpoint) == "local" && probeOllamaServer(ctx, server).Catalog
}

func (c *localEmbeddingsController) Enable(ctx context.Context, report func(api.LocalEmbeddingsStatus)) (result error) {
	return c.enable(ctx, report, false, nil)
}

func (c *localEmbeddingsController) Start(ctx context.Context, report func(api.LocalEmbeddingsStatus)) error {
	if store.IsPostgresURL(c.dbPath) {
		return nil
	}
	if _, unavailable := setupVectorBackend(c.state.cfg); unavailable != "" {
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
	snapshot, err := config.ReadConfigFile(c.state.cfg.ConfigFilePath())
	if err != nil {
		return err
	}
	loaded, err := c.state.cfg.ReloadConfigFile(snapshot)
	if err != nil {
		return err
	}
	if textProviderConfigured(loaded.Vector) {
		return nil
	}
	if named != nil {
		return c.enable(ctx, report, true, named)
	}
	dir, err := localEmbeddingsDir()
	if err != nil {
		return err
	}
	status, err := c.inspect(ctx, embedlocal.Options{DataDir: dir, Model: builtinTextModel(loaded.Vector.Embeddings), SkipOllama: true})
	if err != nil || status.DownloadBytes != 0 {
		return err
	}
	return c.enable(ctx, report, true, nil)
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
	live := c.handle.vf
	c.handle.mu.Unlock()
	if startup && live == nil {
		if status, detail := c.server.VectorStatus(); status == api.VectorStatusError {
			return errors.New(detail)
		}
	}

	snapshot, err := config.ReadConfigFile(c.state.cfg.ConfigFilePath())
	if err != nil {
		return err
	}
	loaded, err := c.state.cfg.ReloadConfigFile(snapshot)
	if err == nil && !loaded.Vector.Enabled && loaded.Vector.Embeddings.LocalOnly {
		err = loaded.Vector.Embeddings.Validate() // Keep a saved custom model instead of replacing it with Nomic.
	}
	if err != nil {
		return err
	}
	dir, err := localEmbeddingsDir()
	if err != nil {
		return err
	}
	configKeys, err := toml.Decode(string(snapshot.Content), &map[string]any{})
	if err != nil {
		return fmt.Errorf("read local search settings: %w", err)
	}
	deps := defaultSetupProvidersDeps(ctx)
	deps.lookupEnv = func(string) (string, bool) { return "", false }
	deps.localEndpoint = localEmbeddingEndpoint
	var detection setupDetection
	if named != nil {
		detection.server = named
		detection.backend, detection.backendUnavailable = setupVectorBackend(loaded)
	} else {
		switching := stockBuiltinNomic(loaded.Vector.Embeddings) && loaded.Vector.Enabled
		if live != nil {
			// A missing index retries through the same path, with --setup-if-needed.
			switching = builtinSwitchPending(ctx, loaded.Vector, live.Backend) || builtinIndexMissing(ctx, loaded.Vector, live.Backend)
		}
		detection = detectSetupProviders(ctx, loaded, deps, setupProvidersOptions{localEmbeddings: startup || switching || (!loaded.Vector.Enabled && loaded.Vector.Embeddings.LocalOnly)})
	}
	detection.configKeys = configKeys
	lane := planTextSearch(loaded, detection)
	if lane.Action == planActionKeep {
		if status, err := c.Inspect(ctx); err == nil && status.Enabled && status.Provider != "configured" {
			return nil
		}
	}
	if lane.Action != planActionEnable {
		return errors.New(lane.Reason)
	}
	candidate, err := config.PreviewConfigTableEdits(snapshot, lane.edits)
	if err != nil {
		return err
	}
	nextConfig, err := c.state.cfg.ReloadConfigFile(candidate)
	if err != nil {
		return err
	}
	if nextConfig.DatabaseDSN() != c.dbPath || nextConfig.Data.DataDir != c.state.cfg.Data.DataDir ||
		(live != nil && nextConfig.Vector.DBPath != live.Cfg.DBPath) {
		return errors.New("Restart msgvault to use the new storage settings.") //nolint:revive,staticcheck // Displayed directly as a recovery message in Settings.
	}
	var builtinEndpoint string
	if lane.local && !startup {
		// Refuse before downloading or saving anything.
		if live != nil {
			if err := refuseNewerGenerations(ctx, live.Backend, nextConfig.Vector.GenerationFingerprint()); err != nil {
				return err
			}
		}
		model := nextConfig.Vector.Embeddings.Model
		installation, err := c.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model,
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
		builtinEndpoint, err = localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: installation.DataDir, Executable: installation.Executable, Model: model, SkipOllama: true})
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
	runtimeConfig.Vector.Multimodal = multimodal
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
		if lane.local && startup {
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
	if !startup {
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
	c.handle.mu.Lock()
	c.handle.vf = vf
	c.followed, c.followedURL = "", ""
	if named != nil {
		c.followed, c.followedURL = vf.Cfg.Embeddings.Endpoint, named.URL
	}
	c.handle.mu.Unlock()
	publicationErr := publishTextVectorFeatures(nextCtx, c.store, c.server, c.scheduler, vf, &state)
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
		err := c.runner.RunCLICommand(c.server.WithPublishedVectorConfig(workCtx), api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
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
	case named != nil:
		// Resume or top up a matching index, retire an older unfinished one,
		// and keep one from a newer msgvault, as setup does.
		args = append(args, "--setup-if-needed")
	case startup && !activeExists && !buildingExists:
		args = append(args, "--full-rebuild")
	case !startup && (errors.Is(err, vector.ErrNoActiveGeneration) || active.Fingerprint != fingerprint):
		// A switch keeps a newer msgvault's active index, retires an unfinished
		// build of another model, and resumes a matching one.
		args = append(args, "--setup-if-needed")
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
