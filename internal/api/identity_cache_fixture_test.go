package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
)

type identityCacheFixtureOptions struct {
	sources        string
	unsentMessages string
	meetingGroups  string
}

func identityFixtureProjection(dataset string) string {
	if dataset == "message_recipients" {
		return "*, NULL::VARCHAR AS email_address, false AS is_relayed"
	}
	return "*"
}

// ensureIdentityCacheFixtureDatasets keeps hand-built API fixtures compatible
// with the current cache contract by deriving the identity datasets from
// the fixture's raw Parquet tables with the production builder. The derived
// relationship_activity dataset is a live dependency of the people, domain,
// participant-grouping, and timeline read paths, so an empty stand-in would
// make those queries return no rows.
func ensureIdentityCacheFixtureDatasets(
	tb testing.TB,
	db *sql.DB,
	analyticsDir string,
	options identityCacheFixtureOptions,
) {
	tb.Helper()
	mailboxDir := filepath.Join(analyticsDir, "mailbox_state")
	require.NoError(tb, os.MkdirAll(mailboxDir, 0o755))
	_, mailboxErr := db.ExecContext(tb.Context(), "COPY (SELECT 0::BIGINT AS message_id,'unknown' AS inbox_state,'unknown' AS read_state WHERE FALSE) TO '"+filepath.ToSlash(filepath.Join(mailboxDir, "state.parquet"))+"' (FORMAT PARQUET)")
	require.NoError(tb, mailboxErr)

	personDisplayNamesDir := filepath.Join(analyticsDir, "person_display_names")
	require.NoError(tb, os.MkdirAll(personDisplayNamesDir, 0o755), "create person_display_names fixture directory")
	personDisplayNamesPath := filepath.ToSlash(filepath.Join(personDisplayNamesDir, "person_display_names.parquet"))
	_, err := db.ExecContext(tb.Context(), fmt.Sprintf(
		"COPY (SELECT 0::BIGINT AS participant_id, 0::BIGINT AS person_id, ''::VARCHAR AS display_name WHERE false) TO '%s' (FORMAT PARQUET)",
		personDisplayNamesPath,
	))
	require.NoError(tb, err, "write empty person_display_names fixture dataset")
	buildOptions := identityindex.BuildOptions{
		Mode:           identityindex.ModeFull,
		StagedBaseRoot: analyticsDir,
		OutputRoot:     analyticsDir,
		UnsentMessages: options.unsentMessages,
		MeetingGroups:  options.meetingGroups,
	}
	_, err = identityindex.Build(tb.Context(), duckdbutil.DB{DB: db}, buildOptions)
	require.NoError(tb, err, "derive identity fixture datasets")
}

type analyticsFixture struct {
	mu    sync.Mutex
	files fstest.MapFS
}

var analyticsFixtures sync.Map

// cachedAnalyticsFixture returns a new directory holding the Parquet files that
// build writes. Files are built once per key and copied for each test, because
// deriving the relationship index costs far more than most tests that read it.
// The key must cover every input that build uses.
func cachedAnalyticsFixture(tb testing.TB, key string, build func(dir string)) string {
	tb.Helper()
	dir := tb.TempDir()
	copyAnalyticsFixture(tb, dir, key, build)
	return dir
}

func copyAnalyticsFixture(tb testing.TB, target, key string, build func(dir string)) {
	tb.Helper()
	value, _ := analyticsFixtures.LoadOrStore(key, &analyticsFixture{})
	fixture, ok := value.(*analyticsFixture)
	require.True(tb, ok, "analytics fixture cache entry type")
	func() {
		// A build that fails its test leaves files nil, so the next test retries.
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if fixture.files != nil {
			return
		}
		dir := tb.TempDir()
		build(dir)
		files := fstest.MapFS{}
		require.NoError(tb, fs.WalkDir(os.DirFS(dir), ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
			files[path] = &fstest.MapFile{Data: data, Mode: 0o600}
			return err
		}))
		fixture.files = files
	}()
	require.NoError(tb, os.CopyFS(target, fixture.files), "copy analytics fixture")
	// The dataset fingerprint covers file times, so each copy needs its own.
	fingerprint, err := cachepub.CacheDatasetFingerprint(target)
	require.NoError(tb, err)
	editCacheState(tb, target, func(state *cachepub.CacheSyncState) { state.DatasetFingerprint = fingerprint })
}

// editCacheState changes the committed state, as publishing a new cache does.
func editCacheState(tb testing.TB, analyticsDir string, edit func(*cachepub.CacheSyncState)) {
	tb.Helper()
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	require.NoError(tb, err)
	edit(&state)
	data, err := json.Marshal(state)
	require.NoError(tb, err)
	require.NoError(tb, os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))
}

// cacheRevision returns the revision that Explore reports for srv's cache. It
// costs far less than an Explore request.
func cacheRevision(tb testing.TB, srv *Server) string {
	tb.Helper()
	engine, ok := srv.QueryEngine().(interface{ AnalyticsDir() string })
	require.True(tb, ok, "engine reads a committed cache")
	state, err := cachepub.ReadCacheSyncState(engine.AnalyticsDir())
	require.NoError(tb, err)
	return state.Revision()
}

// fixtureEngineOptions suits fixtures of a few rows, where more DuckDB threads
// only spend CPU on waking up.
var fixtureEngineOptions = query.DuckDBOptions{Threads: 1}

type sharedEngine struct {
	mu     sync.Mutex
	dir    string
	engine *analytics.Engine
}

// An engine runs one query at a time, so parallel tests take turns between two.
const sharedEnginesPerKey = 2

var (
	sharedEngines    sync.Map
	sharedEngineTurn atomic.Uint32
)

// sharedAnalyticsEngine returns an engine that other tests with this key also
// use, because opening one costs more than most tests that read it. A test that
// changes the cache files, closes its engine, or runs in a synctest bubble needs
// its own over cachedAnalyticsFixture instead.
func sharedAnalyticsEngine(tb testing.TB, key string, build func(dir string)) *analytics.Engine {
	tb.Helper()
	value, _ := sharedEngines.LoadOrStore(fmt.Sprintf("%s #%d", key, sharedEngineTurn.Add(1)%sharedEnginesPerKey), &sharedEngine{})
	shared, ok := value.(*sharedEngine)
	require.True(tb, ok, "shared engine entry type")
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.engine != nil {
		return shared.engine
	}
	if shared.dir == "" {
		dir, err := os.MkdirTemp("", "msgvault-api-analytics-") //nolint:usetesting // The engine outlives the test that opens it.
		require.NoError(tb, err)
		copyAnalyticsFixture(tb, dir, key, build)
		shared.dir = dir
	}
	engine, err := analytics.Open(context.WithoutCancel(tb.Context()), shared.dir, "", nil, fixtureEngineOptions)
	require.NoError(tb, err)
	shared.engine = engine
	return engine
}

func TestMain(m *testing.M) {
	duckdbutil.SkipExtensionSignaturesForTest()
	code := m.Run()
	sharedEngines.Range(func(_, value any) bool {
		if shared, ok := value.(*sharedEngine); ok {
			if shared.engine != nil {
				_ = shared.engine.Close()
			}
			_ = os.RemoveAll(shared.dir)
		}
		return true
	})
	os.Exit(code)
}
