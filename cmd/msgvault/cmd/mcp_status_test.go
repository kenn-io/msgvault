package cmd

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
)

func TestMCPStatusJSONReportsPublishedListener(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	home := t.TempDir()
	t.Setenv("MSGVAULT_HOME", home)
	cleanup, err := mcpdiscovery.Publish(filepath.Join(home, "mcp"), "127.0.0.1:9876", "", "http://127.0.0.1:4321")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(cleanup()) })
	command := newMCPStatusCommand()
	command.SetArgs([]string{"--json"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(command.Execute())
	assert.NotContains(output.String(), "pid_unchecked")
	var rows []mcpdiscovery.Endpoint
	require.NoError(json.Unmarshal(output.Bytes(), &rows))
	require.Len(rows, 1)
	assert.Equal("http://127.0.0.1:9876/mcp", rows[0].URL)
	assert.Equal("http://127.0.0.1:4321", rows[0].BackendURL)
}

func TestMCPStatusUncheckedPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MSGVAULT_HOME", home)
	store := daemon.RuntimeStore{Dir: filepath.Join(home, "mcp"), Prefix: "mcp"}
	cleanup, err := mcpdiscovery.Publish(store.Dir, "127.0.0.1:9876", "private-listener-token", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	records, err := store.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	rec := records[0]
	rec.ProcessIdentityV2 = "future-v1:unavailable"
	_, err = store.Write(rec)
	require.NoError(t, err)

	status := func(args []string) string {
		t.Helper()
		command := newMCPStatusCommand()
		command.SetArgs(args)
		var output bytes.Buffer
		command.SetOut(&output)
		require.NoError(t, command.Execute())
		assert.NotContains(t, output.String(), "private-listener-token")
		return output.String()
	}
	assert.Equal(t, fmt.Sprintf("MCP http://127.0.0.1:9876/mcp (pid %d, unchecked)\n", rec.PID), status([]string{}))
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(status([]string{"--json"})), &rows))
	require.Len(t, rows, 1)
	assert.Equal(t, true, rows[0]["pid_unchecked"])
	assert.Equal(t, rec.Metadata["token_path"], rows[0]["token_path"])
}
