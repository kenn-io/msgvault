package pgvector

import (
	"context"
	"database/sql"
	"fmt"
)

// PruneOrphanEmbeddings removes embeddings and saved responses whose
// message row has been hard-deleted. Generation row locks serialize pruning
// with the backend's other embedding writers, so embeddings and message_count
// are repaired atomically without racing an upsert or retirement.
func PruneOrphanEmbeddings(ctx context.Context, db *sql.DB, schema string) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin orphan prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if schema != "" {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('search_path', format('%I,pg_catalog', $1::text), true)`, schema); err != nil {
			return 0, fmt.Errorf("set orphan prune schema: %w", err)
		}
	}
	// The count, delete, and count repair below are corpus-wide maintenance.
	// Disable the pool's 30-second statement timeout for this transaction so
	// a large accumulated orphan set can complete. SET LOCAL resets when the
	// transaction commits or rolls back.
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return 0, fmt.Errorf("disable statement_timeout for orphan prune: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `SELECT id FROM index_generations ORDER BY id FOR UPDATE`); err != nil {
		return 0, fmt.Errorf("lock generations for orphan prune: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_checkpoints c WHERE c.owner LIKE 'message:%' AND NOT EXISTS (SELECT 1 FROM messages m WHERE 'message:' || m.id = c.owner)`); err != nil {
		return 0, fmt.Errorf("delete orphan embedding checkpoints: %w", err)
	}

	var hasDocuments, hasDocumentMembers, hasDocumentProgress, hasWatermark bool
	if err := tx.QueryRowContext(ctx, `SELECT
		to_regclass('embedding_documents') IS NOT NULL,
		to_regclass('embedding_document_members') IS NOT NULL,
		to_regclass('embedding_document_progress') IS NOT NULL,
		to_regclass('embed_watermark') IS NOT NULL`).Scan(&hasDocuments, &hasDocumentMembers, &hasDocumentProgress, &hasWatermark); err != nil {
		return 0, fmt.Errorf("inspect orphan prune tables: %w", err)
	}

	orphanWhere := `NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = e.message_id)`
	var orphanDocsTombstoned bool
	if hasDocuments && hasDocumentMembers {
		res, err := tx.ExecContext(ctx, `UPDATE embedding_documents d
			SET state = 'tombstoned'
			WHERE d.state = 'current'
			  AND EXISTS (
				SELECT 1 FROM embedding_document_members dm
				WHERE dm.generation_id = d.generation_id
				  AND dm.document_key = d.document_key
				  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = dm.message_id)
			  )`)
		if err != nil {
			return 0, fmt.Errorf("tombstone orphan embedding documents: %w", err)
		}
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			orphanDocsTombstoned = true
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_checkpoints c
			WHERE c.owner LIKE 'context:%'
			  AND EXISTS (
				SELECT 1 FROM embedding_documents d
				WHERE d.generation_id = c.generation_id
				  AND d.state = 'tombstoned'
				  AND 'context:' || d.document_key = c.owner
			  )`); err != nil {
			return 0, fmt.Errorf("delete tombstoned contextual embedding checkpoints: %w", err)
		}
		orphanWhere = `(NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = e.message_id) OR EXISTS (
			SELECT 1 FROM embedding_document_members dm
			JOIN embedding_documents d
			  ON d.generation_id = dm.generation_id AND d.document_key = dm.document_key
			WHERE dm.generation_id = e.generation_id
			  AND dm.message_id = e.message_id
			  AND d.state = 'tombstoned'
		))`
	}

	var pruned int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT e.generation_id, e.message_id
			  FROM embeddings e
			 WHERE `+orphanWhere+`
			 GROUP BY e.generation_id, e.message_id
		) orphan_embeddings`).Scan(&pruned); err != nil {
		return 0, fmt.Errorf("count orphan embeddings: %w", err)
	}
	if pruned > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM embeddings e
			 WHERE `+orphanWhere); err != nil {
			return 0, fmt.Errorf("delete orphan embeddings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE index_generations g
			   SET message_count = (
				SELECT COUNT(DISTINCT e.message_id)
				  FROM embeddings e
				 WHERE e.generation_id = g.id
			   )`); err != nil {
			return 0, fmt.Errorf("repair generation message counts: %w", err)
		}
		if hasWatermark {
			if _, err := tx.ExecContext(ctx, `UPDATE embed_watermark SET watermark_id = 0 WHERE watermark_id <> 0`); err != nil {
				return 0, fmt.Errorf("reset embed watermark after orphan prune: %w", err)
			}
		}
	}
	if hasDocuments && hasDocumentMembers {
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_document_members dm
			WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = dm.message_id)
			   OR EXISTS (
				SELECT 1 FROM embedding_documents d
				WHERE d.generation_id = dm.generation_id
				  AND d.document_key = dm.document_key
				  AND d.state = 'tombstoned'
			   )`); err != nil {
			return 0, fmt.Errorf("delete orphan embedding document members: %w", err)
		}
		if orphanDocsTombstoned && hasDocumentProgress {
			if _, err := tx.ExecContext(ctx, `UPDATE embedding_document_progress SET reconcile_cursor = '', journal_cursor = '' WHERE reconcile_cursor <> '' OR journal_cursor <> ''`); err != nil {
				return 0, fmt.Errorf("reset embedding document progress: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit orphan prune: %w", err)
	}
	return pruned, nil
}
