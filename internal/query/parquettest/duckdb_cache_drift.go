package parquettest

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/cachepub"
)

// RepublishCacheState recommits the cache state after an out-of-band
// Parquet rewrite, simulating an atomic live cache publication as build-cache
// performs it: the dataset fingerprint matches the new files and the
// publication watermarks advance so the committed revision changes.
func RepublishCacheState(t *testing.T, analyticsDir string) {
	t.Helper()
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	require.NoError(t, err, "read cache state")
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	require.NoError(t, err, "fingerprint swapped cache")
	state.DatasetFingerprint = fingerprint
	state.LastSyncAt = state.LastSyncAt.Add(time.Minute)
	state.PublishedAt = state.PublishedAt.Add(time.Minute)
	data, err := json.Marshal(state)
	require.NoError(t, err, "marshal cache state")
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600), "write cache state")
}

// RewriteParquet overwrites an existing Parquet file with a new schema
// and rows, simulating an out-of-band cache rebuild.
func RewriteParquet(t *testing.T, path, columns, values string) {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err, "open duckdb")
	defer func() { _ = db.Close() }()
	WriteTableParquet(t, db, EscapePath(path), columns, values, false)
}

func FirstRequiredParquet(t *testing.T, analyticsDir, dir string) string {
	t.Helper()
	var match string
	err := filepath.WalkDir(filepath.Join(analyticsDir, dir),
		func(path string, entry os.DirEntry, walkErr error) error {
			require.NoError(t, walkErr)
			if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".parquet") {
				match = path
				return filepath.SkipAll
			}
			return nil
		},
	)
	require.NoError(t, err, "walk parquet files")
	if match != "" {
		return match
	}
	require.FailNow(t, "required parquet file not found", "dir %s", dir)
	return ""
}
