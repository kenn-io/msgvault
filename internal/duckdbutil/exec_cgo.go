//go:build cgo

package duckdbutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	mapping "github.com/duckdb/duckdb-go-bindings"
	"github.com/duckdb/duckdb-go/v2"
)

// interruptInterval is how often a canceled statement is interrupted again. An
// interrupt that arrives before DuckDB starts the statement has no effect.
const interruptInterval = 10 * time.Millisecond

// execOnce runs query on conn in one step. The driver prepares a statement and
// then executes it, and DuckDB plans it both times. Planning takes most of the
// time of the long statements that build a small analytics cache.
//
// It returns sql.ErrTxDone once ended is closed. A nil channel never ends.
func execOnce(ctx context.Context, conn *sql.Conn, query string, ended <-chan struct{}) (sql.Result, error) {
	var changed int64
	err := conn.Raw(func(driverConn any) error {
		duckConn, ok := driverConn.(*duckdb.Conn)
		if !ok {
			return fmt.Errorf("run statement: unexpected connection type %T", driverConn)
		}
		return duckdb.WithNativeConnection(duckConn, func(native mapping.Connection) error {
			// The rollback of an ended transaction needs the connection lock that
			// Raw holds, so it cannot come between this check and the statement.
			select {
			case <-ended:
				return sql.ErrTxDone
			default:
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			stop := interruptOnCancel(ctx, native)
			var result mapping.Result
			state := mapping.Query(native, query, &result)
			stop()
			defer mapping.DestroyResult(&result)
			if state == mapping.StateError {
				return errors.Join(ctx.Err(), &duckdb.Error{Type: duckdb.ErrorType(mapping.ResultErrorType(&result)), Msg: mapping.ResultError(&result)})
			}
			changed = int64(mapping.RowsChanged(&result)) //nolint:gosec // A row count fits in int64.
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(changed), nil
}

// interruptOnCancel interrupts the statement that runs on native when ctx ends.
// The returned function waits until no later statement can be interrupted.
func interruptOnCancel(ctx context.Context, native mapping.Connection) func() {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		ticker := time.NewTicker(interruptInterval)
		defer ticker.Stop()
		for {
			mapping.Interrupt(native)
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}
