package store

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

func TestOpenContextCanceledBeforeOpening(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "msgvault.db")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	st, err := OpenContext(ctx, dbPath)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, st)
	_, err = os.Stat(dbPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestReadArchiveMetadataRevisionContextPropagatesCancellation(t *testing.T) {
	db, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = db.DerivedDataRevisionContext(ctx)

	assert.ErrorIs(t, err, context.Canceled)
}

func TestOpenReadOnlyContextCanceledBeforeOpening(t *testing.T) {
	require := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "msgvault.db")
	st, err := OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	require.NoError(st.Close())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	st, err = OpenReadOnlyContext(ctx, dbPath)

	require.ErrorIs(err, context.Canceled)
	assert.Nil(t, st)
}

func TestSQLiteOpenReleasesPoolOnTracePanic(t *testing.T) {
	// A named in-memory database survives until the last connection closes.
	// A leaked pool during PRAGMA database_list would keep the marker alive.
	dsn := "file:" + rand.Text() + "?mode=memory&cache=shared"
	keeper, err := OpenContext(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = keeper.CloseForTest() })
	_, err = keeper.DB().ExecContext(t.Context(), "CREATE TABLE marker (id INTEGER)")
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(&panicSyncLogWriter{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := sqltrace.WithLogger(t.Context(), logger, sqltrace.Options{FullTrace: true})
	require.PanicsWithValue(t, "log failed", func() { _, _ = OpenContext(ctx, dsn) })
	require.NoError(t, keeper.CloseForTest())
	retry, err := OpenContext(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = retry.CloseForTest() })
	var count int
	require.NoError(t, retry.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='marker'").Scan(&count))
	assert.Zero(t, count)
}

func TestPostgresReadOnlyOpenReleasesPoolOnTracePanic(t *testing.T) {
	dbURL, err := url.Parse(skipUnlessPostgresInternal(t))
	require.NoError(t, err)
	app := rand.Text()
	query := dbURL.Query()
	query.Set("application_name", app)
	dbURL.RawQuery = query.Encode()
	// The directory projection probe is logged before the reader is returned.
	logger := slog.New(slog.NewTextHandler(&panicSyncLogWriter{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := sqltrace.WithLogger(t.Context(), logger, sqltrace.Options{FullTrace: true})
	require.PanicsWithValue(t, "log failed", func() { _, _ = OpenReadOnlyContext(ctx, dbURL.String()) })
	retry, err := OpenReadOnlyContext(t.Context(), dbURL.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = retry.Close() })
	// PostgreSQL can still be processing the first client's disconnect.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var sessions int
		err := retry.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE application_name=$1", app).Scan(&sessions)
		require.NoError(c, err)
		assert.Equal(c, 1, sessions)
	}, 5*time.Second, 10*time.Millisecond)
}
