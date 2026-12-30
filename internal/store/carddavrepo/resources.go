package carddavrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// HasImportedNameHistory includes superseded names: a retired
// import still excludes an unowned FN from local publication fallback adoption.
func (r *Repository) HasImportedNameHistory(ctx context.Context, bookID, personID int64, href string) (bool, error) {
	var found bool
	err := r.core.ReadSnapshot(ctx, func(q dbcore.Querier) error {
		var err error
		found, err = carddavrecord.HasImportedNameHistory(ctx, q, bookID, personID, href)
		return err
	})
	return found, err
}

func (r *Repository) GetPublication(ctx context.Context, personID int64) (*carddavrecord.Publication, error) {
	return carddavrecord.GetPublication(ctx, r.core, personID, "")
}

func (r *Repository) ListAutoPublishPersonIDs(ctx context.Context, accountID int64) ([]int64, error) {
	return carddavrecord.ListAutoPublishPersonIDs(ctx, r.core, accountID)
}

func (r *Repository) ListPublicationPersonIDs(ctx context.Context, accountID int64) ([]int64, error) {
	query := `SELECT person_id FROM carddav_publications`
	var args []any
	if accountID != carddavrecord.AllAccounts {
		// Unbound intents can only be reconciled by the current global write
		// target. This also keeps abandoned rows away from accounts that cannot
		// clean them.
		query += ` WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?)
   OR (address_book_id IS NULL AND EXISTS (
    SELECT 1 FROM carddav_address_books WHERE account_id = ? AND is_write_target = TRUE AND is_subscribed = TRUE))`
		args = append(args, accountID, accountID)
	}
	return dbcore.QueryIDs(ctx, r.core, []int64{}, query+` ORDER BY person_id`, args...)
}

func (r *Repository) GetResource(
	ctx context.Context, bookID int64, href string,
) (*carddavrecord.Resource, error) {
	resource, err := carddavrecord.ScanResource(r.core.QueryRowContext(ctx,
		carddavrecord.ResourceSelect+` WHERE address_book_id = ? AND href = ?`, bookID, href))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, carddavrecord.ErrResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV resource: %w", err)
	}
	return resource, nil
}

// GetResourceForPerson returns the person's mapping in one
// address book. Publication already
// scopes this lookup to the configured write target.
func (r *Repository) GetResourceForPerson(
	ctx context.Context, bookID, personID int64,
) (*carddavrecord.Resource, error) {
	return carddavrecord.FindResourceForPerson(ctx, r.core, bookID, personID, "")
}

func (r *Repository) ListResources(
	ctx context.Context, bookID int64,
) ([]carddavrecord.Resource, error) {
	rows, err := r.core.QueryContext(ctx, carddavrecord.ResourceSelect+`
		WHERE address_book_id = ? ORDER BY href`, bookID)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV resources: %w", err)
	}
	defer func() { _ = rows.Close() }()
	resources := []carddavrecord.Resource{}
	for rows.Next() {
		resource, err := carddavrecord.ScanResource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan CardDAV resource list: %w", err)
		}
		resources = append(resources, *resource)
	}
	return resources, rows.Err()
}
