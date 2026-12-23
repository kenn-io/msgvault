package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestWhatsAppCrypt15Command(t *testing.T) {
	oldPhone, oldIdentity := importPhone, noDefaultIdentityImportWhatsApp
	t.Cleanup(func() { importPhone, noDefaultIdentityImportWhatsApp = oldPhone, oldIdentity })
	markDaemonCLISubprocessForTest(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	key := filepath.Join(cfg.HomeDir, "key.txt")
	run := func(extra ...string) error {
		command := &cobra.Command{Use: "test", SilenceUsage: true}
		command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		command.AddCommand(newImportWhatsAppCmd())
		path := filepath.Join("..", "..", "..", "internal", "whatsapp", "testdata", "msgstore.db.crypt15")
		command.SetArgs(append([]string{"import-whatsapp", path, "--phone", "+12025550123", "--key-file", key, "--no-default-identity", "--no-build-cache"}, extra...))
		return command.Execute()
	}
	require.ErrorContains(t, run("--format", "text"), "--key-file is not supported")
	require.NoError(t, os.WriteFile(key, []byte(strings.Repeat(" ", 65537)), 0644))
	require.ErrorContains(t, run(), "64 KiB")
	require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("0", 64)), 0644))
	require.ErrorContains(t, run(), "wrong key")
	matches, err := filepath.Glob(filepath.Join(cfg.Data.DataDir, "msgvault-whatsapp-*"))
	require.NoError(t, err)
	assert.Empty(t, matches)
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(t, err)
	require.NoError(t, st.InitSchemaContext(t.Context()))
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sources").Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, st.Close())
	require.NoError(t, os.WriteFile(key, []byte("\uFEFF"+strings.Repeat("abcd", 16)), 0644))
	require.NoError(t, run())
	st, err = store.Open(cfg.DatabaseDSN())
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(t, 2, count)
}
