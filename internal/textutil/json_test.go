package textutil

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stored message keys and digests depend on these exact bytes.
func TestJSONStringsMatchesMarshal(t *testing.T) {
	t.Parallel()
	for _, parts := range [][]string{
		{}, {""}, {"a", "", "b"}, {`quote " and \ slash /`, "line\nbreak\ttab\x00\x1f\x7f"},
		{"<html>&amp;", "\u2028\u2029", "café 日本語 😀", "\ufffd"},
	} {
		want, err := json.Marshal(parts)
		require.NoError(t, err)
		assert.Equal(t, string(want), JSONStrings(parts...))
	}
}

func TestJSONStringsKeepsInvalidUTF8KeysApart(t *testing.T) {
	t.Parallel()
	first, second := JSONStrings("caf\xe9", "one"), JSONStrings("caf\xe9", "two")
	assert.JSONEq(t, `["caf\ufffd","one"]`, first)
	assert.NotEqual(t, first, second)
}
