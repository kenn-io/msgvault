package export

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

const downloadMarkerText = "ZoneId=3"

func readDownloadMarker(t *testing.T, path string) string {
	t.Helper()
	marker, err := os.ReadFile(path + ":Zone.Identifier")
	require.NoError(t, err)
	return string(marker)
}
