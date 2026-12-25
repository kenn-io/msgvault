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

func TestDiscoverV10Accounts_UnreadableVersionDirOrAccountsDB(t *testing.T) {
	for _, blockedName := range []string{"Mail/V10", "Accounts4.sqlite"} {
		t.Run(blockedName, func(t *testing.T) {
			require := require.New(t)
			tmp := t.TempDir()
			mailDir := filepath.Join(tmp, "Mail")
			guid := "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
			require.NoError(os.MkdirAll(filepath.Join(mailDir, "V10", guid), 0700))
			dbPath := filepath.Join(tmp, "Accounts4.sqlite")
			require.NoError(os.WriteFile(dbPath, nil, 0600))
			blocked := filepath.Join(tmp, blockedName)
			require.NoError(os.Chmod(blocked, 0))
			t.Cleanup(func() { require.NoError(os.Chmod(blocked, 0700)) })
			if f, err := os.Open(blocked); err == nil {
				require.NoError(f.Close())
				t.Skip("requires a user subject to filesystem permissions")
			}
			_, err := DiscoverV10Accounts(t.Context(), mailDir, dbPath, nil)
			require.ErrorContains(err, "msgvault daemon restart")
		})
	}
}
