package cmd

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// lendEmptyArchive returns an empty SQLite archive that an earlier test may have
// used. A test that leaves work running, such as a daemon, must not call it,
// because that work could write into the next test's archive.
func lendEmptyArchive(t *testing.T) *store.Store {
	t.Helper()
	return testutil.NewReusedSQLiteTestStore(t)
}

// lendTestArchive is lendEmptyArchive for tests that also run on PostgreSQL.
func lendTestArchive(t *testing.T) *store.Store {
	t.Helper()
	if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		return testutil.NewTestStore(t)
	}
	return lendEmptyArchive(t)
}
