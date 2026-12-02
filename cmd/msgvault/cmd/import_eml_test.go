package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

func TestImportDirectoryCommandShowsFailures(t *testing.T) {
	var failures []string
	for i := range 12 {
		failures = append(failures, fmt.Sprintf("/mail/%d: failed", i))
	}
	controlFailure := "/mail/one\x1b[2J\nfile: failed"
	for _, tc := range []struct {
		name      string
		failures  []string
		importErr error
		wantErr   string
	}{
		{"hard errors", append(append([]string(nil), failures...), controlFailure), nil, "import completed with 13 errors"},
		{"canceled", failures, context.Canceled, "context canceled"},
		{"empty", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
			testCfg := lifecycleTestConfig(t.TempDir())
			cmd := newImportRawDirectoryCommand("eml", func(_ context.Context, st *store.Store, _ string, _ importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
				source, err := st.GetOrCreateSource("eml", "user@example.com")
				require.NoError(t, err)
				return &importer.EMLImportSummary{SourceID: source.ID, Errors: int64(len(tc.failures)), HardErrors: len(tc.failures) > 0, Failures: tc.failures}, tc.importErr
			})
			cmd.SetContext(withStoreResolverConfig(t, testCfg))
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--identifier", "user@example.com", t.TempDir()})
			err := cmd.Execute()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if len(tc.failures) == 0 {
				assert.NotContains(t, output.String(), "Not imported:")
			} else {
				assert.Contains(t, output.String(), "Not imported:")
				for _, failure := range tc.failures {
					if failure == controlFailure {
						assert.Contains(t, output.String(), "/mail/one file: failed")
						assert.NotContains(t, output.String(), "\x1b")
						assert.NotContains(t, output.String(), "\nfile")
					} else {
						assert.Contains(t, output.String(), failure)
					}
				}
			}
		})
	}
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
