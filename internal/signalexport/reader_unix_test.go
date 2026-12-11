//go:build unix

package signalexport

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReaderRejectsFIFO(t *testing.T) {
	for _, name := range []string{"metadata.json", "main.jsonl"} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			root := fixture(t)
			path := filepath.Join(root, name)
			require.NoError(os.Remove(path))
			require.NoError(syscall.Mkfifo(path, 0600))
			r, err := openReader(t.Context(), root)
			if r != nil {
				_ = r.Close()
			}
			require.ErrorContains(err, name)
			require.ErrorContains(err, "regular file")
		})
	}
}
