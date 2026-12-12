package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/vector"
)

func (c *localEmbeddingsController) migrateBuiltinNomic(ctx context.Context, report func(api.LocalEmbeddingsStatus), snapshot config.ConfigFile, loaded *config.Config) error {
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
	edits := []config.TableEdit{{Path: []string{"vector", "embeddings"}, Values: map[string]any{
		"model": info.Name, "dimension": info.Dimensions, "document_prefix": info.DocumentPrefix,
		"query_prefix": info.QueryPrefix, "max_input_chars": info.MaxTokens - 2,
	}}}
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
	active, err := live.Backend.ActiveGeneration(ctx)
	if err != nil && !errors.Is(err, vector.ErrNoActiveGeneration) {
		return fmt.Errorf("read active index: %w", err)
	}
	hasActive := err == nil
	alreadyActive := hasActive && active.Fingerprint == fingerprint
	dir, err := localEmbeddingsDir()
	if err != nil {
		return err
	}
	var endpoint string
	if alreadyActive {
		endpoint, err = localEmbeddingEndpoint(ctx, embedlocal.Options{DataDir: dir, Model: info.Name, SkipOllama: true})
	} else {
		var installation embedlocal.Installation
		installation, err = c.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: info.Name,
			Confirm: func(context.Context, int64) (bool, error) { return true, nil },
			Progress: func(done, total int64) {
				if done > 0 {
					report(api.LocalEmbeddingsStatus{Phase: "downloading", DoneBytes: done, TotalBytes: total})
				}
			},
		})
		if err == nil {
			endpoint, err = localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: installation.DataDir, Executable: installation.Executable, Model: info.Name, SkipOllama: true})
		}
	}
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
	activate := func() error {
		publish := func() error {
			c.handle.mu.Lock()
			c.handle.vf = vf
			c.handle.mu.Unlock()
			return publishTextVectorFeatures(ctx, c.store, c.server, c.scheduler, vf, &state)
		}
		if hasActive {
			if err := publish(); err != nil {
				return err
			}
		}
		if _, err := config.EditConfigTables(loaded.ConfigFilePath(), snapshot.ETag, edits); err != nil {
			if errors.Is(err, config.ErrConfigConflict) {
				return localEmbeddingsConflictError{cause: err}
			}
			return err
		}
		if !hasActive {
			return publish()
		}
		return nil
	}
	if !hasActive || alreadyActive {
		if err := activate(); err != nil {
			return err
		}
	}
	if alreadyActive {
		return nil
	}
	report(api.LocalEmbeddingsStatus{Phase: "indexing"})
	stderr := &childStderr{w: io.Discard}
	buildCtx := api.WithVectorConfig(withInvocation(ctx, &state), runtimeConfig.Vector)
	err = c.runner.RunCLICommand(buildCtx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--backstop", "--yes", "--setup-if-needed"}}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStderr {
			_, err := stderr.Write([]byte(event.Data))
			return err
		}
		return nil
	})
	if err != nil {
		return localEmbeddingsCommandError(ctx, err, string(stderr.tail))
	}
	if hasActive {
		return activate()
	}
	return nil
}
