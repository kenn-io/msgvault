package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEMLDirectoryFailureOutput(t *testing.T) {
	failures := []string{"/mail/0: failed", "/mail/1: failed", "/mail/2: failed", "/mail/3: failed", "/mail/4: failed", "/mail/5: failed", "/mail/6: failed", "/mail/7: failed", "/mail/8: failed", "/mail/9: failed", "/mail/10: failed", "/mail/11: failed"}
	var got bytes.Buffer
	printDirectoryFailures(&got, failures)
	assert.Equal(t, "Not imported:\n  /mail/0: failed\n  /mail/1: failed\n  /mail/2: failed\n  /mail/3: failed\n  /mail/4: failed\n  /mail/5: failed\n  /mail/6: failed\n  /mail/7: failed\n  /mail/8: failed\n  /mail/9: failed\n  /mail/10: failed\n  /mail/11: failed\n", got.String())
	got.Reset()
	printDirectoryFailures(&got, nil)
	assert.Empty(t, got.String())
}
