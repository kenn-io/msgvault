package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/pgvector"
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
	edit.Values["local_only"] = e.LocalOnly
	edit.Values["batch_size"] = e.BatchSize
	return edit
}

func checkNemotronCredentials(snapshot providercredentials.Snapshot, current vector.Config, target vector.EmbeddingsConfig, lookup func(string) (string, bool)) error {
	check := func(cfg vector.Config) error {
		key, err := resolveTextEmbeddingCredentialWithLookup(snapshot, cfg, lookup)
		if err != nil {
			return err
		}
		if !cfg.Embeddings.LocalOnly && cfg.Embeddings.APIKeyEnv != "" && strings.TrimSpace(key) == "" {
			return errors.New("configured text embedding credential unavailable")
		}
		return nil
	}
	if current.Enabled {
		if current.Embeddings.LocalOnly && snapshot.Stored(providercredentials.VectorEmbeddingsID) {
			return errors.New("cannot switch a built-in provider with a stored embedding key")
		}
		if err := check(current); err != nil {
			return fmt.Errorf("current provider: %w", err)
		}
	}
	if current.Embeddings.APIKeyEnv != "" && (current.Embeddings.LocalOnly || !sameProviderOrigin(current.Embeddings.Endpoint, target.Endpoint)) {
		return errors.New("cannot reuse api_key_env for a different embedding server origin")
	}
	if err := check(vector.Config{Embeddings: target}); err != nil {
		return fmt.Errorf("target server: %w", err)
	}
	return nil
}

func prepareNemotron(ctx context.Context, deps setupProvidersDeps, before config.ConfigFile, loaded *config.Config, plan *setupProvidersPlan, keys toml.MetaData) error {
	digest, marker, err := graniteMigrationDigest(before)
	if err != nil {
		return err
	}
	if marker != nil && (!loaded.Vector.Enabled || marker["settings"] != digest) {
		return errors.New("embedding settings changed since setup; restart the daemon before switching")
	}
	if marker != nil && marker["state"] != "requested" {
		if marker["state"] == "building" && marker["server"] == plan.server {
			// Resume the committed request without replacing the rollback settings.
			plan.Lanes[0].Reason = "restart the daemon to finish activating " + plan.server
			return nil
		}
		return errors.New("finish the pending embedding migration before switching to Nemotron")
	}
	snapshot, err := providercredentials.Read(loaded.TokensDir())
	if err != nil {
		return fmt.Errorf("read provider credentials: %w", err)
	}
	old := loaded.Vector.Embeddings
	target := nemotronRecipe(old, plan.server)
	if err := checkNemotronCredentials(snapshot, loaded.Vector, target, deps.lookupEnv); err != nil {
		return err
	}
	candidate := loaded.Vector
	candidate.Enabled, candidate.Embeddings = true, target
	estimate, err := nemotronEstimate(ctx, loaded, candidate)
	if err != nil {
		return fmt.Errorf("plan Nemotron backfill: %w", err)
	}
	lane := &plan.Lanes[0]
	matchingIndex := estimate.active != nil && estimate.active.Fingerprint == estimate.fingerprint
	if marker == nil && matchingIndex && loaded.Vector.Enabled && old == target {
		lane.Action, lane.Gate, lane.Reason = planActionKeep, "", "Nemotron message search is already active"
		plan.migrateText = false
		return nil
	}
	if !loaded.Vector.TextProviderConfigured() && estimate.active != nil && !matchingIndex {
		return errors.New("persist the active shared provider in [vector.embeddings] and enable [vector] before switching to Nemotron")
	}
	if estimate.source == "" && marker != nil {
		return errors.New("the archive for the pending Nemotron migration is missing")
	}
	if _, err := loaded.Vector.SemanticPersonEmbeddingProfile(); loaded.Vector.Enabled && err == nil {
		// A disabled people lane can retain consent. Start checks it too.
		current := *loaded
		current.Vector.People.Enabled = true
		var consent *setupConsentState
		if deps.consentState != nil {
			consent = deps.consentState(ctx, &current)
		}
		if consent == nil {
			if estimate.source != "" {
				return errors.New("cannot verify people search consent")
			}
		} else if consent.personSemanticErr != nil {
			return errors.New("cannot verify people search consent")
		} else if consent.PersonSemantic {
			return errNemotronPeopleConsent
		}
	}
	lane.Reason += estimate.description
	if !loaded.Vector.Enabled || estimate.source == "" {
		// No serving provider. Use the ordinary server setup and build.
		plan.migrateText = false
		lane.edits = []config.TableEdit{serverRecipeEdit(target), {Path: []string{tomlTableVector}, Values: map[string]any{"enabled": true}}}
		lane.edits = append(lane.edits, setupScheduleEdits(keys, "embed")...)
		return nil
	}
	values := map[string]any{"version": 2, "settings": digest, "target": "nemotron", "server": target.Endpoint, "state": "requested",
		"archive_scope_digest": estimate.source}
	for key, value := range serverRecipeEdit(old).Values {
		values["previous_"+key] = value
	}
	lane.edits = []config.TableEdit{{Path: []string{tomlTableVector, "granite_migration"}, Values: values}}
	return nil
}

var errNemotronPeopleConsent = errors.New("active people search consent binds the current provider; run msgvault person provider revoke --semantic-embeddings before switching to Nemotron")

// Bind approval to the archive, storage locations, and effective target
// (including resolved source IDs) across daemon restarts.
func nemotronSource(ctx context.Context, st *store.Store, cfg *config.Config, target vector.Config) (string, error) {
	uid, err := st.ArchiveUIDContext(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{uid, cfg.DatabaseDSN(), cfg.Data.DataDir, sqliteVectorPath(cfg), target.GenerationFingerprint()}, "\x00")))), nil
}

const nemotronBackfillNotice = "New mail (all mail, if the old index isn't serving searches) is keyword-only until activation, including while a failed build awaits retry."

type nemotronBackfill struct {
	description, source, fingerprint string
	active                           *vector.Generation
}

// Estimate using scoped metadata only. A missing database is normal on first
// use, but an unreadable archive or an unresolved account must stop setup.
func nemotronEstimate(ctx context.Context, cfg *config.Config, v vector.Config) (nemotronBackfill, error) {
	var plan nemotronBackfill
	target := v.Embeddings
	kib := int64(target.Dimension * 4 / 1024)
	maxChunks := embed.EmbeddingChunkPolicy(target.MaxInputChars).MaxSpans
	plan.description = fmt.Sprintf(". Backfill uses %d KiB per chunk (Granite 1.5 KiB), up to %d chunks per message", kib, maxChunks)
	archive, err := cfg.DatabasePath()
	if err != nil {
		return plan, err
	}
	if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) && len(v.Embed.Scope.Accounts) == 0 {
		return plan, nil
	}
	st, err := store.OpenReadOnlyContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return plan, err
	}
	defer func() { _ = st.Close() }()
	v, err = resolvedVectorConfig(ctx, st, v)
	if err != nil {
		return plan, err
	}
	plan.fingerprint = v.GenerationFingerprint()
	plan.source, err = nemotronSource(ctx, st, cfg, v)
	if err != nil {
		return plan, err
	}
	scope := v.Embed.Scope.BuildScope()
	messages, err := st.MissingCountScoped(ctx, 0, scope.MessageTypes, scope.SourceIDs)
	if err != nil {
		return plan, err
	}
	plan.description += fmt.Sprintf(". %d messages in scope. Raw vector estimate: %d KiB at one chunk each, up to %d KiB at the hard cap", messages, messages*kib, messages*int64(maxChunks)*kib)
	backend, err := openSQLiteEmbeddingIndex(ctx, cfg, st, true)
	if errors.Is(err, os.ErrNotExist) {
		return plan, nil
	}
	if err != nil {
		return plan, err
	}
	defer func() { _ = backend.Close() }()
	active, err := setupActiveGeneration(ctx, backend, plan.fingerprint)
	plan.active = active
	if err != nil || active == nil {
		return plan, err
	}
	chunks, err := backend.ChunkCount(ctx, active.ID)
	if err != nil {
		return plan, err
	}
	plan.description += fmt.Sprintf(". If the old index serves searches now, it keeps serving them. %s Its current %d chunks would use %d KiB at the new width. The new chunk count can differ", nemotronBackfillNotice, chunks, chunks*kib)
	if active.MessageCount > 0 {
		plan.description += fmt.Sprintf(" (current average %.2f chunks per indexed message)", float64(chunks)/float64(active.MessageCount))
	}
	return plan, nil
}
