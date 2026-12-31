package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArchiveVersionChangesWhenReaderReopens(t *testing.T) {
	st := openTestStore(t)
	ctx := t.Context()
	before, err := st.ArchiveVersionContext(ctx)
	require.NoError(t, err)
	require.NoError(t, st.version.conn.Close())
	_, err = st.ArchiveVersionContext(ctx)
	require.ErrorIs(t, err, sql.ErrConnDone)
	reopened, err := st.ArchiveVersionContext(ctx)
	require.NoError(t, err)
	require.NotEqual(t, before, reopened)
}
