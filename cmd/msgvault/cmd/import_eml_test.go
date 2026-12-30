package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
)

const syntheticEML = "From: Alice <alice@example.com>\r\nSubject: test\r\n\r\nbody"

func TestImportEMLCommandRequiresIdentifier(t *testing.T) {
	cmd := newImportEMLCommand(forwardImport)
	cmd.SetArgs([]string{t.TempDir()})
	assert.ErrorContains(t, cmd.Execute(), "--identifier is required")
}

func TestImportEMLCommandRequiresMailboxRoot(t *testing.T) {
	cmd := newImportEMLCommand(forwardImport)
	cmd.SetArgs([]string{"--identifier", "alice@example.com"})
	assert.ErrorContains(t, cmd.Execute(), "requires exactly 1 arg")
}

func TestImportEMLCommandRefreshesCacheAfterPostMigrationFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject a migration failure")
	require := require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	_, err := f.store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_legacy_identity
		BEFORE INSERT ON account_identities
		WHEN NEW.source_signal = 'config_migration'
		BEGIN
			SELECT RAISE(ABORT, 'forced legacy identity migration failure');
		END`)
	require.NoError(err)
	cacheSentinel := errors.New("EML cache refresh sentinel")
	buildCacheAfterDaemonImport = func(context.Context, buildCacheMode, func(api.CLICacheBuildEvent) error) error { return cacheSentinel }
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "Inbox.mailbox/message.eml", []byte(syntheticEML))
	_, _, err = f.run(t.Context(), "import-eml", "--identifier=archive@example.com", dir)
	require.ErrorContains(err, "forced legacy identity migration failure")
	require.ErrorContains(err, cacheSentinel.Error(), "cache refresh must still run after post-import migrations fail")
}

// Migrated legacy identities must not suppress the source's own identifier, and
// a source that is not email gains no email identity.
func TestImportEMLConfirmsOwnerBeforeLegacyIdentities(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "Inbox.mailbox/message.eml", []byte(syntheticEML))
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	_, stderr, err := f.run(t.Context(), "import-eml", "--identifier=archive@example.com", dir)
	require.NoError(err, stderr)
	identities, err := f.store.ListAccountIdentities(f.source(t, "eml", "archive@example.com").ID)
	require.NoError(err)
	require.Len(identities, 2)
	require.Equal("archive@example.com", identities[0].Address)
	require.Equal("account-identifier", identities[0].SourceSignal)
	require.Equal("legacy@example.com", identities[1].Address)

	f = newDaemonImportFixture(t)
	_, stderr, err = f.run(t.Context(), "import-eml", "--identifier=+15550001111", "--source-type=whatsapp", dir)
	require.NoError(err, stderr)
	require.Zero(f.count(t, "account_identities"), "non-email source must not gain an email identity")
}
