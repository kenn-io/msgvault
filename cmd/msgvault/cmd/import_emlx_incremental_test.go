package cmd

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportEmlxCacheFailurePreservesSuccessfulImport(t *testing.T) {
	useRealCacheRebuild(t)
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			requirements.NoError(err)
			mail := filepath.Join(home, "Mail")
			const guid = "11111111-2222-3333-4444-555555555555"
			account := filepath.Join(mail, "V10", guid)
			raw := email.NewMessage().From("sender@example.test").To("owner@example.test").
				Header("Message-ID", "<cache-cli@example.test>").Body("cachepersistedneedle").Bytes()
			emlxBudgetWriteFile(t, filepath.Join(account, "Inbox.mbox"), "1.emlx", raw)
			sentinel := errors.New("synthetic cache failure")
			cachebuild.BuildCacheBeforeMessagesExportHook = func() error { return sentinel }
			t.Cleanup(func() { cachebuild.BuildCacheBeforeMessagesExportHook = nil })
			run := emlxBudgetCommand(t, home)
			args := []string{account, "--identifier", "owner@example.test"}
			if mode == "auto" {
				args = []string{mail, "--accounts-db", emlxBudgetAccountsDB(t, home, guid)}
			}
			_, err = run(args...)
			requirements.ErrorIs(err, sentinel)
			assertions.Contains(err.Error(), "import completed successfully")
			assertions.Contains(err.Error(), "refresh analytics cache")
			st, err := store.Open(filepath.Join(home, "msgvault.db"))
			requirements.NoError(err)
			t.Cleanup(func() { requirements.NoError(st.Close()) })
			var count int
			requirements.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'cachepersistedneedle'`).Scan(&count))
			assertions.Equal(1, count, "cache failure must leave the imported message searchable")
		})
	}
}

func TestImportEmlxFailureDoesNotClaimSuccess(t *testing.T) {
	useRealCacheRebuild(t)
	home := t.TempDir()
	sentinel := errors.New("synthetic cache failure")
	cachebuild.BuildCacheBeforeMessagesExportHook = func() error { return sentinel }
	t.Cleanup(func() { cachebuild.BuildCacheBeforeMessagesExportHook = nil })
	run := emlxBudgetCommand(t, home)
	_, err := run(filepath.Join(home, "missing"), "--identifier", "owner@example.test")
	require.ErrorIs(t, err, sentinel)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.NotContains(t, err.Error(), "import completed successfully")
}

// --full-reconcile must reach the importer in both account modes: a plain
// rerun trusts the receipt, while reconciliation repairs a removed search row.
func TestImportEmlxCommandFullReconcileRepairsSearch(t *testing.T) {
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			r, a := require.New(t), assert.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			r.NoError(err)
			mail := filepath.Join(home, "Mail")
			const guid = "11111111-2222-3333-4444-555555555555"
			account := filepath.Join(mail, "V10", guid)
			raw := email.NewMessage().From("sender@example.test").To("owner@example.test").
				Header("Message-ID", "<reconcile-cli@example.test>").Body("reconcilecommandneedle").Bytes()
			emlxBudgetWriteFile(t, filepath.Join(account, "Inbox.mbox"), "1.emlx", raw)
			run := emlxBudgetCommand(t, home)
			args := []string{account, "--identifier", "owner@example.test"}
			if mode == "auto" {
				args = []string{mail, "--accounts-db", emlxBudgetAccountsDB(t, home, guid)}
			}
			indexed := func() int {
				t.Helper()
				st, err := store.Open(filepath.Join(home, "msgvault.db"))
				r.NoError(err)
				defer func() { r.NoError(st.Close()) }()
				var n int
				r.NoError(st.DB().QueryRowContext(
					t.Context(),
					`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'reconcilecommandneedle'`).Scan(&n))
				return n
			}

			_, err = run(args...)
			r.NoError(err)
			r.Equal(1, indexed())
			st, err := store.Open(filepath.Join(home, "msgvault.db"))
			r.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages_fts`)
			r.NoError(err)
			r.NoError(st.Close())

			_, err = run(args...)
			r.NoError(err)
			a.Zero(indexed(), "a plain rerun trusts the completed receipt")
			_, err = run(append(args, "--full-reconcile")...)
			r.NoError(err)
			a.Equal(1, indexed(), "--full-reconcile repairs the search entry")
		})
	}
}

func TestImportEmlxNoBuildCacheSkipsCacheRefresh(t *testing.T) {
	useRealCacheRebuild(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	account := filepath.Join(home, "Mail", "V10", "11111111-2222-3333-4444-555555555555")
	raw := email.NewMessage().From("sender@example.test").To("owner@example.test").
		Header("Message-ID", "<no-cache-emlx@example.test>").Body("skipcacheemlx").Bytes()
	emlxBudgetWriteFile(t, filepath.Join(account, "Inbox.mbox"), "1.emlx", raw)

	run := emlxBudgetCommand(t, home)
	_, err = run(account, "--identifier", "owner@example.test", "--no-build-cache")
	require.NoError(t, err)

	readiness, err := cachepub.InspectCacheReadiness(filepath.Join(home, "analytics"))
	require.NoError(t, err)
	assert.Equal(t, cachepub.CacheAbsent, readiness, "--no-build-cache must skip creating the analytics cache")

	st, err := store.Open(filepath.Join(home, "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportEmlxFileErrors(t *testing.T) {
	for _, mode := range []string{"manual", "auto", "resume"} {
		t.Run(mode, func(t *testing.T) {
			r, a := require.New(t), assert.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			r.NoError(err)
			mail := filepath.Join(home, "Mail")
			const guid = "11111111-2222-3333-4444-555555555555"
			account := filepath.Join(mail, "V10", guid)
			mbox := filepath.Join(account, "Inbox.mbox")
			emlxBudgetWriteFile(t, mbox, "1.emlx", email.NewMessage().Subject("First").Body("Good").Bytes())
			bad := filepath.Join(mbox, "Messages", "2.emlx")
			r.NoError(os.WriteFile(bad, nil, 0600))
			run := emlxBudgetCommand(t, home)
			args := []string{account, "--identifier", "owner@example.test"}
			if mode == "auto" {
				args = []string{mail, "--accounts-db", emlxBudgetAccountsDB(t, home, guid)}
			}
			db := filepath.Join(home, "msgvault.db")
			interrupt := func() {
				t.Helper()
				st, err := store.Open(db)
				r.NoError(err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				summary, err := importer.ImportEmlxDir(ctx, st, account, importer.EmlxImportOptions{
					Identifier: "owner@example.test", Logger: slog.New(&cancelOnLogMessageHandler{
						Handler: slog.DiscardHandler, message: "EMLX file remains pending", cancel: cancel,
					}),
				})
				r.ErrorIs(err, context.Canceled)
				r.Equal(int64(1), summary.Errors)
				r.NoError(st.Close())
			}
			if mode == "resume" {
				r.NoError(testutil.NewSQLiteTestStoreAt(t, db).Close())
				interrupt()
			}
			check := func(count int, failures int64) {
				t.Helper()
				st, err := store.Open(db)
				r.NoError(err)
				defer func() { r.NoError(st.Close()) }()
				var archived int
				r.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&archived))
				a.Equal(count, archived)
				src, err := st.GetSourceByIdentifier(t.Context(), "owner@example.test")
				r.NoError(err)
				latest, err := st.GetLatestSyncContext(t.Context(), src.ID, 0)
				r.NoError(err)
				a.Equal(failures, latest.ErrorsCount)
				items, err := st.ListSyncRunItemsContext(t.Context(), latest.ID, "error", 10)
				r.NoError(err)
				r.Len(items, int(failures))
				if failures > 0 {
					a.Equal(bad, items[0].SourceMessageID)
					a.Equal(filepath.Join("Inbox.mbox", "Messages", "2.emlx")+": empty file", items[0].ErrorMessage)
				}
				unresolved, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
				r.NoError(err)
				a.Empty(unresolved)
			}
			_, err = run(args...)
			a.ErrorContains(err, "import completed with 1 errors")
			check(1, 1)
			if mode == "resume" {
				interrupt()
			}
			emlxBudgetWriteFile(t, mbox, "2.emlx", email.NewMessage().Subject("Second").Body("Fixed").Bytes())
			_, err = run(args...)
			r.NoError(err)
			check(2, 0)
		})
	}
}
