package api

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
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
	dir := tb.TempDir()
	require.NoError(tb, os.CopyFS(dir, fixture.files), "copy analytics fixture")
	return dir
}
