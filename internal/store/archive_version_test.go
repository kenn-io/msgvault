package store_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestArchiveVersion(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	version := func() string {
		t.Helper()
		v, err := st.ArchiveVersionContext(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, v)
		return v
	}
	before := version()
	_, err := st.LoopMarksContext(ctx)
	require.NoError(t, err)
	if !st.IsPostgreSQL() {
		assert.Equal(t, before, version())
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := st.ArchiveVersionContext(canceled)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, before, version(), "canceling one read must not invalidate other readers")
	}
	_, err = st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	assert.NotEqual(t, before, version())
}

// Windows cannot delete a database that a connection still holds open.
func TestArchiveVersionReleasesDatabaseOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	_, err := st.ArchiveVersionContext(t.Context())
	require.NoError(t, err)
	require.NoError(t, st.CloseForTest())
	require.NoError(t, os.Remove(path))
}
