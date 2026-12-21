package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeletionMarkAllowedThroughDaemonCLIRunner(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	assert.True(cliRunCommandAllowed([]string{"deletion", "mark", "--ids=101,102", "--undo"}))
	assert.False(cliRunCommandAllowed([]string{"deletion"}))
	assert.False(cliRunCommandAllowed([]string{"deletion", "purge", "--ids=1"}))
	assert.Equal("deletion mark", cliRunCommandWords([]string{"deletion", "--json", "mark", "--ids=1"}))
}
