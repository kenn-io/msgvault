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
	export := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(export, "csv"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(export, "csv", "messages.csv"), []byte(`Chat Session,Message Date,Delivered Date,Read Date,Service,Type,Sender ID,Sender Name,Status,Replying to,Subject,Text,Attachment,Attachment type
Alice,2024-06-01 12:00:00,,,iMessage,Incoming,+15550000002,Alice,,,,hello,,
`), 0600))
	for _, tc := range []struct {
		name, owner string
		args        []string
		newCmd      func() *cobra.Command
	}{
		{"import-synctech-sms", phone, []string{xml, "--owner-phone", phone}, newImportSynctechSMSCmd},
		{"import-imazing-csv", phone, []string{export, "--me", phone, "--timezone", "UTC"}, newImportIMazingCSVCmd},
		{"import-messenger", messenger, []string{"../../../internal/fbmessenger/testdata/json_simple", "--me", messenger}, nil},
	} {
		t.Run(tc.name+"/opt-out", func(t *testing.T) {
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
			cmd.SetArgs(append(args, "--no-default-identity"))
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

func TestImportReceivedOnFailure(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	const phone = "+15550000001"

	xml := filepath.Join(t.TempDir(), "partial.xml")
	require.NoError(t, os.WriteFile(xml, []byte(`<smses><sms address="+15550000002" date="1717214400000" type="1" body="hello"/><sms`), 0600))
	cfg, st := openTestDaemonAnalyticsStore(t)
	source, err := st.GetOrCreateSource("synctech_sms", phone)
	require.NoError(t, err)
	cmd := newTestRootCmd()
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", xml, "--owner-phone", phone})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.Error(t, cmd.ExecuteContext(withStoreResolverConfig(t, cfg)))
	written, err := st.HasMessagesForSource(t.Context(), source.ID)
	require.NoError(t, err)
	assert.True(t, written)
	ids, err := st.ListAccountIdentities(source.ID)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	assert.Equal(t, phone, ids[0].Address)
}
