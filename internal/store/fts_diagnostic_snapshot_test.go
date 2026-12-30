package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pause real database queries at a chosen read, including inside the driver
// during cancellation. Reuse the Gmail snapshot test helpers while keeping the
// actual SQLite and PostgreSQL queries and transaction behavior.
type ftsDiagnosticGateConnector struct {
	driver.Connector
}

func (c *ftsDiagnosticGateConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &ftsDiagnosticGateConn{gmailAuditSnapshotConn: &gmailAuditSnapshotConn{Conn: conn}}, nil
}

type ftsDiagnosticGateConn struct {
	*gmailAuditSnapshotConn
}

type ftsDiagnosticGateKey struct{}

// ftsDiagnosticGate pauses the first statement containing marker that a
// context carrying the gate issues. Other contexts pass through, so one
// archive can serve several gates.
type ftsDiagnosticGate struct {
	*gmailAuditSnapshotGate

	marker string
}

func gateFTSDiagnostic(ctx context.Context, marker string, targetID int64) (context.Context, *ftsDiagnosticGate) {
	gate := &ftsDiagnosticGate{gmailAuditSnapshotGate: newGmailAuditSnapshotGate(targetID), marker: marker}
	return context.WithValue(ctx, ftsDiagnosticGateKey{}, gate), gate
}

func (c *ftsDiagnosticGateConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if gate, ok := ctx.Value(ftsDiagnosticGateKey{}).(*ftsDiagnosticGate); ok && strings.Contains(query, gate.marker) && (gate.targetID == 0 || gate.gatesTargetQuery(args)) {
		if err := gate.hold(ctx); err != nil {
			return nil, err
		}
	}
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return queryer.QueryContext(ctx, query, args)
}

func newFTSDiagnosticGateStore(t *testing.T) *Store {
	t.Helper()
	var st *Store
	var connector driver.Connector
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
		cfg, err := postgresConnConfig(st.dbPath, false)
		require.NoError(t, err)
		connector = stdlib.GetConnector(*cfg)
	} else {
		st = sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "fts-diagnostic.db"))
		connector = &gmailAuditSnapshotSQLiteConnector{driver: st.db.Driver(), dsn: st.dbPath + testSQLiteParams}
	}
	db := sql.OpenDB(&ftsDiagnosticGateConnector{Connector: connector})
	db.SetMaxOpenConns(4)
	replaceTestStoreDB(t, st, db)
	return st
}

func seedFTSDiagnosticGateMessage(t *testing.T, st *Store) int64 {
	t.Helper()
	source, err := st.GetOrCreateSource("gmail", "fts-snapshot@example.test")
	require.NoError(t, err)
	id := seedGmailAuditSnapshotMessage(t, st, source.ID, "synthetic", "sender@example.test")
	require.NoError(t, st.IndexStoredMessageContext(t.Context(), id))
	return id
}

func TestFTSDiagnosticConcurrentWriteUsesOneSnapshot(t *testing.T) {
	a, r := assert.New(t), require.New(t)
	marker := "FROM messages_fts WHERE rowid = ?"
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		marker = "search_fts_fields IS NOT DISTINCT"
	}
	st := newFTSDiagnosticGateStore(t)
	id := seedFTSDiagnosticGateMessage(t, st)
	gated, gate := gateFTSDiagnostic(t.Context(), marker, 0)
	ctx, cancel := context.WithTimeout(gated, 15*time.Second)
	defer cancel()
	type result struct {
		report FTSDiagnosticReport
		err    error
	}
	done := make(chan result, 1)
	go func() { report, err := st.DiagnoseFTSContext(ctx, FTSDiagnosticOptions{}); done <- result{report, err} }()
	select {
	case <-gate.paused:
	case <-ctx.Done():
		r.FailNow("diagnostic did not reach document comparison")
	}
	// The expected body has already been read. Rewrite and reindex before the
	// indexed document read: without one snapshot, old and new would differ.
	r.NoError(st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "new orchard", Valid: true}, sql.NullString{}))
	r.NoError(st.IndexStoredMessageContext(t.Context(), id))
	gate.resume()
	select {
	case got := <-done:
		r.NoError(got.err)
		a.Equal("ok", got.report.Outcome)
	case <-ctx.Done():
		r.FailNow("diagnostic did not complete")
	}
	got, err := st.DiagnoseFTSContext(t.Context(), FTSDiagnosticOptions{})
	r.NoError(err)
	a.Equal("ok", got.Outcome, "fresh snapshots also observe the committed representation")
}

func TestFTSDiagnosticCancellationBoundaries(t *testing.T) {
	st := newFTSDiagnosticGateStore(t)
	id := seedFTSDiagnosticGateMessage(t, st)
	for _, boundary := range []string{"ORDER BY id LIMIT", "indexing_version FROM messages", "FROM message_recipients mr LEFT", "FROM message_bodies WHERE", "COALESCE(m.subject", "FROM messages_fts WHERE rowid = ?"} {
		t.Run(boundary, func(t *testing.T) {
			a, r := assert.New(t), require.New(t)
			marker := boundary
			pg := IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB"))
			if boundary == "indexing_version FROM messages" && !pg {
				marker = "NULL FROM messages m WHERE"
			}
			if boundary == "FROM messages_fts WHERE rowid = ?" && pg {
				marker = "search_fts_fields IS NOT DISTINCT"
			}
			gated, gate := gateFTSDiagnostic(t.Context(), marker, 0)
			ctx, cancel := context.WithCancel(gated)
			defer cancel()
			type result struct {
				report FTSDiagnosticReport
				err    error
			}
			done := make(chan result, 1)
			go func() { report, err := st.DiagnoseFTSContext(ctx, FTSDiagnosticOptions{}); done <- result{report, err} }()
			select {
			case <-gate.paused:
			case <-time.After(10 * time.Second):
				r.FailNow("boundary was not reached")
			}
			cancel()
			select {
			case got := <-done:
				r.ErrorIs(got.err, context.Canceled)
				a.False(got.report.Complete)
				a.Equal("incomplete", got.report.Outcome)
				a.Zero(got.report.Checked)
				r.NotEmpty(got.report.NextCursor)
				retry, err := st.DiagnoseFTSContext(t.Context(), FTSDiagnosticOptions{Cursor: got.report.NextCursor})
				r.NoError(err)
				r.Len(retry.Entries, 1)
				a.Equal(id, retry.Entries[0].MessageID, "interrupted row remains eligible")
			case <-time.After(10 * time.Second):
				r.FailNow("cancellation did not stop the diagnostic")
			}
		})
	}
}

func TestFTSDiagnosticTimeout(t *testing.T) {
	// The held read waits on a channel, so the bubble's clock jumps straight to
	// the diagnostic's deadline.
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := newFTSDiagnosticGateStore(t)
		seedFTSDiagnosticGateMessage(t, st)
		ctx, _ := gateFTSDiagnostic(t.Context(), "FROM message_bodies WHERE", 0)
		got, err := st.DiagnoseFTSContext(ctx, FTSDiagnosticOptions{Timeout: time.Second})
		require.ErrorIs(err, context.DeadlineExceeded)
		assert.Equal("timeout", got.Reason)
		assert.False(got.Complete)
		assert.NotEmpty(got.NextCursor)
	})
}

func TestFTSDiagnosticCancellationPreservesCompletedPrefix(t *testing.T) {
	a, r := assert.New(t), require.New(t)
	st := newFTSDiagnosticGateStore(t)
	first := seedFTSDiagnosticGateMessage(t, st)
	var sourceID, conversationID int64
	r.NoError(st.db.QueryRowContext(t.Context(), `SELECT source_id, conversation_id FROM messages WHERE id = ?`, first).Scan(&sourceID, &conversationID))
	second, err := st.UpsertMessageContext(t.Context(), &Message{SourceID: sourceID, ConversationID: conversationID, SourceMessageID: "second", MessageType: "email"})
	r.NoError(err)
	r.NoError(st.IndexStoredMessageContext(t.Context(), second))
	gated, gate := gateFTSDiagnostic(t.Context(), "FROM message_bodies WHERE", second)
	ctx, cancel := context.WithCancel(gated)
	defer cancel()
	type result struct {
		report FTSDiagnosticReport
		err    error
	}
	done := make(chan result, 1)
	go func() { report, err := st.DiagnoseFTSContext(ctx, FTSDiagnosticOptions{}); done <- result{report, err} }()
	select {
	case <-gate.paused:
	case <-time.After(10 * time.Second):
		r.FailNow("second message read not reached")
	}
	cancel()
	select {
	case got := <-done:
		r.ErrorIs(got.err, context.Canceled)
		r.Len(got.report.Entries, 1)
		a.Equal(first, got.report.Entries[0].MessageID)
		retry, err := st.DiagnoseFTSContext(t.Context(), FTSDiagnosticOptions{Cursor: got.report.NextCursor})
		r.NoError(err)
		r.Len(retry.Entries, 1)
		a.Equal(second, retry.Entries[0].MessageID)
	case <-time.After(10 * time.Second):
		r.FailNow("diagnostic failed to cancel")
	}
}

func TestFTSDiagnosticSQLFailureAndUnavailable(t *testing.T) {
	a, r := assert.New(t), require.New(t)
	st := newFTSDiagnosticGateStore(t)
	id := seedFTSDiagnosticGateMessage(t, st)
	// Remove search data after the Store has detected that search is available.
	// Its next read must fail and preserve a retry position, rather than claim
	// that the message matches.
	statement := `DROP TABLE messages_fts`
	if st.IsPostgreSQL() {
		statement = `ALTER TABLE messages DROP COLUMN search_fts_fields`
	}
	_, err := st.db.ExecContext(t.Context(), statement)
	r.NoError(err)
	got, err := st.DiagnoseFTSContext(t.Context(), FTSDiagnosticOptions{})
	r.ErrorContains(err, "check failed; retry with --cursor")
	a.Equal("incomplete", got.Outcome)
	a.Zero(got.Matched)
	a.Zero(got.Checked)
	r.NotEmpty(got.NextCursor)
	st.setFTS5Available(false)
	unavailable, err := st.DiagnoseFTSContext(t.Context(), FTSDiagnosticOptions{Cursor: got.NextCursor})
	r.NoError(err)
	a.False(unavailable.Complete)
	a.Equal("fts_unavailable", unavailable.Reason)
	a.Equal(id, unavailable.ThroughID)
}

func TestFTSDiagnosticDeletionAfterSelection(t *testing.T) {
	a, r := assert.New(t), require.New(t)
	marker := "NULL FROM messages m WHERE"
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		marker = "indexing_version FROM messages"
	}
	st := newFTSDiagnosticGateStore(t)
	id := seedFTSDiagnosticGateMessage(t, st)
	gated, gate := gateFTSDiagnostic(t.Context(), marker, 0)
	ctx, cancel := context.WithTimeout(gated, 15*time.Second)
	defer cancel()
	type result struct {
		report FTSDiagnosticReport
		err    error
	}
	done := make(chan result, 1)
	go func() { report, err := st.DiagnoseFTSContext(ctx, FTSDiagnosticOptions{}); done <- result{report, err} }()
	select {
	case <-gate.paused:
	case <-ctx.Done():
		r.FailNow("metadata read not reached")
	}
	_, err := st.db.ExecContext(t.Context(), `DELETE FROM messages WHERE id = ?`, id)
	r.NoError(err)
	gate.resume()
	select {
	case got := <-done:
		r.NoError(got.err)
		a.True(got.report.Complete)
		a.Equal("incomplete", got.report.Outcome)
		r.Len(got.report.Entries, 1)
		a.Equal("message_disappeared", got.report.Entries[0].Reason)
	case <-ctx.Done():
		r.FailNow("diagnostic did not complete")
	}
}
