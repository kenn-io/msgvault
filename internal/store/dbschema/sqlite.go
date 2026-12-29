package dbschema

import (
	"context"
	"database/sql"
	"fmt"
)

// SQLiteColumns lists a table's column names in declaration order.
func SQLiteColumns(ctx context.Context, tx *sql.Tx, schema, table string) ([]string, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT name FROM pragma_table_info(?, ?) ORDER BY cid`, table, schema)
	if err != nil {
		return nil, fmt.Errorf("list %s.%s columns: %w", schema, table, err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan %s.%s column: %w", schema, table, err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s.%s columns: %w", schema, table, err)
	}
	return names, nil
}

// AdvanceSQLiteSequence reserves IDs through ceiling even when rows were omitted.
func AdvanceSQLiteSequence(ctx context.Context, tx *sql.Tx, table string, ceiling int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = CASE
		WHEN seq < ? THEN ? ELSE seq END WHERE name = ?`, ceiling, ceiling, table); err != nil {
		return fmt.Errorf("advance subset %s sequence: %w", table, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq)
		SELECT ?, ? WHERE NOT EXISTS (
			SELECT 1 FROM sqlite_sequence WHERE name = ?
		)`, table, ceiling, table); err != nil {
		return fmt.Errorf("initialize subset %s sequence: %w", table, err)
	}
	return nil
}
