package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

// lockGoogleCallbackPort serializes tests that bind localhost:8089, including
// tests in separate shard processes. Register it before starting test servers
// so their cleanup releases the listener before the lock is released.
func lockGoogleCallbackPort(t *testing.T) {
	t.Helper()
	lock := flock.New(filepath.Join(os.TempDir(), "msgvault-google-callback-test.lock"), flock.SetPermissions(0o600))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	// Keep the lock file: removing it could let another process lock a new file
	// while a waiting process still holds the old one open.
}
