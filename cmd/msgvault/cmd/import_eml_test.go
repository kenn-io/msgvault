package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportEMLCommandRequiresIdentifier(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cmd := newImportEMLCommand()
	cmd.SetContext(testInvocationContext(t.Context(), config.NewDefaultConfig(), invocationOptions{}))
	cmd.SetArgs([]string{t.TempDir()})

	err := cmd.Execute()

	assert.ErrorContains(t, err, "--identifier is required")
}

func TestImportEMLCommandRequiresMailboxRoot(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cmd := newImportEMLCommand()
	cmd.SetArgs([]string{"--identifier", "alice@example.com"})

	err := cmd.Execute()

	assert.ErrorContains(t, err, "requires exactly 1 arg")
}

func TestImportEMLCommandRefreshesCacheAfterPostMigrationFailure(t *testing.T) {
	useRealCacheRebuild(t)
	require := require.New(t)
	dataDir := t.TempDir()
	testCfg := lifecycleTestConfig(dataDir)
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_legacy_identity
		BEFORE INSERT ON account_identities
		WHEN NEW.source_signal = 'config_migration'
		BEGIN
			SELECT RAISE(ABORT, 'forced legacy identity migration failure');
		END`)
	require.NoError(err)
	require.NoError(st.Close())

	mailbox := filepath.Join(dataDir, "MailMate", "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	require.NoError(os.WriteFile(
		filepath.Join(mailbox, "message.eml"),
		[]byte("From: Alice <alice@example.com>\r\nSubject: test\r\n\r\nbody"),
		0o600,
	))

	cacheSentinel := errors.New("EML cache refresh sentinel")
	cachebuild.BuildCacheBeforeMessagesExportHook = func() error { return cacheSentinel }
	t.Cleanup(func() { cachebuild.BuildCacheBeforeMessagesExportHook = nil })

	cmd := newImportEMLCommand()
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--identifier", "archive@example.com",
		filepath.Join(dataDir, "MailMate"),
	})
	err = cmd.Execute()

	require.ErrorContains(err, "forced legacy identity migration failure")
	require.ErrorIs(err, cacheSentinel,
		"cache refresh must still run after post-import migrations fail")
}

func TestRunEMLPostImportMigrationsConfirmsIdentityAfterHardErrors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	testCfg := lifecycleTestConfig(t.TempDir())
	testCfg.Identity.Addresses = []string{"legacy@example.com"}
	testCtx := withStoreResolverConfig(t, testCfg)

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	src, err := st.GetOrCreateSource("eml", "archive@example.com")
	require.NoError(err, "create source")

	err = runEMLPostImportMigrations(t.Context(), io.Discard, st, &importer.EMLImportSummary{
		SourceID:   src.ID,
		HardErrors: true,
	}, importEMLFlags{
		identifier: "archive@example.com",
		sourceType: "eml",
	}, invocationFromContext(testCtx))
	require.NoError(err, "post-import migrations")

	identities, err := st.ListAccountIdentities(src.ID)
	require.NoError(err, "list account identities")
	require.Len(identities, 2, "hard-error migration must retain the source identity")
	assert.Equal("archive@example.com", identities[0].Address, "default identity")
	assert.Equal("account-identifier", identities[0].SourceSignal, "default identity signal")
	assert.Equal("legacy@example.com", identities[1].Address, "migrated identity")
}

func TestRunEMLPostImportMigrationsSkipsDefaultIdentityForNonEmailSource(t *testing.T) {
	require := require.New(t)
	testCfg := lifecycleTestConfig(t.TempDir())
	testCtx := withStoreResolverConfig(t, testCfg)
	_ = testCtx

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	src, err := st.GetOrCreateSource("whatsapp", "+15550001111")
	require.NoError(err, "create source")

	err = runEMLPostImportMigrations(t.Context(), io.Discard, st, &importer.EMLImportSummary{
		SourceID: src.ID,
	}, importEMLFlags{
		identifier: "+15550001111",
		sourceType: "whatsapp",
	}, invocationFromContext(testCtx))
	require.NoError(err, "post-import migrations")

	identities, err := st.ListAccountIdentities(src.ID)
	require.NoError(err, "list account identities")
	assert.Empty(t, identities, "non-email source must not gain an email identity")
}

func TestPrintNotImportedListsThreeFilesUnderRoot(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("eml", "me@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "import-eml")
	require.NoError(t, err)
	root := t.TempDir()
	for _, item := range []struct{ path, kind string }{
		{filepath.Join(root, "Inbox.mailbox", "a.eml"), "directory_read_error"},
		{filepath.Join(root, "Inbox.mailbox", "b.eml"), "directory_too_large+remote_image"},
		{filepath.Join(root, "Sent.mailbox", "c.eml"), "directory_attachment_remote_image"},
		{filepath.Join(root, "Sent.mailbox", "d.eml"), "directory_read_error"},
		{filepath.Join(t.TempDir(), "other.eml"), "directory_read_error"},
	} {
		require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: item.path, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: item.kind}))
	}
	var out strings.Builder

	require.NoError(t, printNotImported(t.Context(), &out, st, source.ID, root))

	assert.Equal(t, "Not imported:\n"+
		"  "+filepath.Join("Inbox.mailbox", "a.eml")+": couldn't read the file\n"+
		"  "+filepath.Join("Inbox.mailbox", "b.eml")+": over the size limit\n"+
		"  "+filepath.Join("Sent.mailbox", "c.eml")+": missing attachments and images\n"+
		"  and 1 more\n", out.String())
}
