package cmd

import (
	"bytes"
	"encoding/csv"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportIMazingCSVRequiresMe(t *testing.T) {
	command := &cobra.Command{Use: "test"}
	command.AddCommand(newImportIMazingCSVCmd(forwardImport))
	command.SetArgs([]string{"import-imazing-csv", t.TempDir()})
	err := command.Execute()
	require.Error(t, err)
	assert.ErrorContains(t, err, "required flag")
}

// The export directory and --contacts file live on the caller's machine, so a
// configured remote daemon cannot read them. The command must refuse before
// proxying instead of sending client-side paths for the daemon host to fail on.
func TestImportIMazingCSVRejectsConfiguredRemoteDaemon(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	command := &cobra.Command{Use: "test"}
	command.SetContext(testCtx)
	command.AddCommand(newImportIMazingCSVCmd(forwardImport))
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{
		"import-imazing-csv", t.TempDir(), "--me", "+15550000001", "--timezone", "UTC",
	})

	err := command.Execute()

	require.ErrorContains(err, "run it on the daemon host with --local")
	assert.Equal(0, int(requests.Load()), "runner endpoint calls")
}

func TestImportIMazingCSVReportsSummary(t *testing.T) {
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	stdout, stderr, err := f.run(t.Context(), "import-imazing-csv", "--me=+15550000001", "--timezone=UTC", writeIMazingCSVCommandFixture(t))
	require.NoError(t, err, stderr)
	assert.Contains(stdout, "Files:               1")
	assert.Contains(stdout, "Messages:            1")
	assert.Contains(stdout, "Attachments stored:  0")
}

// TestImportIMazingCSVRebuildsCacheAfterPartialImportFailure catches the
// failure mode where messages commit one by one but the import later fails
// (here: an unreadable --contacts file). The committed rows must still reach
// the analytics cache, not stay invisible until the next maintenance build,
// even though the command returns an error.
func TestImportIMazingCSVRebuildsCacheAfterPartialImportFailure(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-imazing-csv", "--me=+15550000001", "--timezone=UTC",
		"--contacts="+filepath.Join(t.TempDir(), "missing.vcf"), writeIMazingCSVCommandFixture(t))
	require.ErrorContains(err, "import iMazing CSV")
	require.ErrorContains(err, "parse iMazing contacts")
	require.Equal(1, f.count(t, "messages"), "the message committed before the import error must be stored")
	f.assertBuilds(t, 1)
}

// --timezone Local names the host's own zone instead of a concrete IANA zone,
// so offset-free timestamps would decode differently on every host while the
// opaque name is persisted with the source. The command must fail before the
// importer creates a source, starts a sync, or persists a message.
func TestImportIMazingCSVRejectsLocalTimezone(t *testing.T) {
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-imazing-csv", "--me=+15550000001", "--timezone=Local", writeIMazingCSVCommandFixture(t))
	require.ErrorContains(t, err, "host-dependent Local")
	assert.Zero(f.count(t, "sources"), "no iMazing CSV source may be created for --timezone Local")
	assert.Zero(f.count(t, "sync_runs"), "no sync may be started for --timezone Local")
	assert.Zero(f.count(t, "messages"), "no message may be persisted for --timezone Local")
}

func TestImportIMazingCSVReportsLocalTimezoneResolutionFailure(t *testing.T) {
	previous := resolveLocalTimezone
	resolveLocalTimezone = func() (string, error) { return "", errors.New("unknown local zone") }
	t.Cleanup(func() { resolveLocalTimezone = previous })
	command := &cobra.Command{Use: "test"}
	command.AddCommand(newImportIMazingCSVCmd(forwardImport))
	command.SetArgs([]string{"import-imazing-csv", t.TempDir(), "--me", "+15550000001"})
	err := command.Execute()
	require.Error(t, err)
	assert.ErrorContains(t, err, "--timezone")
}

// The omitted-timezone default is a Unix-only capability: Windows exposes no
// dependable IANA name for the system timezone, so the resolver must refuse
// there instead of advertising a local-IANA default it cannot honor. A
// concrete TZ keeps the Unix branch deterministic on any host.
func TestResolveLocalTimezonePlatformContract(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("TZ", "Europe/Berlin")

	zone, err := ResolveLocalTimezone()

	if runtime.GOOS == "windows" {
		require.Error(err)
		require.ErrorContains(err, "Windows")
		return
	}
	require.NoError(err)
	assert.Equal("Europe/Berlin", zone)
}

// Omitted --timezone resolves the local IANA zone on Unix and is rejected on
// Windows. Both branches are behavioral: the Unix branch runs a full import
// with the resolved zone, and the Windows branch must fail before any
// source, sync, or message is created.
func TestImportIMazingCSVOmittedTimezonePlatformContract(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	t.Setenv("TZ", "Europe/Berlin")
	stdout, _, err := f.run(t.Context(), "import-imazing-csv", "--me=+15550000001", writeIMazingCSVCommandFixture(t))
	if runtime.GOOS == "windows" {
		require.ErrorContains(err, "--timezone")
		require.ErrorContains(err, "Windows")
		require.Zero(f.count(t, "sources"))
		return
	}
	require.NoError(err)
	require.Contains(stdout, "Import complete")
	source := f.source(t, "imazing_csv", "+15550000001")
	require.True(source.SyncConfig.Valid)
	require.JSONEq(`{"ambiguous_time_policy":"earlier","timezone":"Europe/Berlin"}`, source.SyncConfig.String)
	require.Equal(1, f.count(t, "messages"), "the import runs with the resolved zone")
}

func writeIMazingCSVCommandFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "csv"), 0o700))
	file, err := os.Create(filepath.Join(root, "csv", "messages.csv"))
	require.NoError(t, err)
	writer := csv.NewWriter(file)
	require.NoError(t, writer.Write([]string{
		"Chat Session", "Message Date", "Delivered Date", "Read Date", "Service", "Type",
		"Sender ID", "Sender Name", "Status", "Replying to", "Subject", "Text", "Attachment", "Attachment type",
	}))
	require.NoError(t, writer.Write([]string{
		"Alice", "2024-06-01 12:00:00", "", "", "iMessage", "Outgoing",
		"", "", "", "", "", "hello", "", "",
	}))
	writer.Flush()
	require.NoError(t, writer.Error())
	require.NoError(t, file.Close())
	return root
}
