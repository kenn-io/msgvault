package telegramsync

import (
	"context"
	"os"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testCredentials() Credentials {
	return Credentials{UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"dc":2}`)}
}

func TestCredentialsRoundTripWithPrivateMode(t *testing.T) {
	dir := t.TempDir()
	want := testCredentials()
	require.NoError(t, SaveCredentials(dir, want))

	got, err := LoadCredentials(dir, 42)
	require.NoError(t, err)
	want.Version = credentialsVersion
	assert.Equal(t, want, got)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokenPath(dir, 42))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestPendingCredentialsRoundTripAndDelete(t *testing.T) {
	dir := t.TempDir()
	_, ok, err := LoadPendingCredentials(dir, 42)
	require.NoError(t, err)
	assert.False(t, ok)

	want := testCredentials()
	require.NoError(t, SavePendingCredentials(dir, want))
	got, ok, err := LoadPendingCredentials(dir, 42)
	require.NoError(t, err)
	require.True(t, ok)
	want.Version = credentialsVersion
	assert.Equal(t, want, got)

	require.NoError(t, DeletePendingCredentials(dir, 42))
	_, ok, err = LoadPendingCredentials(dir, 42)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCredentialsRejectUnknownVersion(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(tokenPath(dir, 42), []byte(`{"version":2,"user_id":42,"api_id":1,"api_hash":"h","session":"e30="}`), 0o600))
	_, err := LoadCredentials(dir, 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "version 2")
}

func TestLoadCredentialsWithoutLoginAsksForAddTelegram(t *testing.T) {
	_, err := LoadCredentials(t.TempDir(), 42)
	assert.ErrorIs(t, err, ErrNoCredentials)
}

func TestSessionLockSerializesSameAccountWithoutBlockingOthers(t *testing.T) {
	dir := t.TempDir()
	path42 := lockPath(dir, 42)
	require.NoError(t, WithSessionLock(t.Context(), dir, 42, func() error {
		locked, err := flock.New(path42).TryLock()
		require.NoError(t, err)
		assert.False(t, locked)

		// Another account uses its own lock file and is not blocked.
		otherRan := false
		require.NoError(t, WithSessionLock(t.Context(), dir, 43, func() error {
			otherRan = true
			return nil
		}))
		assert.True(t, otherRan)
		return nil
	}))
	other := flock.New(path42)
	locked, err := other.TryLock()
	require.NoError(t, err)
	assert.True(t, locked)
	require.NoError(t, other.Unlock())
}

func TestSessionStorageSavesThroughCredentials(t *testing.T) {
	dir := t.TempDir()
	storage := &credentialStorage{tokensDir: dir, creds: testCredentials()}
	require.NoError(t, storage.StoreSession(t.Context(), []byte(`{"dc":4}`)))

	saved, err := LoadCredentials(dir, 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"dc":4}`, string(saved.Session))

	loaded, err := storage.LoadSession(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"dc":4}`, string(loaded))
}

func TestParseIdentifier(t *testing.T) {
	id, err := ParseIdentifier(Identifier(42))
	require.NoError(t, err)
	assert.Equal(t, int64(42), id)
	for _, bad := range []string{"", "user", "chat42", "user-1", "userx"} {
		_, err := ParseIdentifier(bad)
		assert.Error(t, err, bad)
	}
}

func TestSessionLockStopsWaitingWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	holder := flock.New(lockPath(dir, 42))
	locked, err := holder.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = holder.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	err = WithSessionLock(ctx, dir, 42, func() error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, called)
}

func TestWithSessionWithinReportsBusySession(t *testing.T) {
	dir := t.TempDir()
	holder := flock.New(lockPath(dir, 42))
	locked, err := holder.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = holder.Unlock() })

	synctest.Test(t, func(t *testing.T) {
		called := false
		err := WithSessionWithin(t.Context(), 100*time.Millisecond, dir, 42, "test", func(context.Context, *tg.Client) error {
			called = true
			return nil
		})
		require.ErrorIs(t, err, ErrSessionBusy)
		assert.False(t, called)
	})
}
