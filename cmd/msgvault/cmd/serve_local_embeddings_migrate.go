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

func (c *localEmbeddingsController) granitePeopleConsentAllowsMigration(ctx context.Context, cfg vector.Config) (bool, error) {
	if !cfg.People.Enabled {
		return true, nil
	}
	// An invalid policy cannot have matching consent.
	profile, err := cfg.SemanticPersonEmbeddingProfile()
	if err != nil {
		return true, nil //nolint:nilerr // Invalid policy has no consent to preserve.
	}
	active, err := c.store.HasActivePersonSemanticEmbeddingConsent(ctx, profile.Fingerprint)
	if err != nil {
		return false, fmt.Errorf("check people search consent: %w", err)
	}
	if !active {
		return true, nil
	}
	cfg.Embeddings, err = graniteEmbeddings(cfg.Embeddings)
	if err != nil {
		return false, err
	}
	graniteProfile, err := cfg.SemanticPersonEmbeddingProfile()
	if err != nil {
		return false, err
	}
	consented, err := c.store.HasActivePersonSemanticEmbeddingConsent(ctx, graniteProfile.Fingerprint)
	if err != nil {
		return false, fmt.Errorf("check Granite people search consent: %w", err)
	}
	return consented, nil
}

func (c *localEmbeddingsController) migrateBuiltinNomic(ctx context.Context, report func(api.LocalEmbeddingsStatus), snapshot config.ConfigFile, loaded *config.Config, recovery bool) error {
	c.handle.mu.Lock()
	live := c.handle.vf
	c.handle.mu.Unlock()
	if live == nil {
		return nil
	}
	e, err := graniteEmbeddings(loaded.Vector.Embeddings)
	if err != nil {
		return err
	}
	edits := []config.TableEdit{builtinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)}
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
	alreadyActive := err == nil && active.Fingerprint == fingerprint
	endpoint, err := c.graniteEndpoint(ctx, report, e.Model, alreadyActive)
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
	edit := func(ctx context.Context) error {
		if !recovery {
			file, err := config.ReadConfigFile(loaded.ConfigFilePath())
			if err != nil {
				return err
			}
			current, err := loaded.ReloadConfigFile(file)
			if err != nil {
				return err
			}
			allowed, err := c.granitePeopleConsentAllowsMigration(ctx, current.Vector)
			if err != nil {
				return err
			}
			if !allowed {
				return errors.New("people search consent for Granite is no longer active")
			}
		}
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
	report(api.LocalEmbeddingsStatus{Phase: "indexing"})
	stderr := &childStderr{w: io.Discard}
	buildCtx := api.WithVectorConfig(withInvocation(ctx, &state), runtimeConfig.Vector)
	buildCtx = api.WithBeforeGeneration(buildCtx, func(ctx context.Context, backend vector.Backend) error {
		return c.refuseCustomBuild(ctx, backend, loaded.Vector, fingerprint)
	})
	// The config write is the commit point: it runs just before the build
	// activates Granite, so a conflict leaves the config untouched.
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
		if edited && !recovery {
			// Restore the settings even when shutdown canceled the build.
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			err = errors.Join(err, c.revertGraniteEdit(rollbackCtx, live.Backend, fingerprint, loaded, committed))
		}
		return err
	}
	// The edit runs only just before activation, which then succeeded.
	if !edited {
		return nil
	}
	if err := publish(); err != nil {
		return err
	}
	return clearGraniteMigration(loaded.ConfigFilePath(), committed)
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
