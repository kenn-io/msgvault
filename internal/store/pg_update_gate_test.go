package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// waitForPostgreSQLBlockedBy waits for any backend to be blocked by blockerPID
// on a statement containing queryFragment. Unlike storetest.WaitForPostgreSQLBlockedPID
// it reports rather than asserts, for interleavings where the wait is the
// expected behavior of a fixed build but its absence is the symptom under test
// rather than a broken fixture.
func waitForPostgreSQLBlockedBy(
	ctx context.Context,
	t *testing.T,
	st *store.Store,
	blockerPID int,
	queryFragment string,
) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var blockedPID int
		if err := st.DB().QueryRowContext(ctx, `SELECT COALESCE(MIN(pid), 0)
			FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid))
			  AND POSITION($2 IN query) > 0`,
			blockerPID, queryFragment).Scan(&blockedPID); err == nil &&
			blockedPID > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond) //nolint:kennlint // sleeptest: polls PostgreSQL lock state
	}
	return false
}

// postgreSQLUpdateGate stalls every UPDATE of one row inside its transaction,
// after the row lock is taken and before COMMIT, until release is called. It
// is built from a BEFORE UPDATE trigger that waits on a transaction advisory
// lock the gate's own connection holds; goroutines started through run are
// waited for during cleanup so a stalled one cannot outlive the test.
type postgreSQLUpdateGate struct {
	t         *testing.T
	holder    *sql.Conn
	key       int64
	holderPID int
	locked    bool
	finished  []<-chan struct{}
}

func openPostgreSQLUpdateGate(
	ctx context.Context, t *testing.T, st *store.Store,
	key int64, table string, rowID int64, name string,
) *postgreSQLUpdateGate {
	t.Helper()
	requirements := require.New(t)
	holder, err := st.DB().Conn(ctx)
	requirements.NoError(err, "reserve advisory-lock connection")
	gate := &postgreSQLUpdateGate{t: t, holder: holder, key: key, locked: true}
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		gate.release(context.WithoutCancel(t.Context()))
		for _, finished := range gate.finished {
			storetest.WaitForPostgreSQLTestGoroutine(t, finished)
		}
		_ = holder.Close()
	})
	_, err = holder.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key)
	requirements.NoError(err, "hold update gate")
	requirements.NoError(holder.QueryRowContext(ctx,
		`SELECT pg_backend_pid()`).Scan(&gate.holderPID), "read gate holder PID")
	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`
		CREATE FUNCTION %[1]s() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%[2]d);
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER %[1]s
		BEFORE UPDATE ON %[3]s
		FOR EACH ROW
		WHEN (OLD.id = %[4]d)
		EXECUTE FUNCTION %[1]s()
	`, name, key, table, rowID))
	requirements.NoError(err, "install update gate trigger")
	return gate
}

// run starts fn on a goroutine the gate waits for at cleanup.
func (g *postgreSQLUpdateGate) run(fn func()) {
	finished := make(chan struct{})
	g.finished = append(g.finished, finished)
	go func() {
		defer close(finished)
		fn()
	}()
}

// release opens the gate; it is idempotent so cleanup can call it again.
func (g *postgreSQLUpdateGate) release(ctx context.Context) {
	if !g.locked {
		return
	}
	g.locked = false
	_, err := g.holder.ExecContext(
		ctx,
		`SELECT pg_advisory_unlock($1)`, g.key)
	assert.NoError(g.t, err, "release update gate")
}
