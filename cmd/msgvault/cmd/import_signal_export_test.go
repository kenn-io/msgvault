package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/signalexport"
)

func TestImportSignalExportReportsPartialImport(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	// Omit files/ so the fixture attachment is reported as missing.
	data, err := os.ReadFile("../../../internal/signalexport/testdata/native-v1/main.jsonl")
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(root, "metadata.json"), []byte(`{"version":1}`), 0600))
	require.NoError(os.WriteFile(filepath.Join(root, "main.jsonl"), append(data, []byte("{broken")...), 0600))
	stdout, _, err := f.run(t.Context(), "import", "signal-export", "--phone=+12025550123", "--no-default-identity", root)
	require.ErrorContains(err, "line 12")
	assert.Contains(stdout, "Missing media missing: 1")
	assert.Contains(stdout, "Import failed. Re-run to continue. Committed messages are preserved.")
	assert.Zero(f.count(t, "account_identities"))
	f.assertBuilds(t, 3)
}

func TestImportSignalExportRefusesRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportSignalExportCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--phone", "+12025550123", "export"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportSignalExportValidatesPhone(t *testing.T) {
	command := newImportSignalExportCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--phone", "personal", "export"})
	require.ErrorContains(t, command.Execute(), "--phone must be an E.164 phone number")
}

func TestImportSignalExportNewerFormat(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	source, err := f.store.GetOrCreateSourceContext(t.Context(), "signal_export", "+12025550123")
	require.NoError(err)
	require.NoError(f.store.UpdateSourceSyncState(t.Context(), source.ID, `{"signal_export_format":1000000}`))
	stdout, _, err := f.run(t.Context(), "import", "signal-export", "--phone=+12025550123", "../../../internal/signalexport/testdata/native-v1")
	require.ErrorContains(err, signalexport.ErrNewerFormat.Error())
	assert.NotContains(t, stdout, "Re-run")
}

func TestImportSignalExportRegisteredUnderImport(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	ensureHelpLayout(rootCmd)
	command, rest, err := rootCmd.Find([]string{"import", "signal-export"})
	require.NoError(t, err)
	require.Empty(t, rest)
	assert.Equal(t, "msgvault import signal-export", command.CommandPath())

	// New post-grammar importers must not invent a legacy flat alias.
	_, legacyRest, _ := rootCmd.Find([]string{"import-signal-export"})
	assert.Equal(t, []string{"import-signal-export"}, legacyRest)

	assert.True(t, attachmentProducingCommand([]string{"import", "signal-export", "--phone", "+12025550123", "export"}))
}
