//go:build sqlite_vec

package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/evalcmd"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

var evalOptions evalcmd.Options

func init() {
	rootCmd.AddCommand(evalOptions.Command(runEval))
}

func runEval(cmd *cobra.Command, args []string) error {
	return runEvalWithRerankerFactory(cmd, args, func(shape, key string) (evalcmd.Reranker, error) {
		return rerank.NewJev(shape, key)
	})
}

func runEvalWithRerankerFactory(cmd *cobra.Command, _ []string, makeReranker evalcmd.RerankerFactory) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	return evalOptions.Run(cmd, evalcmd.Runtime{
		Config:       cfg,
		UsageError:   usageErr,
		PrintJSON:    clioutput.WriteIndentedJSON[any],
		FormatSize:   clioutput.FormatSize,
		MakeReranker: makeReranker,
		OpenVector:   openEvalVector,
		InitStore: func(ctx context.Context, s *store.Store) error {
			if err := runStartupMigrationsContext(ctx, s, state); err != nil {
				return fmt.Errorf("startup migrations: %w", err)
			}
			if err := initializeConversationPolicy(ctx, s, cfg, time.Now()); err != nil {
				return fmt.Errorf("initialize conversation policy: %w", err)
			}

			return nil
		},
	})
}

func openEvalVector(ctx context.Context, mainStore *store.Store) (*evalcmd.Vector, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if !cfg.Vector.Enabled {
		return nil, errors.New("vector/hybrid modes need [vector].enabled = true in config")
	}
	mainPath := cfg.DatabaseDSN()
	if store.IsPostgresURL(mainPath) {
		// This command's vector path is the sqlite-vec one; a PG archive
		// stores its embeddings in pgvector, alongside the messages. Fail
		// clearly rather than pointing a sqlite-vec backend at a PG handle.
		return nil, errors.New("vector/hybrid eval currently supports SQLite archives only; " +
			"the configured database is PostgreSQL — run with --modes fts")
	}

	// Resolve [vector.embed.scope] accounts to source IDs before deriving the
	// build scope or the generation fingerprint, exactly as the serve/embed
	// paths do. The fingerprint folds in the scope, so an unresolved config
	// would compute a different one and every query would fail as "index
	// stale" on any archive that scopes embedding by account.
	vecCfg, err := resolvedVectorConfig(ctx, mainStore, cfg.Vector)
	if err != nil {
		return nil, fmt.Errorf("vector embed scope: %w", err)
	}
	vecCfg, err = resolveLocalVectorConfig(ctx, vecCfg)
	if err != nil {
		return nil, err
	}
	// Validate the resolved config with the same check serve runs before it
	// opens anything. It names the offending key and value — including an
	// api_format this binary has no client for, which must fail here rather
	// than fall back to a client that talks a different protocol to the
	// endpoint that built the index.
	if err := vecCfg.Validate(); err != nil {
		return nil, fmt.Errorf("vector/hybrid modes need a valid [vector] config: %w", err)
	}

	// Select the query client by api_format, exactly as the serve path does,
	// and before anything is opened. A run scored with the OpenAI-compatible
	// client against a voyage-contextual index would measure a protocol
	// mismatch, not retrieval quality. Every eval call is query-time, and each
	// client's EmbedQuery carries its own query role (Voyage sends
	// input_type=query to /contextualizedembeddings), so no document-side
	// wiring is needed here.
	credentialSnapshot, err := providercredentials.Read(cfg.TokensDir())
	if err != nil {
		return nil, fmt.Errorf("load provider credentials: %w", err)
	}
	embeddingAPIKey, err := resolveTextEmbeddingCredential(credentialSnapshot, vecCfg)
	if err != nil {
		return nil, fmt.Errorf("resolve text embedding credential: %w", err)
	}
	embedClient, err := newQueryEmbeddingClient(vecCfg, embeddingAPIKey)
	if err != nil {
		return nil, err
	}

	return evalcmd.OpenVector(ctx, mainStore, cfg, vecCfg, embedClient)
}
