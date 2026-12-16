//go:build !cgo

package sqliteutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenReadOnlyDatabaseWithoutCGO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.sqlite")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	_, err := OpenReadOnlyDatabase(t.Context(), path)
	require.ErrorContains(t, err, "CGO")
}
