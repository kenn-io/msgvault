package fileutil

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenRegularInDir(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "export")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "files"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "files", "photo.jpg"), []byte("photo"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "secret.txt"), []byte("secret"), 0o600))
	for link, target := range map[string]string{
		"inside": "files", "absolute": filepath.Join(dir, "files"), "outside": "..", "secret.jpg": filepath.Join(parent, "secret.txt"),
		"files/dangling": "no-such-file.jpg",
		"files/self":     ".", "files/back": "../files",
		"files/missing-parent": "missing/..", "files/photo-parent": "photo.jpg/..",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skipf("symbolic links are not available: %v", err)
		}
	}
	for _, name := range []string{"files/photo.jpg", "inside/photo.jpg", "absolute/photo.jpg"} {
		file, info, err := OpenRegularInDir(dir, name)
		require.NoError(t, err, name)
		content, err := io.ReadAll(file)
		require.NoError(t, err)
		require.NoError(t, file.Close())
		assert.Equal(t, "photo", string(content))
		assert.EqualValues(t, 5, info.Size())
	}
	for _, name := range []string{"outside/secret.txt", "secret.jpg", "../secret.txt", "absolute/../../secret.txt"} {
		_, _, err := OpenRegularInDir(dir, name)
		require.Error(t, err, name)
		require.NotErrorIs(t, err, os.ErrNotExist, name)
	}
	t.Chdir(parent)
	file, _, err := OpenRegularInDir("export", "absolute/photo.jpg")
	require.NoError(t, err, "a relative folder with an absolute link")
	require.NoError(t, file.Close())
	for _, name := range []string{"files", "files/self", "files/back"} {
		_, _, err := OpenRegularInDir(dir, name)
		require.ErrorIs(t, err, ErrNotRegularFile, name)
	}
	for _, name := range []string{"files/missing-parent", "files/photo-parent"} {
		_, _, err := OpenRegularInDir(dir, name)
		require.Error(t, err, name)
		if runtime.GOOS == "windows" {
			require.ErrorIs(t, err, ErrNotRegularFile, name)
		}
	}
	_, _, err = OpenRegularInDir(dir, "files/dangling")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotErrorIs(t, err, ErrNotRegularFile)
	_, _, err = OpenRegularInDir(dir, "files/other.jpg")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestStatInRootFSOwnFolder(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "d"), 0700))
	if err := os.Symlink(".", filepath.Join(dir, "d", "self")); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })

	fsys, ok := root.FS().(fs.StatFS)
	require.True(t, ok)
	info, err := StatInRoot(fsys, "d/self")
	if runtime.GOOS == "windows" && err != nil {
		require.ErrorIs(t, err, ErrNotRegularFile)
		return
	}
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}
