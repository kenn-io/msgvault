package cmd

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const whatsappIdentityTestPhone = "+15555550100"

func TestImportWhatsAppConfirmsDefaultIdentityWithRecoverableErrors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	fixture := createWhatsAppIdentityFixture(t, true, false)
	// Repeating the import must not add a second identity.
	for _, added := range []int{1, 0} {
		output, stderr, err := f.run(t.Context(), "import-whatsapp", "--phone="+whatsappIdentityTestPhone, fixture)
		require.NoError(err, stderr)
		assert.Contains(output, "Errors:         1")
		if added == 1 {
			assert.Contains(output, "Confirmed identity "+whatsappIdentityTestPhone)
			assert.Contains(output, "Messages:       3 processed, 1 added, 0 updated, 2 skipped")
		}
		identities, err := f.store.ListAccountIdentities(f.source(t, "whatsapp", whatsappIdentityTestPhone).ID)
		require.NoError(err)
		require.Len(identities, 1)
		assert.Equal(whatsappIdentityTestPhone, identities[0].Address)
		assert.Equal("phone-e164", identities[0].SourceSignal)
	}
}

func TestImportWhatsAppDoesNotConfirmIdentityWithNoDefaultIdentity(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, err := f.run(t.Context(), "import-whatsapp", "--phone="+whatsappIdentityTestPhone, "--no-default-identity", createWhatsAppIdentityFixture(t, true, false))
	require.NoError(t, err, stderr)
	assert.Zero(t, f.count(t, "account_identities"))
	assert.Equal(t, 1, f.count(t, "sources"))
}

func TestImportWhatsAppDoesNotConfirmIdentityOnHardError(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-whatsapp", "--phone="+whatsappIdentityTestPhone, createWhatsAppIdentityFixture(t, false, true))
	require.ErrorContains(t, err, "import failed")
	assert.Zero(t, f.count(t, "account_identities"))
	assert.Equal(t, 1, f.count(t, "sources"))
}

func TestImportWhatsAppDoesNotCreateSourceForUnknownDatabase(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-whatsapp", "--phone="+whatsappIdentityTestPhone, createWhatsAppUnknownDatabaseFixture(t))
	require.ErrorContains(t, err, "import failed")
	assert.Zero(t, f.count(t, "sources"))
}

func createWhatsAppIdentityFixture(t *testing.T, recoverable, hardError bool, times ...time.Time) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE ZWACHATSESSION (
			Z_PK INTEGER PRIMARY KEY,
			ZCONTACTJID TEXT,
			ZPARTNERNAME TEXT,
			ZSESSIONTYPE INTEGER,
			ZLASTMESSAGEDATE TIMESTAMP
		);
		CREATE TABLE ZWAMESSAGE (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZGROUPMEMBER INTEGER,
			ZSTANZAID TEXT,
			ZISFROMME INTEGER,
			ZMESSAGEDATE TIMESTAMP,
			ZTEXT TEXT,
			ZMESSAGETYPE INTEGER,
			ZFROMJID TEXT
		);
		INSERT INTO ZWACHATSESSION VALUES
			(1, '15555550101@s.whatsapp.net', 'Test Contact', 0, 700000003);
		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'unique-message', 0, 700000000, 'imported text', 0,
			 '15555550101@s.whatsapp.net');
	`)
	require.NoError(t, err)
	if !hardError {
		_, err = db.ExecContext(t.Context(), `
			CREATE TABLE ZWAGROUPMEMBER (
				Z_PK INTEGER PRIMARY KEY,
				ZCHATSESSION INTEGER,
				ZMEMBERJID TEXT,
				ZCONTACTNAME TEXT,
				ZFIRSTNAME TEXT,
				ZISADMIN INTEGER
			);
		`)
		require.NoError(t, err)
		if recoverable {
			_, err = db.ExecContext(t.Context(), `
				INSERT INTO ZWAMESSAGE VALUES
					(2, 1, NULL, 'duplicate-message', 0, 700000001, 'duplicate one', 0,
					 '15555550101@s.whatsapp.net'),
					(3, 1, NULL, 'duplicate-message', 0, 700000002, 'duplicate two', 0,
					 '15555550101@s.whatsapp.net');
			`)
			require.NoError(t, err)
		}
	}
	if len(times) > 0 {
		_, err = db.ExecContext(t.Context(), `DELETE FROM ZWAMESSAGE`)
		require.NoError(t, err)
		for i, at := range times {
			_, err = db.ExecContext(t.Context(), `INSERT INTO ZWAMESSAGE VALUES (?, 1, NULL, ?, 0, ?, 'synthetic message', 0, '15555550101@s.whatsapp.net')`, i+1, fmt.Sprintf("message-%d", i), at.Unix()-978307200)
			require.NoError(t, err)
		}
	}
	require.NoError(t, db.Close())
	return path
}

func createWhatsAppUnknownDatabaseFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unknown.sqlite")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "CREATE TABLE unrelated (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}
