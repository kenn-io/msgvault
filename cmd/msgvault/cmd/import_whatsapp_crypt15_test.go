package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWhatsAppCrypt15Command(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	key := filepath.Join(t.TempDir(), "key.txt")
	run := func(extra ...string) error {
		args := append([]string{"import-whatsapp", "--phone=+12025550123", "--key-file=" + key, "--no-default-identity", "--no-build-cache"}, extra...)
		_, _, err := f.run(t.Context(), append(args, filepath.Join("..", "..", "..", "internal", "whatsapp", "testdata", "msgstore.db.crypt15"))...)
		return err
	}
	require.ErrorContains(run("--format=text"), "--key-file is not supported")
	validKey := strings.Repeat("abcd", 16)
	require.NoError(os.WriteFile(key, []byte(validKey+strings.Repeat(" ", 65536)), 0600))
	require.ErrorContains(run(), "cannot read the key file")
	require.NoError(os.WriteFile(key, []byte(strings.Repeat("0", 64)), 0644))
	require.ErrorContains(run(), "wrong key")
	require.Zero(f.count(t, "sources"))
	require.NoError(os.WriteFile(key, []byte(validKey), 0600))
	require.NoError(run())
	require.Positive(f.count(t, "messages"))
	matches, err := filepath.Glob(filepath.Join(f.cfg.Data.DataDir, "msgvault-whatsapp-*"))
	require.NoError(err)
	require.Empty(matches, "the decrypted backup must not stay on disk")

	// The path may be the key itself, given by mistake.
	mistake := strings.Repeat("ab12", 16)
	_, _, err = f.run(t.Context(), "import-whatsapp", "--phone=+12025550123", "--key-file="+mistake, createWhatsAppIdentityFixture(t, false, false))
	require.ErrorContains(err, "cannot read the key file")
	require.NotContains(err.Error(), mistake)
}
