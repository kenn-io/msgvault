// Package attachmentjournal shares attachment change boundaries across archive transactions.
package attachmentjournal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

const attachmentChangeHighWaterKey = "attachment_change_high_water"

type Consumer struct {
	ConsumerKey            string
	BaselineSequence       int64
	LastSequence           int64
	ReconciliationComplete bool
}

var ErrConsumerMissing = errors.New("attachment change consumer is not registered")

type Statements interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func Prune(ctx context.Context, q Statements) error {
	if err := persistHighWater(ctx, q); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `
		DELETE FROM attachment_change_log
		WHERE sequence <= COALESCE(
			(SELECT MIN(last_sequence) FROM attachment_change_consumers),
			(SELECT COALESCE(MAX(sequence), 0) FROM attachment_change_log)
		)`); err != nil {
		return fmt.Errorf("prune consumed attachment changes: %w", err)
	}
	return nil
}

func Baseline(ctx context.Context, q Statements) (int64, error) {
	if _, err := q.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value) VALUES (?, '0')
		ON CONFLICT (key) DO NOTHING`, attachmentChangeHighWaterKey); err != nil {
		return 0, fmt.Errorf("initialize attachment change high-water mark: %w", err)
	}
	var durable, retained int64
	if err := q.QueryRowContext(ctx, `
		SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key = ?`,
		attachmentChangeHighWaterKey).Scan(&durable); err != nil {
		return 0, fmt.Errorf("read attachment change high-water mark: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), 0) FROM attachment_change_log`).Scan(&retained); err != nil {
		return 0, fmt.Errorf("read retained attachment change high-water mark: %w", err)
	}
	return max(durable, retained), nil
}

func persistHighWater(ctx context.Context, q Statements) error {
	highWater, err := Baseline(ctx, q)
	if err != nil {
		return err
	}
	value := strconv.FormatInt(highWater, 10)
	if _, err := q.ExecContext(ctx, `
		UPDATE archive_metadata SET value = ?
		WHERE key = ? AND CAST(value AS BIGINT) < ?`,
		value, attachmentChangeHighWaterKey, highWater); err != nil {
		return fmt.Errorf("persist attachment change high-water mark: %w", err)
	}
	return nil
}
