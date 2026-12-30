package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// SQLReader shares SQL reads across pools and snapshots.
type SQLReader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type reboundSQLReader struct {
	SQLReader

	rebind func(string) string
}

func (r reboundSQLReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return r.SQLReader.QueryContext(ctx, r.rebind(query), args...)
}

func (r reboundSQLReader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return r.SQLReader.QueryRowContext(ctx, r.rebind(query), args...)
}

func (s *Store) meetingSQLReader(ctx context.Context) SQLReader {
	return reboundSQLReader{SQLReader: ReadDBContext(ctx, s.db.DB), rebind: s.dialect.Rebind}
}

type readSnapshotKey struct{}

type readSnapshot struct {
	db                   *sql.DB
	tx                   *loggedTx
	reader               SQLReader
	writable             bool
	ftsSearchReady       *bool
	evidenceErasePending *bool
	bounds               *WatermarkBounds
}

// withWritableSnapshot binds setup work to its owning transaction.
func withWritableSnapshot(ctx context.Context, db *sql.DB, tx *loggedTx) context.Context {
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: db, tx: tx, writable: true})
}

func writableSnapshot(ctx context.Context, db *sql.DB) *loggedTx {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == db && snapshot.writable {
		return snapshot.tx
	}
	return nil
}

// BeginReadSnapshotContext binds subsequent reads of this database to one snapshot.
func (s *Store) BeginReadSnapshotContext(ctx context.Context) (context.Context, func(), error) {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.db.DB {
		return ctx, func() {}, nil
	}
	ftsSearchReady := s.FTSSearchReady()
	evidenceErasePending := s.evidenceErasurePending()
	start := time.Now()
	logger := sqltrace.Logger(ctx)
	logger.Debug("sql tx begin", "request_id", sqltrace.RequestIDFromContext(ctx))
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		level := slog.LevelWarn
		if errors.Is(err, context.Canceled) {
			level = slog.LevelDebug
		}
		logger.Log(ctx, level, "sql tx begin failed", "request_id", sqltrace.RequestIDFromContext(ctx), "error", err.Error(), "duration_ms", time.Since(start).Milliseconds())
		return ctx, nil, fmt.Errorf("begin read snapshot: %w", err)
	}
	tx.evidenceErasePending = evidenceErasePending
	var once sync.Once
	release := func() {
		once.Do(func() {
			err := tx.Rollback()
			if errors.Is(err, sql.ErrTxDone) {
				err = nil
			}
			if err != nil {
				logger.Warn("sql tx rollback failed", "request_id", sqltrace.RequestIDFromContext(ctx), "error", err.Error(), "duration_ms", time.Since(start).Milliseconds())
			} else {
				logger.Debug("sql tx rollback", "request_id", sqltrace.RequestIDFromContext(ctx), "duration_ms", time.Since(start).Milliseconds())
			}
		})
	}
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{
		db:                   s.db.DB,
		tx:                   tx,
		ftsSearchReady:       &ftsSearchReady,
		evidenceErasePending: &evidenceErasePending,
	}), release, nil
}

func (s *Store) evidenceErasurePendingContext(ctx context.Context) bool {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.db.DB && snapshot.evidenceErasePending != nil {
		return *snapshot.evidenceErasePending
	}
	return s.evidenceErasurePending()
}

func (s *Store) ftsSearchReadyContext(ctx context.Context) bool {
	if ready, ok := FTSSearchReadyFromSnapshot(ctx, s.db.DB); ok {
		return ready
	}
	return s.FTSSearchReady()
}

// FTSSearchReadyFromSnapshot reports any FTS search readiness pinned when ctx's
// read snapshot was opened for db.
func FTSSearchReadyFromSnapshot(ctx context.Context, db *sql.DB) (bool, bool) {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == db && snapshot.ftsSearchReady != nil {
		return *snapshot.ftsSearchReady, true
	}
	return false, false
}

// BeginChangedMessagesReadSnapshotContext captures the commit bound before any snapshot read.
func (s *Store) BeginChangedMessagesReadSnapshotContext(ctx context.Context) (context.Context, func(), error) {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.db.DB {
		return ctx, nil, errors.New("change feed snapshot already open")
	}
	bounds, err := s.dialect.ReadWatermarkBounds(ctx, s.db.DB)
	if err != nil {
		return ctx, nil, err
	}
	readCtx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return ctx, nil, err
	}
	snapshot, ok := readCtx.Value(readSnapshotKey{}).(*readSnapshot)
	if !ok || snapshot == nil {
		release()
		return ctx, nil, errors.New("change feed snapshot unavailable")
	}
	snapshot.bounds = &bounds
	return readCtx, release, nil
}

// WithReadSnapshotContext binds a caller-owned read transaction to archive reads.
// The caller remains responsible for rolling the transaction back.
func WithReadSnapshotContext(ctx context.Context, db *sql.DB, tx *sql.Tx) context.Context {
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: db, tx: &loggedTx{Tx: tx}})
}

// WithReadSnapshotFTSSearchReadyContext binds a caller-owned read transaction
// and its pre-snapshot FTS search readiness to archive reads.
func WithReadSnapshotFTSSearchReadyContext(ctx context.Context, db *sql.DB, tx *sql.Tx, ftsSearchReady bool) context.Context {
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: db, tx: &loggedTx{Tx: tx}, ftsSearchReady: &ftsSearchReady})
}

// WithReadSnapshotReaderContext binds archive reads to a caller-owned snapshot reader.
func WithReadSnapshotReaderContext(ctx context.Context, db *sql.DB, reader SQLReader) context.Context {
	return context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: db, reader: reader})
}

// WithoutReadSnapshotContext preserves request lifetime and values for physical reads.
func WithoutReadSnapshotContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, readSnapshotKey{}, struct{}{})
}

// ReadDBContext selects the snapshot only for its owning database.
func ReadDBContext(ctx context.Context, db *sql.DB) SQLReader {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == db {
		if snapshot.reader != nil {
			return snapshot.reader
		}
		// A manual-BEGIN transaction has no *sql.Tx; read through its connection.
		return snapshot.tx.callerTransaction()
	}
	return db
}

// RunIndependentReads runs reads that do not use each other's results and
// returns the first error in argument order, as running them in order would.
// Outside a read snapshot each read takes its own pool connection, so the
// reads run at the same time and all of them finish before it returns.
// Inside a snapshot every read shares one transaction, which serves one
// statement at a time, so the reads run in order and stop at the first error.
// Each read must finish with its rows before it returns and must write only
// state that no other read touches.
func RunIndependentReads(ctx context.Context, db *sql.DB, reads ...func(context.Context) error) error {
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); len(reads) < 2 || (ok && snapshot.db == db) {
		for _, read := range reads {
			if err := read(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	errs := make([]error, len(reads))
	var wg sync.WaitGroup
	for i, read := range reads {
		wg.Go(func() { errs[i] = read(ctx) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
