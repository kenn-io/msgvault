package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestImportInstagramAllowedThroughDaemonCLIRunner(t *testing.T) {
	t.Parallel()
	assert.True(t, cliRunCommandAllowed([]string{"import-instagram", "--account", "orbit.example", "--self-name", "Nova Example", "/export"}))
}
