package cmd

import (
	"bytes"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/signalexport"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportSignalExportReportsPartialImport(t *testing.T) {
	useRealCacheRebuild(t)
	assert := assert.New(t)
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Data.DataDir = t.TempDir()
	ctx := withStoreResolverConfig(t, cfg)
	root := t.TempDir()
	// Omit files/ so the fixture attachment is reported as missing.
	data, err := os.ReadFile("../../../internal/signalexport/testdata/native-v1/main.jsonl")
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(root, "metadata.json"), []byte(`{"version":1}`), 0600))
	require.NoError(os.WriteFile(filepath.Join(root, "main.jsonl"), append(data, []byte("{broken")...), 0600))
	cmd := &cobra.Command{Use: "signal-export"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err = runImportSignalExport(cmd, root, "+12025550123", true)
	require.ErrorContains(err, "line 12")
	assert.Contains(out.String(), "Missing media missing: 1")
	assert.Contains(out.String(), "Import failed. Re-run to continue. Committed messages are preserved.")
	db, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	var n int
	require.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?, hive_partitioning=true)`, filepath.Join(cfg.AnalyticsDir(), "messages", "**", "*.parquet")).Scan(&n))
	assert.Equal(3, n)
}

func TestImportSignalExportRefusesRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportSignalExportCmd()
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--phone", "+12025550123", "export"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportSignalExportValidatesPhone(t *testing.T) {
	command := newImportSignalExportCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--phone", "personal", "export"})
	require.ErrorContains(t, command.Execute(), "--phone must be an E.164 phone number")
}

func TestImportSignalExportNewerFormat(t *testing.T) {
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Data.DataDir = t.TempDir()
	ctx := withStoreResolverConfig(t, cfg)
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	require.NoError(st.InitSchemaContext(t.Context()))
	source, err := st.GetOrCreateSourceContext(t.Context(), "signal_export", "+12025550123")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncState(t.Context(), source.ID, `{"signal_export_format":1000000}`))
	require.NoError(st.Close())
	root := "../../../internal/signalexport/testdata/native-v1"
	cmd := &cobra.Command{Use: "signal-export"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err = runImportSignalExport(cmd, root, "+12025550123", true)
	require.ErrorIs(err, signalexport.ErrNewerFormat)
	assert.NotContains(t, out.String(), "Re-run")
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
