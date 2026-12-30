package query

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
)

func TestFastSearchPublicationWithoutSQLiteOrDirectory(t *testing.T) {
	st, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(dir), []byte(`{}`), 0600))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	e := &DuckDBEngine{analyticsDir: dir, policyStore: st}
	_, _, err = e.fastSearchPublication(t.Context())
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, cachepub.CacheDrifted, unavailable.Readiness)
	e.analyticsDir = ""
	_, invalid, err := e.fastSearchPublication(t.Context())
	require.NoError(t, err)
	assert.False(t, invalid)
}
