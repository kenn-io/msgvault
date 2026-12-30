package cmd

import (
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportLinkedInValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing archive", []string{"example"}, "accepts 2 arg(s)"},
		{"missing --me", []string{"example", "export.zip"}, "LinkedIn member profile URL"},
		{"not a profile URL", []string{"example", "export.zip", "--me", "https://www.linkedin.com/company/example"}, "LinkedIn member profile URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := newImportLinkedInCmd(forwardImport)
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs(tc.args)
			require.ErrorContains(t, command.ExecuteContext(t.Context()), tc.want)
		})
	}
}

func TestImportLinkedInRejectsRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportLinkedInCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"example", "export.zip", "--me", "https://www.linkedin.com/in/alex-example/"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportLinkedInEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	fixture := t.TempDir()
	require.NoError(os.CopyFS(fixture, os.DirFS("../../../internal/linkedin/testdata/export")))
	require.NoError(os.WriteFile(filepath.Join(fixture, "Profile.csv"), nil, 0600))
	if runtime.GOOS == "linux" {
		require.NoError(os.WriteFile(filepath.Join(fixture, "Other_\xff.csv"), nil, 0600))
	}
	stdout, stderr, err := f.run(t.Context(), "import-linkedin", "--me=https://www.linkedin.com/in/alex-example/", "--json", "example-account", fixture)
	require.NoError(err, stderr)
	var summary struct {
		MessagesAdded int64    `json:"messages_added"`
		UnusedCSVs    []string `json:"unused_csvs"`
	}
	require.NoError(json.Unmarshal([]byte(stdout), &summary), "JSON imports must not print cache progress")
	assert.Equal(int64(4), summary.MessagesAdded)
	want := []string{"Profile.csv"}
	if runtime.GOOS == "linux" {
		want = []string{"Other_\uFFFD.csv", "Profile.csv"}
	}
	assert.Equal(want, summary.UnusedCSVs)
	stdout, stderr, err = f.run(t.Context(), "import-linkedin", "--me=https://www.linkedin.com/in/alex-example/", "--json=false", "example-account", fixture)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Unused CSV: \"Profile.csv\"\n")
	f.source(t, "linkedin_export", "example-account")
	results, total, err := f.store.SearchMessages("quoted", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, total)
	require.Len(results, 1)
	assert.Contains(results[0].SourceMessageID, "comment:")
}
