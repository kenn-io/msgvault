package dbcore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// Executor runs statements through the archive's logged, rebinding connection or transaction.
type Executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sqltrace.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type Dialect interface {
	Rebind(string) string
	Now() string
	TimestampParam(time.Time) any
}

// Tx borrows an existing transaction. Only its owner can commit or roll it back.
type Tx struct {
	Executor
	Dialect
	Postgres bool
}

// DB gives archive repositories the same transaction fencing and retry policy as their owner.
type DB struct {
	Executor
	Dialect
	Postgres  bool
	WithTx    func(context.Context, func(Tx) error) error
	RetryBusy func(context.Context, string, func() error) error
}

// RequiredTimestamp rejects missing or malformed values. Feed watermarks are
// cursor state, so silently treating corruption as a zero timestamp would make
// consumers replay or skip data.
type RequiredTimestamp struct {
	Time time.Time
}

func (r *RequiredTimestamp) Scan(src any) error {
	var timestamp sqliteutil.NullableTimestamp
	if err := timestamp.Scan(src); err != nil {
		return fmt.Errorf("content_changed_at: %w", err)
	}
	if !timestamp.Valid {
		return errors.New("content_changed_at is NULL or is not a valid timestamp")
	}
	r.Time = timestamp.Time
	return nil
}
