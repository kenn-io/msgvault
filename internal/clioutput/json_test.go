//go:build fts5 && sqlite_vec

package clioutput

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalJSONOutputIsDeterministic(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, PrintJSON(&output, map[string]any{
		"z": 1,
		"a": map[string]int{"y": 2, "b": 1},
	}))
	text := output.String()
	assert.Less(t, strings.Index(text, `"a"`), strings.Index(text, `"z"`))
	_, inner, found := strings.Cut(text, `"a"`)
	require.True(t, found)
	assert.Less(t, strings.Index(inner, `"b"`), strings.Index(inner, `"y"`))
}
