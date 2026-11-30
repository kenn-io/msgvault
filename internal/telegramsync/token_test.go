package telegramsync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gofrs/flock"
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

func TestSessionLockSerializesWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".telegram.lock")
	require.NoError(t, WithSessionLock(t.Context(), dir, func() error {
		locked, err := flock.New(path).TryLock()
		require.NoError(t, err)
		assert.False(t, locked)
		return nil
	}))
	other := flock.New(path)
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
	holder := flock.New(filepath.Join(dir, ".telegram.lock"))
	locked, err := holder.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = holder.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	err = WithSessionLock(ctx, dir, func() error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, called)
}
