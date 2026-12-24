package parquettest

import (
	"encoding/json/v2"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/cachepub"
)

func WritePolicyCacheState(t *testing.T, dir string, state cachepub.CacheSyncState) {
	t.Helper()
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(dir), data, 0600))
}
