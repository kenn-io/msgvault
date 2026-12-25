package applemail

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV10AccountDir_PartiallyReadableNewest(t *testing.T) {
	require := require.New(t)
	mailDir := t.TempDir()
	guid := "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
	for _, version := range []string{"V9", "V10"} {
		writeTestEmlx(t, filepath.Join(mailDir, version, guid, "Inbox.mbox", "Messages"), "2.emlx")
	}
	newest := filepath.Join(mailDir, "V10", guid)
	blocked := filepath.Join(newest, "Blocked.mbox", "Messages")
	require.NoError(os.MkdirAll(blocked, 0700))
	require.NoError(os.Chmod(blocked, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(blocked, 0700)) })
	if _, err := os.ReadDir(blocked); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}
	got, err := V10AccountDir(mailDir, guid)
	require.NoError(err)
	assert.Equal(t, newest, got)
}

func TestV10AccountDir_UnreadableNewest(t *testing.T) {
	require := require.New(t)
	mailDir := t.TempDir()
	guid := "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
	for _, version := range []string{"V9", "V10"} {
		writeTestEmlx(t, filepath.Join(mailDir, version, guid, "Inbox.mbox", "Messages"), "2.emlx")
	}
	newest := filepath.Join(mailDir, "V10", guid)
	blocked := filepath.Join(newest, "Inbox.mbox", "Messages")
	require.NoError(os.Chmod(blocked, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(blocked, 0700)) })
	if _, err := os.ReadDir(blocked); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}
	got, err := V10AccountDir(mailDir, guid)
	require.NoError(err)
	assert.Equal(t, newest, got)
}

func TestDiscoverV10Accounts_UnreadableMailDirNamesDaemon(t *testing.T) {
	require := require.New(t)
	mailDir := t.TempDir()
	require.NoError(os.Chmod(mailDir, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(mailDir, 0700)) })
	if _, err := os.ReadDir(mailDir); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}
	_, err := DiscoverV10Accounts(t.Context(), mailDir, filepath.Join(t.TempDir(), "Accounts4.sqlite"), nil)
	require.ErrorIs(err, os.ErrPermission)
	require.ErrorContains(err, "msgvault daemon restart")
}

func TestDiscoverV10Accounts_UnreadableAccountsDB(t *testing.T) {
	require := require.New(t)
	mailDir := t.TempDir()
	mustMkdirAll(t, filepath.Join(mailDir, "V10", "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"))
	dbPath := filepath.Join(t.TempDir(), "Accounts4.sqlite")
	require.NoError(os.WriteFile(dbPath, nil, 0600))
	require.NoError(os.Chmod(dbPath, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(dbPath, 0600)) })
	if f, err := os.Open(dbPath); err == nil {
		require.NoError(f.Close())
		t.Skip("requires a user subject to filesystem permissions")
	}
	_, err := DiscoverV10Accounts(t.Context(), mailDir, dbPath, nil)
	require.ErrorContains(err, "msgvault daemon restart")
}

func TestDiscoverV10Accounts_UnreadableOlderVersionKeepsNewerAccounts(t *testing.T) {
	require := require.New(t)
	mailDir := t.TempDir()
	guid1 := "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
	guid2 := "11111111-2222-3333-4444-555555555555"
	mustMkdirAll(t, filepath.Join(mailDir, "V10", guid1))
	mustMkdirAll(t, filepath.Join(mailDir, "V10", guid2))
	older := filepath.Join(mailDir, "V9")
	mustMkdirAll(t, older)
	require.NoError(os.Chmod(older, 0))
	t.Cleanup(func() { require.NoError(os.Chmod(older, 0700)) })
	if _, err := os.ReadDir(older); err == nil {
		t.Skip("requires a user subject to filesystem permissions")
	}
	dbPath := createTestAccountsDB(t, []testAccount{
		{pk: 1, identifier: guid1, username: new("one@example.com")},
		{pk: 2, identifier: guid2, username: new("two@example.com")},
	})

	accounts, err := DiscoverV10Accounts(t.Context(), mailDir, dbPath, nil)
	require.NoError(err)
	assert.ElementsMatch(t, []AccountInfo{
		{GUID: guid1, Email: "one@example.com"},
		{GUID: guid2, Email: "two@example.com"},
	}, accounts)
}
