package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil/logtest"
)

func TestSQLiteWriterRollbackOnPanic(t *testing.T) {
	st := openTestStore(t)
	st.DB().SetMaxOpenConns(1)
	ctx := withSQLiteWriter(t.Context())
	const insert = "INSERT INTO archive_metadata (key, value) VALUES ('panic-test', '1')"
	require.PanicsWithValue(t, "stop", func() {
		_ = st.withTxContext(ctx, func(tx *loggedTx) error {
			if _, err := tx.ExecContext(ctx, insert); err != nil {
				return err
			}
			panic("stop")
		})
	})
	require.Zero(t, st.DB().Stats().InUse)
	// Reacquiring the writer and inserting the same primary key requires
	// both the transaction and its uncommitted row to be gone.
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		_, err := tx.ExecContext(ctx, insert)
		return err
	}))
}

func TestTransactionBeginFailureLogLevel(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		name := "write"
		if snapshot {
			name = "read snapshot"
		}
		t.Run(name, func(t *testing.T) {
			for _, failure := range []string{"canceled", "deadline", "closed database"} {
				t.Run(failure, func(t *testing.T) {
					assert, require := assert.New(t), require.New(t)
					db := openLoggedMem(t)
					st := &Store{db: db}
					ctx := sqltrace.WithRequestID(t.Context(), "test-request")
					wantLevel := slog.LevelWarn.String()
					var wantErr error
					switch failure {
					case "canceled":
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						cancel()
						wantErr = context.Canceled
						wantLevel = slog.LevelDebug.String()
					case "deadline":
						var cancel context.CancelFunc
						ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Hour))
						defer cancel()
						wantErr = context.DeadlineExceeded
					case "closed database":
						require.NoError(db.Close())
					}
					logs := logtest.Capture(t)
					var err error
					if snapshot {
						_, release, beginErr := st.BeginReadSnapshotContext(ctx)
						err = beginErr
						assert.Nil(release)
					} else {
						called := false
						err = st.withTxContext(ctx, func(*loggedTx) error {
							called = true
							return nil
						})
						assert.False(called, "a failed begin must not run the transaction callback")
					}
					require.Error(err)
					if wantErr != nil {
						require.ErrorIs(err, wantErr)
					}
					record := findLogLineByMsg(t, logs, "sql tx begin failed")
					require.NotNil(record)
					assert.Equal(wantLevel, record["level"])
					assert.NotEmpty(record["error"])
					if snapshot {
						assert.Equal("test-request", record["request_id"])
						assert.Contains(record, "duration_ms")
					}
				})
			}
		})
	}
}

func TestTransactionRollbackFailureWarning(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rollbackErr error
		warn        bool
	}{
		{"canceled", fmt.Errorf("rollback: %w", context.Canceled), false},
		{"deadline", context.DeadlineExceeded, true},
		{"bad connection", driver.ErrBadConn, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sql.OpenDB(&rollbackSignalConnector{
				rolledBack:  make(chan struct{}),
				once:        &sync.Once{},
				rollbackErr: tc.rollbackErr,
			})
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			st := &Store{db: newLoggedDB(db, identityRebind), dialect: &SQLiteDialect{}}
			logs := logtest.Capture(t)
			err := st.withTxContext(t.Context(), func(*loggedTx) error { return context.Canceled })
			require.ErrorIs(t, err, context.Canceled)
			record := findLogLineByMsg(t, logs, "sql tx rollback failed")
			assert.Equal(t, tc.warn, record["level"] == slog.LevelWarn.String())
		})
	}
}
