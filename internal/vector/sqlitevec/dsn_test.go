//go:build sqlite_vec

package sqlitevec

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenIsolatesQuestionMarkFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows forbids '?' in directory names")
	}
	base := t.TempDir()
	aliceDir := filepath.Join(base, "mail? alice")
	bobDir := filepath.Join(base, "mail? bob")
	require.NoError(t, os.MkdirAll(aliceDir, 0o700))
	require.NoError(t, os.MkdirAll(bobDir, 0o700))

	alicePath := filepath.Join(aliceDir, "vectors.db")
	bobPath := filepath.Join(bobDir, "vectors.db")

	alice, err := Open(t.Context(), Options{Path: alicePath, Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = alice.Close() })
	_, err = alice.CreateGeneration(t.Context(), "test-model", 4, "fp-1")
	require.NoError(t, err)

	bob, err := Open(t.Context(), Options{Path: bobPath, Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bob.Close() })

	assert.FileExists(t, alicePath)
	assert.FileExists(t, bobPath)
	assert.NoFileExists(t, filepath.Join(base, "mail"))

	aliceGen, err := alice.BuildingGeneration(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, aliceGen)

	bobGen, err := bob.BuildingGeneration(t.Context())
	require.NoError(t, err)
	assert.Nil(t, bobGen, "bob's vectors.db must not see alice's generation")
}
