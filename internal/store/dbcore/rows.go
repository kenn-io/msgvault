package dbcore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// LockRows runs query with SELECT FOR UPDATE appended and drains the
// result, acquiring row locks without keeping any values.
func LockRows(ctx context.Context, tx BoundTx, query, label string, columns int, ids []int64) error {
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = id
	}
	rows, err := tx.QueryContext(ctx, query+tx.SelectForUpdate(), args...)
	if err != nil {
		return fmt.Errorf("lock %s: %w", label, err)
	}
	scanned := make([]int64, columns)
	targets := make([]any, columns)
	for index := range scanned {
		targets[index] = &scanned[index]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan locked %s: %w", label, err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate locked %s: %w", label, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close locked %s: %w", label, err)
	}
	return nil
}

func Placeholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// NullInt64 returns nil for SQL NULL.
func NullInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	result := value.Int64
	return &result
}

func EqualOptionalInt64(left, right *int64) bool {
	switch {
	case left == nil && right == nil:
		return true
	case left == nil || right == nil:
		return false
	default:
		return *left == *right
	}
}
