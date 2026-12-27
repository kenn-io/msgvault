package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

const (
	// AllCardDAVAccounts selects every account in aggregate read operations.
	AllCardDAVAccounts int64 = 0
	// DefaultCardDAVAccountID is reserved for the original unnamed connection.
	DefaultCardDAVAccountID int64 = 1
)

// CardDAVDiscoveryInput is one complete, successfully enumerated discovery
// snapshot. Its Books list is authoritative for active books; deliberately
// ignored books and books with unresolved remote-first work retain their stored
// identity while temporarily absent.
type CardDAVDiscoveryInput struct {
	ConnectionName string
	BaseURL        string
	Username       string
	// CredentialsChanged advances the connection fence even when the URL and
	// username are unchanged, invalidating work authenticated with an old secret.
	CredentialsChanged bool
	PrincipalURL       string
	HomeURL            string
	HomeURLs           []string
	Books              []CardDAVDiscoveredBook
}

// CardDAVDiscoveredBook is the store-neutral form of one discovered book.
// Nil capabilities mean the server did not advertise the privilege.
type CardDAVDiscoveredBook struct {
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
}

type CardDAVAccount struct {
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

type CardDAVAddressBook struct {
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

type CardDAVBookRoles struct {
	ChatHandles    *bool // nil preserves consent while the book remains the write target.
	IsWriteTarget  bool
	IsSubscribed   bool
	IsLookupSource bool
	PublishPolicy  string // Empty preserves the policy while the book remains the write target.
}

// CardDAVBookRoleExpectation is the state a role change was approved against:
// the book's subscription and lookup roles, and the write-target book ID, or
// zero when there is none.
type CardDAVBookRoleExpectation struct {
	IsSubscribed      bool
	IsLookupSource    bool
	WriteTargetBookID int64
}

var (
	ErrCardDAVPublishPolicyNeedsWriteTarget = errors.New("automatic publication requires a subscribed CardDAV write target")
	ErrCardDAVInvalidPublishPolicy          = errors.New("CardDAV publish policy must be manual or all")
	ErrCardDAVAddressBookNotFound           = errors.New("CardDAV address book not found")
	ErrCardDAVWriteTargetSubscribed         = errors.New("CardDAV write target must remain subscribed")
	ErrCardDAVReadOnlyAddressBook           = errors.New("CardDAV address book is read-only")
	ErrCardDAVRoleChangePending             = errors.New("CardDAV role change would strand remote ownership or intent")
	ErrCardDAVRolesChanged                  = errors.New("CardDAV address book roles changed since they were read")
	ErrCardDAVCredentialChangePending       = errors.New("CardDAV credential change blocked by pending remote-first state")
	ErrCardDAVIdentityChangeOwned           = errors.New("CardDAV identity change blocked by owned remote state")
	ErrCardDAVChatHandlesTarget             = errors.New("chat handles require a subscribed CardDAV write target")
)

// CardDAVRoleError describes a role refusal using only public, fixed text.
type CardDAVRoleError struct {
	cause   error
	message string
}

func (e *CardDAVRoleError) Error() string { return e.message }
func (e *CardDAVRoleError) Unwrap() error { return e.cause }

// ReplaceCardDAVDiscoveryContext atomically replaces the complete discovery
// snapshot. Existing role choices survive rediscovery; deliberately ignored
// books and books with unresolved remote-first work also survive a temporary
// absence. Only the first complete discovery may choose a write target.
func (s *Store) ReplaceCardDAVDiscoveryContext(
	ctx context.Context, input CardDAVDiscoveryInput,
) (_ *CardDAVAccount, _ []CardDAVAddressBook, retErr error) {
	if err := validateCardDAVDiscoveryInput(input); err != nil {
		return nil, nil, err
	}
	name := input.ConnectionName
	if name == "" {
		name = "default"
	}
	homeURLs := cardDAVDiscoveryHomeURLs(input)
	tx, err := s.db.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin CardDAV discovery replacement: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = tx.Rollback()
		}
	}()
	logged := &loggedTx{Tx: tx, rebind: s.Rebind, postgres: s.IsPostgreSQL()}
	if err := lockCardDAVDiscoveryReplacement(ctx, tx, s.Rebind, s.IsPostgreSQL()); err != nil {
		return nil, nil, err
	}

	account, err := getCardDAVAccountForUpdateFrom(ctx, tx, s.Rebind, s.dialect.SelectForUpdate(), name)
	if err != nil {
		return nil, nil, err
	}
	identityChanged := account != nil &&
		(account.BaseURL != input.BaseURL || account.Username != input.Username)
	if account != nil && (identityChanged || input.CredentialsChanged) {
		if err := cardDAVConnectionChangeBlocker(ctx, logged, identityChanged, account.ID); err != nil {
			return nil, nil, err
		}
	}
	accountID := DefaultCardDAVAccountID
	if account != nil {
		accountID = account.ID
	} else if name != "default" {
		if err := tx.QueryRowContext(ctx, s.Rebind(`SELECT COALESCE(MAX(id), ?) + 1 FROM carddav_accounts`), DefaultCardDAVAccountID).Scan(&accountID); err != nil {
			return nil, nil, err
		}
	}
	// Lock existing books before identity state. Conflict resolution uses the
	// same book-then-identity order, so rediscovery cannot hold identity while
	// waiting for a book lock.
	if err := s.lockCardDAVAccountBooksTx(ctx, logged, accountID); err != nil {
		return nil, nil, err
	}
	existing, err := listCardDAVBooksFrom(ctx, tx, s.Rebind, accountID)
	if err != nil {
		return nil, nil, err
	}
	if err := s.lockIdentityMutationTxContext(ctx, logged); err != nil {
		return nil, nil, err
	}
	if identityChanged {
		for _, oldBook := range existing {
			if err := s.dropCardDAVBookResourcesForIdentityChangeTx(ctx, logged, oldBook.ID); err != nil {
				return nil, nil, fmt.Errorf("clean prior CardDAV connection book: %w", err)
			}
		}
		bookIDs := make([]int64, 0, len(existing))
		for _, oldBook := range existing {
			bookIDs = append(bookIDs, oldBook.ID)
		}
		if err := s.clearCardDAVInferenceApprovalsForBooksTx(ctx, logged, bookIDs...); err != nil {
			return nil, nil, err
		}
		if _, err := logged.ExecContext(ctx,
			`DELETE FROM carddav_address_books WHERE account_id = ?`, accountID); err != nil {
			return nil, nil, fmt.Errorf("delete prior CardDAV connection books: %w", err)
		}
		if _, err := logged.ExecContext(ctx,
			`DELETE FROM carddav_retry_gate WHERE account_id = ?`, accountID); err != nil {
			return nil, nil, fmt.Errorf("clear prior CardDAV connection retry gate: %w", err)
		}
		existing = nil
	}
	firstDiscovery := account == nil || account.DiscoveryRevision == 0 || identityChanged
	if account == nil {
		account = &CardDAVAccount{ID: accountID, ConnectionName: name, ConnectionGeneration: 1}
	} else if identityChanged || input.CredentialsChanged {
		account.ConnectionGeneration++
	}
	account.BaseURL = input.BaseURL
	account.Username = input.Username
	account.PrincipalURL = input.PrincipalURL
	account.HomeURL = input.HomeURL
	account.HomeURLs = append([]string(nil), homeURLs...)
	account.DiscoveryRevision++
	if _, err := tx.ExecContext(ctx, s.Rebind(`
		INSERT INTO carddav_accounts (
			id, connection_name, base_url, username, principal_url, home_url,
			connection_generation, discovery_revision, discovered_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			base_url = excluded.base_url,
			username = excluded.username,
			principal_url = excluded.principal_url,
			home_url = excluded.home_url,
			connection_generation = excluded.connection_generation,
			discovery_revision = excluded.discovery_revision,
			discovered_at = CURRENT_TIMESTAMP,
			updated_at = CURRENT_TIMESTAMP`),
		account.ID, account.ConnectionName, account.BaseURL, account.Username, account.PrincipalURL,
		account.HomeURL, account.ConnectionGeneration, account.DiscoveryRevision,
	); err != nil {
		return nil, nil, fmt.Errorf("save CardDAV account discovery: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.Rebind(
		`DELETE FROM carddav_account_home_urls WHERE account_id = ?`), account.ID); err != nil {
		return nil, nil, fmt.Errorf("clear CardDAV account home URLs: %w", err)
	}
	for index, homeURL := range homeURLs {
		if _, err := tx.ExecContext(ctx, s.Rebind(`
			INSERT INTO carddav_account_home_urls (account_id, home_url, discovery_index)
			VALUES (?, ?, ?)`), account.ID, homeURL, index); err != nil {
			return nil, nil, fmt.Errorf("save CardDAV account home URL: %w", err)
		}
	}

	matches := make([]*CardDAVAddressBook, len(input.Books))
	claimedBookIDs := make(map[int64]bool, len(input.Books))
	for index, discovered := range input.Books {
		matches[index], err = matchDiscoveredCardDAVBook(existing, discovered)
		if err != nil {
			return nil, nil, err
		}
		if matches[index] == nil {
			continue
		}
		if claimedBookIDs[matches[index].ID] {
			return nil, nil, errors.New("multiple discovered CardDAV books match the same stored book")
		}
		claimedBookIDs[matches[index].ID] = true
	}
	for _, matched := range matches {
		if matched == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, s.Rebind(
			`DELETE FROM carddav_address_book_urls WHERE address_book_id = ?`), matched.ID); err != nil {
			return nil, nil, fmt.Errorf("clear discovered CardDAV address book URL identities: %w", err)
		}
	}
	var writeTargetChosen bool
	if err := tx.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS (SELECT 1 FROM carddav_address_books WHERE is_write_target = TRUE) OR EXISTS (SELECT 1 FROM carddav_accounts WHERE id <> ?)`), accountID).Scan(&writeTargetChosen); err != nil {
		return nil, nil, err
	}
	seenBookIDs := make(map[int64]bool, len(input.Books))
	for index, discovered := range input.Books {
		matched := matches[index]
		versions, err := json.Marshal(discovered.SupportedVCardVersions, json.Deterministic(true))
		if err != nil {
			return nil, nil, fmt.Errorf("encode CardDAV supported vCard versions: %w", err)
		}
		if matched != nil {
			canonicalURL := discovered.CanonicalURL
			aliasURL := discovered.DiscoveryAliasURL
			if aliasURL == "" && matched.DiscoveryAliasURL != "" {
				if cardDAVURLIdentityEqual(matched.DiscoveryAliasURL, canonicalURL) {
					canonicalURL = matched.CanonicalURL
				}
				aliasURL = matched.DiscoveryAliasURL
			}
			canonicalURLChanged := canonicalURL != matched.CanonicalURL
			if _, err := tx.ExecContext(ctx, s.Rebind(`
				UPDATE carddav_address_books SET
					canonical_url = ?, discovery_alias_url = NULLIF(?, ''),
					display_name = ?, discovery_index = ?,
					supports_sync_collection = ?, supports_multiget = ?,
					supported_vcard_versions = `+s.dialect.JSONBindExpr()+`, can_create = ?, can_update = ?, can_delete = ?,
					sync_token = CASE WHEN ? THEN '' ELSE sync_token END,
					needs_full_reconcile = CASE WHEN ? THEN TRUE ELSE needs_full_reconcile END,
					sync_revision = sync_revision + CASE WHEN ? THEN 1 ELSE 0 END,
					last_seen_revision = ?, updated_at = CURRENT_TIMESTAMP
				WHERE id = ?`), canonicalURL, aliasURL,
				discovered.DisplayName, discovered.DiscoveryIndex,
				discovered.SupportsSyncCollection, discovered.SupportsMultiget,
				string(versions), discovered.CanCreate, discovered.CanUpdate, discovered.CanDelete,
				canonicalURLChanged, canonicalURLChanged, canonicalURLChanged,
				account.DiscoveryRevision, matched.ID,
			); err != nil {
				return nil, nil, fmt.Errorf("update discovered CardDAV address book: %w", err)
			}
			if err := insertCardDAVBookURLIdentities(ctx, tx, s.Rebind,
				account.ID, matched.ID, canonicalURL, aliasURL); err != nil {
				return nil, nil, err
			}
			seenBookIDs[matched.ID] = true
			continue
		}

		isWriteTarget := firstDiscovery && !writeTargetChosen &&
			cardDAVDiscoveredBookSupportsWriteLifecycle(discovered)
		if isWriteTarget {
			writeTargetChosen = true
		}
		var bookID int64
		if err := tx.QueryRowContext(ctx, s.Rebind(`
			INSERT INTO carddav_address_books (
				account_id, canonical_url, discovery_alias_url, display_name, discovery_index,
				supports_sync_collection, supports_multiget, supported_vcard_versions,
				can_create, can_update, can_delete,
				is_write_target, is_subscribed, is_lookup_source, last_seen_revision
			) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, `+s.dialect.JSONBindExpr()+`, ?, ?, ?, ?, ?, TRUE, ?)
			RETURNING id`),
			account.ID, discovered.CanonicalURL, discovered.DiscoveryAliasURL,
			discovered.DisplayName, discovered.DiscoveryIndex,
			discovered.SupportsSyncCollection, discovered.SupportsMultiget, string(versions),
			discovered.CanCreate, discovered.CanUpdate, discovered.CanDelete,
			isWriteTarget, isWriteTarget, account.DiscoveryRevision,
		).Scan(&bookID); err != nil {
			return nil, nil, fmt.Errorf("insert discovered CardDAV address book: %w", err)
		}
		if err := insertCardDAVBookURLIdentities(ctx, tx, s.Rebind,
			account.ID, bookID, discovered.CanonicalURL, discovered.DiscoveryAliasURL); err != nil {
			return nil, nil, err
		}
		seenBookIDs[bookID] = true
	}
	for _, stale := range existing {
		if seenBookIDs[stale.ID] {
			continue
		}
		ignored := !stale.IsWriteTarget && !stale.IsSubscribed && !stale.IsLookupSource
		if ignored {
			continue
		}
		var protected bool
		if err := logged.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM carddav_publications WHERE address_book_id = ?)
			OR EXISTS (SELECT 1 FROM carddav_conflicts WHERE address_book_id = ?)`,
			stale.ID, stale.ID).Scan(&protected); err != nil {
			return nil, nil, fmt.Errorf("check CardDAV address book protected state: %w", err)
		}
		if protected {
			continue
		}
		if err := s.dropCardDAVBookResourcesTx(ctx, logged, stale.ID); err != nil {
			return nil, nil, fmt.Errorf("clean unseen CardDAV address book: %w", err)
		}
		if err := s.clearCardDAVInferenceApprovalsForBooksTx(ctx, logged, stale.ID); err != nil {
			return nil, nil, err
		}
		if _, err := logged.ExecContext(ctx, `DELETE FROM carddav_address_books WHERE id = ?`, stale.ID); err != nil {
			return nil, nil, fmt.Errorf("prune unseen CardDAV address book: %w", err)
		}
	}
	books, err := listCardDAVBooksFrom(ctx, tx, s.Rebind, accountID)
	if err != nil {
		return nil, nil, err
	}
	if err := s.cleanupCardDAVParticipantBindingsTx(ctx, logged); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit CardDAV discovery replacement: %w", err)
	}
	return account, books, nil
}

// ValidateCardDAVConnectionChangeContext is the no-network admission check
// used by account setup. ReplaceCardDAVDiscoveryContext repeats the check
// under the discovery transaction so a racing writer still fails closed.
func (s *Store) ValidateCardDAVConnectionChangeContext(
	ctx context.Context, baseURL, username string, credentialsChanged bool, name string,
) error {
	account, err := s.GetCardDAVAccountByNameContext(ctx, name)
	if err != nil || account == nil {
		return err
	}
	identityChanged := account.BaseURL != baseURL || account.Username != username
	if !identityChanged && !credentialsChanged {
		return nil
	}
	return cardDAVConnectionChangeBlocker(ctx, s.db, identityChanged, account.ID)
}

func cardDAVConnectionChangeBlocker(
	ctx context.Context, queryer contextRowQuerier, identityChanged bool, accountID int64,
) error {
	query := `SELECT
		EXISTS (SELECT 1 FROM carddav_publications WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?) AND pending_operation IS NOT NULL)
		OR EXISTS (SELECT 1 FROM carddav_conflicts WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?) AND (pending_operation IS NOT NULL OR local_mutation_intent IS NOT NULL))`
	want := ErrCardDAVCredentialChangePending
	if identityChanged {
		query = `SELECT
			EXISTS (SELECT 1 FROM carddav_publications WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?))
			OR EXISTS (SELECT 1 FROM carddav_conflicts WHERE address_book_id IN (SELECT id FROM carddav_address_books WHERE account_id = ?))`
		want = ErrCardDAVIdentityChangeOwned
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

func checkCardDAVWritePrivileges(canCreate, canUpdate, canDelete sql.NullBool) error {
	var missing []string
	if cardDAVCapabilityDenied(canCreate) {
		missing = append(missing, "DAV:bind")
	}
	if cardDAVCapabilityDenied(canUpdate) {
		missing = append(missing, "DAV:write-content")
	}
	if cardDAVCapabilityDenied(canDelete) {
		missing = append(missing, "DAV:unbind")
	}
	if len(missing) > 0 {
		return &CardDAVRoleError{
			cause:   ErrCardDAVReadOnlyAddressBook,
			message: ErrCardDAVReadOnlyAddressBook.Error() + ": server does not grant " + strings.Join(missing, ", "),
		}
	}
	return nil
}

// checkCardDAVRoleChangeTx names the work that blocks a role change. pendingOnly
// ignores settled publications and conflicts that have no queued write.
func checkCardDAVRoleChangeTx(
	ctx context.Context, tx *loggedTx, bookID int64, includeCurrentWriteTarget, pendingOnly bool,
) error {
	var settledPublications, pendingPublications, conflicts, pendingConflictWork bool
	if err := tx.QueryRowContext(ctx, `WITH affected_books AS (
		SELECT id FROM carddav_address_books
		WHERE id = ? OR (? AND is_write_target = TRUE)
	)
	SELECT
		EXISTS (SELECT 1 FROM carddav_publications
			WHERE address_book_id IN (SELECT id FROM affected_books) AND pending_operation IS NULL),
		EXISTS (SELECT 1 FROM carddav_publications
			WHERE address_book_id IN (SELECT id FROM affected_books) AND pending_operation IS NOT NULL),
		EXISTS (SELECT 1 FROM carddav_conflicts
			WHERE address_book_id IN (SELECT id FROM affected_books) AND status = 'unresolved'),
		EXISTS (SELECT 1 FROM carddav_conflicts
			WHERE address_book_id IN (SELECT id FROM affected_books)
			  AND (pending_operation IS NOT NULL OR local_mutation_intent IS NOT NULL))`,
		bookID, includeCurrentWriteTarget).Scan(&settledPublications, &pendingPublications, &conflicts, &pendingConflictWork); err != nil {
		return fmt.Errorf("check CardDAV address book protected state: %w", err)
	}
	var reasons []string
	if pendingPublications {
		reasons = append(reasons, "pending publications")
	}
	if settledPublications && !pendingOnly {
		reasons = append(reasons, "existing publications")
	}
	if pendingConflictWork {
		reasons = append(reasons, "pending conflict operations")
	}
	if conflicts && !pendingOnly {
		reasons = append(reasons, "unresolved conflicts")
	}
	if len(reasons) > 0 {
		return &CardDAVRoleError{
			cause:   ErrCardDAVRoleChangePending,
			message: "CardDAV role change blocked by " + strings.Join(reasons, " and "),
		}
	}
	return nil
}

func lockCardDAVDiscoveryReplacement(
	ctx context.Context, tx *sql.Tx, rebind func(string) string, postgres bool,
) error {
	if postgres {
		var singleton int
		if err := tx.QueryRowContext(ctx,
			`SELECT singleton FROM carddav_discovery_lock WHERE singleton = 1 FOR UPDATE`,
		).Scan(&singleton); err != nil {
			return fmt.Errorf("lock CardDAV discovery replacement: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, rebind(
		`UPDATE carddav_discovery_lock SET singleton = singleton WHERE singleton = ?`), 1); err != nil {
		return fmt.Errorf("lock CardDAV discovery replacement: %w", err)
	}
	return nil
}

func insertCardDAVBookURLIdentities(
	ctx context.Context, tx *sql.Tx, rebind func(string) string,
	accountID, bookID int64, canonicalURL, aliasURL string,
) error {
	for _, identity := range []struct {
		role, rawURL string
	}{{"canonical", canonicalURL}, {"alias", aliasURL}} {
		if identity.rawURL == "" {
			continue
		}
		normalized, err := normalizeCardDAVURLIdentity(identity.rawURL)
		if err != nil {
			return fmt.Errorf("normalize CardDAV %s URL identity: %w", identity.role, err)
		}
		if _, err := tx.ExecContext(ctx, rebind(`
			INSERT INTO carddav_address_book_urls (
				account_id, address_book_id, url_role, normalized_url
			) VALUES (?, ?, ?, ?)`), accountID, bookID, identity.role, normalized); err != nil {
			return fmt.Errorf("save CardDAV %s URL identity: %w", identity.role, err)
		}
	}
	return nil
}

func (s *Store) GetCardDAVAccountByNameContext(ctx context.Context, name string) (*CardDAVAccount, error) {
	return getCardDAVAccountForUpdateFrom(ctx, s.db.DB, s.Rebind, "", name)
}

func (s *Store) GetCardDAVAccountByIDContext(ctx context.Context, id int64) (*CardDAVAccount, error) {
	return getCardDAVAccountMatchingFrom(ctx, s.db.DB, s.Rebind, "id = ?", id, "")
}

func (s *Store) GetCardDAVAccountForBookContext(ctx context.Context, bookID int64) (*CardDAVAccount, error) {
	return getCardDAVAccountForBookFrom(ctx, s.db.DB, s.Rebind, bookID)
}

func getCardDAVAccountForBookFrom(ctx context.Context, queryer SQLReader, rebind func(string) string, bookID int64) (*CardDAVAccount, error) {
	return getCardDAVAccountMatchingFrom(ctx, queryer, rebind,
		"id = (SELECT account_id FROM carddav_address_books WHERE id = ?)", bookID, "")
}

func (s *Store) ListCardDAVAccountsContext(ctx context.Context) ([]CardDAVAccount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM carddav_accounts ORDER BY id`)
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
	accounts := make([]CardDAVAccount, 0, len(ids))
	for _, id := range ids {
		account, err := s.GetCardDAVAccountByIDContext(ctx, id)
		if err != nil {
			return nil, err
		}
		if account != nil {
			accounts = append(accounts, *account)
		}
	}
	return accounts, nil
}

func (s *Store) ListCardDAVAddressBooksContext(ctx context.Context, accountID int64) ([]CardDAVAddressBook, error) {
	return listCardDAVBooksFrom(ctx, s.db.DB, s.Rebind, accountID)
}

// SetCardDAVBookRolesContext applies one complete role state. The account row
// serializes write-target swaps, while sync revisions fence pulls and pending
// writes prepared against the previous state. A non-nil expected refuses with
// ErrCardDAVRolesChanged, before any change, unless the roles still match it.
func (s *Store) SetCardDAVBookRolesContext(
	ctx context.Context, bookID int64, roles CardDAVBookRoles, expected *CardDAVBookRoleExpectation,
) error {
	if bookID <= 0 {
		return ErrCardDAVAddressBookNotFound
	}
	if roles.PublishPolicy != "" && roles.PublishPolicy != "manual" && roles.PublishPolicy != "all" {
		return ErrCardDAVInvalidPublishPolicy
	}
	if roles.PublishPolicy == "all" && (!roles.IsWriteTarget || !roles.IsSubscribed) {
		return ErrCardDAVPublishPolicyNeedsWriteTarget
	}
	if roles.ChatHandles != nil && *roles.ChatHandles && !roles.IsWriteTarget {
		return ErrCardDAVChatHandlesTarget
	}
	if roles.IsWriteTarget && !roles.IsSubscribed {
		return ErrCardDAVWriteTargetSubscribed
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := lockCardDAVDiscoveryReplacement(ctx, tx.Tx, s.Rebind, s.IsPostgreSQL()); err != nil {
			return err
		}
		// A target switch can affect a book owned by another connection. Lock
		// every affected account before its books, in ID order, so publication
		// cannot create protected work between this check and the role update.
		// An expectation names the current target, so it locks that book too.
		lockTarget := roles.IsWriteTarget || expected != nil
		accounts, err := tx.QueryContext(ctx, `SELECT id FROM carddav_accounts
			WHERE EXISTS (SELECT 1 FROM carddav_address_books
				WHERE account_id = carddav_accounts.id AND
				(id = ? OR (? AND is_write_target = TRUE)))
			ORDER BY id`+s.dialect.SelectForUpdate(), bookID, lockTarget)
		if err != nil {
			return fmt.Errorf("lock CardDAV account roles: %w", err)
		}
		for accounts.Next() {
			var id int64
			if err := accounts.Scan(&id); err != nil {
				_ = accounts.Close()
				return fmt.Errorf("read CardDAV account role lock: %w", err)
			}
		}
		if err := errors.Join(accounts.Err(), accounts.Close()); err != nil {
			return fmt.Errorf("close CardDAV account role locks: %w", err)
		}
		books, err := tx.QueryContext(ctx, `SELECT id, is_write_target, chat_handles FROM carddav_address_books
			WHERE id = ? OR (? AND is_write_target = TRUE)
			ORDER BY id`+s.dialect.SelectForUpdate(), bookID, lockTarget)
		if err != nil {
			return fmt.Errorf("lock CardDAV address book roles: %w", err)
		}
		var currentTarget int64
		var currentHandles bool
		for books.Next() {
			var id int64
			var target, handles bool
			if err := books.Scan(&id, &target, &handles); err != nil {
				_ = books.Close()
				return fmt.Errorf("read CardDAV address book role lock: %w", err)
			}
			if id == bookID {
				currentHandles = handles
			}
			if target {
				currentTarget = id
			}
		}
		if err := errors.Join(books.Err(), books.Close()); err != nil {
			return fmt.Errorf("close CardDAV address book role locks: %w", err)
		}

		var current CardDAVBookRoles
		var canCreate, canUpdate, canDelete sql.NullBool
		if err := tx.QueryRowContext(ctx, `SELECT can_create, can_update, can_delete, is_write_target,
			is_subscribed, is_lookup_source, publish_policy FROM carddav_address_books
			WHERE id = ?`+s.dialect.SelectForUpdate(), bookID).Scan(
			&canCreate, &canUpdate, &canDelete,
			&current.IsWriteTarget, &current.IsSubscribed, &current.IsLookupSource, &current.PublishPolicy,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCardDAVAddressBookNotFound
			}
			return fmt.Errorf("lock CardDAV address book roles: %w", err)
		}
		if expected != nil && (current.IsSubscribed != expected.IsSubscribed ||
			current.IsLookupSource != expected.IsLookupSource ||
			currentTarget != expected.WriteTargetBookID) {
			return ErrCardDAVRolesChanged
		}
		// Lost permissions must not trap consent on a settled target. The
		// pending-write guard below still applies before disabling sharing.
		withdrawing := current.IsWriteTarget && currentHandles && roles.ChatHandles != nil && !*roles.ChatHandles
		if roles.IsWriteTarget && !withdrawing {
			if err := checkCardDAVWritePrivileges(canCreate, canUpdate, canDelete); err != nil {
				return err
			}
		}
		if roles.PublishPolicy == "" {
			roles.PublishPolicy = current.PublishPolicy
			if !roles.IsWriteTarget {
				roles.PublishPolicy = "manual"
			}
		}
		handles := currentHandles
		if roles.ChatHandles != nil {
			handles = *roles.ChatHandles
		}
		handles = handles && roles.IsWriteTarget
		if currentHandles == handles && current.IsWriteTarget == roles.IsWriteTarget &&
			current.IsSubscribed == roles.IsSubscribed && current.IsLookupSource == roles.IsLookupSource &&
			current.PublishPolicy == roles.PublishPolicy {
			return nil
		}
		changesWriteTarget := current.IsWriteTarget != roles.IsWriteTarget
		removesMaterializedMappings := (current.IsSubscribed && !roles.IsSubscribed) ||
			(current.IsLookupSource && !roles.IsSubscribed && !roles.IsLookupSource)
		changesRoles := changesWriteTarget || removesMaterializedMappings
		// Recovery can replay a frozen body. Never disable sharing while
		// that body could still be sent, but allow settled publications.
		if changesRoles || (currentHandles && !handles) {
			if err := checkCardDAVRoleChangeTx(ctx, tx, bookID, changesWriteTarget, !changesRoles); err != nil {
				return err
			}
		}

		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if roles.IsWriteTarget && !current.IsWriteTarget {
			if _, err := tx.ExecContext(ctx, `UPDATE carddav_address_books SET
				is_write_target = FALSE, publish_policy = 'manual', chat_handles = FALSE, sync_revision = sync_revision + 1,
				updated_at = `+s.dialect.Now()+`
				WHERE is_write_target = TRUE AND id <> ?`, bookID); err != nil {
				return fmt.Errorf("release previous CardDAV write target: %w", err)
			}
		}

		widened := (!current.IsSubscribed && roles.IsSubscribed) ||
			(!current.IsLookupSource && roles.IsLookupSource)
		if current.IsSubscribed && !roles.IsSubscribed {
			if err := s.demoteCardDAVBookResourcesTx(ctx, tx, bookID); err != nil {
				return err
			}
		}
		if !roles.IsSubscribed && !roles.IsLookupSource {
			if err := s.dropCardDAVBookResourcesTx(ctx, tx, bookID); err != nil {
				return err
			}
			widened = false
		}

		result, err := tx.ExecContext(ctx, `UPDATE carddav_address_books SET
			is_write_target = ?, is_subscribed = ?, is_lookup_source = ?, publish_policy = ?, chat_handles = ?,
			needs_full_reconcile = CASE
				WHEN ? THEN FALSE
				WHEN ? THEN TRUE
				ELSE needs_full_reconcile
			END, sync_revision = sync_revision + 1,
			updated_at = `+s.dialect.Now()+` WHERE id = ?`,
			roles.IsWriteTarget, roles.IsSubscribed, roles.IsLookupSource, roles.PublishPolicy, handles,
			!roles.IsSubscribed && !roles.IsLookupSource, widened, bookID)
		if err != nil {
			return fmt.Errorf("set CardDAV address book roles: %w", err)
		}
		if affected, err := result.RowsAffected(); err != nil {
			return fmt.Errorf("count CardDAV address book role update: %w", err)
		} else if affected != 1 {
			return ErrCardDAVAddressBookNotFound
		}
		return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
	})
}

func cardDAVDiscoveredBookSupportsWriteLifecycle(book CardDAVDiscoveredBook) bool {
	return book.CanCreate != nil && *book.CanCreate &&
		(book.CanUpdate == nil || *book.CanUpdate) &&
		(book.CanDelete == nil || *book.CanDelete)
}

func cardDAVCapabilityDenied(capability sql.NullBool) bool {
	return capability.Valid && !capability.Bool
}

func getCardDAVAccountForUpdateFrom(
	ctx context.Context, queryer SQLReader, rebind func(string) string, suffix, name string,
) (*CardDAVAccount, error) {
	return getCardDAVAccountMatchingFrom(ctx, queryer, rebind, "connection_name = ?", name, suffix)
}

func getCardDAVAccountMatchingFrom(ctx context.Context, queryer SQLReader, rebind func(string) string, predicate string, value any, suffix string) (*CardDAVAccount, error) {
	var account CardDAVAccount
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

func listCardDAVBooksFrom(
	ctx context.Context, queryer SQLReader, rebind func(string) string, accountID int64,
) ([]CardDAVAddressBook, error) {
	predicate := ""
	var args []any
	if accountID != AllCardDAVAccounts {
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
	books := []CardDAVAddressBook{}
	for rows.Next() {
		var book CardDAVAddressBook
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

func (s *Store) lockCardDAVAccountBooksTx(ctx context.Context, tx *loggedTx, accountID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM carddav_address_books
		WHERE account_id = ? ORDER BY id`+s.dialect.SelectForUpdate(), accountID)
	if err != nil {
		return fmt.Errorf("lock CardDAV account books: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bookID int64
		if err := rows.Scan(&bookID); err != nil {
			return fmt.Errorf("scan CardDAV book lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate CardDAV book locks: %w", err)
	}
	return nil
}

func validateCardDAVDiscoveryInput(input CardDAVDiscoveryInput) error {
	for label, value := range map[string]string{
		"base URL": input.BaseURL, "principal URL": input.PrincipalURL, "home URL": input.HomeURL,
	} {
		if _, err := normalizeCardDAVURLIdentity(value); err != nil {
			return fmt.Errorf("invalid CardDAV %s", label)
		}
	}
	homeURLs := cardDAVDiscoveryHomeURLs(input)
	seenHomes := map[string]bool{}
	for _, homeURL := range homeURLs {
		key, err := normalizeCardDAVURLIdentity(homeURL)
		if err != nil {
			return errors.New("invalid CardDAV home URL")
		}
		if seenHomes[key] {
			return fmt.Errorf("duplicate CardDAV home URL %q", homeURL)
		}
		seenHomes[key] = true
	}
	primary, _ := normalizeCardDAVURLIdentity(input.HomeURL)
	first, _ := normalizeCardDAVURLIdentity(homeURLs[0])
	if primary != first {
		return errors.New("CardDAV primary home URL must be first")
	}
	seen := map[string]bool{}
	for _, book := range input.Books {
		if book.DiscoveryIndex < 0 {
			return errors.New("CardDAV discovery index must not be negative")
		}
		for label, value := range map[string]string{"canonical URL": book.CanonicalURL, "discovery alias URL": book.DiscoveryAliasURL} {
			if value == "" && label == "discovery alias URL" {
				continue
			}
			key, err := normalizeCardDAVURLIdentity(value)
			if err != nil {
				return fmt.Errorf("invalid CardDAV book %s", label)
			}
			if seen[key] {
				return fmt.Errorf("duplicate CardDAV book URL %q", value)
			}
			seen[key] = true
		}
	}
	return nil
}

func cardDAVDiscoveryHomeURLs(input CardDAVDiscoveryInput) []string {
	if len(input.HomeURLs) > 0 {
		return input.HomeURLs
	}
	return []string{input.HomeURL}
}

func matchDiscoveredCardDAVBook(
	existing []CardDAVAddressBook, discovered CardDAVDiscoveredBook,
) (*CardDAVAddressBook, error) {
	var match *CardDAVAddressBook
	for index := range existing {
		book := &existing[index]
		if !cardDAVURLsOverlap(book.CanonicalURL, book.DiscoveryAliasURL, discovered.CanonicalURL, discovered.DiscoveryAliasURL) {
			continue
		}
		if match != nil && match.ID != book.ID {
			return nil, errors.New("CardDAV discovery aliases match multiple stored books")
		}
		clone := *book
		match = &clone
	}
	return match, nil
}

func cardDAVURLsOverlap(leftCanonical, leftAlias, rightCanonical, rightAlias string) bool {
	for _, left := range []string{leftCanonical, leftAlias} {
		for _, right := range []string{rightCanonical, rightAlias} {
			if left != "" && right != "" && cardDAVURLIdentityEqual(left, right) {
				return true
			}
		}
	}
	return false
}

func cardDAVURLIdentityEqual(left, right string) bool {
	leftIdentity, leftErr := normalizeCardDAVURLIdentity(left)
	rightIdentity, rightErr := normalizeCardDAVURLIdentity(right)
	return leftErr == nil && rightErr == nil && leftIdentity == rightIdentity
}

// normalizeCardDAVURLIdentity folds only URL components that are
// case-insensitive. Collection paths, queries, and their escaping remain
// byte-sensitive because CardDAV servers may assign them distinct resources.
func normalizeCardDAVURLIdentity(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("invalid CardDAV URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("invalid CardDAV URL scheme")
	}
	hostname := strings.ToLower(parsed.Hostname())
	if hostname == "" {
		return "", errors.New("invalid CardDAV URL host")
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	identity := scheme + "://" + host + parsed.EscapedPath()
	if parsed.ForceQuery || parsed.RawQuery != "" {
		identity += "?" + parsed.RawQuery
	}
	return identity, nil
}
