package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

func cardDAVPublicationStores(t *testing.T) (*Store, *Store, *Person, *carddavrecord.Account, carddavrecord.AddressBook) {
	t.Helper()
	require := require.New(t)

	dbPath := filepath.Join(t.TempDir(), "publication-state.db")
	reader := sqliteTestStoreAt(t, dbPath)
	participantID, err := reader.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(err)
	person, _, err := reader.CreatePersonFromParticipant(participantID)
	require.NoError(err)
	allowed := true
	account, books, err := reader.ReplaceCardDAVDiscoveryContext(t.Context(), CardDAVDiscoveryInput{
		BaseURL: "https://carddav.example.test", Username: "alice",
		PrincipalURL: "https://carddav.example.test/principal/",
		HomeURL:      "https://carddav.example.test/books/",
		Books: []CardDAVDiscoveredBook{{
			CanonicalURL: "https://carddav.example.test/books/personal/", DisplayName: "Personal",
			CanCreate: &allowed,
		}},
	})
	require.NoError(err)
	require.Len(books, 1)

	writer, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = writer.Close() })
	return reader, writer, person, account, books[0]
}

func TestCardDAVPublicationStateSourceUsesOneReadSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	reader, writer, person, _, book := cardDAVPublicationStores(t)
	reader.cardDAVPublicationStateReadHook = func() {
		reader.cardDAVPublicationStateReadHook = nil
		require.NoError(writer.DeletePersonContext(t.Context(), person.ID, person.Revision))
	}

	source, err := reader.GetCardDAVPublicationStateSourceContext(t.Context(), person.ID)
	require.NoError(err)
	assert.Equal(person.ID, source.PersonID)
	assert.Equal(book.ID, source.ProspectiveBookID,
		"the remaining reads must come from the same pre-delete snapshot")
	_, err = reader.GetPersonContext(t.Context(), person.ID)
	assert.ErrorIs(err, ErrPersonNotFound)
}

func TestCardDAVWritesRetryConcurrentCommit(t *testing.T) {
	for _, operation := range []string{"sync", "publish", "resolve conflict"} {
		t.Run(operation, func(t *testing.T) {
			st, writer, person, account, book := cardDAVPublicationStores(t)
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
			require.NoError(t, err)
			var conflict *carddavrecord.Conflict
			if operation == "resolve conflict" {
				conflict = cardDAVDeletionConflict(t, st, account, book)
			}
			// Commit after the transaction reads its snapshot, just before its first write.
			rebind := st.db.rebind
			defer func() { st.db.rebind = rebind }()
			committed := false
			st.db.rebind = func(query string) string {
				if !committed && (strings.HasPrefix(query, "INSERT") || strings.HasPrefix(query, "UPDATE")) {
					committed = true
					_, writeErr := writer.EnsureParticipant("concurrent@example.test", "Concurrent", "example.test")
					require.NoError(t, writeErr)
				}
				return rebind(query)
			}
			switch operation {
			case "sync":
				_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
					AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
					SyncRevision: book.SyncRevision, NextSyncToken: "next",
				})
			case "resolve conflict":
				var resolved *carddavrecord.Conflict
				resolved, err = st.ResolveCardDAVConflictRemoteContext(t.Context(), CardDAVConflictRemoteResolution{
					ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision, RemoteTombstone: true,
				})
				require.NoError(t, err)
				assert.Equal(t, carddavrecord.ConflictResolved, resolved.Status)
			case "publish":
				_, err = st.PrepareCardDAVPublicationContext(t.Context(), CardDAVPublicationPlan{
					PersonID: person.ID, Desired: true, AddressBookID: book.ID,
					Href: book.CanonicalURL + "alice.vcf", LocalHash: snapshot.Fingerprint,
					OutgoingBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"), OutgoingSemanticHash: "alice",
				})
			}
			require.True(t, committed)
			require.NoError(t, err)
		})
	}
}

func TestCardDAVSyncRunRetriesWriterLock(t *testing.T) {
	st, writer, _, account, _ := cardDAVPublicationStores(t)
	st.DB().SetMaxOpenConns(1)
	_, err := st.DB().ExecContext(t.Context(), "PRAGMA busy_timeout = 0")
	require.NoError(t, err)
	blocker, err := writer.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(t.Context(), "UPDATE carddav_accounts SET username = username")
	require.NoError(t, err)

	// Hold the writer lock through the first insert, then let the retry proceed.
	rebind := st.db.rebind
	defer func() { st.db.rebind = rebind }()
	attempts := 0
	st.db.rebind = func(query string) string {
		if strings.HasPrefix(query, "INSERT INTO carddav_sync_runs") {
			attempts++
			if attempts == 2 {
				require.NoError(t, blocker.Rollback())
			}
		}
		return rebind(query)
	}
	run, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{
		AccountID: account.ID, Trigger: carddavrepo.SyncTriggerScheduled,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, account.ID, run.AccountID)
}

func cardDAVDeletionConflict(t *testing.T, st *Store, account *carddavrecord.Account, book carddavrecord.AddressBook) *carddavrecord.Conflict {
	t.Helper()
	card := carddavrecord.RemoteResource{
		Href: book.CanonicalURL + "bob.vcf", RemoteUID: "bob", RemoteETag: `"one"`, SemanticHash: "bob",
		RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:bob\r\nFN:Bob\r\nEND:VCARD\r\n"), DisplayName: "Bob",
	}
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{card},
	})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(t, err)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: card.Href, ExpectedMappingRevision: mapping.MappingRevision,
		BaseLocalHash: mapping.LocalHash, LocalHash: mapping.LocalHash, LocalBody: card.RemoteBody,
		BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag, RemoteTombstone: true,
	})
	require.NoError(t, err)
	return conflict
}
