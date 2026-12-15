package store_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonChangesPostgreSQLCommitOrder(t *testing.T) {
	skipUnlessPostgres(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	first, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Rollback() })
	second, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Rollback() })
	_, err = second.ExecContext(ctx, "INSERT INTO persons (vcard_uid) VALUES ('early-commit')")
	require.NoError(t, err)

	// Readers still see the previous clock, but no writer can allocate
	// a later sequence until the second transaction releases the row.
	assert.Empty(t, personChangesAfter(t, st, 0))
	_, err = st.DB().ExecContext(ctx, "SELECT sequence FROM person_change_clock FOR UPDATE NOWAIT")
	var lockErr *pgconn.PgError
	require.ErrorAs(t, err, &lockErr)
	assert.Equal(t, "55P03", lockErr.Code)
	require.NoError(t, second.Commit())
	_, err = first.ExecContext(ctx, "INSERT INTO persons (vcard_uid) VALUES ('late-commit')")
	require.NoError(t, err)
	require.NoError(t, first.Commit())

	changes := personChangesAfter(t, st, 0)
	require.Len(t, changes, 2)
	assert.Equal(t, "early-commit", changes[0].VCardUID)
	assert.Equal(t, "late-commit", changes[1].VCardUID)
}
