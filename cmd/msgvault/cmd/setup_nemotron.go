package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		return fmt.Errorf("the Nemotron preset requires %d dimensions, exceeding PostgreSQL HNSW's %d-dimension limit", info.Dimensions, pgvector.MaxHNSWDimensions)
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
	if e.LocalOnly {
		return nil
	}
	key, _, err := snapshot.Resolve(providercredentials.VectorEmbeddingsID, e.Endpoint, e.APIKeyEnv, lookup)
	if err != nil {
		return err
	}
	// Kit servers (including shared ones) may run anonymously.
	if (e.APIKeyEnv != "" || e.EffectiveAPIFormat() != vector.APIFormatKit && embeddingProviderName(e.Endpoint) != "local") && strings.TrimSpace(key) == "" {
		return errors.New("text embedding credential unavailable for " + embeddingServerLabel(e.Endpoint))
	}
	return nil
}

func checkNemotronCredentials(snapshot providercredentials.Snapshot, current vector.Config, target vector.EmbeddingsConfig, lookup func(string) (string, bool)) error {
	if current.Enabled {
		if err := checkMigrationCredential(snapshot, current.Embeddings, lookup); err != nil {
			return fmt.Errorf("current provider: %w (a different authenticated origin needs a free vector.embeddings slot; switch to built-in Granite first)", err)
		}
	}
	if err := checkMigrationCredential(snapshot, target, lookup); err != nil {
		// Only a key verified against the serving origin above can stay in
		// the slot while the loopback candidate runs without credentials.
		if errors.Is(err, providercredentials.ErrOriginMismatch) && current.Enabled &&
			!current.Embeddings.LocalOnly && keylessNemotronLoopback(target) {
			return nil
		}
		return fmt.Errorf("target server: %w", err)
	}
	return nil
}

func prepareNemotron(ctx context.Context, deps setupProvidersDeps, before config.ConfigFile, loaded *config.Config, plan *setupProvidersPlan, snapshot providercredentials.Snapshot) error {
	digest, marker, err := graniteMigrationDigest(before)
	if err != nil {
		return err
	}
	if marker != nil && (marker["state"] != "requested" || marker["settings"] != digest) {
		if marker["settings"] == digest && marker["state"] == "building" && marker["server"] == plan.server {
			// Resume the committed request without replacing the approved revision.
			plan.Lanes[0].Reason = "restart the daemon to finish activating " + plan.server
			return nil
		}
		return errors.New("finish the pending embedding migration before switching to Nemotron")
	}
	old := loaded.Vector.Embeddings
	target := nemotronRecipe(old, plan.server)
	if err := checkNemotronCredentials(snapshot, loaded.Vector, target, deps.lookupEnv); err != nil {
		return err
	}
	candidate := loaded.Vector
	candidate.Enabled, candidate.Embeddings = true, target
	estimate, active, err := nemotronEstimate(ctx, loaded, &candidate)
	if err != nil {
		return fmt.Errorf("plan Nemotron backfill: %w", err)
	}
	lane := &plan.Lanes[0]
	if marker != nil && marker["server"] == plan.server && marker["retire_revision"] != plan.retireRevision {
		// A retry cannot approve deletion of a replacement key.
		plan.retireRevision = 0
	}
	if marker == nil && loaded.Vector.Enabled && old == target && active != nil && active.Fingerprint == candidate.GenerationFingerprint() {
		lane.Action, lane.Gate, lane.Reason = planActionKeep, "", "Nemotron message search is already active"
		plan.migrateText = false
		return nil
	}
	if _, err := loaded.Vector.SemanticPersonEmbeddingProfile(); err == nil {
		// A disabled lane can retain consent. Check that profile without
		// changing ordinary setup reports or granting consent to the target.
		current := *loaded
		current.Vector.Enabled, current.Vector.People.Enabled = true, true
		var consent *setupConsentState
		if deps.consentState != nil {
			consent = deps.consentState(ctx, &current)
		}
		if consent == nil || consent.personSemanticErr != nil {
			return errors.New("cannot verify people search consent")
		}
		if consent.PersonSemantic {
			return errNemotronPeopleConsent
		}
	}
	if plan.retireRevision != 0 {
		lane.Reason += ". The daemon removes the previous provider's stored key after activation if unchanged"
	}
	lane.Reason += estimate
	values := map[string]any{"version": 2, "settings": digest, "target": "nemotron", "server": target.Endpoint, "state": "requested",
		"previous_enabled": loaded.Vector.Enabled, "inherited": active != nil && !loaded.Vector.TextProviderConfigured(), "retire_revision": plan.retireRevision}
	for key, value := range serverRecipeEdit(old).Values {
		values["previous_"+key] = value
	}
	lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, "granite_migration"}, Values: values}}
	return nil
}

var errNemotronPeopleConsent = errors.New("active people search consent binds the current provider; run msgvault person provider revoke --semantic-embeddings before switching to Nemotron")

// Estimate using scoped metadata only. A missing database is normal on first
// use, but an unreadable archive or an unresolved account must stop setup.
func nemotronEstimate(ctx context.Context, cfg *config.Config, candidate *vector.Config) (string, *vector.Generation, error) {
	target := candidate.Embeddings
	kib := int64(target.Dimension * 4 / 1024)
	maxChunks := embed.EmbeddingChunkPolicy(target.MaxInputChars).MaxSpans
	estimate := fmt.Sprintf(". Backfill uses %d KiB per chunk (Granite 1.5 KiB), up to %d chunks per message", kib, maxChunks)
	v := *candidate
	archive, err := cfg.DatabasePath()
	if err != nil {
		return "", nil, err
	}
	if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) && len(v.Embed.Scope.Accounts) == 0 {
		return estimate, nil, nil
	}
	st, err := store.OpenReadOnlyContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = st.Close() }()
	v, err = resolvedVectorConfig(ctx, st, v)
	if err != nil {
		return "", nil, err
	}
	*candidate = v
	scope := v.Embed.Scope.BuildScope()
	messages, err := st.MissingCountScoped(ctx, 0, scope.MessageTypes, scope.SourceIDs)
	if err != nil {
		return "", nil, err
	}
	estimate += fmt.Sprintf(". %d messages in scope. Allow %d KiB at one chunk each, %d KiB at the hard cap", messages, messages*kib, messages*int64(maxChunks)*kib)
	path := v.DBPath
	if path == "" {
		path = filepath.Join(cfg.Data.DataDir, "vectors.db")
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: path, MetadataReadOnly: true, PolicyStore: st, MainDB: st.DB()})
	if errors.Is(err, os.ErrNotExist) {
		return estimate, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = backend.Close() }()
	active, err := setupActiveGeneration(ctx, backend, v.GenerationFingerprint())
	if err != nil || active == nil {
		return estimate, nil, err
	}
	chunks, err := backend.ChunkCount(ctx, active.ID)
	if err != nil {
		return "", nil, err
	}
	estimate += fmt.Sprintf(". The old index keeps serving during backfill. Its current %d chunks would use %d KiB at the new width. The new chunk count can differ", chunks, int64(chunks)*kib)
	return estimate, active, nil
}
