package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/gmail"
)

func TestPrintSetAside(t *testing.T) {
	stop := captureStdout(t)
	printSetAside(nil)
	printSetAside(&gmail.SyncSummary{SetAside: map[string]string{"message-1": "set aside after 5 refusals: forbidden (403): {\n  \"error\": \"forbidden\"\n}"}})
	output := stop()
	assert.Equal(t, "Items failed:\n  message-1: set aside after 5 refusals: forbidden (403)\n", output)
}
