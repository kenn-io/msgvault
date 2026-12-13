package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"reflect"
	"time"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

func (c *localEmbeddingsController) migrateBuiltinNomic(ctx context.Context, report func(api.LocalEmbeddingsStatus), snapshot config.ConfigFile, loaded *config.Config, recovery bool) error {
	if !c.handle.WaitContext(ctx) {
		return ctx.Err()
	}
	c.handle.mu.Lock()
	live := c.handle.vf
	c.handle.mu.Unlock()
	if live == nil {
		return nil
	}
	info, ok := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	if !ok {
		return errors.New("built-in Granite model unavailable")
	}
	edits := []config.TableEdit{builtinRecipeEdit(info.Name, info.Dimensions, info.DocumentPrefix, info.QueryPrefix, info.MaxTokens-2)}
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
	fingerprint := vecCfg.GenerationFingerprint()
	if err := refuseNewerGenerations(ctx, live.Backend, fingerprint); err != nil {
		return err
	}
	if err := c.refuseCustomBuild(ctx, live.Backend, loaded.Vector, fingerprint); err != nil {
		return err
	}
	active, err := live.Backend.ActiveGeneration(ctx)
	if err != nil && !errors.Is(err, vector.ErrNoActiveGeneration) {
		return fmt.Errorf("read active index: %w", err)
	}
	hasActive := err == nil
	alreadyActive := hasActive && active.Fingerprint == fingerprint
	endpoint, err := c.graniteEndpoint(ctx, report, info.Name, alreadyActive)
	if err != nil {
		return err
	}
	vecCfg.Embeddings.Endpoint = endpoint
	state := *c.state
	runtimeConfig := *next
	runtimeConfig.Vector = vecCfg
	runtimeConfig.Vector.Multimodal = live.Cfg.Multimodal
	state.cfg = &runtimeConfig
	credentials, err := providercredentials.Read(state.cfg.TokensDir())
	if err != nil {
		return fmt.Errorf("load text embedding credentials: %w", err)
	}
	vf, err := live.configureText(ctx, &state, runtimeConfig.Vector, credentials)
	if err != nil {
		return err
	}
	publish := func() error {
		c.handle.mu.Lock()
		c.handle.vf = vf
		c.handle.mu.Unlock()
		return publishTextVectorFeatures(ctx, c.store, c.server, c.scheduler, vf, &state)
	}
	edited, committed := false, config.ConfigFile{}
	edit := func(context.Context) error {
		file, err := editGraniteConfig(loaded.ConfigFilePath(), snapshot, edits, true)
		if errors.Is(err, config.ErrConfigConflict) {
			return localEmbeddingsConflictError{cause: err}
		}
		edited, committed = err == nil, file
		return err
	}
	if alreadyActive {
		if err := publish(); err != nil {
			return err
		}
		if err := edit(ctx); err != nil {
			return err
		}
		return clearGraniteMigration(loaded.ConfigFilePath(), committed)
	}
	if !hasActive {
		if err := edit(ctx); err != nil {
			return err
		}
		if err := publish(); err != nil {
			return err
		}
	}
	report(api.LocalEmbeddingsStatus{Phase: "indexing"})
	stderr := &childStderr{w: io.Discard}
	buildCtx := api.WithVectorConfig(withInvocation(ctx, &state), runtimeConfig.Vector)
	buildCtx = api.WithBeforeGeneration(buildCtx, func(ctx context.Context, backend vector.Backend) error {
		return c.refuseCustomBuild(ctx, backend, loaded.Vector, fingerprint)
	})
	published := false
	if hasActive {
		// Searches wait while the saved settings, active index, and running engine
		// move to Granite together. The config write comes first, so a conflict
		// leaves Nomic active and the config untouched.
		buildCtx = api.WithAroundActivation(buildCtx, func(ctx context.Context, activate func() error) error {
			return c.server.SwitchVectorIndex(func() error {
				if err := edit(ctx); err != nil {
					return err
				}
				if err := activate(); err != nil {
					return err
				}
				published = true
				return publish()
			})
		})
	}
	err = c.runner.RunCLICommand(buildCtx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--backstop", "--yes", "--setup-if-needed"}}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStderr {
			_, err := stderr.Write([]byte(event.Data))
			return err
		}
		return nil
	})
	if err != nil {
		err = localEmbeddingsCommandError(ctx, err, string(stderr.tail))
		if edited && !recovery {
			// Restore the settings even when shutdown canceled the build.
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err = errors.Join(err, c.revertGraniteEdit(rollbackCtx, live.Backend, fingerprint, loaded, committed))
		}
		return err
	}
	if now, err := live.Backend.ActiveGeneration(ctx); err != nil || now.Fingerprint != fingerprint {
		return err
	}
	if !edited {
		if err := edit(ctx); err != nil {
			return err
		}
	}
	if hasActive && !published {
		if err := publish(); err != nil {
			return err
		}
	}
	return clearGraniteMigration(loaded.ConfigFilePath(), committed)
}

// restoreInterruptedMigration puts the Nomic settings back when msgvault stopped
// after saving Granite but before activating its index, so the daemon starts
// searching with the model that built the active index. Start migrates again.
func restoreInterruptedMigration(ctx context.Context, s *store.Store, vf *vectorFeatures, state *invocation) (*vectorFeatures, error) {
	if e := state.cfg.Vector.Embeddings; !e.LocalOnly || e.Model != embedlocal.Granite30MModel {
		return vf, nil
	}
	snapshot, err := config.ReadConfigFile(state.cfg.ConfigFilePath())
	if err != nil {
		return vf, err
	}
	pending, err := graniteMigrationPending(snapshot)
	if err != nil || !pending {
		return vf, err
	}
	active, err := vf.Backend.ActiveGeneration(ctx)
	if errors.Is(err, vector.ErrNoActiveGeneration) {
		return vf, nil
	}
	if err != nil {
		return vf, fmt.Errorf("read active index: %w", err)
	}
	edits := []config.TableEdit{
		builtinRecipeEdit(setupOllamaTextModel, setupOllamaTextDim, setupOllamaDocPrefix, setupOllamaQueryPrefix, setupOllamaMaxInput),
		{Path: []string{tomlTableVector, "granite_migration"}, Remove: true},
	}
	candidate, err := config.PreviewConfigTableEdits(snapshot, edits)
	if err != nil {
		return vf, err
	}
	loaded, err := state.cfg.ReloadConfigFile(candidate)
	if err != nil {
		return vf, err
	}
	nomic, err := resolvedVectorConfig(ctx, s, loaded.Vector)
	if err != nil || active.Fingerprint != nomic.GenerationFingerprint() {
		return vf, err
	}
	nomic, err = resolveLocalVectorConfig(ctx, nomic)
	if err != nil {
		return vf, err
	}
	nomic.Multimodal = vf.Cfg.Multimodal
	next := *state
	runtimeConfig := *loaded
	runtimeConfig.Vector = nomic
	next.cfg = &runtimeConfig
	credentials, err := providercredentials.Read(next.cfg.TokensDir())
	if err != nil {
		return vf, fmt.Errorf("load text embedding credentials: %w", err)
	}
	restored, err := vf.configureText(ctx, &next, nomic, credentials)
	if err != nil {
		return vf, err
	}
	if _, err := editGraniteConfig(state.cfg.ConfigFilePath(), snapshot, edits, false); err != nil {
		return vf, err
	}
	return restored, nil
}

// The marker is saved with the settings, so a restart can distinguish an
// interrupted migration from a user choosing Granite independently.
func graniteMigrationDigest(file config.ConfigFile) (string, string, error) {
	var data map[string]any
	if _, err := toml.Decode(string(file.Content), &data); err != nil {
		return "", "", fmt.Errorf("decode settings: %w", err)
	}
	vec, _ := data["vector"].(map[string]any)
	marker, _ := vec["granite_migration"].(map[string]any)
	if marker != nil && marker["version"] != int64(1) {
		return "", "", fmt.Errorf("unsupported Granite migration marker version %v", marker["version"])
	}
	saved, _ := marker["settings"].(string)
	embed, _ := vec["embed"].(map[string]any)
	encoded, err := json.Marshal([]any{vec["embeddings"], vec["preprocess"], embed["scope"]}, json.Deterministic(true))
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), saved, nil
}

func graniteMigrationPending(file config.ConfigFile) (bool, error) {
	digest, saved, err := graniteMigrationDigest(file)
	return saved != "" && saved == digest, err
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
	if expectedMarker == "" || currentMarker != expectedMarker {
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
func (c *localEmbeddingsController) refuseCustomBuild(ctx context.Context, backend vector.Backend, saved vector.Config, granite string) error {
	building, err := backend.BuildingGeneration(ctx)
	if err != nil {
		return fmt.Errorf("lookup building generation: %w", err)
	}
	if building == nil || building.Fingerprint == granite {
		return nil
	}
	nomic, err := resolvedVectorConfig(ctx, c.store, saved)
	if err != nil {
		return err
	}
	if building.Fingerprint == nomic.GenerationFingerprint() {
		return nil
	}
	return fmt.Errorf("finish or retire the custom index build (generation %d) before msgvault moves search to Granite", building.ID)
}

// revertGraniteEdit restores the saved Nomic settings when the build failed
// after the config write without activating Granite, so startup can retry.
// Embedding settings changed since the write stay as the user left them.
func (c *localEmbeddingsController) revertGraniteEdit(ctx context.Context, backend vector.Backend, granite string, saved *config.Config, committed config.ConfigFile) error {
	if active, err := backend.ActiveGeneration(ctx); err == nil {
		if active.Fingerprint == granite {
			return nil
		}
	} else if !errors.Is(err, vector.ErrNoActiveGeneration) {
		return err
	}
	e := saved.Vector.Embeddings
	_, err := editGraniteConfig(saved.ConfigFilePath(), committed, []config.TableEdit{
		builtinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars),
		{Path: []string{tomlTableVector, "granite_migration"}, Remove: true},
	}, false)
	return err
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
	if !reflect.DeepEqual(before.Vector.Embeddings, now.Vector.Embeddings) ||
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
		edits = append(edits, config.TableEdit{Path: []string{tomlTableVector, "granite_migration"}, Values: map[string]any{"version": 1, "settings": digest}})
	}
	return config.EditConfigTables(path, current.ETag, edits)
}
