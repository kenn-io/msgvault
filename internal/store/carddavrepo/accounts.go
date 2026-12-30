package carddavrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

// ValidateConnectionChange is the no-network admission check
// used by account setup. ReplaceCardDAVDiscoveryContext repeats the check
// under the discovery transaction so a racing writer still fails closed.
func (r *Repository) ValidateConnectionChange(
	ctx context.Context, baseURL, username string, credentialsChanged bool, name string,
) error {
	account, err := r.GetAccountByName(ctx, name)
	if err != nil || account == nil {
		return err
	}
	identityChanged := account.BaseURL != baseURL || account.Username != username
	if !identityChanged && !credentialsChanged {
		return nil
	}
	return carddavrecord.ConnectionChangeBlocker(ctx, r.core, identityChanged, account.ID)
}

func (r *Repository) GetAccountByName(ctx context.Context, name string) (*carddavrecord.Account, error) {
	return carddavrecord.GetAccountByName(ctx, r.core.DB(), r.core.Rebind, "", name)
}

func (r *Repository) GetAccountByID(ctx context.Context, id int64) (*carddavrecord.Account, error) {
	return carddavrecord.GetAccountByID(ctx, r.core.DB(), r.core.Rebind, id)
}

func (r *Repository) GetAccountForBook(ctx context.Context, bookID int64) (*carddavrecord.Account, error) {
	return carddavrecord.GetAccountForBook(ctx, r.core.DB(), r.core.Rebind, bookID)
}

func (r *Repository) ListAccounts(ctx context.Context) ([]carddavrecord.Account, error) {
	rows, err := r.core.QueryContext(ctx, `SELECT id FROM carddav_accounts ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV accounts: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	accounts := make([]carddavrecord.Account, 0, len(ids))
	for _, id := range ids {
		account, err := r.GetAccountByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if account != nil {
			accounts = append(accounts, *account)
		}
	}
	return accounts, nil
}

func (r *Repository) ListAddressBooks(ctx context.Context, accountID int64) ([]carddavrecord.AddressBook, error) {
	return carddavrecord.ListAddressBooks(ctx, r.core.DB(), r.core.Rebind, accountID)
}

func (r *Repository) GetRetryAfter(ctx context.Context, accountID int64) (*time.Time, error) {
	return carddavrecord.GetRetryAfter(ctx, r.core, accountID)
}

func (r *Repository) CheckRetryAfter(ctx context.Context, accountID int64) error {
	gate, err := r.GetRetryAfter(ctx, accountID)
	if err != nil {
		return err
	}
	if gate != nil && gate.After(time.Now()) {
		return &carddavrecord.RetryAfterError{AccountID: accountID, Until: *gate}
	}
	return nil
}

func (r *Repository) SetRetryAfter(ctx context.Context, retryAfter time.Time, accountID int64) error {
	err := r.core.RetryBusy(ctx, "set CardDAV retry gate", func() error {
		return carddavrecord.SetRetryAfter(ctx, r.core, retryAfter, accountID, r.core.Now())
	})
	if err != nil {
		return fmt.Errorf("set CardDAV retry gate: %w", err)
	}
	return nil
}
