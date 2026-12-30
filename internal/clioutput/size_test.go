package clioutput

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatSize(t *testing.T) {
	assert.Equal(t, "3.2G", FormatSize(3435973837))
	assert.Equal(t, "2.0T", FormatSize(2<<40))
	assert.Equal(t, "1.0M", FormatSize(1<<20-1))
	assert.Equal(t, "1.0G", FormatSize(1<<30-1))
	assert.Equal(t, "1.0T", FormatSize(1<<40-1))
}
