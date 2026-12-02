package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/gmail"
)

func TestPrintSetAside(t *testing.T) {
	stop := captureStdout(t)
	printSetAside(&gmail.SyncSummary{SetAside: map[string]string{"message-1": "set aside after 5 refusals: Gmail refused access"}})
	output := stop()
	assert.Contains(t, output, "message-1")
	assert.Contains(t, output, "Gmail refused access")
	assert.Contains(t, output, "set aside")
}
