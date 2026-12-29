package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentverify"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

func TestVerifyAttachmentsArgumentValidation(t *testing.T) {
	require := require.New(t)
	for _, args := range [][]string{{"--limit=0"}, {"--limit=1001"}, {"--after-id=-1"}, {"--timeout=0s"}, {"--max-bytes=0"}, {"--repair"}, {"unexpected"}} {
		command := newVerifyAttachmentsCmd(func(*cobra.Command, attachmentverify.Options, bool) error {
			require.FailNow("invalid arguments reached diagnostic")
			return nil
		})
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		command.SilenceUsage = true
		command.SilenceErrors = true
		command.SetArgs(args)
		require.Error(command.ExecuteContext(t.Context()))
	}
}

func TestVerifyAttachmentsDaemonUsesSharedReaderWithoutChildOrMaintenance(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, attachmentjobs.New, true)
	payload := []byte("packed daemon verification payload")
	hash := f.AddLoose(payload)
	_, err := f.Maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	entry := f.PackedEntry(hash)
	require.NotNil(entry)
	require.False(f.Maintenance.PackPending())
	require.False(f.Maintenance.VerificationPending())
	adapter := &storeAPIAdapter{store: f.Store, attachmentMaintenance: f.Maintenance}
	var stdout strings.Builder
	err = adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{Args: []string{"attachment", "verify", "--json"}}, func(event api.CLIRunEvent) error {
		_, err := stdout.WriteString(event.Data)
		require.NoError(err)
		return nil
	}, func(context.Context, []string, map[string]string, string, func(string, string) error) error {
		require.FailNow("diagnostic must run with shared daemon reader")
		return nil
	})
	require.NoError(err)
	var report attachmentverify.Report
	require.NoError(json.Unmarshal([]byte(stdout.String()), &report))
	assert.Equal(attachmentverify.StateComplete, report.State)
	assert.Equal(1, report.RowsSelected)
	assert.Equal(1, report.ReferencesVerified)
	assert.Equal(int64(len(payload)), report.BytesRead)
	require.Len(report.References, 1)
	assert.Equal(hash, report.References[0].Hash)
	assert.Equal(attachmentverify.Verified, report.References[0].Status)
	assert.Equal(int64(len(payload)), report.References[0].BytesRead)
	assert.Equal(entry.PackID, report.References[0].PackID)
	assert.False(f.Maintenance.PackPending())
	assert.False(f.Maintenance.VerificationPending())
	// Transport/write failures must be returned rather than becoming success.
	failure := errors.New("output rejected")
	err = adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{Args: []string{"attachment", "verify", "--json"}}, func(api.CLIRunEvent) error { return failure }, nil)
	require.ErrorIs(err, failure)
}

func TestAttachmentVerifyCLIGrammarForwarding(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	require := require.New(t)
	assert := assert.New(t)

	ensureHelpLayout(rootCmd)

	cmd, rest, err := rootCmd.Find([]string{"attachment", "verify"})
	require.NoError(err)
	assert.Empty(rest)
	assert.Equal("msgvault attachment verify", cmd.CommandPath())
	assert.False(cmd.Hidden)

	wire, err := daemonCLIArgsFromCobra(cmd, nil)
	require.NoError(err)
	assert.Equal([]string{"attachment", "verify"}, wire)
}

func TestVerifyAttachmentsTextKeepsJSONReasons(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, stop string
		showReason                 bool
	}{
		{"corruption", attachmentverify.Corrupt, "physical reader rejected content or container integrity", "", false},
		{"cancellation", attachmentverify.NotChecked, "cancelled or timeout before verification completed", "cancelled or timeout", false},
		{"byte limit", attachmentverify.NotChecked, "stream did not reach verified EOF within byte limit", "byte limit", false},
		{"unfinished without stop", attachmentverify.NotChecked, "additional verification detail", "", true},
		{"catalogue", attachmentverify.Inconclusive, "catalogue could not be resolved", "", true},
		{"missing", attachmentverify.MissingLoose, "selected recorded loose paths are missing", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			ref := attachmentverify.Reference{AttachmentID: 7, MessageID: 11, Kind: "content", Hash: strings.Repeat("a", 64), Status: tc.status, Reason: tc.reason}
			text := string(appendAttachmentVerificationReference(nil, ref, tc.stop))
			assert.Contains(text, "attachment=7 message=11 content "+ref.Hash+": "+tc.status)
			if tc.showReason {
				assert.Contains(text, "("+tc.reason+")")
			} else {
				assert.NotContains(text, tc.reason)
			}
			encoded, err := json.Marshal(ref)
			require.NoError(err)
			var decoded attachmentverify.Reference
			require.NoError(json.Unmarshal(encoded, &decoded))
			assert.Equal(tc.reason, decoded.Reason, "text formatting must preserve the machine-readable reason")
			assert.Equal(tc.status, decoded.Status)
		})
	}
}
