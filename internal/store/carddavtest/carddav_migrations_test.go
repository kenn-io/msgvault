package carddavtest

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVSyncTokenUpgradeSQLite(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	assertCardDAVSyncTokenUpgrade(t, st)
}

func TestCardDAVSyncTokenUpgradePostgreSQL(t *testing.T) {
	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(testDB, "postgres://") && !strings.HasPrefix(testDB, "postgresql://") {
		t.Skip("CardDAV PostgreSQL upgrade test requires MSGVAULT_TEST_DB")
	}
	st := testutil.NewTestStore(t)
	require.True(t, st.IsPostgreSQL())
	assertCardDAVSyncTokenUpgrade(t, st)
}

func TestCardDAVRoleReconcileUpgradeSQLite(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	assertCardDAVRoleReconcileUpgrade(t, st)
}

func TestCardDAVRoleReconcileUpgradePostgreSQL(t *testing.T) {
	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(testDB, "postgres://") && !strings.HasPrefix(testDB, "postgresql://") {
		t.Skip("CardDAV PostgreSQL role upgrade test requires MSGVAULT_TEST_DB")
	}
	st := testutil.NewTestStore(t)
	require.True(t, st.IsPostgreSQL())
	assertCardDAVRoleReconcileUpgrade(t, st)
}

func TestCardDAVConflictPendingUpgradeSQLite(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	assertCardDAVConflictPendingUpgrade(t, st)
}

func TestCardDAVConflictPendingUpgradePostgreSQL(t *testing.T) {
	testDB := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(testDB, "postgres://") && !strings.HasPrefix(testDB, "postgresql://") {
		t.Skip("CardDAV PostgreSQL conflict upgrade test requires MSGVAULT_TEST_DB")
	}
	st := testutil.NewTestStore(t)
	require.True(t, st.IsPostgreSQL())
	assertCardDAVConflictPendingUpgrade(t, st)
}

func assertCardDAVConflictPendingUpgrade(t *testing.T, st *store.Store) {
	t.Helper()
	allowed := true
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: "https://contacts.example/books/alice/personal/",
			DisplayName:  "Personal", CanCreate: &allowed,
		}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)
	book := books[0]
	remote := carddavfixture.RemoteResource(
		book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`,
	)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{remote},
	})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, remote.Href)
	require.NoError(t, err)
	require.NotNil(t, mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(t, err)
	require.NoError(t, st.DeletePersonContext(t.Context(), person.ID, person.Revision))

	require.NoError(t, carddavfixture.RecreateE7CardDAVConflicts(t, st))
	var conflictID int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO carddav_conflicts (
		address_book_id, href, base_local_hash, local_hash, base_remote_hash,
		base_remote_etag, remote_etag, mapping_revision, local_body, remote_body,
		local_tombstone, remote_tombstone
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, TRUE, FALSE) RETURNING id`),
		book.ID, mapping.Href, mapping.LocalHash, mapping.LocalHash,
		mapping.RemoteSemanticHash, mapping.RemoteETag, `"two"`, mapping.MappingRevision,
		carddavfixture.RemoteResource(mapping.Href, "remote-alice", "Alice Remote", "remote@example.test", `"two"`).RemoteBody,
	).Scan(&conflictID)
	require.NoError(t, err, "seed an e7-era unresolved tombstone conflict")

	require.NoError(t, st.InitSchema(), "upgrade the e7-era CardDAV conflict table")
	conflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictID)
	require.NoError(t, err)
	assert.Equal(t, carddavrecord.ConflictUnresolved, conflict.Status)
	assert.True(t, conflict.LocalTombstone)
	assert.Empty(t, conflict.PendingOperation)
	assertCardDAVConflictIndexes(t, st)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts
		SET pending_operation = 'delete' WHERE id = ?`), conflictID)
	require.Error(t, err, "the upgraded table must enforce the complete pending-intent invariant")

	retained := carddavfixture.RemoteResource(
		mapping.Href, "remote-alice", "Alice Remote", "remote@example.test", `"two"`,
	)
	retained.SemanticHash = "semantic-remote-two"
	prepared, err := carddavrepo.New(st.Core()).PrepareConflictTombstone(
		t.Context(), conflictID, mapping.MappingRevision, nil, retained,
	)
	require.NoError(t, err)
	assert.Equal(t, carddavrecord.MutationDelete, prepared.PendingOperation)
	assert.NotNil(t, prepared.PendingStartedAt)

	recovered, err := carddavrepo.New(st.Core()).PrepareConflictTombstone(
		t.Context(), conflictID, prepared.MappingRevision, nil, retained,
	)
	require.NoError(t, err)
	assert.True(t, recovered.RecoveryOnly)
	assert.Equal(t, prepared.MappingRevision, recovered.MappingRevision)
	assert.Equal(t, prepared.PreviousMappingRevision, recovered.PreviousMappingRevision)

	require.NoError(t, st.InitSchema(), "the conflict upgrade must be idempotent")
	after, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflictID)
	require.NoError(t, err)
	assert.Equal(t, carddavrecord.MutationDelete, after.PendingOperation)
	assert.Equal(t, prepared.MappingRevision, after.MappingRevision)
	assertCardDAVConflictIndexes(t, st)
}

func assertCardDAVConflictIndexes(t *testing.T, st *store.Store) {
	t.Helper()
	var count int
	query := `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'index' AND name IN (
			'idx_carddav_one_unresolved_conflict', 'idx_carddav_conflicts_resolved_at'
		)`
	if st.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM pg_indexes
			WHERE schemaname = current_schema() AND indexname IN (
				'idx_carddav_one_unresolved_conflict', 'idx_carddav_conflicts_resolved_at'
			)`
	}
	require.NoError(t, st.DB().QueryRowContext(t.Context(), query).Scan(&count))
	assert.Equal(t, 2, count)
}

func assertCardDAVRoleReconcileUpgrade(t *testing.T, st *store.Store) {
	t.Helper()
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: "https://contacts.example/books/alice/personal/",
			DisplayName:  "Personal", CanCreate: &allowed,
		}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)

	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_address_books DROP COLUMN needs_full_reconcile`)
	require.NoError(t, err, "recreate the pre-role-reconcile address book schema")
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_address_books DROP COLUMN chat_handles`)
	require.NoError(t, err)
	require.NoError(t, st.InitSchema(), "upgrade legacy CardDAV role state")

	upgraded, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(t, err)
	require.Len(t, upgraded, 1)
	assert.False(t, upgraded[0].NeedsFullReconcile)
	assert.False(t, upgraded[0].IsChatHandles)
}

func assertCardDAVSyncTokenUpgrade(t *testing.T, st *store.Store) {
	t.Helper()
	allowed := true
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: "https://contacts.example/books/alice/personal/",
			DisplayName:  "Personal", CanCreate: &allowed,
		}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)

	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_address_books DROP COLUMN sync_token`)
	require.NoError(t, err, "recreate the pre-sync-token address book schema")
	require.NoError(t, st.InitSchema(), "upgrade legacy CardDAV address books")

	upgraded, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(t, err)
	require.Len(t, upgraded, 1)
	assert.Empty(t, upgraded[0].SyncToken)

	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: upgraded[0].SyncRevision, NextSyncToken: "token-after-upgrade",
	})
	require.NoError(t, err)
	upgraded, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(t, err)
	assert.Equal(t, "token-after-upgrade", upgraded[0].SyncToken)
}
