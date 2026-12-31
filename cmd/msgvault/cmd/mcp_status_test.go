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
	store := daemon.RuntimeStore{Dir: filepath.Join(home, "mcp"), Prefix: "mcp"}
	cleanup, err := mcpdiscovery.Publish(store.Dir, "127.0.0.1:9876", "private-listener-token", "http://127.0.0.1:4321")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(cleanup()) })

	status := func(args []string) string {
		t.Helper()
		command := newMCPStatusCommand()
		command.SetArgs(args)
		var output bytes.Buffer
		command.SetOut(&output)
		require.NoError(command.Execute())
		assert.NotContains(output.String(), "private-listener-token")
		return output.String()
	}
	jsonStatus := func() map[string]any {
		t.Helper()
		var rows []map[string]any
		require.NoError(json.Unmarshal([]byte(status([]string{"--json"})), &rows))
		require.Len(rows, 1)
		return rows[0]
	}
	row := jsonStatus()
	assert.Equal("http://127.0.0.1:9876/mcp", row["url"])
	assert.Equal("http://127.0.0.1:4321", row["backend_url"])
	assert.NotContains(row, "pid_unchecked")

	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	rec := records[0]
	rec.ProcessIdentityV2 = "future-v1:unavailable"
	_, err = store.Write(rec)
	require.NoError(err)

	assert.Equal(fmt.Sprintf("MCP http://127.0.0.1:9876/mcp (pid %d, unchecked)\n", rec.PID), status([]string{}))
	row = jsonStatus()
	assert.Equal(true, row["pid_unchecked"])
	assert.Equal(rec.Metadata["token_path"], row["token_path"])
}
