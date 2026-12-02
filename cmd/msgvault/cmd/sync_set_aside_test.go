package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/gmail"
)

func TestPrintSetAside(t *testing.T) {
	stop := captureStdout(t)
	printSetAside(&gmail.SyncSummary{SetAside: map[string]string{"message-1": "set aside after 5 refusals: forbidden"}})
	output := stop()
	assert.Contains(t, output, "message-1")
	assert.Contains(t, output, "forbidden")
	assert.Contains(t, output, "set aside")
}
