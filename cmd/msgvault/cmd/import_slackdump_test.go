package cmd

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportSlackdumpCommandRequiresIdentity(t *testing.T) {
	command := newImportSlackdumpCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"export.zip"})

	err := command.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.ErrorContains(t, err, `required flag(s) "me" not set`)
}

func TestImportSlackdumpCommandRejectsNegativeLimitBeforeRouting(t *testing.T) {
	command := newImportSlackdumpCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--me", "UALICE", "--limit", "-1", "export.zip"})

	err := command.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.ErrorContains(t, err, "--limit must be non-negative")
}

func TestImportSlackdumpCommandForwardsFlagsAndPath(t *testing.T) {
	command := newImportSlackdumpCmd(forwardImport)
	require.NoError(t, command.ParseFlags([]string{
		"--me", "alice@example.com",
		"--limit", "25",
		"--max-media-mb", "7",
		"--no-default-identity",
		"relative/export.zip",
	}))

	args, err := daemonCLIArgsFromCobra(command, command.Flags().Args())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"import-slackdump",
		"--limit=25",
		"--max-media-mb=7",
		"--me=alice@example.com",
		"--no-default-identity",
		"relative/export.zip",
	}, args)
}

func TestImportSlackdumpRejectsMissingSourcePath(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-slackdump", "--me=UALICE", filepath.Join(t.TempDir(), "missing.zip"))
	require.ErrorContains(t, err, "source path not found")
}
