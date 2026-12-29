package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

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

// A user who revoked built-in consent but still uses Ollama must keep
// searching through Ollama until they explicitly grant consent again.
func builtinPersonConsentRevoked(ctx context.Context, st personProviderStore, cfg vector.Config) (bool, error) {
	if cfg.Embeddings.LocalOnly || !stockBuiltinNomic(cfg.Embeddings) {
		return false, nil
	}
	exact, err := cfg.ExactSemanticPersonEmbeddingProfile()
	if err != nil {
		return false, nil //nolint:nilerr // An invalid policy cannot have an active grant.
	}
	active, err := st.HasActivePersonSemanticEmbeddingConsent(ctx, exact.Fingerprint)
	if err != nil || !active {
		return false, err
	}
	profiles, err := st.ListPersonSemanticEmbeddingProfiles(ctx)
	if err != nil {
		return false, err
	}
	revoked := false
	for _, profile := range profiles {
		if !profile.LocalOnly || profile.RetentionPosture != exact.RetentionPosture || profile.TrainingPosture != exact.TrainingPosture {
			continue
		}
		status, err := st.GetPersonSemanticEmbeddingConsentStatus(ctx, profile.Fingerprint)
		if err != nil || status.Active {
			return false, err
		}
		revoked = revoked || status.LastRevoked != nil
	}
	return revoked, nil
}

func carryStartupPersonConsent(ctx context.Context, st personProviderStore, cfg vector.Config) error {
	revoked, err := builtinPersonConsentRevoked(ctx, st, cfg)
	if err != nil || revoked {
		return err
	}
	return carryLocalPersonConsent(ctx, st, cfg)
}

func carryLocalPersonConsent(ctx context.Context, st personProviderStore, cfg vector.Config) error {
	if !cfg.Embeddings.LocalOnly && !stockBuiltinNomic(cfg.Embeddings) {
		return nil
	}
	exact, err := cfg.ExactSemanticPersonEmbeddingProfile()
	if err != nil {
		return nil //nolint:nilerr // An invalid policy cannot have an active grant.
	}
	cfg.Embeddings.LocalOnly = true // Stock Ollama setups move to the built-in model.
	local, err := cfg.SemanticPersonEmbeddingProfile()
	if err != nil {
		return nil //nolint:nilerr // An invalid local profile cannot receive a grant.
	}
	active, err := st.HasActivePersonSemanticEmbeddingConsent(ctx, exact.Fingerprint)
	if err != nil || !active {
		return err
	}
	return grantPersonSemanticConsent(ctx, st, local)
}

func grantPersonSemanticConsent(ctx context.Context, st personProviderStore, profile vector.SemanticPersonEmbeddingProfile) error {
	if _, err := st.EnsurePersonSemanticEmbeddingProfile(ctx, profile); err != nil {
		return err
	}
	_, _, err := st.GrantPersonSemanticEmbeddingConsent(ctx, profile.Fingerprint, personProviderConsentActor)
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
		recipe = config.ServerRecipeEdit(nemotronRecipe(loaded.Vector.Embeddings, server))
	} else {
		e, err := graniteEmbeddings(loaded.Vector.Embeddings)
		if err != nil {
			return err
		}
		recipe = config.BuiltinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
		recipe.Values["local_only"], recipe.Values["endpoint"] = true, ""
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
		if source != marker["archive_scope_digest"] {
			return errors.New("the Nemotron request belongs to a different archive or scope")
		}
		if recovery && !alreadyActive {
			// A crash between the settings write and activation left startup
			// holding an unpublished target. Restore the serving recipe before
			// retrying, so even a failed retry leaves search and its job live.
			snapshot, err = config.EditGraniteConfig(loaded.ConfigFilePath(), snapshot, []config.TableEdit{config.PreviousServerRecipe(marker)}, false)
			if err != nil {
				return err
			}
			loaded, err = loaded.ReloadConfigFile(snapshot)
			if err != nil {
				return err
			}
			previous := *c.state
			previous.cfg = loaded
			restored := vecCfg
			restored.Embeddings = loaded.Vector.Embeddings
			restored, err = resolveLocalVectorConfig(ctx, restored)
			if err != nil {
				return err
			}
			live, err = live.configureText(ctx, &previous, restored, credentials)
			if err != nil {
				return err
			}
			if err := c.publishText(ctx, live, &previous, nil); err != nil {
				return err
			}
			recovery = false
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
	edited, committed := false, config.ConfigFile{}
	finish := func() error {
		if err := c.publishText(ctx, vf, &state, nil); err != nil {
			return err
		}
		return config.ClearGraniteMigration(loaded.ConfigFilePath(), committed)
	}
	edit := func(context.Context) error {
		file, err := config.EditGraniteConfig(loaded.ConfigFilePath(), snapshot, edits, true)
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
	// Keep reporting the staged generation even when paused after a failure.
	// Search and scheduled work retain the active generation until cutover.
	if server != "" {
		publishEmbeddingStatus(ctx, c.store, c.server, vf)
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
		if edited && !recovery {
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

func graniteMigrationPending(digest string, marker map[string]any) bool {
	return marker["settings"] == digest && marker["state"] != "requested"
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
	installation, err := c.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, SkipGPUPacks: true,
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
	if err := refuseNewerBuilding(building); err != nil {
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
	recipe := config.BuiltinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
	recipe.Values["local_only"], recipe.Values["endpoint"] = e.LocalOnly, e.Endpoint
	_, marker, err := config.GraniteMigrationDigest(committed)
	if err != nil {
		return err
	}
	if marker["target"] == "nemotron" {
		recipe = config.PreviousServerRecipe(marker)
	}
	_, err = config.EditGraniteConfig(saved.ConfigFilePath(), committed, []config.TableEdit{recipe}, false)
	return err
}
