package store_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/subsetcopy"
)

func TestOpenRejectsUnsupportedAndMalformedDSNsWithoutCreatingFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{name: "mysql url", dsn: "mysql://alice:supersecret@127.0.0.1:3306/mail"},
		{name: "malformed password dsn", dsn: "notakeyword password=supersecret"},
		{name: "invalid postgres port with password", dsn: "port = invalid password = supersecret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.OpenContext(t.Context(), tc.dsn)
			require.Error(t, err)
			assert.Nil(t, st)
			assert.NotContains(t, err.Error(), "supersecret")

			ro, roErr := store.OpenReadOnlyContext(t.Context(), tc.dsn)
			require.Error(t, roErr)
			assert.Nil(t, ro)
			assert.NotContains(t, roErr.Error(), "supersecret")

			entries, readErr := os.ReadDir(dir)
			require.NoError(t, readErr)
			assert.Empty(t, entries, "rejected DSN must not create any SQLite file")
		})
	}
}

func TestOpenSQLiteOptionsDoNotBecomeFilenames(t *testing.T) {
	base := t.TempDir()
	locDB := filepath.Join(base, "mail.db")
	st, err := store.OpenContext(t.Context(), locDB+"?_loc=Europe/Paris")
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	assert.FileExists(t, locDB)
	assert.NoFileExists(t, locDB+"?_loc=Europe/Paris")

	if runtime.GOOS != "windows" {
		qDir := filepath.Join(base, "mail? alice")
		qDB := filepath.Join(qDir, "archive.db")
		qStore, err := store.OpenContext(t.Context(), qDB+"?_busy_timeout=1200")
		require.NoError(t, err)
		t.Cleanup(func() { _ = qStore.Close() })
		assert.FileExists(t, qDB)
		assert.NoFileExists(t, qDB+"?_busy_timeout=1200")
	}
}

func TestOpenQuestionMarkFolderIsolatesDatabases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows forbids '?' in directory names")
	}
	base := t.TempDir()
	aliceDir := filepath.Join(base, "mail? alice")
	bobDir := filepath.Join(base, "mail? bob")
	aliceDB := filepath.Join(aliceDir, "msgvault.db")
	bobDB := filepath.Join(bobDir, "msgvault.db")

	alice, err := store.OpenContext(t.Context(), aliceDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = alice.Close() })
	require.NoError(t, alice.InitSchema())
	_, err = alice.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err)

	bob, err := store.OpenContext(t.Context(), bobDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bob.Close() })
	require.NoError(t, bob.InitSchema())

	// Each database must live inside its own folder; no sibling "mail" file may exist.
	assert.FileExists(t, aliceDB)
	assert.FileExists(t, bobDB)
	assert.NoFileExists(t, filepath.Join(base, "mail"))

	bobSources, err := bob.ListSources("")
	require.NoError(t, err)
	assert.Empty(t, bobSources, "bob's archive must not see alice's sources")

	// CopySubset to a destination directory containing '?' must stay inside that folder.
	subsetDir := filepath.Join(base, "subset? one")
	_, err = store.CopySubsetWithOptions(t.Context(), aliceDB, subsetDir, 10, subsetcopy.Options{})
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(subsetDir, "msgvault.db"))
	assert.NoFileExists(t, filepath.Join(base, "subset"))
}
