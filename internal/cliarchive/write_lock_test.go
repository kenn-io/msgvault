package cliarchive

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteOwnerLockPath(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")

	assert.Equal(t,
		filepath.Join(dataDir, "db.write.lock"),
		WriteOwnerLockPath(dataDir),
		"write owner lock path")
}

func TestTryAcquireWriteOwnerLockExcludesSecondOwner(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()

	first, err := TryAcquireWriteOwnerLock(dataDir)
	require.NoError(
		err, "first lock")

	t.Cleanup(func() { require.NoError(first.Close(), "close first lock") })

	second, err := TryAcquireWriteOwnerLock(dataDir)
	assert.Nil(second, "second lock")
	require.Error(err, "second acquisition should fail")
	require.ErrorAs(err, &WriteOwnerLockHeldError{}, "error type")
	assert.Contains(err.Error(), "msgvault process", "error text")
	require.NoError(
		first.Close(), "release first lock")

	third, err := AcquireWriteOwnerLock(t.Context(), dataDir)
	require.NoError(
		err, "third lock after release")

	require.NoError(
		third.Close(), "close third lock")
}
