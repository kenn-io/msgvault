package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVMultiAccountUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			input := carddavfixture.ConcurrentInput("person", "personal")
			input.Books[0].CanCreate = new(true)
			account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			resource := carddavfixture.RemoteResource(books[0].CanonicalURL+"person.vcf", "synthetic-person", "Example Person", "person@example.com", `"one"`)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration,
				SyncRevision: books[0].SyncRevision, Upserts: []carddavrecord.RemoteResource{resource},
			})
			require.NoError(err)
			before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, resource.Href)
			require.NoError(err)
			require.NotNil(before.PersonID)
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *before.PersonID)
			require.NoError(err)
			pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
				PersonID: *before.PersonID, Desired: true, AddressBookID: books[0].ID, Href: resource.Href,
				OutgoingBody: resource.RemoteBody, OutgoingSemanticHash: "changed", LocalHash: snapshot.Fingerprint,
			})
			require.NoError(err)
			require.NotEmpty(pending.PendingOperation)
			other := carddavfixture.RemoteResource(books[0].CanonicalURL+"other.vcf", "synthetic-other", "Other Example", "other@example.com", `"one"`)
			currentBooks, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration,
				SyncRevision: currentBooks[0].SyncRevision, Upserts: []carddavrecord.RemoteResource{other},
			})
			require.NoError(err)
			otherMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, other.Href)
			require.NoError(err)
			conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavfixture.ConflictCapture(otherMapping))
			require.NoError(err)
			approval := carddavfixture.ConflictApprovalPlan(t, st, conflict.ID)
			require.NoError(st.ApproveCardDAVConflictLocalContext(t.Context(), approval))
			conflictBefore, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			run, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
			require.NoError(err)
			_, err = carddavrepo.New(st.Core()).FinishSyncRun(t.Context(), run.ID, carddavrepo.SyncRunFinish{State: carddavrepo.SyncRunSucceeded})
			require.NoError(err)
			before, err = carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, resource.Href)
			require.NoError(err)
			pending, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), pending.PersonID)
			require.NoError(err)
			carddavfixture.RecreateLegacyCardDAVAccount(t, st)
			if st.IsPostgreSQL() {
				for table, column := range map[string]string{
					"carddav_accounts":          "id",
					"carddav_account_home_urls": "account_id",
					"carddav_retry_gate":        "account_id",
					"carddav_address_books":     "account_id",
					"carddav_address_book_urls": "account_id",
				} {
					var dataType string
					require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT data_type
    FROM information_schema.columns WHERE table_schema = current_schema()
      AND table_name = $1 AND column_name = $2`, table, column).Scan(&dataType))
					assertions.Equal("smallint", dataType, "legacy %s.%s uses SMALLINT", table, column)
				}
			}
			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = 'carddav_multiple_accounts_v1'`)
			require.NoError(err)
			require.NoError(st.InitSchemaContext(t.Context()))
			reopened, err := store.OpenContext(t.Context(), store.DBPathForTest(st))
			require.NoError(err)
			t.Cleanup(func() { require.NoError(reopened.Close()) })
			require.NoError(reopened.InitSchemaContext(t.Context()), "upgrade must be repeatable after reopening")
			var name string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT connection_name FROM carddav_accounts WHERE id = 1`).Scan(&name))
			assertions.Equal("default", name)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_accounts
    (id, connection_name, base_url, username, principal_url, home_url) VALUES (?, ?, ?, ?, ?, ?)`),
				0, "invalid", account.BaseURL, account.Username, account.PrincipalURL, account.HomeURL)
			require.Error(err, "upgraded accounts must retain positive IDs")
			if st.IsPostgreSQL() {
				const accountID = int64(50000)
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO carddav_accounts
    (id, connection_name, base_url, username, principal_url, home_url)
    VALUES ($1, 'work', 'https://contacts.example/dav', 'work@example.com',
      'https://contacts.example/principal/work/', 'https://contacts.example/books/work/')`, accountID)
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO carddav_account_home_urls
    (account_id, home_url, discovery_index) VALUES ($1, 'https://contacts.example/books/work/', 0)`, accountID)
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO carddav_retry_gate
    (account_id, retry_after_at) VALUES ($1, CURRENT_TIMESTAMP)`, accountID)
				require.NoError(err)
				var bookID int64
				require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO carddav_address_books
    (account_id, canonical_url, display_name, discovery_index, last_seen_revision)
    VALUES ($1, 'https://contacts.example/books/work/', 'Work', 0, 0) RETURNING id`, accountID).Scan(&bookID))
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO carddav_address_book_urls
    (account_id, address_book_id, url_role, normalized_url)
    VALUES ($1, $2, 'canonical', 'https://contacts.example/books/work/')`, accountID, bookID)
				require.NoError(err)
				fkChecks := []struct {
					table    string
					query    string
					args     []any
					countSQL string
				}{
					{
						table: "carddav_account_home_urls",
						query: `INSERT INTO carddav_account_home_urls (account_id, home_url, discovery_index)
    VALUES ($1, 'https://contacts.example/books/missing/', 0)`,
						args:     []any{int64(50001)},
						countSQL: `SELECT COUNT(*) FROM carddav_account_home_urls WHERE account_id = $1`,
					},
					{
						table:    "carddav_retry_gate",
						query:    `INSERT INTO carddav_retry_gate (account_id, retry_after_at) VALUES ($1, CURRENT_TIMESTAMP)`,
						args:     []any{int64(50001)},
						countSQL: `SELECT COUNT(*) FROM carddav_retry_gate WHERE account_id = $1`,
					},
					{
						table: "carddav_address_books",
						query: `INSERT INTO carddav_address_books
    (account_id, canonical_url, display_name, discovery_index, last_seen_revision)
    VALUES ($1, 'https://contacts.example/books/missing/', 'Missing', 0, 0)`,
						args:     []any{int64(50001)},
						countSQL: `SELECT COUNT(*) FROM carddav_address_books WHERE account_id = $1`,
					},
					{
						table: "carddav_address_book_urls",
						query: `INSERT INTO carddav_address_book_urls
    (account_id, address_book_id, url_role, normalized_url)
    VALUES ($1, $2, 'alias', 'https://contacts.example/books/work-alias/')`,
						args:     []any{int64(50001), bookID},
						countSQL: `SELECT COUNT(*) FROM carddav_address_book_urls WHERE account_id = $1`,
					},
				}
				for _, check := range fkChecks {
					_, err = st.DB().ExecContext(t.Context(), check.query, check.args...)
					assertions.Error(err, "foreign key must be enforced for %s", check.table)
				}
				_, err = st.DB().ExecContext(t.Context(), `DELETE FROM carddav_accounts WHERE id = $1`, accountID)
				require.NoError(err)
				for _, check := range fkChecks {
					var count int
					require.NoError(st.DB().QueryRowContext(t.Context(), check.countSQL, accountID).Scan(&count))
					assertions.Zero(count, "account deletion must cascade through %s", check.table)
				}
			}
			got, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			require.NotNil(got)
			assertions.Equal(account.HomeURLs, got.HomeURLs)
			assertions.Equal(account.ConnectionGeneration, got.ConnectionGeneration)
			after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, resource.Href)
			require.NoError(err)
			assertions.Equal(before, after, "account rebuild must preserve dependent mappings and profiles")
			pendingAfter, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), pending.PersonID)
			require.NoError(err)
			assertions.Equal(pending, pendingAfter, "pending publication intent must survive upgrade")
			conflictAfter, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assertions.Equal(conflictBefore, conflictAfter, "conflict evidence and approvals must survive upgrade")
			var runAccount int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT account_id FROM carddav_sync_runs WHERE id = ?`), run.ID).Scan(&runAccount))
			assertions.Equal(int64(1), runAccount)
			if backend == "sqlite" {
				rows, err := st.DB().QueryContext(t.Context(), `PRAGMA foreign_key_check`)
				require.NoError(err)
				defer func() { _ = rows.Close() }()
				assertions.False(rows.Next(), "upgrade must not leave dangling foreign keys")
				require.NoError(rows.Err())
				require.NoError(rows.Close())
			}
		})
	}
}
