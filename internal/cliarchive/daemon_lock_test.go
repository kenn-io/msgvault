package cliarchive

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonOwnerLockHeldDoesNotCreateMissingDataDir(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "missing")

	held, err := DaemonOwnerLockHeld(dataDir)
	require.NoError(t, err, "probe missing lock")
	assert.False(t, held, "missing lock cannot be held")
	assert.NoDirExists(t, dataDir, "held-state probe must not create the data directory")
}

func TestDaemonOwnerLockHeldDoesNotCreateMissingLockFile(t *testing.T) {
	dataDir := t.TempDir()
	lockPath := DaemonOwnerLockPath(dataDir)

	held, err := DaemonOwnerLockHeld(dataDir)
	require.NoError(t, err, "probe missing lock")
	assert.False(t, held, "missing lock cannot be held")
	assert.NoFileExists(t, lockPath, "held-state probe must not create the lock file")
}
