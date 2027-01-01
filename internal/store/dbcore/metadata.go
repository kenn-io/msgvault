package dbcore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// Revisions of the identity graph and of account identities. Readers compare
// them to detect that people or owners changed since a projection was derived.
const (
	IdentityRevisionKey        = "identity_revision"
	AccountIdentityRevisionKey = "account_identity_revision"
)

// RowQuerier is the single-row part of Querier.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// MetadataValue returns an archive_metadata value, or "" when the key is absent.
func MetadataValue(ctx context.Context, q RowQuerier, key string) (string, error) {
	var value string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read archive metadata %q: %w", key, err)
	}
	return value, nil
}

func SetMetadataValue(ctx context.Context, q Querier, key, value string) error {
	_, err := q.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("write archive metadata %q: %w", key, err)
	}
	return nil
}

// IdentityRevision returns 0 when the archive has no revision yet.
func IdentityRevision(ctx context.Context, q RowQuerier) (int64, error) {
	return ScanIdentityRevision(q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, IdentityRevisionKey,
	))
}

func ScanIdentityRevision(row Scanner) (int64, error) {
	var value string
	err := row.Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read identity revision: %w", err)
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse identity revision %q: %w", value, err)
	}
	return revision, nil
}

// AccountIdentityRevision returns 0 when the archive has no revision yet.
func AccountIdentityRevision(ctx context.Context, q RowQuerier) (int64, error) {
	var value string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, AccountIdentityRevisionKey,
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read account identity revision: %w", err)
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse account identity revision %q: %w", value, err)
	}
	return revision, nil
}
