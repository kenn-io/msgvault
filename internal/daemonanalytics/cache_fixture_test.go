package daemonanalytics

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

// publishedArchive is an archive with one message and a cache that is up to
// date with it. TestMain sets root and removes it. The first test that needs
// the archive builds it, because a build takes longer than most of the behavior
// tested after it.
var publishedArchive struct {
	root string
	dir  string
}

// publishedStore opens a private copy of publishedArchive.
func publishedStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	if publishedArchive.dir == "" {
		seed, st := cachetest.SingleMessageStore(t)
		_, err := cachebuild.Build(t.Context(), seed.DatabaseDSN(), seed.AnalyticsDir(), true)
		require.NoError(t, err)
		require.NoError(t, st.Close())
		dir := filepath.Join(publishedArchive.root, "published")
		require.NoError(t, os.CopyFS(dir, os.DirFS(seed.Data.DataDir)))
		publishedArchive.dir = dir
	}
	c := cachetest.Config(t.TempDir())
	// More DuckDB threads only spend CPU on waking up for one message.
	c.Analytics.QueryThreads = 1
	require.NoError(t, os.CopyFS(c.Data.DataDir, os.DirFS(publishedArchive.dir)))
	// The dataset fingerprint covers file times, so each copy needs its own.
	fingerprint, err := cachepub.CacheDatasetFingerprint(c.AnalyticsDir())
	require.NoError(t, err)
	editCacheState(t, c, func(state *cachepub.CacheSyncState) { state.DatasetFingerprint = fingerprint })
	st, err := store.OpenForTest(t.Context(), c.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return c, st
}

// stalePublishedStore is publishedStore with a message that arrived after the
// cache was published, so the publication is usable but stale.
func stalePublishedStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c, st := publishedStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at)
			VALUES (2, 1, 1, 'message-2', 'email', '2024-01-02 00:00:00')`)
	require.NoError(t, err, "insert unpublished message")
	return c, st
}

// editCacheState changes the marker that commits a cache. The returned function
// puts the old marker back, as a builder that publishes the cache does.
func editCacheState(t *testing.T, c *config.Config, edit func(*cachepub.CacheSyncState)) func() error {
	t.Helper()
	state, err := cachepub.ReadCacheSyncState(c.AnalyticsDir())
	require.NoError(t, err)
	restore := withholdCacheState(t, c)
	edit(&state)
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(c.AnalyticsDir()), encoded, 0o600))
	return restore
}

// withholdCacheState removes the marker, which makes the cache unusable. The
// returned function puts it back.
func withholdCacheState(t *testing.T, c *config.Config) func() error {
	t.Helper()
	path := cachepub.CacheStatePath(c.AnalyticsDir())
	state, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	return func() error { return os.WriteFile(path, state, 0o600) }
}
