package store_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.OpenContext(t.Context(), tc.dsn)
			require.Error(t, err)
			assert.Nil(t, st)
			assert.NotContains(t, err.Error(), "supersecret")
			entries, readErr := os.ReadDir(dir)
			require.NoError(t, readErr)
			assert.Empty(t, entries, "rejected DSN must not create any SQLite file")
		})
	}
}

func TestOpenQuestionMarkFolderIsolatesDatabases(t *testing.T) {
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
}
