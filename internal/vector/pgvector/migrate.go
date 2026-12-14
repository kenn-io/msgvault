//go:build pgvector

package pgvector

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
)

//go:embed schema.sql
var schemaSQL string

// migrateExecer is the minimal subset of *sql.DB that Migrate needs:
// CREATE EXTENSION runs directly on the pool, and the schema apply +
// redundant-index drop run inside a transaction (BeginTx) so they can
// disable the pool-wide statement_timeout. *sql.DB satisfies this; tests
// pass a recording wrapper to assert which statements were issued.
type migrateExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// Migrate enables the pgvector extension and applies the embedding
// schema. Safe to run on every startup: every statement uses IF NOT
// EXISTS or its equivalent.
//
// When skipExtension is true, the `CREATE EXTENSION IF NOT EXISTS vector`
// step is skipped — the vector extension is assumed to be managed/installed
// externally (by a DBA on a locked-down/managed PostgreSQL where a
// non-superuser cannot run CREATE EXTENSION). Schema, index, and the
// redundant-index drop below still run, so a non-superuser that holds DDL
// rights on its own schema can bring up the embedding tables. This differs
// from the read-only SkipMigrate path, which suppresses ALL DDL.
//
// A positive defaultDim eagerly prepares both HNSW indexes when supported.
// CreateGeneration handles other widths lazily. Wider vectors use exact search.
func Migrate(ctx context.Context, db migrateExecer, defaultDim int, skipExtension bool) error {
	return migrate(ctx, db, defaultDim, skipExtension, "")
}

func migrate(ctx context.Context, db migrateExecer, defaultDim int, skipExtension bool, extensionSchema string) error {
	// CREATE EXTENSION runs OUTSIDE the maintenance tx: it is fast and is
	// gated by skipExtension (a non-superuser would be rejected before any
	// DDL we care about). Keeping it on the pool keeps the gate observable.
	if !skipExtension {
		if _, err := db.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
			return fmt.Errorf("create extension vector: %w", err)
		}
	}

	// Wrap the schema apply AND the redundant-index drop in a single
	// transaction that disables the pool-wide 30s statement_timeout
	// (finding S1, mirroring EnsureVectorIndex). Two reasons:
	//   - DROP INDEX takes an ACCESS EXCLUSIVE lock; on a busy serve daemon
	//     the lock-wait alone can exceed 30s.
	//   - On a legacy populated DB, schema.sql's `CREATE INDEX IF NOT EXISTS`
	//     for idx_embeddings_msg / idx_embeddings_dim builds over the full
	//     embeddings table and can exceed 30s.
	// schema.sql is fully transaction-safe — it contains no CREATE INDEX
	// CONCURRENTLY, VACUUM, or other statement that cannot run in a tx — so
	// wrapping it is valid. SET LOCAL is tx-scoped and auto-resets on
	// commit/rollback, so the disabled timeout cannot leak onto other pooled
	// connections.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pgvector migrate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return fmt.Errorf("disable statement_timeout for pgvector migrate: %w", err)
	}
	// Explicit upgrade for the prior chunked embeddings schema. The baseline
	// CREATE TABLE IF NOT EXISTS below cannot add columns to an existing table.
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE IF EXISTS embeddings
		ADD COLUMN IF NOT EXISTS source_basis SMALLINT NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add embeddings.source_basis: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE IF EXISTS embeddings
		ADD COLUMN IF NOT EXISTS embedding_revision BIGINT NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add embeddings.embedding_revision: %w", err)
	}
	if _, err := tx.ExecContext(ctx, qualifyVectorSQL(schemaSQL, extensionSchema)); err != nil {
		return fmt.Errorf("apply pgvector schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS document_vector_embeddings;
		DROP TABLE IF EXISTS document_vector_backend_generations`); err != nil {
		return fmt.Errorf("drop retired document vectors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE embedding_document_progress
		ADD COLUMN IF NOT EXISTS journal_cursor TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add embedding_document_progress.journal_cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO embedding_document_scopes (generation_id, scope_key, source_sequence)
		SELECT generation_id, scope_key, MAX(source_sequence)
		  FROM embedding_documents
		 GROUP BY generation_id, scope_key
		ON CONFLICT (generation_id, scope_key) DO UPDATE
		SET source_sequence = GREATEST(embedding_document_scopes.source_sequence, excluded.source_sequence)`); err != nil {
		return fmt.Errorf("backfill document scope sequences: %w", err)
	}
	// Shed the redundant idx_embeddings_gen_msg index on existing DBs: it is
	// a pure leading-prefix of the embeddings primary key
	// (generation_id, message_id, chunk_index), so it only added write
	// amplification on the hottest table. New DBs never create it (the
	// CREATE was removed from schema.sql); this DROP cleans up DBs migrated
	// before that change. [V3]
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_embeddings_gen_msg`); err != nil {
		return fmt.Errorf("drop redundant idx_embeddings_gen_msg: %w", err)
	}
	// NOTE: the dead pending_embeddings queue table is NOT dropped here. The
	// scan-and-fill design replaced the per-generation seed queue with a live
	// messages.embed_gen scan, so the table is otherwise unused — BUT the
	// one-time upgrade backfill (BackfillEmbedGenForUpgrade) must first consult
	// it to preserve the legacy "pending re-embed" signal: a message could
	// carry BOTH a stale active-gen embedding AND an active-gen pending row.
	// Dropping it here, before the backfill reads it, would let the backfill
	// stamp those messages "covered" and never re-embed them. The drop now
	// happens in the writable Open path AFTER the backfill has consulted it
	// (see dropDeadPendingEmbeddings, called from Open). Migrate runs on
	// read-only opens too, where dropping would be wrong (it must linger until
	// a writable open honors the signal).
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pgvector migrate tx: %w", err)
	}

	if defaultDim > 0 {
		// EnsureVectorIndex opens its own statement_timeout-disabling tx
		// (HNSW builds are slow), so it runs after the migrate tx commits.
		if err := EnsureVectorIndex(ctx, db, defaultDim, extensionSchema); err != nil {
			return err
		}
		if err := EnsurePersonVectorIndex(ctx, db, defaultDim, extensionSchema); err != nil {
			return err
		}
	}
	return nil
}

// pgvector stores float32 vectors beyond the vector_cosine_ops HNSW
// limit. Keep their full width and rank by cosine distance without an ANN
// index. See https://github.com/pgvector/pgvector#hnsw and #vector-type.
const (
	maxHNSWDimensions   = 2000
	maxVectorDimensions = 16000
)

func useHNSW(dim int) (bool, error) {
	if dim <= 0 || dim > maxVectorDimensions {
		return false, fmt.Errorf("invalid dimension %d: pgvector supports 1 to %d", dim, maxVectorDimensions)
	}
	return dim <= maxHNSWDimensions, nil
}

// EnsureVectorIndex creates a partial HNSW cosine index restricted to
// rows where dimension = dim. The partial WHERE guard lets generations
// with different dimensions coexist in the same embeddings table — the
// expression cast `(embedding::vector(dim))` only fires for rows that
// already match, so a 4-dim row never trips a 768-dim index. Idempotent.
// Exact-only dimensions need no index.
func EnsureVectorIndex(ctx context.Context, db migrateExecer, dim int, extensionSchema string) error {
	if enabled, err := useHNSW(dim); err != nil || !enabled {
		return err
	}
	// vector_cosine_ops matches the cosine-similarity distance operator
	// (<=>) used by Search. HNSW build cost is modest for empty
	// tables, so creating eagerly on the first generation is cheap and
	// avoids paying for it on the first ANN query.
	stmt := fmt.Sprintf(
		`CREATE INDEX IF NOT EXISTS idx_embeddings_hnsw_d%d
		   ON embeddings
		USING hnsw ((embedding::vector(%d)) vector_cosine_ops)
		   WHERE dimension = %d`,
		dim, dim, dim,
	)
	// Wrap the CREATE INDEX in a transaction that disables the pool-wide 30s
	// statement_timeout: EnsureVectorIndex is also called lazily from
	// CreateGeneration over a possibly-populated embeddings table, and HNSW
	// builds are slow enough to trip the shared store pool's 30s timeout on a
	// large archive (finding S1). SET LOCAL is tx-scoped and auto-resets on
	// commit/rollback, so the disabled timeout cannot leak onto other pooled
	// connections. This statement is a plain CREATE INDEX (NOT CONCURRENTLY),
	// so running it inside a transaction is valid.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin hnsw index tx for dim %d: %w", dim, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return fmt.Errorf("disable statement_timeout for hnsw index: %w", err)
	}
	if _, err := tx.ExecContext(ctx, qualifyVectorSQL(stmt, extensionSchema)); err != nil {
		return fmt.Errorf("create hnsw index for dim %d: %w", dim, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit hnsw index for dim %d: %w", dim, err)
	}
	return nil
}

// VectorIndexName returns the dimension-specific HNSW index name.
// Exposed mainly for diagnostic purposes.
func VectorIndexName(dim int) string {
	return fmt.Sprintf("idx_embeddings_hnsw_d%d", dim)
}

var vectorTypeName = regexp.MustCompile(`\b(vector|vector_cosine_ops)\b`)

func qualifyVectorSQL(statement, schema string) string {
	if schema == "" {
		return statement
	}
	prefix := pgx.Identifier{schema}.Sanitize() + "."
	return vectorTypeName.ReplaceAllStringFunc(statement, func(name string) string { return prefix + name })
}
