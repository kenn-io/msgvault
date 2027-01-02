// Package sqliteplanner maintains SQLite query statistics for the archive.
package sqliteplanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Timeout bounds a sampled refresh, including waiting for pooled connections.
const Timeout = time.Second

// FullTimeout lets off-peak maintenance analyze the entire messages table.
const FullTimeout = 90 * time.Second

// sqliteSampledAnalysisLimit bounds the rows a sampled ANALYZE reads per index.
var sqliteSampledAnalysisLimit = 1000

// OverrideSampledAnalysisLimitForTest lowers the sampled ANALYZE limit so a
// small fixture still yields statistics that differ from a full ANALYZE. It
// returns a function that restores the previous limit.
func OverrideSampledAnalysisLimitForTest(limit int) func() {
	previous := sqliteSampledAnalysisLimit
	sqliteSampledAnalysisLimit = limit
	return func() { sqliteSampledAnalysisLimit = previous }
}

// SampleLimitPragma limits the number of rows analyzed per index.
func SampleLimitPragma() string {
	return fmt.Sprintf("PRAGMA analysis_limit=%d", sqliteSampledAnalysisLimit)
}

// Pool coordinates planner maintenance on one SQLite connection pool.
type Pool struct{ mu sync.Mutex }

// Optimize refreshes persistent statistics and reloads open connections.
func (p *Pool) Optimize(ctx context.Context, db *sql.DB, timeout time.Duration, full bool) error {
	// Maintenance is best-effort. Skip duplicates while another call is active.
	if !p.mu.TryLock() {
		return nil
	}
	defer p.mu.Unlock()
	return maintain(ctx, db, timeout, full, false)
}

// RefreshSampled runs a bounded sampled ANALYZE across regular archive tables
// and reloads persistent statistics on every open pooled connection.
// It returns committed=true if updated statistics were written to sqlite_stat1,
// even if reloading a busy connection timed out afterward.
func (p *Pool) RefreshSampled(ctx context.Context, db *sql.DB, timeout time.Duration) (bool, error) {
	// Maintenance is best-effort. Skip duplicates while another call is active.
	if !p.mu.TryLock() {
		return false, nil
	}
	defer p.mu.Unlock()
	return refreshSampled(ctx, db, timeout)
}

// Reload reloads persistent statistics on every open pooled connection.
// It returns skipped=true if another planner operation already holds the pool lock.
func (p *Pool) Reload(ctx context.Context, db *sql.DB, timeout time.Duration) (bool, error) {
	if !p.mu.TryLock() {
		return true, nil
	}
	defer p.mu.Unlock()
	return false, maintain(ctx, db, timeout, false, true)
}

// Reload picks up statistics committed by another process on every open connection.
func Reload(ctx context.Context, db *sql.DB) {
	LogError("child exit", maintain(ctx, db, Timeout, false, true))
}

func refreshSampled(ctx context.Context, db *sql.DB, timeout time.Duration) (committed bool, result error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var connections []*sql.Conn
	defer func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}()

	conn0, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("reserve SQLite connection for sampled planner statistics: %w", err)
	}
	connections = append(connections, conn0)

	if _, err := conn0.ExecContext(ctx, SampleLimitPragma()); err != nil {
		return false, fmt.Errorf("limit SQLite planner statistics analysis: %w", err)
	}
	if err := RefreshSampledConnection(ctx, conn0); err != nil {
		return false, fmt.Errorf("refresh SQLite planner statistics: %w", err)
	}
	committed = true

	if err := reloadSQLiteConnection(ctx, conn0); err != nil {
		return true, fmt.Errorf("reload SQLite planner statistics: %w", err)
	}

	// Reload every other open pooled connection so serving queries pick up
	// the new statistics without waiting for an ongoing import to finish.
	for len(connections) < max(1, db.Stats().OpenConnections) {
		conn, err := db.Conn(ctx)
		if err != nil {
			return true, fmt.Errorf("reserve SQLite connection pool to reload planner statistics: %w", err)
		}
		connections = append(connections, conn)
		if err := reloadSQLiteConnection(ctx, conn); err != nil {
			return true, fmt.Errorf("reload SQLite planner statistics: %w", err)
		}
	}
	return true, nil
}

func maintain(ctx context.Context, db *sql.DB, timeout time.Duration, full, reloadOnly bool) (result error) {
	// Reload the in-memory statistics of every open connection. A connection
	// opened later loads the persistent statistics with the schema, so do not
	// open any for this. The pool hands out idle connections first. It opens
	// more only while a caller holds one, and at its limit waits for that caller.
	var connections []*sql.Conn
	unreserved := func() bool { return len(connections) < max(1, db.Stats().OpenConnections) }
	defer func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}()
	if full {
		analyzeCtx, cancel := context.WithTimeout(ctx, FullTimeout)
		conn, err := db.Conn(analyzeCtx)
		if err == nil {
			connections = append(connections, conn)
			_, err = conn.ExecContext(analyzeCtx, "ANALYZE sqlite_schema; PRAGMA analysis_limit=0; ANALYZE messages")
		}
		cancel()
		if err != nil {
			result = fmt.Errorf("analyze SQLite messages: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for unreserved() {
		conn, err := db.Conn(ctx)
		if err != nil {
			if reloadOnly {
				return err
			}
			return errors.Join(result, fmt.Errorf("reserve SQLite connection pool for planner statistics: %w", err))
		}
		connections = append(connections, conn)
		if reloadOnly {
			LogError("child exit", reloadSQLiteConnection(ctx, conn))
		}
	}
	if reloadOnly {
		return nil
	}

	// Bound each ANALYZE to a sample so a large archive refreshes its
	// statistics in milliseconds rather than scanning every index.
	for _, conn := range connections {
		if _, err := conn.ExecContext(ctx, SampleLimitPragma()); err != nil {
			return errors.Join(result, fmt.Errorf("limit SQLite planner statistics analysis: %w", err))
		}
	}
	if err := OptimizeConnection(ctx, connections[0]); err != nil {
		result = errors.Join(result, fmt.Errorf("optimize SQLite planner statistics: %w", err))
	}
	// A connection opened since the first reservation may hold the old statistics.
	for unreserved() {
		conn, err := db.Conn(ctx)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("reserve SQLite connection opened during planner maintenance: %w", err))
			break
		}
		connections = append(connections, conn)
	}
	for _, conn := range connections {
		if err := reloadSQLiteConnection(ctx, conn); err != nil {
			return errors.Join(result, fmt.Errorf("reload SQLite planner statistics: %w", err))
		}
	}
	return result
}

func reloadSQLiteConnection(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "ANALYZE sqlite_schema")
	return err
}

// OptimizeConnection runs the sampled ANALYZE statements PRAGMA optimize
// selects across all tables, except on FTS5 _data tables. Those tables carry no
// statistics (see dropFTSDataStatistics), so optimize always selects them; once
// analyzed only to be dropped again, every pass rewrote sqlite_stat1 and could
// leave free pages behind in an archive VACUUM had just compacted.
func OptimizeConnection(ctx context.Context, conn *sql.Conn) error {
	// Acquire the write lock before reading so concurrent ingest cannot invalidate the snapshot.
	_, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err != nil {
		return err
	}
	defer func() {
		// Release the transaction even if maintenance was canceled.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}()

	var statements string
	err = conn.QueryRowContext(ctx, `SELECT COALESCE(GROUP_CONCAT(optimize, ';'), '')
		FROM pragma_optimize(0x10003) WHERE optimize NOT IN (
			SELECT printf('ANALYZE "main"."%w_data"', name) FROM sqlite_master
			WHERE `+sqliteFTS5TablePredicate+`
		)`).Scan(&statements)
	if err == nil && statements != "" {
		_, err = conn.ExecContext(ctx, statements)
	}
	if err != nil {
		return err
	}
	if err := dropFTSDataStatistics(ctx, conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// RefreshSampledConnection runs a bounded sampled ANALYZE across all regular
// archive tables in one transaction, excluding FTS5 virtual tables and their
// shadow tables. Unlike OptimizeConnection, which relies on PRAGMA optimize's
// per-connection change heuristics, this refreshes stale sqlite_stat1 entries
// even when another pooled connection performed the inserts.
func RefreshSampledConnection(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err != nil {
		return err
	}
	defer func() {
		// Release the transaction even if maintenance was canceled.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}()

	var statements string
	err = conn.QueryRowContext(ctx, `SELECT COALESCE(GROUP_CONCAT(printf('ANALYZE "main"."%w"', name), ';'), '')
		FROM sqlite_master
		WHERE type = 'table'
		  AND name NOT LIKE 'sqlite_%'
		  AND UPPER(COALESCE(sql, '')) NOT LIKE 'CREATE VIRTUAL TABLE %'
		  AND name NOT IN (
			SELECT name || suffix
			FROM sqlite_master
			CROSS JOIN (
				SELECT '_data' AS suffix
				UNION ALL SELECT '_idx'
				UNION ALL SELECT '_content'
				UNION ALL SELECT '_docsize'
				UNION ALL SELECT '_config'
			)
			WHERE `+sqliteFTS5TablePredicate+`
		  )`).Scan(&statements)
	if err == nil && statements != "" {
		_, err = conn.ExecContext(ctx, statements)
	}
	if err != nil {
		return err
	}
	if err := dropFTSDataStatistics(ctx, conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

const sqliteFTS5TablePredicate = `type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE % USING fts5%'`

// dropFTSDataStatistics keeps planner statistics off FTS5 _data shadow tables.
// FTS5 merges segments by deleting rowid ranges from _data, and trigger-
// maintained indexes merge on nearly every insert. ANALYZE on a new archive
// records an empty index as two rows; SQLite then plans each range delete as
// a full scan, so ingest time grows with the square of the index size. FTS5
// reaches these tables only through rowid and primary-key statements, so
// statistics never improve their plans.
// SQLite ignores NULL statistics, so rows left over from older archives are
// nulled rather than deleted.
func dropFTSDataStatistics(ctx context.Context, db *sql.Conn) error {
	var analyzed bool
	err := db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_stat1')`,
	).Scan(&analyzed)
	if err != nil {
		return fmt.Errorf("check SQLite planner statistics: %w", err)
	}
	if !analyzed {
		return nil
	}
	_, err = db.ExecContext(ctx, `UPDATE sqlite_stat1 SET stat = NULL WHERE stat IS NOT NULL AND tbl IN (
		SELECT name || '_data' FROM sqlite_master
		WHERE `+sqliteFTS5TablePredicate+`
	)`)
	if err != nil {
		return fmt.Errorf("drop FTS5 planner statistics: %w", err)
	}
	return nil
}

// LogError reports canceled or busy maintenance at debug level and other failures as warnings.
func LogError(trigger string, err error) {
	if err == nil {
		return
	}
	if IsContention(err) {
		slog.Debug("SQLite planner statistics maintenance interrupted",
			"trigger", trigger,
			"error", err.Error(),
		)
		return
	}
	slog.Warn("SQLite planner statistics maintenance failed",
		"trigger", trigger,
		"error", err.Error(),
	)
}
