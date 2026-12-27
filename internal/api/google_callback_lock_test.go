package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

// lockGoogleCallbackPort serializes tests that use localhost:8089 across shard
// processes. Call it before creating servers so their cleanups run before unlock.
func lockGoogleCallbackPort(t *testing.T) {
	t.Helper()
	lock := flock.New(filepath.Join(os.TempDir(), "msgvault-test-google-callback.lock"), flock.SetPermissions(0o600))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	// Keep the file: removing it could let another process lock a different inode.
}
