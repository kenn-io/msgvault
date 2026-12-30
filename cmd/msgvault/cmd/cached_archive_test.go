package cmd

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

// cachedArchive is an archive with a current analytics cache that several tests
// start from. Building even a one-message cache takes hundreds of milliseconds,
// so the first test builds it and every test works on its own copy.
type cachedArchive struct {
	seed  func(*testing.T, *store.Store)
	once  sync.Once
	files []cachedArchiveFile
}

// seededArchive is an archive without a cache that many tests start from. Copying
// it saves each test from compiling and running the same inserts.
type seededArchive struct {
	seed func(*testing.T, *store.Store)
	once sync.Once
	data []byte
}

// emptyArchive has the current schema and no rows.
var emptyArchive = seededArchive{seed: func(*testing.T, *store.Store) {}}

// open returns a private copy at dbPath, which must not exist yet.
func (a *seededArchive) open(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	a.place(t, dbPath)
	st, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// place writes a private copy to dbPath without opening it. A command that
// finds an archive there does not have to create the schema.
func (a *seededArchive) place(t *testing.T, dbPath string) {
	t.Helper()
	a.once.Do(func() {
		source := filepath.Join(t.TempDir(), "msgvault.db")
		st := testutil.NewSQLiteTestStoreAt(t, source)
		a.seed(t, st)
		// Closing the only connection folds the write-ahead log into the archive file.
		require.NoError(t, st.Close())
		var err error
		a.data, err = os.ReadFile(source)
		require.NoError(t, err)
	})
	require.NotEmpty(t, a.data, "the test that seeded this archive failed")
	require.NoFileExists(t, dbPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o700))
	require.NoError(t, os.WriteFile(dbPath, a.data, 0o600))
}

type cachedArchiveFile struct {
	path     string
	content  []byte
	modified time.Time
}

// open returns a private copy of the archive and its cache.
func (a *cachedArchive) open(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	cfg, st, publish := a.openUncached(t)
	publish()
	return cfg, st
}

// openUncached returns a private copy of the archive alone. Calling publish adds
// its cache.
func (a *cachedArchive) openUncached(t *testing.T) (cfg *config.Config, st *store.Store, publish func()) {
	t.Helper()
	a.once.Do(func() { a.build(t) })
	require.NotEmpty(t, a.files, "the test that built this archive failed")
	cfg = cachetest.Config(t.TempDir())
	copyFiles := func(cache bool) {
		for _, file := range a.files {
			if inCache := filepath.Dir(file.path) != "."; inCache != cache {
				continue
			}
			path := filepath.Join(cfg.Data.DataDir, file.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, file.content, 0o600))
			// The cache marker records the modification time of each dataset file.
			require.NoError(t, os.Chtimes(path, file.modified, file.modified))
		}
	}
	copyFiles(false)
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return cfg, st, func() { copyFiles(true) }
}

func (a *cachedArchive) build(t *testing.T) {
	t.Helper()
	cfg := cachetest.Config(t.TempDir())
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	a.seed(t, st)
	// Closing the only connection folds the write-ahead log into the archive file.
	require.NoError(t, st.Close())
	_, err := cachebuild.Build(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(t, err)
	var files []cachedArchiveFile
	require.NoError(t, filepath.WalkDir(cfg.Data.DataDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(cfg.Data.DataDir, path)
		files = append(files, cachedArchiveFile{path: relative, content: content, modified: info.ModTime()})
		return err
	}))
	a.files = files
}

// singleMessageArchive holds one message and one unused label.
var singleMessageArchive = cachedArchive{seed: func(t *testing.T, st *store.Store) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at, size_estimate)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00', 10);
		INSERT INTO labels (id, name) VALUES (1, 'synthetic');`)
	require.NoError(t, err)
}}
