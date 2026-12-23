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

func TestImportReceivedActivity(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	const phone = "+15550000001"
	const messenger = "test.user@facebook.messenger"
	xml := filepath.Join(t.TempDir(), "messages.xml")
	require.NoError(t, os.WriteFile(xml, []byte(`<smses>
 <sms address="+15550000002" date="1717214400000" type="1" body="hello"/>
</smses>`), 0600))
	export := writeIMazingCSVCommandFixture(t, "Incoming")
	for _, tc := range []struct {
		name, owner string
		args        []string
		newCmd      func() *cobra.Command
		wantInbound int
	}{
		{"import-synctech-sms", phone, []string{xml, "--owner-phone", phone}, newImportSynctechSMSCmd, 1},
		{"import-imazing-csv", phone, []string{export, "--me", phone, "--timezone", "UTC"}, newImportIMazingCSVCmd, 1},
		{"import-messenger", messenger, []string{"../../../internal/fbmessenger/testdata/json_simple", "--me", messenger}, nil, 2},
	} {
		for _, mode := range []struct {
			name   string
			optOut bool
		}{
			{"default", false},
			{"opt-out", true},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				cfg := lifecycleTestConfig(t.TempDir())
				cmd := newTestRootCmd()
				args := append([]string{tc.name}, tc.args...)
				if tc.newCmd != nil {
					cmd.AddCommand(tc.newCmd())
				} else {
					t.Cleanup(saveMessengerState(t))
					cmd = rootCmd
					args = append([]string{"--home", cfg.HomeDir}, args...)
				}
				if mode.optOut {
					args = append(args, "--no-default-identity")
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
				if mode.optOut {
					assert.Empty(t, ids)
					return
				}
				require.Len(t, ids, 1)
				assert.Equal(t, tc.owner, ids[0].Address)
				candidates, err := st.ScanAllActivityCandidatesContext(t.Context(), 0, 10)
				require.NoError(t, err)
				inbound := 0
				for _, candidate := range candidates {
					if store.ClassifyActivityCandidate(candidate, 0).Direction == store.DirectionInbound {
						inbound++
					}
				}
				assert.Equal(t, tc.wantInbound, inbound)
			})
		}
	}
}
