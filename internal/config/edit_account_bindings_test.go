package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBindAccountSchedulesSeparatesBlocksAfterFinalComment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"reader@example.test\"\n# final comment"), 0o600))
	snapshot, err := ReadConfigFile(path)
	require.NoError(t, err)
	_, err = BindAccountSchedules(path, snapshot.ETag, [][]AccountSchedule{{
		{SourceType: "gmail", Source: "reader@example.test"},
		{SourceType: "imap", Source: "reader@example.test"},
	}})
	require.NoError(t, err)
	saved, err := Load(path, "")
	require.NoError(t, err)
	require.Len(t, saved.Accounts, 2)
	assert.Equal(t, "gmail", saved.Accounts[0].SourceType)
	assert.Equal(t, "imap", saved.Accounts[1].SourceType)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "# final comment\n[[accounts]]")
}
