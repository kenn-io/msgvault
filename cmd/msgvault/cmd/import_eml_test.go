package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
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
	buildCacheBeforeMessagesExportHook = func() error { return cacheSentinel }
	t.Cleanup(func() { buildCacheBeforeMessagesExportHook = nil })

	cmd := newImportRawDirectoryCommand("eml", func(ctx context.Context, st *store.Store, root string, opts importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
		opts.MaxMessageBytes = 1
		return importer.ImportEMLDir(ctx, st, root, opts)
	})
	cmd.SetContext(testCtx)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--identifier", "archive@example.com",
		filepath.Join(dataDir, "MailMate"),
	})
	err = cmd.Execute()

	require.ErrorContains(err, "forced legacy identity migration failure")
	require.Contains(output.String(), filepath.Join(mailbox, "message.eml")+": message exceeds 1-byte limit")
	require.ErrorIs(err, cacheSentinel,
		"cache refresh must still run after post-import migrations fail")
}

func TestImportMaildirCommandShowsFailures(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	dataDir := t.TempDir()
	testCfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, testCfg)
	root := filepath.Join(dataDir, "mail")
	email.Maildir(t, root)
	message := filepath.Join(root, "new", "message")
	require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
	cmd := newImportRawDirectoryCommand("maildir", func(ctx context.Context, st *store.Store, root string, opts importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
		opts.MaxMessageBytes = 1
		return importer.ImportMaildir(ctx, st, root, opts)
	})
	cmd.SetContext(testCtx)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--identifier", "user@example.com", root})
	err := cmd.Execute()
	require.ErrorContains(t, err, "import completed with 1 errors")
	assert.Contains(t, output.String(), "Messages: 0 added, 0 updated, 0 skipped, 1 error(s)")
	assert.Contains(t, output.String(), "Not imported:\n  "+message+": message exceeds 1-byte limit\n")
}

func TestImportEMLCommandShowsInterruptedSummary(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	testCfg := lifecycleTestConfig(t.TempDir())
	cmd := newImportRawDirectoryCommand("eml", func(context.Context, *store.Store, string, importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
		return &importer.EMLImportSummary{Errors: 1, Failures: []string{"/mail/message.eml: read failed"}}, context.Canceled
	})
	cmd.SetContext(withStoreResolverConfig(t, testCfg))
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--identifier", "user@example.com", t.TempDir()})
	err := cmd.Execute()
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, output.String(), "Messages: 0 added, 0 updated, 0 skipped, 1 error(s)")
	assert.Contains(t, output.String(), "Not imported:\n  /mail/message.eml: read failed\n")

	root := t.TempDir()
	for _, name := range []string{"A", "B"} {
		dir := filepath.Join(root, name+".mailbox")
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message.eml"), []byte("Subject: test\r\n\r\nbody"), 0600))
	}
	cmd = newImportRawDirectoryCommand("eml", func(ctx context.Context, st *store.Store, root string, opts importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
		_, err := st.DB().ExecContext(ctx, `CREATE TRIGGER reject_label BEFORE INSERT ON labels WHEN NEW.name = 'B' BEGIN SELECT RAISE(FAIL, 'label rejected'); END`)
		require.NoError(t, err)
		opts.MaxMessageBytes = 1
		return importer.ImportEMLDir(ctx, st, root, opts)
	})
	cmd.SetContext(withStoreResolverConfig(t, lifecycleTestConfig(t.TempDir())))
	output.Reset()
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--identifier", "user@example.com", root})
	err = cmd.Execute()
	require.ErrorContains(t, err, "label rejected")
	assert.Contains(t, output.String(), "Not imported:\n  "+filepath.Join(root, "A.mailbox", "message.eml")+": message exceeds 1-byte limit\n")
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
