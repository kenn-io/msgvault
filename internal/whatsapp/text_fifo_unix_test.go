//go:build unix

package whatsapp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLoadTextRejectsNamedPipe(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "chat.txt")
	require.NoError(unix.Mkfifo(path, 0600))
	_, err := LoadText(t.Context(), path, textOptions())
	require.ErrorContains(err, "TXT input must be a regular file")
}
