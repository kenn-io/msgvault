package store_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonChangesPostgreSQLCommitOrder(t *testing.T) {
	skipUnlessPostgres(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	second, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Rollback() })
	var writer sync.WaitGroup
	t.Cleanup(writer.Wait)

	first, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Rollback() })
	var firstPID int
	require.NoError(t, first.QueryRowContext(ctx,
		"INSERT INTO persons (vcard_uid) VALUES ('early-commit') RETURNING pg_backend_pid()").Scan(&firstPID))

	// A plain sequence would let the second writer publish ahead of the first.
	var insertErr error
	writer.Go(func() {
		_, insertErr = second.ExecContext(ctx, "INSERT INTO persons (vcard_uid) VALUES ('late-commit')")
	})
	waitForPostgreSQLBlockedPID(ctx, t, st, firstPID, "INSERT INTO persons",
		"second writer must wait for the first to release the clock")
	require.NoError(t, first.Commit())
	writer.Wait()
	require.NoError(t, insertErr)

	changes := personChangesAfter(t, st, 0)
	require.Len(t, changes, 1)
	assert.Equal(t, "early-commit", changes[0].VCardUID)
	require.NoError(t, second.Commit())
	resumed := personChangesAfter(t, st, changes[0].Sequence)
	require.Len(t, resumed, 1)
	assert.Equal(t, "late-commit", resumed[0].VCardUID)
}
