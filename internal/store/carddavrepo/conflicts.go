package carddavrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

// ConflictHeader is the compact, body-free read model used by public
// conflict lists. Sensitive mutation evidence deliberately remains absent.
type ConflictHeader struct {
	ID              int64
	AddressBookID   int64
	AddressBookName string
	Status          carddavrecord.ConflictStatus
	LocalTombstone  bool
	RemoteTombstone bool
	UpdatedAt       time.Time
}

// ConflictDetailSource contains the internal evidence needed to build
// one bounded public projection. It must not cross the CardDAV service boundary.
type ConflictDetailSource struct {
	ID              int64
	AddressBookID   int64
	AddressBookName string
	PersonID        *int64
	MappingRevision int64
	ReviewRevision  int64
	LocalBody       []byte
	RemoteBody      []byte
	BaseBody        []byte
	LocalTombstone  bool
	RemoteTombstone bool
	BaseAvailable   bool
	Status          carddavrecord.ConflictStatus
	Resolution      carddavrecord.ConflictResolution
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResolvedAt      *time.Time
}

func (r *Repository) GetConflict(ctx context.Context, id int64) (*carddavrecord.Conflict, error) {
	conflict, err := carddavrecord.ScanConflict(r.core.QueryRowContext(ctx,
		`SELECT `+carddavrecord.ConflictColumns+` FROM carddav_conflicts WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, carddavrecord.ErrConflictNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV conflict: %w", err)
	}
	return conflict, nil
}

func (r *Repository) GetUnresolvedConflictForMapping(
	ctx context.Context, addressBookID int64, href string,
) (*carddavrecord.Conflict, error) {
	conflict, err := carddavrecord.ScanConflict(r.core.QueryRowContext(ctx,
		`SELECT `+carddavrecord.ConflictColumns+` FROM carddav_conflicts
		 WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`,
		addressBookID, href))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, carddavrecord.ErrConflictNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get unresolved CardDAV conflict: %w", err)
	}
	return conflict, nil
}

func (r *Repository) ListConflicts(
	ctx context.Context, unresolvedOnly bool, accountID int64,
) ([]carddavrecord.Conflict, error) {
	query := `SELECT ` + carddavrecord.ConflictColumns + ` FROM carddav_conflicts WHERE 1 = 1`
	var args []any
	if unresolvedOnly {
		query += ` AND status = 'unresolved'`
	}
	if accountID != carddavrecord.AllAccounts {
		query += ` AND address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?)`
		args = append(args, accountID)
	}
	query += ` ORDER BY updated_at DESC, id`
	rows, err := r.core.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV conflicts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	conflicts := []carddavrecord.Conflict{}
	for rows.Next() {
		conflict, err := carddavrecord.ScanConflict(rows)
		if err != nil {
			return nil, fmt.Errorf("scan CardDAV conflict list: %w", err)
		}
		conflicts = append(conflicts, *conflict)
	}
	return conflicts, rows.Err()
}

func (r *Repository) ListConflictHeaders(ctx context.Context) ([]ConflictHeader, error) {
	rows, err := r.core.QueryContext(ctx, `SELECT c.id, c.address_book_id, b.display_name,
		c.status, c.local_tombstone, c.remote_tombstone, c.updated_at
		FROM carddav_conflicts c
		JOIN carddav_address_books b ON b.id = c.address_book_id
		WHERE c.status = 'unresolved'
		ORDER BY c.updated_at DESC, c.id`)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV conflict headers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []ConflictHeader{}
	for rows.Next() {
		var header ConflictHeader
		if err := rows.Scan(&header.ID, &header.AddressBookID, &header.AddressBookName,
			&header.Status, &header.LocalTombstone, &header.RemoteTombstone, &header.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan CardDAV conflict header: %w", err)
		}
		result = append(result, header)
	}
	return result, rows.Err()
}

func (r *Repository) GetConflictDetailSource(
	ctx context.Context, id int64,
) (*ConflictDetailSource, error) {
	var source ConflictDetailSource
	var resolution sql.NullString
	var resolvedAt sql.NullTime
	var personID sql.NullInt64
	var baseBody []byte
	err := r.core.QueryRowContext(ctx, `SELECT c.id, c.address_book_id, b.display_name,
		COALESCE(r.person_id, (SELECT person_id FROM carddav_resources WHERE address_book_id = c.address_book_id AND href = c.href)),
		c.mapping_revision, c.review_revision, c.local_body, c.remote_body,
		c.local_tombstone, c.remote_tombstone, c.status, c.resolution,
		c.created_at, c.updated_at, c.resolved_at, r.remote_body
		FROM carddav_conflicts c
		JOIN carddav_address_books b ON b.id = c.address_book_id
		LEFT JOIN carddav_resources r ON r.address_book_id = c.address_book_id
			AND r.href = c.href
			AND r.mapping_revision = c.mapping_revision
			AND r.remote_semantic_hash = c.base_remote_hash
			AND r.remote_etag = c.base_remote_etag
		WHERE c.id = ?`, id).Scan(
		&source.ID, &source.AddressBookID, &source.AddressBookName,
		&personID,
		&source.MappingRevision, &source.ReviewRevision, &source.LocalBody, &source.RemoteBody,
		&source.LocalTombstone, &source.RemoteTombstone, &source.Status, &resolution,
		&source.CreatedAt, &source.UpdatedAt, &resolvedAt, &baseBody)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, carddavrecord.ErrConflictNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV conflict detail source: %w", err)
	}
	if personID.Valid && personID.Int64 > 0 {
		value := personID.Int64
		source.PersonID = &value
	}
	source.Resolution = carddavrecord.ConflictResolution(resolution.String)
	if resolvedAt.Valid {
		value := resolvedAt.Time.UTC()
		source.ResolvedAt = &value
	}
	if baseBody != nil {
		source.BaseAvailable = true
		source.BaseBody = append([]byte(nil), baseBody...)
	}
	source.LocalBody = append([]byte(nil), source.LocalBody...)
	source.RemoteBody = append([]byte(nil), source.RemoteBody...)
	return &source, nil
}

func (r *Repository) SweepResolvedConflicts(
	ctx context.Context, now time.Time,
) (int64, error) {
	cutoff := now.UTC().Add(-30 * 24 * time.Hour)
	query := `DELETE FROM carddav_conflicts
		WHERE status = 'resolved' AND resolved_at < ?`
	parameter := any(cutoff)
	if !r.core.IsPostgreSQL() {
		query = `DELETE FROM carddav_conflicts
			WHERE status = 'resolved' AND datetime(resolved_at) < datetime(?)`
		parameter = cutoff.Format(time.RFC3339Nano)
	}
	var result sql.Result
	err := r.core.RetryBusy(ctx, "sweep resolved CardDAV conflicts", func() error {
		var err error
		result, err = r.core.ExecContext(ctx, query, parameter)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("sweep resolved CardDAV conflicts: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count swept CardDAV conflicts: %w", err)
	}
	return removed, nil
}
