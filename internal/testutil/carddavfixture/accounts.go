package carddavfixture

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/testutil"
)

func ConcurrentInput(username, prefix string) store.CardDAVDiscoveryInput {
	return store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: username,
		PrincipalURL: "https://contacts.example/principal/" + username + "/",
		HomeURL:      "https://contacts.example/books/" + username + "/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: "https://contacts.example/" + prefix + "/one/", DiscoveryIndex: 0,
				SupportedVCardVersions: []string{"3.0", "4.0"}},
			{CanonicalURL: "https://contacts.example/" + prefix + "/two/", DiscoveryIndex: 1,
				SupportedVCardVersions: []string{"3.0", "4.0"}},
		},
	}
}

func RoleDiscovery() store.CardDAVDiscoveryInput {
	allowed := true
	return store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books: []store.CardDAVDiscoveredBook{
			{
				CanonicalURL: "https://contacts.example/books/alice/personal/",
				DisplayName:  "Personal", DiscoveryIndex: 0, CanCreate: &allowed,
			},
			{
				CanonicalURL:      "https://contacts.example/books/alice/directory/",
				DiscoveryAliasURL: "https://contacts.example/books/alice/directory-alias/",
				DisplayName:       "Directory", DiscoveryIndex: 1, CanCreate: &allowed,
			},
		},
	}
}

func RediscoveryForBook(
	account carddavrecord.Account, book carddavrecord.AddressBook,
) store.CardDAVDiscoveryInput {
	allowed := true
	return store.CardDAVDiscoveryInput{
		BaseURL: account.BaseURL, Username: account.Username,
		PrincipalURL: account.PrincipalURL, HomeURL: account.HomeURL,
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: book.CanonicalURL, DisplayName: book.DisplayName,
			SupportsSyncCollection: true, SupportsMultiget: true, CanCreate: &allowed,
		}},
	}
}

func RecreateE7CardDAVConflicts(t *testing.T, st *store.Store) error {
	t.Helper()
	drop := `DROP TABLE carddav_conflicts`
	if _, err := st.DB().ExecContext(t.Context(), drop); err != nil {
		return err
	}
	id := "INTEGER PRIMARY KEY AUTOINCREMENT"
	body := "BLOB"
	timestamp := "DATETIME"
	integer := "INTEGER"
	if st.IsPostgreSQL() {
		id = "BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY"
		body = "BYTEA"
		timestamp = "TIMESTAMPTZ"
		integer = "BIGINT"
	}
	ddl := `CREATE TABLE carddav_conflicts (
		id ` + id + `,
		address_book_id ` + integer + ` NOT NULL REFERENCES carddav_address_books(id) ON DELETE CASCADE,
		href TEXT NOT NULL,
		base_local_hash TEXT NOT NULL,
		local_hash TEXT NOT NULL,
		base_remote_hash TEXT NOT NULL,
		base_remote_etag TEXT NOT NULL,
		remote_etag TEXT,
		mapping_revision ` + integer + ` NOT NULL CHECK (mapping_revision > 0),
		local_body ` + body + `,
		remote_body ` + body + `,
		local_tombstone BOOLEAN NOT NULL DEFAULT FALSE,
		remote_tombstone BOOLEAN NOT NULL DEFAULT FALSE,
		status TEXT NOT NULL DEFAULT 'unresolved' CHECK (status IN ('unresolved', 'resolved')),
		resolution TEXT CHECK (resolution IN ('keep_local', 'keep_remote')),
		resolved_at ` + timestamp + `,
		created_at ` + timestamp + ` NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at ` + timestamp + ` NOT NULL DEFAULT CURRENT_TIMESTAMP,
		CHECK (local_tombstone OR local_body IS NOT NULL),
		CHECK (remote_tombstone OR remote_body IS NOT NULL),
		CHECK ((status = 'unresolved' AND resolution IS NULL AND resolved_at IS NULL) OR
		       (status = 'resolved' AND resolution IS NOT NULL AND resolved_at IS NOT NULL))
	)`
	if _, err := st.DB().ExecContext(t.Context(), ddl); err != nil {
		return err
	}
	for _, statement := range []string{
		`CREATE UNIQUE INDEX idx_carddav_one_unresolved_conflict
		 ON carddav_conflicts(address_book_id, href) WHERE status = 'unresolved'`,
		`CREATE INDEX idx_carddav_conflicts_resolved_at
		 ON carddav_conflicts(status, resolved_at)`,
	} {
		if _, err := st.DB().ExecContext(t.Context(), statement); err != nil {
			return err
		}
	}
	return nil
}

func MultiBackendStore(t *testing.T, backend string) *store.Store {
	t.Helper()
	if backend == "sqlite" {
		return testutil.NewSQLiteTestStore(t)
	}
	if os.Getenv("MSGVAULT_TEST_DB") == "" {
		t.Skip("requires MSGVAULT_TEST_DB")
	}
	st := testutil.NewTestStore(t)
	require.True(t, st.IsPostgreSQL())
	return st
}

func RecreateLegacyCardDAVAccount(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	if st.IsPostgreSQL() {
		for _, statement := range []string{
			`ALTER TABLE carddav_account_home_urls DROP CONSTRAINT carddav_account_home_urls_account_id_fkey`,
			`ALTER TABLE carddav_retry_gate DROP CONSTRAINT carddav_retry_gate_account_id_fkey`,
			`ALTER TABLE carddav_address_books DROP CONSTRAINT carddav_address_books_account_id_fkey`,
			`ALTER TABLE carddav_address_book_urls DROP CONSTRAINT carddav_address_book_urls_account_id_fkey`,
			`ALTER TABLE carddav_accounts DROP CONSTRAINT carddav_accounts_id_positive`,
			`ALTER TABLE carddav_accounts DROP COLUMN connection_name`,
			`ALTER TABLE carddav_accounts ALTER COLUMN id TYPE SMALLINT`,
			`ALTER TABLE carddav_account_home_urls ALTER COLUMN account_id TYPE SMALLINT`,
			`ALTER TABLE carddav_retry_gate ALTER COLUMN account_id TYPE SMALLINT`,
			`ALTER TABLE carddav_address_books ALTER COLUMN account_id TYPE SMALLINT`,
			`ALTER TABLE carddav_address_book_urls ALTER COLUMN account_id TYPE SMALLINT`,
			`ALTER TABLE carddav_accounts ADD CONSTRAINT carddav_accounts_legacy_singleton CHECK (id = 1)`,
			`ALTER TABLE carddav_account_home_urls ADD CONSTRAINT carddav_account_home_urls_account_id_fkey FOREIGN KEY (account_id) REFERENCES carddav_accounts(id) ON DELETE CASCADE`,
			`ALTER TABLE carddav_retry_gate ADD CONSTRAINT carddav_retry_gate_account_id_fkey FOREIGN KEY (account_id) REFERENCES carddav_accounts(id) ON DELETE CASCADE`,
			`ALTER TABLE carddav_address_books ADD CONSTRAINT carddav_address_books_account_id_fkey FOREIGN KEY (account_id) REFERENCES carddav_accounts(id) ON DELETE CASCADE`,
			`ALTER TABLE carddav_address_book_urls ADD CONSTRAINT carddav_address_book_urls_account_id_fkey FOREIGN KEY (account_id) REFERENCES carddav_accounts(id) ON DELETE CASCADE`,
		} {
			_, err := st.DB().ExecContext(ctx, statement)
			require.NoError(t, err)
		}
		return
	}
	conn, err := st.DB().Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)
	defer func() {
		_, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`)
		require.NoError(t, err)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	statements := []string{
		`CREATE TABLE carddav_accounts_legacy (
   id INTEGER PRIMARY KEY CHECK (id = 1), base_url TEXT NOT NULL, username TEXT NOT NULL,
   principal_url TEXT NOT NULL, home_url TEXT NOT NULL,
   connection_generation INTEGER NOT NULL DEFAULT 1 CHECK (connection_generation > 0),
   discovery_revision INTEGER NOT NULL DEFAULT 0 CHECK (discovery_revision >= 0),
   discovered_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
   created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
   updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`INSERT INTO carddav_accounts_legacy SELECT id, base_url, username, principal_url, home_url,
   connection_generation, discovery_revision, discovered_at, created_at, updated_at FROM carddav_accounts`,
		`DROP TABLE carddav_accounts`,
		`ALTER TABLE carddav_accounts_legacy RENAME TO carddav_accounts`,
	}
	for _, stmt := range statements {
		_, err := tx.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}
