package cmd

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEMLDirectoryFailureOutput(t *testing.T) {
	var failures []string
	var want bytes.Buffer
	want.WriteString("Not imported:\n")
	for i := range 12 {
		failure := fmt.Sprintf("/mail/%d: failed", i)
		failures = append(failures, failure)
		fmt.Fprintf(&want, "  %s\n", failure)
	}
	var got bytes.Buffer
	printDirectoryFailures(&got, failures)
	assert.Equal(t, want.String(), got.String())
	got.Reset()
	printDirectoryFailures(&got, nil)
	assert.Empty(t, got.String())
}
