package email

import (
	"archive/zip"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// WriteZip writes the named mail files into a ZIP export.
func WriteZip(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err, "create zip")
	defer func() { _ = f.Close() }()

	zw := zip.NewWriter(f)
	for name, content := range entries {
		w, err := zw.Create(name)
		require.NoError(t, err, "create zip entry %q", name)
		_, err = w.Write([]byte(content))
		require.NoError(t, err, "write zip entry %q", name)
	}
	require.NoError(t, zw.Close(), "close zip")
}
