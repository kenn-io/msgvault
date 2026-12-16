package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/pgvector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func checkNemotronBackend(cfg *config.Config) error {
	backend, unavailable := setupVectorBackend(cfg)
	info, _ := embedlocal.TextInfoFor(embedlocal.Nemotron35Embed8BModel)
	if backend == "pgvector" && info.Dimensions > pgvector.MaxHNSWDimensions {
		return fmt.Errorf("Nemotron requires %d dimensions, exceeding PostgreSQL HNSW's %d-dimension limit", info.Dimensions, pgvector.MaxHNSWDimensions)
	}
	if unavailable != "" {
		return errors.New(unavailable)
	}
	return nil
}

func nemotronRecipe(e vector.EmbeddingsConfig, server string) vector.EmbeddingsConfig {
	info, _ := embedlocal.TextInfoFor(embedlocal.Nemotron35Embed8BModel)
	if !sameProviderOrigin(e.Endpoint, server) {
		e.APIKeyEnv = ""
	}
	e.Endpoint, e.APIFormat, e.LocalOnly = kitServerBase(server), vector.APIFormatKit, false
	e.Model, e.Dimension = info.Name, info.Dimensions
	e.DocumentPrefix, e.QueryPrefix = info.DocumentPrefix, info.QueryPrefix
	e.MaxInputChars, e.BatchSize = 2048, 8
	return e
}

// Use the same set of keys for publication and the rollback snapshot.
func serverRecipeEdit(e vector.EmbeddingsConfig) config.TableEdit {
	edit := builtinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
	edit.Values["endpoint"], edit.Values["api_format"] = e.Endpoint, string(e.APIFormat)
	edit.Values["api_key_env"], edit.Values["local_only"] = e.APIKeyEnv, e.LocalOnly
	edit.Values["batch_size"] = e.BatchSize
	return edit
}

func checkMigrationCredential(snapshot providercredentials.Snapshot, e vector.EmbeddingsConfig, lookup func(string) (string, bool)) error {
	key, err := resolveTextEmbeddingCredentialWithLookup(snapshot, vector.Config{Embeddings: e}, lookup)
	if err != nil {
		return err
	}
	if !e.LocalOnly && (e.APIKeyEnv != "" || embeddingProviderName(e.Endpoint) != "local") && strings.TrimSpace(key) == "" {
		return errors.New("text embedding credential unavailable for " + embeddingServerLabel(e.Endpoint))
	}
	return nil
}

// A loopback target may run anonymously while the previous provider still
// needs its key. Only that origin's record may be retired after activation.
func nemotronCredential(snapshot providercredentials.Snapshot, previous string, target vector.EmbeddingsConfig, lookup func(string) (string, bool)) (string, error) {
	if err := checkMigrationCredential(snapshot, target, lookup); err != nil {
		return "", err
	}
	for _, entry := range snapshot.Metadata() {
		if entry.ID != providercredentials.VectorEmbeddingsID || sameProviderOrigin(entry.Origin, target.Endpoint) {
			continue
		}
		if !sameProviderOrigin(entry.Origin, previous) {
			return "", providercredentials.ErrOriginMismatch
		}
		return snapshot.Revision(entry.ID)
	}
	return "", nil
}

func prepareNemotron(ctx context.Context, deps setupProvidersDeps, before config.ConfigFile, loaded *config.Config, plan *setupProvidersPlan, snapshot providercredentials.Snapshot) error {
	old := loaded.Vector.Embeddings
	target := nemotronRecipe(old, plan.server)
	if plan.migrateText {
		if err := checkMigrationCredential(snapshot, old, deps.lookupEnv); err != nil {
			return fmt.Errorf("current provider: %w", err)
		}
		if _, err := loaded.Vector.SemanticPersonEmbeddingProfile(); err == nil {
			var consent *setupConsentState
			if deps.consentState != nil {
				consent = deps.consentState(ctx, loaded)
			}
			if consent == nil || consent.personSemanticErr != nil {
				return errors.New("cannot verify people search consent")
			}
			if consent.PersonSemantic {
				return errNemotronPeopleConsent
			}
		}
	}
	if _, err := nemotronCredential(snapshot, old.Endpoint, target, deps.lookupEnv); err != nil {
		return fmt.Errorf("Nemotron server: %w", err)
	}
	lane := &plan.Lanes[0]
	lane.Reason += nemotronEstimate(ctx, loaded, target)
	if !plan.migrateText {
		return nil
	}
	digest, marker, err := graniteMigrationDigest(before)
	if err != nil {
		return err
	}
	if marker != nil && (marker["state"] != "requested" || marker["settings"] != digest) {
		return errors.New("finish the pending embedding migration before switching to Nemotron")
	}
	values := map[string]any{"version": 1, "settings": digest, "target": "nemotron", "server": target.Endpoint, "state": "requested"}
	for key, value := range serverRecipeEdit(old).Values {
		values["previous_"+key] = value
	}
	lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, "granite_migration"}, Values: values}}
	return nil
}

var errNemotronPeopleConsent = errors.New("active people search consent binds the current provider; run msgvault person provider revoke --semantic-embeddings before switching to Nemotron")

// Estimate raw vector bytes from metadata alone. A new archive may have
// neither a messages database nor an active index yet.
func nemotronEstimate(ctx context.Context, cfg *config.Config, target vector.EmbeddingsConfig) string {
	kib := int64(target.Dimension * 4 / 1024)
	maxChunks := embed.EmbeddingChunkPolicy(target.MaxInputChars).MaxSpans
	estimate := fmt.Sprintf(". Backfill uses %d KiB per chunk (Granite 1.5 KiB), up to %d chunks per message", kib, maxChunks)
	st, err := store.OpenReadOnlyContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return estimate
	}
	defer func() { _ = st.Close() }()
	v := cfg.Vector
	v.Enabled = true
	v, err = resolvedVectorConfig(ctx, st, v)
	if err != nil {
		return estimate
	}
	scope := v.Embed.Scope.BuildScope()
	messages, _, _, _, err := st.CoverageCountsScoped(ctx, 0, scope.MessageTypes, scope.SourceIDs)
	if err != nil {
		return estimate
	}
	estimate += fmt.Sprintf(". Up to %d messages, %d KiB of new vectors", messages, messages*int64(maxChunks)*kib)
	if !cfg.Vector.Enabled {
		return estimate
	}
	backend, closeBackend, err := openEmbeddingsBackendWithMode(withInvocation(ctx, &invocation{cfg: cfg}), true)
	if err != nil {
		return estimate
	}
	defer closeBackend()
	active, err := backend.ActiveGeneration(ctx)
	if err != nil {
		return estimate
	}
	sqlite, ok := backend.(*sqlitevec.Backend)
	if !ok {
		return estimate
	}
	chunks, err := sqlite.ChunkCount(ctx, active.ID)
	if err == nil {
		estimate += fmt.Sprintf(". At the current %d chunks, %d KiB", chunks, int64(chunks)*kib)
	}
	return estimate
}
