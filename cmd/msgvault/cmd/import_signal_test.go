package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/signalfixture"
)

func TestImportSignalRegistersDefaultIdentity(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	dir := t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	stdout, stderr, err := f.run(t.Context(), "import-signal", "--phone="+signalfixture.OwnPhone, dir)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Importing Signal messages from "+filepath.Join(dir, "database.sqlite"))
	assert.Contains(stdout, "Import complete!")
	identities, err := f.store.ListAccountIdentities(f.source(t, "signal", signalfixture.OwnPhone).ID)
	require.NoError(err)
	require.Len(identities, 1)
	assert.Equal("+15555550100", identities[0].Address)
}

func TestImportSignalRejectsRemoteLocalFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, func(daemonCLIRunTestRequest) {}, `{"type":"complete"}`)
	command := newImportSignalCmd(forwardImport)
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetArgs([]string{"backup", "--phone", signalfixture.OwnPhone})
	require.ErrorContains(t, command.Execute(), "--local")
	assert.Zero(t, requests.Load())
}

func TestImportSignalRefreshesCacheAfterPartialFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject a stats failure")
	require := require.New(t)
	f := newDaemonImportFixture(t)
	_, err := f.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_stats BEFORE UPDATE OF message_count ON conversations BEGIN SELECT RAISE(ABORT, 'stats failure'); END`)
	require.NoError(err)
	dir := t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	_, _, err = f.run(t.Context(), "import-signal", "--phone="+signalfixture.OwnPhone, dir)
	require.ErrorContains(err, "stats failure")
	archived := f.count(t, "messages")
	require.Positive(archived)
	f.assertBuilds(t, archived)
}
