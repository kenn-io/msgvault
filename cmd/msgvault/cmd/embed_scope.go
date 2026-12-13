package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// resolveEmbedScopeSourceIDs folds the account dimension of the embedding
// build scope into cfg.Vector.Embed.Scope.SourceIDs, so that every consumer
// of the resolved config — generation fingerprints, coverage counts, the
// embed worker's scan, and the vector backends' activation gates — sees the
// same account restriction.
//
// The --account/--collection flags, when present, REPLACE the configured
// [vector.embed.scope] accounts for the run (explicit operator intent);
// configured message_types always apply, since there is no CLI override for
// them. Unknown identifiers are a hard error: a silently skipped account
// would quietly widen the embedded corpus beyond what the operator asked
// for.
func resolveEmbedScopeSourceIDs(ctx context.Context, s *store.Store, state *invocation) error {
	return resolveEmbedScopeSourceIDsFor(ctx, s, state, embedAccounts, embedCollections)
}

func resolveEmbedScopeSourceIDsFor(ctx context.Context, s *store.Store, state *invocation, accounts, collections []string) error {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	var ids []int64
	switch {
	case len(accounts) > 0 || len(collections) > 0:
		resolved, err := resolveEmbedScopeFlags(ctx, s, accounts, collections)
		if err != nil {
			return err
		}
		ids = resolved
	case len(cfg.Vector.Embed.Scope.Accounts) > 0:
		resolved, err := resolveEmbedAccountList(ctx, s, cfg.Vector.Embed.Scope.Accounts, true)
		if err != nil {
			return fmt.Errorf("[vector.embed.scope] accounts: %w", err)
		}
		ids = resolved
	default:
		return nil
	}
	// Normalize through NewBuildScope so overlapping accounts/collections
	// dedupe and the stored scope matches what the fingerprint derives.
	cfg.Vector.Embed.Scope.SourceIDs = vector.NewBuildScope(nil, ids).SourceIDs
	return nil
}

// resolveEmbedScopeFlags resolves the --account and --collection flag values
// to their union of source IDs.
func resolveEmbedScopeFlags(ctx context.Context, s *store.Store, accounts, collections []string) ([]int64, error) {
	var ids []int64
	if len(accounts) > 0 {
		accountIDs, err := resolveEmbedAccountList(ctx, s, accounts, false)
		if err != nil {
			return nil, fmt.Errorf("--account: %w", err)
		}
		ids = append(ids, accountIDs...)
	}
	for _, name := range collections {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("--collection: collection name is required")
		}
		scope, err := ResolveCollectionFlag(s, name)
		if err != nil {
			return nil, fmt.Errorf("--collection: %w", err)
		}
		collectionIDs := scope.SourceIDs()
		if len(collectionIDs) == 0 {
			return nil, fmt.Errorf("--collection %q has no accounts; refusing to widen the embedding scope", name)
		}
		ids = append(ids, collectionIDs...)
	}
	if len(ids) == 0 {
		return nil, errors.New("explicit embedding scope matched no accounts; refusing to widen the embedding scope")
	}
	return ids, nil
}

// resolveEmbedAccountList resolves embedding account selectors. Unlike
// collection-management inputs, durable embedding configuration must never
// accept numeric source IDs: SQLite may reuse an ID after an account is
// removed.
//
// requireIdentifier restricts matches to the account's CANONICAL identifier
// (rejecting display-name matches) and must be set for durable
// configuration: the drift detection that guards the privacy boundary
// compares resolved source IDs, and a display name is not a stable
// identity — a removed source's recycled ID plus a same-named replacement
// account would re-resolve identically and silently send the replacement
// account's text to the embedding endpoint. One-run --account flags may
// stay permissive (the operator is present and the resolution is not
// re-evaluated over time).
func resolveEmbedAccountList(ctx context.Context, s *store.Store, accounts []string, requireIdentifier bool) ([]int64, error) {
	var ids []int64
	for _, input := range accounts {
		input = strings.TrimSpace(input)
		if input == "" {
			return nil, opserr.Invalid(errors.New("account identifier is required"))
		}
		scope, err := collectionops.ResolveAccountContext(ctx, s, input)
		if err != nil {
			return nil, err
		}
		// A nil Source means the calendar-only path matched, which looks up
		// by account email (an identifier), so only a resolved primary
		// source can carry a display-name match.
		if requireIdentifier && scope.Source != nil && !store.EqualIdentifier(scope.Source.Identifier, input) {
			return nil, opserr.Invalid(fmt.Errorf(
				"account %q matches by display name; durable embedding scope requires the account identifier %q",
				input, scope.Source.Identifier))
		}
		accountIDs := scope.SourceIDs()
		if len(accountIDs) == 0 {
			return nil, opserr.Invalid(fmt.Errorf("account %q matched no sources", input))
		}
		ids = append(ids, accountIDs...)
	}
	if len(ids) == 0 {
		return nil, opserr.Invalid(errors.New("no account identifiers configured"))
	}
	return ids, nil
}

// configuredEmbedBuildScope resolves the durable account configuration anew.
// It is used by each daemon job run (and the search preflight's drift check)
// to detect source-ID reuse before the cached worker can send any message
// content to the embedding endpoint. A DETERMINISTIC resolution failure — a
// configured account removed, ambiguous, or malformed — is wrapped with
// vector.ErrScopeUnresolvable so callers latch vector search stale instead
// of retrying forever against cached source IDs; transient failures (a busy
// database) pass through unwrapped for retry.
func configuredEmbedBuildScope(ctx context.Context, s *store.Store, state *invocation) (vector.BuildScope, error) {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return vector.BuildScope{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	messageTypes := cfg.Vector.Embed.Scope.MessageTypes
	if len(cfg.Vector.Embed.Scope.Accounts) == 0 {
		return vector.NewBuildScope(messageTypes, nil), nil
	}
	ids, err := resolveEmbedAccountList(ctx, s, cfg.Vector.Embed.Scope.Accounts, true)
	if err != nil {
		if kind := opserr.KindOf(err); kind == opserr.KindInvalid || kind == opserr.KindNotFound {
			return vector.BuildScope{}, fmt.Errorf("%w: [vector.embed.scope] accounts: %w", vector.ErrScopeUnresolvable, err)
		}
		return vector.BuildScope{}, fmt.Errorf("[vector.embed.scope] accounts: %w", err)
	}
	return vector.NewBuildScope(messageTypes, ids), nil
}

// ensureEmbedScopeResolved resolves the configured embed-scope accounts for
// embeddings management commands (list/activate) that compute coverage or
// compare generation fingerprints against short-lived stores of their own.
// A no-op when no accounts are configured.
//
// It mutates the invocation's config, so daemon code paths (HTTP handlers,
// the background vector init) must use resolvedVectorConfig instead.
func ensureEmbedScopeResolved(ctx context.Context, state *invocation) error {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if len(cfg.Vector.Embed.Scope.Accounts) == 0 {
		return nil
	}
	s, err := store.OpenReadOnlyContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return fmt.Errorf("open main db for embed scope resolution: %w", err)
	}
	defer func() { _ = s.Close() }()
	return resolveEmbedScopeSourceIDs(ctx, s, state)
}

// resolvedVectorConfig returns a copy of the vector config with the
// configured text and multimodal accounts resolved into Scope.SourceIDs,
// leaving the supplied config untouched. Setup and the daemon must use the
// same resolution when comparing generation fingerprints.
func resolvedVectorConfig(ctx context.Context, s *store.Store, vecCfg vector.Config) (vector.Config, error) {
	// Each scope resolves only for its enabled lane: a stale account in a
	// disabled lane's scope must not block the enabled lane from starting.
	if vecCfg.Enabled && len(vecCfg.Embed.Scope.Accounts) > 0 {
		ids, err := resolveEmbedAccountList(ctx, s, vecCfg.Embed.Scope.Accounts, true)
		if err != nil {
			return vector.Config{}, fmt.Errorf("[vector.embed.scope] accounts: %w", err)
		}
		vecCfg.Embed.Scope.SourceIDs = vector.NewBuildScope(nil, ids).SourceIDs
	}
	if vecCfg.Multimodal.Enabled && len(vecCfg.Multimodal.Scope.Accounts) > 0 {
		ids, err := resolveEmbedAccountList(ctx, s, vecCfg.Multimodal.Scope.Accounts, true)
		if err != nil {
			return vector.Config{}, fmt.Errorf("[vector.multimodal.scope] accounts: %w", err)
		}
		vecCfg.Multimodal.Scope.SourceIDs = vector.NewBuildScope(nil, ids).SourceIDs
	}
	return vecCfg, nil
}

// openResolvedVectorConfig is resolvedVectorConfig for callers without an
// open store, such as the daemon's CLI-plan HTTP handlers.
func openResolvedVectorConfig(ctx context.Context, state *invocation) (vector.Config, error) {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return vector.Config{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if len(cfg.Vector.Embed.Scope.Accounts) == 0 && len(cfg.Vector.Multimodal.Scope.Accounts) == 0 {
		return cfg.Vector, nil
	}
	s, err := store.OpenContext(ctx, cfg.DatabaseDSN())
	if err != nil {
		return vector.Config{}, fmt.Errorf("open main db for embed scope resolution: %w", err)
	}
	defer func() { _ = s.Close() }()
	return resolvedVectorConfig(ctx, s, cfg.Vector)
}

var localEmbeddingsDir = embedlocal.DefaultDir

var localEmbeddingEndpoint = embedlocal.Endpoint

var errLocalEmbeddingDownloadRequired = errors.New("local embedding download required")

// resolveLocalVectorConfig resolves transport without changing message identity.
// Only setup can approve downloads; runtime reuses an installed server.
func resolveLocalVectorConfig(ctx context.Context, cfg vector.Config) (vector.Config, error) {
	if !cfg.Enabled || !cfg.Embeddings.LocalOnly {
		return cfg, nil
	}
	model := cfg.Embeddings.Model
	dir, err := localEmbeddingsDirFor(ctx, model)
	if err != nil {
		return vector.Config{}, fmt.Errorf("local embedding directory: %w", err)
	}
	endpoint, err := localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: true})
	if errors.Is(err, embedlocal.ErrNotFound) {
		installation, installErr := embedlocal.Install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, Confirm: func(context.Context, int64) (bool, error) {
			if stockBuiltinNomic(cfg.Embeddings) {
				return true, nil
			}
			return false, errLocalEmbeddingDownloadRequired
		}})
		if errors.Is(installErr, errLocalEmbeddingDownloadRequired) {
			return vector.Config{}, errors.New("local embeddings need setup: run msgvault setup providers --local-embeddings")
		}
		if installErr != nil {
			return vector.Config{}, fmt.Errorf("install local embeddings: %w", installErr)
		}
		if stockBuiltinNomic(cfg.Embeddings) {
			status, err := embedlocal.Inspect(ctx, embedlocal.Options{DataDir: dir, Model: model, SkipOllama: true})
			if err != nil {
				return vector.Config{}, fmt.Errorf("inspect local embeddings: %w", err)
			}
			if status.DownloadBytes != 0 {
				return vector.Config{}, errors.New("local embeddings server upgrade is incomplete")
			}
		}
		endpoint, err = localEmbeddingEndpointRestarting(ctx, embedlocal.Options{DataDir: dir, Executable: installation.Executable, Model: model, SkipOllama: true})
	}
	if err != nil {
		return vector.Config{}, fmt.Errorf("resolve local embeddings: %w", err)
	}
	cfg.Embeddings.Endpoint = endpoint
	return cfg, nil
}
