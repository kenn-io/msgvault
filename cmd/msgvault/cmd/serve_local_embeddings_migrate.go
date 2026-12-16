package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"time"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/vector"
)

func graniteEmbeddings(e vector.EmbeddingsConfig) (vector.EmbeddingsConfig, error) {
	info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	if !ok {
		return e, errors.New("built-in Granite model unavailable")
	}
	e.Model = info.Name
	e.Dimension = info.Dimensions
	e.DocumentPrefix = info.DocumentPrefix
	e.QueryPrefix = info.QueryPrefix
	e.MaxInputChars = info.MaxTokens - 2
	return e, nil
}

func carryLocalPersonConsent(ctx context.Context, st personProviderStore, cfg vector.Config) error {
	if !cfg.Embeddings.LocalOnly {
		return nil
	}
	exact, err := cfg.ExactSemanticPersonEmbeddingProfile()
	if err != nil {
		return nil //nolint:nilerr // An invalid policy cannot have an active grant.
	}
	local, err := cfg.SemanticPersonEmbeddingProfile()
	if err != nil {
		return nil //nolint:nilerr // An invalid local profile cannot receive a grant.
	}
	active, err := st.HasActivePersonSemanticEmbeddingConsent(ctx, exact.Fingerprint)
	if err != nil || !active {
		return err
	}
	if _, err := st.EnsurePersonSemanticEmbeddingProfile(ctx, local); err != nil {
		return err
	}
	_, _, err = st.GrantPersonSemanticEmbeddingConsent(ctx, local.Fingerprint, personProviderConsentActor)
	return err
}

func (c *localEmbeddingsController) migrateTextIndex(ctx context.Context, report func(api.LocalEmbeddingsStatus), snapshot config.ConfigFile, loaded *config.Config, marker map[string]any, recovery bool) error {
	c.handle.mu.Lock()
	live := c.handle.vf
	c.handle.mu.Unlock()
	server, _ := marker["server"].(string)
	if live == nil {
		if server != "" {
			return errors.New("cannot start Nemotron migration: current vector runtime failed to initialize")
		}
		return nil
	}
	var recipe config.TableEdit
	if server != "" {
		recipe = serverRecipeEdit(nemotronRecipe(loaded.Vector.Embeddings, server))
	} else {
		info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
		if !ok {
			return errors.New("built-in Granite model unavailable")
		}
		recipe = builtinRecipeEdit(info.Name, info.Dimensions, info.DocumentPrefix, info.QueryPrefix, info.MaxTokens-2)
	}
	edits := []config.TableEdit{recipe}
	candidate, err := config.PreviewConfigTableEdits(snapshot, edits)
	if err != nil {
		return err
	}
	next, err := loaded.ReloadConfigFile(candidate)
	if err != nil {
		return err
	}
	if next.DatabaseDSN() != c.dbPath || next.Data.DataDir != c.state.cfg.Data.DataDir || next.Vector.DBPath != live.Cfg.DBPath {
		return errors.New("restart msgvault to use the new storage settings")
	}
	vecCfg, err := resolvedVectorConfig(ctx, c.store, next.Vector)
	if err != nil {
		return err
	}
	backend := live.Backend
	fingerprint := vecCfg.GenerationFingerprint()
	active, err := setupActiveGeneration(ctx, backend, fingerprint)
	if err != nil {
		return err
	}
	if err := c.refuseCustomBuild(ctx, backend, loaded.Vector, fingerprint); err != nil {
		return err
	}
	alreadyActive := active != nil && active.Fingerprint == fingerprint
	credentials, err := providercredentials.Read(next.TokensDir())
	if err != nil {
		return fmt.Errorf("load text embedding credentials: %w", err)
	}
	if server != "" {
		source, err := nemotronSource(ctx, c.store, next, vecCfg)
		if err != nil {
			return err
		}
		if source != marker["source"] {
			return errors.New("Nemotron request belongs to a different archive or scope")
		}
		if err := checkNemotronCredentials(credentials, loaded.Vector, vecCfg.Embeddings, os.LookupEnv); err != nil {
			return err
		}
	} else {
		vecCfg.Embeddings.Endpoint, err = c.graniteEndpoint(ctx, report, embedlocal.Granite30MModel, alreadyActive)
		if err != nil {
			return err
		}
	}
	state := *c.state
	vecCfg.Multimodal = live.Cfg.Multimodal
	next.Vector = vecCfg
	state.cfg = next
	vf, err := live.configureText(ctx, &state, vecCfg, credentials)
	if err != nil {
		return err
	}
	edited, published, committed := false, false, config.ConfigFile{}
	finish := func() error {
		c.handle.mu.Lock()
		c.handle.vf = vf
		c.followed, c.followedURL = "", ""
		published = true
		c.handle.mu.Unlock()
		if err := publishTextVectorFeatures(ctx, c.store, c.server, c.scheduler, vf, &state); err != nil {
			return err
		}
		return clearGraniteMigration(loaded.ConfigFilePath(), committed)
	}
	edit := func(context.Context) error {
		file, err := editGraniteConfig(loaded.ConfigFilePath(), snapshot, edits, true)
		if errors.Is(err, config.ErrConfigConflict) {
			return localEmbeddingsConflictError{cause: err}
		}
		edited, committed = err == nil, file
		return err
	}
	if alreadyActive {
		if err := edit(ctx); err != nil {
			return err
		}
		return finish()
	}
	// Status follows the candidate's fingerprint while search continues to
	// use the active generation. A successful publish replaces both.
	if server != "" {
		publishEmbeddingStatus(ctx, c.store, c.server, vf)
		defer func() {
			if !published {
				publishEmbeddingStatus(ctx, c.store, c.server, live)
			}
		}()
	}
	report(api.LocalEmbeddingsStatus{Phase: "indexing"})
	stderr := &childStderr{w: slog.NewLogLogger(state.logger.Handler(), slog.LevelInfo).Writer()}
	buildCtx := api.WithVectorConfig(withInvocation(ctx, &state), vecCfg)
	buildCtx = api.WithBeforeGeneration(buildCtx, func(ctx context.Context, backend vector.Backend) error {
		return c.refuseCustomBuild(ctx, backend, loaded.Vector, fingerprint)
	})
	// The config write is the commit point: it runs just before the build
	// activates the generation, so a conflict leaves the config untouched.
	buildCtx = api.WithBeforeActivation(buildCtx, edit)
	err = c.runner.RunCLICommand(buildCtx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--backstop", "--yes", "--setup-if-needed"}}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStderr {
			_, err := stderr.Write([]byte(event.Data))
			return err
		}
		return nil
	})
	if err != nil {
		err = localEmbeddingsCommandError(ctx, err, string(stderr.tail))
		if recovery && server != "" && !edited {
			edited, committed = true, snapshot
		}
		if edited && (!recovery || server != "") {
			// Cleanup must still run when shutdown canceled the build.
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err = errors.Join(err, c.revertGraniteEdit(rollbackCtx, backend, fingerprint, loaded, committed))
		}
		return err
	}
	// The edit runs only just before activation, which then succeeded.
	if !edited {
		return errors.New("embedding build finished without activating the requested generation")
	}
	return finish()
}

// The marker is saved with the settings, so a restart can distinguish an
// interrupted migration from a user choosing Granite independently.
func graniteMigrationDigest(file config.ConfigFile) (string, map[string]any, error) {
	var data map[string]any
	if _, err := toml.Decode(string(file.Content), &data); err != nil {
		return "", nil, fmt.Errorf("decode settings: %w", err)
	}
	vec, _ := data["vector"].(map[string]any)
	marker, ok := vec["granite_migration"].(map[string]any)
	if vec["granite_migration"] != nil && !ok {
		return "", nil, errors.New("invalid embedding migration marker")
	}
	if marker != nil {
		if err := validateMigrationMarker(marker); err != nil {
			return "", nil, err
		}
	}
	embed, _ := vec["embed"].(map[string]any)
	encoded, err := json.Marshal([]any{vec["embeddings"], vec["preprocess"], embed["scope"]}, json.Deterministic(true))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), marker, nil
}

func validateMigrationMarker(marker map[string]any) error {
	settings, _ := marker["settings"].(string)
	switch {
	case marker["version"] == int64(1):
		if len(marker) != 2 || settings == "" {
			return errors.New("invalid Granite migration marker")
		}
	case marker["version"] == int64(2) && marker["target"] == "nemotron":
		server, _ := marker["server"].(string)
		source, _ := marker["source"].(string)
		_, hasEnabled := marker["previous_enabled"].(bool)
		fields := serverRecipeEdit(vector.EmbeddingsConfig{}).Values
		if len(marker) != 7+len(fields) || settings == "" || !hasEnabled || len(source) != sha256.Size*2 ||
			vector.ValidateKitBaseURL(server) != nil || server != kitServerBase(server) ||
			(marker["state"] != "requested" && marker["state"] != "building") {
			return errors.New("invalid Nemotron migration marker")
		}
		for key, value := range fields {
			if _, ok := value.(int); ok {
				value = int64(0) // TOML decodes integers into int64.
			}
			if reflect.TypeOf(marker["previous_"+key]) != reflect.TypeOf(value) {
				return fmt.Errorf("invalid Nemotron migration snapshot field %s", key)
			}
		}
	default:
		return fmt.Errorf("unsupported Granite migration marker version %v or target", marker["version"])
	}
	return nil
}

func graniteMigrationPending(digest string, marker map[string]any) bool {
	return marker["settings"] == digest && marker["state"] != "requested"
}

func clearGraniteMigration(path string, expected config.ConfigFile) error {
	current, err := config.ReadConfigFile(path)
	if err != nil {
		return err
	}
	_, expectedMarker, err := graniteMigrationDigest(expected)
	if err != nil {
		return err
	}
	_, currentMarker, err := graniteMigrationDigest(current)
	if err != nil {
		return err
	}
	if expectedMarker == nil || !reflect.DeepEqual(currentMarker, expectedMarker) {
		return config.ErrConfigConflict
	}
	_, err = config.EditConfigTables(path, current.ETag, []config.TableEdit{{Path: []string{tomlTableVector, "granite_migration"}, Remove: true}})
	return err
}

// graniteEndpoint installs the built-in server unless Granite is already
// active, and returns its endpoint.
func (c *localEmbeddingsController) graniteEndpoint(ctx context.Context, report func(api.LocalEmbeddingsStatus), model string, alreadyActive bool) (string, error) {
	dir, err := localEmbeddingsDirFor(ctx, model)
	if err != nil {
		return "", err
	}
	if alreadyActive {
		return localEmbeddingEndpoint(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: true})
	}
	installation, err := c.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model,
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
		Progress: func(done, total int64) {
			if done > 0 {
				report(api.LocalEmbeddingsStatus{Phase: "downloading", DoneBytes: done, TotalBytes: total})
			}
		},
	})
	if err != nil {
		return "", err
	}
	return localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: dir, Executable: installation.Executable, Model: model, SkipOllama: true})
}

// refuseCustomBuild keeps a building index that the saved settings can't
// reproduce, such as a scoped rebuild, from being superseded by the migration.
func (c *localEmbeddingsController) refuseCustomBuild(ctx context.Context, backend vector.Backend, saved vector.Config, target string) error {
	building, err := backend.BuildingGeneration(ctx)
	if err != nil {
		return fmt.Errorf("lookup building generation: %w", err)
	}
	if building == nil || building.Fingerprint == target {
		return nil
	}
	if err := refuseNewerBuilding(building, target); err != nil {
		return err
	}
	current, err := resolvedVectorConfig(ctx, c.store, saved)
	if err != nil {
		return err
	}
	if building.Fingerprint == current.GenerationFingerprint() {
		return nil
	}
	return fmt.Errorf("finish or retire the custom index build (generation %d) before msgvault switches the message index", building.ID)
}

// revertGraniteEdit restores the previous recipe if activation failed after the config write.
// Embedding settings changed since the write stay as the user left them.
func (c *localEmbeddingsController) revertGraniteEdit(ctx context.Context, backend vector.Backend, target string, saved *config.Config, committed config.ConfigFile) error {
	if active, err := backend.ActiveGeneration(ctx); err == nil {
		if active.Fingerprint == target {
			return nil
		}
	} else if !errors.Is(err, vector.ErrNoActiveGeneration) {
		return err
	}
	e := saved.Vector.Embeddings
	recipe := builtinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
	_, marker, err := graniteMigrationDigest(committed)
	if err != nil {
		return err
	}
	edits := []config.TableEdit{recipe}
	if marker["target"] == "nemotron" {
		edits = previousServerEdits(marker)
	}
	edits = append(edits, config.TableEdit{Path: []string{tomlTableVector, "granite_migration"}, Remove: true})
	_, err = editGraniteConfig(saved.ConfigFilePath(), committed, edits, false)
	return err
}

func previousServerEdits(marker map[string]any) []config.TableEdit {
	recipe := serverRecipeEdit(vector.EmbeddingsConfig{})
	for key := range recipe.Values {
		recipe.Values[key] = marker["previous_"+key]
	}
	return []config.TableEdit{recipe, {Path: []string{tomlTableVector}, Values: map[string]any{"enabled": marker["previous_enabled"]}}}
}

// builtinRecipeEdit sets the recipe fields that select the built-in model.
func builtinRecipeEdit(model string, dimension int, docPrefix, queryPrefix string, maxInput int) config.TableEdit {
	return config.TableEdit{Path: []string{tomlTableVector, tomlTableEmbeddings}, Values: map[string]any{
		"model": model, "dimension": dimension, "document_prefix": docPrefix, "query_prefix": queryPrefix, "max_input_chars": maxInput,
	}}
}

func editGraniteConfig(path string, expected config.ConfigFile, edits []config.TableEdit, checkIndexing bool) (config.ConfigFile, error) {
	current, err := config.ReadConfigFile(path)
	if err != nil {
		return current, err
	}
	type settings struct {
		Vector struct {
			Enabled    bool           `toml:"enabled"`
			Migration  map[string]any `toml:"granite_migration"`
			Embeddings map[string]any `toml:"embeddings"`
			Preprocess map[string]any `toml:"preprocess"`
			Embed      map[string]any `toml:"embed"`
		} `toml:"vector"`
	}
	var before, now settings
	if _, err := toml.Decode(string(expected.Content), &before); err != nil {
		return current, fmt.Errorf("decode expected settings: %w", err)
	}
	if _, err := toml.Decode(string(current.Content), &now); err != nil {
		return current, fmt.Errorf("decode current settings: %w", err)
	}
	if before.Vector.Migration["target"] == "nemotron" && current.ETag != expected.ETag {
		return current, config.ErrConfigConflict
	}
	if before.Vector.Enabled != now.Vector.Enabled || !reflect.DeepEqual(before.Vector.Migration, now.Vector.Migration) ||
		!reflect.DeepEqual(before.Vector.Embeddings, now.Vector.Embeddings) ||
		(checkIndexing && (!reflect.DeepEqual(before.Vector.Preprocess, now.Vector.Preprocess) || !reflect.DeepEqual(before.Vector.Embed["scope"], now.Vector.Embed["scope"]))) {
		return current, config.ErrConfigConflict
	}
	if checkIndexing {
		candidate, err := config.PreviewConfigTableEdits(current, edits)
		if err != nil {
			return current, err
		}
		digest, _, err := graniteMigrationDigest(candidate)
		if err != nil {
			return current, err
		}
		values := map[string]any{"version": 1, "settings": digest}
		if before.Vector.Migration["target"] == "nemotron" {
			values["version"], values["state"] = 2, "building"
		}
		edits = append(edits, config.TableEdit{Path: []string{tomlTableVector, "granite_migration"}, Values: values})
	}
	return config.EditConfigTables(path, current.ETag, edits)
}
