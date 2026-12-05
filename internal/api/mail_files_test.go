package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListMailFiles(t *testing.T) {
	downloads := filepath.Join(t.TempDir(), "Downloads[2026]")
	for path, contents := range map[string]string{
		"a.MBOX": "abc", "b.pst": "abcde", "c.txt": "x",
		"Takeout/Mail/x.mbox": "x", "Takeout (1)/Mail/x.mbox": "xx", "Takeout/Mail/Deep/y.mbox": "x",
	} {
		path = filepath.Join(downloads, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(downloads, "y.mbox"), 0o700))
	files, err := listMailFiles(downloads)
	require.NoError(t, err)
	assert.Equal(t, []mailFile{
		{Name: filepath.Join("Takeout (1)", "Mail", "x.mbox"), Path: filepath.Join(downloads, "Takeout (1)", "Mail", "x.mbox"), SizeBytes: 2},
		{Name: filepath.Join("Takeout", "Mail", "x.mbox"), Path: filepath.Join(downloads, "Takeout", "Mail", "x.mbox"), SizeBytes: 1},
		{Name: "a.MBOX", Path: filepath.Join(downloads, "a.MBOX"), SizeBytes: 3},
		{Name: "b.pst", Path: filepath.Join(downloads, "b.pst"), SizeBytes: 5},
	}, files)
	files, err = listMailFiles(filepath.Join(downloads, "missing"))
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestListMailFilesReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	response := httptest.NewRecorder()
	writeMailFiles(response, path)
	assert.Equal(t, http.StatusInternalServerError, response.Code)
	assert.Contains(t, response.Body.String(), "Msgvault can't read Downloads")
}

func TestListMailFilesSkipsUnreadableCandidates(t *testing.T) {
	downloads := t.TempDir()
	good := filepath.Join(downloads, "good.mbox")
	require.NoError(t, os.WriteFile(good, []byte("mail"), 0o600))
	t.Run("unreadable folder", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permissions unavailable")
		}
		mail := filepath.Join(downloads, "Takeout", "Mail")
		require.NoError(t, os.MkdirAll(mail, 0o700))
		require.NoError(t, os.Chmod(mail, 0))
		t.Cleanup(func() { _ = os.Chmod(mail, 0o700) })
		files, err := listMailFiles(downloads)
		require.NoError(t, err)
		assert.Equal(t, []mailFile{{Name: "good.mbox", Path: good, SizeBytes: 4}}, files)
	})

	t.Run("unreadable file", func(t *testing.T) {
		loop := filepath.Join(downloads, "loop.pst")
		if err := os.Symlink(loop, loop); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		files, err := listMailFiles(downloads)
		require.NoError(t, err)
		assert.Equal(t, []mailFile{{Name: "good.mbox", Path: good, SizeBytes: 4}}, files)
	})
}

func TestListMailFilesSymlinks(t *testing.T) {
	downloads := t.TempDir()
	target := filepath.Join(t.TempDir(), "mail")
	require.NoError(t, os.WriteFile(target, []byte("mail"), 0o600))
	if err := os.Symlink(target, filepath.Join(downloads, "linked.mbox")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(downloads, "missing"), filepath.Join(downloads, "broken.pst")))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(downloads, "directory.mbox")))
	files, err := listMailFiles(downloads)
	require.NoError(t, err)
	assert.Equal(t, []mailFile{{Name: "linked.mbox", Path: filepath.Join(downloads, "linked.mbox"), SizeBytes: 4}}, files)
}

func TestListMailFilesPermission(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions unavailable")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := listMailFiles(dir)
	assert.Error(t, err)
}
