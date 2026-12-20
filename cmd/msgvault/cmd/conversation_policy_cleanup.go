package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/pgvector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

// Handles already own their native/main binding. Pruners take W per bounded
// batch themselves; the coordinator must not hold an outer policy fence.
type conversationPolicyCleanupLanes struct {
	Embeddings    vector.IneligibleEmbeddingPruner
	Visuals       vector.IneligibleVisualPruner
	nativeMissing bool
	sqlitePath    string
}

func reconcileConversationPolicyCleanup(ctx context.Context, st *store.Store, lanes conversationPolicyCleanupLanes) error {
	target, pending, err := st.ConversationPolicyCleanupPending(ctx)
	if err != nil || !pending {
		return err
	}
	if err := st.ReconcileConversationPolicyMediaProgress(ctx); err != nil {
		return fmt.Errorf("repair policy media progress: %w", err)
	}
	if err := st.RefreshConversationPolicyPeopleContext(ctx); err != nil {
		return fmt.Errorf("rebuild people of rooms that changed tier: %w", err)
	}
	if lanes.nativeMissing {
		if err := st.ReconcileConversationPolicyMissingVectors(ctx, lanes.sqlitePath); err != nil {
			return err
		}
	} else {
		if lanes.Embeddings == nil || lanes.Visuals == nil {
			return errors.New("conversation-policy cleanup lane is unavailable")
		}
		if _, err := lanes.Embeddings.PruneIneligibleEmbeddings(ctx); err != nil {
			return fmt.Errorf("clean policy message vectors: %w", err)
		}
		if _, err := lanes.Visuals.PruneIneligibleVisuals(ctx); err != nil {
			return fmt.Errorf("clean policy visual vectors: %w", err)
		}
	}
	_, err = st.AcknowledgeConversationPolicyCleanup(ctx, target)
	return err
}

// openConversationPolicyCleanupLanes opens only existing native storage. It
// does not consult feature enablement, credentials, consent, or create generations.
func openConversationPolicyCleanupLanes(ctx context.Context, st *store.Store) (conversationPolicyCleanupLanes, func() error, error) {
	closeNothing := func() error { return nil }
	if st == nil {
		return conversationPolicyCleanupLanes{}, nil, errors.New("policy cleanup requires an archive")
	}
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return conversationPolicyCleanupLanes{}, nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if st.IsPostgreSQL() {
		present, err := st.ConversationPolicyNativeVectorsPresent(ctx)
		if err != nil {
			return conversationPolicyCleanupLanes{}, nil, err
		}
		if !present {
			return conversationPolicyCleanupLanes{nativeMissing: true}, closeNothing, nil
		}
		// Only upgrade older storage; applying DDL on every cleanup blocks readers.
		var current bool
		err = st.DB().QueryRowContext(ctx, `SELECT
			to_regclass('person_embeddings') IS NOT NULL AND to_regclass('visual_vectors') IS NOT NULL AND
			to_regclass('embed_runs') IS NOT NULL AND to_regclass('embed_watermark') IS NOT NULL AND
			to_regclass('embedding_documents') IS NOT NULL AND to_regclass('embedding_document_scopes') IS NOT NULL AND
			to_regclass('embedding_document_members') IS NOT NULL AND to_regclass('embedding_checkpoints') IS NOT NULL AND
			EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('embedding_document_progress') AND attname = 'journal_cursor' AND NOT attisdropped) AND
			(SELECT count(*) = 2 FROM pg_attribute WHERE attrelid = to_regclass('embeddings') AND attname IN ('source_basis', 'embedding_revision') AND NOT attisdropped)`).Scan(&current)
		if err != nil {
			return conversationPolicyCleanupLanes{}, nil, err
		}
		var extensionSchema string
		if err := st.DB().QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'vector'`).Scan(&extensionSchema); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return conversationPolicyCleanupLanes{}, nil, fmt.Errorf("find pgvector schema: %w", err)
		}
		backend, err := pgvector.Open(ctx, pgvector.Options{DB: st.DB(), PolicyStore: st, SkipExtension: true, ExtensionSchema: extensionSchema, SkipMigrate: current, ReadOnly: true})
		if err != nil {
			return conversationPolicyCleanupLanes{}, nil, err
		}
		return conversationPolicyCleanupLanes{Embeddings: backend, Visuals: backend.Visual()}, backend.Close, nil
	}
	dsn := cfg.Vector.DBPath
	if dsn == "" {
		dsn = filepath.Join(cfg.Data.DataDir, "vectors.db")
	}
	resolvedDSN, filesystemPath, err := sqliteutil.ResolveDSN(dsn)
	if err != nil {
		return conversationPolicyCleanupLanes{}, nil, fmt.Errorf("resolve policy vector store path: %w", err)
	}
	if _, err := os.Stat(filesystemPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return conversationPolicyCleanupLanes{nativeMissing: true, sqlitePath: filesystemPath}, closeNothing, nil
		}
		return conversationPolicyCleanupLanes{}, nil, fmt.Errorf("stat policy vector store: %w", err)
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: resolvedDSN, ExistingOnly: true, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), PolicyStore: st, ReadOnly: true})
	if err != nil {
		return conversationPolicyCleanupLanes{}, nil, fmt.Errorf("open policy vector cleanup: %w", err)
	}
	return conversationPolicyCleanupLanes{Embeddings: backend, Visuals: backend.Visual()}, backend.Close, nil
}
