package cachebuild

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

// publishedCaches holds the archives and caches that tests start from. A first
// build takes longer than most of the behavior tested after it, so each fixture
// is built once per test binary and copied for every test that changes it.
var publishedCaches struct {
	root string // set by TestMain, which removes it
	dirs map[string]string
}

// publishedCacheCopy returns a private copy of the archive and cache in the
// directory that build returns. Only the first call for a name runs build. The
// cache must be in "analytics", and nothing may hold the archive open.
func publishedCacheCopy(t *testing.T, name string, build func() string) string {
	t.Helper()
	dir, ok := publishedCaches.dirs[name]
	if !ok {
		dir = filepath.Join(publishedCaches.root, name)
		require.NoError(t, os.CopyFS(dir, os.DirFS(build())))
		if publishedCaches.dirs == nil {
			publishedCaches.dirs = map[string]string{}
		}
		publishedCaches.dirs[name] = dir
	}
	return copyPublishedCacheFixture(t, dir)
}

// setupPublishedSQLite is cachetest.SetupSQLite after one full build with the
// snapshot reader that the test selected.
func setupPublishedSQLite(t *testing.T) (tmp, dbPath, analyticsDir string) {
	t.Helper()
	tmp = publishedCacheCopy(t, "sqlite"+os.Getenv("MSGVAULT_FORCE_CSV_SNAPSHOT"), func() string {
		dir := cachetest.SetupSQLite(t)
		_, err := Build(t.Context(), filepath.Join(dir, "test.db"), filepath.Join(dir, "analytics"), true)
		require.NoError(t, err)
		return dir
	})
	return tmp, filepath.Join(tmp, "test.db"), filepath.Join(tmp, "analytics")
}

// publishedPolicyFixture is cachetest.PolicyFixture after one full build.
func publishedPolicyFixture(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c := cachetest.Config(publishedCacheCopy(t, "policy", func() string {
		seed, st := cachetest.PolicyFixture(t)
		_, err := Build(t.Context(), seed.DatabaseDSN(), seed.AnalyticsDir(), true)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		return seed.Data.DataDir
	}))
	st, err := store.OpenContext(t.Context(), c.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return c, st
}
