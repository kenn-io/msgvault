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

// smallDuckDB opens a database for the few rows a test reads. The default starts
// one thread for each core and hashes every extension it loads.
const smallDuckDB = "?threads=1&async_threads=1&allow_unsigned_extensions=true"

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

// publishedPendingMessageArchive holds message 1 without a send time, which a
// cache leaves out, and message 2, which the cache holds.
func publishedPendingMessageArchive(t *testing.T) string {
	t.Helper()
	return publishedCacheCopy(t, "pending", func() string {
		c, st := cachetest.OpenAnalyticsStore(t)
		_, err := st.DB().ExecContext(t.Context(), `
			INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'owner@example.com');
			INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
				VALUES (1, 1, 'thread', 'email_thread');
			INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
				VALUES (1, 1, 'pending', 1, 'email', NULL),
				       (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00');
			INSERT INTO labels (id, name) VALUES (1, 'synthetic');
		`)
		require.NoError(t, err)
		_, err = Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		return c.Data.DataDir
	})
}
