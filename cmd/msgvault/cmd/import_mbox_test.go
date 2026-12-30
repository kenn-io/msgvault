package cmd

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrintImportResultKeepsFileNameOnOneASCIILine(t *testing.T) {
	name := "All mail\n\u2028 100% a=b.mbox"
	var out bytes.Buffer
	printImportResult(&out, filepath.Join("mail", name), 1240, true)
	line := strings.TrimSuffix(out.String(), "\n")
	assert.NotContains(t, line, "\n")
	for _, r := range line {
		assert.Less(t, r, rune(0x80), "non-ASCII rune in %q", line)
	}
	prefix := "Result: added=1240 with_errors=true file="
	require.True(t, strings.HasPrefix(line, prefix), line)
	file, err := url.PathUnescape(strings.TrimPrefix(line, prefix))
	require.NoError(t, err)
	assert.Equal(t, name, file)
}
