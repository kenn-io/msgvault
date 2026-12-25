package textutil

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTableWriterDropsOSCSequencesWithWideText(t *testing.T) {
	var out bytes.Buffer
	w := NewTableWriter(&out)
	// 本 encodes with a 0x9C byte, which also terminates an OSC string.
	_, err := fmt.Fprintf(w, "%s\t%d\n", "\x1b]0;日本語\x07予定", 1)
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	assert.Equal(t, "予定  1\n", out.String())
}
