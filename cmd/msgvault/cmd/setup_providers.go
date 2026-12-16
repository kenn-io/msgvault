package cmd

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/vector"
)

const (
	planActionEnable  = "enable"
	planActionKeep    = "keep"
	planActionPending = "pending"
	planActionSkip    = "skip"
	planActionOnboard = "onboard"

	// Consent gates: one explicit answer per hosted provider, plus a local
	// switch that leaves semantic search down until a full rebuild.
	gateServer     = "server"
	gateLocal      = "local"
	gateVoyage     = "voyage"
	gateOpenAI     = "openai"
	gateOpenRouter = "openrouter"
	gateVenice     = "venice"

	ollamaProbeTimeout = 2 * time.Second
	ollamaProbeMaxBody = 1 << 20

	tomlTableVector     = "vector"
	tomlTableEmbeddings = "embeddings"
)

// setupProvidersOptions are the command flags.
type setupProvidersOptions struct {
	embeddingServer        string
	embeddingModel         string
	embeddingDimensions    int
	localEmbeddings        bool
	yes                    bool
	dryRun                 bool
	jsonOutput             bool
	allowSensitive         bool
	retentionPosture       string
	trainingPosture        string
	personRetentionPosture string
	personTrainingPosture  string
	missingPeoplePostures  bool
	providerID             string
	model                  string
	credentialEnv          string
	apiKeyStdin            bool
}

// ollamaProbeResult is what a local Ollama server reports about itself.
type ollamaProbeResult struct {
	Catalog   bool
	Reachable bool
	Models    []string
}

// setupProvidersDeps isolates the pass from the process for tests: the
// environment, the config file, the archive, the daemon, and the people
// provider onboarding machinery are all injectable.
type setupProvidersDeps struct {
	googleCredentials func() error
	bind              func(context.Context) setupProvidersDeps
	lookupEnv         func(string) (string, bool)
	fileExists        func(string) bool
	readConfigFile    func() (config.ConfigFile, error)
	editConfigTables  func(string, []config.TableEdit) (config.ConfigFile, error)
	restoreConfigFile func(config.ConfigFile, config.ConfigFile) (config.ConfigFile, error)
	loadConfig        func(config.ConfigFile) (*config.Config, error)
	remoteConfigured  func() bool
	isTerminal        func(*cobra.Command) bool
	probeOllama       func(context.Context, string) ollamaProbeResult
	localEndpoint     func(context.Context, embedlocal.Options) (string, error)
	localInstall      func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)
	consentState      func(context.Context, *config.Config) *setupConsentState
	daemonAlive       func(context.Context, *config.Config) bool
	restart           func(*cobra.Command, *config.Config) error
	textBuild         func(*cobra.Command) error
	visualBuild       func(*cobra.Command) error
	personConsent     func(*cobra.Command) error
	personProvider    func() personProviderCommandDeps
	now               func() time.Time
}

func defaultSetupProvidersDeps(contexts ...context.Context) setupProvidersDeps {
	if len(contexts) > 0 {
		deps := defaultSetupProvidersDeps()
		if deps.bind != nil {
			return deps.bind(contexts[0])
		}
	}
	return setupProvidersDeps{
		bind: func(ctx context.Context) setupProvidersDeps {
			deps := defaultSetupProvidersDeps()
			state := invocationFromContext(ctx)
			var currentCfg *config.Config
			if state != nil && state.cfg != nil {
				currentCfg = state.cfg
			}
			deps.readConfigFile = func() (config.ConfigFile, error) {
				if currentCfg == nil {
					return config.ConfigFile{}, errors.New("configuration is unavailable")
				}
				return config.ReadConfigFile(currentCfg.ConfigFilePath())
			}
			deps.editConfigTables = func(ifMatch string, edits []config.TableEdit) (config.ConfigFile, error) {
				if currentCfg == nil {
					return config.ConfigFile{}, errors.New("configuration is unavailable")
				}
				return config.EditConfigTables(currentCfg.ConfigFilePath(), ifMatch, edits)
			}
			deps.loadConfig = func(snapshot config.ConfigFile) (*config.Config, error) {
				if currentCfg == nil {
					return nil, errors.New("configuration is unavailable")
				}
				return loadSetupConfig(snapshot, currentCfg.HomeDir)
			}
			deps.remoteConfigured = func() bool { return isRemoteModeFor(state) }
			deps.personProvider = func() personProviderCommandDeps {
				return defaultPersonProviderCommandDepsForContext(ctx)
			}
			return deps
		},
		lookupEnv:  os.LookupEnv,
		fileExists: defaultFileExists,
		readConfigFile: func() (config.ConfigFile, error) {
			return config.ConfigFile{}, errors.New("configuration is unavailable")
		},
		editConfigTables: func(ifMatch string, edits []config.TableEdit) (config.ConfigFile, error) {
			return config.ConfigFile{}, errors.New("configuration is unavailable")
		},
		restoreConfigFile: func(published, before config.ConfigFile) (config.ConfigFile, error) {
			return config.RestoreConfigFile(before.LogicalPath, published, before)
		},
		loadConfig: func(snapshot config.ConfigFile) (*config.Config, error) {
			return nil, errors.New("configuration is unavailable")
		},
		remoteConfigured: func() bool { return false },
		isTerminal:       commandStdinIsTerminal,
		probeOllama:      probeOllamaServer,
		localEndpoint:    embedlocal.Endpoint,
		localInstall:     embedlocal.Install,
		consentState:     readSetupConsentState,
		daemonAlive: func(ctx context.Context, loaded *config.Config) bool {
			return findAnyDaemonRuntimeContext(ctx, loaded.Data.DataDir) != nil
		},
		restart: runServeRestart,
		textBuild: func(cmd *cobra.Command) error {
			return runDaemonCLICommandHTTPWithEnv(cmd, []string{"embeddings", "build", "--full-rebuild", "--setup-if-needed", "--backstop", "--yes"}, nil, false, false)
		},
		visualBuild: func(cmd *cobra.Command) error { return runVisualBuildLoop(cmd, true) },
		personConsent: func(cmd *cobra.Command) error {
			return runDaemonCLICommandHTTPWithEnv(cmd, []string{"person", "provider", "consent", "--semantic-embeddings", "--yes"}, nil, false, false)
		},
		personProvider: func() personProviderCommandDeps { return defaultPersonProviderCommandDeps() },
		now:            time.Now,
	}
}

// loadSetupConfig decodes a snapshot the way the daemon would, and keeps the
// operator's home directory when the file does not exist yet so recommended
// manifest paths land beside the config that setup is about to create.
func loadSetupConfig(snapshot config.ConfigFile, homeDir string) (*config.Config, error) {
	loaded, err := config.LoadConfigFile(snapshot, homeDir)
	if err != nil {
		return nil, err
	}
	if !snapshot.Exists && homeDir != "" {
		loaded.HomeDir = homeDir
		loaded.Data.DataDir = homeDir
	}
	return loaded, nil
}

func commandStdinIsTerminal(command *cobra.Command) bool {
	file, ok := command.InOrStdin().(*os.File)
	return ok && term.IsTerminal(file.Fd())
}

// probeOllamaServer lists the models a local Ollama server exposes. It is
// consulted only when no hosted embedding key is present; a failure simply
// reports the server as unreachable.
func probeOllamaServer(ctx context.Context, server string) ollamaProbeResult {
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	if server == "" {
		return ollamaProbeResult{}
	}
	ctx, cancel := context.WithTimeout(ctx, ollamaProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/tags", nil)
	if err != nil {
		return ollamaProbeResult{}
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return ollamaProbeResult{}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return ollamaProbeResult{}
	}
	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.UnmarshalRead(io.LimitReader(response.Body, ollamaProbeMaxBody), &payload); err != nil {
		return ollamaProbeResult{Reachable: true}
	}
	result := ollamaProbeResult{Reachable: true, Catalog: payload.Models != nil}
	for _, model := range payload.Models {
		if name := strings.TrimSpace(model.Name); name != "" {
			result.Models = append(result.Models, name)
		}
	}
	return result
}

func (r ollamaProbeResult) hasModel(name string) bool {
	for _, model := range r.Models {
		if model == name || strings.HasPrefix(model, name+":") {
			return true
		}
	}
	return false
}

// setupDetection is everything the plan is keyed off: which keys exist, what
// the local Ollama server offers, which probe manifests are already written,
// and which vector backend the archive selects.
type setupDetection struct {
	localEmbeddings     bool
	server              *embedlocal.Server
	embeddingEndpoint   string
	embeddingError      error
	configKeys          toml.MetaData
	voyageKey           bool
	openAIKey           bool
	ollama              ollamaProbeResult
	ollamaEndpoint      string
	ollamaLoopback      bool
	voyageManifest      string
	voyageManifestError string
	visualKey           bool
	visualUnavailable   string
	backend             string
	backendUnavailable  string
}

func detectSetupProviders(ctx context.Context, loaded *config.Config, deps setupProvidersDeps, options setupProvidersOptions) setupDetection {
	env := setupEnvironment{lookupEnv: deps.lookupEnv, fileExists: deps.fileExists, googleADC: deps.googleCredentials}
	detection := setupDetection{
		voyageKey: env.hasEnv(setupVoyageKeyEnv),
		openAIKey: env.hasEnv(setupOpenAIKeyEnv),
	}
	detection.localEmbeddings = options.localEmbeddings
	detection.backend, detection.backendUnavailable = setupVectorBackend(loaded)
	// A disabled lane retains operator settings. Validate those settings and
	// resolve its own credential before proposing to enable it; the standard
	// Voyage environment key may belong only to the text lane.
	multimodal := loaded.Vector.Multimodal
	if err := multimodal.Validate(); err != nil {
		reason := err.Error()
		if strings.HasPrefix(reason, "vector.multimodal.endpoint:") {
			reason = "vector.multimodal.endpoint: invalid endpoint"
		}
		detection.visualUnavailable = reason + "; configure [vector.multimodal] before enabling visual search"
	} else if multimodal.Provider == "vertex" {
		if err := env.googleCredentialError(); err != nil {
			detection.visualUnavailable = "Google Application Default Credentials are unavailable"
		}
	} else if multimodal.Provider != "builtin" {
		credentials, _ := providercredentials.Read(loaded.TokensDir())
		credential, _, err := credentials.Resolve(providercredentials.VectorMultimodalID, multimodal.Endpoint, multimodal.APIKeyEnv, deps.lookupEnv)
		if err != nil {
			detection.visualUnavailable = "visual provider credential unavailable: " + err.Error()
		} else {
			detection.visualKey = strings.TrimSpace(credential) != ""
			if multimodal.Provider == "kit" && multimodal.APIKeyEnv != "" && !detection.visualKey {
				detection.visualUnavailable = "visual provider credential is unavailable"
			}
		}
	}
	// Validate the path setup would publish, including an enabled lane whose
	// capabilities_file was never configured. Status still checks the saved
	// configuration, so it stays pending until this edit is applied.
	manifestConfig := *loaded
	manifestConfig.Vector.Multimodal.CapabilitiesFile = setupVoyageManifestPath(loaded)
	if err := setupVisualManifestError(&manifestConfig, env); err != nil {
		detection.voyageManifestError = err.Error()
	} else {
		detection.voyageManifest = setupVoyageManifestPath(loaded)
	}
	// The local server is consulted only when nothing hosted is available
	// for the lane it would fill, so a key holder never waits on a probe.
	textUnconfigured := !loaded.Vector.Enabled && loaded.Vector.Embeddings.Endpoint == ""
	needsLocalText := textUnconfigured && !detection.voyageKey && !detection.openAIKey
	needsLocalInference := !loaded.People.Sweep.Enabled && !detection.openAIKey
	skipOllama := detection.localEmbeddings
	if options.embeddingServer == "" && (needsLocalText || needsLocalInference) && deps.probeOllama != nil {
		server := strings.TrimRight(strings.TrimSpace(loaded.Chat.Server), "/")
		detection.ollama = deps.probeOllama(ctx, server)
		detection.ollamaEndpoint = server + "/v1"
		detection.ollamaLoopback = embeddingProviderName(server) == "local"
		skipOllama = skipOllama || server == "http://localhost:11434" || server == "http://127.0.0.1:11434"
	}
	if needsLocalText && !detection.localEmbeddings && detection.ollamaLoopback && detection.ollama.Reachable && detection.ollama.hasModel(setupOllamaTextModel) {
		detection.embeddingEndpoint = detection.ollamaEndpoint
	} else if detection.localEmbeddings || needsLocalText {
		model := builtinTextModel(loaded.Vector.Embeddings)
		dir, err := localEmbeddingsDirFor(ctx, model)
		if err != nil {
			detection.embeddingError = fmt.Errorf("local embedding directory: %w", err)
		} else {
			detection.embeddingEndpoint, detection.embeddingError = deps.localEndpoint(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: skipOllama})
		}
	}
	return detection
}

// setupLanePlan is one lane's decision. The edits and next steps are
// attached so the plan can be printed before anything is written.
type setupLanePlan struct {
	Lane          string   `json:"lane"`
	Label         string   `json:"label"`
	Action        string   `json:"action"`
	Provider      string   `json:"provider,omitempty"`
	Model         string   `json:"model,omitempty"`
	Reason        string   `json:"reason"`
	Gate          string   `json:"consent_gate,omitempty"`
	RequiredFlags []string `json:"required_flags,omitempty"`
	local         bool
	edits         []config.TableEdit
	next          []string
}

var requiredPostureFlags = []string{"--retention-posture", "--training-posture"}

// setupInferencePlan onboards one people-sweep provider profile through the
// same add, check, consent, and use path the CLI exposes.
type setupInferencePlan struct {
	name    string
	options personProviderAddOptions
	gate    string
}

type setupProvidersPlan struct {
	server            string
	migrateText       bool
	retireRevision    int64
	serverCredentials map[string]string
	restarted         bool
	Lanes             []setupLanePlan
	inference         *setupInferencePlan
}

func (p *setupProvidersPlan) laneOn(lane string) bool {
	for _, item := range p.Lanes {
		if item.Lane == lane {
			return item.Action == planActionEnable || item.Action == planActionKeep || item.Action == planActionOnboard
		}
	}
	return false
}

func (p *setupProvidersPlan) gates() []string {
	seen := map[string]bool{}
	for _, lane := range p.Lanes {
		if lane.Gate != "" && (lane.Action == planActionEnable || lane.Action == planActionOnboard) {
			seen[lane.Gate] = true
		}
	}
	ordered := []string{}
	for _, gate := range []string{gateServer, gateLocal, gateVoyage, gateOpenAI, gateOpenRouter, gateVenice} {
		if seen[gate] {
			ordered = append(ordered, gate)
		}
	}
	return ordered
}

func (p *setupProvidersPlan) writes() bool {
	for _, lane := range p.Lanes {
		if len(lane.edits) > 0 || lane.Action == planActionOnboard {
			return true
		}
	}
	return false
}

// declineGate turns every lane behind a declined gate into a skip.
func (p *setupProvidersPlan) declineGate(gate string) {
	for i := range p.Lanes {
		if p.Lanes[i].Gate == gate && (p.Lanes[i].Action == planActionEnable || p.Lanes[i].Action == planActionOnboard) {
			p.Lanes[i].Action = planActionSkip
			p.Lanes[i].Reason = "declined"
			p.Lanes[i].edits = nil
			p.Lanes[i].next = nil
		}
	}
	if p.inference != nil && p.inference.gate == gate {
		p.inference = nil
	}
}

// Refresh only still-approved dependent lanes. A declined lane must not be
// proposed again, and subsequent disclosures must describe the reduced plan.
func (p *setupProvidersPlan) refreshDependencies(loaded *config.Config, detection setupDetection, options setupProvidersOptions, now time.Time) {
	for i, lane := range p.Lanes {
		if lane.Action != planActionEnable && lane.Action != planActionOnboard {
			continue
		}
		switch lane.Lane {
		case lanePersonSearch:
			p.Lanes[i] = planPersonSearch(loaded, p, options)
		case lanePeopleInference:
			p.Lanes[i], p.inference = planPeopleInference(loaded, detection, options, now)
		}
	}
}

// mergedEdits collapses the plan into one table edit per path so a single
// ETag-guarded write publishes every lane together.
func (p *setupProvidersPlan) mergedEdits() []config.TableEdit {
	var merged []config.TableEdit
	index := map[string]int{}
	for _, lane := range p.Lanes {
		if lane.Action != planActionEnable && lane.Action != planActionPending {
			continue
		}
		for _, edit := range lane.edits {
			key := strings.Join(edit.Path, "\x00")
			if at, ok := index[key]; ok {
				maps.Copy(merged[at].Values, edit.Values)
				continue
			}
			values := make(map[string]any, len(edit.Values))
			maps.Copy(values, edit.Values)
			index[key] = len(merged)
			merged = append(merged, config.TableEdit{Path: edit.Path, Values: values})
		}
	}
	return merged
}

func validateSetupProvidersOptions(options setupProvidersOptions) error {
	if options.embeddingModel == embedlocal.Nemotron35Embed8BModel {
		info, _ := embedlocal.TextInfoFor(options.embeddingModel)
		if options.embeddingServer == "" {
			return errors.New("the Nemotron preset requires --embedding-server")
		}
		if options.embeddingDimensions != info.Dimensions {
			return fmt.Errorf("the Nemotron preset requires --embedding-dimensions %d", info.Dimensions)
		}
	}
	if options.embeddingServer != "" || options.embeddingModel != "" || options.embeddingDimensions != 0 {
		if options.embeddingServer == "" || options.embeddingModel == "" || options.embeddingDimensions <= 0 {
			return errors.New("--embedding-server, --embedding-model, and a positive --embedding-dimensions are required together")
		}
		if err := vector.ValidateKitBaseURL(options.embeddingServer); err != nil {
			return fmt.Errorf("--embedding-server: %w", err)
		}
	}

	if options.providerID == "" && (options.model != "" || options.credentialEnv != "" || options.apiKeyStdin) {
		return errors.New("--model, --credential-env, and --api-key-stdin require --provider")
	}
	if options.providerID != "" {
		if _, err := peoplesweep.PresetProviderConfig(options.providerID, "validation-model"); err != nil {
			return err
		}
		if strings.TrimSpace(options.model) == "" {
			return errors.New("--model is required with --provider")
		}
		if options.apiKeyStdin && options.credentialEnv != "" {
			return errors.New("--api-key-stdin and --credential-env are mutually exclusive")
		}
	}
	for name, value := range map[string]string{
		"--retention-posture": options.retentionPosture, "--training-posture": options.trainingPosture,
	} {
		if strings.TrimSpace(value) == "" || strings.EqualFold(strings.TrimSpace(value), "unknown") {
			return fmt.Errorf("%s must be an explicit provider assertion", name)
		}
	}
	return nil
}

// planSetupProviders chooses unset lanes and applies an explicit server switch.
func planSetupProviders(loaded *config.Config, detection setupDetection, options setupProvidersOptions, now time.Time) setupProvidersPlan {
	// This preset authorizes message text alone. Leave other providers and
	// their consent, including attachment processing, entirely alone.
	if options.embeddingModel == embedlocal.Nemotron35Embed8BModel {
		return setupProvidersPlan{server: options.embeddingServer, migrateText: true,
			Lanes: []setupLanePlan{planServerText(loaded, options)}}
	}
	// People search depends on the text lane, so plan it next.
	text := planTextSearch(loaded, detection)
	if options.embeddingServer != "" {
		text = planServerText(loaded, options)
	}
	plan := setupProvidersPlan{Lanes: []setupLanePlan{text}, server: options.embeddingServer}
	person := planPersonSearch(loaded, &plan, options)
	visual := planVisualSearch(loaded, detection)
	if options.embeddingServer != "" {
		visual = planServerVisual(loaded, options)
	}
	plan.Lanes = append(plan.Lanes, person, visual)
	inferenceLane, inference := planPeopleInference(loaded, detection, options, now)
	plan.Lanes = append(plan.Lanes, inferenceLane)
	plan.inference = inference
	return plan
}

func textLaneGate(plan *setupProvidersPlan) string {
	for _, lane := range plan.Lanes {
		if lane.Lane == laneTextSearch {
			if lane.Action == planActionKeep {
				return textLaneGateForProvider(lane.Provider)
			}
			return lane.Gate
		}
	}
	return ""
}

func textLaneGateForProvider(provider string) string {
	switch provider {
	case "voyage":
		return gateVoyage
	case "openai":
		return gateOpenAI
	default:
		return ""
	}
}

func setupScheduleEdits(keys toml.MetaData, lane string) []config.TableEdit {
	path := []string{tomlTableVector, lane, "schedule"}
	values := map[string]any{}
	for name, value := range map[string]any{"run_after_sync": true, "cron": setupEmbedCron} {
		if !keys.IsDefined(tomlTableVector, lane, "schedule", name) {
			values[name] = value
		}
	}
	if len(values) == 0 {
		return nil
	}
	return []config.TableEdit{{Path: path, Values: values}}
}

// stockBuiltinNomic reports whether the built-in server config is exactly what
// setup wrote before Granite 30M became the default. Any other value is a recipe
// someone chose.
func stockBuiltinNomic(e vector.EmbeddingsConfig) bool {
	defaults := vector.Config{Embeddings: vector.EmbeddingsConfig{LocalOnly: true}}
	defaults.ApplyDefaults()
	current := vector.Config{Embeddings: e}
	current.ApplyDefaults()
	e = current.Embeddings
	return e.LocalOnly && e.EffectiveAPIFormat() == vector.APIFormatOpenAI &&
		e.Model == setupNomicTextModel && e.Dimension == setupNomicTextDim &&
		e.DocumentPrefix == setupNomicDocPrefix && e.QueryPrefix == setupNomicQueryPrefix &&
		e.MaxInputChars == setupNomicMaxInput && e.Endpoint == "" && e.APIKeyEnv == "" &&
		e.BatchSize == defaults.Embeddings.BatchSize && e.Timeout == defaults.Embeddings.Timeout &&
		e.MaxRetries == defaults.Embeddings.MaxRetries && e.ETAWindow == defaults.Embeddings.ETAWindow
}

// builtinTextModel is the model the built-in server serves for this config:
// the configured one when setup keeps it, Granite 30M otherwise.
func builtinTextModel(e vector.EmbeddingsConfig) string {
	if e.LocalCompatible() {
		return e.Model
	}
	return embedlocal.Granite30MModel
}

func planTextSearch(loaded *config.Config, detection setupDetection) setupLanePlan {
	lane := setupLanePlan{Lane: laneTextSearch, Label: "Search by meaning"}
	embeddings := loaded.Vector.Embeddings
	switch {
	case loaded.Vector.Enabled && !detection.localEmbeddings:
		lane.Action = planActionKeep
		lane.Provider = textEmbeddingProviderName(embeddings)
		lane.Model = embeddings.Model
		lane.Reason = "already configured; switching the embedding policy requires `msgvault embeddings build --full-rebuild`"
		if !embeddings.LocalOnly && embeddings.LocalCompatible() && embeddingProviderName(embeddings.Endpoint) == "local" {
			lane.Reason = "switch to the shared local server with `msgvault setup providers --local-embeddings`; a matching Nomic recipe keeps the message index"
			lane.next = []string{"msgvault setup providers --local-embeddings"}
		}
		return lane
	case !detection.localEmbeddings && (embeddings.LocalOnly || embeddings.Endpoint != "" || embeddings.Model != ""):
		lane.Action = planActionSkip
		lane.Reason = "configured but disabled; set [vector] enabled = true to turn it on"
		return lane
	}
	if detection.backendUnavailable != "" {
		lane.Action, lane.Reason = planActionPending, detection.backendUnavailable
		return lane
	}
	vectorEdit := config.TableEdit{Path: []string{tomlTableVector}, Values: map[string]any{"enabled": true, "backend": detection.backend}}
	switch {
	case detection.voyageKey && !detection.localEmbeddings:
		lane.Action, lane.Provider, lane.Model, lane.Gate = planActionEnable, "voyage", setupVoyageTextModel, gateVoyage
		lane.Reason = "contextual embeddings: chats embed as conversation windows, meetings as turn-aware chunks, email on the same generation"
		lane.edits = append([]config.TableEdit{vectorEdit, {
			Path: []string{tomlTableVector, tomlTableEmbeddings},
			Values: map[string]any{
				"api_format": "voyage-contextual", "endpoint": setupVoyageEndpoint,
				"api_key_env": setupVoyageKeyEnv, "model": setupVoyageTextModel, "dimension": setupVoyageTextDim,
			},
		}}, setupScheduleEdits(detection.configKeys, "embed")...)
	case detection.openAIKey && !detection.localEmbeddings:
		lane.Action, lane.Provider, lane.Model, lane.Gate = planActionEnable, "openai", setupOpenAITextModel, gateOpenAI
		lane.Reason = "per-message vectors; no conversation-window context and no visual lane, both are Voyage-only"
		lane.edits = append([]config.TableEdit{vectorEdit, {
			Path: []string{tomlTableVector, tomlTableEmbeddings},
			Values: map[string]any{
				"api_format": "openai", "endpoint": setupOpenAIEndpoint,
				"api_key_env": setupOpenAIKeyEnv, "model": setupOpenAITextModel, "dimension": setupOpenAITextDim,
			},
		}}, setupScheduleEdits(detection.configKeys, "embed")...)
	case detection.server != nil:
		lane.Action, lane.Provider, lane.Model = planActionEnable, "server", detection.server.Model
		lane.Reason = "the embedding server named in the shared choice"
		if lane.Model == embedlocal.Nemotron35Embed8BModel {
			target := nemotronRecipe(embeddings, detection.server.URL)
			if detection.server.Dimensions != target.Dimension {
				lane.Action, lane.Reason = planActionSkip, fmt.Sprintf("the Nemotron server must provide %d dimensions", target.Dimension)
				return lane
			}
			if err := checkNemotronBackend(loaded); err != nil {
				lane.Action, lane.Reason = planActionSkip, err.Error()
				return lane
			}
			lane.edits = append([]config.TableEdit{vectorEdit, serverRecipeEdit(target)}, setupScheduleEdits(detection.configKeys, "embed")...)
			return lane
		}
		doc, query := serverTextPrefixes(detection.server.Model)
		lane.edits = append([]config.TableEdit{vectorEdit, {
			Path: []string{tomlTableVector, tomlTableEmbeddings},
			Values: map[string]any{
				"api_format": string(vector.APIFormatKit), "local_only": false, "endpoint": kitServerBase(detection.server.URL),
				"api_key_env": "", "model": detection.server.Model, "dimension": detection.server.Dimensions,
				"document_prefix": doc, "query_prefix": query,
			},
		}}, setupScheduleEdits(detection.configKeys, "embed")...)
	default:
		if detection.embeddingError != nil && !errors.Is(detection.embeddingError, embedlocal.ErrNotFound) {
			lane.Action, lane.Reason = planActionPending, detection.embeddingError.Error()
			return lane
		}
		localOnly := detection.localEmbeddings || (detection.embeddingEndpoint != detection.ollamaEndpoint && detection.embeddingEndpoint != "http://127.0.0.1:11434/v1")
		lane.local = localOnly
		endpoint := detection.embeddingEndpoint
		if localOnly {
			endpoint = ""
		}
		info, _ := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
		// One rune is at most one token, so MaxTokens-2 runes plus [CLS] and [SEP] fit the window.
		model, dimension, docPrefix, queryPrefix, maxInput := info.Name, info.Dimensions, info.DocumentPrefix, info.QueryPrefix, info.MaxTokens-2
		if !localOnly {
			model = setupOllamaTextModel
		}
		if embeddings.LocalCompatible() {
			// The fingerprint hashes the spelling, prefixes, and window, so a kept recipe is copied verbatim.
			model, dimension, docPrefix, queryPrefix, maxInput = embeddings.Model, embeddings.Dimension, embeddings.DocumentPrefix, embeddings.QueryPrefix, embeddings.MaxInputChars
		}
		lane.Action, lane.Provider, lane.Model = planActionEnable, "local", model
		lane.Reason = "local embeddings; message text stays on this machine"
		if loaded.Vector.Enabled {
			if embeddings.LocalCompatible() {
				lane.Reason += "; keeps the message index when its recipe matches"
			} else {
				lane.Reason, lane.Gate = lane.Reason+"; different model: run `msgvault embeddings build --full-rebuild --yes`", gateLocal
			}
		}
		values := builtinRecipeEdit(model, dimension, docPrefix, queryPrefix, maxInput).Values
		values["api_format"], values["local_only"], values["endpoint"], values["api_key_env"] = "openai", localOnly, endpoint, ""
		lane.edits = append([]config.TableEdit{vectorEdit, {Path: []string{tomlTableVector, tomlTableEmbeddings}, Values: values}}, setupScheduleEdits(detection.configKeys, "embed")...)
	}
	build := "msgvault embeddings build --full-rebuild --yes"
	if loaded.Vector.Enabled && embeddings.LocalCompatible() && embeddings.Model == lane.Model {
		build = "msgvault embeddings build --yes"
	}
	lane.next = append([]string{build}, lane.next...)
	return lane
}

func planPersonSearch(loaded *config.Config, plan *setupProvidersPlan, options setupProvidersOptions) setupLanePlan {
	lane := setupLanePlan{Lane: lanePersonSearch, Label: "Semantic people search"}
	switch {
	case loaded.Vector.Enabled && loaded.Vector.People.Enabled && textLaneGate(plan) == gateServer:
		lane.Action, lane.Gate = planActionEnable, gateServer
		lane.Reason = "people search sends one attribute document per person; "
		if options.missingPeoplePostures {
			lane.RequiredFlags = requiredPostureFlags
			lane.Reason += "to apply, pass " + strings.Join(requiredPostureFlags, " and ") + " for the embedding server"
		} else {
			lane.Reason += "retention=" + options.personRetentionPosture + ", training=" + options.personTrainingPosture
		}
		lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, "people"}, Values: map[string]any{"retention_posture": options.personRetentionPosture, "training_posture": options.personTrainingPosture}}}
	case loaded.Vector.Enabled && loaded.Vector.People.Enabled:
		lane.Action = planActionKeep
		lane.Reason = "already enabled"
	case !plan.laneOn(laneTextSearch):
		lane.Action = planActionSkip
		lane.Reason = "requires search by meaning"
	case textLaneGate(plan) == gateServer:
		lane.Action = planActionSkip
		lane.Reason = "people search is disabled; configure [vector.people] and its postures, then run `msgvault person provider consent --semantic-embeddings --yes`"
	case textLaneProvider(plan) == "custom":
		lane.Action = planActionSkip
		lane.Reason = "custom hosted provider: configure [vector.people] and its postures explicitly, then run `msgvault person provider consent --semantic-embeddings --yes`"
	default:
		lane.Action = planActionEnable
		lane.Gate = textLaneGate(plan)
		lane.Reason = "one curated, non-sensitive attribute document per person is embedded for search by meaning"
		lane.edits = []config.TableEdit{{
			Path: []string{tomlTableVector, "people"},
			Values: map[string]any{
				"enabled": true, "retention_posture": options.personRetentionPosture, "training_posture": options.personTrainingPosture,
			},
		}}
		lane.next = []string{"msgvault person provider consent --semantic-embeddings --yes"}
	}
	return lane
}

func planVisualSearch(loaded *config.Config, detection setupDetection) setupLanePlan {
	lane := setupLanePlan{Lane: laneVisualSearch, Label: "Visual attachment search", Provider: loaded.Vector.Multimodal.Provider, Model: loaded.Vector.Multimodal.Model}
	switch {
	case loaded.Vector.Multimodal.Provider == "builtin":
		lane.Action, lane.Reason = planActionKeep, `runs on this computer; set vector.multimodal.provider = "voyage" to use Voyage`
	case loaded.Vector.Multimodal.UsesKit():
		switch {
		case detection.visualUnavailable != "":
			lane.Action, lane.Reason = planActionPending, detection.visualUnavailable
		case detection.backendUnavailable != "":
			lane.Action, lane.Reason = planActionPending, detection.backendUnavailable
		case loaded.Vector.Multimodal.Enabled:
			lane.Action, lane.Reason = planActionKeep, "already enabled"
		default:
			lane.Action, lane.Reason = planActionEnable, "configured provider is ready"
			lane.edits = append([]config.TableEdit{{Path: []string{tomlTableVector, "multimodal"}, Values: map[string]any{"enabled": true}}}, setupScheduleEdits(detection.configKeys, "multimodal")...)
			lane.next = []string{"msgvault multimodal build --yes"}
		}
	case loaded.Vector.Multimodal.Enabled && loaded.Vector.Multimodal.CapabilitiesFile != "":
		lane.Action = planActionKeep
		lane.Reason = "already enabled"
	case loaded.Vector.Multimodal.Enabled && detection.voyageManifest == "":
		lane.Action = planActionPending
		lane.Reason = detection.voyageManifestError
		lane.next = []string{visualProbeCommand(loaded), "msgvault setup providers"}
	case loaded.Vector.Multimodal.Enabled:
		lane.Action, lane.Gate = planActionEnable, gateVoyage
		lane.Reason = "complete the unset capabilities_file with the validated manifest at " + detection.voyageManifest
		lane.edits = []config.TableEdit{{
			Path: []string{tomlTableVector, "multimodal"}, Values: map[string]any{"capabilities_file": detection.voyageManifest},
		}}
		lane.next = []string{"msgvault multimodal build --yes"}
	case detection.visualUnavailable != "":
		lane.Action, lane.Reason = planActionPending, detection.visualUnavailable
	case !detection.visualKey:
		lane.Action = planActionSkip
		lane.Provider, lane.Model = "", ""
		lane.Reason = "needs " + loaded.Vector.Multimodal.APIKeyEnv + " or a stored visual provider credential"
		if loaded.Vector.Multimodal.APIKeyEnv != setupVoyageKeyEnv {
			lane.Action = planActionPending
		}
	case detection.backendUnavailable != "":
		lane.Action, lane.Reason = planActionPending, detection.backendUnavailable
	case detection.voyageManifest != "":
		lane.Action, lane.Gate = planActionEnable, gateVoyage
		lane.Reason = "probe manifest found at " + detection.voyageManifest
		lane.edits = append([]config.TableEdit{
			{Path: []string{tomlTableVector, "multimodal"}, Values: map[string]any{"enabled": true, "capabilities_file": detection.voyageManifest}},
		}, setupScheduleEdits(detection.configKeys, "multimodal")...)
		lane.next = []string{"msgvault multimodal build --yes"}
	default:
		lane.Action = planActionPending
		lane.Reason = detection.voyageManifestError + "; the provider probe needs private synthetic WebP and MP4 seeds; the lane stays off until a valid manifest is configured"
		lane.edits = setupScheduleEdits(detection.configKeys, "multimodal")
		lane.next = []string{visualProbeCommand(loaded), "msgvault setup providers"}
	}
	return lane
}

func planPeopleInference(
	loaded *config.Config,
	detection setupDetection,
	options setupProvidersOptions,
	now time.Time,
) (setupLanePlan, *setupInferencePlan) {
	lane := setupLanePlan{Lane: lanePeopleInference, Label: "People sweep"}
	if loaded.People.Sweep.Enabled {
		lane.Action = planActionKeep
		if name, provider, err := loaded.People.Sweep.ActiveProviderConfig(); err == nil {
			lane.Provider, lane.Model = name, provider.Model
		}
		lane.Reason = "already enabled"
		return lane, nil
	}
	if options.providerID == "" && !options.allowSensitive &&
		detection.ollama.Reachable && detection.ollamaLoopback && detection.ollama.hasModel(loaded.Chat.Model) {
		lane.Action = planActionPending
		lane.Reason = "people sweep requires --allow-sensitive: sensitive archive excerpts may be sent to the selected inference provider and used to infer sensitive personal attributes"
		lane.next = []string{"msgvault setup providers --allow-sensitive"}
		return lane, nil
	}
	sources := []string{string(peoplesweep.SourceConversationText), string(peoplesweep.SourceMeetingText)}
	since := time.Date(now.Year()-1, time.January, 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	base := personProviderAddOptions{
		custom: true, protocol: string(peoplesweep.ProtocolOpenAIChat),
		retentionPosture: options.retentionPosture, trainingPosture: options.trainingPosture,
		allowedSources: sources, sourceSince: since, allowSensitive: options.allowSensitive,
		requestTimeout: time.Minute, confirmed: true,
	}
	if options.providerID != "" {
		preset, err := peoplesweep.PresetProviderConfig(options.providerID, options.model)
		if err != nil {
			lane.Action, lane.Reason = planActionSkip, err.Error()
			return lane, nil
		}
		base.custom = false
		base.presetID = options.providerID
		base.protocol, base.endpoint, base.auth = string(preset.Protocol), preset.Endpoint, string(preset.Auth)
		base.model, base.credentialEnv, base.apiKeyStdin = options.model, options.credentialEnv, options.apiKeyStdin
		gate := options.providerID
		if _, exists := loaded.People.Sweep.Providers[gate]; exists {
			lane.Action, lane.Provider = planActionSkip, gate
			lane.Reason = "profile exists but the sweep is off; review and select it with `msgvault person provider use " + gate + "`"
			return lane, nil
		}
		lane.Action, lane.Provider, lane.Model, lane.Gate = planActionOnboard, gate, options.model, gate
		lane.Reason = "selected " + gate + " people inference profile; synthetic check and separate disclosure consent are required"
		lane.next = []string{"msgvault person track <person-id>"}
		return lane, &setupInferencePlan{name: gate, options: base, gate: gate}
	}
	switch {
	case detection.openAIKey:
		lane.Action = planActionSkip
		command := peopleInferencePresetSetupCommand("openai", setupOpenAIKeyEnv)
		codexCommand := peopleInferenceCodexEnrollCommand()
		lane.Reason = setupOpenAIKeyEnv + " is available for embeddings; select people inference explicitly with `" + command + "`, or enroll Codex with `" + codexCommand + "` (requires a terminal)"
		lane.next = []string{command, codexCommand}
		return lane, nil
	case detection.ollama.Reachable && detection.ollamaLoopback && detection.ollama.hasModel(loaded.Chat.Model):
		if _, exists := loaded.People.Sweep.Providers[setupOllamaProfile]; exists {
			lane.Action = planActionSkip
			lane.Provider = setupOllamaProfile
			lane.Reason = "profile exists but the sweep is off; run `msgvault person provider consent " +
				setupOllamaProfile + " --yes` and `msgvault person provider use " + setupOllamaProfile + "`"
			return lane, nil
		}
		// Only the configured chat model is eligible: picking whatever the
		// server lists could select an embedding-only model whose check fails
		// after the profile is already published.
		model := loaded.Chat.Model
		base.endpoint, base.model, base.auth = detection.ollamaEndpoint, model, string(peoplesweep.AuthNone)
		lane.Action, lane.Provider, lane.Model = planActionOnboard, setupOllamaProfile, model
		lane.Reason = "local Ollama server at " + detection.ollamaEndpoint + "; sensitive archive excerpts may be used to infer sensitive personal attributes; evidence stays on this machine"
		lane.next = []string{"msgvault person track <person-id>"}
		return lane, &setupInferencePlan{name: setupOllamaProfile, options: base}
	case detection.ollama.Reachable && !detection.ollamaLoopback:
		lane.Action = planActionSkip
		lane.Reason = "Ollama at " + detection.ollamaEndpoint + " is not loopback; add an authenticated profile with `msgvault person provider add`"
	case detection.ollama.Reachable:
		lane.Action = planActionSkip
		lane.Reason = "Ollama has no " + loaded.Chat.Model + "; run `ollama pull " + loaded.Chat.Model +
			"` or set [chat].model to an available chat model, then re-run setup"
	default:
		lane.Action = planActionSkip
		command := peopleInferencePresetSetupCommand("<openai|openrouter|venice>", "<KEY_ENV>")
		codexCommand := peopleInferenceCodexEnrollCommand()
		lane.Reason = "choose an HTTP people inference provider with `" + command + "`, enroll Codex with `" + codexCommand + "` (requires a terminal), or run local Ollama"
		lane.next = []string{command, codexCommand}
	}
	return lane, nil
}

// gateDisclosure states plainly what each hosted provider receives once the
// operator answers yes.
func gateDisclosure(gate string, plan *setupProvidersPlan) string {
	lines := localSwitchDisclosure(gate)
	switch gate {
	case gateServer:
		lines = append(lines, "The embedding server at "+plan.server+" receives what the plan lists for each lane it moves.")
		if plan.migrateText {
			lines = append(lines, "Setup restarts the daemon. Any existing search stays available during backfill. The daemon switches settings at activation.")
		} else {
			lines = append(lines, "Setup then saves the config, removes the stored keys the plan names, restarts the daemon, and rebuilds the moved lanes. Semantic search is unavailable until the new index finishes.")
		}
		if textLaneGate(plan) == gateServer {
			lines = append(lines, "An unfinished build with a different recipe or scope may be retired, discarding its progress.")
		}
	case gateVoyage:
		lines = append(lines, "Voyage AI ("+setupVoyageEndpoint+") receives:")
		if plan.laneOn(laneTextSearch) && textLaneProvider(plan) == "voyage" {
			lines = append(lines, "  - message, chat, and meeting text for embeddings ("+setupVoyageTextModel+")")
		}
		if plan.laneOn(lanePersonSearch) && textLaneProvider(plan) == "voyage" {
			lines = append(lines, "  - one curated, non-sensitive attribute document per person")
		}
		if plan.laneOn(laneVisualSearch) {
			lines = append(lines, "  - eligible image and video attachment bytes with bounded message context, after `msgvault multimodal build --yes`")
		}
	case gateOpenAI:
		lines = append(lines, "OpenAI ("+setupOpenAIEndpoint+") receives:")
		if plan.laneOn(laneTextSearch) && textLaneProvider(plan) == "openai" {
			lines = append(lines, "  - message, chat, and meeting text for embeddings ("+setupOpenAITextModel+")")
		}
		if plan.laneOn(lanePersonSearch) && textLaneProvider(plan) == "openai" {
			lines = append(lines, "  - one curated, non-sensitive attribute document per person")
		}
		if plan.inference != nil && plan.inference.gate == gateOpenAI {
			choice := plan.inference.options
			lines = append(lines, "  - bounded evidence packets of "+
				strings.Join(choice.allowedSources, ", ")+
				" for tracked people ("+choice.model+") since "+choice.sourceSince+"; a synthetic check request is sent now",
				"  - recorded assertions: retention="+choice.retentionPosture+", training="+choice.trainingPosture)
			if choice.allowSensitive {
				lines = append(lines, "  - --allow-sensitive authorizes sending sensitive archive excerpts to OpenAI and inferring sensitive personal attributes")
			} else {
				lines = append(lines, "  - sensitive archive excerpts are excluded from provider packets")
			}
		}
	case gateOpenRouter, gateVenice:
		if plan.inference != nil && plan.inference.gate == gate {
			choice := plan.inference.options
			lines = append(lines, gate+" ("+choice.endpoint+") receives:",
				"  - a synthetic check request now; after consent, bounded evidence packets of "+
					strings.Join(choice.allowedSources, ", ")+" for tracked people ("+choice.model+") since "+choice.sourceSince,
				"  - recorded assertions: retention="+choice.retentionPosture+", training="+choice.trainingPosture)
			if choice.allowSensitive {
				lines = append(lines, "  - sensitive archive excerpts and inferred personal attributes are allowed")
			} else {
				lines = append(lines, "  - sensitive archive excerpts are excluded from provider packets")
			}
		}
	}
	return strings.Join(lines, "\n")
}

// localSwitchDisclosure states what a different-model local switch costs.
func localSwitchDisclosure(gate string) []string {
	if gate != gateLocal {
		return nil
	}
	return []string{"Semantic search stays unavailable until `msgvault embeddings build --full-rebuild --yes` finishes."}
}

func textLaneProvider(plan *setupProvidersPlan) string {
	for _, item := range plan.Lanes {
		if item.Lane == laneTextSearch {
			return item.Provider
		}
	}
	return ""
}

func writeSetupPlan(w io.Writer, configPath string, plan *setupProvidersPlan) {
	_, _ = fmt.Fprintf(w, "Provider setup plan for %s\n", configPath)
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, lane := range plan.Lanes {
		_, _ = fmt.Fprintf(table, "  %s\t%s\t%s\t%s\t%s\n", lane.Label, lane.Action, dash(lane.Provider), dash(lane.Model), lane.Reason)
	}
	_ = table.Flush()
}

type setupProvidersOutput struct {
	Plan      []setupLanePlan `json:"plan"`
	Applied   bool            `json:"applied"`
	DryRun    bool            `json:"dry_run"`
	Declined  []string        `json:"declined,omitempty"`
	FollowUps []string        `json:"follow_ups,omitempty"`
	Report    laneReport      `json:"report"`
}

func newSetupProvidersCommand(deps setupProvidersDeps) *cobra.Command {
	var options setupProvidersOptions
	command := &cobra.Command{
		Use:   "providers",
		Short: "Configure retrieval and people inference providers",
		Long: `Read the environment and configure every lane that is still unset:

  ` + setupVoyageKeyEnv + `   search by meaning with Voyage contextual embeddings (conversation
                   windows for chats, turn-aware chunks for meetings), semantic
                   people search, and the visual attachment lane once its probe
                   manifest exists
  ` + setupOpenAIKeyEnv + `   search by meaning on the OpenAI-compatible path when no Voyage key
                   is present
  (no keys)        Ollama with granite-embedding:30m, or the shared local embedding server

Choose a hosted people inference provider with --provider openai, openrouter,
or venice. Supply --model, a credential source, retention and training
assertions, and --allow-sensitive=true or --allow-sensitive=false. Setup checks
the named provider with a synthetic request before consent and selection.
For a Codex subscription, run msgvault person provider enroll-codex with a
profile name and explicit source scope and policy flags. Codex enrollment
requires a terminal and uses daemon device login; setup never starts the login
flow.

Hosted lanes require confirmation. Setup prints the planned changes and asks
before writing them. Configured lanes keep their settings unless a server switch is requested. Probe
manifests are expected at
<home>/` + setupVoyageManifestName + `.

The people sweep can send archive excerpts and infer personal attributes.
--allow-sensitive controls whether sensitive excerpts may be included.
--yes accepts provider prompts; it does not choose a provider or a model.`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			return runSetupProviders(command, deps, options)
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.embeddingServer, "embedding-server", "", "Embedding server API base URL")
	flags.StringVar(&options.embeddingModel, "embedding-model", "", "Embedding server model")
	flags.IntVar(&options.embeddingDimensions, "embedding-dimensions", 0, "Embedding vector dimensions")
	flags.BoolVar(&options.localEmbeddings, "local-embeddings", false, "Use the shared local embedding server for search by meaning")
	command.MarkFlagsMutuallyExclusive("embedding-server", "local-embeddings")
	flags.BoolVar(&options.yes, "yes", false, "Accept every provider disclosure without prompting")
	flags.BoolVar(&options.dryRun, "dry-run", false, "Print the plan and the current lane report without writing anything")
	flags.BoolVar(&options.jsonOutput, flagJSON, false, "Output structured JSON")
	flags.BoolVar(&options.allowSensitive, "allow-sensitive", false,
		"Allow the people sweep to send sensitive archive excerpts to its inference provider and infer sensitive personal attributes")
	flags.StringVar(&options.retentionPosture, "retention-posture", setupPostureDeclared,
		"Retention assertion recorded for embedding and inference providers")
	flags.StringVar(&options.trainingPosture, "training-posture", setupPostureDeclared,
		"Training assertion recorded for embedding and inference providers")
	flags.StringVar(&options.providerID, "provider", "", "People inference provider preset: openai, openrouter, or venice")
	flags.StringVar(&options.model, "model", "", "Explicit people inference model ID")
	flags.StringVar(&options.credentialEnv, "credential-env", "", "Read only this environment variable for people inference")
	flags.BoolVar(&options.apiKeyStdin, "api-key-stdin", false, "Read the people inference API key from standard input")
	return command
}

func runSetupProviders(command *cobra.Command, deps setupProvidersDeps, options setupProvidersOptions) error {
	options.embeddingServer = strings.TrimSpace(options.embeddingServer)
	options.embeddingModel = strings.TrimSpace(options.embeddingModel)
	if (command.Flags().Changed("embedding-server") || command.Flags().Changed("embedding-model") || command.Flags().Changed("embedding-dimensions")) && options.embeddingServer == "" && options.embeddingModel == "" && options.embeddingDimensions == 0 {
		return errors.New("--embedding-server, --embedding-model, and a positive --embedding-dimensions are required together")
	}
	nemotron := options.embeddingModel == embedlocal.Nemotron35Embed8BModel
	if nemotron && !command.Flags().Changed("embedding-dimensions") {
		info, _ := embedlocal.TextInfoFor(options.embeddingModel)
		options.embeddingDimensions = info.Dimensions
	}
	if err := validateSetupProvidersOptions(options); err != nil {
		return err
	}
	if options.providerID != "" {
		if !command.Flags().Changed("retention-posture") || !command.Flags().Changed("training-posture") ||
			!command.Flags().Changed("allow-sensitive") {
			return errors.New("--provider requires explicit --retention-posture, --training-posture, and --allow-sensitive=true|false")
		}
		if options.credentialEnv == "" && !options.apiKeyStdin &&
			(deps.isTerminal == nil || !deps.isTerminal(command)) {
			return errors.New("--provider requires --credential-env or --api-key-stdin outside a terminal")
		}
	}
	if deps.remoteConfigured != nil && deps.remoteConfigured() {
		return errors.New("setup providers cannot run against a configured remote daemon: it edits this machine's config.toml, which the remote daemon never reads; run it on the daemon host, or pass --local to configure a daemon on this machine")
	}
	if deps.readConfigFile == nil || deps.editConfigTables == nil || deps.loadConfig == nil {
		return errors.New("setup providers config editing is unavailable")
	}
	ctx := command.Context()
	before, err := deps.readConfigFile()
	if err != nil {
		return err
	}
	loaded, err := deps.loadConfig(before)
	if err != nil {
		return err
	}
	if nemotron {
		if err := checkNemotronBackend(loaded); err != nil {
			return err
		}
		options.embeddingServer = kitServerBase(options.embeddingServer)
		if options.providerID != "" {
			return errors.New("configure the people provider separately from the Nemotron message preset")
		}
	}
options.missingPeoplePostures = !nemotron && options.embeddingServer != "" && loaded.Vector.Enabled && loaded.Vector.People.Enabled && (!loaded.Vector.Embeddings.LocalOnly || embeddingProviderName(options.embeddingServer) != "local") && loaded.Vector.Embeddings.EffectiveAPIFormat() != vector.APIFormatVoyageContextual && (loaded.Vector.Embeddings.EffectiveAPIFormat() != vector.APIFormatKit || strings.TrimRight(loaded.Vector.Embeddings.Endpoint, "/") != strings.TrimRight(options.embeddingServer, "/")) && (!command.Flags().Changed("retention-posture") || !command.Flags().Changed("training-posture"))
	if options.missingPeoplePostures && !options.dryRun {
		return errors.New("switching people search requires explicit --retention-posture and --training-posture for the embedding server")
	}
	if options.providerID != "" && loaded.People.Sweep.Enabled {
		return errors.New("people sweep is already enabled; use person provider add and person provider use to change providers")
	}
	// Read saved assertions before config defaults turn an absent
	// posture into "unknown". Only the corresponding explicit flag replaces
	// an existing assertion; inference still uses its own command defaults.
	var saved config.Config
	keys, err := toml.Decode(string(before.Content), &saved)
	if err != nil {
		return fmt.Errorf("read saved provider settings: %w", err)
	}
	options.personRetentionPosture = setupPosture(saved.Vector.People.RetentionPosture, options.retentionPosture, command.Flags().Changed("retention-posture"))
	options.personTrainingPosture = setupPosture(saved.Vector.People.TrainingPosture, options.trainingPosture, command.Flags().Changed("training-posture"))
	now := time.Now()
	if deps.now != nil {
		now = deps.now()
	}
	var detection setupDetection
	if !nemotron {
		detection = detectSetupProviders(ctx, loaded, deps, options)
	}
	detection.configKeys = keys
	plan := planSetupProviders(loaded, detection, options, now)
	if options.embeddingServer != "" {
		credentials, err := providercredentials.Read(loaded.TokensDir())
		if err != nil {
			return fmt.Errorf("read provider credentials: %w", err)
		}
		if err := planServerCredentialRemoval(credentials, &plan); err != nil {
			return err
		}
		if nemotron {
			if err := prepareNemotron(ctx, deps, before, loaded, &plan, credentials); err != nil {
				return err
			}
		}
	}
	out := command.OutOrStdout()
	if !options.jsonOutput {
		writeSetupPlan(out, loaded.ConfigFilePath(), &plan)
		_, _ = fmt.Fprintln(out)
	}

	var declined []string
	reader := bufio.NewReader(command.InOrStdin())
	gates := plan.gates()
	if options.dryRun {
		if !options.jsonOutput {
			for _, gate := range gates {
				_, _ = fmt.Fprintln(out, gateDisclosure(gate, &plan))
			}
			_, _ = fmt.Fprintln(out, "Dry run: nothing written.")
			_, _ = fmt.Fprintln(out)
		}
		return writeSetupProvidersResult(command, deps, loaded, &plan, options, false, declined)
	}
	if len(gates) > 0 && !options.yes {
		if deps.isTerminal == nil || !deps.isTerminal(command) || options.jsonOutput {
			return fmt.Errorf("setup providers needs one consent per provider (%s); review the plan with --dry-run, then re-run with --yes",
				strings.Join(gates, ", "))
		}
		for _, gate := range gates {
			if !slices.Contains(plan.gates(), gate) {
				continue
			}
			_, _ = fmt.Fprintln(out, gateDisclosure(gate, &plan))
			_, _ = fmt.Fprintf(out, "Enable the %s lanes? [y/N]: ", gate)
			answer, readErr := reader.ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return fmt.Errorf("read consent answer: %w", readErr)
			}
			if !isYesAnswer(strings.ToLower(strings.TrimSpace(answer))) {
				declined = append(declined, gate)
				plan.declineGate(gate)
				plan.refreshDependencies(loaded, detection, options, now)
			}
			_, _ = fmt.Fprintln(out)
		}
	} else if !options.jsonOutput {
		for _, gate := range gates {
			_, _ = fmt.Fprintln(out, gateDisclosure(gate, &plan))
			_, _ = fmt.Fprintf(out, "Accepted with --yes.\n\n")
		}
	}

	for i, lane := range plan.Lanes {
		if !lane.local || lane.Action != planActionEnable || (detection.embeddingError == nil && detection.embeddingEndpoint != "") {
			continue
		}
		err := installSetupLocalEmbeddings(command, deps, options, reader, lane.Model)
		if err != nil {
			plan.Lanes[i].Action, plan.Lanes[i].Reason = planActionPending, err.Error()
			plan.Lanes[i].edits = nil
			plan.Lanes[i].next = []string{"msgvault setup providers --local-embeddings"}
			plan.refreshDependencies(loaded, detection, options, now)
		}
	}
	if err := applySetupProvidersPlan(command, deps, before, &plan, options.jsonOutput); err != nil {
		return err
	}
	var runErr error
	if slices.Contains(plan.gates(), gateServer) {
		runErr = runSetupServerSteps(command, deps, &plan, loaded)
	}
	resultErr := writeSetupProvidersResult(command, deps, nil, &plan, options, plan.writes(), declined)
	return errors.Join(runErr, resultErr)
}

func installSetupLocalEmbeddings(command *cobra.Command, deps setupProvidersDeps, options setupProvidersOptions, reader *bufio.Reader, model string) error {
	if !options.localEmbeddings && (options.yes || options.jsonOutput || deps.isTerminal == nil || !deps.isTerminal(command)) {
		return errors.New("local embeddings need an explicit selection; run msgvault setup providers --local-embeddings")
	}
	dir, err := localEmbeddingsDirFor(command.Context(), model)
	if err != nil {
		return fmt.Errorf("local embedding directory: %w", err)
	}
	_, err = deps.localInstall(command.Context(), embedlocal.InstallOptions{DataDir: dir, Model: model, Confirm: func(_ context.Context, size int64) (bool, error) {
		if options.yes {
			return true, nil
		}
		if options.jsonOutput || deps.isTerminal == nil || !deps.isTerminal(command) {
			return false, errors.New("local embedding download needs confirmation; run msgvault setup providers --local-embeddings --yes")
		}
		_, _ = fmt.Fprintf(command.OutOrStdout(), "Download approximately %d bytes for local embeddings.\nDownload? [y/N]: ", size)
		answer, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("read download answer: %w", err)
		}
		return isYesAnswer(strings.ToLower(strings.TrimSpace(answer))), nil
	}})
	return err
}

func setupPosture(saved, proposed string, override bool) string {
	if saved != "" && !strings.EqualFold(strings.TrimSpace(saved), "unknown") && !override {
		return saved
	}
	return proposed
}

// The people-provider commands need a published profile for daemon-owned
// checks and consent. Keep their existing gates and restore the entire setup
// configuration if any step fails. Retain each publication's identity so a
// concurrent edit is never adopted as our rollback target.
func applySetupProvidersPlan(command *cobra.Command, deps setupProvidersDeps, before config.ConfigFile, plan *setupProvidersPlan, quiet bool) (retErr error) {
	edits := plan.mergedEdits()
	if len(edits) == 0 && plan.inference == nil {
		return nil
	}
	if deps.restoreConfigFile == nil {
		return errors.New("setup providers config rollback is unavailable")
	}
	current := before
	changed := false
	defer func() {
		if retErr != nil && changed && current.Exists {
			if _, err := deps.restoreConfigFile(current, before); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restore setup config: %w", err))
			}
		}
	}()
	record := func(snapshot config.ConfigFile, err error) (config.ConfigFile, error) {
		if err == nil || (errors.Is(err, config.ErrConfigChanged) && snapshot.Exists) {
			current = snapshot
			changed = true
		}
		return snapshot, err
	}
	edit := func(etag string, edits []config.TableEdit) (config.ConfigFile, error) {
		if etag != current.ETag {
			return config.ConfigFile{}, config.ErrConfigConflict
		}
		return record(deps.editConfigTables(etag, edits))
	}
	if len(edits) > 0 {
		if err := config.ValidateConfigTableEdits(before, edits); err != nil {
			return fmt.Errorf("planned config changes are invalid: %w", err)
		}
		if _, err := edit(before.ETag, edits); err != nil {
			return fmt.Errorf("write config: %w", err)
		}
	}
	if plan.inference != nil {
		if deps.personProvider == nil {
			return errors.New("people provider onboarding is unavailable")
		}
		provider := deps.personProvider()
		provider.readConfigFile = func() (config.ConfigFile, error) {
			snapshot, err := deps.readConfigFile()
			if err == nil && (snapshot.Exists != current.Exists ||
				(current.Exists && !config.SameConfigFileVersion(snapshot, current))) {
				return config.ConfigFile{}, config.ErrConfigConflict
			}
			return snapshot, err
		}
		provider.editConfigTables = edit
		provider.restoreConfigFile = func(published, previous config.ConfigFile) (config.ConfigFile, error) {
			return record(deps.restoreConfigFile(published, previous))
		}
		if err := onboardSetupInferenceProfile(command, provider, *plan.inference, quiet); err != nil {
			return err
		}
	}
	return nil
}

// writeSetupProvidersResult reloads the config (unless the caller passes the
// unchanged one) and prints the lane report plus follow-up commands.
func writeSetupProvidersResult(
	command *cobra.Command,
	deps setupProvidersDeps,
	loaded *config.Config,
	plan *setupProvidersPlan,
	options setupProvidersOptions,
	applied bool,
	declined []string,
) error {
	ctx := command.Context()
	if loaded == nil {
		snapshot, err := deps.readConfigFile()
		if err != nil {
			return err
		}
		loaded, err = deps.loadConfig(snapshot)
		if err != nil {
			return err
		}
	}
	// Read retains any load error in the snapshot so each lane can report it.
	credentials, _ := providercredentials.Read(loaded.TokensDir())
	env := setupEnvironment{lookupEnv: deps.lookupEnv, fileExists: deps.fileExists, credentials: credentials}
	if deps.consentState != nil {
		env.consent = deps.consentState(ctx, loaded)
	}
	report := buildLaneReport(loaded, env)
	if plan.migrateText && plan.writes() {
		for i := range report.Lanes {
			if report.Lanes[i].Lane == laneTextSearch {
				report.Lanes[i].Next = []string{"msgvault embeddings status"}
			}
			if report.Lanes[i].Lane == lanePersonSearch && loaded.Vector.People.Enabled {
				report.Lanes[i].Next = nil
				report.Lanes[i].Reason = "Review people search consent after the new message index is active."
			}
		}
	}
	for _, lane := range plan.Lanes {
		if lane.local && lane.Action == planActionPending && !loaded.Vector.Enabled {
			for i := range report.Lanes {
				if report.Lanes[i].Lane == lane.Lane {
					report.Lanes[i].State, report.Lanes[i].Reason, report.Lanes[i].Next = laneStatePending, lane.Reason, lane.next
				}
			}
		}
	}
	followUps := setupFollowUps(ctx, deps, loaded, plan, applied)
	if options.jsonOutput {
		encoder := jsontext.NewEncoder(command.OutOrStdout(), jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))

		return json.MarshalEncode(encoder, setupProvidersOutput{
			Plan: plan.Lanes, Applied: applied, DryRun: options.dryRun,
			Declined: declined, FollowUps: followUps, Report: report,
		}, json.Deterministic(true))
	}
	out := command.OutOrStdout()
	if applied {
		_, _ = fmt.Fprintf(out, "Configuration written to %s\n\n", loaded.ConfigFilePath())
	}
	if err := writeLaneReport(out, report, false); err != nil {
		return err
	}
	if len(followUps) > 0 {
		_, _ = fmt.Fprintln(out)
		if options.dryRun {
			_, _ = fmt.Fprintln(out, "Next steps after applying:")
		} else {
			_, _ = fmt.Fprintln(out, "Next steps:")
		}
		for i, step := range followUps {
			_, _ = fmt.Fprintf(out, "  %d. %s\n", i+1, step)
		}
	}
	return nil
}

func setupFollowUps(ctx context.Context, deps setupProvidersDeps, loaded *config.Config, plan *setupProvidersPlan, applied bool) []string {
	var steps []string
	seen := map[string]bool{}
	add := func(step string) {
		if step != "" && !seen[step] {
			seen[step] = true
			steps = append(steps, step)
		}
	}
	if applied && !plan.restarted && deps.daemonAlive != nil && deps.daemonAlive(ctx, loaded) {
		add("msgvault daemon restart")
	}
	for _, lane := range plan.Lanes {
		if lane.Action == planActionEnable || lane.Action == planActionPending || lane.Action == planActionOnboard {
			for _, step := range lane.next {
				add(step)
			}
		}
	}
	sort.SliceStable(steps, func(i, j int) bool {
		// Probes and consents before builds, so the printed order is runnable.
		return followUpRank(steps[i]) < followUpRank(steps[j])
	})
	return steps
}

func followUpRank(step string) int {
	switch {
	case strings.Contains(step, " probe"):
		return 0
	case step == "msgvault daemon restart":
		return 1
	case strings.Contains(step, " consent"):
		return 2
	case strings.Contains(step, "setup providers"):
		return 3
	case strings.Contains(step, " build"):
		return 4
	default:
		return 5
	}
}

// onboardSetupInferenceProfile publishes, checks, consents to, and selects
// one people-sweep profile through the same path `person provider add`,
// `consent`, and `use` take, so setup never bypasses a gate those commands
// enforce. Existing profiles are not re-added; a missing consent or
// selection is completed.
func onboardSetupInferenceProfile(
	command *cobra.Command,
	deps personProviderCommandDeps,
	plan setupInferencePlan,
	quiet bool,
) error {
	if deps.readConfigFile == nil {
		return errors.New("people provider config editing is unavailable")
	}
	// The add step's own summary tells the operator to run consent and use
	// next, which setup does itself, so that step always runs silently; the
	// consent disclosure and the selection notice are kept unless --json.
	silent := silentSetupCommand(command)
	target := command
	if quiet {
		target = silent
	}
	before, err := deps.readConfigFile()
	if err != nil {
		return err
	}
	sweep, err := personProviderConfigFromSnapshot(deps, before)
	if err != nil {
		return err
	}
	if _, exists := sweep.Providers[plan.name]; !exists {
		if err := runPersonProviderAdd(silent, deps, plan.name, plan.options); err != nil {
			return fmt.Errorf("onboard people provider %q: %w", plan.name, err)
		}
		if !quiet {
			_, _ = fmt.Fprintf(command.OutOrStdout(), "Added and checked people provider profile %q.\n", plan.name)
		}
	}
	after, err := deps.readConfigFile()
	if err != nil {
		return err
	}
	sweep, err = personProviderConfigFromSnapshot(deps, after)
	if err != nil {
		return err
	}
	selected, err := selectPersonProviderConfig(sweep, plan.name)
	if err != nil {
		return err
	}
	selected.Enabled = true
	if err := consentSetupInferenceProfile(target, deps, plan.name, selected); err != nil {
		return fmt.Errorf("consent to people provider %q: %w", plan.name, err)
	}
	if sweep.Enabled && sweep.Provider.Name == plan.name {
		return nil
	}
	useDeps := deps
	useDeps.config = func() peoplesweep.Config { return sweep }
	if err := runPersonProviderUse(target, useDeps, plan.name, false); err != nil {
		return fmt.Errorf("select people provider %q: %w", plan.name, err)
	}
	return nil
}

// silentSetupCommand mirrors command's context and stdin with discarded
// standard output, for steps whose own summary would contradict the pass.
func silentSetupCommand(command *cobra.Command) *cobra.Command {
	silent := &cobra.Command{Use: command.Use}
	silent.SetContext(command.Context())
	silent.SetOut(io.Discard)
	silent.SetErr(command.ErrOrStderr())
	silent.SetIn(command.InOrStdin())
	return silent
}

// consentSetupInferenceProfile records consent directly when this process
// may write the archive, and otherwise proxies `person provider consent
// <name> --yes` to the daemon that owns it.
func consentSetupInferenceProfile(
	command *cobra.Command,
	deps personProviderCommandDeps,
	name string,
	selected peoplesweep.Config,
) error {
	directStore, _, err := personProviderMutationScope(command.Context(), deps)
	if err != nil {
		return err
	}
	if directStore {
		consentDeps := deps
		consentDeps.config = func() peoplesweep.Config { return selected }
		return runPersonProviderConsent(command, consentDeps, true, false, false)
	}
	if deps.proxy == nil {
		return errors.New("people provider daemon proxy is unavailable")
	}
	root := &cobra.Command{Use: "msgvault"}
	person := &cobra.Command{Use: "person"}
	provider := &cobra.Command{Use: personProviderCommandName}
	leaf := &cobra.Command{Use: cmdUseConsent}
	leaf.Flags().Bool("yes", false, "")
	if err := leaf.Flags().Set("yes", "true"); err != nil {
		return fmt.Errorf("set people provider consent flag: %w", err)
	}
	provider.AddCommand(leaf)
	person.AddCommand(provider)
	root.AddCommand(person)
	leaf.SetOut(command.OutOrStdout())
	leaf.SetErr(command.ErrOrStderr())
	return deps.proxy(leaf, []string{name}, nil)
}

func planServerText(loaded *config.Config, options setupProvidersOptions) setupLanePlan {
	e := loaded.Vector.Embeddings
	lane := setupLanePlan{Lane: laneTextSearch, Label: "Search by meaning", Provider: "custom", Model: options.embeddingModel}
	if options.embeddingModel == embedlocal.Nemotron35Embed8BModel {
		target := nemotronRecipe(e, options.embeddingServer)
		lane.Action, lane.Gate = planActionEnable, gateServer
		lane.Reason = "sends message text to " + serverEmbedURL(target.Endpoint)
		if target.APIKeyEnv == "" && e.APIKeyEnv != "" {
			lane.Reason += ". Setup clears api_key_env " + e.APIKeyEnv
		}
		return lane
	}
	if !loaded.Vector.Enabled {
		lane.Action, lane.Reason = planActionSkip, "search by meaning is disabled"
		return lane
	}
	if e.EffectiveAPIFormat() == vector.APIFormatVoyageContextual {
		lane.Action, lane.Provider, lane.Model, lane.Reason = planActionKeep, gateVoyage, e.Model, "contextual embeddings stay with Voyage"
		return lane
	}
	key := ""
	if sameProviderOrigin(e.Endpoint, options.embeddingServer) {
		key = e.APIKeyEnv
	}
	doc, query := serverTextPrefixes(options.embeddingModel)
	lane.Action, lane.Gate = planActionEnable, gateServer
	lane.Reason = "sends message text to " + serverEmbedURL(options.embeddingServer)
	if loaded.Vector.People.Enabled {
		lane.Reason += ", plus one attribute document per person"
	}
	lane.Reason += "; the whole message index rebuilds; semantic search is unavailable until it finishes"
	if key == "" && e.APIKeyEnv != "" {
		lane.Reason += "; api_key_env " + e.APIKeyEnv + " is cleared"
	}
	if e.EffectiveAPIFormat() != vector.APIFormatKit || e.Endpoint != options.embeddingServer || e.Model != options.embeddingModel || e.Dimension != options.embeddingDimensions || e.APIKeyEnv != key || e.LocalOnly || e.DocumentPrefix != doc || e.QueryPrefix != query {
		lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, tomlTableEmbeddings}, Values: map[string]any{"api_format": string(vector.APIFormatKit), "local_only": false, "endpoint": options.embeddingServer, "api_key_env": key, "model": options.embeddingModel, "dimension": options.embeddingDimensions, "document_prefix": doc, "query_prefix": query}}}
	}
	lane.next = []string{setupServerTextRetry}
	return lane
}

func planServerVisual(loaded *config.Config, options setupProvidersOptions) setupLanePlan {
	m := loaded.Vector.Multimodal
	lane := setupLanePlan{Lane: laneVisualSearch, Label: "Visual attachment search", Provider: m.Provider, Model: m.Model}
	if !m.Enabled {
		lane.Action, lane.Reason = planActionSkip, "visual search is disabled"
		return lane
	}
	if !strings.HasPrefix(options.embeddingModel, setupGeminiModel) {
		lane.Action, lane.Reason = planActionKeep, "the server model does not embed images; photos stay on "+dash(m.Provider)
		return lane
	}
	candidate := m
	candidate.Provider, candidate.Endpoint, candidate.Model, candidate.Dimension = "kit", options.embeddingServer, options.embeddingModel, options.embeddingDimensions
	if !sameProviderOrigin(m.Endpoint, options.embeddingServer) {
		candidate.APIKeyEnv = ""
	}
	if err := candidate.Validate(); err != nil {
		lane.Action, lane.Reason = planActionKeep, err.Error()
		return lane
	}
	if m.Provider == gateVoyage && m.ImagesEnabled() {
		provider, err := visualVoyageConfig(loaded.Vector)
		if err != nil {
			lane.Action, lane.Reason = planActionKeep, err.Error()
			return lane
		}
		policy, err := provider.Policy()
		if err != nil {
			lane.Action, lane.Reason = planActionKeep, err.Error()
			return lane
		}
		if _, err := policy.Authorize(provider.Manifest, voyage.CapabilityImageGIFStill); err == nil {
			lane.Action, lane.Reason = planActionKeep, "Voyage indexes still GIFs, which the server cannot embed; photos stay on Voyage"
			return lane
		}
	}
	lane.Action, lane.Gate, lane.Provider, lane.Model = planActionEnable, gateServer, "kit", candidate.Model
	lane.Reason = "sends eligible images and video to " + serverEmbedURL(options.embeddingServer) + "; videos over 120 seconds are not indexed; the photo index rebuilds"
	if candidate.APIKeyEnv == "" && m.APIKeyEnv != "" {
		lane.Reason += "; api_key_env " + m.APIKeyEnv + " is cleared"
	}
	if m.Provider != candidate.Provider || m.Endpoint != candidate.Endpoint || m.Model != candidate.Model || m.Dimension != candidate.Dimension || m.APIKeyEnv != candidate.APIKeyEnv {
		lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, "multimodal"}, Values: map[string]any{"provider": "kit", "endpoint": candidate.Endpoint, "model": candidate.Model, "dimension": candidate.Dimension, "api_key_env": candidate.APIKeyEnv}}}
	}
	lane.next = []string{setupServerVisualBuild}
	return lane
}

// serverTextPrefixes returns each role's prefix for model. The server's /embed
// route encodes text as given, so the client adds each prefix once.
func serverTextPrefixes(model string) (doc, query string) {
	switch {
	case strings.HasPrefix(model, setupGeminiModel):
		return setupGeminiDocPrefix, setupGeminiQueryPrefix
	case strings.HasPrefix(model, setupNomicTextModel):
		return setupNomicDocPrefix, setupNomicQueryPrefix
	}
	if info, ok := embedlocal.TextInfoFor(model); ok {
		return info.DocumentPrefix, info.QueryPrefix
	}
	return "", ""
}

// kitServerBase returns the base Kit's /embed route sits under. A server
// recorded by its root URL serves /v1/embed; any other path is the base.
func kitServerBase(server string) string {
	server = strings.TrimRight(server, "/")
	if u, err := url.Parse(server); err == nil && u.Path == "" {
		return server + "/v1"
	}
	return server
}

func serverEmbedURL(server string) string { return strings.TrimRight(server, "/") + "/embed" }

func sameProviderOrigin(a, b string) bool {
	first, err := providercredentials.EndpointOrigin(a)
	if err != nil {
		return false
	}
	second, err := providercredentials.EndpointOrigin(b)
	return err == nil && first == second
}

// runSetupServerSteps finishes a saved server switch. The text build resumes
// a matching generation or creates one when the active index is stale.
// The moved lanes list what is left until every step succeeds.
func runSetupServerSteps(command *cobra.Command, deps setupProvidersDeps, plan *setupProvidersPlan, loaded *config.Config) error {
	var moved []*setupLanePlan
	textMoved, visualMoved := false, false
	for i := range plan.Lanes {
		lane := &plan.Lanes[i]
		if lane.Gate != gateServer || lane.Action != planActionEnable {
			continue
		}
		moved = append(moved, lane)
		textMoved = textMoved || lane.Lane == laneTextSearch && !plan.migrateText
		visualMoved = visualMoved || lane.Lane == laneVisualSearch
	}
	// Progress goes to stderr so --json stdout stays one document.
	progress := &cobra.Command{Use: command.Use}
	progress.SetContext(command.Context())
	progress.SetOut(command.ErrOrStderr())
	progress.SetErr(command.ErrOrStderr())
	progress.SetIn(command.InOrStdin())
	type step struct {
		command string
		run     func() error
	}
	steps := []step{{"msgvault daemon restart", func() error {
		snapshot, err := deps.readConfigFile()
		if err != nil {
			return err
		}
		cfg, err := deps.loadConfig(snapshot)
		if err != nil {
			return err
		}
		if err := deps.restart(progress, cfg); err != nil {
			return err
		}
		plan.restarted = true
		return nil
	}}}
	if textMoved && loaded.Vector.People.Enabled {
		steps = append(steps, step{"msgvault person provider consent --semantic-embeddings --yes", func() error { return deps.personConsent(progress) }})
	}
	if textMoved {
		steps = append(steps, step{setupServerTextBuild, func() error { return deps.textBuild(progress) }})
	}
	if visualMoved {
		steps = append(steps, step{setupServerVisualBuild, func() error { return deps.visualBuild(progress) }})
	}
	fail := func(failed int, name string, err error) error {
		var remaining []string
		for _, next := range steps[failed:] {
			if next.command == setupServerTextBuild {
				remaining = append(remaining, setupServerTextRetry)
			} else {
				remaining = append(remaining, next.command)
			}
		}
		for _, lane := range moved {
			lane.next = remaining
		}
		return fmt.Errorf("%s failed: %w; run the same `msgvault setup providers` command again to finish the switch", name, err)
	}
	if err := removeServerCredentials(loaded, plan); err != nil {
		return fail(0, "removing stored credentials", err)
	}
	for i, item := range steps {
		_, _ = fmt.Fprintln(command.ErrOrStderr(), item.command)
		if err := item.run(); err != nil {
			return fail(i, item.command, err)
		}
	}
	for _, lane := range moved {
		lane.next = nil
	}
	return nil
}

func serverCredentialID(lane string) string {
	switch lane {
	case laneTextSearch:
		return providercredentials.VectorEmbeddingsID
	case laneVisualSearch:
		return providercredentials.VectorMultimodalID
	default:
		return ""
	}
}

// planServerCredentialRemoval names each moved lane's stored key bound to
// another origin and captures its revision, so only that record is removed.
func planServerCredentialRemoval(snapshot providercredentials.Snapshot, plan *setupProvidersPlan) error {
	origin, err := providercredentials.EndpointOrigin(plan.server)
	if err != nil {
		return fmt.Errorf("embedding server origin: %w", err)
	}
	plan.serverCredentials = make(map[string]string)
	for i := range plan.Lanes {
		lane := &plan.Lanes[i]
		id := serverCredentialID(lane.Lane)
		if id == "" || lane.Gate != gateServer || lane.Action != planActionEnable {
			continue
		}
		for _, entry := range snapshot.Metadata() {
			if entry.ID != id || entry.Origin == origin {
				continue
			}
			if plan.migrateText {
				// Only the daemon may retire this key, after activation.
				plan.retireRevision = snapshot.StoredRevision(id)
				continue
			}
			revision, err := snapshot.Revision(id)
			if err != nil {
				return fmt.Errorf("read %s credential revision: %w", id, err)
			}
			plan.serverCredentials[id] = revision
			lane.Reason += "; stored credential for " + id + " will be removed; add a key with `msgvault credentials set " + id + " --stdin`"
		}
	}
	return nil
}

func removeServerCredentials(loaded *config.Config, plan *setupProvidersPlan) error {
	for _, lane := range plan.Lanes {
		id := serverCredentialID(lane.Lane)
		revision, ok := plan.serverCredentials[id]
		if !ok || lane.Gate != gateServer || lane.Action != planActionEnable {
			continue
		}
		if err := removeServerCredential(loaded, id, revision); err != nil {
			return err
		}
	}
	return nil
}

func removeServerCredential(cfg *config.Config, id, revision string) error {
	if _, err := providercredentials.DeleteIfRevision(cfg.TokensDir(), revision, id, func() error { return nil }); err != nil {
		return fmt.Errorf("remove stored credential for %s: %w", id, err)
	}
	return nil
}
