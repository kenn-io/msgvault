package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSQLiteQuiescentProofsAreStoredInTheOrderTheyAreProved pins that the
// remembered proof is the one proved last, not the one that finished last.
//
// The probe proves an instant under the database's write lock, so concurrent
// pages prove instants in a definite order — but two of them could return from
// the probe in one order and reach the shared state in the other, storing an
// older proof over a newer one and making complete_through regress. Proving and
// storing therefore happen under the same lock, which is what this asserts: a
// second prover cannot get in while the first is still proving.
func TestSQLiteQuiescentProofsAreStoredInTheOrderTheyAreProved(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	base := time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)
	older, newer := base.Add(5*time.Second), base.Add(9*time.Second)

	d := &SQLiteDialect{}
	secondCalling := make(chan struct{})
	secondDone := make(chan struct{})

	// The first prover holds the write lock for a while and comes back with the
	// OLDER instant, because it read the clock before the second one did.
	first, err := d.proveQuiescentInstant(
		func() (time.Time, bool, time.Time, error) {
			go func() {
				defer close(secondDone)
				// The barrier the timeout below depends on. Without it the
				// second prover being still unscheduled is indistinguishable
				// from its being blocked, and the whole test passes on a busy
				// machine without exercising anything -- it passes even with
				// the serialisation removed outright.
				close(secondCalling)
				_, _ = d.proveQuiescentInstant(
					func() (time.Time, bool, time.Time, error) {
						return newer, true, newer, nil
					})
			}()
			<-secondCalling
			select {
			case <-secondDone:
				require.FailNow(
					"a second prover stored its proof while the first was still " +
						"proving; the two can then store out of order and the older " +
						"proof wins")
			case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the first prover holds the second until it returns
			}
			return older, true, older, nil
		})
	require.NoError(err, "first prover")
	assert.Equal(older, first.CommitBound, "the first prover publishes its own proof")

	<-secondDone

	// A probe that timed out proves nothing and falls back to the remembered
	// instant, which must be the one proved last.
	fallback, err := d.proveQuiescentInstant(
		func() (time.Time, bool, time.Time, error) {
			return time.Time{}, false, newer.Add(time.Second), nil
		})
	require.NoError(err, "timed-out probe")
	assert.Equal(newer, fallback.CommitBound,
		"the proof taken last must be the one remembered")
}

// TestPostgreSQLVisibilityFloor pins what the bound does when PostgreSQL stops
// showing it every backend.
//
// pg_stat_activity redacts other roles' rows unless the reader is a superuser
// or a member of pg_read_all_stats. A redacted backend cannot hold the bound
// back, so without this floor the bound would quietly return to the clock — the
// exact behaviour the commit bound exists to replace, arrived at by a filter
// matching nothing rather than by a decision. The floor turns that into a
// stalled feed, which is visible.
func TestPostgreSQLVisibilityFloor(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	base := time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	floor := func(d *PostgreSQLDialect, bound, start time.Time, redacted int) time.Time {
		t.Helper()
		got, err := d.visibilityFloor(bound, start, redacted)
		require.NoError(err)
		return got
	}

	t.Run("full visibility passes the live bound through", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		assert.Equal(at(5), floor(d, at(5), at(6), 0))
		assert.Equal(at(9), floor(d, at(9), at(10), 0),
			"a later call with full visibility keeps advancing")
	})

	t.Run("a redacted writer caps the bound at the last fully visible one", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		floor(d, at(5), at(6), 0)
		assert.Equal(at(5), floor(d, at(30), at(31), 1),
			"the live bound reached %s while a writer this role cannot see may have "+
				"been writing since before that; the feed must stop where its "+
				"knowledge stopped", at(30))
	})

	t.Run("the cap never widens a tighter live bound", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		floor(d, at(20), at(21), 0)
		assert.Equal(at(8), floor(d, at(8), at(9), 2),
			"a visible writer holding the bound at %s must still win: the floor is a "+
				"ceiling on trust, not a floor on the answer", at(8))
	})

	t.Run("visibility recovering resumes normal service", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		floor(d, at(5), at(6), 0)
		floor(d, at(30), at(31), 1)
		assert.Equal(at(40), floor(d, at(40), at(41), 0),
			"once every backend is visible again the bound is trustworthy again")
	})

	t.Run("never having had visibility refuses the page", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		_, err := d.visibilityFloor(at(5), at(6), 3)
		require.ErrorIs(err, ErrChangeFeedBoundUnavailable,
			"with a writer this role cannot see and no fully-visible reading ever "+
				"taken there is nothing to fall back to; publishing the live bound "+
				"anyway steps the consumer's cursor over that writer's change and "+
				"loses it for good")
		assert.Contains(err.Error(), "pg_read_all_stats",
			"the refusal must name the grant that ends it")
	})

	t.Run("a reading that finishes late does not lower the floor", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		floor(d, at(30), at(31), 0)
		// Two pages read the bound at once; this is the one that started first
		// and finished last. Recording it would move the floor BACKWARDS, and
		// the next redacted reading would publish a complete_through the feed
		// had already passed.
		floor(d, at(5), at(6), 0)
		assert.Equal(at(30), floor(d, at(50), at(51), 1),
			"the floor must follow the reading taken last, not the one that "+
				"finished last: an older reading arriving late is stale, not new "+
				"information, and letting it win makes complete_through regress")
	})

	t.Run("a refusal does not poison the floor", func(t *testing.T) {
		d := &PostgreSQLDialect{}
		_, err := d.visibilityFloor(at(5), at(6), 1)
		require.Error(err)
		assert.Equal(at(7), floor(d, at(7), at(8), 0),
			"once the invisible writer's transaction ends the feed must serve again; "+
				"a refusal is a pause, not a wedge")
	})
}

// A writer that is open when a bound read begins can commit while the read
// waits for the write lock. The proof then covers the change, so a consumer
// that starts at the commit bound never sees it. Splitting the read at that
// wait puts the commit there without timing.
func TestSQLiteStartBoundKeepsAChangeCommittedDuringTheWait(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	st, err := OpenForTest(ctx, filepath.Join(t.TempDir(), "feed.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("test", "start@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(ctx, source.ID, "start", "Start")
	require.NoError(err)
	stamp := func(name, at string) int64 {
		id, err := st.UpsertMessage(&Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: name, MessageType: "email"})
		require.NoError(err)
		_, err = st.DB().ExecContext(ctx, `UPDATE messages SET content_changed_at = ? WHERE id = ?`, at, id)
		require.NoError(err)
		return id
	}
	second := stamp("second", "2026-01-01 00:00:00.000")
	stamp("history", "2026-01-01 00:00:01.000")
	pending := stamp("pending", "2026-01-01 00:00:00.000")
	tx, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `UPDATE messages SET content_changed_at = '2026-01-01 00:00:02.000' WHERE id = ?`, pending)
	require.NoError(err)

	d, ok := st.dialect.(*SQLiteDialect)
	require.True(ok)
	conn, err := st.DB().Conn(ctx)
	require.NoError(err)
	defer func() { _ = conn.Close() }()
	before, err := d.readNewestWatermark(ctx, conn)
	require.NoError(err)
	require.NoError(tx.Commit())
	// A second batch commits before the probe sees the first one.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET content_changed_at = '2026-01-01 00:00:03.000' WHERE id = ?`, second)
	require.NoError(err)
	bounds, err := d.readWatermarkBoundsSince(ctx, conn, before)
	require.NoError(err)

	page, err := st.ListChangedMessages(ctx, ChangedMessagesFrom(bounds.StartBound), 10)
	require.NoError(err)
	var ids []int64
	for _, message := range page.Messages {
		ids = append(ids, message.ID)
	}
	assert.Contains(t, ids, pending)
	assert.Contains(t, ids, second)

	// Without a commit in between, the start is the proof itself, so an idle
	// archive replays nothing.
	before, err = d.readNewestWatermark(ctx, conn)
	require.NoError(err)
	bounds, err = d.readWatermarkBoundsSince(ctx, conn, before)
	require.NoError(err)
	assert.Equal(t, bounds.CommitBound, bounds.StartBound)

	_, err = st.GetOrCreateSource("test", "unrelated@example.test")
	require.NoError(err)
	bounds, err = d.readWatermarkBoundsSince(ctx, conn, before)
	require.NoError(err)
	assert.Equal(t, bounds.CommitBound, bounds.StartBound)

	// An open writer forces the probe to reuse a proof from before both batches.
	d.quiescentAt = before.Add(-3 * time.Second)
	writer, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	defer func() { _ = writer.Rollback() }()
	_, err = writer.ExecContext(ctx, `UPDATE messages SET content_changed_at = '2026-01-01 00:00:04.000' WHERE id = ?`, pending)
	require.NoError(err)
	bounds, err = d.ReadWatermarkBounds(ctx, st.DB())
	require.NoError(err)
	require.True(bounds.CommitBound.Before(before))
	assert.Equal(t, before, bounds.StartBound)
}
