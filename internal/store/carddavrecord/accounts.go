// Package carddavrecord holds the stored form of CardDAV accounts, books,
// resources, publications and conflicts, and the statements that several owners
// run on them. Functions here never open a transaction. Pass the transaction
// that already holds the needed locks.
package carddavrecord

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/vcard"
)

const (
	// AllAccounts selects every account in aggregate read operations.
	AllAccounts int64 = 0
	// DefaultAccountID is reserved for the original unnamed connection.
	DefaultAccountID int64 = 1
)

type Account struct {
	ID                   int64
	ConnectionName       string
	BaseURL              string
	Username             string
	PrincipalURL         string
	HomeURL              string
	HomeURLs             []string
	ConnectionGeneration int64
	DiscoveryRevision    int64
}

type AddressBook struct {
	ID                     int64
	AccountID              int64
	CanonicalURL           string
	DiscoveryAliasURL      string
	DisplayName            string
	DiscoveryIndex         int
	SupportsSyncCollection bool
	SupportsMultiget       bool
	SupportedVCardVersions []string
	CanCreate              *bool
	CanUpdate              *bool
	CanDelete              *bool
	IsWriteTarget          bool
	IsChatHandles          bool
	IsSubscribed           bool
	IsLookupSource         bool
	PublishPolicy          string
	SyncToken              string
	SyncRevision           int64
	NeedsFullReconcile     bool
	LastSeenRevision       int64
}

var (
	ErrCredentialChangePending = errors.New("CardDAV credential change blocked by pending remote-first state")
	ErrIdentityChangeOwned     = errors.New("CardDAV identity change blocked by owned remote state")
)

// reader is a raw connection or transaction. Account and book reads take one
// with an explicit rebind so callers choose whether they join a snapshot.
type reader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func ConnectionChangeBlocker(
	ctx context.Context, queryer dbcore.Querier, identityChanged bool, accountID int64,
) error {
	query := `SELECT
		EXISTS (SELECT 1 FROM carddav_publications WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?) AND pending_operation IS NOT NULL)
		OR EXISTS (SELECT 1 FROM carddav_conflicts WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?) AND (pending_operation IS NOT NULL OR local_mutation_intent IS NOT NULL))`
	want := ErrCredentialChangePending
	if identityChanged {
		query = `SELECT
			EXISTS (SELECT 1 FROM carddav_publications WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?))
			OR EXISTS (SELECT 1 FROM carddav_conflicts WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?))`
		want = ErrIdentityChangeOwned
	}
	var blocked bool
	if err := queryer.QueryRowContext(ctx, query, accountID, accountID).Scan(&blocked); err != nil {
		return fmt.Errorf("check CardDAV connection change ownership: %w", err)
	}
	if blocked {
		return want
	}
	return nil
}

func GetAccountForBook(ctx context.Context, queryer reader, rebind func(string) string, bookID int64) (*Account, error) {
	return getAccountMatching(ctx, queryer, rebind,
		"id = (SELECT account_id FROM carddav_address_books WHERE id = ?)", bookID, "")
}

func GetAccountByName(
	ctx context.Context, queryer reader, rebind func(string) string, suffix, name string,
) (*Account, error) {
	return getAccountMatching(ctx, queryer, rebind, "connection_name = ?", name, suffix)
}

func getAccountMatching(ctx context.Context, queryer reader, rebind func(string) string, predicate string, value any, suffix string) (*Account, error) {
	var account Account
	err := queryer.QueryRowContext(ctx, rebind(`
		SELECT id, connection_name, base_url, username, principal_url, home_url,
		       connection_generation, discovery_revision
		FROM carddav_accounts WHERE `+predicate)+suffix, value).Scan(
		&account.ID, &account.ConnectionName, &account.BaseURL, &account.Username, &account.PrincipalURL,
		&account.HomeURL, &account.ConnectionGeneration, &account.DiscoveryRevision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // An unconfigured account is a valid absence state.
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV account: %w", err)
	}
	rows, err := queryer.QueryContext(ctx, rebind(`
		SELECT home_url FROM carddav_account_home_urls
		WHERE account_id = ? ORDER BY discovery_index`), account.ID)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV account home URLs: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	for rows.Next() {
		var homeURL string
		if err := rows.Scan(&homeURL); err != nil {
			return nil, fmt.Errorf("scan CardDAV account home URL: %w", err)
		}
		account.HomeURLs = append(account.HomeURLs, homeURL)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate CardDAV account home URLs: %w", err)
	}
	if len(account.HomeURLs) == 0 {
		account.HomeURLs = []string{account.HomeURL}
	}
	return &account, nil
}

func ListAddressBooks(
	ctx context.Context, queryer reader, rebind func(string) string, accountID int64,
) ([]AddressBook, error) {
	predicate := ""
	var args []any
	if accountID != AllAccounts {
		predicate = " WHERE account_id = ?"
		args = append(args, accountID)
	}
	rows, err := queryer.QueryContext(ctx, rebind(`
		SELECT id, account_id, canonical_url, discovery_alias_url, display_name,
		       discovery_index, supports_sync_collection, supports_multiget,
		       supported_vcard_versions, can_create, can_update, can_delete,
		       is_write_target, is_subscribed, is_lookup_source, publish_policy, chat_handles,
		       sync_token, sync_revision, needs_full_reconcile, last_seen_revision
		FROM carddav_address_books`+predicate+`
		ORDER BY discovery_index, id`), args...)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV address books: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	books := []AddressBook{}
	for rows.Next() {
		var book AddressBook
		var alias sql.NullString
		var versions []byte
		if err := rows.Scan(
			&book.ID, &book.AccountID, &book.CanonicalURL, &alias, &book.DisplayName,
			&book.DiscoveryIndex, &book.SupportsSyncCollection, &book.SupportsMultiget,
			&versions, &book.CanCreate, &book.CanUpdate, &book.CanDelete,
			&book.IsWriteTarget, &book.IsSubscribed, &book.IsLookupSource, &book.PublishPolicy, &book.IsChatHandles,
			&book.SyncToken, &book.SyncRevision, &book.NeedsFullReconcile, &book.LastSeenRevision,
		); err != nil {
			return nil, fmt.Errorf("scan CardDAV address book: %w", err)
		}
		if alias.Valid {
			book.DiscoveryAliasURL = alias.String
		}
		if err := json.Unmarshal(versions, &book.SupportedVCardVersions); err != nil {
			return nil, fmt.Errorf("decode CardDAV supported vCard versions: %w", err)
		}
		books = append(books, book)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate CardDAV address books: %w", err)
	}
	return books, nil
}

// PublicationVersion preserves an existing card's format. New cards use v4
// only when it is the sole advertised version.
func (book AddressBook) PublicationVersion(stored vcard.Version) vcard.Version {
	if stored == vcard.Version30 || stored == vcard.Version40 {
		return stored
	}
	if len(book.SupportedVCardVersions) == 0 {
		return vcard.Version30
	}
	for _, version := range book.SupportedVCardVersions {
		if version != string(vcard.Version40) {
			return vcard.Version30
		}
	}
	return vcard.Version40
}

func GetAccountByID(ctx context.Context, queryer reader, rebind func(string) string, id int64) (*Account, error) {
	return getAccountMatching(ctx, queryer, rebind, "id = ?", id, "")
}
