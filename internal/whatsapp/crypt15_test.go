package whatsapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// From createGroupParticipantsImportFixture(t, nil), using wa-crypt-tools 0.1.0.
//
//	waencrypt --type 15 $(printf 'abcd%.0s' {1..16}) msgstore.db testdata/msgstore.db.crypt15
const crypt15Fixture = "testdata/msgstore.db.crypt15"

func TestCrypt15Files(t *testing.T) {
	data, err := os.ReadFile(crypt15Fixture)
	require.NoError(t, err)
	key := strings.Repeat("abcd", 16)
	dir := t.TempDir()
	out := filepath.Join(dir, "db")
	require.ErrorContains(t, DecryptCrypt15(t.Context(), createGroupParticipantsImportFixture(t, nil), key, out), "not a crypt15 backup")
	require.ErrorContains(t, DecryptCrypt15(t.Context(), crypt15Fixture, "invalid", out), "64-digit key")
	require.ErrorContains(t, DecryptCrypt15(t.Context(), crypt15Fixture, strings.Repeat("0", 64), out), "wrong key")
	path := filepath.Join(dir, "backup")
	// Insert an invalid tag after the IV inside c15_iv.
	broken := append([]byte(nil), data[:24]...)
	broken[0]++ // BackupPrefix length
	broken[5]++ // c15_iv length
	broken = append(broken, 0)
	broken = append(broken, data[24:]...)
	require.NoError(t, os.WriteFile(path, broken, 0600))
	require.ErrorIs(t, DecryptCrypt15(t.Context(), path, key, out), errCrypt15Header)
	require.NoError(t, os.WriteFile(path, data[:len(data)-32], 0600))
	require.ErrorContains(t, DecryptCrypt15(t.Context(), path, key, out), "damaged")
	require.NoFileExists(t, out)
	require.NoError(t, os.WriteFile(path, data[:len(data)-16], 0600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, DecryptCrypt15(ctx, path, key, filepath.Join(dir, "canceled")), context.Canceled)
	formattedKey := "\uFEFF" + strings.Repeat("ABCD ", 16) + "\n"
	require.NoError(t, DecryptCrypt15(t.Context(), path, formattedKey, out))
}

func TestImportCrypt15WithoutKey(t *testing.T) {
	_, err := NewImporter(nil, nil).Import(t.Context(), crypt15Fixture, ImportOptions{})
	require.ErrorContains(t, err, "--key-file")
}
