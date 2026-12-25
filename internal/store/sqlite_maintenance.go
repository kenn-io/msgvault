package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/cenkalti/backoff/v7"
)

// Daily maintenance budgets. The daemon runs it off-peak under the operation
// gate, so it can afford to wait for the connection pool and the checkpoint.
const (
	dailyOptimizeTimeout = 90 * time.Second
	// defaultWALTruncateThreshold triggers an out-of-band TRUNCATE checkpoint
	// once the SQLite -wal file reaches 256 MiB, so WAL growth does not wait
	// until the daily maintenance window.
	defaultWALTruncateThreshold int64 = 256 << 20
	// walTruncateCooldown throttles post-sync oversized-WAL attempts so a
	// long-lived reader does not make every back-to-back sync wait on a busy
	// checkpoint.
	walTruncateCooldown = 10 * time.Minute
)

// defaultCheckpointRetryBackoff spreads daily maintenance retries over ~100s
// (five 5s attempts with 5s, 10s, 20s, 40s backoff) so a brief reader does not
// skip a whole day's truncation.
var defaultCheckpointRetryBackoff = []time.Duration{
	5 * time.Second,
	10 * time.Second,
	20 * time.Second,
	40 * time.Second,
}

// MaintenanceReport describes one RunDailyMaintenance pass.
type MaintenanceReport struct {
	OptimizeErr        error
	CheckpointAttempts int
	WALBytesBefore     int64
	WALBytesAfter      int64
}

// RunDailyMaintenance refreshes SQLite planner statistics and truncates the
// WAL, retrying the checkpoint while readers keep it busy. It returns an
// error when checkpoint attempts fail or ctx is cancelled; an optimize failure
// is reported in the result. A no-op for PostgreSQL and read-only stores.
func (s *Store) RunDailyMaintenance(ctx context.Context) (MaintenanceReport, error) {
	var report MaintenanceReport
	if s.IsPostgreSQL() || s.readOnly {
		return report, nil
	}
	report.OptimizeErr = s.optimizeSQLiteWithin(ctx, dailyOptimizeTimeout, true)
	logSQLiteOptimizeError("daily maintenance", report.OptimizeErr)

	report.WALBytesBefore = s.walBytes()
	delays := s.checkpointRetryBackoff
	if delays == nil {
		delays = defaultCheckpointRetryBackoff
	}
	policy := backoff.NewExponentialBackOff()
	policy.Multiplier = 2
	if len(delays) != 0 {
		policy.InitialInterval = delays[0]
		policy.MaxInterval = delays[len(delays)-1]
	}
	var lastCheckpointErr error
	_, checkpointErr := backoff.Retry(ctx, func() (struct{}, error) {
		if err := ctx.Err(); err != nil {
			return struct{}{}, backoff.Permanent(errors.Join(lastCheckpointErr, err))
		}
		report.CheckpointAttempts++
		lastCheckpointErr = s.CheckpointWALContext(ctx)
		return struct{}{}, lastCheckpointErr
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(uint(len(delays)+1)), backoff.WithMaxElapsedTime(0))
	if checkpointErr != nil {
		retryErr := backoff.AsRetryError(checkpointErr)
		checkpointErr = retryErr.LastErr
		if !errors.Is(retryErr.Cause, backoff.ErrPermanent) && !errors.Is(retryErr.Cause, backoff.ErrExhausted) {
			checkpointErr = errors.Join(checkpointErr, ctx.Err())
		}
	}
	report.WALBytesAfter = s.walBytes()
	if checkpointErr != nil {
		slog.Warn("SQLite WAL checkpoint failed after retries",
			"attempts", report.CheckpointAttempts,
			"wal_bytes", report.WALBytesAfter,
			"error", checkpointErr)
		return report, fmt.Errorf("checkpoint SQLite WAL: %w", checkpointErr)
	}
	slog.Info("SQLite daily maintenance complete",
		"optimized", report.OptimizeErr == nil,
		"checkpoint_attempts", report.CheckpointAttempts,
		"wal_bytes_before", report.WALBytesBefore,
		"wal_bytes_after", report.WALBytesAfter)
	return report, nil
}

// CheckpointWALPassive copies as much of the WAL into the database as
// possible without waiting for readers or writers. ctx bounds pool acquisition
// and the PRAGMA; callers treat remaining frames as expected contention.
func (s *Store) CheckpointWALPassive(ctx context.Context) error {
	return s.dialect.CheckpointWALPassive(ctx, s.db.DB)
}

// SetWALTruncateThresholdForTest sets the WAL size threshold on this Store so
// tests can exercise threshold-triggered truncation on small fixtures. Passing
// 0 restores defaultWALTruncateThreshold.
func (s *Store) SetWALTruncateThresholdForTest(bytes int64) {
	s.walTruncateThreshold.Store(bytes)
}

// SetCheckpointBusyLimitForTest shortens how long a WAL checkpoint, including
// the one in Close, waits for readers. A test that keeps a reader open would
// otherwise sit through sqliteCheckpointBusyTimeout.
func (s *Store) SetCheckpointBusyLimitForTest(limit time.Duration) {
	if dialect, ok := s.dialect.(*SQLiteDialect); ok {
		dialect.checkpointBusyLimit = limit
	}
}

func (s *Store) walTruncateLimit() int64 {
	if limit := s.walTruncateThreshold.Load(); limit > 0 {
		return limit
	}
	return defaultWALTruncateThreshold
}

// WALBytes returns the current size in bytes of the SQLite -wal file, or 0 for
// PostgreSQL, in-memory, or checkpointed archives without a -wal file.
func (s *Store) WALBytes() int64 {
	if s.IsPostgreSQL() {
		return 0
	}
	return s.walBytes()
}

// WALOversized reports whether the SQLite -wal file has reached the truncation
// threshold. It performs only a stat syscall and acquires no database lock.
func (s *Store) WALOversized() bool {
	if s.IsPostgreSQL() || s.readOnly {
		return false
	}
	return s.walBytes() >= s.walTruncateLimit()
}

// CheckpointWALIfOversized truncates the SQLite WAL when the -wal file has
// reached the size threshold. It returns (false, nil) when the WAL is below
// threshold or on PostgreSQL and read-only stores.
func (s *Store) CheckpointWALIfOversized(ctx context.Context) (bool, error) {
	if s.IsPostgreSQL() || s.readOnly {
		return false, nil
	}
	threshold := s.walTruncateLimit()
	before := s.walBytes()
	if before < threshold {
		return false, nil
	}
	err := s.CheckpointWALContext(ctx)
	after := s.walBytes()
	if err != nil {
		if isSQLiteContention(err) || errors.Is(err, errWALCheckpointBusy) {
			slog.Debug("oversized SQLite WAL checkpoint busy",
				"wal_bytes_before", before,
				"wal_bytes_after", after,
				"threshold_bytes", threshold,
				"error", err)
		} else {
			slog.Warn("oversized SQLite WAL checkpoint failed",
				"wal_bytes_before", before,
				"wal_bytes_after", after,
				"threshold_bytes", threshold,
				"error", err)
		}
		return true, fmt.Errorf("checkpoint oversized SQLite WAL: %w", err)
	}
	slog.Info("SQLite WAL truncated after passing size threshold",
		"wal_bytes_before", before,
		"wal_bytes_after", after,
		"threshold_bytes", threshold)
	return true, nil
}

// truncateOversizedWALAfterSync attempts a truncating WAL checkpoint after a
// completed sync when the WAL has grown past the size threshold, throttled by
// walTruncateCooldown.
func (s *Store) truncateOversizedWALAfterSync(ctx context.Context) {
	if !s.WALOversized() {
		return
	}
	now := time.Now()
	if s.walTruncateNow != nil {
		now = s.walTruncateNow()
	}
	s.walTruncateMu.Lock()
	due := s.lastWALTruncateAttempt.IsZero() || now.Sub(s.lastWALTruncateAttempt) >= walTruncateCooldown
	if due {
		s.lastWALTruncateAttempt = now
	}
	s.walTruncateMu.Unlock()
	if !due {
		return
	}
	_, _ = s.CheckpointWALIfOversized(ctx)
}

func (s *Store) walBytes() int64 {
	path := s.sqliteFilesystemPath
	if path == "" {
		path = s.dbPath
	}
	if path == "" {
		return 0
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}
