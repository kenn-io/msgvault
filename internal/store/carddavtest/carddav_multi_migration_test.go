package carddavtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCardDAVMultipleAccountSchema(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), carddavfixture.ConcurrentInput("person", "personal"))
			require.NoError(err)
			require.NotEmpty(books)
			// The legacy default identity stays stable, even when additional accounts
			// need IDs outside PostgreSQL's former SMALLINT range.
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_accounts
    (id, connection_name, base_url, username, principal_url, home_url)
    VALUES (?, ?, ?, ?, ?, ?)`), 50000, "work", "https://contacts.example/dav",
				"work@example.com", "https://contacts.example/principal/work/", "https://contacts.example/books/work/")
			require.NoError(err)
			var name string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT connection_name FROM carddav_accounts WHERE id = 1`).Scan(&name))
			assertions.Equal("default", name)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books
    SET is_write_target = TRUE, is_subscribed = TRUE WHERE id = ?`), books[0].ID)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_address_books
    (account_id, canonical_url, display_name, discovery_index, last_seen_revision, is_write_target, is_subscribed)
    VALUES (?, ?, ?, ?, ?, TRUE, TRUE)`), 50000, books[0].CanonicalURL, "Work", 0, 1)
			require.Error(err, "write target uniqueness must span accounts")
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_address_books
    (account_id, canonical_url, display_name, discovery_index, last_seen_revision)
    VALUES (?, ?, ?, ?, ?)`), 50000, books[0].CanonicalURL, "Work", 0, 1)
			require.NoError(err)
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM carddav_accounts`).Scan(&count))
			assertions.Equal(2, count)
		})
	}
}

func TestCardDAVMultiAccountHistoryUpgradeWithoutDiscovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			run, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
			require.NoError(err)
			for _, stmt := range []string{
				`DROP INDEX idx_carddav_sync_runs_one_active`,
				`ALTER TABLE carddav_sync_runs DROP COLUMN account_id`,
				`CREATE UNIQUE INDEX idx_carddav_sync_runs_one_active ON carddav_sync_runs((1)) WHERE state = 'running'`,
				`DELETE FROM applied_migrations WHERE name = 'carddav_multiple_accounts_v1'`,
			} {
				_, err := st.DB().ExecContext(t.Context(), stmt)
				require.NoError(err)
			}
			require.NoError(st.InitSchemaContext(t.Context()))
			var accountID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT account_id FROM carddav_sync_runs WHERE id = ?`), run.ID).Scan(&accountID))
			assertions.Equal(int64(1), accountID)
			account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			assertions.Nil(account, "history attribution must not invent discovery")
		})
	}
}

func TestCardDAVPublishPolicyUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			st := carddavfixture.MultiBackendStore(t, backend)
			_, before, err := st.ReplaceCardDAVDiscoveryContext(ctx, carddavfixture.RoleDiscovery())
			require.NoError(t, err)
			// Before policies, unpublishing left just the local person.
			person := storetest.MustPromotedPerson(ctx, t, st, "removed@example.test", "Removed")
			// Preserve the completed multi-account migration in the ledger.
			for _, stmt := range []string{
				`DROP TABLE carddav_publication_optouts`,
				`ALTER TABLE carddav_address_books DROP COLUMN publish_policy`,
				`UPDATE archive_metadata SET value = '74' WHERE key = 'schema_version'`,
			} {
				_, err := st.DB().ExecContext(ctx, stmt)
				require.NoError(t, err)
			}
			require.NoError(t, st.InitSchemaContext(ctx))
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(ctx, carddavrecord.AllAccounts)
			require.NoError(t, err)
			require.Equal(t, before, books)
			assert.Equal(t, "manual", books[0].PublishPolicy)
			ids, err := carddavrepo.New(st.Core()).ListAutoPublishPersonIDs(ctx, books[0].AccountID)
			require.NoError(t, err)
			assert.Empty(t, ids)
			require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, store.CardDAVBookRoles{
				IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true, PublishPolicy: "all",
			}, nil))
			ids, err = carddavrepo.New(st.Core()).ListAutoPublishPersonIDs(ctx, books[0].AccountID)
			require.NoError(t, err)
			assert.Equal(t, []int64{person.ID}, ids)
		})
	}
}
