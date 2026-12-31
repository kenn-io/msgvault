package dbcore

import (
	"context"
	"fmt"
)

// TableExists checks for a table without initializing an older archive.
func TableExists(ctx context.Context, db Core, name string) (bool, error) {
	query := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
	if db.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM information_schema.tables
		         WHERE table_schema = current_schema() AND table_name = ?`
	}
	var count int
	if err := db.QueryRowContext(ctx, query, name).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// SetArchiveMetadataValue updates an archive marker in the caller’s transaction.
func SetArchiveMetadataValue(
	ctx context.Context,
	tx Querier,
	key, value string,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("write archive metadata %q: %w", key, err)
	}
	return nil
}
