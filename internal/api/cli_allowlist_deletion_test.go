package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeletionMarkMissingAllowedThroughDaemonCLIRunner(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	assert.True(cliRunCommandAllowed([]string{"deletion", "mark-missing", "--source-id=1", "--dry-run", "present.txt"}))
	assert.False(cliRunCommandAllowed([]string{"deletion"}))
	assert.False(cliRunCommandAllowed([]string{"deletion", "purge", "--ids=1"}))
	assert.Equal("deletion mark-missing", cliRunCommandWords([]string{"deletion", "--json", "mark-missing", "present.txt"}))
}
