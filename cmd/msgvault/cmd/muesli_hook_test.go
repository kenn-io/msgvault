package cmd

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMuesliHookNameReadsCompletionEvent(t *testing.T) {
	args := LauncherArgs([]string{filepath.Join(t.TempDir(), "msgvault-muesli-hook")})
	args = append([]string{"--home", t.TempDir()}, args[1:]...)
	var stderr strings.Builder
	err := executeRootForTest(t.Context(), strings.NewReader(`{}`), io.Discard, &stderr, args...)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "invalid Muesli completion event")
}
