package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

func (s *Store) bumpArchiveMetadataRevision(ctx context.Context, tx contextStatementQuerier, key string) error {
	_, err := tx.ExecContext(ctx, s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES (?,'1')
		ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(archive_metadata.value AS BIGINT)+1 AS TEXT)`), key)
	return err
}

func readArchiveMetadataRevisionContext(
	ctx context.Context,
	q contextRowQuerier,
	key, name string,
) (int64, error) {
	var value string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, key,
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s revision: %w", name, err)
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s revision %q: %w", name, value, err)
	}
	return revision, nil
}
