//go:build unix

package emlx

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/fileutil"
	"golang.org/x/sys/unix"
)

func TestParseFileRefusesPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "1.emlx")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	_, err := ParseFile(path, 1<<20)
	require.ErrorIs(t, err, fileutil.ErrNotRegularFile, "opening the pipe would wait for a writer")
}
