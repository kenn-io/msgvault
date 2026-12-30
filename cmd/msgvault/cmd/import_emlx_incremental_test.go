package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportEmlxCacheFailurePreservesSuccessfulImport(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL archives have no analytics cache")
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			f := newDaemonImportFixture(t)
			args := writeEmlxAccount(t, mode, "cachepersistedneedle")
			sentinel := errors.New("synthetic cache failure")
			buildCacheAfterDaemonImport = func(context.Context, buildCacheMode, func(api.CLICacheBuildEvent) error) error { return sentinel }
			_, err := f.emlx(t)(args...)
			require.ErrorContains(err, sentinel.Error())
			require.ErrorContains(err, "import completed successfully")
			require.ErrorContains(err, "refresh analytics cache")
			_, count, err := f.store.SearchMessages("cachepersistedneedle", 0, 10)
			require.NoError(err)
			require.EqualValues(1, count, "cache failure must leave the imported message searchable")

			_, err = f.emlx(t)("--identifier=owner@example.test", filepath.Join(t.TempDir(), "missing"))
			require.ErrorContains(err, sentinel.Error())
			require.ErrorContains(err, "missing: ")
			require.NotContains(err.Error(), "import completed successfully")
		})
	}
}

// writeEmlxAccount writes one Apple Mail account and returns the arguments that
// import it by identifier or by discovery.
func writeEmlxAccount(t *testing.T, mode, body string) []string {
	t.Helper()
	home := t.TempDir()
	mail := filepath.Join(home, "Mail")
	const guid = "11111111-2222-3333-4444-555555555555"
	account := filepath.Join(mail, "V10", guid)
	raw := email.NewMessage().From("sender@example.test").To("owner@example.test").
		Header("Message-ID", "<emlx-cli@example.test>").Body(body).Bytes()
	emlxBudgetWriteFile(t, filepath.Join(account, "Inbox.mbox"), "1.emlx", raw)
	if mode == "auto" {
		return []string{"--accounts-db=" + emlxBudgetAccountsDB(t, home, guid), mail}
	}
	return []string{"--identifier=owner@example.test", account}
}

// --full-reconcile must reach the importer in both account modes: a plain
// rerun trusts the receipt, while reconciliation repairs a removed search row.
func TestImportEmlxCommandFullReconcileRepairsSearch(t *testing.T) {
	testutil.SkipIfPostgres(t, "removes rows from the SQLite search index")
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			f := newDaemonImportFixture(t)
			run, args := f.emlx(t), writeEmlxAccount(t, mode, "reconcilecommandneedle")
			indexed := func() int {
				return f.count(t, `messages_fts WHERE messages_fts MATCH 'reconcilecommandneedle'`)
			}
			_, err := run(args...)
			require.NoError(err)
			require.Equal(1, indexed())
			_, err = f.store.DB().ExecContext(t.Context(), `DELETE FROM messages_fts`)
			require.NoError(err)
			_, err = run(args...)
			require.NoError(err)
			require.Zero(indexed(), "a plain rerun trusts the completed receipt")
			_, err = run(append([]string{"--full-reconcile"}, args...)...)
			require.NoError(err)
			require.Equal(1, indexed(), "--full-reconcile repairs the search entry")
		})
	}
}

func TestImportEmlxNoBuildCacheSkipsCacheRefresh(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, err := f.emlx(t)(append([]string{"--no-build-cache"}, writeEmlxAccount(t, "manual", "skipcacheemlx")...)...)
	require.NoError(t, err)
	assert.Empty(t, f.builds)
	assert.Equal(t, 1, f.count(t, "messages"))
}

func TestImportEmlxLegacyArgumentsAndMisuse(t *testing.T) {
	f := newDaemonImportFixture(t)
	args := writeEmlxAccount(t, "manual", "legacy form")
	_, err := f.emlx(t)("owner@example.test", args[1])
	require.NoError(t, err)
	f.source(t, "apple-mail", "owner@example.test")
	_, err = f.emlx(t)("--identifier=owner@example.test", "owner@example.test", args[1])
	require.ErrorContains(t, err, "cannot use --identifier with two positional arguments")
	_, err = f.emlx(t)("--identifier=owner@example.test")
	require.ErrorContains(t, err, "--identifier requires a positional mail-dir argument")
}
