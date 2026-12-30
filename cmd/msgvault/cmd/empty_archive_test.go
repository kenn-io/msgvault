package cmd

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// lentArchive is an open, empty archive that successive tests can use. Its
// changes connection reports whether another connection committed anything.
type lentArchive struct {
	store   *store.Store
	db      *sql.DB
	changes *sql.Conn
	version int64
}

// cleanArchives holds the archives that no test has written to.
var cleanArchives []*lentArchive

// lendEmptyArchive returns an open, empty archive for a test that usually only
// reads it. An archive that is still unchanged when the test ends goes to the
// next caller, which saves loading the schema again. Tests must not change
// fields or hooks of the store. A parallel test must not call it.
func lendEmptyArchive(t *testing.T) *store.Store {
	t.Helper()
	var archive *lentArchive
	if last := len(cleanArchives) - 1; last >= 0 {
		archive, cleanArchives = cleanArchives[last], cleanArchives[:last]
	} else {
		archive = openLentArchive(t)
	}
	t.Cleanup(func() {
		if archive.dataVersion(t) == archive.version {
			cleanArchives = append(cleanArchives, archive)
			return
		}
		require.NoError(t, archive.changes.Close())
		require.NoError(t, archive.db.Close())
		require.NoError(t, archive.store.Close())
	})
	return archive.store
}

func openLentArchive(t *testing.T) *lentArchive {
	t.Helper()
	// The archive outlives this test, so it cannot use t.TempDir. TestMain
	// removes GOTMPDIR.
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "empty-archive-")
	require.NoError(t, err)
	path := filepath.Join(dir, "msgvault.db")
	emptyArchive.place(t, path)
	ctx := context.WithoutCancel(t.Context())
	archive := &lentArchive{}
	archive.store, err = store.OpenForTest(ctx, path)
	require.NoError(t, err)
	archive.db, err = sql.Open("sqlite3", path)
	require.NoError(t, err)
	archive.changes, err = archive.db.Conn(ctx)
	require.NoError(t, err)
	archive.version = archive.dataVersion(t)
	return archive
}

func (a *lentArchive) dataVersion(t *testing.T) int64 {
	t.Helper()
	var version int64
	// Cleanup runs after t.Context() is canceled.
	require.NoError(t, a.changes.QueryRowContext(context.WithoutCancel(t.Context()), `PRAGMA data_version`).Scan(&version))
	return version
}
