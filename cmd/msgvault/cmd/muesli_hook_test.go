package cmd

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMuesliHookEvent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	good := `{"schemaVersion":1,"event":"meeting.completed","kind":"meeting","id":42,"completedAt":"2026-09-01T15:00:00Z"}`
	id, err := decodeMuesliHook(strings.NewReader(good))
	require.NoError(err)
	assert.Equal(int64(42), id)
	for _, body := range []string{`{}`, good + `{}`, strings.Replace(good, `"id":42`, `"id":0`, 1), strings.Replace(good, `"schemaVersion":1`, `"schemaVersion":2`, 1), strings.Replace(good, "meeting.completed", "meeting.deleted", 1), strings.Replace(good, `"completedAt":`, `"unknown":"secret","completedAt":`, 1), strings.Repeat(" ", 4097)} {
		_, err := decodeMuesliHook(strings.NewReader(body))
		require.Error(err)
		assert.NotContains(err.Error(), "secret")
	}
}

func TestMuesliHookInstallerReplacesEarlierLink(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	name := "msgvault-muesli-hook"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	hook := filepath.Join(dir, name)
	// A package upgrade removed the version an earlier install pointed at.
	require.NoError(os.Symlink(filepath.Join(t.TempDir(), "removed-version", "msgvault"), hook))
	executable, err := os.Executable()
	require.NoError(err)
	path, err := installMuesliHook(dir, executable, executable)
	require.NoError(err)
	assert.Equal(hook, path)
	installed, err := os.Stat(path)
	require.NoError(err, "the hook must resolve after reinstalling")
	running, err := os.Stat(executable)
	require.NoError(err)
	assert.True(os.SameFile(running, installed))
}

func TestMuesliHookInstallerRefusesToReplaceFile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	name := "msgvault-muesli-hook"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	hook := filepath.Join(dir, name)
	require.NoError(os.WriteFile(hook, []byte("synthetic user script"), 0o700))
	executable, err := os.Executable()
	require.NoError(err)
	_, err = installMuesliHook(dir, executable, executable)
	require.Error(err)
	data, err := os.ReadFile(hook)
	require.NoError(err)
	assert.Equal("synthetic user script", string(data))
}

// A package manager's bin entry links to a versioned file that an upgrade
// removes; the hook must keep pointing at the bin entry.
func TestMuesliHookInstallerKeepsInvokedPath(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	executable := filepath.Join(t.TempDir(), "msgvault"+suffix)
	require.NoError(os.WriteFile(executable, nil, 0o700))
	stable := filepath.Join(t.TempDir(), "msgvault"+suffix)
	require.NoError(os.Symlink(executable, stable))
	dir := t.TempDir()
	hook, err := installMuesliHook(dir, executable, stable)
	require.NoError(err)
	target, err := os.Readlink(hook)
	require.NoError(err)
	assert.Equal(stable, target)

	// Reinstalling by running the hook name must not link the hook to itself,
	// even when the install directory is named through a symlinked alias.
	alias := filepath.Join(t.TempDir(), "launchers")
	require.NoError(os.Symlink(dir, alias))
	aliasHook := filepath.Join(alias, filepath.Base(hook))
	for _, reinstall := range []struct{ invoked, installDir string }{
		{hook, dir}, {hook, alias}, {aliasHook, dir},
	} {
		_, err = installMuesliHook(reinstall.installDir, executable, reinstall.invoked)
		require.NoError(err)
		target, err = os.Readlink(hook)
		require.NoError(err)
		assert.Equal(stable, target, "reinstall via %s into %s", reinstall.invoked, reinstall.installDir)
	}
}

func TestMuesliHookInstallerKeepsExecutableSuffix(t *testing.T) {
	require := require.New(t)
	executable := filepath.Join(t.TempDir(), "msgvault.exe")
	require.NoError(os.WriteFile(executable, nil, 0o700))
	dir := t.TempDir()
	hook, err := installMuesliHook(dir, executable, executable)
	require.NoError(err)
	assert.Equal(t, filepath.Join(dir, "msgvault-muesli-hook.exe"), hook)
}

func TestMuesliHookNameReadsCompletionEvent(t *testing.T) {
	args := LauncherArgs([]string{filepath.Join(t.TempDir(), "msgvault-muesli-hook")})
	args = append([]string{"--home", t.TempDir()}, args[1:]...)
	var stderr strings.Builder
	err := executeRootForTest(t.Context(), strings.NewReader(`{}`), io.Discard, &stderr, args...)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "invalid Muesli completion event")
}
