package export

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const downloadMarkerText = ";msgvault;"

func readDownloadMarker(t *testing.T, path string) string {
	t.Helper()
	marker := make([]byte, 256)
	n, err := unix.Getxattr(path, "com.apple.quarantine", marker)
	require.NoError(t, err)
	return string(marker[:n])
}
