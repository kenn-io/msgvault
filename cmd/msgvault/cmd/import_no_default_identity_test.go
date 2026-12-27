package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportNoDefaultIdentity(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	const phone = "+15550000001"
	const messenger = "test.user@facebook.messenger"
	xml := filepath.Join(t.TempDir(), "messages.xml")
	require.NoError(t, os.WriteFile(xml, []byte(`<smses>
 <sms address="+15550000002" date="1717214400000" type="1" body="hello"/>
</smses>`), 0600))
	export := writeIMazingCSVCommandFixture(t)
	for _, tc := range []struct {
		name, owner string
		args        []string
		newCmd      func() *cobra.Command
	}{
		{"import-synctech-sms", phone, []string{xml, "--owner-phone", phone}, newImportSynctechSMSCmd},
		{"import-imazing-csv", phone, []string{export, "--me", phone, "--timezone", "UTC"}, newImportIMazingCSVCmd},
		{"import-messenger", messenger, []string{"../../../internal/fbmessenger/testdata/json_simple", "--me", messenger}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := lifecycleTestConfig(t.TempDir())
			cmd := newTestRootCmd()
			args := append([]string{tc.name, "--no-default-identity"}, tc.args...)
			if tc.newCmd != nil {
				cmd.AddCommand(tc.newCmd())
			} else {
				t.Cleanup(saveMessengerState(t))
				cmd = rootCmd
				args = append([]string{"--home", cfg.HomeDir}, args...)
			}
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			require.NoError(t, cmd.ExecuteContext(withStoreResolverConfig(t, cfg)))
			st, err := store.Open(cfg.DatabaseDSN())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })
			sources, err := st.GetSourcesByIdentifier(tc.owner)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			ids, err := st.ListAccountIdentities(sources[0].ID)
			require.NoError(t, err)
			assert.Empty(t, ids)
		})
	}
}
